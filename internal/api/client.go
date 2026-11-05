package api

import (
	"time"

	"github.com/shiroimon/gomposer/internal/model"
)

type DataSource interface {
	ListDAGs() ([]model.DAG, error)
	// ListDAGRuns returns up to limit runs, newest first, and how many the DAG has in all.
	ListDAGRuns(dagID string, limit int) (runs []model.DAGRun, total int, err error)
	ListTaskInstances(dagID, runID string) ([]model.TaskInstance, error)
	GetTaskLog(task model.TaskInstance, tryNumber int) string
	TriggerDAG(dagID string, conf map[string]interface{}) (model.DAGRun, error)
	TogglePause(dagID string) (bool, error) // returns new IsPaused state
	// ClearTaskInstances returns the labels (model.TaskInstance.Label) of what it cleared, or would clear when opts.DryRun is set.
	// A task ID covers every mapped copy of that task.
	ClearTaskInstances(dagID, runID string, taskIDs []string, opts model.ClearOptions) ([]string, error)
	SetDAGRunState(dagID, runID, state string) error
	SetTaskInstanceState(task model.TaskInstance, state string) error
	// ListProblemTaskInstances returns task instances across all DAGs in model.ProblemTaskStates started since the given time.
	ListProblemTaskInstances(since time.Time) ([]model.TaskInstance, error)
	GetXComEntries(task model.TaskInstance) ([]model.XComEntry, error)
	GetDAGDetail(dagID string) (model.DAGDetail, error)
	GetDAGSource(detail model.DAGDetail) (string, error)
	ListImportErrors() ([]model.ImportError, error)
	// AirflowMajorVersion is 2 or 3 once known, 0 before the first successful request.
	AirflowMajorVersion() int
}
