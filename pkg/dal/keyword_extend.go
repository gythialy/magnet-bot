package dal

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gythialy/magnet/pkg/model"
	"gorm.io/gorm"
)

// keyword is the DAO for keywords. It carries no state: every method reads
// Q.db, which is what keeps the deleted_at scope of model.Keyword attached to
// every query below.
type keyword struct{}

// keywordActivePredicate is the "row is usable" filter shared by the list and
// count queries: an archived keyword keeps its row but must not match.
const keywordActivePredicate = model.ColumnKeywordArchivedAt + " IS NULL"

// Insert adds the keywords that do not exist yet and returns the ones it
// actually stored as a comma-separated list.
//
// It is a compatibility wrapper around InsertMany: the command side has always
// treated a storage failure as "nothing added" and has no error path to report
// it on, so the error is still swallowed here. New callers that need the real
// failure use InsertMany directly.
func (k *keyword) Insert(keywords []string, userId int64, t model.KeywordType) string {
	added, _, err := k.InsertMany(userId, t, keywords)
	if err != nil || len(added) == 0 {
		return ""
	}
	return strings.Join(added, ", ")
}

// InsertMany stores the keywords the user does not have yet under the given
// type and reports what was created and what was already there.
//
// Input is trimmed and blank entries are dropped, which is the behaviour the
// command path has always relied on through Insert. Duplicates inside one batch
// are reported as skipped so `added` never names the same keyword twice. The
// error is returned instead of swallowed so an API caller can answer 500 while
// the command wrapper keeps its old "" result.
func (k *keyword) InsertMany(userId int64, t model.KeywordType, keywords []string) (added, skipped []string, err error) {
	// Initialised (not nil) so JSON encodes [] rather than null even when the
	// batch was entirely duplicates.
	added = make([]string, 0, len(keywords))
	skipped = make([]string, 0, len(keywords))
	if len(keywords) == 0 {
		return added, skipped, nil
	}

	candidates := make([]string, 0, len(keywords))
	seen := make(map[string]struct{}, len(keywords))
	for _, keyword := range keywords {
		keyword = strings.TrimSpace(keyword)
		if keyword == "" {
			continue
		}
		if _, ok := seen[keyword]; ok {
			skipped = append(skipped, keyword)
			continue
		}
		seen[keyword] = struct{}{}
		candidates = append(candidates, keyword)
	}
	if len(candidates) == 0 {
		return added, skipped, nil
	}

	// One query for the whole batch replaces the per-keyword COUNT the previous
	// implementation issued. Batches are bounded by the API cap, and a round
	// trip per keyword was the expensive part.
	var existing []*model.Keyword
	if err := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordType+" = ? AND "+model.ColumnKeywordKeyword+" IN ?", userId, int32(t), candidates).
		Find(&existing).Error; err != nil {
		return nil, nil, err
	}
	byKeyword := make(map[string]*model.Keyword, len(existing))
	for _, keyword := range existing {
		byKeyword[keyword.Keyword] = keyword
	}

	data := make([]*model.Keyword, 0, len(candidates))
	restoreIDs := make([]int32, 0)
	for _, keyword := range candidates {
		if row, ok := byKeyword[keyword]; ok {
			// Re-adding an archived word un-archives the row instead of creating
			// a duplicate; it counts as added because it is usable again.
			if row.ArchivedAt != nil {
				added = append(added, keyword)
				if row.ID != nil {
					restoreIDs = append(restoreIDs, *row.ID)
				}
				continue
			}
			skipped = append(skipped, keyword)
			continue
		}
		added = append(added, keyword)
		data = append(data, &model.Keyword{
			Keyword: keyword,
			UserID:  userId,
			Type:    int32(t),
		})
	}
	if len(restoreIDs) > 0 {
		if err := Q.db.Model(&model.Keyword{}).
			Where(model.ColumnKeywordID+" IN ?", restoreIDs).
			UpdateColumn(model.ColumnKeywordArchivedAt, nil).Error; err != nil {
			return nil, nil, err
		}
	}
	if len(data) == 0 {
		return added, skipped, nil
	}
	if err := Q.db.CreateInBatches(data, batchSize).Error; err != nil {
		return nil, nil, err
	}
	return added, skipped, nil
}

// DeleteOwned deletes one keyword by id only while it belongs to the user.
// The ownership predicate is part of the DELETE, not a read followed by a
// write, so a crafted id can never remove another account's row.
//
// The boolean reports whether a row was actually removed, which is what lets
// the API answer 404 for a foreign or already-deleted id instead of a
// misleading 204.
func (k *keyword) DeleteOwned(userId int64, id int32) (bool, error) {
	res := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordID+" = ?", userId, id).
		Delete(&model.Keyword{})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// UpdateOwned renames one keyword by id only while it belongs to the user and
