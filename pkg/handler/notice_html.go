package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/go-resty/resty/v2"

	"github.com/gythialy/magnet/pkg/dal"
	"github.com/gythialy/magnet/pkg/model"
	"github.com/gythialy/magnet/pkg/utils"
)

const (
	// noticeHTMLResolveTimeout bounds the cache/API lookup before submission;
	// it stays outside the 30s Gotenberg window so a slow API cannot starve it.
	noticeHTMLResolveTimeout = 15 * time.Second
	// noticeHTMLLookupDays covers the 30-day cache retention: a login-gated
	// notice converted near the end of its life is no longer in the 1-day crawl.
	noticeHTMLLookupDays = 30
	// noticeHTMLMaxPages caps the API scan so a missing notice cannot page
	// through the whole 30-day window inside one conversion.
	noticeHTMLMaxPages = 50
	// noticeCSSMaxBytes caps one downloaded stylesheet: a notice page needs a
	// handful of small site stylesheets, and an unbounded read would let one
	// bad URL stall the conversion.
	noticeCSSMaxBytes = 2 << 20
	// noticeCSSMaxFiles caps how many stylesheets ride along: the real page
	// links about eighteen, and more than that is a page we cannot faithfully
	// rebuild anyway.
	noticeCSSMaxFiles = 32
)

// loginNoticePattern matches the placeholder the notice server shows instead
// of the body. A bare "登录" also matches the nav-bar button on every page.
var loginNoticePattern = regexp.MustCompile(`用户\s*登录\s*后\s*显示\s*完整\s*信息`)

// loginBodySelectors is the container search order for the placeholder block.
// Unlike utils' export list it stops before body: replacing body's children
// would discard the very chrome this path exists to keep.
var loginBodySelectors = []string{
	"div.pdfcontent",
	"div.info-content",
	"div.article-content",
	"div.TRS_Editor",
	"div#zoom",
	"div.content",
	"div#content",
	"article",
	"main",
}

// isLoginGatedNoticeBody reports whether a page body is the login placeholder
// rather than the notice, by its full placeholder wording.
func isLoginGatedNoticeBody(text string) bool {
	return loginNoticePattern.MatchString(text)
}

// loginGatedNoticeBody returns assembly-ready body content only when
// signalText is the login placeholder. Raw API content wins when the caller
// already has it, because its inline styles are what make the replaced page
// match a plain URL conversion; sanitizing it here is only a validity check
// and logging. The cached path returns the sanitized fragment the Mini App
// stored, which the site stylesheet then has to style on its own.
func (c *BotContext) loginGatedNoticeBody(noticeURL, signalText, rawContent string) string {
	if !isLoginGatedNoticeBody(signalText) {
		return ""
	}
	if rawContent != "" && !isLoginGatedNoticeBody(rawContent) {
		if _, err := utils.SanitizeNoticeFragment(rawContent, c.baseURL()); err != nil {
			c.Logger.Debug().Err(err).Str("url", noticeURL).Msg("sanitize notice body failed; using raw for assembly")
		}
		return rawContent
	}
	body, err := c.cachedNoticeHTML(noticeURL)
	if err == nil {
		return body
	}
	if !errors.Is(err, dal.ErrNoticeContentMissing) {
		c.Logger.Debug().Err(err).Str("url", noticeURL).Msg("read cached notice body failed")
	}
	c.Logger.Debug().Str("url", noticeURL).Msg("no notice body available; converting url")
	return ""
}

// noticeBodyText flattens a fetched page to text: the placeholder may be split
// across tags, so markup must not hide it from the check above.
func noticeBodyText(doc *goquery.Document) string {
	if doc == nil {
		return ""
	}
	return doc.Find("body").Text()
}

// hiddenClassNames are the classes that hide an element without an inline
// style. The list stays narrow on purpose: only widely used "hidden" markers
// are stripped, never a site class that merely contains the word.
var hiddenClassNames = map[string]bool{
	"layui-hide": true,
	"hidden":     true,
}

