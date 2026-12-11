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

	"github.com/gythialy/magnet/pkg/dal"
	"github.com/gythialy/magnet/pkg/model"
)

// Synthetic fixtures only: a nav-bar login button must not trigger the HTML
// path, while the full placeholder sentence must.
const (
	testNormalNoticeHTML = `<html><body><nav><a href="/login">登录</a></nav><h1 class="info-title">合成公告 （2026-TEST-01）</h1><p>正文内容</p></body></html>`
	testLoginNoticeHTML  = `<html><body><nav><a href="/login">登录</a></nav><h1 class="info-title">合成登录公告 （2026-TEST-02）</h1><div>用户登录后显示完整信息</div></body></html>`
	testLoginNoticeHTMLx = `<html><body><h1 class="info-title">合成登录公告 （2026-TEST-02）</h1><div>用户 登录 后 显示 完整 信息</div></body></html>`
	testCachedBody       = `<p>缓存正文内容</p>`
	testAPIBody          = `<div><p onclick="steal()">接口正文内容</p><script>alert(1)</script></div>`
)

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
// binding, so it must run before the context is built.
func loginConversionContext(t *testing.T, pageBody string) (*BotContext, *fakeTelegram, *fakeGotenberg, string) {
	t.Helper()

	notice := newNoticePageServerWithBody(t, pageBody)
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

func TestWrapNoticeHTML(t *testing.T) {
	wrapped := wrapNoticeHTML(testCachedBody, "合成标题")
	for _, want := range []string{
		"<!doctype html>",
		"<title>合成标题</title>",
		"Noto Sans CJK SC",
		"line-height:1.7",
		"max-width:100%",
		testCachedBody,
	} {
		if !strings.Contains(wrapped, want) {
			t.Errorf("wrapped html is missing %q:\n%s", want, wrapped)
		}
	}

	full := "<html><body><p>已完整</p></body></html>"
	if got := wrapNoticeHTML(full, "标题"); got != full {
		t.Errorf("wrapNoticeHTML(full doc) = %q, want it untouched", got)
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

// TestStartConversionLoginPageUsesCache proves a login-gated page converts the
// cached body as HTML instead of rendering the placeholder.
func TestStartConversionLoginPageUsesCache(t *testing.T) {
	for _, kind := range []model.FileType{model.PDF, model.IMG} {
		botContext, _, gotenberg, noticeURL := loginConversionContext(t, testLoginNoticeHTML)
		cacheBody(t, noticeURL, testCachedBody)

		if _, err := botContext.StartConversion(context.Background(), testConversionChatID, noticeURL, kind, testConversionReplyID); err != nil {
			t.Fatalf("StartConversion(kind %d): %v", kind, err)
		}
		files := gotenberg.submittedFiles()
		if len(files) != 1 {
			t.Fatalf("submitted files = %d, want 1", len(files))
		}
		for _, want := range []string{"<!doctype html>", testCachedBody} {
			if !strings.Contains(files[0], want) {
				t.Errorf("submitted html is missing %q:\n%q", want, files[0])
			}
		}
		if urls := gotenberg.submittedURLs(); len(urls) != 1 || urls[0] != "" {
			t.Fatalf("submitted URLs = %v, want one empty (HTML form)", urls)
		}
	}
}

// TestStartConversionLoginPageUsesAPI proves a cache miss falls through to the
// list API, sanitizes what it returns and converts that.
func TestStartConversionLoginPageUsesAPI(t *testing.T) {
	botContext, _, gotenberg, noticeURL := loginConversionContext(t, testLoginNoticeHTML)
	botContext.noticeContentFetch = func(_ context.Context, _ string) (string, bool, error) {
		return testAPIBody, true, nil
	}

	if _, err := botContext.StartConversion(context.Background(), testConversionChatID, noticeURL, model.PDF, testConversionReplyID); err != nil {
		t.Fatalf("StartConversion(): %v", err)
	}

	files := gotenberg.submittedFiles()
	if len(files) != 1 {
		t.Fatalf("submitted files = %d, want 1", len(files))
	}
	if !strings.Contains(files[0], "接口正文内容") {
		t.Errorf("submitted html is missing the api body:\n%s", files[0])
	}
	for _, unwanted := range []string{"onclick", "script", "alert("} {
		if strings.Contains(files[0], unwanted) {
			t.Errorf("submitted html carries %q:\n%s", unwanted, files[0])
		}
	}

	stored, err := dal.GetNoticeContent(noticeURL)
	if err != nil {
		t.Fatalf("GetNoticeContent() after api fetch: %v", err)
	}
	if !strings.Contains(stored.HTML, "接口正文内容") {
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
		_, _ = io.WriteString(w, testLoginNoticeHTML)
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

// TestFetchAttachmentPDFLoginBody proves the push path converts the API body
// already in hand when the rendered body is the login placeholder.
func TestFetchAttachmentPDFLoginBody(t *testing.T) {
	_ = noticeContentTestContext(t, "notices.example.com")
	gotenberg := newFakeGotenberg(t)
	gotenberg.setStatus(http.StatusOK)
	telegram := newFakeTelegram(t)
	botContext := newConversionTestContext(t, "notices.example.com", telegram.server.URL, gotenberg.server.URL)
	processor := &InfoProcessor{ctx: botContext}

	login := &Project{
		Pageurl:    "https://notices.example.com/notice/9",
		Title:      "合成登录公告",
		Content:    "用户登录后显示完整信息",
		RawContent: `<p onclick="x()">接口附件正文</p>`,
	}
	if _, err := processor.fetchAttachmentPDF(context.Background(), login); err != nil {
		t.Fatalf("fetchAttachmentPDF(login): %v", err)
	}
	files := gotenberg.submittedFiles()
	if len(files) != 1 || !strings.Contains(files[0], "接口附件正文") {
		t.Fatalf("submitted files = %v, want the sanitized api body", files)
	}
	if urls := gotenberg.submittedURLs(); len(urls) != 1 || urls[0] != "" {
		t.Fatalf("submitted URLs = %v, want one empty (HTML form)", urls)
	}

	normal := &Project{
		Pageurl:    "https://notices.example.com/notice/10",
		Title:      "合成普通公告",
		Content:    "正文内容",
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
