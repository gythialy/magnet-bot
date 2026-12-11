package dal

import "gorm.io/gorm"

// findByPage runs one page of an already filtered and ordered query and
// returns it together with the total number of matching rows.
//
// It keeps the short-circuit the generated FindByPage had: when the page
// comes back short (fewer rows than the limit, but at least one), the total
// is offset+len(rows) and no COUNT query runs — the caller asked past the
// last row, so the total is known. A full page, an empty page and a
// non-positive limit all fall through to the explicit count. The count query
// is built from a fresh statement without limit/offset, so it counts the
// same filter the page was read with instead of reusing a spent one.
//
// The query must already carry its model (or table): the count derives from
// it, exactly like the per-table helpers did under the generated layer.
func findByPage[T any](query *gorm.DB, offset, limit int) ([]*T, int64, error) {
	var rows []*T
	if err := query.Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}

	if size := len(rows); 0 < limit && 0 < size && size < limit {
		return rows, int64(size + offset), nil
	}

	var total int64
	if err := query.Offset(-1).Limit(-1).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}
