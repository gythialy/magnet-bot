package dal

import (
	"time"

	"github.com/gythialy/magnet/pkg/model"
	"gorm.io/gorm/clause"
)

// EnqueueAttachment records a notice whose PDF attachment still has to be
// delivered.
//
// The (user_id, url) primary key makes this an upsert: a notice that fails
// again — a forced re-push, for instance — refreshes the existing row, resets
// its retry budget and points at the newest announced message instead of
// queueing a second attachment for the same page.
func EnqueueAttachment(a *model.PendingAttachment) error {
	return Q.db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: model.ColumnPendingAttachmentUserID}, {Name: model.ColumnPendingAttachmentURL}},
		DoUpdates: clause.AssignmentColumns([]string{
			"reply_to",
			"title",
			"tender_code",
			model.ColumnPendingAttachmentAttempts,
			model.ColumnPendingAttachmentNextAttemptAt,
			model.ColumnPendingAttachmentLockedUntil,
			model.ColumnPendingAttachmentLastError,
		}),
	}).Create(a).Error
}

// DueAttachments returns the pending attachments that are due at now and not
// claimed by another worker, oldest deadline first.
func DueAttachments(now time.Time, limit int) ([]model.PendingAttachment, error) {
	rows := make([]model.PendingAttachment, 0, limit)
	err := Q.db.
		Where(model.ColumnPendingAttachmentNextAttemptAt+" <= ? AND "+model.ColumnPendingAttachmentLockedUntil+" <= ?", now, now).
		Order(model.ColumnPendingAttachmentNextAttemptAt).
		Limit(limit).
		Find(&rows).Error
	return rows, err
}

// ClaimAttachment takes the lease on one pending attachment. It reports whether
// this caller won the row; a loser must leave it alone. The conditional update
// is what keeps a shared database free of duplicate attachments.
func ClaimAttachment(userID int64, url string, now, leaseUntil time.Time) (bool, error) {
	res := Q.db.Model(&model.PendingAttachment{}).
		Where(model.ColumnPendingAttachmentUserID+" = ? AND "+model.ColumnPendingAttachmentURL+" = ? AND "+model.ColumnPendingAttachmentLockedUntil+" <= ?", userID, url, now).
		Update(model.ColumnPendingAttachmentLockedUntil, leaseUntil)
	return res.RowsAffected == 1, res.Error
}

// CompleteAttachment drops the row once the attachment has been delivered.
func CompleteAttachment(userID int64, url string) error {
	return Q.db.Where(model.ColumnPendingAttachmentUserID+" = ? AND "+model.ColumnPendingAttachmentURL+" = ?", userID, url).
		Delete(&model.PendingAttachment{}).Error
}

// RescheduleAttachment records a failed attempt and releases the lease so the
// row becomes due again at next.
func RescheduleAttachment(userID int64, url string, next time.Time, attempts int, lastErr string) error {
	res := Q.db.Model(&model.PendingAttachment{}).
		Where(model.ColumnPendingAttachmentUserID+" = ? AND "+model.ColumnPendingAttachmentURL+" = ?", userID, url).
		Updates(map[string]any{
			model.ColumnPendingAttachmentAttempts:      attempts,
			model.ColumnPendingAttachmentNextAttemptAt: next,
			model.ColumnPendingAttachmentLockedUntil:   time.Time{},
			model.ColumnPendingAttachmentLastError:     lastErr,
		})
	return res.Error
}