// revealLoginGatedPageHTML turns an already fetched login-gated page into the
// page a logged-in browser shows, ready for the HTML form: the login tip
// node and the inline script that toggles it are removed, the body container
// (and its ancestors) stop hiding the notice, and the page's own
// stylesheets are downloaded from the same host to ride along as assets.
// The page's markup is the authority — its body container already carries
// the full notice with inline styles — so fallbackBody (cache/API content)
// is inserted only when the page body is empty or is the placeholder
// itself. doc is consumed (mutated). It reports false when no body
// container or placeholder block can be located and no usable fallback was
// supplied, leaving the caller to convert the URL instead. No credentials
// are involved: only visibility is corrected, nothing is authenticated.
func revealLoginGatedPageHTML(ctx context.Context, doc *goquery.Document, fallbackBody, noticeURL, baseURL string, logger *utils.Logger) (string, []noticeAsset, bool) {
	if doc == nil {
		return "", nil, false
	}
	// Remove the gate before judging the body: the tip's own wording would
	// otherwise taint a container that also holds the real notice.
	doc.Find("#loginTips").Remove()
	removeLoginGateScripts(doc)

	container := findNoticeBodyContainer(doc)
	target := container
	if !hasUsableNoticeBody(container) {
		// The fetched page carries no body of its own; only now does the
		// cache/API fallback earn its place.
		if strings.TrimSpace(fallbackBody) == "" {
			return "", nil, false
		}
		if target.Length() == 0 {
			target = findLoginPlaceholder(doc)
		}
		if target.Length() == 0 {
			return "", nil, false
		}
		target.SetHtml(absolutizeFragment(contentFragmentInner(fallbackBody), noticeURL, baseURL))
	}
	revealContainer(doc, container, target)

	// Absolutize first so the CSS collector sees final same-host URLs; the
	// downloadable ones then trade their href for the attached file name.
	absolutizeDocument(doc, noticeURL, baseURL)
	assets := collectNoticeCSS(ctx, doc, noticeURL, logger)

	htmlSel := doc.Find("html").First()
	if htmlSel.Length() == 0 {
		return "", nil, false
	}
	out, err := goquery.OuterHtml(htmlSel)
	if err != nil {
		return "", nil, false
	}
	return out, assets, true
}

// findNoticeBodyContainer locates the notice body container: the first known
// container holding real text, else the first known container at all (the
// fallback insertion point). Selectors that merely wrap the page chrome
// (article/main) come last, so a real body container always wins.
func findNoticeBodyContainer(doc *goquery.Document) *goquery.Selection {
	for _, selector := range loginBodySelectors {
		found := doc.Find(selector).FilterFunction(func(_ int, s *goquery.Selection) bool {
			return hasUsableNoticeText(s.Text())
		}).First()
		if found.Length() > 0 {
			return found
		}
	}
	for _, selector := range loginBodySelectors {
		if found := doc.Find(selector).First(); found.Length() > 0 {
			return found
		}
	}
	return &goquery.Selection{}
}

// hasUsableNoticeText reports whether container text is a notice rather than
// the login placeholder or nothing at all.
func hasUsableNoticeText(text string) bool {
	return strings.TrimSpace(text) != "" && !isLoginGatedNoticeBody(text)
}

func hasUsableNoticeBody(container *goquery.Selection) bool {
	return container != nil && container.Length() > 0 && hasUsableNoticeText(container.Text())
}

// pageHasUsableNoticeBody reports whether the fetched page already carries
// its full notice, in which case no cache/API lookup is needed at all. The
// login tip is a sibling of the body container, so its wording does not
// taint the container text on the real site shape.
func pageHasUsableNoticeBody(doc *goquery.Document) bool {
	if doc == nil {
		return false
	}
	return hasUsableNoticeBody(findNoticeBodyContainer(doc))
}

// revealContainer unhides the body container (or the fallback insertion
// target) and every ancestor, plus #content when it is not the container:
// the gate script hides #content by id, so that element must be revealed
// even when a wrapping container was chosen instead.
func revealContainer(doc *goquery.Document, container, target *goquery.Selection) {
	revealed := target
	if revealed == nil || revealed.Length() == 0 {
		revealed = container
	}
	if revealed != nil && revealed.Length() > 0 {
		revealElementAndAncestors(revealed)
	}
	if content := doc.Find("#content").First(); content.Length() > 0 {
		revealElementAndAncestors(content)
	}
}

func revealElementAndAncestors(sel *goquery.Selection) {
	revealElement(sel)
	sel.Parents().Each(func(_ int, s *goquery.Selection) {
		revealElement(s)
	})
}

