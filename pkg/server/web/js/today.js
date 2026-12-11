/*
 * today.js — the Today view.
 *
 * Owns #view-today: the page head (with its new badge and search mode), the
 * range band, the notice list, the "Load more" pager and the notice detail
 * sheet.
 *
 * The structure is the v5 vocabulary from css/base.css: page head -> range band
 * -> entry list. This file builds every node on the first mount and reuses them
 * afterwards; index.html only carries the skeleton it replaces.
 *
 * Behaviour notes that are easy to get wrong later:
 *   - core.js calls mount() once when this script registers (before init() has
 *     run, so before initData exists) and again from route(). The first call
 *     only draws the skeleton; the second one fetches.
 *   - core.js deletes the "stale" flag before calling mount(), so mount() has
 *     to decide on its own whether it owes a request. It fetches when nothing
 *     has loaded yet, when the previous attempt failed, or when someone
 *     invalidated the view between renders.
 *   - A refresh keeps the current rows: if it fails the list stays readable and
 *     an inline error names how old the list is. Range and search changes do
 *     clear first, because the old rows would belong to a different query.
 *   - onLang only rewrites text nodes. The search draft, focus, the open sheet,
 *     the scroll position and the rendered rows all survive a language switch.
 *   - Titles, project codes, the search text and any server date string are
 *     user data: they are escaped before being interpolated into innerHTML.
 *     URLs are never interpolated at all — an entry carries an index and the
 *     link is read back from state, and only https:// links are kept.
 *
 * No build step, no third-party code, no external requests.
 */
