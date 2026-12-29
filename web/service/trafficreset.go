package service

import (
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// clampResetDay ties a configured day-of-month to a real calendar day: day
// 31 means the 30th in a 30-day month and the 28th/29th in February, never
// a date that does not exist (which would silently never fire).
func clampResetDay(day int, t time.Time) int {
	last := time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, t.Location()).Day()
	if day > last {
		return last
	}
	return day
}

func startOfDayUnix(t time.Time) int64 {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()).Unix()
}

// ResetDueTrafficResetDayInbounds resets every "monthly" inbound whose
// configured TrafficResetDay is today and which has not already reset
// today. It is the day-specific half of the monthly schedule: the monthly
// PeriodicTrafficResetJob pass owns TrafficResetDay == 0 inbounds and
// skips the day-configured ones, so the two never touch the same row.
// PreserveClientTraffic is honored exactly as in the periodic job.
func ResetDueTrafficResetDayInbounds() int {
	db := database.GetDB()
	if db == nil {
		return 0
	}
	now := time.Now()
	inbounds := make([]*model.Inbound, 0)
	if err := db.Model(model.Inbound{}).
		Where("traffic_reset = ? AND traffic_reset_day > 0", "monthly").
		Find(&inbounds).Error; err != nil {
		logger.Warning("traffic-reset-day job: load inbounds:", err)
		return 0
	}
	svc := &InboundService{}
	reset := 0
	for _, inbound := range inbounds {
		if clampResetDay(inbound.TrafficResetDay, now) != now.Day() {
			continue
		}
		if inbound.LastTrafficResetTime >= startOfDayUnix(now) {
			continue // already reset today (job re-ran, panel restarted)
		}
		if err := svc.ResetInboundTraffic(inbound.Id); err != nil {
			logger.Warning("traffic-reset-day job: reset inbound", inbound.Id, ":", err)
			continue
		}
		if !inbound.PreserveClientTraffic {
			if err := svc.ResetAllClientTraffics(inbound.Id); err != nil {
				logger.Warning("traffic-reset-day job: reset clients of inbound", inbound.Id, ":", err)
				continue
			}
		}
		// ResetAllClientTraffics stamps last_traffic_reset_time too, but the
		// preserve path skips that call, so stamp unconditionally: this row
		// is what makes the hourly job idempotent within the day.
		_ = db.Model(model.Inbound{}).Where("id = ?", inbound.Id).
			Update("last_traffic_reset_time", now.Unix()).Error
		reset++
	}
	return reset
}

// ResetDueClientTraffics applies each account's automatic-reset schedule.
// The schedule is read from the ACCOUNT row (the editable source of truth,
// mirrored onto ClientTraffic by AddClientStat for display):
//
//	daily    every day
//	weekly   on ResetWeekday (0 = Sunday .. 6 = Saturday)
//	monthly  on TrafficResetDay, clamped to the month (0 = the 1st)
//
// A reset zeroes the counters, re-enables the account, stamps
// LastTrafficResetTime and increments ResetCount. ResetMax > 0 caps the
// number of automatic resets; at the cap the schedule stops firing and
// the operator renews by hand, which is the point of a cap. Accounts with
// no schedule ("", "never") are untouched. Returns how many were reset.
func ResetDueClientTraffics() int {
	db := database.GetDB()
	if db == nil {
		return 0
	}
	now := time.Now()
	todayStart := startOfDayUnix(now)

	var rows []struct {
		xray.ClientTraffic
		Schedule   string `gorm:"column:schedule"`
		SchedDay   int    `gorm:"column:sched_day"`
		SchedWday  int    `gorm:"column:sched_weekday"`
		SchedMax   int    `gorm:"column:sched_max"`
	}
	if err := db.Model(&xray.ClientTraffic{}).
		Select("client_traffics.*, accounts.traffic_reset AS schedule, accounts.traffic_reset_day AS sched_day, accounts.reset_weekday AS sched_weekday, accounts.reset_max AS sched_max").
		Joins("LEFT JOIN accounts ON LOWER(client_traffics.email) = LOWER(accounts.email)").
		Where("accounts.traffic_reset IN ?", []string{"daily", "weekly", "monthly"}).
		Find(&rows).Error; err != nil {
		logger.Warning("client traffic reset job: load scheduled accounts:", err)
		return 0
	}

	reset := 0
	for i := range rows {
		r := &rows[i]
		if r.LastTrafficResetTime >= todayStart {
			continue
		}
		if r.SchedMax > 0 && r.ResetCount >= r.SchedMax {
			continue
		}
		due := false
		switch r.Schedule {
		case "daily":
			due = true
		case "weekly":
			due = int(now.Weekday()) == r.SchedWday
		case "monthly":
			day := r.SchedDay
			if day <= 0 {
				day = 1
			}
			due = clampResetDay(day, now) == now.Day()
		}
		if !due {
			continue
		}
		if err := db.Model(&xray.ClientTraffic{}).Where("id = ?", r.Id).
			Updates(map[string]any{
				"enable":                  true,
				"up":                      0,
				"down":                    0,
				"reset_count":             r.ResetCount + 1,
				"last_traffic_reset_time": now.Unix(),
			}).Error; err != nil {
			logger.Warning("client traffic reset job: reset account", r.Email, ":", err)
			continue
		}
		// The per-inbound membership split of a zeroed account must not
		// keep claiming bytes the account no longer has.
		resetMembershipUsage(db, []string{r.Email})
		reset++
	}
	return reset
}