// revealElement lifts one element's hiding: a display:none declaration is
// dropped from its inline style (the rest of the style survives), the hidden
// attribute goes, and known hiding classes are removed from its class list.
func revealElement(sel *goquery.Selection) {
	if style, ok := sel.Attr("style"); ok {
		if cleaned := withoutDisplayNone(style); cleaned != style {
			if strings.TrimSpace(cleaned) == "" {
				sel.RemoveAttr("style")
			} else {
				sel.SetAttr("style", cleaned)
			}
		}
	}
	sel.RemoveAttr("hidden")
	if class, ok := sel.Attr("class"); ok {
		fields := strings.Fields(class)
		kept := fields[:0]
		changed := false
		for _, name := range fields {
			if hiddenClassNames[name] {
				changed = true
				continue
			}
			kept = append(kept, name)
		}
		if changed {
			if len(kept) == 0 {
				sel.RemoveAttr("class")
			} else {
				sel.SetAttr("class", strings.Join(kept, " "))
			}
		}
	}
}

// withoutDisplayNone drops display:none declarations from an inline style,
// keeping every other declaration byte-for-byte (trimmed). An !important
// display:none is dropped too.
func withoutDisplayNone(style string) string {
	decls := strings.Split(style, ";")
	kept := decls[:0]
	for _, decl := range decls {
		key, value, found := strings.Cut(decl, ":")
		if found && strings.EqualFold(strings.TrimSpace(key), "display") &&
			strings.Contains(strings.ToLower(value), "none") {
			continue
		}
		kept = append(kept, decl)
	}
	return strings.Trim(strings.Join(kept, ";"), " ;")
}

// removeLoginGateScripts deletes the inline scripts that would re-hide the
// revealed page inside Gotenberg, where no access_token cookie exists and
// the page script would flip the visibility straight back. External scripts
// (jquery and friends) stay: they carry no gate decision of their own, and
// the DOM is already fixed before they run.
func removeLoginGateScripts(doc *goquery.Document) {
	doc.Find("script").Each(func(_ int, s *goquery.Selection) {
		if strings.TrimSpace(s.AttrOr("src", "")) != "" {
			return
		}
		if isLoginGateScript(s.Text()) {
			s.Remove()
		}
	})
}

// isLoginGateScript classifies one inline script body. A script is dropped
// when it names the login tip, when it toggles the body container's
// visibility, or when it rewrites the document while loading — such a
// script could undo the reveal after the fact. Unrelated inline scripts are
// kept, so page behaviour the notice does not depend on still runs.
func isLoginGateScript(text string) bool {
	if strings.Contains(text, "loginTips") {
		return true
	}
	mentionsContent := strings.Contains(text, "#content") || strings.Contains(text, ".content")
	toggles := strings.Contains(text, ".hide(") || strings.Contains(text, ".show(") ||
		strings.Contains(text, ".hide()") || strings.Contains(text, ".show()")
	if mentionsContent && toggles {
		return true
	}
	return strings.Contains(text, "document.write")
}

// findLoginPlaceholder locates the block carrying the placeholder wording:
// the first known body container whose text matches, else the shortest-text
// element that still matches (never html/body, whose replacement would erase
// the page chrome this path preserves).
func findLoginPlaceholder(doc *goquery.Document) *goquery.Selection {
	for _, selector := range loginBodySelectors {
		found := doc.Find(selector).FilterFunction(func(_ int, s *goquery.Selection) bool {
			return isLoginGatedNoticeBody(s.Text())
		}).First()
		if found.Length() > 0 {
			return found
		}
	}

	var best *goquery.Selection
	bestLen := -1
	doc.Find("*").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		switch s.Get(0).Data {
		case "html", "head", "body", "title", "script", "style":
			return true
		}
		text := s.Text()
		if !isLoginGatedNoticeBody(text) {
			return true
		}
		if bestLen == -1 || len(text) < bestLen {
			best, bestLen = s, len(text)
		}
		return true
	})
	if best != nil {
		return best
	}
	return &goquery.Selection{}
}