(function (global) {
  "use strict";

  var app = global.MagnetApp;
  if (!app || typeof app.registerView !== "function") {
    // Without core.js there is no shell to register against; refusing here is
    // better than half-rendering a view the router will never mount.
    return;
  }

  var i18n = global.MagnetI18n;

  var VIEW = "today";
  var RANGES = ["today", "7d", "all"];
  var PAGE_LIMIT = 20;
  var SEARCH_DEBOUNCE_MS = 300;
  var STORAGE_SEEN = "magnet.today.seenAt";

  // Project codes. The first pattern is the bot's own codeRegx from
  // pkg/handler/commands_handler.go, so the app and /today agree on what counts
  // as a code: four digits, an upper-case word, then an upper-case/digit tail,
  // wrapped in ASCII or full-width parentheses.
  var CODE_IN_BRACKETS = /[（(]([0-9]{4}-[A-Z]+-[A-Z0-9]+)[）)]/;
  // Some rows carry the code without parentheses. The second segment must
  // contain at least one letter, which is what keeps a date such as 2025-10-31
  // from being mistaken for a code.
  var CODE_BARE = /(?:^|[^0-9A-Z-])([0-9]{4}-[A-Z]+-[A-Z0-9]+)(?![0-9A-Z-])/;

  var HTTPS_ONLY = /^https:\/\//i;

  // Empty copy per range, keyed by the same words the segment uses.
  var RANGE_EMPTY_KEYS = {
    today: "today.empty",
    "7d": "today.empty.7d",
    all: "today.empty.all",
  };

  // Conversion formats the bot understands. The label is the file format's own
  // name (never translated); the aria key is the accessible verb phrase.
  var CONVERT_FORMATS = {
    pdf: { label: "PDF", icon: "pdf", aria: "aria.sendPdf" },
    png: { label: "PNG", icon: "png", aria: "aria.sendImage" },
  };

  // core.toast removes itself after 3s. The conversion flow needs a 2s
  // "in progress" prompt and a 3.5s acknowledgement, so those two toasts are
  // built locally with the same markup instead of fighting the shell timer.
  var CONVERT_PENDING_TOAST_MS = 2000;
  var CONVERT_DONE_TOAST_MS = 3500;

  // Nodes, queried or created once. null until build() succeeds.
  var refs = null;
  // The document-level Esc listener is installed once, not once per mount.
  var escapeWired = false;
  var leaveWired = false;

  var state = {
    range: "today",
    q: "",
    searching: false,
    items: [],
    // Dedupe keys of everything already in items; offset paging over a live
    // table can repeat a row when new notices land between two pages.
    seen: Object.create(null),
    nextOffset: null,
    total: 0,
    updatedAt: "",
    lastSeenAt: readSeenAt(),
    loading: false,
    loaded: false,
    everLoaded: false,
    failed: false,
    errorStatus: 0,
    detailIndex: -1,
    lastFocus: null,
    // Full-text state of the notice the sheet is showing. contentSeq guards
    // the same race the list has: closing the sheet or opening another notice
    // must not let a slow answer paint over the current one.
    contentStatus: "idle", // idle | loading | ready | failed
    contentHTML: "",
    contentStale: false,
    contentSeq: 0,
  };

  // Bodies already fetched in this session, keyed by notice URL. The server
  // caches too; this only spares the round trip when the same sheet is reopened,
  // and it is dropped on reload so a changed range cannot show another query's
  // body.
  var contentCache = Object.create(null);

  // Bumped per request so a slow response for an old query can never overwrite
  // the list for the query the user is actually looking at.
  var requestSeq = 0;

  // Conversions currently submitted, keyed by "format\0url". A notice can have
  // one PDF and one PNG in flight at the same time; a second tap on the same
  // pair is ignored until the first answers.
  var converting = Object.create(null);

  // The four-counter stat line is gone: the header carries what arrived since
  // the last look and the range total, and nothing else needed a second row.

  /* Small helpers --------------------------------------------------------- */

  function t(key, vars) {
    return i18n ? i18n.t(key, vars) : key;
  }

  function plural(key, count) {
    return i18n ? i18n.plural(key, count) : key;
  }

  function num(value) {
    return i18n ? i18n.num(value) : String(value);
  }

  function dateTime(value) {
    return i18n ? i18n.dateTime(value) : "";
  }

  function time(value) {
    return i18n ? i18n.time(value) : "";
  }

  function escape(value) {
    return app.escapeHTML(value);
  }

  function element(tag, className) {
    var node = document.createElement(tag);
    if (className) {
      node.className = className;
    }
    return node;
  }

  function toCount(value) {
    if (typeof value === "number" && isFinite(value)) {
      return Math.round(value);
    }
    if (typeof value === "string" && value !== "" && isFinite(Number(value))) {
      return Math.round(Number(value));
    }
    return null;
  }

  function extractProjectCode(title) {
    var text = String(title == null ? "" : title);
    var match = CODE_IN_BRACKETS.exec(text);
    if (!match) {
      match = CODE_BARE.exec(text);
    }
    return match ? match[1] : "";
  }

  // Anything that is not https:// is dropped rather than handed to
  // Telegram's openLink, so a javascript: or http: row can never be launched.
  function safeURL(value) {
    var raw = String(value == null ? "" : value).trim();
    return HTTPS_ONLY.test(raw) ? raw : "";
  }

  // The newest visit baseline, in local storage. Marks are "new since the last
  // time this device opened Today"; a first visit stores a baseline and marks
  // nothing, which keeps the very first screen calm.
  function readSeenAt() {
    try {
      var raw = global.localStorage.getItem(STORAGE_SEEN);
      var parsed = Number(raw);
      return isFinite(parsed) && parsed > 0 ? parsed : 0;
    } catch (err) {
      return 0;
    }
  }

  function storeSeenAt(value) {
    try {
      global.localStorage.setItem(STORAGE_SEEN, String(value));
    } catch (err) {
      // Storage failure only costs the unread marks, not the list.
    }
  }

  /* Model ---------------------------------------------------------------- */

  function normalizeItem(raw) {
    if (!raw || typeof raw !== "object") {
      return null;
    }

    var title = typeof raw.title === "string" ? raw.title : "";
    var updatedAt = typeof raw.updatedAt === "string" ? raw.updatedAt : "";
    var parsed = Date.parse(updatedAt);

    return {
      url: safeURL(raw.url),
      title: title,
      code: extractProjectCode(title),
      updatedAt: updatedAt,
      at: isFinite(parsed) ? parsed : 0,
      // The contract says boolean; tolerate the numeric form a stale page of
      // JSON might still carry.
      hasTenderCode: raw.hasTenderCode === true || raw.hasTenderCode === 1,
      unseen: false,
    };
  }

  function itemKey(item) {
    return item.url || item.title + "\u0000" + item.updatedAt;
  }

  function mergeItems(incoming) {
    for (var i = 0; i < incoming.length; i++) {
      var key = itemKey(incoming[i]);
      if (state.seen[key]) {
        continue;
      }
      state.seen[key] = true;
      state.items.push(incoming[i]);
    }
  }

  function markUnseen(incoming) {
    if (!state.lastSeenAt) {
      return;
    }
    for (var i = 0; i < incoming.length; i++) {
      incoming[i].unseen = incoming[i].at > state.lastSeenAt;
    }
  }

  // Called only when Today is left (route change, pagehide) or the reader taps
  // the badge: staying on the page must keep the marks that explain "N new".
  function markSeen(quiet) {
    if (!state.loaded && state.items.length === 0) {
      return;
    }
    var newest = Date.now();
    for (var i = 0; i < state.items.length; i++) {
      if (state.items[i].at > newest) {
        newest = state.items[i].at;
      }
    }
    state.lastSeenAt = newest;
    storeSeenAt(newest);
    for (var j = 0; j < state.items.length; j++) {
      state.items[j].unseen = false;
    }
    // Leaving the page or the route has nothing left to repaint.
    if (refs && !quiet) {
      renderHead();
      renderList();
    }
  }

  function pad2(number) {
    return number < 10 ? "0" + number : String(number);
  }

  function localDayKey(at) {
    var date = new Date(at);
    return date.getFullYear() + "-" + pad2(date.getMonth() + 1) + "-" + pad2(date.getDate());
  }

  function sameDay(a, b) {
    return (
      a.getFullYear() === b.getFullYear() &&
      a.getMonth() === b.getMonth() &&
      a.getDate() === b.getDate()
    );
  }

  function dayLabel(at) {
    var date = new Date(at);
    var now = new Date();
    if (sameDay(date, now)) {
      return t("today.dayToday");
    }
    var yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
    if (sameDay(date, yesterday)) {
      return t("today.dayYesterday");
    }
    return pad2(date.getMonth() + 1) + "-" + pad2(date.getDate());
  }

  // Server order is kept inside a group; groups appear in the order their day
  // first shows up, so one local date never draws two bands.
  function groupByDay(items) {
    var groups = [];
    var index = Object.create(null);
    for (var i = 0; i < items.length; i++) {
      var item = items[i];
      var key = item.at ? localDayKey(item.at) : "unknown";
      var slot = index[key];
      if (slot === undefined) {
        slot = groups.length;
        index[key] = slot;
        groups.push({ key: key, at: item.at, entries: [] });
      }
      groups[slot].entries.push({ item: item, index: i });
    }
    return groups;
  }

  /* Template ------------------------------------------------------------- */

  function metaHTML(item) {
    var parts = [];
    if (item.unseen) {
      parts.push('<span class="mark" aria-hidden="true"></span>');
    }
    parts.push('<span class="num" data-meta="time">' + escape(time(item.updatedAt)) + "</span>");
    if (item.code) {
      parts.push('<span class="sep" aria-hidden="true">\u00b7</span>');
      parts.push('<span class="num" data-meta="code">' + escape(item.code) + "</span>");
    }
    return parts.join("");
  }

  function convertButton(index, format, scope) {
    var meta = CONVERT_FORMATS[format];
    return (
      '<button type="button" class="' + (scope === "detail" ? "btn-ghost" : "icon-btn") + '"' +
      ' data-action="convert" data-format="' + format + '"' +
      (scope === "detail" ? ' data-scope="detail"' : ' data-index="' + index + '"') +
      ' data-i18n-aria="' + meta.aria + '" aria-label="' + escape(t(meta.aria)) + '">' +
      app.icon(meta.icon, "icon-sm") +
      (scope === "detail" ? "<span>" + meta.label + "</span>" : "") +
      "</button>"
    );
  }

  function openButton(index) {
    return (
      '<button type="button" class="icon-btn" data-action="open-link"' +
      ' data-index="' + index + '" data-i18n-aria="aria.openNotice"' +
      ' aria-label="' + escape(t("aria.openNotice")) + '">' +
      app.icon("external", "icon-sm") +
      "</button>"
    );
  }

  function entryHTML(item, index) {
    var title = item.title || t("today.noTitle");
    // The tender star leads the title, the slot the bot's chat message uses for
    // the same marker. It is decorative here: the meta line still carries the
    // word that explains it.
    var flag = item.hasTenderCode
      ? '<span class="entry-flag" role="img" aria-label="' + escape(t("today.tagTender")) + '">' +
        app.icon("tender") +
        "</span>"
      : "";
    // One action per row. Converting to PDF or PNG is rare next to opening the
    // notice, and the sheet already offers it, so the list keeps the right edge
    // for the action readers actually take.
    return (
      '<article class="entry is-link" data-index="' + index + '">' +
      '<button type="button" class="entry-body" data-action="detail" data-index="' + index + '"' +
      ' aria-haspopup="dialog">' +
      '<span class="entry-lead">' + flag +
      '<span class="entry-title">' + escape(title) + "</span>" +
      "</span>" +
      '<span class="entry-meta">' + metaHTML(item) + "</span>" +
      "</button>" +
      (item.url ? openButton(index) : "") +
      "</article>"
    );
  }

  function bandContentHTML(key, at, count, stars) {
    var label = key === "unknown" ? "\u2014" : dayLabel(at);
    return (
      '<span class="day-band-label">' + escape(label) + "</span>" +
      '<span class="day-band-sep" aria-hidden="true">\u00b7</span>' +
      '<span class="day-band-count">' + escape(t("today.dayCount", { n: count })) + "</span>" +
      (stars > 0
        ? '<span class="day-band-stars num">' +
          escape(t("today.dayStars", { n: num(stars) })) +
          "</span>"
        : "")
    );
  }

  function bandHTML(key, at, count, stars) {
    return (
      '<div class="day-band" data-day="' + escape(key) + '" data-at="' + (at || 0) + '"' +
      ' data-count="' + count + '" data-stars="' + stars + '">' +
      bandContentHTML(key, at, count, stars) +
      "</div>"
    );
  }

  function dayBandHTML(group) {
    var stars = 0;
    for (var i = 0; i < group.entries.length; i++) {
      if (group.entries[i].item.hasTenderCode) {
        stars++;
      }
    }
    return bandHTML(group.key, group.at, group.entries.length, stars);
  }

  var TEMPLATE =
    '<div class="screen" data-role="screen">' +
    app.pageHeadHTML({
      titleKey: "today.title",
      hideCount: true,
      lead:
        '<button type="button" class="head-new num" data-slot="new-count" data-action="mark-seen"' +
        ' aria-label="' + escape(t("today.markSeen")) + '" hidden></button>',
      right:
        '<span class="page-time num" data-slot="updated"></span>' +
        '<button type="button" class="icon-btn" data-role="search-toggle"' +
        ' data-i18n-aria="aria.search" aria-label="' + escape(t("aria.search")) + '">' +
        app.icon("search") +
        "</button>",
      bar:
        '<div class="head-search" data-slot="search-mode" hidden>' +
        '<label class="search">' +
        app.icon("search", "icon-sm") +
        '<input type="search" data-role="search" data-i18n-ph="today.searchPh"' +
        ' data-i18n-aria="today.searchPh" aria-label="' + escape(t("today.searchPh")) + '"' +
        ' placeholder="' + escape(t("today.searchPh")) + '"' +
        ' autocomplete="off" autocapitalize="off" spellcheck="false" enterkeyhint="search" />' +
        '<button type="button" class="search-clear" data-role="search-clear" hidden' +
        ' data-i18n-aria="aria.clear" aria-label="' + escape(t("aria.clear")) + '">' +
        app.icon("close", "icon-sm") +
        "</button>" +
        "</label>" +
        '<button type="button" class="btn-text" data-role="search-cancel" data-i18n="common.cancel">' +
        escape(t("common.cancel")) +
        "</button>" +
        "</div>",
    }) +
    '<div class="range-band">' +
    '<div class="segmented is-compact" role="radiogroup" data-i18n-aria="aria.dateRange"' +
    ' aria-label="' + escape(t("aria.dateRange")) + '">' +
    rangeButton("today", true) +
    rangeButton("7d", false) +
    rangeButton("all", false) +
    "</div>" +
    '<span class="range-total">' +
    '<span class="num" data-slot="head-count"></span>' +
    '<span data-slot="head-unit"></span>' +
    "</span>" +
    "</div>" +
    '<div class="offline-bar" data-slot="offline" role="status" hidden>' +
    app.icon("offline", "icon-sm") +
    '<span data-i18n="today.offline">' +
    escape(t("today.offline")) +
    "</span>" +
    "</div>" +
    '<div data-slot="loading">' +
    '<p class="label state-label" role="status" data-i18n="common.loading">' +
    escape(t("common.loading")) +
    "</p>" +
    '<div class="sk-block" aria-hidden="true"><span class="sk w60"></span><span class="sk w40"></span></div>' +
    '<div class="sk-block" aria-hidden="true"><span class="sk w80"></span><span class="sk w40"></span></div>' +
    '<div class="sk-block" aria-hidden="true"><span class="sk w60"></span><span class="sk w40"></span></div>' +
    "</div>" +
    '<div class="inline-error" data-slot="error" role="alert" hidden>' +
    app.icon("alert") +
    '<div class="msg">' +
    '<span data-slot="error-msg"></span>' +
    '<span class="sub" data-slot="error-sub" hidden></span>' +
    "</div>" +
    '<button type="button" class="btn-ghost btn-sm" data-action="clear-search" hidden' +
    ' data-i18n="common.clearSearch">' + escape(t("common.clearSearch")) + "</button>" +
    '<button type="button" class="btn-ghost btn-sm" data-action="retry"' +
    ' data-i18n="common.retry">' + escape(t("common.retry")) + "</button>" +
    "</div>" +
    '<div class="empty-block" data-slot="empty" hidden>' +
    '<p class="empty-title" data-slot="empty-title"></p>' +
    '<p class="empty-note" data-slot="empty-note" hidden></p>' +
    '<div class="empty-actions" data-slot="empty-actions">' +
    '<button type="button" class="btn-ghost" data-action="empty-range" data-i18n="today.emptyRange">' +
    escape(t("today.emptyRange")) +
    "</button>" +
    '<button type="button" class="btn" data-action="empty-library" data-i18n="today.emptyLibrary">' +
    escape(t("today.emptyLibrary")) +
    "</button>" +
    "</div>" +
    "</div>" +
    '<div class="list" data-slot="list" hidden></div>' +
    '<div class="list-foot" data-slot="more" hidden>' +
    '<button type="button" class="btn-wide" data-action="load-more"' +
    ' data-i18n="today.loadMore">' + escape(t("today.loadMore")) + "</button>" +
    "</div>" +
    '<div class="scrim" data-slot="scrim" aria-hidden="true" hidden></div>' +
    '<div class="sheet" data-slot="detail" role="dialog" aria-modal="true"' +
    ' aria-labelledby="today-detail-title" hidden>' +
    '<div class="sheet-grab" aria-hidden="true"></div>' +
    '<div class="sheet-head">' +
    '<div>' +
    '<h2 class="sheet-title" id="today-detail-title" data-slot="detail-title"></h2>' +
    '<p class="sheet-kicker" data-slot="detail-kicker"></p>' +
    "</div>" +
    '<div class="sheet-head-actions">' +
    '<button type="button" class="icon-btn" data-action="reload-content"' +
    ' data-i18n-aria="aria.reloadContent" aria-label="' + escape(t("aria.reloadContent")) + '">' +
    app.icon("refresh", "icon-sm") +
    "</button>" +
    '<button type="button" class="icon-btn" data-action="close-detail"' +
    ' data-i18n-aria="aria.close" aria-label="' + escape(t("aria.close")) + '">' +
    app.icon("close") +
    "</button>" +
    "</div>" +
    "</div>" +
    '<dl class="field-list" data-slot="detail-fields" hidden></dl>' +
    '<div class="sheet-body notice-body" data-slot="detail-body">' +
    '<p class="label state-label" data-slot="detail-loading" data-i18n="today.contentLoading" hidden>' +
    escape(t("today.contentLoading")) +
    "</p>" +
    '<div class="inline-error" data-slot="detail-error" role="alert" hidden>' +
    app.icon("alert") +
    '<div class="msg"><span data-slot="detail-error-msg"></span></div>' +
    '<button type="button" class="btn-ghost btn-sm" data-action="retry-content"' +
    ' data-i18n="common.retry">' + escape(t("common.retry")) + "</button>" +
    "</div>" +
    '<div class="notice-text" data-slot="detail-text"></div>' +
    '<p class="notice-stale" data-slot="detail-stale" data-i18n="today.contentStale" hidden>' +
    escape(t("today.contentStale")) +
    "</p>" +
    "</div>" +
    '<div class="sheet-actions">' +
    '<button type="button" class="btn is-grow" data-action="open-notice"' +
    ' data-i18n="today.open">' + escape(t("today.open")) + "</button>" +
    convertButton(-1, "pdf", "detail") +
    convertButton(-1, "png", "detail") +
    "</div>" +
    "</div>" +
    "</div>";

  function rangeButton(range, active) {
    var key = "today.range." + range;
    return (
      '<button type="button" role="radio" data-action="range" data-range="' + range + '"' +
      (active ? ' class="is-active" aria-checked="true"' : ' aria-checked="false"') +
      ' data-i18n="' + key + '">' + escape(t(key)) + "</button>"
    );
  }

  function build(section) {
    section.innerHTML = TEMPLATE;

    return {
      view: section,
      screen: section.querySelector('[data-role="screen"]'),
      count: section.querySelector('[data-slot="head-count"]'),
      unit: section.querySelector('[data-slot="head-unit"]'),
      updated: section.querySelector('[data-slot="updated"]'),
      segmented: section.querySelector(".segmented"),
      rangeButtons: section.querySelectorAll("[data-action='range']"),
      search: section.querySelector('[data-role="search"]'),
      searchToggle: section.querySelector('[data-role="search-toggle"]'),
      searchMode: section.querySelector('[data-slot="search-mode"]'),
      searchCancel: section.querySelector('[data-role="search-cancel"]'),
      searchClear: section.querySelector('[data-role="search-clear"]'),
      head: section.querySelector(".page-head"),
      newCount: section.querySelector('[data-slot="new-count"]'),
      offline: section.querySelector('[data-slot="offline"]'),
      emptyNote: section.querySelector('[data-slot="empty-note"]'),
      emptyActions: section.querySelector('[data-slot="empty-actions"]'),
      emptyRange: section.querySelector('[data-action="empty-range"]'),
      fields: section.querySelector('[data-slot="detail-fields"]'),
      loading: section.querySelector('[data-slot="loading"]'),
      error: section.querySelector('[data-slot="error"]'),
      errorMsg: section.querySelector('[data-slot="error-msg"]'),
      errorSub: section.querySelector('[data-slot="error-sub"]'),
      errorClear: section.querySelector('[data-action="clear-search"]'),
      empty: section.querySelector('[data-slot="empty"]'),
      emptyTitle: section.querySelector('[data-slot="empty-title"]'),
      list: section.querySelector('[data-slot="list"]'),
      more: section.querySelector('[data-slot="more"]'),
      moreButton: section.querySelector("[data-action='load-more']"),
      scrim: section.querySelector('[data-slot="scrim"]'),
      detail: section.querySelector('[data-slot="detail"]'),
      detailTitle: section.querySelector('[data-slot="detail-title"]'),
      detailKicker: section.querySelector('[data-slot="detail-kicker"]'),
      detailClose: section.querySelector("[data-action='close-detail']"),
      detailLoading: section.querySelector('[data-slot="detail-loading"]'),
      detailError: section.querySelector('[data-slot="detail-error"]'),
      detailErrorMsg: section.querySelector('[data-slot="detail-error-msg"]'),
      detailText: section.querySelector('[data-slot="detail-text"]'),
      detailStale: section.querySelector('[data-slot="detail-stale"]'),
      detailReload: section.querySelector("[data-action='reload-content']"),
    };
  }

  function ensureDOM() {
    var section = document.getElementById("view-today");
    if (!section) {
      return null;
    }
    if (refs && refs.view === section) {
      return refs;
    }

    refs = build(section);
    refs.search.addEventListener("input", app.debounce(applySearch, SEARCH_DEBOUNCE_MS));
    refs.search.addEventListener("input", syncSearchClear);
    refs.searchToggle.addEventListener("click", toggleSearch);
    refs.searchCancel.addEventListener("click", cancelSearch);
    refs.searchClear.addEventListener("click", clearSearchInput);
    global.addEventListener("online", onOnline);
    global.addEventListener("offline", syncOffline);
    syncOffline();
    refs.screen.addEventListener("click", onClick);
    refs.detailText.addEventListener("click", onBodyClick);
    refs.scrim.addEventListener("click", closeDetail);

    if (!escapeWired) {
      document.addEventListener("keydown", onKeydown);
      escapeWired = true;
    }
    if (!leaveWired) {
      global.addEventListener("hashchange", onRouteChange);
      global.addEventListener("pagehide", function () {
        markSeen(true);
      });
      leaveWired = true;
    }

    syncSearchValue();
    syncRangeButtons();
    renderHead();
    return refs;
  }

  /* Rendering ------------------------------------------------------------ */

  function renderList() {
    if (!refs) {
      return;
    }
    var html = "";
    var groups = groupByDay(state.items);
    for (var g = 0; g < groups.length; g++) {
      html += dayBandHTML(groups[g]);
      for (var i = 0; i < groups[g].entries.length; i++) {
        html += entryHTML(groups[g].entries[i].item, groups[g].entries[i].index);
      }
    }
    refs.list.innerHTML = html;
    syncActionButtons();
  }

  function renderHead() {
    if (!refs) {
      return;
    }
    var shown = state.items.length;
    var count = state.total > shown ? state.total : shown;
    // Before the first page lands there is no count to show; an em dash keeps
    // the head from claiming "0 notices" while the request is still running.
    var placeholder = (state.loading || state.failed) && shown === 0;
    refs.count.textContent = placeholder ? "\u2014" : num(count);
    refs.unit.textContent = placeholder ? "" : plural("unit.notices", count);
    refs.updated.textContent = state.updatedAt
      ? t("today.updated", { time: time(state.updatedAt) })
      : "";

    // What arrived since the reader last opened the column. A page that is not
    // the whole history cannot count past what it fetched, so the badge says
    // "20+" rather than inventing an exact number.
    var unread = 0;
    for (var i = 0; i < state.items.length; i++) {
      if (state.items[i].unseen) {
        unread++;
      }
    }
    if (unread > 0) {
      // Another page means the count can only be a floor, whatever the mix of
      // seen and unseen rows on this one.
      var capped = state.nextOffset !== null;
      refs.newCount.textContent = t(capped ? "today.newCountMore" : "today.newCount", {
        n: num(unread),
      });
      // The visible count is the useful half of the name; the label adds what
      // tapping it does.
      refs.newCount.setAttribute(
        "aria-label",
        refs.newCount.textContent + " \u00b7 " + t("today.markSeen")
      );
      refs.newCount.hidden = false;
    } else {
      refs.newCount.textContent = "";
      refs.newCount.hidden = true;
    }
  }

  function renderStates() {
    if (!refs) {
      return;
    }

    // The skeleton is for the session's first load only; later queries keep the
    // previous answer on screen (dimmed) instead of blanking the column.
    var firstLoad = state.loading && !state.everLoaded && state.items.length === 0;
    var empty = !state.loading && !state.failed && state.loaded && state.items.length === 0;

    refs.loading.hidden = !firstLoad;
    refs.empty.hidden = !empty;
    refs.list.hidden = state.items.length === 0;
    refs.error.hidden = !state.failed;

    if (state.failed) {
      renderError();
    }
    if (empty) {
      renderEmpty();
    }
  }

  function renderError() {
    var rateLimited = state.errorStatus === 429;
    refs.errorMsg.textContent = rateLimited ? t("app.rateLimited") : t("today.loadFailed");

    // A failed refresh keeps the readable rows and says how old they are; a
    // first-load failure has nothing to name.
    var sub =
      state.items.length > 0 && state.updatedAt
        ? t("lib.stillShowing", { time: time(state.updatedAt) })
        : "";
    refs.errorSub.textContent = sub;
    refs.errorSub.hidden = !sub;
    // A failed search keeps the query in the field; clearing it is the other
    // way out besides retrying the same request.
    refs.errorClear.hidden = !state.q;
  }

  function renderEmpty() {
    var searching = Boolean(state.q);
    var noneAtAll = !searching && state.total === 0;
    var key = searching
      ? "today.emptyMatch"
      : noneAtAll
        ? "today.emptyNone"
        : RANGE_EMPTY_KEYS[state.range] || "today.empty";
    refs.emptyTitle.textContent = searching ? t(key, { q: state.q }) : t(key);

    // An empty state without an exit is a dead end, so the watchlist action
    // stays even when a search found nothing.
    refs.emptyNote.textContent = searching || noneAtAll ? "" : t("today.emptyNote");
    refs.emptyNote.hidden = searching || noneAtAll;
    // The 7-day shortcut only makes sense from the one-day range; the
    // watchlist entry is the one action that always applies.
    refs.emptyActions.hidden = false;
    refs.emptyRange.hidden = searching || state.range !== "today";
  }

  function renderMore() {
    if (!refs) {
      return;
    }

    var hasMore = state.nextOffset !== null && state.items.length > 0;
    refs.more.hidden = !hasMore;
    refs.moreButton.disabled = state.loading;
    refs.moreButton.setAttribute("aria-busy", state.loading ? "true" : "false");
    var remaining = Math.max(0, state.total - state.items.length);
    refs.moreButton.textContent = state.loading
      ? t("common.loading")
      : remaining > 0
        ? t("common.loadMoreLeft", { n: num(remaining) })
        : t("today.loadMore");
  }

  function renderAll() {
    renderHead();
    renderList();
    renderStates();
    renderMore();
  }

  function showSkeleton() {
    if (!refs) {
      return;
    }
    state.loading = true;
    state.failed = false;
    state.loaded = false;
    renderHead();
    renderStates();
    renderMore();
  }

  function syncSearchValue() {
    if (refs && refs.search.value !== state.q) {
      refs.search.value = state.q;
    }
  }

  function syncRangeButtons() {
    if (!refs) {
      return;
    }
    Array.prototype.forEach.call(refs.rangeButtons, function (button) {
      var active = button.getAttribute("data-range") === state.range;
      button.classList.toggle("is-active", active);
      button.setAttribute("aria-checked", active ? "true" : "false");
    });
  }

  /* Data loading --------------------------------------------------------- */

  function applyPage(payload, append, offset) {
    var rawItems = payload && payload.items;
    var incoming = [];

    if (rawItems && typeof rawItems.length === "number") {
      for (var i = 0; i < rawItems.length; i++) {
        var item = normalizeItem(rawItems[i]);
        if (item) {
          incoming.push(item);
        }
      }
    }

    if (!append) {
      state.items = [];
      state.seen = Object.create(null);
      markUnseen(incoming);
    }
    mergeItems(incoming);

    state.loaded = true;
    state.everLoaded = true;
    state.failed = false;
    state.errorStatus = 0;

    // The head reports the server's total so a partial page still tells the
    // truth about how much is there; the clock tells the reader how stale the
    // column is.
    state.total = payload && typeof payload.total === "number" ? payload.total : state.items.length;
    state.updatedAt = new Date().toISOString();

    var next = payload ? payload.nextOffset : null;
    // Only accept a cursor that actually moves forward, and never offer a
    // "Load more" that would fetch the page we just rendered again.
    if (typeof next === "number" && isFinite(next) && next > offset && incoming.length > 0) {
      state.nextOffset = next;
    } else {
      state.nextOffset = null;
    }
  }

  // A search keeps the rows it is replacing on screen; aria-busy is what says
  // they are the old answer, and the CSS dims them until the new page lands.
  function setListBusy(busy) {
    if (!refs) {
      return;
    }
    if (busy) {
      refs.list.setAttribute("aria-busy", "true");
    } else {
      refs.list.removeAttribute("aria-busy");
    }
  }

  function fetchPage(append) {
    if (!refs) {
      return Promise.resolve();
    }
    if (!app.state || !app.state.initData || !global.MagnetAPI) {
      // init() has not run yet; the router mounts this view again once it has,
      // and that mount is the one allowed to hit the network.
      return Promise.resolve();
    }

    var sequence = ++requestSeq;
    var offset = append && typeof state.nextOffset === "number" ? state.nextOffset : 0;

    state.loading = true;
    state.failed = false;
    state.errorStatus = 0;
    if (!append && state.items.length > 0) {
      setListBusy(true);
    }
    renderStates();
    renderMore();

    return global.MagnetAPI.notices({
      range: state.range,
      q: state.q,
      offset: offset,
      limit: PAGE_LIMIT,
    })
      .then(function (payload) {
        if (sequence !== requestSeq) {
          // A newer query owns the view now; this answer is stale noise.
          return;
        }
        state.loading = false;
        setListBusy(false);
        applyPage(payload, append, offset);
        renderAll();
      })
      .catch(function (err) {
        if (sequence !== requestSeq) {
          return;
        }
        state.loading = false;
        if (!append) {
          setListBusy(false);
        }

        if (append) {
          // Keep the rows already on screen and let the user retry the page
          // that failed; a toast is enough for an incremental load.
          renderMore();
          app.toast(t("today.loadMoreFailed"), "error");
          return;
        }

        state.failed = true;
        state.errorStatus = err && err.status ? err.status : 0;
        renderHead();
        renderStates();
        renderMore();
      });
  }

  function reload() {
    if (!refs) {
      return Promise.resolve();
    }

    // Keep the rows already on screen while the new query runs; only a cold
    // list has nothing to keep and may show the skeleton.
    var keep = state.items.length > 0;
    if (!keep) {
      state.items = [];
      state.seen = Object.create(null);
      state.total = 0;
      state.loaded = false;
    }
    state.nextOffset = null;
    state.failed = false;
    state.errorStatus = 0;

    // A new query can return different rows for the same notice (a re-pushed
    // body), so the session cache starts empty with the list.
    contentCache = Object.create(null);
    closeDetail();
    if (!keep) {
      renderList();
    }
    renderStates();
    renderMore();
    renderHead();

    return fetchPage(false);
  }

  // The page refreshes itself when the client brings it back to the foreground.
  // It keeps the rows and the open sheet: on failure the list stays readable
  // behind the inline error, which is why this does not call reload().
  function refresh() {
    if (!refs || state.loading || !app.nearTop(refs.screen)) {
      return Promise.resolve();
    }
    return fetchPage(false);
  }

  function loadMore() {
    if (!refs || state.loading || state.nextOffset === null) {
      return Promise.resolve();
    }
    return fetchPage(true);
  }

  /* Search mode ---------------------------------------------------------- */

  function setSearchMode(on) {
    if (!refs) {
      return;
    }
    state.searching = Boolean(on);
    if (refs.head) {
      refs.head.classList.toggle("is-searching", state.searching);
    }
    refs.searchMode.hidden = !state.searching;
    refs.searchToggle.setAttribute("aria-expanded", state.searching ? "true" : "false");
    syncSearchClear();

    if (state.searching) {
      refs.search.focus();
    } else if (typeof refs.searchToggle.focus === "function") {
      refs.searchToggle.focus();
    }
  }

  function toggleSearch() {
    setSearchMode(!state.searching);
  }

  // Cancelling discards the query: the reader asked for the column back, not
  // for a filter to stay parked behind a hidden field.
  function cancelSearch() {
    if (!refs) {
      return;
    }
    setSearchMode(false);
    if (state.q) {
      state.q = "";
      syncSearchValue();
      reload();
    }
  }

  function clearSearchInput() {
    if (!refs) {
      return;
    }
    refs.search.value = "";
    syncSearchClear();
    refs.search.focus();
    applySearch();
  }

  // The error bar's second exit: drop the query even when the field and the
  // failed request no longer agree, and retry the unfiltered list.
  function clearSearchFromError() {
    if (!refs) {
      return;
    }
    state.q = "";
    syncSearchValue();
    syncSearchClear();
    reload();
    if (state.searching) {
      refs.search.focus();
    }
  }

  function syncSearchClear() {
    if (!refs) {
      return;
    }
    refs.searchClear.hidden = !refs.search.value;
  }

  /* Offline -------------------------------------------------------------- */

  function syncOffline() {
    if (!refs) {
      return;
    }
    var offline = Boolean(global.navigator && global.navigator.onLine === false);
    refs.offline.hidden = !offline;
  }

  function onOnline() {
    syncOffline();
    refresh();
  }

  /* Detail fields -------------------------------------------------------- */

  // The host is what the reader needs when checking a notice against the
  // portal it came from; the full URL is already on the sheet's primary action.
  function hostOf(url) {
    var match = /^[a-z][a-z0-9+.-]*:\/\/([^/?#]+)/i.exec(String(url || ""));
    return match ? match[1] : "";
  }

  function renderFields(item) {
    if (!refs || !refs.fields) {
      return;
    }

    var rows = [];
    if (item.code) {
      rows.push([t("today.fieldCode"), item.code, true]);
    }
    if (item.updatedAt) {
      rows.push([t("today.fieldPublished"), dateTime(item.updatedAt), false]);
    }
    var host = hostOf(item.url);
    if (host) {
      rows.push([t("today.fieldSource"), host, true]);
    }
    if (item.hasTenderCode) {
      rows.push([t("today.fieldFlag"), t("today.tagTender"), false]);
    }

    var html = "";
    for (var i = 0; i < rows.length; i++) {
      html +=
        '<div class="field-row">' +
        '<dt class="field-key">' + escape(rows[i][0]) + "</dt>" +
        '<dd class="field-value">' + escape(rows[i][1]) + "</dd>" +
        (rows[i][2]
          ? '<button type="button" class="icon-btn field-copy" data-action="copy"' +
            ' data-copy="' + escape(rows[i][1]) + '"' +
            ' data-i18n-aria="aria.copy" aria-label="' + escape(t("aria.copy")) + '">' +
            app.icon("copy", "icon-sm") +
            "</button>"
          : '<span aria-hidden="true"></span>') +
        "</div>";
    }

    refs.fields.innerHTML = html;
    refs.fields.hidden = rows.length === 0;
  }

  // Clipboard access is refused in some webviews, so the fallback keeps the
  // action working instead of showing a button that never responds.
  function copyText(value) {
    if (global.navigator && global.navigator.clipboard && global.navigator.clipboard.writeText) {
      return global.navigator.clipboard.writeText(value);
    }
    return new Promise(function (resolve, reject) {
      try {
        var field = document.createElement("textarea");
        field.value = value;
        field.setAttribute("readonly", "");
        field.className = "copy-shuttle";
        document.body.appendChild(field);
        field.select();
        var copied = document.execCommand("copy");
        document.body.removeChild(field);
        if (copied) {
          resolve();
        } else {
          reject(new Error("copy refused"));
        }
      } catch (err) {
        reject(err);
      }
    });
  }

  function copyField(value) {
    var text = String(value || "");
    if (!text) {
      return;
    }
    copyText(text).then(
      function () {
        app.toast(t("today.copied"), "ok");
      },
      function () {
        app.toast(t("today.copyFailed"), "error");
      }
    );
  }

  /* Search and range ----------------------------------------------------- */

  function applySearch() {
    if (!refs) {
      return;
    }
    var value = String(refs.search.value || "").trim();
    if (value === state.q) {
      return;
    }
    state.q = value;
    reload();
  }

  function setRange(range) {
    if (!refs || RANGES.indexOf(range) === -1 || range === state.range) {
      return;
    }
    state.range = range;
    syncRangeButtons();
    reload();
  }

  /* Detail sheet --------------------------------------------------------- */

  function detailMeta(item) {
    var parts = [dateTime(item.updatedAt)];
    if (item.code) {
      parts.push(item.code);
    }
    if (item.hasTenderCode) {
      parts.push(t("today.tagTender"));
    }
    return parts.filter(Boolean).join(" \u00b7 ");
  }

  function openDetail(index) {
    var item = state.items[index];
    if (!refs || !item) {
      return;
    }

    state.detailIndex = index;
    state.lastFocus = document.activeElement;

    refs.detailTitle.textContent = item.title || t("today.noTitle");
    refs.detailKicker.textContent = detailMeta(item);
    renderFields(item);
    syncActionButtons();

    refs.scrim.hidden = false;
    refs.detail.hidden = false;

    if (typeof refs.detailClose.focus === "function") {
      refs.detailClose.focus();
    }
    app.setBackgroundInert(true, refs.detail);

    // A notice without a URL has nothing to open, so the sheet stays a summary
    // instead of offering actions that can only fail.
    refs.detailReload.disabled = !item.url;
    if (item.url) {
      loadContent(item.url, false);
    } else {
      // No URL means no body: clear whatever the previous sheet was showing
      // instead of leaving another notice's text under this title.
      state.contentSeq++;
      state.contentStatus = "idle";
      state.contentHTML = "";
      state.contentStale = false;
      renderContent();
    }
  }

  function closeDetail() {
    if (!refs || refs.detail.hidden) {
      return;
    }
    var returnTo = state.lastFocus;

    state.detailIndex = -1;
    state.lastFocus = null;
    // Bumping the sequence orphans any in-flight answer: it must not paint a
    // body over the closed or next sheet.
    state.contentSeq++;
    state.contentStatus = "idle";
    refs.detail.hidden = true;
    refs.scrim.hidden = true;
    app.setBackgroundInert(false);

    if (returnTo && typeof returnTo.focus === "function") {
      try {
        returnTo.focus({ preventScroll: true });
      } catch (err) {
        returnTo.focus();
      }
    }
  }

  /* Full text ------------------------------------------------------------ */

  /*
   * Fetches one notice's body. force=true is the sheet's reload button: it asks
   * the server to re-fetch the original page, and a failure keeps whatever text
   * is already on screen (the server answers the stored copy marked stale in
   * that case, so the reader sees the old body instead of an empty pane).
   */
  function loadContent(url, force) {
    if (!refs) {
      return Promise.resolve();
    }
    if (!force && contentCache[url]) {
      state.contentStatus = "ready";
      state.contentHTML = contentCache[url];
      state.contentStale = false;
      renderContent();
      return Promise.resolve();
    }
    if (!global.MagnetAPI || typeof global.MagnetAPI.noticeContent !== "function") {
      state.contentStatus = "failed";
      renderContent();
      return Promise.resolve();
    }

    var sequence = ++state.contentSeq;
    state.contentStatus = "loading";
    // A forced refresh keeps the copy it already has on screen, so a failure
    // still leaves something readable; a first load starts from empty.
    if (!force) {
      state.contentHTML = "";
    }
    state.contentStale = false;
    renderContent();

    return global.MagnetAPI.noticeContent(url, force)
      .then(function (payload) {
        if (sequence !== state.contentSeq) {
          return;
        }
        var html = payload && typeof payload.html === "string" ? payload.html : "";
        if (!html) {
          state.contentStatus = "failed";
        } else {
          state.contentStatus = "ready";
          state.contentHTML = html;
          state.contentStale = Boolean(payload && payload.stale);
          contentCache[url] = html;
        }
        renderContent();
      })
      .catch(function (err) {
        if (sequence !== state.contentSeq) {
          return;
        }
        // A failed refresh keeps the body it was showing and says so; a first
        // load has nothing, so it reports the failure instead.
        if (state.contentHTML) {
          state.contentStatus = "ready";
          state.contentStale = true;
        } else {
          state.contentStatus = "failed";
        }
        if (err && err.status === 429) {
          app.toast(t("app.rateLimited"), "error");
        }
        renderContent();
      });
  }

  function renderContent() {
    if (!refs) {
      return;
    }

    var loading = state.contentStatus === "loading";
    var failed = state.contentStatus === "failed";
    var ready = state.contentStatus === "ready";
    // A forced refresh keeps the readable copy on screen: only a first load has
    // an empty pane, so the spinner must not hide text that is still valid.
    var hasText = state.contentHTML !== "";

    refs.detailLoading.hidden = !loading || hasText;
    refs.detailError.hidden = !failed;
    refs.detailText.hidden = !ready && !hasText;
    refs.detailStale.hidden = !(hasText && state.contentStale);
    refs.detailReload.disabled = loading;

    if (failed) {
      refs.detailErrorMsg.textContent = t("today.contentFailed");
    }
    // The body is produced by the server's whitelist sanitizer (scripts,
    // handlers and styles removed, links resolved and restricted to http(s)),
    // so it is the one place this view assigns markup instead of text.
    if (hasText && refs.detailText.innerHTML !== state.contentHTML) {
      refs.detailText.innerHTML = state.contentHTML;
    }
  }

  function openItemLink(index) {
    var item = state.items[index];
    if (!item || !item.url) {
      return;
    }
    app.openLink(item.url);
  }

  function indexFrom(node) {
    var index = parseInt(node.getAttribute("data-index"), 10);
    if (isNaN(index) || index < 0 || index >= state.items.length) {
      return -1;
    }
    return index;
  }

  /* Conversion ----------------------------------------------------------- */

  function conversionKey(url, format) {
    return format + "\u0000" + url;
  }

  function isConverting(url, format) {
    return Boolean(url) && Boolean(converting[conversionKey(url, format)]);
  }

  /*
   * Applies the in-flight set to every rendered action button. Both the list
   * and the sheet are covered: a card may be re-rendered by pagination or a
   * search while its conversion is still running, and the sheet converts the
   * notice it is showing.
   */
  function syncActionButtons() {
    if (!refs) {
      return;
    }

    var buttons = refs.view.querySelectorAll(
      'button[data-action="convert"], button[data-action="open-link"], button[data-action="open-notice"]'
    );
    for (var i = 0; i < buttons.length; i++) {
      var button = buttons[i];
      // The sheet's buttons act on the notice the sheet is showing, never on a
      // list index that a re-render may have moved.
      var inSheet =
        button.getAttribute("data-scope") === "detail" ||
        button.getAttribute("data-action") === "open-notice";
      var item = inSheet
        ? state.items[state.detailIndex]
        : state.items[parseInt(button.getAttribute("data-index"), 10)];

      var blocked = !item || !item.url;
      if (!blocked && button.getAttribute("data-action") === "convert") {
        blocked = isConverting(item.url, button.getAttribute("data-format"));
      }
      button.disabled = blocked;
    }
  }

  // Same markup as app.toast, but with the lifetime the conversion flow asks
  // for. Returns the node so the pending prompt can be retired early.
  function timedToast(message, kind, ttl) {
    var container = document.getElementById("toasts") || document.body;
    var el = element("div", "toast is-" + kind);
    el.setAttribute("role", "status");
    el.textContent = message;
    container.appendChild(el);

    global.setTimeout(function () {
      if (el.parentNode) {
        el.parentNode.removeChild(el);
      }
    }, ttl);

    return el;
  }

  function retireToast(el) {
    if (el && el.parentNode) {
      el.parentNode.removeChild(el);
    }
  }

  function conversionErrorText(err) {
    var status = err && err.status;
    if (status === 429) {
      return t("app.rateLimited");
    }
    if (status === 403) {
      return t("today.convertUnavailable");
    }
    return t("today.convertFailed");
  }

  /*
   * Submits one conversion. The bot sends the file to the chat, so there is
   * nothing to poll: the app acknowledges the submission and then forgets it.
   * The button is disabled for the whole flight, and the pair (notice, format)
   * is de-duplicated so a double tap cannot submit twice.
   */
  function startConversion(index, format) {
    var item = state.items[index];
    if (!item || !item.url || !CONVERT_FORMATS[format] || !global.MagnetAPI) {
      return;
    }

    var key = conversionKey(item.url, format);
    if (converting[key]) {
      return;
    }

    var meta = CONVERT_FORMATS[format];
    converting[key] = true;
    syncActionButtons();

    var pending = timedToast(t("today.converting"), "info", CONVERT_PENDING_TOAST_MS);

    var request;
    try {
      request = global.MagnetAPI.convert(item.url, format);
    } catch (err) {
      finishConversion(key, pending);
      app.toast(conversionErrorText(err), "error");
      return;
    }

    request.then(
      function () {
        finishConversion(key, pending);
        timedToast(meta.label + " " + t("today.sent"), "success", CONVERT_DONE_TOAST_MS);
      },
      function (err) {
        finishConversion(key, pending);
        app.toast(conversionErrorText(err), "error");
      }
    );
  }

  function finishConversion(key, pendingToast) {
    delete converting[key];
    syncActionButtons();
    retireToast(pendingToast);
  }

  /* Events --------------------------------------------------------------- */

  function onRouteChange() {
    var route = String(global.location.hash || "")
      .replace(/^#\/?/, "")
      .replace(/\/+$/, "");
    if (route !== VIEW) {
      markSeen(true);
      // The sheet lives inside this view; leaving with it open would keep the
      // rest of the shell inert after the section is hidden.
      closeDetail();
    }
  }

  // Walks up to the nearest element carrying `attribute`, stopping at the view
  // root so a stray attribute elsewhere in the shell is never honoured.
  function closest(node, attribute) {
    var current = node;
    while (current && current !== refs.view) {
      if (current.nodeType === 1 && current.getAttribute(attribute)) {
        return current;
      }
      current = current.parentNode;
    }
    return null;
  }

  function onClick(event) {
    if (!refs) {
      return;
    }

    var action = closest(event.target, "data-action");
    if (!action) {
      return;
    }

    var name = action.getAttribute("data-action");

    if (name === "mark-seen") {
      markSeen();
      return;
    }
    if (name === "clear-search") {
      clearSearchFromError();
      return;
    }
    if (name === "range") {
      setRange(action.getAttribute("data-range"));
      return;
    }
    if (name === "load-more") {
      loadMore();
      return;
    }
    if (name === "retry") {
      reload();
      return;
    }
    if (name === "detail") {
      openDetail(indexFrom(action));
      return;
    }
    if (name === "open-link") {
      openItemLink(indexFrom(action));
      return;
    }
    if (name === "open-notice") {
      openItemLink(state.detailIndex);
      return;
    }
    if (name === "convert") {
      // The sheet has no per-card index: it always converts the notice it is
      // showing.
      var noticeIndex =
        action.getAttribute("data-scope") === "detail" ? state.detailIndex : indexFrom(action);
      startConversion(noticeIndex, action.getAttribute("data-format"));
      return;
    }
    if (name === "reload-content" || name === "retry-content") {
      var current = state.items[state.detailIndex];
      if (current && current.url) {
        loadContent(current.url, name === "reload-content");
      }
      return;
    }
    if (name === "close-detail") {
      closeDetail();
      return;
    }
    if (name === "copy") {
      copyField(action.getAttribute("data-copy"));
      return;
    }
    if (name === "empty-range") {
      setSearchMode(false);
      setRange("7d");
      return;
    }
    if (name === "empty-library") {
      app.go("library");
      return;
    }
  }

  /*
   * Links inside a notice body stay in the app's hands: navigating the WebView
   * away from the Mini App would leave the reader with no way back, and only
   * https targets are opened (the sanitizer already dropped everything else).
   */
  function onBodyClick(event) {
    var link = closest(event.target, "href");
    if (!link) {
      return;
    }
    // Any anchor is intercepted: letting the WebView follow one would leave the
    // Mini App and there is no back affordance inside Telegram. The sanitizer
    // already dropped non-http(s) targets, and only https is opened here.
    event.preventDefault();
    var href = link.getAttribute("href") || "";
    if (/^https:\/\//i.test(href)) {
      app.openLink(href);
    }
  }

  function onKeydown(event) {
    var key = event.key || "";
    if (key === "Tab" && refs && !refs.detail.hidden) {
      app.trapFocus(refs.detail, event);
      return;
    }
    if (key !== "Escape" && key !== "Esc") {
      return;
    }
    // Escape leaves search before it closes a sheet: the shallowest layer that
    // is open is the one the key dismisses.
    if (refs && state.searching) {
      event.preventDefault();
      cancelSearch();
      return;
    }
    if (!refs || refs.detail.hidden) {
      return;
    }
    event.preventDefault();
    closeDetail();
  }

  /* Language ------------------------------------------------------------- */

  function syncRowText() {
    var rows = refs.list.querySelectorAll("article.entry");
    for (var i = 0; i < rows.length; i++) {
      var row = rows[i];
      var index = parseInt(row.getAttribute("data-index"), 10);
      var item = state.items[index];
      if (!item) {
        continue;
      }

      // Only the title node is rewritten: the star beside it is structure, and
      // replacing the lead's textContent would erase it.
      var title = row.querySelector(".entry-title");
      if (title) {
        title.textContent = item.title || t("today.noTitle");
      }
      setText(row, '[data-meta="time"]', time(item.updatedAt));
      setText(row, '[data-meta="code"]', item.code);
    }
  }

  // Day labels are language-dependent, so a switch rewrites their text without
  // rebuilding the list (focus and scroll stay where the reader left them).
  function syncBandText() {
    var bands = refs.list.querySelectorAll(".day-band");
    for (var i = 0; i < bands.length; i++) {
      var band = bands[i];
      band.innerHTML = bandContentHTML(
        band.getAttribute("data-day"),
        Number(band.getAttribute("data-at")) || 0,
        Number(band.getAttribute("data-count")) || 0,
        Number(band.getAttribute("data-stars")) || 0
      );
    }
  }

  function syncDetailText() {
    var item = state.items[state.detailIndex];
    if (!item) {
      return;
    }
    refs.detailTitle.textContent = item.title || t("today.noTitle");
    refs.detailKicker.textContent = detailMeta(item);
  }

  function setText(root, selector, value) {
    var node = root.querySelector(selector);
    if (node) {
      node.textContent = value;
    }
  }

  // Rewrites only the text this view owns; the shell has already applied the
  // static data-i18n nodes, and nothing here rebuilds the list.
  function onLang() {
    if (!refs) {
      return;
    }
    renderHead();
    renderStates();
    renderMore();
    syncRowText();
    syncBandText();
    syncDetailText();
    // The field list is built from data, so an open sheet needs its keys and its
    // dates rewritten; the static labels are data-i18n nodes the shell updates.
    if (refs.detail && !refs.detail.hidden) {
      var open = state.items[state.detailIndex];
      if (open) {
        renderFields(open);
      }
    }
    renderContent();
  }

  /* View lifecycle ------------------------------------------------------- */

  function needsReload() {
    if (!state.loaded || state.failed) {
      return true;
    }
    // core.js clears the flag just before calling mount(), so this normally
    // reads false; it still covers an explicit invalidate that lands between
    // two renders (and a future core that stops clearing the flag first).
    return typeof app.state.isStale === "function" && app.state.isStale(VIEW);
  }

  /**
   * Mount is called on every route activation and must be cheap when nothing
   * changed: re-render from memory, and only hit /api/v1/notices when this view
   * still owes a first page, the last attempt failed, or it was invalidated.
   */
  function mount() {
    if (!ensureDOM()) {
      return;
    }

    syncSearchValue();
    syncRangeButtons();

    // Returning to the tab with a sheet open should show the list, not a stale
    // dialog over a fresh render.
    closeDetail();

    if (!app.state || !app.state.initData) {
      // registerView() mounts once before core.init() has authenticated; that
      // call may only draw the skeleton.
      showSkeleton();
      return;
    }

    if (needsReload()) {
      reload();
      return;
    }

    renderAll();
  }

  app.registerView(VIEW, { mount: mount, onLang: onLang, onResume: refresh });
})(window);
