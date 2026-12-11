package model

import (
	"reflect"
	"strings"
	"testing"
)

// tagColumnValue returns the column named by a field's gorm tag, or "" when
// the tag carries no column setting (the column then comes from the field
// name by convention and cannot drift against a constant).
func tagColumnValue(field reflect.StructField) string {
	tag, ok := field.Tag.Lookup("gorm")
	if !ok {
		return ""
	}
	for setting := range strings.SplitSeq(tag, ";") {
		name, value, _ := strings.Cut(setting, ":")
		if name == "column" {
			return value
		}
	}
	return ""
}

// columnCheck pairs one Column<Table>* constant with the struct field whose
// gorm tag must carry the same column name.
type columnCheck struct {
	name  string
	value string
	field string
}

// tableColumns is one model's column constants and the model they name.
type tableColumns struct {
	model   any
	columns []columnCheck
}

// TestColumnConstantsMatchTags pins every Column<Table>* constant to the gorm
// tag of the model it names. The constants exist so DAL queries can spell a
// column without a string literal; without this check a renamed tag would
// leave the DAL querying a column that no longer exists, silently, until the
// query ran against a real database.
func TestColumnConstantsMatchTags(t *testing.T) {
	tables := []tableColumns{
		{
			model: Alarm{},
			columns: []columnCheck{
				{"ColumnAlarmUserID", ColumnAlarmUserID, "UserID"},
				{"ColumnAlarmCreditCode", ColumnAlarmCreditCode, "CreditCode"},
				{"ColumnAlarmCreditName", ColumnAlarmCreditName, "CreditName"},
				{"ColumnAlarmStartDate", ColumnAlarmStartDate, "StartDate"},
			},
		},
		{
			model: History{},
			columns: []columnCheck{
				{"ColumnHistoryUserID", ColumnHistoryUserID, "UserID"},
				{"ColumnHistoryURL", ColumnHistoryURL, "URL"},
				{"ColumnHistoryUpdatedAt", ColumnHistoryUpdatedAt, "UpdatedAt"},
				{"ColumnHistoryTitle", ColumnHistoryTitle, "Title"},
				{"ColumnHistoryHasTenderCode", ColumnHistoryHasTenderCode, "HasTenderCode"},
			},
		},
		{
			model: Keyword{},
			columns: []columnCheck{
				{"ColumnKeywordUserID", ColumnKeywordUserID, "UserID"},
				{"ColumnKeywordType", ColumnKeywordType, "Type"},
				{"ColumnKeywordArchivedAt", ColumnKeywordArchivedAt, "ArchivedAt"},
				{"ColumnKeywordDeletedAt", ColumnKeywordDeletedAt, "DeletedAt"},
				{"ColumnKeywordCounter", ColumnKeywordCounter, "Counter"},
				{"ColumnKeywordKeyword", ColumnKeywordKeyword, "Keyword"},
				{"ColumnKeywordID", ColumnKeywordID, "ID"},
			},
		},
		{
			model: User{},
			columns: []columnCheck{
				{"ColumnUserUserID", ColumnUserUserID, "UserID"},
				{"ColumnUserUpdatedAt", ColumnUserUpdatedAt, "UpdatedAt"},
				{"ColumnUserRole", ColumnUserRole, "Role"},
				{"ColumnUserEnabled", ColumnUserEnabled, "Enabled"},
				{"ColumnUserRemark", ColumnUserRemark, "Remark"},
				{"ColumnUserFromEnv", ColumnUserFromEnv, "FromEnv"},
				{"ColumnUserLastSeen", ColumnUserLastSeen, "LastSeen"},
			},
		},
		{
			model: Setting{},
			columns: []columnCheck{
				{"ColumnSettingKey", ColumnSettingKey, "Key"},
				{"ColumnSettingUpdatedAt", ColumnSettingUpdatedAt, "UpdatedAt"},
			},
		},
		{
			model: KeywordNotice{},
			columns: []columnCheck{
				{"ColumnKeywordNoticeKeywordID", ColumnKeywordNoticeKeywordID, "KeywordID"},
				{"ColumnKeywordNoticeURL", ColumnKeywordNoticeURL, "URL"},
				{"ColumnKeywordNoticeCreatedAt", ColumnKeywordNoticeCreatedAt, "CreatedAt"},
			},
		},
		{
			model: NoticeContent{},
			columns: []columnCheck{
				{"ColumnNoticeContentURL", ColumnNoticeContentURL, "URL"},
				{"ColumnNoticeContentHTML", ColumnNoticeContentHTML, "HTML"},
				{"ColumnNoticeContentFetchedAt", ColumnNoticeContentFetchedAt, "FetchedAt"},
			},
		},
		{
			model: PendingAttachment{},
			columns: []columnCheck{
				{"ColumnPendingAttachmentUserID", ColumnPendingAttachmentUserID, "UserID"},
				{"ColumnPendingAttachmentURL", ColumnPendingAttachmentURL, "URL"},
				{"ColumnPendingAttachmentNextAttemptAt", ColumnPendingAttachmentNextAttemptAt, "NextAttemptAt"},
				{"ColumnPendingAttachmentLockedUntil", ColumnPendingAttachmentLockedUntil, "LockedUntil"},
				{"ColumnPendingAttachmentAttempts", ColumnPendingAttachmentAttempts, "Attempts"},
				{"ColumnPendingAttachmentLastError", ColumnPendingAttachmentLastError, "LastError"},
			},
		},
	}

	for _, tbl := range tables {
		modelType := reflect.TypeOf(tbl.model)
		for _, col := range tbl.columns {
			field, ok := modelType.FieldByName(col.field)
			if !ok {
				t.Errorf("%s: model %s has no field %s", col.name, modelType.Name(), col.field)
				continue
			}
			if got := tagColumnValue(field); got != col.value {
				t.Errorf("%s = %q, but %s.%s tag column is %q", col.name, col.value, modelType.Name(), col.field, got)
			}
		}
	}
}