// contentFragmentInner reduces fetched body content to the markup to insert:
// content that arrives wrapped in a body container contributes only its
// inner HTML, so insertion never nests a second container. Scripts are
// dropped for the same reason as in revealLoginGatedPageHTML.
func contentFragmentInner(contentHTML string) string {
	fragDoc, err := goquery.NewDocumentFromReader(strings.NewReader(contentHTML))
	if err != nil {
		return contentHTML
	}
	fragDoc.Find("script").Remove()
	for _, selector := range loginBodySelectors {
		if match := fragDoc.Find(selector).First(); match.Length() > 0 {
			if inner, err := match.Html(); err == nil {
				return inner
			}
		}
	}
	if body := fragDoc.Find("body").First(); body.Length() > 0 {
		if inner, err := body.Html(); err == nil {
			return inner
		}
	}
	return contentHTML
}

// absolutizeFragment resolves relative href/src in an inserted fragment
// against the page URL, returning the fragment's inner markup.
func absolutizeFragment(fragment, noticeURL, baseURL string) string {
	fragDoc, err := goquery.NewDocumentFromReader(strings.NewReader(fragment))
	if err != nil {
		return fragment
	}
	absolutizeRefs(fragDoc, noticeURL, baseURL)
	if body := fragDoc.Find("body").First(); body.Length() > 0 {
		if inner, err := body.Html(); err == nil {
			return inner
		}
	}
	return fragment
}

// absolutizeDocument resolves every link/img/anchor reference of the page
// against its own URL: as a standalone file, relative paths would otherwise
// point nowhere inside Gotenberg.
func absolutizeDocument(doc *goquery.Document, noticeURL, baseURL string) {
	absolutizeRefs(doc, noticeURL, baseURL)
}

func absolutizeRefs(doc *goquery.Document, noticeURL, baseURL string) {
	doc.Find("link[href]").Each(func(_ int, s *goquery.Selection) {
		if href := s.AttrOr("href", ""); href != "" {
			s.SetAttr("href", resolveAgainstPage(noticeURL, baseURL, href))
		}
	})
	doc.Find("img[src]").Each(func(_ int, s *goquery.Selection) {
		if src := s.AttrOr("src", ""); src != "" {
			s.SetAttr("src", resolveAgainstPage(noticeURL, baseURL, src))
		}
	})
	doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		if href := s.AttrOr("href", ""); href != "" {
			s.SetAttr("href", resolveAgainstPage(noticeURL, baseURL, href))
		}
	})
}

// noticeCSSClient fetches same-origin stylesheets. Redirects stay on the
// host the request started on (keepNoticeHostRedirect), so a stylesheet
// answer can never bounce the fetch onto another server.
var noticeCSSClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: keepNoticeHostRedirect,
}

// collectNoticeCSS downloads every same-origin stylesheet still linked from
// the revealed page and returns them as assets named by their file base
// name; each link's href is rewritten to that name, which is how the file
// arrives inside Gotenberg's submission. Only URLs on the page's own host
// are fetched — the allow-list the page fetch already passed. A stylesheet
// that fails to download is skipped and logged: the HTML form still
// converts, and its remote-absolute href is left in place for Chromium to
// try. url() references inside a downloaded file are absolutized against
// the stylesheet's own URL, so images and fonts keep resolving.
func collectNoticeCSS(ctx context.Context, doc *goquery.Document, noticeURL string, logger *utils.Logger) []noticeAsset {
	pageURL, err := url.Parse(noticeURL)
	if err != nil || pageURL.Host == "" {
		return nil
	}

	var assets []noticeAsset
	usedNames := map[string]bool{}
	doc.Find(`link[rel="stylesheet"][href]`).Each(func(_ int, s *goquery.Selection) {
		if len(assets) >= noticeCSSMaxFiles {
			return
		}
		href := strings.TrimSpace(s.AttrOr("href", ""))
		if href == "" {
			return
		}
		cssURL, parseErr := url.Parse(href)
		if parseErr != nil || !strings.EqualFold(cssURL.Host, pageURL.Host) {
			return // off-host stylesheets stay remote references
		}
		name := cssAssetName(cssURL, usedNames)
		data, fetchErr := fetchNoticeCSS(ctx, cssURL.String())
		if fetchErr != nil {
			if logger != nil {
				logger.Debug().Err(fetchErr).Str("url", href).Msg("download notice stylesheet failed; keeping remote reference")
			}
			return
		}
		assets = append(assets, noticeAsset{name: name, data: absolutizeCSSURLs(data, cssURL)})
		s.SetAttr("href", name)
	})
	return assets
}

