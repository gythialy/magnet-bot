package model

import (
	"time"
)

const TableNameAlarm = "alarms"

// Column names of the alarms table, for DAL queries that cannot use the struct
// tags being compiled in. They must match the gorm tags below;
// column_consistency_test.go checks every one against its tag.
const (
	ColumnAlarmUserID     = "user_id"
	ColumnAlarmCreditCode = "credit_code"
	ColumnAlarmCreditName = "credit_name"
	ColumnAlarmStartDate  = "start_date"
)

// Alarm mapped from table <alarms>
type Alarm struct {
	UserID           int64      `gorm:"column:user_id;primaryKey;autoIncrement:false" json:"userId"`
	BusinessID       string     `gorm:"column:business_id;not null" json:"businessId"`
	CreditName       string     `gorm:"column:credit_name;not null" json:"creditName"`
	CreditCode       string     `gorm:"column:credit_code;primaryKey;autoIncrement:false;not null" json:"creditCode"`
	StartDate        time.Time  `gorm:"column:start_date;not null" json:"startDate"`
	EndDate          *time.Time `gorm:"column:end_date" json:"endDate"`
	DetailReason     *string    `gorm:"column:detail_reason" json:"detailReason"`
	HandleDepartment *string    `gorm:"column:handle_department" json:"handleDepartment"`
	HandleUnit       *string    `gorm:"column:handle_unit" json:"handleUnit"`
	HandleResult     *string    `gorm:"column:handle_result" json:"handleResult"`
	PageUrl1         string     `gorm:"column:page_url1;not null" json:"pageUrl1"`
	NoticeID         string     `gorm:"column:notice_id;not null" json:"noticeId"`
	OriginNoticeID   *string    `gorm:"column:origin_notice_id" json:"originNoticeId"`
	PageUrl2         *string    `gorm:"column:page_url2" json:"pageUrl2"`
	Title            *string    `gorm:"column:title" json:"title"`
}

// TableName Alarm's table name
func (*Alarm) TableName() string {
	return TableNameAlarm
}