// reports whether a row matched.
//
// A zero RowsAffected cannot be read as "not found": MySQL reports 0 for an
// update that sets the value it already had, so a miss triggers one ownership-
// scoped count to tell "unchanged" from "missing". The count is built from a
// fresh Where chain rather than the one used by the UPDATE: a DAO value must not
// be assumed reusable after a statement ran.
func (k *keyword) UpdateOwned(userId int64, id int32, keyword string) (bool, error) {
	res := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordID+" = ?", userId, id).
		Update(model.ColumnKeywordKeyword, keyword)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return true, nil
	}

	var count int64
	if err := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordID+" = ?", userId, id).
		Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// DeleteByIds deletes the user's keywords by ID and returns the deleted
// "id:keyword" pairs. IDs owned by another user are ignored, so a crafted
// command cannot delete someone else's keywords.
func (k *keyword) DeleteByIds(userId int64, ids string) (string, error) {
	var dbIds []int32
	for raw := range strings.SplitSeq(ids, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if i, err := strconv.ParseInt(raw, 10, 32); err == nil {
			dbIds = append(dbIds, int32(i))
		}
	}
	if len(dbIds) == 0 {
		return "", nil
	}

	var records []*model.Keyword
	if err := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordID+" IN ?", userId, dbIds).
		Find(&records).Error; err != nil {
		return "", err
	}
	if len(records) == 0 {
		return "", nil
	}

	result := make([]string, 0, len(records))
	for _, r := range records {
		result = append(result, fmt.Sprintf("%d:%s", *r.ID, r.Keyword))
	}
	// Soft-delete by primary key: already-deleted rows stay out of the
	// result (the Find above is scoped by deleted_at), so nothing is
	// counted twice and no caller depends on a repeat-delete count.
	if res := Q.db.Delete(records); res.Error != nil {
		return "", res.Error
	}
	return strings.Join(result, ";"), nil
}

// GetByUserIdAndType returns the user's active keywords of one type.
func (k *keyword) GetByUserIdAndType(userId int64, t model.KeywordType) []*model.Keyword {
	return k.GetByUserIdAndTypeIncludingArchived(userId, t, false)
}

// GetByUserIdAndTypeIncludingArchived returns the user's keywords of one type,
// archived ones included when includeArchived is set.
func (k *keyword) GetByUserIdAndTypeIncludingArchived(userId int64, t model.KeywordType, includeArchived bool) []*model.Keyword {
	query := Q.db.Model(&model.Keyword{}).Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordType+" = ?", userId, int32(t))
	if !includeArchived {
		query = query.Where(keywordActivePredicate)
	}
	var result []*model.Keyword
	if err := query.Find(&result).Error; err != nil {
		return nil
	}
	return result
}

func (k *keyword) GetKeywords(userId int64, t model.KeywordType) []string {
	result := k.GetByUserIdAndType(userId, t)
	seen := make(map[string]struct{}, len(result))
	keywords := make([]string, 0, len(result))
	for _, value := range result {
		if _, ok := seen[value.Keyword]; ok {
			continue
		}
		seen[value.Keyword] = struct{}{}
		keywords = append(keywords, value.Keyword)
	}
	return keywords
}

// GetOwned reads one keyword by id only while it belongs to the user. It backs
// the PATCH echo, which must describe exactly what was stored.
func (k *keyword) GetOwned(userId int64, id int32) (*model.Keyword, bool) {
	var row model.Keyword
	if err := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordID+" = ?", userId, id).
		First(&row).Error; err != nil {
		return nil, false
	}
	return &row, true
}

// Create inserts keyword rows as given. It is the hand-written stand-in for the
// generated Create the test seed helpers used; production writes go through
// InsertMany, which owns dedupe and un-archiving.
func (k *keyword) Create(rows ...*model.Keyword) error {
	if len(rows) == 0 {
		return nil
	}
	return Q.db.Create(rows).Error
}