// cssAssetName returns the file base name for one stylesheet, de-duplicated
// with a numeric suffix when two directories carry the same name. This is
// the name the HTML form submits the file under and the name the link
// points at, so the two must agree exactly.
func cssAssetName(cssURL *url.URL, used map[string]bool) string {
	name := path.Base(cssURL.Path)
	if name == "" || name == "." || name == "/" {
		name = "notice.css"
	}
	base := strings.TrimSuffix(name, path.Ext(name))
	ext := path.Ext(name)
	candidate := name
	for i := 2; used[candidate]; i++ {
		candidate = fmt.Sprintf("%s-%d%s", base, i, ext)
	}
	used[candidate] = true
	return candidate
}

func fetchNoticeCSS(ctx context.Context, cssURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cssURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := noticeCSSClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("stylesheet returned status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, noticeCSSMaxBytes+1))
}

// cssURLPattern captures url(...) references: double-quoted, single-quoted,
// or bare. Escaped parentheses inside a reference are not supported.
var cssURLPattern = regexp.MustCompile(`url\(\s*(?:"([^"]*)"|'([^']*)'|([^)]*))\)`)

// absolutizeCSSURLs resolves relative url() references against the
// stylesheet's own URL: `url(/x.png)` against the host root, `url(../x.png)`
// and `url(x.png)` against the stylesheet's directory. data:, absolute and
// fragment references pass through untouched.
func absolutizeCSSURLs(data []byte, cssURL *url.URL) []byte {
	return []byte(cssURLPattern.ReplaceAllStringFunc(string(data), func(match string) string {
		sub := cssURLPattern.FindStringSubmatch(match)
		if len(sub) != 4 {
			return match
		}
		ref := strings.TrimSpace(sub[1] + sub[2] + sub[3])
		if ref == "" || strings.HasPrefix(ref, "#") {
			return match
		}
		if refURL, err := url.Parse(ref); err == nil && refURL.Scheme != "" {
			return match // absolute or data: URL
		}
		resolved, err := url.Parse(ref)
		if err != nil {
			return match
		}
		return fmt.Sprintf("url(%q)", cssURL.ResolveReference(resolved).String())
	}))
}

// resolveAgainstPage joins ref to the notice page URL so a sibling-relative
// reference stays next to the page instead of moving to the host root.
func resolveAgainstPage(noticeURL, baseURL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ref
	}
	if u, err := url.Parse(ref); err == nil && u.Scheme != "" {
		return ref
	}
	if pageURL, err := url.Parse(noticeURL); err == nil && pageURL.Host != "" {
		if refURL, err := url.Parse(ref); err == nil {
			return pageURL.ResolveReference(refURL).String()
		}
	}
	return utils.ResolveURL(baseURL, ref)
}

// resolveNoticeHTML reveals a fetched login-gated page for the HTML form.
// The page's own body is authoritative, so the cache/API lookup runs only
// when the page carries no usable body of its own; the chain stays
// cache → API → URL fallback exactly as before. It reports false when the
// page cannot be revealed and no fallback body exists, so the caller falls
// back to converting the URL itself.
func (c *BotContext) resolveNoticeHTML(ctx context.Context, doc *goquery.Document, noticeURL string) (string, []noticeAsset, bool) {
	fallbackBody := ""
	if !pageHasUsableNoticeBody(doc) {
		body, lookupErr := c.cachedNoticeHTML(noticeURL)
		if body != "" {
			fallbackBody = body
		} else {
			if lookupErr != nil && !errors.Is(lookupErr, dal.ErrNoticeContentMissing) {
				c.Logger.Warn().Err(lookupErr).Str("url", noticeURL).Msg("read cached notice content failed")
			}
			raw, apiErr := c.fetchNoticeContentFromAPI(ctx, noticeURL)
			if apiErr != nil {
				c.Logger.Warn().Err(apiErr).Str("url", noticeURL).Msg("fetch notice content from api failed")
			} else {
				fallbackBody = raw
			}
		}
	}
	pageHTML, assets, ok := revealLoginGatedPageHTML(ctx, doc, fallbackBody, noticeURL, c.baseURL(), c.Logger)
	if !ok {
		c.Logger.Debug().Str("url", noticeURL).Msg("login-gated page not revealed; converting url")
	}
	return pageHTML, assets, ok
}

