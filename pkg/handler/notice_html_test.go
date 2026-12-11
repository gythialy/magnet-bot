package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/gythialy/magnet/pkg/dal"
	"github.com/gythialy/magnet/pkg/model"
	"github.com/gythialy/magnet/pkg/utils"
	"github.com/rs/zerolog"
)

// Synthetic fixtures only: a nav-bar login button must not trigger the HTML
// path, while the full placeholder sentence must. The gated fixture mirrors
// the real page shape by hand: the full notice sits in #content (hidden by
// its inline style), #loginTips is a sibling, and an inline script flips
// their visibility based on a login cookie. One page carries a second,
// unrelated inline script that must survive assembly, one external script
// that must stay, and one same-origin stylesheet that must ride along.
const (
	testNormalNoticeHTML = `<html><head><title>合成公告</title><link rel="stylesheet" href="/static/x.css"></head><body><header class="site-header">页眉标记</header><nav><a href="/login">登录</a></nav><h1 class="info-title">合成公告 （2026-TEST-01）</h1><p>合成正文内容：设备采购意向公开。</p><footer>页脚标记</footer></body></html>`
	testGatedNoticeHTML  = `<html><head><title>合成登录公告</title><link rel="stylesheet" href="/static/notice.css"><script src="/static/lib.js"></script><script>var keepMe = 1;</script></head><body><header class="site-header">页眉标记</header><nav><a href="/login">登录</a></nav><h1 class="info-title">合成登录公告 （2026-TEST-02）</h1><div class="info-article"><div id="content" style="display: none; padding: 4px"><p style="text-indent: 28pt; font-family: SimSun;">合成正文：本项目采购办公设备一批，详见下表。</p><table style="border: 1px solid #000;"><tr><td style="font-weight: bold;">品名</td></tr></table></div><div id="loginTips" style="display: none">用户登录后显示完整信息</div></div><script>if (!document.cookie.includes('access_token')) { $('#content').hide(); $('#loginTips').show(); } else { $('#content').show(); $('#loginTips').hide(); }</script><footer>页脚标记</footer></body></html>`
	// testEmptyGatedNoticeHTML is the fallback shape: #content carries
	// nothing, so only the cache/API body can fill the page.
	testEmptyGatedNoticeHTML = `<html><head><title>合成空正文公告</title></head><body><h1 class="info-title">合成空正文公告 （2026-TEST-03）</h1><div id="content" style="display: none"></div><div id="loginTips" style="display: none">用户登录后显示完整信息</div><script>$('#content').hide(); $('#loginTips').show();</script></body></html>`
	// testLoginNoticeHTMLx is the unlocatable shape: placeholder wording with
	// no known body container, unparseable by the reveal when no fallback
	// body exists.
	testLoginNoticeHTMLx = `<html><body><h1 class="info-title">合成登录公告 （2026-TEST-02）</h1><div>用户 登录 后 显示 完整 信息</div></body></html>`
	testCachedBody       = `<p>缓存兜底正文</p>`
	testAPIBody          = `<p style="text-indent:28pt">接口兜底正文</p>`
	testNoticeCSS        = `body { margin: 0; } .info-article { background: url(/static/bg.png); } @font-face { src: url(../fonts/synthetic.woff); }`
)

