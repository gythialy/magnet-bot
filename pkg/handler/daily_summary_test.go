package handler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-co-op/gocron"
	"github.com/go-telegram/bot"
	"github.com/rs/zerolog"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/gythialy/magnet/pkg/dal"
	"github.com/gythialy/magnet/pkg/model"
	"github.com/gythialy/magnet/pkg/utils"
)

// Synthetic accounts for the daily summary tests, far from the ids other
// handler tests use.
const (
	dailyAllowedUserID  int64 = 9201
	dailyAdminUserID    int64 = 9202
	dailyDisabledUserID int64 = 9203
	dailyUnknownUserID  int64 = 9204
)

// setupDailySummaryDB opens a throwaway database with the history and access
// tables and points the DAL at it.
func setupDailySummaryDB(t *testing.T) *gorm.DB {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/daily_summary.db"), &gorm.Config{
		Logger: logger.Discard,
	})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if err := db.AutoMigrate(&model.History{}, &model.User{}, &model.Setting{},
		&model.Keyword{}, &model.KeywordNotice{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	dal.SetDefault(db)
	dal.User.Invalidate()

	t.Cleanup(func() {
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func seedDailySummaryUser(t *testing.T, db *gorm.DB, userID int64, role int32, enabled bool) {
	t.Helper()

	now := time.Now().Truncate(time.Second)
	row := &model.User{UserID: userID, Role: role, Enabled: enabled, CreatedAt: now, UpdatedAt: now}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("create user %d: %v", userID, err)
	}
	dal.User.Invalidate()
}

func insertDailySummaryHistory(t *testing.T, db *gorm.DB, rows ...*model.History) {
	t.Helper()

	if err := db.Create(rows).Error; err != nil {
		t.Fatalf("insert history: %v", err)
	}
}

// seedDailySummaryMatch records that keyword matched a notice URL, the log the
// digest reads the project code from.
func seedDailySummaryMatch(t *testing.T, db *gorm.DB, id int32, userID int64, keyword, noticeURL string) {
	t.Helper()

	now := time.Now().Truncate(time.Second)
	if err := db.Create(&model.Keyword{
		ID: &id, UserID: userID, Keyword: keyword, Type: int32(model.PROJECT), CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create keyword %d: %v", id, err)
	}
	if err := db.Create(&model.KeywordNotice{
		KeywordID: id, URL: noticeURL, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create keyword notice %d: %v", id, err)
	}
}

func newDailySummaryProcessor(t *testing.T, telegram *fakeTelegram) *InfoProcessor {
	t.Helper()

	telegramBot, err := bot.New("123:token", bot.WithServerURL(telegram.server.URL), bot.WithSkipGetMe())
	if err != nil {
		t.Fatalf("bot.New: %v", err)
	}

	nop := zerolog.Nop()
	return &InfoProcessor{ctx: &BotContext{
		Bot:    telegramBot,
		Logger: &utils.Logger{Logger: &nop},
	}}
}

func sentChatIDs(telegram *fakeTelegram) []string {
	var ids []string
	for _, call := range telegram.ofMethod("sendMessage") {
		ids = append(ids, call.form.Get("chat_id"))
	}
	return ids
}

// sentTexts returns the text of every sendMessage call, in send order.
func sentTexts(telegram *fakeTelegram) []string {
	var texts []string
	for _, call := range telegram.ofMethod("sendMessage") {
		texts = append(texts, call.form.Get("text"))
	}
	return texts
}

func TestSendDailyStarSummaryEmptyDay(t *testing.T) {
	setupDailySummaryDB(t)
	telegram := newFakeTelegram(t)
	processor := newDailySummaryProcessor(t, telegram)

	processor.SendDailyStarSummary(time.Date(2025, 12, 10, 20, 0, 0, 0, schedulerLocation()))

	if ids := sentChatIDs(telegram); len(ids) != 0 {
		t.Fatalf("sendMessage calls = %v, want none", ids)
	}
}

// TestSendDailyStarSummaryFiltersUnauthorisedUsers has four users with starred
// rows: an enabled user, an enabled administrator, a disabled account and one
// with no users row. Only the first two may receive the digest.
func TestSendDailyStarSummaryFiltersUnauthorisedUsers(t *testing.T) {
	db := setupDailySummaryDB(t)
	loc := schedulerLocation()
	at := time.Date(2025, 12, 10, 9, 0, 0, 0, loc)

	seedDailySummaryUser(t, db, dailyAllowedUserID, model.RoleUser, true)
	seedDailySummaryUser(t, db, dailyAdminUserID, model.RoleAdmin, true)
	seedDailySummaryUser(t, db, dailyDisabledUserID, model.RoleUser, false)
	if err := dal.SetSetting(model.SettingAccessMode, model.AccessModeRestricted); err != nil {
		t.Fatalf("set access mode: %v", err)
	}

	for _, userID := range []int64{dailyAllowedUserID, dailyAdminUserID, dailyDisabledUserID, dailyUnknownUserID} {
		insertDailySummaryHistory(t, db, &model.History{
			UserID:        userID,
			URL:           fmt.Sprintf("https://example.com/%d", userID),
			Title:         fmt.Sprintf("notice %d", userID),
			UpdatedAt:     at,
			HasTenderCode: 1,
		})
	}

	telegram := newFakeTelegram(t)
	processor := newDailySummaryProcessor(t, telegram)
	processor.SendDailyStarSummary(at.Add(11 * time.Hour))

	ids := sentChatIDs(telegram)
	if len(ids) != 2 {
		t.Fatalf("sendMessage calls = %v, want 2", ids)
	}
	got := map[string]bool{ids[0]: true, ids[1]: true}
	if !got["9201"] || !got["9202"] {
		t.Errorf("chat ids = %v, want the allowed user and the administrator", ids)
	}

	for _, call := range telegram.ofMethod("sendMessage") {
		text := call.form.Get("text")
		if !strings.Contains(text, "🔥 <b>今日加星公告 1 条</b>") {
			t.Errorf("header missing in %q", text)
		}
		// The entry time is rendered in the scheduler zone.
		if !strings.Contains(text, "09:00") {
			t.Errorf("time missing in %q", text)
		}
		if call.form.Get("parse_mode") != "HTML" {
			t.Errorf("parse_mode = %q, want HTML", call.form.Get("parse_mode"))
		}
	}
}

// TestSendDailyStarSummaryIsolatesSendFailures checks that one failing chat
// does not stop the digest for the users after it.
func TestSendDailyStarSummaryIsolatesSendFailures(t *testing.T) {
	db := setupDailySummaryDB(t)
	loc := schedulerLocation()
	at := time.Date(2025, 12, 10, 9, 0, 0, 0, loc)

	userIDs := []int64{9301, 9302, 9303}
	for _, userID := range userIDs {
		insertDailySummaryHistory(t, db, &model.History{
			UserID:        userID,
			URL:           fmt.Sprintf("https://example.com/%d", userID),
			Title:         "notice",
			UpdatedAt:     at,
			HasTenderCode: 1,
		})
	}

	telegram := newFakeTelegram(t)
	telegram.failFor(userIDs[1])
	processor := newDailySummaryProcessor(t, telegram)
	processor.SendDailyStarSummary(at.Add(11 * time.Hour))

	ids := sentChatIDs(telegram)
	want := []string{"9301", "9302", "9303"}
	if len(ids) != len(want) {
		t.Fatalf("sendMessage calls = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Errorf("call[%d] = %q, want %q", i, ids[i], want[i])
		}
	}
}

func TestRenderDailySummaryEscapesHTML(t *testing.T) {
	loc := schedulerLocation()
	at := time.Date(2025, 12, 10, 15, 4, 0, 0, loc)
	items := []*model.History{
		{UserID: 1, URL: `https://example.com/a?x=1&y="2"`, Title: `<b> & "`, UpdatedAt: at, HasTenderCode: 1},
		{UserID: 1, URL: "javascript:alert(1)", Title: "plain", UpdatedAt: at, HasTenderCode: 1},
	}
	// A synthetic code with markup characters: the real ones come from the
	// regex, but the renderer must not trust its input.
	codes := map[string]string{`https://example.com/a?x=1&y="2"`: `<C&>`}

	text := renderDailySummary(items, codes, "", loc)

	if strings.Contains(text, `<b> &`) {
		t.Errorf("title was not escaped:\n%s", text)
	}
	if !strings.Contains(text, "&lt;b&gt; &amp; &#34;") {
		t.Errorf("escaped title missing:\n%s", text)
	}
	if !strings.Contains(text, `href="https://example.com/a?x=1&amp;y=&#34;2&#34;"`) {
		t.Errorf("escaped href missing:\n%s", text)
	}
	if !strings.Contains(text, `[&lt;C&amp;&gt;]`) {
		t.Errorf("escaped tender code missing:\n%s", text)
	}
	// The javascript: row stays text: exactly one anchor in the message.
	if anchors := strings.Count(text, "<a href="); anchors != 1 {
		t.Errorf("anchors = %d, want 1:\n%s", anchors, text)
	}
	if !strings.Contains(text, "2. plain · 15:04") {
		t.Errorf("non-http title missing:\n%s", text)
	}
}

// TestSendDailyStarSummaryShowsTenderCode covers the code recovered from the
// keyword log: first match wins and an uncoded URL still renders.
func TestSendDailyStarSummaryShowsTenderCode(t *testing.T) {
	db := setupDailySummaryDB(t)
	loc := schedulerLocation()
	at := time.Date(2025, 12, 10, 9, 0, 0, 0, loc)
	const userID int64 = 9401

	coded := "https://example.com/coded"
	plain := "https://example.com/plain"
	insertDailySummaryHistory(t, db,
		&model.History{UserID: userID, URL: coded, Title: "coded notice", UpdatedAt: at, HasTenderCode: 1},
		&model.History{UserID: userID, URL: plain, Title: "plain notice", UpdatedAt: at.Add(-time.Hour), HasTenderCode: 1},
	)
	seedDailySummaryMatch(t, db, 1, userID, "some keyword", coded)
	seedDailySummaryMatch(t, db, 2, userID, "2024-AB-C1", coded)
	seedDailySummaryMatch(t, db, 3, userID, "2025-CD-E2", coded)
	seedDailySummaryMatch(t, db, 4, userID, "another keyword", plain)

	telegram := newFakeTelegram(t)
	processor := newDailySummaryProcessor(t, telegram)
	processor.SendDailyStarSummary(at.Add(11 * time.Hour))

	texts := sentTexts(telegram)
	if len(texts) != 1 {
		t.Fatalf("sendMessage texts = %d, want 1", len(texts))
	}
	text := texts[0]
	if !strings.Contains(text, "[2024-AB-C1]") {
		t.Errorf("tender code missing:\n%s", text)
	}
	if strings.Contains(text, "2025-CD-E2") {
		t.Errorf("a later matching code was rendered:\n%s", text)
	}
	if !strings.Contains(text, "plain notice") {
		t.Errorf("uncoded line missing:\n%s", text)
	}
	if strings.Index(text, "coded notice") > strings.Index(text, "plain notice") {
		t.Errorf("lines are not newest first:\n%s", text)
	}
}

// TestRenderDailySummaryOrdersNewestFirst pins the order: newest first, like
// the Mini App's Today list, without reordering the caller's slice.
func TestRenderDailySummaryOrdersNewestFirst(t *testing.T) {
	loc := schedulerLocation()
	at := time.Date(2025, 12, 10, 15, 4, 0, 0, loc)
	items := []*model.History{
		{UserID: 1, URL: "https://example.com/old", Title: "old", UpdatedAt: at.Add(-2 * time.Hour)},
		{UserID: 1, URL: "https://example.com/new", Title: "new", UpdatedAt: at},
		{UserID: 1, URL: "https://example.com/mid", Title: "mid", UpdatedAt: at.Add(-time.Hour)},
	}

	text := renderDailySummary(items, nil, "", loc)

	want := []string{
		"1. <a href=\"https://example.com/new\">new</a>",
		"2. <a href=\"https://example.com/mid\">mid</a>",
		"3. <a href=\"https://example.com/old\">old</a>",
	}
	for _, line := range want {
		if !strings.Contains(text, line) {
			t.Errorf("missing %q in:\n%s", line, text)
		}
	}
	if items[0].Title != "old" {
		t.Errorf("renderDailySummary reordered the caller's slice")
	}
}

func TestRenderDailySummaryTruncatesLongDay(t *testing.T) {
	loc := schedulerLocation()
	at := time.Date(2025, 12, 10, 15, 4, 0, 0, loc)

	items := make([]*model.History, 200)
	for i := range items {
		items[i] = &model.History{
			UserID:        1,
			URL:           fmt.Sprintf("https://example.com/%d", i),
			Title:         strings.Repeat("公告", 40),
			UpdatedAt:     at,
			HasTenderCode: 1,
		}
	}

	text := renderDailySummary(items, nil, "magnet_bot", loc)

	if units := visibleUnits(text); units > maxMessageUnits {
		t.Errorf("message charges %d units, limit is %d", units, maxMessageUnits)
	}
	if !strings.HasPrefix(text, "🔥 <b>今日加星公告 200 条</b>") {
		t.Errorf("header = %q", strings.SplitN(text, "\n", 2)[0])
	}
	if !strings.Contains(text, "另有") {
		t.Errorf("missing the omitted-count tail")
	}
	if !strings.Contains(text, `<a href="https://t.me/magnet_bot">查看全部</a>`) {
		t.Errorf("missing the bot entry point in the tail:\n%s", text[strings.LastIndex(text, "\n")+1:])
	}
	if anchors, closes := strings.Count(text, "<a href="), strings.Count(text, "</a>"); anchors != closes {
		t.Errorf("anchors = %d, closes = %d: tags are unbalanced", anchors, closes)
	}

	// Without a configured bot name the tail keeps the count but drops the
	// link, since there is nowhere to point it.
	plain := renderDailySummary(items, nil, "", loc)
	if !strings.Contains(plain, "另有") {
		t.Errorf("missing the omitted-count tail without a bot name")
	}
	if strings.Contains(plain, "t.me/") {
		t.Errorf("unexpected bot link without a bot name")
	}
}

// TestSendDailyStarSummarySkipsLateRun pins the guard: a run after midnight
// must not summarize the day that just started.
func TestSendDailyStarSummarySkipsLateRun(t *testing.T) {
	db := setupDailySummaryDB(t)
	loc := schedulerLocation()

	insertDailySummaryHistory(t, db,
		&model.History{UserID: 1, URL: "https://example.com/yesterday", Title: "yesterday", UpdatedAt: time.Date(2025, 12, 10, 15, 0, 0, 0, loc), HasTenderCode: 1},
		&model.History{UserID: 1, URL: "https://example.com/today", Title: "today", UpdatedAt: time.Date(2025, 12, 11, 0, 10, 0, 0, loc), HasTenderCode: 1},
	)

	telegram := newFakeTelegram(t)
	processor := newDailySummaryProcessor(t, telegram)
	processor.SendDailyStarSummary(time.Date(2025, 12, 11, 0, 30, 0, 0, loc))

	if ids := sentChatIDs(telegram); len(ids) != 0 {
		t.Fatalf("sendMessage calls = %v, want none", ids)
	}
}

func TestScheduleDailyStarSummary(t *testing.T) {
	nop := zerolog.Nop()
	ctx := &BotContext{
		Logger:    &utils.Logger{Logger: &nop},
		scheduler: gocron.NewScheduler(schedulerLocation()),
	}
	ctx.scheduleDailyStarSummary()

	jobs := ctx.scheduler.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
	job := jobs[0]
	if job.ScheduledAtTime() != "20:00" {
		t.Errorf("at time = %q, want 20:00", job.ScheduledAtTime())
	}
	if job.ScheduledUnit() != "days" || job.ScheduledInterval() != 1 {
		t.Errorf("schedule = every %d %s, want every day", job.ScheduledInterval(), job.ScheduledUnit())
	}
	if got := ctx.scheduler.Location().String(); got != "Asia/Shanghai" {
		t.Errorf("location = %q, want Asia/Shanghai", got)
	}
}
