package handler

import (
	"context"
	"errors"
	"fmt"
	"html"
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
)

// loginNoticePattern matches the placeholder the notice server shows instead
// of the body. A bare "登录" also matches the nav-bar button on every page.
var loginNoticePattern = regexp.MustCompile(`用户\s*登录\s*后\s*显示\s*完整\s*信息`)

// isLoginGatedNoticeBody reports whether a page body is the login placeholder
// rather than the notice, by its full placeholder wording.
func isLoginGatedNoticeBody(text string) bool {
	return loginNoticePattern.MatchString(text)
}

// loginGatedNoticeBody returns the API body to convert only when signalText
// is the login placeholder. The placeholder is the signal, never the body:
// sanitizing it would only re-wrap the prompt the user already saw. rawContent
// is the API body already in hand, when the caller has one.
func (c *BotContext) loginGatedNoticeBody(noticeURL, signalText, rawContent string) string {
	if !isLoginGatedNoticeBody(signalText) {
		return ""
	}
	if rawContent != "" && !isLoginGatedNoticeBody(rawContent) {
		if body, err := utils.SanitizeNoticeFragment(rawContent, c.baseURL()); err == nil && body != "" {
			return body
		} else if err != nil {
			c.Logger.Debug().Err(err).Str("url", noticeURL).Msg("sanitize notice body failed")
		}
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

// wrapNoticeHTML turns a cached fragment into a standalone document Gotenberg
// can render; a fragment that already is a document is left untouched.
func wrapNoticeHTML(fragment, title string) string {
	if strings.Contains(strings.ToLower(fragment), "<html") {
		return fragment
	}
	var b strings.Builder
	b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</title><style>")
	b.WriteString(`body{font-family:"Noto Sans CJK SC","PingFang SC","Microsoft YaHei",sans-serif;line-height:1.7;margin:24px;padding:0}`)
	b.WriteString(`img{max-width:100%;height:auto}table{border-collapse:collapse;max-width:100%}`)
	b.WriteString(`th,td{border:1px solid #999;padding:6px 8px;word-break:break-all}`)
	b.WriteString("</style></head><body>")
	b.WriteString(fragment)
	b.WriteString("</body></html>")
	return b.String()
}

// resolveNoticeHTML returns a full HTML document for a login-gated notice: the
// cached body first, then the crawl API. It reports false when neither source
// yields a body, so the caller falls back to converting the URL itself.
func (c *BotContext) resolveNoticeHTML(ctx context.Context, noticeURL, title string) (string, bool) {
	body, lookupErr := c.cachedNoticeHTML(noticeURL)
	if body != "" {
		return wrapNoticeHTML(body, title), true
	}
	if lookupErr != nil && !errors.Is(lookupErr, dal.ErrNoticeContentMissing) {
		c.Logger.Warn().Err(lookupErr).Str("url", noticeURL).Msg("read cached notice content failed")
	}

	apiBody, apiErr := c.fetchNoticeContentFromAPI(ctx, noticeURL)
	if apiErr != nil {
		c.Logger.Warn().Err(apiErr).Str("url", noticeURL).Msg("fetch notice content from api failed")
		return "", false
	}
	if apiBody == "" {
		c.Logger.Debug().Str("url", noticeURL).Msg("notice content not found via api; converting url")
		return "", false
	}
	return wrapNoticeHTML(apiBody, title), true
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
// the crawler already uses, sanitizes its content and caches it for the next
// conversion. An empty result with a nil error means "not in the window".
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

	body, err := utils.SanitizeNoticeFragment(raw, c.baseURL())
	if err != nil {
		return "", err
	}
	// Best effort like the crawl warm-up: a failed write must not lose the body
	// this conversion is about to render.
	if _, err := dal.SaveNoticeContentIfAbsent(noticeURL, body, time.Now()); err != nil {
		c.Logger.Warn().Err(err).Str("url", noticeURL).Msg("cache fetched notice content failed")
	}
	return body, nil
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