// newNoticePageServerWithCSS serves one fixed page plus its same-origin
// stylesheet, so the reveal can download the CSS from the page's own host.
func newNoticePageServerWithCSS(t *testing.T, body string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/static/notice.css" {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = io.WriteString(w, testNoticeCSS)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

// newNoticePageServerWithBody serves one fixed page body.
func newNoticePageServerWithBody(t *testing.T, body string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

// loginConversionContext builds the conversion context with a private database
// wired to the page server's host. noticeContentTestContext owns the DAL
// binding, so it must run before the context is built. The page server also
// serves the same-origin stylesheet, unless the caller builds its own.
func loginConversionContext(t *testing.T, pageBody string) (*BotContext, *fakeTelegram, *fakeGotenberg, string) {
	t.Helper()
	return loginConversionContextWithServer(t, newNoticePageServerWithCSS(t, pageBody))
}

func loginConversionContextWithServer(t *testing.T, notice *httptest.Server) (*BotContext, *fakeTelegram, *fakeGotenberg, string) {
	t.Helper()

	_ = noticeContentTestContext(t, noticeHost(notice))
	telegram := newFakeTelegram(t)
	gotenberg := newFakeGotenberg(t)
	base := newConversionTestContext(t, noticeHost(notice), telegram.server.URL, gotenberg.server.URL)
	return base, telegram, gotenberg, notice.URL + "/notice/42.html"
}

func cacheBody(t *testing.T, url, body string) {
	t.Helper()
	if err := dal.SaveNoticeContent(url, body, time.Unix(1_700_000_000, 0)); err != nil {
		t.Fatalf("SaveNoticeContent(%q): %v", url, err)
	}
}

func TestIsLoginGatedNoticeBody(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{"placeholder", "用户登录后显示完整信息", true},
		{"placeholder with spaces", "用户 登录 后 显示 完整 信息", true},
		{"placeholder with punctuation", "（用户登录后显示完整信息）", true},
		{"nav button only", "登录 注册", false},
		{"normal body", "合成公告正文", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isLoginGatedNoticeBody(tt.text); got != tt.want {
				t.Fatalf("isLoginGatedNoticeBody(%q) = %v, want %v", tt.text, got, tt.want)
			}
		})
	}
}

