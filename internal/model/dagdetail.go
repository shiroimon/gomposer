package model

// TaskDep represents a task and its downstream dependencies within a DAG.
type TaskDep struct {
	TaskID        string
	DownstreamIDs []string
}

// DAGDetail holds the task dependency graph and source info for a DAG.
type DAGDetail struct {
	DagID     string
	FileToken string // fetches the source on Airflow 2 (/api/v1/dagSources/{file_token}); Airflow 3 looks it up by DAG ID
	FileLoc   string // file path on the Airflow worker
	Tasks     []TaskDep
}
