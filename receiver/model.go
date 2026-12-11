package main

import (
	"time"

	"gorm.io/datatypes"
)

type Intake struct {
	ID        int64     `gorm:"column:id;primaryKey"`
	CreatedAt time.Time `gorm:"column:created_at"`
	AccountID int64     `gorm:"column:account_id;not null"`
	GroupID   *int64    `gorm:"column:group_id"`
	Name      string    `gorm:"column:name;not null"`
	Protocol  string    `gorm:"column:protocol;not null"`
	Port      int       `gorm:"column:port;not null"`
	AutoAdd   bool      `gorm:"column:auto_add;not null;default:true"`
}

func (Intake) TableName() string {
	return "intakes"
}

type System struct {
	ID        int64  `gorm:"column:id;primaryKey"`
	AccountID int64  `gorm:"column:account_id;not null"`
	Name      string `gorm:"column:name;not null"`
}

func (System) TableName() string {
	return "systems"
}

type SystemIP struct {
	ID       int64  `gorm:"column:id;primaryKey"`
	SystemID int64  `gorm:"column:system_id;not null"`
	IP       string `gorm:"column:ip;type:inet;not null"`
}

func (SystemIP) TableName() string {
	return "system_ip"
}

type SyslogEvent struct {
	ID             int64          `gorm:"column:id;primaryKey"`
	ReceivedAt     time.Time      `gorm:"column:received_at;not null;default:now()"`
	AccountID      int64          `gorm:"column:account_id;not null"`
	System         *string        `gorm:"column:system"`
	SourceIP       string         `gorm:"column:source_ip;type:inet;not null"`
	SourcePort     *int           `gorm:"column:source_port"`
	Transport      string         `gorm:"column:transport;not null;default:udp"`
	RawMessage     string         `gorm:"column:raw_message;not null"`
	Pri            *int           `gorm:"column:pri"`
	Facility       *int           `gorm:"column:facility"`
	Severity       *int           `gorm:"column:severity"`
	SyslogVersion  *int           `gorm:"column:syslog_version"`
	EventTime      *time.Time     `gorm:"column:event_time"`
	Hostname       *string        `gorm:"column:hostname"`
	AppName        *string        `gorm:"column:app_name"`
	ProcID         *string        `gorm:"column:procid"`
	MsgID          *string        `gorm:"column:msgid"`
	StructuredData datatypes.JSON `gorm:"column:structured_data;type:jsonb"`
	Message        *string        `gorm:"column:message"`
}

func (SyslogEvent) TableName() string {
	return "syslog_events"
}
