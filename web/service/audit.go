package service

import (
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// ---------------------------------------------------------------------------
// Audit log (3.4.0, Zefira parity): every mutating admin action lands
// here with who/where/whether it worked. The Gin middleware in the
// controller package writes rows; this service reads and prunes them.
// ---------------------------------------------------------------------------

type AuditService struct{}

// Record writes one audit row (best-effort: auditing must never break
// the action it describes).
func (s *AuditService) Record(admin, action, detail, ip string, ok bool) {
	if database.GetDB() == nil {
		return
	}
	row := &model.AuditLog{
		Ts: time.Now().UnixMilli(), Admin: admin, Action: action,
		Detail: detail, Ip: ip, Ok: ok,
	}
	_ = database.GetDB().Create(row).Error
}

// List returns the newest audit rows first, optionally filtered by admin.
func (s *AuditService) List(limit int, admin string) ([]model.AuditLog, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	q := database.GetDB().Order("id desc").Limit(limit)
	if admin != "" {
		q = q.Where("admin = ?", admin)
	}
	var rows []model.AuditLog
	err := q.Find(&rows).Error
	return rows, err
}

// Prune drops rows beyond the retention cap.
func (s *AuditService) Prune() int64 {
	db := database.GetDB()
	var cutoff struct{ Id int }
	// Find the id at the retention boundary, delete everything older.
	res := db.Model(&model.AuditLog{}).Order("id desc").
		Limit(1).Offset(model.AuditLogRetention).Select("id").Scan(&cutoff)
	if res.Error != nil || cutoff.Id == 0 {
		return 0
	}
	d := db.Where("id <= ?", cutoff.Id).Delete(&model.AuditLog{})
	return d.RowsAffected
}
