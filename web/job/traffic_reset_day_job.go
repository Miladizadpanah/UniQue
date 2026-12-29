package job

import (
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

// TrafficResetDayJob runs the day-specific half of the monthly inbound
// reset schedule (inbounds with a TrafficResetDay). Hourly, with the
// service stamping each reset row, so a panel that was off at midnight
// still resets on the right calendar day when it comes back — a cron
// "@daily" pass would simply miss that day forever.
type TrafficResetDayJob struct{}

func NewTrafficResetDayJob() *TrafficResetDayJob { return &TrafficResetDayJob{} }

func (j *TrafficResetDayJob) Run() {
	if n := service.ResetDueTrafficResetDayInbounds(); n > 0 {
		logger.Infof("TrafficResetDayJob: reset %d inbound(s)", n)
		// Same reasoning as the periodic job: a reset re-arms every
		// "limit after" resolved against the old counters.
		service.WriteSpeedLimits()
	}
}

// ClientTrafficResetJob applies per-account automatic traffic resets
// (daily/weekly/monthly schedules, optionally capped by ResetMax).
// Hourly for the same missed-midnight reason as the job above.
type ClientTrafficResetJob struct{}

func NewClientTrafficResetJob() *ClientTrafficResetJob { return &ClientTrafficResetJob{} }

func (j *ClientTrafficResetJob) Run() {
	if n := service.ResetDueClientTraffics(); n > 0 {
		logger.Infof("ClientTrafficResetJob: reset %d account(s)", n)
		service.WriteSpeedLimits()
	}
}
