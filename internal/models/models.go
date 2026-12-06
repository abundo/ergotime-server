package models

import (
	"time"
)

// User is a local account used for web GUI and API authentication.
// Table name matches the legacy "users" table.
// Name is the unique login username; FullName is the display / real name.
type User struct {
	ID           int64  `gorm:"column:_id;primaryKey;autoIncrement" json:"id"`
	Name         string `gorm:"column:name;type:text;uniqueIndex;not null" json:"name"`
	FullName     string `gorm:"column:full_name;type:text" json:"full_name"`
	PasswordHash string `gorm:"column:password;type:text;not null" json:"-"`
	Active       bool   `gorm:"column:active;not null;default:true" json:"active"`
	IsAdmin      bool   `gorm:"column:is_admin;not null;default:false" json:"is_admin"`
	// Timezone is an IANA name (for example Europe/Stockholm). Empty means the
	// client should use the browser timezone. Stored report instants stay UTC.
	Timezone  string    `gorm:"column:timezone;type:text;not null;default:''" json:"timezone"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

func (User) TableName() string { return "users" }

// Customer is the top-level billing / work entity (client, company, etc.).
type Customer struct {
	ID          int64     `gorm:"column:_id;primaryKey;autoIncrement" json:"id"`
	Name        string    `gorm:"column:name;type:text;not null" json:"name"`
	Description string    `gorm:"column:description;type:text" json:"description"`
	Active      bool      `gorm:"column:active;not null;default:true" json:"active"`
	CreatedAt   time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

func (Customer) TableName() string { return "customer" }

// Project belongs to a customer (may also represent a cost center).
// Unit is free-text billing unit (e.g. "hours", "kilometers") shown on
// timesheet summaries; the server does not interpret or convert units.
type Project struct {
	ID         int64  `gorm:"column:_id;primaryKey;autoIncrement" json:"id"`
	CustomerID int64  `gorm:"column:customer_id;not null;index" json:"customer_id"`
	Name       string `gorm:"column:name;type:text;not null" json:"name"`
	CostCenter string `gorm:"column:costcenter;type:text" json:"cost_center"`
	Unit       string `gorm:"column:unit;type:text;not null;default:hours" json:"unit"`
	Active     bool   `gorm:"column:active;not null;default:true" json:"active"`
	// IsDefault marks the project chosen when a customer is selected.
	// At most one project per customer is default (partial unique index).
	IsDefault bool      `gorm:"column:is_default;not null;default:false" json:"is_default"`
	CreatedAt time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

func (Project) TableName() string { return "project" }

// Report is one worked interval for a user on a customer.
// The interval is not split across projects. Project notes live in Lines:
// one line attributes the whole interval to that project, and several lines
// share it. ProjectID is the anchor line (the single project, or the
// preselected project when several lines are set) so older filters still match.
// Soft-delete via Deleted flag (client sync protocol).
// Seq is a monotonic server sequence used by clients for incremental sync.
// ClientUUID is an optional client-generated idempotency key (unique when set).
// Invoiced is set server-side when a timesheet is marked billed (not synced from clients).
type Report struct {
	ID         int64      `gorm:"column:_id;primaryKey;autoIncrement" json:"id"`
	UserID     int64      `gorm:"column:user_id;not null;index" json:"user_id"`
	CustomerID int64      `gorm:"column:customer_id;not null;default:0;index" json:"customer_id"`
	ProjectID  int64      `gorm:"column:project_id;not null;index" json:"project_id"`
	Start      time.Time  `gorm:"column:start;not null;index" json:"start"`
	Stop       *time.Time `gorm:"column:stop" json:"stop"`
	Comment    string     `gorm:"column:comment;type:text" json:"comment"`
	Modified   time.Time  `gorm:"column:modified;not null;index" json:"modified"`
	Seq        int64      `gorm:"column:seq;not null;uniqueIndex" json:"seq"`
	Deleted    bool       `gorm:"column:deleted;not null;default:false" json:"deleted"`
	Invoiced   bool       `gorm:"column:invoiced;not null;default:false" json:"invoiced"`
	// ClientUUID is set by desktop clients for idempotent create (retries after timeouts).
	// Stored as nullable text; uniqueness enforced by a partial index in migrate().
	ClientUUID *string `gorm:"column:client_uuid;type:text" json:"client_uuid,omitempty"`
	// Lines is loaded explicitly. LinesSet is true when a write included "lines".
	Lines    []ReportLine `gorm:"-" json:"lines,omitempty"`
	LinesSet bool         `gorm:"-" json:"-"`
	// SeenSeq is the sequence a client says it last stored. Zero means the
	// body did not include seq, which is the web form. It is not a column.
	SeenSeq int64 `gorm:"-" json:"-"`
}

// ReportLine is one project note on a report. The report's start/stop is not
// divided among lines.
type ReportLine struct {
	ID        int64  `gorm:"column:_id;primaryKey;autoIncrement" json:"id,omitempty"`
	ReportID  int64  `gorm:"column:report_id;not null;index" json:"report_id,omitempty"`
	ProjectID int64  `gorm:"column:project_id;not null;index" json:"project_id"`
	Comment   string `gorm:"column:comment;type:text" json:"comment"`
	Position  int    `gorm:"column:position;not null;default:0" json:"position"`
}

func (ReportLine) TableName() string { return "report_line" }

func (Report) TableName() string { return "report" }

// DayShare is how much of one calendar day is billed to a project.
// The day's reports keep their start, stop, and comments. Rows exist only
// after time has been moved. With no rows, each report is billed on its own
// project. Day is YYYY-MM-DD in the timezone used to show the report.
type DayShare struct {
	ID         int64  `gorm:"column:_id;primaryKey;autoIncrement" json:"id"`
	UserID     int64  `gorm:"column:user_id;not null;uniqueIndex:idx_day_share" json:"user_id"`
	CustomerID int64  `gorm:"column:customer_id;not null;uniqueIndex:idx_day_share" json:"customer_id"`
	Day        string `gorm:"column:day;type:text;not null;uniqueIndex:idx_day_share" json:"day"`
	ProjectID  int64  `gorm:"column:project_id;not null;uniqueIndex:idx_day_share" json:"project_id"`
	Seconds    int64  `gorm:"column:seconds;not null" json:"seconds"`
}

func (DayShare) TableName() string { return "day_share" }

// DurationSeconds returns the report length in seconds (0 if still open).
func (r *Report) DurationSeconds() int64 {
	if r.Stop == nil {
		return 0
	}
	return int64(r.Stop.Sub(r.Start).Seconds())
}
