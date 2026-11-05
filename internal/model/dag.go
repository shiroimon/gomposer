package model

import "time"

type DAG struct {
	ID               string
	IsPaused         bool
	LastRunState     string    // success, failed, running, or ""
	LastRunDate      time.Time // zero value if never run
	ScheduleInterval string    // cron expression or preset (@daily, etc.)
	NextRunAt        time.Time // when the scheduler starts the next run; zero if none is planned
	NextRunWaiting   bool      // the next run is held until an active run ends (max_active_runs reached)
}
