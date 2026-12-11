package model

import (
	"time"
)

const TableNameHistory = "histories"

// Column names of the histories table, for DAL queries that cannot use the
// struct tags being compiled in. They must match the gorm tags below;
// column_consistency_test.go checks every one against its tag.
const (
	ColumnHistoryUserID        = "user_id"
	ColumnHistoryURL           = "url"
	ColumnHistoryUpdatedAt     = "updated_at"
	ColumnHistoryTitle         = "title"
	ColumnHistoryHasTenderCode = "has_tender_code"
)

// History mapped from table <histories>
type History struct {
	UserID        int64     `gorm:"column:user_id;primaryKey;autoIncrement:false" json:"userId"`
	URL           string    `gorm:"column:url;primaryKey;not null" json:"url"`
	UpdatedAt     time.Time `gorm:"column:updated_at;not null" json:"updatedAt"`
	Title         string    `gorm:"column:title;not null" json:"title"`
	HasTenderCode int32     `gorm:"column:has_tender_code;not null;default:0" json:"hasTenderCode"`
}

// TableName History's table name
func (*History) TableName() string {
	return TableNameHistory
}
