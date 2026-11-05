package ui

import (
	"net/url"
	"os/exec"
	"strconv"
	"strings"

	"github.com/shiroimon/gomposer/internal/model"
)

// AirflowWebURL points at the Airflow web UI for a DAG, a run, or a task instance when task.TaskID is set.
// Graphs, Gantt charts and code are left to that UI rather than redrawn here.
// tab picks the grid view's tab on Airflow 2; Airflow 3 has no such URL and opens a task instance on its logs.
func AirflowWebURL(webserverURL string, airflowMajor int, dagID, runID string, task model.TaskInstance, tab string) string {
	base := strings.TrimRight(webserverURL, "/") + "/dags/" + url.PathEscape(dagID)
	if airflowMajor >= 3 {
		if runID == "" {
			return base
		}
		u := base + "/runs/" + url.PathEscape(runID)
		if task.TaskID == "" {
			return u
		}
		u += "/tasks/" + url.PathEscape(task.TaskID)
		if task.Mapped {
			u += "/mapped/" + strconv.Itoa(task.MapIndex)
		}
		return u
	}
	q := url.Values{}
	if runID != "" {
		q.Set("dag_run_id", runID)
	}
	if task.TaskID != "" {
		q.Set("task_id", task.TaskID)
		if task.Mapped {
			q.Set("map_index", strconv.Itoa(task.MapIndex))
		}
	}
	if tab != "" {
		q.Set("tab", tab)
	}
	u := base + "/grid"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// openBrowser is a variable so tests can stub it.
var openBrowser = func(u string) error {
	return exec.Command("open", u).Start()
}
