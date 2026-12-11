package dal

import (
	"time"

	"github.com/gythialy/magnet/pkg/model"
)

// keywordNoticeRetention bounds the dedupe log: a notice that has left the
// crawl window can no longer be matched again, so older rows are useless.
const keywordNoticeRetention = 30 * 24 * time.Hour

// MarkKeywordMatch records that keywordID matched url and reports whether the
// pair is new. The primary key makes it idempotent, so the caller can count
// distinct notices per keyword without a read-modify-write race.
func MarkKeywordMatch(keywordID int32, url string) (bool, error) {
	return InsertIfAbsent(Q.db, &model.KeywordNotice{
		KeywordID: keywordID,
		URL:       url,
		CreatedAt: time.Now(),
	}, model.ColumnKeywordNoticeKeywordID, model.ColumnKeywordNoticeURL)
}

// PruneKeywordMatches drops dedupe rows older than the retention window and
// reports how many were removed.
func PruneKeywordMatches(now time.Time) (int64, error) {
	res := Q.db.Where(model.ColumnKeywordNoticeCreatedAt+" < ?", now.Add(-keywordNoticeRetention)).
		Delete(&model.KeywordNotice{})
	return res.RowsAffected, res.Error
}

// KeywordMatchesByURL returns one account's matched keywords per notice URL,
// in keyword-id order: the starred row itself only keeps a boolean.
func KeywordMatchesByURL(userID int64, urls []string) (map[string][]string, error) {
	matches := make(map[string][]string, len(urls))
	if len(urls) == 0 {
		return matches, nil
	}

	type row struct {
		URL     string
		Keyword string
	}

	var rows []row
	// The JOIN carries the soft-delete predicate explicitly: Table() has no
	// model to attach it to, and a deleted keyword must not resurface here.
	err := Q.db.Table("keyword_notices AS kn").
		Select("kn."+model.ColumnKeywordNoticeURL+" AS url, k."+model.ColumnKeywordKeyword+" AS keyword").
		Joins("JOIN "+model.TableNameKeyword+" AS k ON k."+model.ColumnKeywordID+" = kn."+model.ColumnKeywordNoticeKeywordID).
		Where("k."+model.ColumnKeywordUserID+" = ? AND k."+model.ColumnKeywordDeletedAt+" IS NULL AND kn."+model.ColumnKeywordNoticeURL+" IN ?", userID, urls).
		Order("kn." + model.ColumnKeywordNoticeURL + ", k." + model.ColumnKeywordID).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	for _, r := range rows {
		matches[r.URL] = append(matches[r.URL], r.Keyword)
	}
	return matches, nil
}

// KeywordLastHits returns the newest match time per keyword for one account.
//
// The dedupe log is pruned after keywordNoticeRetention, so a keyword that is
// absent has had no match since the window opened — not "never matched". The
// caller must say so in those words; the row's lifetime counter is what answers
// "never".
func KeywordLastHits(userID int64) (map[int32]time.Time, error) {
	type hit struct {
		KeywordID int32
		CreatedAt time.Time
	}

	var rows []hit
	// Same soft-delete predicate as KeywordMatchesByURL: the dedupe log of a
	// deleted keyword must not answer for it.
	err := Q.db.Table("keyword_notices AS kn").
		Select("kn."+model.ColumnKeywordNoticeKeywordID+" AS keyword_id, kn."+model.ColumnKeywordNoticeCreatedAt+" AS created_at").
		Joins("JOIN "+model.TableNameKeyword+" AS k ON k."+model.ColumnKeywordID+" = kn."+model.ColumnKeywordNoticeKeywordID).
		Where("k."+model.ColumnKeywordUserID+" = ? AND k."+model.ColumnKeywordDeletedAt+" IS NULL", userID).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	latest := make(map[int32]time.Time, len(rows))
	for _, row := range rows {
		if row.CreatedAt.After(latest[row.KeywordID]) {
			latest[row.KeywordID] = row.CreatedAt
		}
	}
	return latest, nil
}
