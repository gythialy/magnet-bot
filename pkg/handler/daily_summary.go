package handler

import (
	"fmt"
	"html"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gythialy/magnet/pkg/config"
	"github.com/gythialy/magnet/pkg/dal"
	"github.com/gythialy/magnet/pkg/model"
	"github.com/gythialy/magnet/pkg/utils"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	// dailySummaryTitleRunes bounds one title so a single notice cannot eat
	// the whole message budget.
	dailySummaryTitleRunes = 120
	// dailySummarySendGap spaces the per-user messages out.
	dailySummarySendGap = 50 * time.Millisecond
)

// SendDailyStarSummary sends every user with starred notices today one digest
// message. now is a parameter so the day window and the late-run guard are
// testable without the system clock.
func (r *InfoProcessor) SendDailyStarSummary(now time.Time) {
	loc := schedulerLocation()
	local := now.In(loc)
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 1)

	logger := r.ctx.Logger

	// gocron never catches up, but a delayed or manual run after midnight
	// would otherwise summarize the day that just started instead of the one
	// that ended.
	if local.Hour() < 12 {
		logger.Debug().Time("at", local).Msg("skip daily star summary: run too late")
		return
	}

	items, err := dal.History.ListTenderCodeBetween(start, end)
	if err != nil {
		logger.Error().Stack().Err(err).Msg("list starred notices for daily summary")
		return
	}
	if len(items) == 0 {
		return
	}

	// The DAO orders by user, so first appearance already yields the send
	// order; iterating a map alone would randomise it.
	byUser := make(map[int64][]*model.History)
	order := make([]int64, 0)
	for _, item := range items {
		if _, ok := byUser[item.UserID]; !ok {
			order = append(order, item.UserID)
		}
		byUser[item.UserID] = append(byUser[item.UserID], item)
	}

	botName := config.TelegramName()
	ctx := r.ctx.context()
	for i, userID := range order {
		if !dal.User.IsAllowed(userID) {
			logger.Debug().Int64("chatId", userID).Msg("skip daily summary for user without access")
			continue
		}

		codes, err := tenderCodesByURL(userID, byUser[userID])
		if err != nil {
			// The digest is still worth sending without the codes.
			logger.Error().Stack().Err(err).Int64("chatId", userID).Msg("load tender codes for daily summary")
		}

		if _, err := r.ctx.Bot.SendMessage(ctx, &bot.SendMessageParams{
			ChatID:    userID,
			Text:      renderDailySummary(byUser[userID], codes, botName, loc),
			ParseMode: models.ParseModeHTML,
		}); err != nil {
			// One unreachable chat must not cost the others their summary.
			logger.Error().Stack().Err(err).Int64("chatId", userID).Msg("send daily summary")
		}

		if i == len(order)-1 {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(dailySummarySendGap):
		}
	}
}

// tenderCodesByURL resolves each starred URL to the first tender code among the
// keywords that matched it. One query per user keeps the digest from being
// N+1 over its lines.
func tenderCodesByURL(userID int64, items []*model.History) (map[string]string, error) {
	urls := make([]string, 0, len(items))
	for _, item := range items {
		urls = append(urls, item.URL)
	}

	matches, err := dal.KeywordMatchesByURL(userID, urls)
	if err != nil {
		return nil, err
	}

	codes := make(map[string]string, len(matches))
	for noticeURL, keywords := range matches {
		for _, keyword := range keywords {
			if code := utils.TenderCodeRegex.FindString(keyword); code != "" {
				codes[noticeURL] = code
				break
			}
		}
	}
	return codes, nil
}

// renderDailySummary renders one user's digest newest first, the same order as
// the Mini App's Today list, fitting whole lines and summarizing the rest.
func renderDailySummary(items []*model.History, tenderCodes map[string]string, botName string, loc *time.Location) string {
	ordered := slices.Clone(items)
	slices.SortStableFunc(ordered, func(a, b *model.History) int {
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		// A URL tie-break keeps the order stable when two rows share a second.
		return strings.Compare(a.URL, b.URL)
	})

	var b strings.Builder
	fmt.Fprintf(&b, "🔥 <b>今日加星公告 %d 条</b>\n", len(ordered))
	units := visibleUnits(b.String())
	// Reserve the worst-case tail (every row omitted) so the link can never be
	// the part truncateHTML cuts off.
	reserve := visibleUnits(dailySummaryTail(len(ordered), botName)) + 1

	shown := 0
	for i, item := range ordered {
		line := dailySummaryLine(i+1, item, tenderCodes[item.URL], loc)
		lineUnits := visibleUnits(line) + 1 // the newline
		if units+lineUnits > maxMessageUnits-reserve {
			break
		}
		b.WriteString(line)
		b.WriteString("\n")
		units += lineUnits
		shown++
	}

	body := b.String()
	if shown < len(ordered) {
		body += dailySummaryTail(len(ordered)-shown, botName)
	}
	// Belt and braces: an unexpectedly long entity must still leave every
	// tag closed.
	return truncateHTML(body, maxMessageUnits)
}

// dailySummaryTail summarizes the rows that did not fit and, when the bot name
// is configured, links to the bot so the reader can see the whole list.
func dailySummaryTail(omitted int, botName string) string {
	tail := fmt.Sprintf("… 另有 %d 条", omitted)
	if botName == "" {
		return tail
	}
	link := "https://t.me/" + botName
	return fmt.Sprintf(`%s，<a href="%s">查看全部</a>`, tail, html.EscapeString(link))
}

// dailySummaryLine renders one numbered entry with the tender code the keyword
// log knows for it. Only http(s) targets become anchors, never javascript:.
func dailySummaryLine(n int, item *model.History, tenderCode string, loc *time.Location) string {
	title := html.EscapeString(truncateRunes(item.Title, dailySummaryTitleRunes))
	if isHTTPURL(item.URL) {
		title = fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(item.URL), title)
	}
	code := ""
	if tenderCode != "" {
		code = fmt.Sprintf("[%s] ", html.EscapeString(tenderCode))
	}
	return fmt.Sprintf("%d. %s%s · %s", n, code, title, item.UpdatedAt.In(loc).Format("15:04"))
}

func isHTTPURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

// truncateRunes cuts s to limit runes, marking the cut so a clipped title is
// not mistaken for the full one.
func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}
