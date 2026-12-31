package model

// ---------------------------------------------------------------------------
// 3.4.0 feature models: the Zefira + new-3x-ui feature wave.
//   - AuditLog       (Zefira: full audit log of every admin action)
//   - ClientTemplate (Zefira: user templates — reusable plan defaults)
//   - ShopPlan       (Zefira: Telegram shop plans sold by the seller bot)
// All purely additive tables; an old binary ignores them.
// ---------------------------------------------------------------------------

// AuditLog is one recorded admin action: who did what, from where, and
// whether it succeeded. Written by the panel's audit middleware for every
// mutating /panel/api call plus logins, pruned to a bounded retention.
type AuditLog struct {
	Id     int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Ts     int64  `json:"ts" gorm:"index"` // UnixMilli
	Admin  string `json:"admin" gorm:"index"`
	Action string `json:"action" gorm:"index"` // e.g. "POST /panel/api/inbounds/add"
	Detail string `json:"detail" gorm:"type:text;default:''"`
	Ip     string `json:"ip"`
	Ok     bool   `json:"ok"`
}

// TableName pins the table name.
func (AuditLog) TableName() string { return "audit_logs" }

// AuditLogRetention is how many audit rows the pruner keeps.
const AuditLogRetention = 5000

// ClientTemplate is a named, reusable set of client defaults (Zefira's
// user_templates): traffic, expiry, device/IP limits and the comment a
// new client starts with. Applying one only PREFILLS the add-client
// form — it never creates anything by itself.
type ClientTemplate struct {
	Id         int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Name       string `json:"name" form:"name" gorm:"not null;uniqueIndex;default:''"`
	TotalGb    int64  `json:"totalGb" form:"totalGb" gorm:"default:0"` // bytes, 0 = unlimited
	ExpiryDays int    `json:"expiryDays" form:"expiryDays" gorm:"default:0"` // 0 = no expiry
	LimitIp    int    `json:"limitIp" form:"limitIp" gorm:"default:0"`
	Comment    string `json:"comment" form:"comment" gorm:"default:''"`
	// Enable starts the created client enabled.
	Enable    bool  `json:"enable" form:"enable" gorm:"default:true"`
	CreatedAt int64 `json:"createdAt" gorm:"default:0"`
}

// TableName pins the table name.
func (ClientTemplate) TableName() string { return "client_templates" }

// ShopPlan is one plan the Telegram seller bot sells (Zefira's Telegram
// shop): a name, a traffic cap, a duration, and a price in Telegram
// Stars and/or via the TetraPay gateway. InboundId is the inbound a
// delivered account is created on.
type ShopPlan struct {
	Id          int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Name        string `json:"name" form:"name" gorm:"not null;uniqueIndex;default:''"`
	TotalGb     int64  `json:"totalGb" form:"totalGb" gorm:"default:0"` // bytes, 0 = unlimited
	Days        int    `json:"days" form:"days" gorm:"default:30"`
	PriceStars  int    `json:"priceStars" form:"priceStars" gorm:"default:0"` // 0 = not sold for Stars
	PriceTetra  int64  `json:"priceTetra" form:"priceTetra" gorm:"default:0"` // minor unit, 0 = not sold via TetraPay
	InboundId   int    `json:"inboundId" form:"inboundId" gorm:"default:0"`
	Enable      bool   `json:"enable" form:"enable" gorm:"default:true"`
	Description string `json:"description" form:"description" gorm:"type:text;default:''"`
	CreatedAt   int64  `json:"createdAt" gorm:"default:0"`
}

// TableName pins the table name.
func (ShopPlan) TableName() string { return "shop_plans" }

// ShopOrder is one TetraPay checkout, matched by its gateway invoice id
// so the gateway's "paid" callback can be replayed safely (a repeat
// answers ok without minting a second account).
type ShopOrder struct {
	Id        int    `json:"id" gorm:"primaryKey;autoIncrement"`
	PlanId    int    `json:"planId" gorm:"index"`
	TgUserId  int64  `json:"tgUserId"`
	InvoiceId string `json:"invoiceId" gorm:"uniqueIndex"`
	Status    string `json:"status" gorm:"default:'pending'"` // pending|paid|failed
	Email     string `json:"email" gorm:"default:''"`
	CreatedAt int64  `json:"createdAt" gorm:"default:0"`
	PaidAt    int64  `json:"paidAt" gorm:"default:0"`
}

// TableName pins the table name.
func (ShopOrder) TableName() string { return "shop_orders" }
