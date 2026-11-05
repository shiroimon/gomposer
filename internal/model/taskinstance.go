package model

import (
	"fmt"
	"time"
)

type TaskInstance struct {
	TaskID    string
	DagID     string
	RunID     string
	State     string // success, failed, running, skipped, upstream_failed
	Duration  time.Duration
	StartDate time.Time
	TryNumber int
	// Mapped marks one of the copies expand() makes at run time; they share TaskID and differ by MapIndex.
	Mapped   bool
	MapIndex int
}

// Label tells task instances of one run apart: the task ID, plus [n] for a mapped copy.
func (t TaskInstance) Label() string {
	if t.Mapped {
		return fmt.Sprintf("%s[%d]", t.TaskID, t.MapIndex)
	}
	return t.TaskID
}

// AirflowMapIndex is the map_index the Airflow API uses: -1 for a task that is not mapped.
func (t TaskInstance) AirflowMapIndex() int {
	if t.Mapped {
		return t.MapIndex
	}
	return -1
}

// ProblemTaskStates is what a cross-DAG problem scan asks for.
var ProblemTaskStates = []string{"failed", "up_for_retry", "running"}