// SetArchivedOwned archives or restores one keyword by id only while it belongs
// to the user. The boolean reports whether a row matched.
//
// A zero RowsAffected cannot be read as "not found": MySQL reports 0 when the
// statement sets the value the row already had, so a miss triggers one
// ownership-scoped count to tell "unchanged" from "missing".
func (k *keyword) SetArchivedOwned(userId int64, id int32, archived bool) (bool, error) {
	var value any
	if archived {
		value = time.Now()
	}
	res := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordID+" = ?", userId, id).
		UpdateColumn(model.ColumnKeywordArchivedAt, value)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return true, nil
	}

	var count int64
	if err := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordID+" = ?", userId, id).
		Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func (k *keyword) Ids() []int64 {
	var result []*model.Keyword
	if err := Q.db.Model(&model.Keyword{}).Distinct(model.ColumnKeywordUserID).Find(&result).Error; err != nil {
		return nil
	}
	ids := make([]int64, 0, len(result))
	for _, m := range result {
		ids = append(ids, m.UserID)
	}
	return ids
}

// UpdateCounter increments counter of the given keyword.
//
// The increment is spelled out as "counter = counter + ?" instead of the
// generated field expression it replaces: the column name is a literal, and
// GORM's UpdateColumn runs the raw string as the new value.
func (k *keyword) UpdateCounter(id, counter int32) error {
	res := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordID+" = ?", id).
		UpdateColumn(model.ColumnKeywordCounter, gorm.Expr(model.ColumnKeywordCounter+" + ?", counter))
	return res.Error
}

// CountByUserId returns how many active keywords of one type the user has.
func (k *keyword) CountByUserId(userId int64, t model.KeywordType) int64 {
	var c int64
	if err := Q.db.Model(&model.Keyword{}).
		Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordType+" = ? AND "+keywordActivePredicate, userId, int32(t)).
		Count(&c).Error; err != nil {
		return 0
	}
	return c
}

// CountAll returns the total number of keyword rows, for the admin status page.
// It keeps the soft-delete scope of the generated Count it replaces, so a
// deleted keyword never inflates the status totals.
func (k *keyword) CountAll() (int64, error) {
	var total int64
	err := Q.db.Model(&model.Keyword{}).Count(&total).Error
	return total, err
}

// KeywordCounts is the per-user active keyword count of each list.
type KeywordCounts struct {
	Project int64
	Alarm   int64
}

// CountByUserIDs returns the active keyword counts of every requested account
// in one grouped query, so the admin list does not issue two queries per row.
// Accounts without keywords are absent from the map (callers read the zero
// value).
func (k *keyword) CountByUserIDs(userIDs []int64) map[int64]KeywordCounts {
	counts := make(map[int64]KeywordCounts, len(userIDs))
	if len(userIDs) == 0 {
		return counts
	}

	rows := make([]struct {
		UserID int64
		Type   int32
		Total  int64
	}, 0, len(userIDs))
	err := Q.db.
		Model(&model.Keyword{}).
		Select(model.ColumnKeywordUserID+", "+model.ColumnKeywordType+", COUNT(*) AS total").
		Where(model.ColumnKeywordUserID+" IN ?", userIDs).
		Where(keywordActivePredicate).
		Group(model.ColumnKeywordUserID + ", " + model.ColumnKeywordType).
		Scan(&rows).Error
	if err != nil {
		return counts
	}

	for _, row := range rows {
		count := counts[row.UserID]
		switch model.KeywordType(row.Type) {
		case model.PROJECT:
			count.Project = row.Total
		case model.ALARM:
			count.Alarm = row.Total
		}
		counts[row.UserID] = count
	}
	return counts
}

// EditById renames the user's keywords. Every entry is "id=keyword"; entries
// that do not parse, or whose ID belongs to another user, are reported back.
func (k *keyword) EditById(userId int64, content []string) error {
	var errs []error
	for idx, entry := range content {
		idText, keyword, ok := strings.Cut(entry, "=")
		if !ok {
			errs = append(errs, fmt.Errorf("invalid entry %d: %s", idx, entry))
			continue
		}
		id, err := strconv.ParseInt(strings.TrimSpace(idText), 10, 32)
		if err != nil {
			errs = append(errs, fmt.Errorf("invalid id at entry %d: %s", idx, entry))
			continue
		}
		keyword = strings.TrimSpace(keyword)
		if keyword == "" {
			continue
		}
		res := Q.db.Model(&model.Keyword{}).
			Where(model.ColumnKeywordUserID+" = ? AND "+model.ColumnKeywordID+" = ?", userId, int32(id)).
			Update(model.ColumnKeywordKeyword, keyword)
		if res.Error != nil {
			errs = append(errs, fmt.Errorf("update keyword %d: %w", id, res.Error))
			continue
		}
		if res.RowsAffected == 0 {
			errs = append(errs, fmt.Errorf("keyword %d not found", id))
		}
	}

	return errors.Join(errs...)
}