// cachedNoticeHTML reads the warmed body. A miss is a normal outcome (the
// sentinel comes back alongside the error), so the caller can tell it apart
// from a database failure.
func (c *BotContext) cachedNoticeHTML(noticeURL string) (string, error) {
	cached, err := dal.GetNoticeContent(noticeURL)
	if err != nil {
		return "", err
	}
	if cached == nil || strings.TrimSpace(cached.HTML) == "" {
		return "", dal.ErrNoticeContentMissing
	}
	return cached.HTML, nil
}

// fetchNoticeContentFromAPI locates one notice through the paginated list API
// the crawler already uses and returns its raw content for page assembly.
// The sanitized form is cached for the Mini App on a best-effort basis: a
// failed write (or sanitize) must not lose the body this conversion renders.
// An empty result with a nil error means "not in the window".
func (c *BotContext) fetchNoticeContentFromAPI(ctx context.Context, noticeURL string) (string, error) {
	fetch := c.noticeContentFetcher()
	if fetch == nil {
		return "", errors.New("notice api fetcher is not configured")
	}

	ctx, cancel := context.WithTimeout(ctx, noticeHTMLResolveTimeout)
	defer cancel()

	raw, found, err := fetch(ctx, noticeURL)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}

	if body, serr := utils.SanitizeNoticeFragment(raw, c.baseURL()); serr == nil && body != "" {
		if _, err := dal.SaveNoticeContentIfAbsent(noticeURL, body, time.Now()); err != nil {
			c.Logger.Warn().Err(err).Str("url", noticeURL).Msg("cache fetched notice content failed")
		}
	} else if serr != nil {
		c.Logger.Debug().Err(serr).Str("url", noticeURL).Msg("sanitize fetched notice content failed; using raw for assembly")
	}
	return raw, nil
}

// noticeContentFetcher returns the API lookup, or the injected stand-in tests
// install. A missing config yields nil, which the caller treats as "no body".
func (c *BotContext) noticeContentFetcher() func(ctx context.Context, noticeURL string) (rawContent string, found bool, err error) {
	if c == nil {
		return nil
	}
	if c.noticeContentFetch != nil {
		return c.noticeContentFetch
	}
	if c.Config == nil || c.Config.MessageServerUrl == "" {
		return nil
	}
	crawler := NewCrawler(c)
	return crawler.NoticeContentByPageURL
}

// NoticeContentByPageURL scans the notice list API for one pageurl and returns
// its raw content. The window mirrors the cache retention rather than the
// 1-day crawl window, so a notice still readable in the app is findable here.
func (c *Crawler) NoticeContentByPageURL(ctx context.Context, pageURL string) (string, bool, error) {
	if c == nil || c.ctx == nil || c.ctx.Config == nil || c.ctx.Config.MessageServerUrl == "" {
		return "", false, errors.New("crawler is not configured")
	}
	if c.client == nil {
		c.client = resty.New().SetTimeout(crawlerRequestTimeout)
	}

	now := time.Now()
	endpoint := fmt.Sprintf("https://%s/freecms/rest/v1/notice/selectInfoMoreChannel.do?operationStartTime=%s&operationEndTime=%s",
		c.ctx.Config.MessageServerUrl,
		c.format(now.AddDate(0, 0, -noticeHTMLLookupDays)), c.format(now))
	params := map[string]string{
		"siteId":   siteId,
		"channel":  channelId,
		"pageSize": pageSize,
	}

	for page := 1; page <= noticeHTMLMaxPages; page++ {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		params["currPage"] = fmt.Sprintf("%d", page)

		var result model.ProjectResult
		resp, err := c.client.R().
			SetContext(ctx).
			SetHeader("Content-Type", contextType).
			SetHeader("User-Agent", userAgent).
			SetQueryParams(params).
			SetResult(&result).
			Get(endpoint)
		if err != nil {
			return "", false, err
		}
		if resp == nil || resp.IsError() {
			status := 0
			if resp != nil {
				status = resp.StatusCode()
			}
			return "", false, fmt.Errorf("notice api returned status %d", status)
		}

		if len(result.Data) == 0 {
			return "", false, nil
		}
		for i := range result.Data {
			item := &result.Data[i]
			if c.absoluteURL(item.Pageurl) == pageURL {
				return item.Content, true, nil
			}
		}
		if !sleepContext(ctx, pageFetchInterval) {
			return "", false, ctx.Err()
		}
	}
	return "", false, nil
}
