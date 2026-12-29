package model

import "time"

// ClientTemplate is a reusable client profile: the data limit, expiry
// duration and per-client options are fixed once, and any number of clients
// are then minted from it (single create, bulk create, or applied onto an
// existing client) without re-typing the plan every time.
//
// The shape follows PasarGuard's UserTemplate (username prefix/suffix,
// data_limit, expire_duration, limits, reset strategy) mapped onto the
// fields UniQue's Client/Account already carry, so a template is a preset
// over the same columns the client form writes — never a second plan model.
//
// DataLimit is BYTES (0 = unlimited), matching Client.TotalGB. ExpireDuration
// is SECONDS (0 = never expires); the panel UI offers days and converts.
// InboundIds is a JSON array of inbound ids the template targets by default
// (a create may still name its own set). Every NOT NULL column carries a
// default so the schema-modernisation pass has nothing to backfill.
type ClientTemplate struct {
	Id int `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`

	// Name is the operator label. Unique per panel: the create/apply
	// pickers address a template by it.
	Name string `json:"name" form:"name" gorm:"not null;uniqueIndex;default:''"`

	// UsernamePrefix/Suffix wrap the generated username: bulk creates
	// number the middle (prefix + start+i + suffix), single creates use
	// prefix+suffix only when the operator leaves the email empty.
	UsernamePrefix string `json:"usernamePrefix" form:"usernamePrefix" gorm:"not null;default:''"`
	UsernameSuffix string `json:"usernameSuffix" form:"usernameSuffix" gorm:"not null;default:''"`

	// The plan itself, in the same units the client row stores.
	DataLimit      int64  `json:"dataLimit" form:"dataLimit" gorm:"not null;default:0"`
	ExpireDuration int64  `json:"expireDuration" form:"expireDuration" gorm:"not null;default:0"`
	LimitIP        int    `json:"limitIp" form:"limitIp" gorm:"not null;default:0"`
	LimitHwid      int    `json:"limitHwid" form:"limitHwid" gorm:"not null;default:0"`
	TrafficReset   string `json:"trafficReset" form:"trafficReset" gorm:"not null;default:''"` // "", never, daily, weekly, monthly
	TrafficResetDay int   `json:"trafficResetDay" form:"trafficResetDay" gorm:"not null;default:0"`
	ResetWeekday   int    `json:"resetWeekday" form:"resetWeekday" gorm:"not null;default:0"`
	ResetMax       int    `json:"resetMax" form:"resetMax" gorm:"not null;default:0"`
	Group          string `json:"group" form:"group" gorm:"not null;default:''"`
	Comment        string `json:"comment" form:"comment" gorm:"not null;default:''"`
	TgID           int64  `json:"tgId" form:"tgId" gorm:"not null;default:0"`

	// Enable is the state a minted client starts in. NO gorm default,
	// deliberately, for the reason Account.Enable carries none: GORM
	// treats Go's false as "unset" and writes the column default over
	// it, so a disabled-by-template client would be minted enabled.
	// This table is new and every writer sets the field explicitly.
	Enable bool `json:"enable" form:"enable"`

	// InboundIds is the JSON array of inbound ids a create targets when
	// the caller names none of its own. type:text keeps AutoMigrate on
	// the additive path (no table rebuild) on legacy SQLite builds.
	InboundIds string `json:"inboundIds" form:"inboundIds" gorm:"type:text;not null;default:'[]'"`

	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}
