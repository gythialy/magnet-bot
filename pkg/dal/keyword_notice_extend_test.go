package dal

import (
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/gythialy/magnet/pkg/model"
	"gorm.io/gorm"
)

func setupKeywordNoticeTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/keyword_notice.db"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.KeywordNotice{}, &model.Keyword{}); err != nil {
		t.Fatal(err)
	}
	SetDefault(db)
	return db
}

// TestMarkKeywordMatchDeduplicates guards the counter's dedupe: the same notice
// must be recorded once per keyword, so re-crawling a window cannot inflate the
// number of related notices.
func TestMarkKeywordMatchDeduplicates(t *testing.T) {
	setupKeywordNoticeTestDB(t)
	const url = "https://example.com/notice/1"

	fresh, err := MarkKeywordMatch(1, url)
	if err != nil || !fresh {
		t.Fatalf("first MarkKeywordMatch() = %v, %v; want true, nil", fresh, err)
	}

	fresh, err = MarkKeywordMatch(1, url)
	if err != nil || fresh {
		t.Fatalf("duplicate MarkKeywordMatch() = %v, %v; want false, nil", fresh, err)
	}

	// Another keyword matching the same notice is a new pair.
	fresh, err = MarkKeywordMatch(2, url)
	if err != nil || !fresh {
		t.Fatalf("other keyword MarkKeywordMatch() = %v, %v; want true, nil", fresh, err)
	}
}

// TestKeywordMatchesByURL pins the read that recovers a project code: the join
// stays scoped to one account and returns keywords in id order.
func TestKeywordMatchesByURL(t *testing.T) {
	db := setupKeywordNoticeTestDB(t)

	const (
		sharedURL = "https://example.com/notice/shared"
		otherURL  = "https://example.com/notice/other"
	)
	first, second, foreign := int32(1), int32(2), int32(3)
	now := time.Now().Truncate(time.Second)
	if err := db.Create([]*model.Keyword{
		{ID: &first, UserID: 1, Keyword: "2024-AB-C1", Type: int32(model.PROJECT), CreatedAt: now},
		{ID: &second, UserID: 1, Keyword: "plain word", Type: int32(model.PROJECT), CreatedAt: now},
		{ID: &foreign, UserID: 2, Keyword: "2025-CD-E2", Type: int32(model.PROJECT), CreatedAt: now},
	}).Error; err != nil {
		t.Fatalf("create keywords: %v", err)
	}
	if err := db.Create([]*model.KeywordNotice{
		{KeywordID: first, URL: sharedURL, CreatedAt: now},
		{KeywordID: second, URL: sharedURL, CreatedAt: now},
		{KeywordID: foreign, URL: sharedURL, CreatedAt: now},
		{KeywordID: first, URL: otherURL, CreatedAt: now},
	}).Error; err != nil {
		t.Fatalf("create keyword notices: %v", err)
	}

	got, err := KeywordMatchesByURL(1, []string{sharedURL, "https://example.com/notice/none"})
	if err != nil {
		t.Fatalf("KeywordMatchesByURL() error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("urls = %v, want only the shared one", got)
	}
	want := []string{"2024-AB-C1", "plain word"}
	if strings.Join(got[sharedURL], ",") != strings.Join(want, ",") {
		t.Errorf("keywords = %v, want %v", got[sharedURL], want)
	}

	if empty, err := KeywordMatchesByURL(1, nil); err != nil || len(empty) != 0 {
		t.Errorf("KeywordMatchesByURL(nil) = %v, %v; want an empty map and nil", empty, err)
	}
}

// TestPruneKeywordMatches keeps the dedupe log bounded.
func TestPruneKeywordMatches(t *testing.T) {
	db := setupKeywordNoticeTestDB(t)
	now := time.Now()

	if err := db.Create(&model.KeywordNotice{
		KeywordID: 1,
		URL:       "https://example.com/old",
		CreatedAt: now.Add(-40 * 24 * time.Hour),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := MarkKeywordMatch(1, "https://example.com/fresh"); err != nil {
		t.Fatal(err)
	}

	removed, err := PruneKeywordMatches(now)
	if err != nil {
		t.Fatalf("PruneKeywordMatches() error = %v", err)
	}
	if removed != 1 {
		t.Fatalf("PruneKeywordMatches() removed %d rows, want 1", removed)
	}

	var remaining int64
	if err := db.Model(&model.KeywordNotice{}).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("%d rows left, want 1", remaining)
	}
}
