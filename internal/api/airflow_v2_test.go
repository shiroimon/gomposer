package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shiroimon/gomposer/internal/model"
)

// newVersionedClient serves version from /api/v<n>/version the way that Airflow line does
// (Airflow 3 has no /api/v1, Airflow 2 no /api/v2) and hands every other request to h.
func newVersionedClient(t *testing.T, version string, h http.HandlerFunc) *AirflowClient {
	t.Helper()
	own, other := "/api/v2", "/api/v1"
	if strings.HasPrefix(version, "2.") {
		own, other = other, own
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == own+"/version":
			_, _ = fmt.Fprintf(w, `{"version":%q}`, version)
		case strings.HasPrefix(r.URL.Path, other+"/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `<html>Not Found</html>`)
		default:
			h(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client := NewAirflowClient(server.URL)
	client.getToken = func() (string, error) { return "test-token", nil }
	return client
}

func TestAirflow3_ListDAGsUsesV2(t *testing.T) {
	var runOrder string
	client := newVersionedClient(t, "3.1.0", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/dags":
			_, _ = fmt.Fprint(w, `{"dags":[{"dag_id":"d","timetable_summary":"0 2 * * *",
				"next_dagrun_logical_date":"2026-10-28T02:00:00Z","next_dagrun_run_after":"2026-10-29T02:00:00Z"}],"total_entries":1}`)
		case "/api/v2/dags/~/dagRuns":
			runOrder = r.URL.Query().Get("order_by")
			_, _ = fmt.Fprint(w, `{"dag_runs":[{"dag_id":"d","state":"success","logical_date":null,"run_after":"2026-10-27T02:00:00Z"}],"total_entries":1}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	dags, err := client.ListDAGs()
	if err != nil {
		t.Fatal(err)
	}
	if client.AirflowMajorVersion() != 3 {
		t.Errorf("major = %d", client.AirflowMajorVersion())
	}
	d := dags[0]
	if d.ScheduleInterval != "0 2 * * *" || !d.NextRunAt.Equal(time.Date(2026, 10, 29, 2, 0, 0, 0, time.UTC)) || d.NextRunWaiting || d.LastRunState != "success" {
		t.Errorf("%+v", d)
	}
	if runOrder != "-run_after" {
		t.Errorf("order_by = %q; Airflow 3 rejects -execution_date", runOrder)
	}
}

func TestAirflow2_DetectedThroughV1(t *testing.T) {
	var order string
	client := newVersionedClient(t, "2.10.5", func(w http.ResponseWriter, r *http.Request) {
		order = r.URL.Query().Get("order_by")
		_, _ = fmt.Fprint(w, `{"dag_runs":[],"total_entries":0}`)
	})
	if _, _, err := client.ListDAGRuns("d", 25); err != nil {
		t.Fatal(err)
	}
	if client.AirflowMajorVersion() != 2 || order != "-execution_date" {
		t.Errorf("major %d, order_by %q", client.AirflowMajorVersion(), order)
	}
}

func TestDetect_AuthErrorIsReportedAndRetried(t *testing.T) {
	denied := true
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case denied:
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/v2/version":
			_, _ = fmt.Fprint(w, `{"version":"3.0.6"}`)
		default:
			_, _ = fmt.Fprint(w, `{"dags":[],"total_entries":0}`)
		}
	})
	client.major.Store(0)
	if _, err := client.ListDAGs(); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want the 401, got %v", err)
	}
	denied = false
	if _, err := client.ListDAGs(); err != nil || client.AirflowMajorVersion() != 3 {
		t.Errorf("a failed check must not stick: err %v, major %d", err, client.AirflowMajorVersion())
	}
}

func TestDetect_NoAPI(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	client.major.Store(0)
	if _, err := client.ListDAGs(); err == nil || !strings.Contains(err.Error(), "no Airflow REST API") {
		t.Errorf("got %v", err)
	}
}

func TestAirflow3_TriggerSendsLogicalDate(t *testing.T) {
	var body map[string]any
	client := newVersionedClient(t, "3.1.0", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = fmt.Fprint(w, `{"dag_id":"d","dag_run_id":"manual__x","state":"queued","logical_date":null}`)
	})
	if _, err := client.TriggerDAG("d", nil); err != nil {
		t.Fatal(err)
	}
	ld, _ := body["logical_date"].(string)
	if when, err := time.Parse(time.RFC3339Nano, ld); err != nil || time.Since(when) > time.Minute {
		t.Errorf("logical_date = %v", body["logical_date"])
	}
	if _, ok := body["conf"]; ok {
		t.Error("conf: null is rejected by Airflow 3.0, leave it out")
	}
}

func TestSetTaskInstanceState_MappedBothVersions(t *testing.T) {
	task := model.TaskInstance{DagID: "d", RunID: "r", TaskID: "t", Mapped: true, MapIndex: 3}
	for _, c := range []struct {
		version, path string
		dryRun        bool // whether dry_run:false must be in the body
	}{
		{"2.10.5", "/api/v1/dags/d/dagRuns/r/taskInstances/t/3", true},
		{"3.1.0", "/api/v2/dags/d/dagRuns/r/taskInstances/t/3", false},
	} {
		var path string
		var body map[string]any
		client := newVersionedClient(t, c.version, func(w http.ResponseWriter, r *http.Request) {
			path = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, _ = fmt.Fprint(w, `{}`)
		})
		if err := client.SetTaskInstanceState(task, "success"); err != nil {
			t.Fatal(err)
		}
		dry, has := body["dry_run"]
		if path != c.path || body["new_state"] != "success" || has != c.dryRun || (has && dry != false) {
			t.Errorf("%s: %s %v", c.version, path, body)
		}
	}
}

func TestAirflow3_GetTaskLogRendersEntries(t *testing.T) {
	var accept, mapIndex string
	client := newVersionedClient(t, "3.1.0", func(w http.ResponseWriter, r *http.Request) {
		accept, mapIndex = r.Header.Get("Accept"), r.URL.Query().Get("map_index")
		if r.URL.Path != "/api/v2/dags/d/dagRuns/r/taskInstances/t/logs/2" {
			t.Errorf("path %s", r.URL.Path)
		}
		_, _ = fmt.Fprint(w, `{"content":[
			"::group::Log message source details",
			{"timestamp":"2026-10-30T01:02:03.000000Z","level":"info","event":"Starting","logger":"task"},
			{"timestamp":"2026-10-30T01:02:04.000000Z","level":"error","event":"Task failed with exception",
			 "exception":[{"exc_type":"ValueError","exc_value":"bad row","frames":[{"filename":"/dags/x.py","lineno":12,"name":"run"}]}]}
		],"continuation_token":null}`)
	})
	log := client.GetTaskLog(model.TaskInstance{DagID: "d", RunID: "r", TaskID: "t", Mapped: true, MapIndex: 1}, 2)
	if accept != "application/json" || mapIndex != "1" {
		t.Errorf("accept %q map_index %q", accept, mapIndex)
	}
	for _, want := range []string{
		"::group::Log message source details\n",
		"[2026-10-30T01:02:03.000000Z] INFO - Starting  source=task\n",
		"ERROR - Task failed with exception\n",
		"  File \"/dags/x.py\", line 12, in run\nValueError: bad row\n",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in\n%s", want, log)
		}
	}
}

func TestRenderStructuredLog_PlainTextPassesThrough(t *testing.T) {
	if got := renderStructuredLog([]byte("plain old log\n")); got != "plain old log\n" {
		t.Errorf("got %q", got)
	}
}

func TestAirflow3_XComMappedJSONValues(t *testing.T) {
	var listMapIndex string
	client := newVersionedClient(t, "3.1.0", func(w http.ResponseWriter, r *http.Request) {
		base := "/api/v2/dags/d/dagRuns/r/taskInstances/t/xcomEntries"
		switch r.URL.Path {
		case base:
			listMapIndex = r.URL.Query().Get("map_index")
			_, _ = fmt.Fprint(w, `{"xcom_entries":[{"key":"rows","map_index":1},{"key":"name","map_index":1},{"key":"rows","map_index":0}],"total_entries":3}`)
		case base + "/rows":
			_, _ = fmt.Fprint(w, `{"key":"rows","map_index":1,"value":{"count":3}}`)
		case base + "/name":
			_, _ = fmt.Fprint(w, `{"key":"name","map_index":1,"value":"orders"}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	got, err := client.GetXComEntries(model.TaskInstance{DagID: "d", RunID: "r", TaskID: "t", Mapped: true, MapIndex: 1})
	if err != nil {
		t.Fatal(err)
	}
	if listMapIndex != "1" || len(got) != 2 || got[0].Value != `{"count":3}` || got[1].Value != "orders" {
		t.Errorf("map_index %q, entries %+v", listMapIndex, got)
	}
}

func TestGetDAGDetail_TaskGraphFromTasksEndpoint(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/dags/d/details":
			_, _ = fmt.Fprint(w, `{"dag_id":"d","file_token":"tok","fileloc":"/dags/d.py"}`)
		case "/api/v1/dags/d/tasks":
			_, _ = fmt.Fprint(w, `{"tasks":[{"task_id":"a","downstream_task_ids":["b"]},{"task_id":"b","downstream_task_ids":[]}]}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	d, err := client.GetDAGDetail("d")
	if err != nil {
		t.Fatal(err)
	}
	if d.FileToken != "tok" || len(d.Tasks) != 2 || d.Tasks[0].DownstreamIDs[0] != "b" {
		t.Errorf("%+v", d)
	}
}

func TestAirflow3_DAGSourceByDagID(t *testing.T) {
	var path, accept string
	client := newVersionedClient(t, "3.1.0", func(w http.ResponseWriter, r *http.Request) {
		path, accept = r.URL.Path, r.Header.Get("Accept")
		_, _ = fmt.Fprint(w, "from airflow import DAG\n")
	})
	src, err := client.GetDAGSource(model.DAGDetail{DagID: "d", FileToken: "tok"})
	if err != nil || src != "from airflow import DAG\n" || path != "/api/v2/dagSources/d" || accept != "text/plain" {
		t.Errorf("src %q err %v path %s accept %s", src, err, path, accept)
	}
}

func TestListDAGRuns_PagesPastHundredWithoutDuplicates(t *testing.T) {
	var asked []string
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("offset")+"+"+q.Get("limit"))
		start := 0
		if q.Get("offset") == "100" {
			start = 99 // a new run arrived, so the previous page's last run shows up again
		}
		var items []string
		for i := start; i < start+atoi(q.Get("limit")); i++ {
			items = append(items, fmt.Sprintf(`{"dag_id":"d","dag_run_id":"r%d"}`, i))
		}
		_, _ = fmt.Fprintf(w, `{"dag_runs":[%s],"total_entries":400}`, strings.Join(items, ","))
	})
	runs, total, err := client.ListDAGRuns("d", 150)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(asked, ",") != "0+100,100+50" || len(runs) != 149 || total != 400 {
		t.Errorf("asked %v, %d runs, total %d", asked, len(runs), total)
	}
}

func atoi(s string) int {
	var n int
	_, _ = fmt.Sscan(s, &n)
	return n
}

func TestAirflow3_ClearReturnsMappedLabels(t *testing.T) {
	var body map[string]any
	client := newVersionedClient(t, "3.1.0", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = fmt.Fprint(w, `{"task_instances":[{"task_id":"t","map_index":0},{"task_id":"t","map_index":1},{"task_id":"u","map_index":-1}],"total_entries":3}`)
	})
	labels, err := client.ClearTaskInstances("d", "r", []string{"t"}, model.ClearOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(labels, ",") != "t[0],t[1],u" {
		t.Errorf("labels %v", labels)
	}
	if _, ok := body["include_subdags"]; ok {
		t.Error("Airflow 3 rejects include_subdags")
	}
}