// TestRevealLoginGatedPageHTML proves the reveal: the page's own body is
// shown as-is (inline styles intact), the login tip and its toggling script
// are gone, the unrelated inline script and the external script library
// survive, and the same-origin stylesheet is downloaded to ride along.
func TestRevealLoginGatedPageHTML(t *testing.T) {
	notice := newNoticePageServerWithCSS(t, testGatedNoticeHTML)
	noticeURL := notice.URL + "/notice/42.html"
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(testGatedNoticeHTML))
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	// A fallback body is supplied on purpose: the page's own body must win.
	out, assets, ok := revealLoginGatedPageHTML(context.Background(), doc, `<p style="text-indent:28pt">接口正文内容</p>`, noticeURL, "", nil)
	if !ok {
		t.Fatal("revealLoginGatedPageHTML() ok = false, want true")
	}
	for _, want := range []string{
		"页眉标记",
		"页脚标记",
		"合成正文：本项目采购办公设备一批",
		"style=\"text-indent: 28pt;",
		"padding: 4px",
		"var keepMe = 1;",
		`<script src="`,
		"/static/lib.js",
		`href="notice.css"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("revealed page is missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{
		"用户登录后显示完整信息",
		"id=\"loginTips\"",
		"display: none",
		"接口正文内容",
	} {
		if strings.Contains(out, unwanted) {
			t.Errorf("revealed page carries %q:\n%s", unwanted, out)
		}
	}
	if len(assets) != 1 || assets[0].name != "notice.css" {
		t.Fatalf("assets = %v, want one notice.css", assets)
	}
	css := string(assets[0].data)
	for _, want := range []string{
		notice.URL + "/static/bg.png",
		notice.URL + "/fonts/synthetic.woff",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("stylesheet asset is missing %q:\n%s", want, css)
		}
	}
}

// TestRevealLoginGatedPageHTMLMissingBody proves a page with neither a
// usable body nor a locatable placeholder reports false so callers keep the
// URL path.
func TestRevealLoginGatedPageHTMLMissingBody(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(testLoginNoticeHTMLx))
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if out, _, ok := revealLoginGatedPageHTML(context.Background(), doc, "", "http://127.0.0.1:9/notice/42.html", "", nil); ok {
		t.Fatalf("revealLoginGatedPageHTML() = true (%q), want false", out)
	}
	if _, _, ok := revealLoginGatedPageHTML(context.Background(), nil, `<p>正文</p>`, "http://127.0.0.1:9/notice/42.html", "", nil); ok {
		t.Fatal("revealLoginGatedPageHTML(nil doc) = true, want false")
	}
}

// TestStartConversionNormalPageStaysURL guards the correction: a cached body
// must not reroute a normal page away from the URL conversion.
func TestStartConversionNormalPageStaysURL(t *testing.T) {
	for _, kind := range []model.FileType{model.PDF, model.IMG} {
		botContext, _, gotenberg, noticeURL := loginConversionContext(t, testNormalNoticeHTML)
		cacheBody(t, noticeURL, testCachedBody)

		if _, err := botContext.StartConversion(context.Background(), testConversionChatID, noticeURL, kind, testConversionReplyID); err != nil {
			t.Fatalf("StartConversion(kind %d): %v", kind, err)
		}
		if urls := gotenberg.submittedURLs(); len(urls) != 1 || urls[0] != noticeURL {
			t.Fatalf("submitted URLs = %v, want [%s]", urls, noticeURL)
		}
		if files := gotenberg.submittedFiles(); len(files) != 1 || files[0] != "" {
			t.Fatalf("submitted index.html = %q, want one empty (URL form)", files)
		}
	}
}

// TestStartConversionLoginPageRevealsOwnBody proves a login-gated page whose
// fetched markup already carries the full notice converts that page as HTML
// — tip node and toggling script gone, inline styles intact, stylesheet
// attached — without consulting the cache or the API at all.
func TestStartConversionLoginPageRevealsOwnBody(t *testing.T) {
	for _, kind := range []model.FileType{model.PDF, model.IMG} {
		botContext, _, gotenberg, noticeURL := loginConversionContext(t, testGatedNoticeHTML)
		botContext.noticeContentFetch = func(_ context.Context, _ string) (string, bool, error) {
			t.Error("api must not be consulted when the page carries its own body")
			return "", false, nil
		}

		if _, err := botContext.StartConversion(context.Background(), testConversionChatID, noticeURL, kind, testConversionReplyID); err != nil {
			t.Fatalf("StartConversion(kind %d): %v", kind, err)
		}
		files := gotenberg.submittedFiles()
		if len(files) != 1 || files[0] == "" {
			t.Fatalf("submitted files = %d, want one html document", len(files))
		}
		for _, want := range []string{
			"页眉标记", "页脚标记",
			"合成正文：本项目采购办公设备一批",
			"style=\"text-indent: 28pt;",
			"var keepMe = 1;",
			`href="notice.css"`,
		} {
			if !strings.Contains(files[0], want) {
				t.Errorf("submitted html is missing %q:\n%q", want, files[0])
			}
		}
		for _, unwanted := range []string{
			"用户登录后显示完整信息",
			"id=\"loginTips\"",
			"display: none",
			"/static/notice.css",
		} {
			if strings.Contains(files[0], unwanted) {
				t.Errorf("submitted html still carries %q:\n%q", unwanted, files[0])
			}
		}
		assets := gotenberg.submittedAssets()
		if len(assets) != 1 || len(assets[0]) != 1 {
			t.Fatalf("submitted assets = %v, want one attached stylesheet", assets)
		}
		css, attached := assets[0]["notice.css"]
		if !attached {
			t.Fatalf("submitted asset names = %v, want notice.css", assets[0])
		}
		for _, want := range []string{"/static/bg.png", "/fonts/synthetic.woff"} {
			if !strings.Contains(css, want) {
				t.Errorf("attached stylesheet is missing %q:\n%s", want, css)
			}
		}
		if urls := gotenberg.submittedURLs(); len(urls) != 1 || urls[0] != "" {
			t.Fatalf("submitted URLs = %v, want one empty (HTML form)", urls)
		}
	}
}

// TestStartConversionLoginPageUsesCache proves the fallback: a gated page
// with an empty body container takes the cached body as HTML.
func TestStartConversionLoginPageUsesCache(t *testing.T) {
	for _, kind := range []model.FileType{model.PDF, model.IMG} {
		botContext, _, gotenberg, noticeURL := loginConversionContext(t, testEmptyGatedNoticeHTML)
		cacheBody(t, noticeURL, testCachedBody)

		if _, err := botContext.StartConversion(context.Background(), testConversionChatID, noticeURL, kind, testConversionReplyID); err != nil {
			t.Fatalf("StartConversion(kind %d): %v", kind, err)
		}
		files := gotenberg.submittedFiles()
		if len(files) != 1 || files[0] == "" {
			t.Fatalf("submitted files = %d, want one html document", len(files))
		}
		for _, want := range []string{"缓存兜底正文"} {
			if !strings.Contains(files[0], want) {
				t.Errorf("submitted html is missing %q:\n%q", want, files[0])
			}
		}
		for _, unwanted := range []string{"用户登录后显示完整信息", "id=\"loginTips\"", "display: none"} {
			if strings.Contains(files[0], unwanted) {
				t.Errorf("submitted html still carries %q:\n%q", unwanted, files[0])
			}
		}
		if urls := gotenberg.submittedURLs(); len(urls) != 1 || urls[0] != "" {
			t.Fatalf("submitted URLs = %v, want one empty (HTML form)", urls)
		}
	}
}

// TestStartConversionLoginPageUsesAPI proves a cache miss falls through to the
// list API for the fallback body on an empty gated page, and still caches the
// sanitized form for the Mini App.
func TestStartConversionLoginPageUsesAPI(t *testing.T) {
	botContext, _, gotenberg, noticeURL := loginConversionContext(t, testEmptyGatedNoticeHTML)
	botContext.noticeContentFetch = func(_ context.Context, _ string) (string, bool, error) {
		return testAPIBody, true, nil
	}

	if _, err := botContext.StartConversion(context.Background(), testConversionChatID, noticeURL, model.PDF, testConversionReplyID); err != nil {
		t.Fatalf("StartConversion(): %v", err)
	}

	files := gotenberg.submittedFiles()
	if len(files) != 1 || files[0] == "" {
		t.Fatalf("submitted files = %d, want one html document", len(files))
	}
	if !strings.Contains(files[0], "接口兜底正文") {
		t.Errorf("submitted html is missing the api body:\n%s", files[0])
	}
	if !strings.Contains(files[0], "text-indent:28pt") {
		t.Errorf("submitted html dropped the api inline style:\n%s", files[0])
	}
	for _, unwanted := range []string{"用户登录后显示完整信息", "id=\"loginTips\""} {
		if strings.Contains(files[0], unwanted) {
			t.Errorf("submitted html still carries %q:\n%s", unwanted, files[0])
		}
	}

	stored, err := dal.GetNoticeContent(noticeURL)
	if err != nil {
		t.Fatalf("GetNoticeContent() after api fetch: %v", err)
	}
	if !strings.Contains(stored.HTML, "接口兜底正文") {
		t.Errorf("cached body = %q, want the api body stored", stored.HTML)
	}
}

// TestStartConversionLoginPageFallsBackToURL proves the historical behaviour
// survives when neither the cache nor the API yields a body.
func TestStartConversionLoginPageFallsBackToURL(t *testing.T) {
	tests := []struct {
		name  string
		fetch func(ctx context.Context, noticeURL string) (string, bool, error)
	}{
		{
			name: "api not found",
			fetch: func(_ context.Context, _ string) (string, bool, error) {
				return "", false, nil
			},
		},
		{
			name: "api error",
			fetch: func(_ context.Context, _ string) (string, bool, error) {
				return "", false, errors.New("synthetic api failure")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			botContext, _, gotenberg, noticeURL := loginConversionContext(t, testLoginNoticeHTMLx)
			botContext.noticeContentFetch = tt.fetch

			if _, err := botContext.StartConversion(context.Background(), testConversionChatID, noticeURL, model.PDF, testConversionReplyID); err != nil {
				t.Fatalf("StartConversion(): %v", err)
			}
			if urls := gotenberg.submittedURLs(); len(urls) != 1 || urls[0] != noticeURL {
				t.Fatalf("submitted URLs = %v, want [%s]", urls, noticeURL)
			}
			if files := gotenberg.submittedFiles(); len(files) != 1 || files[0] != "" {
				t.Fatalf("submitted index.html = %q, want one empty (URL form)", files)
			}
		})
	}
}

// TestStartConversionLoginPageDetectionFailureStaysURL proves a page that
// cannot be read keeps the URL conversion instead of failing the job: the
// fetch fails, the file name falls back to empty, and the URL is converted.
func TestStartConversionLoginPageDetectionFailureStaysURL(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testGatedNoticeHTML)
	}))
	deadURL := dead.URL + "/notice/42.html"
	dead.Close() // detection now fails fast (connection refused)

	telegram := newFakeTelegram(t)
	gotenberg := newFakeGotenberg(t)
	botContext := newConversionTestContext(t, strings.TrimPrefix(strings.Replace(deadURL, "/notice/42.html", "", 1), "http://"), telegram.server.URL, gotenberg.server.URL)
	botContext.noticeContentFetch = func(_ context.Context, _ string) (string, bool, error) {
		t.Error("api must not be consulted when detection failed")
		return "", false, nil
	}

	if _, err := botContext.StartConversion(context.Background(), testConversionChatID, deadURL, model.PDF, testConversionReplyID); err != nil {
		t.Fatalf("StartConversion(): %v", err)
	}
	if urls := gotenberg.submittedURLs(); len(urls) != 1 || urls[0] != deadURL {
		t.Fatalf("submitted URLs = %v, want [%s]", urls, deadURL)
	}
}

// TestNoticeContentByPageURLFindsInWindow proves the production lookup uses
// the same list endpoint and window as the crawl, matches by absolute pageurl
// and stops at the empty page.
func TestNoticeContentByPageURLFindsInWindow(t *testing.T) {
	var pages []string
	crawler := newAPITestCrawler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/freecms/rest/v1/notice/selectInfoMoreChannel.do" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		for _, name := range []string{"siteId", "channel", "pageSize", "currPage", "operationStartTime", "operationEndTime"} {
			if q.Get(name) == "" {
				t.Errorf("missing query parameter %q", name)
			}
		}
		pages = append(pages, q.Get("currPage"))
		switch q.Get("currPage") {
		case "1":
			writeJSON(t, w, map[string]any{"data": []map[string]any{
				{"title": "别的公告", "openTenderCode": "X1", "pageurl": "/other.html", "content": "<p>别的正文</p>"},
			}})
		case "2":
			writeJSON(t, w, map[string]any{"data": []map[string]any{
				{"title": "目标公告", "openTenderCode": "X2", "pageurl": "/target.html", "content": "<p>目标正文</p>"},
			}})
		default:
			writeJSON(t, w, map[string]any{"data": []map[string]any{}})
		}
	})

	host := crawler.ctx.Config.MessageServerUrl
	raw, found, err := crawler.NoticeContentByPageURL(context.Background(), "https://"+host+"/target.html")
	if err != nil {
		t.Fatalf("NoticeContentByPageURL(): %v", err)
	}
	if !found || raw != "<p>目标正文</p>" {
		t.Fatalf("NoticeContentByPageURL() = %q, %v; want the target body on page 2", raw, found)
	}
	if len(pages) != 2 {
		t.Fatalf("requested pages = %v, want [1 2]", pages)
	}

	pages = nil
	raw, found, err = crawler.NoticeContentByPageURL(context.Background(), "https://"+host+"/missing.html")
	if err != nil {
		t.Fatalf("NoticeContentByPageURL(missing): %v", err)
	}
	if found || raw != "" {
		t.Fatalf("NoticeContentByPageURL(missing) = %q, %v; want not found", raw, found)
	}
}

// TestFetchAttachmentPDFLoginBody proves the push path fetches the original
// page and reveals its own body as HTML with stylesheets attached. The API
// body already in hand is a fallback only: the page's own notice wins.
func TestFetchAttachmentPDFLoginBody(t *testing.T) {
	pageServer := newNoticePageServerWithCSS(t, testGatedNoticeHTML)
	host := noticeHost(pageServer)
	_ = noticeContentTestContext(t, host)
	gotenberg := newFakeGotenberg(t)
	gotenberg.setStatus(http.StatusOK)
	telegram := newFakeTelegram(t)
	botContext := newConversionTestContext(t, host, telegram.server.URL, gotenberg.server.URL)
	processor := &InfoProcessor{ctx: botContext}

	login := &Project{
		Pageurl:    pageServer.URL + "/notice/9",
		Title:      "合成登录公告",
		Content:    "用户登录后显示完整信息",
		RawContent: `<p onclick="x()" style="text-indent:28pt">接口附件正文</p><script>evil()</script>`,
	}
	if _, err := processor.fetchAttachmentPDF(context.Background(), login); err != nil {
		t.Fatalf("fetchAttachmentPDF(login): %v", err)
	}
	files := gotenberg.submittedFiles()
	if len(files) != 1 || files[0] == "" {
		t.Fatalf("submitted files = %d, want one html document", len(files))
	}
	for _, want := range []string{
		"页眉标记", "页脚标记",
		"合成正文：本项目采购办公设备一批",
		"style=\"text-indent: 28pt;",
		"var keepMe = 1;",
		`href="notice.css"`,
	} {
		if !strings.Contains(files[0], want) {
			t.Errorf("submitted html is missing %q:\n%s", want, files[0])
		}
	}
	for _, unwanted := range []string{
		"用户登录后显示完整信息",
		"id=\"loginTips\"",
		"display: none",
		"接口附件正文",
	} {
		if strings.Contains(files[0], unwanted) {
			t.Errorf("submitted html carries %q:\n%s", unwanted, files[0])
		}
	}
	if assets := gotenberg.submittedAssets(); len(assets) != 1 || len(assets[0]["notice.css"]) == 0 {
		t.Fatalf("submitted assets = %v, want notice.css attached", assets)
	}
	if urls := gotenberg.submittedURLs(); len(urls) != 1 || urls[0] != "" {
		t.Fatalf("submitted URLs = %v, want one empty (HTML form)", urls)
	}

	normal := &Project{
		Pageurl:    pageServer.URL + "/notice/10",
		Title:      "合成普通公告",
		Content:    "合成正文内容",
		RawContent: "<p>接口附件正文</p>",
	}
	before := len(gotenberg.submittedURLs())
	if _, err := processor.fetchAttachmentPDF(context.Background(), normal); err != nil {
		t.Fatalf("fetchAttachmentPDF(normal): %v", err)
	}
	urls := gotenberg.submittedURLs()
	if len(urls) != before+1 || urls[len(urls)-1] != normal.Pageurl {
		t.Fatalf("submitted URLs = %v, want the normal page converted by url", urls)
	}
}

// TestFetchPendingPDFRevealsLoginPage proves the retry path reveals the
// fetched page itself (no body lookup needed) and submits it as HTML with
// its stylesheet attached, while a normal page stays on the URL form.
func TestFetchPendingPDFRevealsLoginPage(t *testing.T) {
	pageServer := newNoticePageServerWithCSS(t, testGatedNoticeHTML)
	host := noticeHost(pageServer)
	_ = noticeContentTestContext(t, host)
	convert := &fakeConverter{data: []byte("%PDF-1.4 synthetic")}
	nop := zerolog.Nop()
	retrier := &AttachmentRetrier{convert: convert, logger: &utils.Logger{Logger: &nop}}

	row := &model.PendingAttachment{URL: pageServer.URL + "/notice/11"}
	if _, err := retrier.fetchPendingPDF(context.Background(), row); err != nil {
		t.Fatalf("fetchPendingPDF(login): %v", err)
	}
	if len(convert.calls) != 1 || convert.calls[0] == row.URL {
		t.Fatalf("converted = %v, want one html submission", convert.calls)
	}
	for _, want := range []string{"合成正文：本项目采购办公设备一批", `href="notice.css"`} {
		if !strings.Contains(convert.calls[0], want) {
			t.Errorf("submitted html is missing %q:\n%s", want, convert.calls[0])
		}
	}
	for _, unwanted := range []string{"id=\"loginTips\"", "display: none"} {
		if strings.Contains(convert.calls[0], unwanted) {
			t.Errorf("submitted html still carries %q:\n%s", unwanted, convert.calls[0])
		}
	}
	if len(convert.assets) != 1 || len(convert.assets[0]) != 1 || convert.assets[0][0].name != "notice.css" {
		t.Fatalf("assets = %v, want one notice.css attached", convert.assets)
	}

	normalServer := newNoticePageServerWithBody(t, testNormalNoticeHTML)
	normal := &model.PendingAttachment{URL: normalServer.URL + "/notice/12"}
	before := len(convert.calls)
	if _, err := retrier.fetchPendingPDF(context.Background(), normal); err != nil {
		t.Fatalf("fetchPendingPDF(normal): %v", err)
	}
	if len(convert.calls) != before+1 || convert.calls[before] != normal.URL {
		t.Fatalf("converted = %v, want the normal page converted by url", convert.calls)
	}
}
