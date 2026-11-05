package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shiroimon/gomposer/internal/model"
)

// Airflow 2 serves the REST API under /api/v1 and Airflow 3 under /api/v2; neither serves the other.
const (
	apiV1 = "/api/v1"
	apiV2 = "/api/v2"
)

// Airflow REST API JSON response structures. Where Airflow 3 renamed a field, both names are decoded.

type airflowDAGsResponse struct {
	DAGs         []airflowDAG `json:"dags"`
	TotalEntries int          `json:"total_entries"`
}

type airflowDAG struct {
	DagID            string          `json:"dag_id"`
	IsPaused         bool            `json:"is_paused"`
	ScheduleInterval json.RawMessage `json:"schedule_interval"` // Airflow 2
	TimetableSummary *string         `json:"timetable_summary"` // Airflow 3
	// next_dagrun is the logical date, one schedule interval before the run actually starts.
	// next_dagrun_create_after is the start time; the scheduler blanks it while max_active_runs is reached.
	NextDagRun            *string `json:"next_dagrun"`
	NextDagRunCreateAfter *string `json:"next_dagrun_create_after"`
	NextDagRunLogicalDate *string `json:"next_dagrun_logical_date"` // Airflow 3 name of next_dagrun
	NextDagRunRunAfter    *string `json:"next_dagrun_run_after"`    // Airflow 3 name of next_dagrun_create_after
}

func (d airflowDAG) toModel() model.DAG {
	schedule := parseScheduleInterval(d.ScheduleInterval)
	if schedule == "" && d.TimetableSummary != nil {
		schedule = *d.TimetableSummary
	}
	next, startAt := firstSet(d.NextDagRun, d.NextDagRunLogicalDate), firstSet(d.NextDagRunCreateAfter, d.NextDagRunRunAfter)
	return model.DAG{
		ID:               d.DagID,
		IsPaused:         d.IsPaused,
		ScheduleInterval: schedule,
		NextRunAt:        parseTime(startAt),
		NextRunWaiting:   next != nil && startAt == nil,
	}
}

func firstSet(a, b *string) *string {
	if a != nil {
		return a
	}
	return b
}

type airflowDAGRunsResponse struct {
	DAGRuns      []airflowDAGRun `json:"dag_runs"`
	TotalEntries int             `json:"total_entries"`
}

type airflowDAGRun struct {
	DagID       string          `json:"dag_id"`
	DagRunID    string          `json:"dag_run_id"`
	State       string          `json:"state"`
	StartDate   *string         `json:"start_date"`
	EndDate     *string         `json:"end_date"`
	LogicalDate *string         `json:"logical_date"` // null on Airflow 3 for runs triggered without one
	RunAfter    *string         `json:"run_after"`    // Airflow 3 only, always set
	RunType     string          `json:"run_type"`
	Conf        json.RawMessage `json:"conf"`
	Note        *string         `json:"note"`
}

// newestKey orders runs the way the run lists do: by run_after on Airflow 3, by logical date on Airflow 2.
func (r airflowDAGRun) newestKey() time.Time {
	return parseTime(firstSet(r.RunAfter, r.LogicalDate))
}

func (r airflowDAGRun) toModel() model.DAGRun {
	run := model.DAGRun{
		DagID:       r.DagID,
		RunID:       r.DagRunID,
		State:       r.State,
		StartDate:   parseTime(r.StartDate),
		EndDate:     parseTime(r.EndDate),
		LogicalDate: parseTime(r.LogicalDate),
		RunType:     r.RunType,
	}
	if c := strings.TrimSpace(string(r.Conf)); c != "" && c != "null" && c != "{}" {
		run.Conf = c
	}
	if r.Note != nil {
		run.Note = *r.Note
	}
	return run
}

// newestFirst is the order_by for newest runs first. Airflow 3 rejects execution_date and puts
// runs without a logical date last, so it sorts on run_after instead.
func newestFirst(prefix string) string {
	if prefix == apiV2 {
		return "-run_after"
	}
	return "-execution_date"
}

type airflowTaskInstancesResponse struct {
	TaskInstances []airflowTaskInstance `json:"task_instances"`
	TotalEntries  int                   `json:"total_entries"`
}

type airflowTaskInstance struct {
	TaskID    string  `json:"task_id"`
	DagID     string  `json:"dag_id"`
	DagRunID  string  `json:"dag_run_id"`
	State     string  `json:"state"`
	Duration  float64 `json:"duration"`
	StartDate *string `json:"start_date"`
	TryNumber int     `json:"try_number"`
	MapIndex  *int    `json:"map_index"` // -1 for a task that is not mapped; missing before Airflow 2.3
}

func (t airflowTaskInstance) toModel() model.TaskInstance {
	ti := model.TaskInstance{
		TaskID:    t.TaskID,
		DagID:     t.DagID,
		RunID:     t.DagRunID,
		State:     mapTaskState(t.State),
		Duration:  time.Duration(t.Duration * float64(time.Second)),
		StartDate: parseTime(t.StartDate),
		TryNumber: t.TryNumber,
	}
	if t.MapIndex != nil && *t.MapIndex >= 0 {
		ti.Mapped, ti.MapIndex = true, *t.MapIndex
	}
	return ti
}

type airflowPatchDAG struct {
	IsPaused bool `json:"is_paused"`
}

type airflowTriggerRequest struct {
	LogicalDate *string                `json:"logical_date,omitempty"`
	Conf        map[string]interface{} `json:"conf,omitempty"`
}

// AirflowClient implements DataSource using the Airflow REST API.
type AirflowClient struct {
	baseURL    string
	httpClient *http.Client
	getToken   func() (string, error)
	dropToken  func() // discards a cached token after a 401

	versionMu sync.Mutex   // one version check at a time
	major     atomic.Int32 // Airflow major version; 0 until a request has found it out. Atomic so the UI never waits on a check

	lastRunMu      sync.Mutex
	lastRuns       map[string]airflowDAGRun // dagID → newest run seen; empty run when the DAG has none
	lastRunsPolled time.Time
}

// NewAirflowClient creates a new API client for the given Composer webserver URL.
func NewAirflowClient(webserverURL string) *AirflowClient {
	return &AirflowClient{
		baseURL:    webserverURL,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		getToken:   sharedToken.Get,
		dropToken:  sharedToken.Invalidate,
	}
}

// send makes one authenticated request and returns the status and body, whatever the status.
func (c *AirflowClient) send(method, path, accept string, body io.Reader) (int, []byte, error) {
	token, err := c.getToken()
	if err != nil {
		return 0, nil, err
	}

	u := strings.TrimRight(c.baseURL, "/") + "/" + strings.TrimLeft(path, "/")

	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return 0, nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized && c.dropToken != nil {
		c.dropToken()
	}
	return resp.StatusCode, data, nil
}

// request is send with any status outside 2xx turned into an error.
func (c *AirflowClient) request(method, path, accept string, body io.Reader) ([]byte, error) {
	status, data, err := c.send(method, path, accept, body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("API error %d: %s", status, string(data))
	}
	return data, nil
}

func (c *AirflowClient) doRequest(method, path string, body io.Reader) ([]byte, error) {
	return c.request(method, path, "*/*", body)
}

func (c *AirflowClient) AirflowMajorVersion() int { return int(c.major.Load()) }

// api returns the REST API prefix for the server's Airflow version, asking the server on first use.
// A failed check is not remembered, so the next call asks again (e.g. after gcloud auth login).
func (c *AirflowClient) api() (string, error) {
	if c.major.Load() == 0 {
		if err := c.checkVersion(); err != nil {
			return "", fmt.Errorf("checking the Airflow version: %w", err)
		}
	}
	if c.major.Load() >= 3 {
		return apiV2, nil
	}
	return apiV1, nil
}

func (c *AirflowClient) checkVersion() error {
	c.versionMu.Lock()
	defer c.versionMu.Unlock()
	if c.major.Load() != 0 {
		return nil // another request found it out while this one waited
	}
	major, err := c.detectMajor()
	if err != nil {
		return err
	}
	c.major.Store(int32(major))
	return nil
}

// detectMajor asks /api/v2/version first: Airflow 3 answers it, Airflow 2 says 404 and answers /api/v1/version.
// Only a 404 or a non-Airflow page moves on, so an auth error is reported instead of guessed past.
func (c *AirflowClient) detectMajor() (int, error) {
	for _, prefix := range []string{apiV2, apiV1} {
		status, data, err := c.send("GET", prefix+"/version", "application/json", nil)
		if err != nil {
			return 0, err
		}
		var v struct {
			Version string `json:"version"`
		}
		switch {
		case status == http.StatusNotFound:
			continue
		case status < 200 || status >= 300:
			return 0, fmt.Errorf("API error %d: %s", status, string(data))
		case json.Unmarshal(data, &v) != nil || v.Version == "":
			continue
		}
		major, err := strconv.Atoi(strings.SplitN(v.Version, ".", 2)[0])
		if err != nil || major < 2 {
			return 0, fmt.Errorf("unsupported Airflow version %q", v.Version)
		}
		return major, nil
	}
	return 0, fmt.Errorf("no Airflow REST API at %s (neither /api/v2 nor /api/v1 answered)", c.baseURL)
}

func taskInstancePath(prefix, dagID, runID, taskID string) string {
	return fmt.Sprintf("%s/dags/%s/dagRuns/%s/taskInstances/%s", prefix, url.PathEscape(dagID), url.PathEscape(runID), url.PathEscape(taskID))
}

func (c *AirflowClient) ListDAGs() ([]model.DAG, error) {
	prefix, err := c.api()
	if err != nil {
		return nil, err
	}
	var dags []model.DAG
	err = c.eachPage(prefix+"/dags", nil, func(data []byte) (int, int, error) {
		var resp airflowDAGsResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return 0, 0, fmt.Errorf("parsing DAGs response: %w", err)
		}
		for _, d := range resp.DAGs {
			dags = append(dags, d.toModel())
		}
		return len(resp.DAGs), resp.TotalEntries, nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing DAGs: %w", err)
	}
	c.fillLastRuns(prefix, dags)
	return dags, nil
}

// pageSize is the largest page the Airflow API returns by default (maximum_page_limit = 100).
const pageSize = 100

// eachPage walks a list endpoint with limit/offset until total_entries is reached.
// decode returns the number of items on the page and the reported total.
func (c *AirflowClient) eachPage(path string, query url.Values, decode func([]byte) (n, total int, err error)) error {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("limit", fmt.Sprint(pageSize))
	for offset := 0; ; {
		q.Set("offset", fmt.Sprint(offset))
		data, err := c.doRequest("GET", path+"?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		n, total, err := decode(data)
		if err != nil {
			return err
		}
		offset += n
		if n == 0 || offset >= total {
			return nil
		}
	}
}

// lastRunConcurrency bounds the per-DAG lookups so a refresh does not burst the webserver.
const lastRunConcurrency = 8

// lastRunWindow is how far back the first cross-DAG scan looks; DAGs not seen in it are looked up one by one.
const lastRunWindow = 7 * 24 * time.Hour

// lastRunOverlap re-reads a little before the previous poll so a run updated during that request is not missed.
const lastRunOverlap = 2 * time.Minute

// fillLastRuns sets each DAG's latest run. The /dags endpoint does not return it.
// One request per DAG is slow with many DAGs, so after the first load only runs updated since
// the previous poll are read across all DAGs (dag_id "~") and merged into a per-client cache.
// A DAG whose latest run changes always has that run's updated_at bumped, so the cache stays current.
func (c *AirflowClient) fillLastRuns(prefix string, dags []model.DAG) {
	c.lastRunMu.Lock()
	defer c.lastRunMu.Unlock()
	if c.lastRuns == nil {
		c.lastRuns = map[string]airflowDAGRun{}
	}

	polledAt := time.Now()
	since := c.lastRunsPolled.Add(-lastRunOverlap)
	if c.lastRunsPolled.IsZero() {
		since = polledAt.Add(-lastRunWindow)
	}
	recent, err := c.listRunsUpdatedSince(prefix, since)
	if err != nil {
		// The cross-DAG query may be unsupported; fall back to asking every DAG, without trusting the cache.
		c.lastRuns = map[string]airflowDAGRun{}
		c.lastRunsPolled = time.Time{}
	} else {
		for _, r := range recent {
			if prev, ok := c.lastRuns[r.DagID]; !ok || !r.newestKey().Before(prev.newestKey()) {
				c.lastRuns[r.DagID] = r
			}
		}
		c.lastRunsPolled = polledAt
	}

	var missing []string
	for _, d := range dags {
		if _, ok := c.lastRuns[d.ID]; !ok {
			missing = append(missing, d.ID)
		}
	}
	for id, r := range c.fetchLatestRuns(prefix, missing) {
		c.lastRuns[id] = r
	}

	for i := range dags {
		r := c.lastRuns[dags[i].ID]
		dags[i].LastRunState = r.State
		dags[i].LastRunDate = parseTime(r.StartDate)
	}
}

func (c *AirflowClient) listRunsUpdatedSince(prefix string, since time.Time) ([]airflowDAGRun, error) {
	var runs []airflowDAGRun
	q := url.Values{"updated_at_gte": {since.UTC().Format(time.RFC3339)}, "order_by": {newestFirst(prefix)}}
	err := c.eachPage(prefix+"/dags/~/dagRuns", q, func(data []byte) (int, int, error) {
		var resp airflowDAGRunsResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return 0, 0, err
		}
		runs = append(runs, resp.DAGRuns...)
		return len(resp.DAGRuns), resp.TotalEntries, nil
	})
	return runs, err
}

// fetchLatestRuns asks each DAG for its newest run. A DAG with no runs maps to an empty run so it is not asked again;
// a failed lookup is left out so the next refresh retries it.
func (c *AirflowClient) fetchLatestRuns(prefix string, dagIDs []string) map[string]airflowDAGRun {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, lastRunConcurrency)
		out = map[string]airflowDAGRun{}
	)
	for _, id := range dagIDs {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			path := fmt.Sprintf("%s/dags/%s/dagRuns?order_by=%s&limit=1", prefix, url.PathEscape(id), newestFirst(prefix))
			data, err := c.doRequest("GET", path, nil)
			if err != nil {
				return
			}
			var resp airflowDAGRunsResponse
			if json.Unmarshal(data, &resp) != nil {
				return
			}
			r := airflowDAGRun{DagID: id}
			if len(resp.DAGRuns) > 0 {
				r = resp.DAGRuns[0]
			}
			mu.Lock()
			out[id] = r
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	return out
}

func (c *AirflowClient) ListDAGRuns(dagID string, limit int) ([]model.DAGRun, int, error) {
	prefix, err := c.api()
	if err != nil {
		return nil, 0, err
	}
	path := fmt.Sprintf("%s/dags/%s/dagRuns", prefix, url.PathEscape(dagID))
	q := url.Values{"order_by": {newestFirst(prefix)}}
	var runs []model.DAGRun
	seen := map[string]bool{}
	total := 0
	for offset := 0; offset < limit; {
		n := min(pageSize, limit-offset)
		q.Set("limit", strconv.Itoa(n))
		q.Set("offset", strconv.Itoa(offset))
		data, err := c.doRequest("GET", path+"?"+q.Encode(), nil)
		if err != nil {
			return nil, 0, fmt.Errorf("listing runs of %s: %w", dagID, err)
		}
		var resp airflowDAGRunsResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, 0, fmt.Errorf("parsing runs of %s: %w", dagID, err)
		}
		total = resp.TotalEntries
		for _, r := range resp.DAGRuns {
			// A run created between two pages pushes the previous page's last run onto this one.
			if !seen[r.DagRunID] {
				seen[r.DagRunID] = true
				runs = append(runs, r.toModel())
			}
		}
		offset += len(resp.DAGRuns)
		if len(resp.DAGRuns) < n {
			break
		}
	}
	return runs, max(total, len(runs)), nil
}

func (c *AirflowClient) ListTaskInstances(dagID, runID string) ([]model.TaskInstance, error) {
	prefix, err := c.api()
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("%s/dags/%s/dagRuns/%s/taskInstances", prefix, url.PathEscape(dagID), url.PathEscape(runID))
	tasks, err := c.listTaskInstances(path, nil)
	if err != nil {
		return nil, fmt.Errorf("listing task instances of %s: %w", runID, err)
	}
	return tasks, nil
}

func (c *AirflowClient) listTaskInstances(path string, query url.Values) ([]model.TaskInstance, error) {
	var tasks []model.TaskInstance
	err := c.eachPage(path, query, func(data []byte) (int, int, error) {
		var resp airflowTaskInstancesResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return 0, 0, err
		}
		for _, t := range resp.TaskInstances {
			tasks = append(tasks, t.toModel())
		}
		return len(resp.TaskInstances), resp.TotalEntries, nil
	})
	return tasks, err
}

func (c *AirflowClient) ListProblemTaskInstances(since time.Time) ([]model.TaskInstance, error) {
	prefix, err := c.api()
	if err != nil {
		return nil, err
	}
	q := url.Values{"state": model.ProblemTaskStates, "start_date_gte": {since.UTC().Format(time.RFC3339)}}
	tasks, err := c.listTaskInstances(prefix+"/dags/~/dagRuns/~/taskInstances", q)
	if err != nil {
		return nil, fmt.Errorf("listing problem tasks: %w", err)
	}
	return tasks, nil
}

func (c *AirflowClient) GetTaskLog(task model.TaskInstance, tryNumber int) string {
	if tryNumber < 1 {
		tryNumber = 1
	}
	prefix, err := c.api()
	if err != nil {
		return fmt.Sprintf("(error fetching log: %v)", err)
	}
	path := fmt.Sprintf("%s/logs/%d", taskInstancePath(prefix, task.DagID, task.RunID, task.TaskID), tryNumber)
	if task.Mapped {
		path += "?map_index=" + strconv.Itoa(task.MapIndex)
	}
	if prefix == apiV1 {
		data, err := c.doRequest("GET", path, nil)
		if err != nil {
			return fmt.Sprintf("(error fetching log: %v)", err)
		}
		return string(data)
	}
	// Airflow 3.1+ refuses text/plain with 406, so ask for the JSON form and lay its entries out as lines.
	data, err := c.request("GET", path, "application/json", nil)
	if err != nil {
		return fmt.Sprintf("(error fetching log: %v)", err)
	}
	return renderStructuredLog(data)
}

type airflowLogEntry struct {
	Event     string          `json:"event"`
	Timestamp string          `json:"timestamp"`
	Level     string          `json:"level"`
	Logger    string          `json:"logger"`
	Exception json.RawMessage `json:"exception"`
}

type airflowLogException struct {
	ExcType  string `json:"exc_type"`
	ExcValue string `json:"exc_value"`
	Frames   []struct {
		Filename string `json:"filename"`
		Lineno   int    `json:"lineno"`
		Name     string `json:"name"`
	} `json:"frames"`
}

// renderStructuredLog turns Airflow 3's log JSON into text. Each entry is a plain line or an object with the
// message in "event"; a body that is not that JSON is shown as it came.
func renderStructuredLog(data []byte) string {
	var resp struct {
		Content []json.RawMessage `json:"content"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return string(data)
	}
	var sb strings.Builder
	for _, raw := range resp.Content {
		var line string
		if json.Unmarshal(raw, &line) == nil {
			sb.WriteString(line + "\n")
			continue
		}
		var e airflowLogEntry
		if json.Unmarshal(raw, &e) != nil {
			sb.WriteString(string(raw) + "\n")
			continue
		}
		if e.Timestamp != "" {
			sb.WriteString("[" + e.Timestamp + "] ")
		}
		if e.Level != "" {
			sb.WriteString(strings.ToUpper(e.Level) + " - ")
		}
		sb.WriteString(e.Event)
		if e.Logger != "" {
			sb.WriteString("  source=" + e.Logger)
		}
		sb.WriteString("\n")
		writeLogException(&sb, e.Exception)
	}
	return sb.String()
}

// writeLogException prints a structured exception the way Python prints a traceback.
func writeLogException(sb *strings.Builder, raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var excs []airflowLogException
	if json.Unmarshal(raw, &excs) != nil {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			text = string(raw)
		}
		sb.WriteString(text + "\n")
		return
	}
	for _, x := range excs {
		sb.WriteString("Traceback (most recent call last):\n")
		for _, f := range x.Frames {
			fmt.Fprintf(sb, "  File %q, line %d, in %s\n", f.Filename, f.Lineno, f.Name)
		}
		fmt.Fprintf(sb, "%s: %s\n", x.ExcType, x.ExcValue)
	}
}

func (c *AirflowClient) TriggerDAG(dagID string, conf map[string]interface{}) (model.DAGRun, error) {
	prefix, err := c.api()
	if err != nil {
		return model.DAGRun{}, fmt.Errorf("trigger failed: %w", err)
	}
	req := airflowTriggerRequest{Conf: conf}
	if prefix == apiV2 {
		// Airflow 3 requires the field. Now is what Airflow 2 defaulted to, and it keeps {{ ds }} defined for DAGs that use it.
		now := time.Now().UTC().Format(time.RFC3339Nano)
		req.LogicalDate = &now
	}
	body, _ := json.Marshal(req)

	data, err := c.doRequest("POST", fmt.Sprintf("%s/dags/%s/dagRuns", prefix, url.PathEscape(dagID)), bytes.NewReader(body))
	if err != nil {
		return model.DAGRun{}, fmt.Errorf("trigger failed: %w", err)
	}

	var r airflowDAGRun
	if err := json.Unmarshal(data, &r); err != nil {
		return model.DAGRun{}, fmt.Errorf("parsing trigger response: %w", err)
	}

	return r.toModel(), nil
}

func (c *AirflowClient) TogglePause(dagID string) (bool, error) {
	prefix, err := c.api()
	if err != nil {
		return false, err
	}
	// First get current state
	path := fmt.Sprintf("%s/dags/%s", prefix, url.PathEscape(dagID))
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return false, fmt.Errorf("getting DAG state: %w", err)
	}

	var current airflowDAG
	if err := json.Unmarshal(data, &current); err != nil {
		return false, fmt.Errorf("parsing DAG: %w", err)
	}

	// Toggle
	newState := !current.IsPaused
	patchBody, _ := json.Marshal(airflowPatchDAG{IsPaused: newState})

	_, err = c.doRequest("PATCH", path, bytes.NewReader(patchBody))
	if err != nil {
		return false, fmt.Errorf("updating DAG: %w", err)
	}

	return newState, nil
}

// airflowClearRequest has only fields both API versions know: Airflow 3 rejects unknown ones with 422.
type airflowClearRequest struct {
	DryRun            bool     `json:"dry_run"`
	TaskIDs           []string `json:"task_ids,omitempty"`
	OnlyFailed        bool     `json:"only_failed"`
	ResetDagRuns      bool     `json:"reset_dag_runs"`
	IncludeDownstream bool     `json:"include_downstream"`
	IncludeUpstream   bool     `json:"include_upstream"`
	DagRunID          string   `json:"dag_run_id,omitempty"`
}

// airflowPatchTaskInstance's dry_run must be sent as false on Airflow 2, where it defaults to true,
// and left out on Airflow 3, which has no such field.
type airflowPatchTaskInstance struct {
	DryRun   *bool  `json:"dry_run,omitempty"`
	NewState string `json:"new_state"`
}

type airflowPatchDAGRun struct {
	State string `json:"state"`
}

func (c *AirflowClient) SetDAGRunState(dagID, runID, state string) error {
	prefix, err := c.api()
	if err != nil {
		return err
	}
	path := fmt.Sprintf("%s/dags/%s/dagRuns/%s", prefix, url.PathEscape(dagID), url.PathEscape(runID))
	body, _ := json.Marshal(airflowPatchDAGRun{State: state})
	if _, err := c.doRequest("PATCH", path, bytes.NewReader(body)); err != nil {
		return fmt.Errorf("set DAG run state: %w", err)
	}
	return nil
}

func (c *AirflowClient) SetTaskInstanceState(task model.TaskInstance, state string) error {
	prefix, err := c.api()
	if err != nil {
		return err
	}
	path := taskInstancePath(prefix, task.DagID, task.RunID, task.TaskID)
	if task.Mapped {
		path += "/" + strconv.Itoa(task.MapIndex)
	}
	req := airflowPatchTaskInstance{NewState: state}
	if prefix == apiV1 {
		req.DryRun = new(bool)
	}
	body, _ := json.Marshal(req)
	if _, err := c.doRequest("PATCH", path, bytes.NewReader(body)); err != nil {
		return fmt.Errorf("set task instance state: %w", err)
	}
	return nil
}

func (c *AirflowClient) ClearTaskInstances(dagID, runID string, taskIDs []string, opts model.ClearOptions) ([]string, error) {
	prefix, err := c.api()
	if err != nil {
		return nil, err
	}
	reqBody := airflowClearRequest{
		DryRun:     opts.DryRun,
		TaskIDs:    taskIDs,
		OnlyFailed: opts.OnlyFailed,
		// A run left in "failed" is not picked up again by the scheduler, so clearing always requeues the run.
		ResetDagRuns:      true,
		IncludeDownstream: opts.IncludeDownstream,
		IncludeUpstream:   opts.IncludeUpstream,
		DagRunID:          runID,
	}
	body, _ := json.Marshal(reqBody)
	data, err := c.doRequest("POST", fmt.Sprintf("%s/dags/%s/clearTaskInstances", prefix, url.PathEscape(dagID)), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("clear task instances: %w", err)
	}
	// Airflow 3 answers with full task instances; Airflow 2 with references that carry no map index.
	var resp airflowTaskInstancesResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parsing clear response: %w", err)
	}
	labels := make([]string, len(resp.TaskInstances))
	for i, t := range resp.TaskInstances {
		labels[i] = t.toModel().Label()
	}
	return labels, nil
}

func parseTime(s *string) time.Time {
	if s == nil || *s == "" {
		return time.Time{}
	}
	// Airflow returns ISO 8601 format
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
	} {
		if t, err := time.Parse(layout, *s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// parseScheduleInterval extracts a display string from the schedule_interval
// field, which may be a JSON string (e.g. "@daily") or an object
// (e.g. {"__type": "timedelta", "days": 1, ...}).
func parseScheduleInterval(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	// Try as a plain string first.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	// Try as an object with a __type field.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil {
		if typ, ok := obj["__type"]; ok {
			var typStr string
			if json.Unmarshal(typ, &typStr) == nil {
				switch typStr {
				case "timedelta":
					return formatTimedelta(obj)
				case "relativedelta":
					return formatRelativedelta(obj)
				case "CronExpression":
					var cron string
					if json.Unmarshal(obj["value"], &cron) == nil && cron != "" {
						return cron
					}
				}
				return typStr
			}
		}
	}
	return string(raw)
}

func jsonInt(raw json.RawMessage) int {
	var v int
	_ = json.Unmarshal(raw, &v) // missing or non-numeric fields fall back to 0
	return v
}

func formatTimedelta(obj map[string]json.RawMessage) string {
	days := jsonInt(obj["days"])
	seconds := jsonInt(obj["seconds"])
	if days == 1 && seconds == 0 {
		return "@daily"
	}
	if days == 7 && seconds == 0 {
		return "@weekly"
	}
	hours := seconds / 3600
	mins := (seconds % 3600) / 60
	parts := ""
	if days > 0 {
		parts += fmt.Sprintf("%dd", days)
	}
	if hours > 0 {
		parts += fmt.Sprintf("%dh", hours)
	}
	if mins > 0 {
		parts += fmt.Sprintf("%dm", mins)
	}
	if parts == "" {
		parts = fmt.Sprintf("%ds", seconds)
	}
	return parts
}

func formatRelativedelta(obj map[string]json.RawMessage) string {
	months := jsonInt(obj["months"])
	days := jsonInt(obj["days"])
	if months == 1 && days == 0 {
		return "@monthly"
	}
	if months == 12 && days == 0 {
		return "@yearly"
	}
	parts := ""
	if months > 0 {
		parts += fmt.Sprintf("%dmo", months)
	}
	if days > 0 {
		parts += fmt.Sprintf("%dd", days)
	}
	if parts == "" {
		return "relativedelta"
	}
	return parts
}

// --- XCom ---

type airflowXComResponse struct {
	XComEntries  []airflowXComEntry `json:"xcom_entries"`
	TotalEntries int                `json:"total_entries"`
}

type airflowXComEntry struct {
	Key      string          `json:"key"`
	MapIndex *int            `json:"map_index"`
	Value    json.RawMessage `json:"value"`
}

// GetXComEntries lists the task instance's XComs. The list endpoint omits "value", so each entry is fetched on its own.
// Non-JSON values come back in serialized form, e.g. "datetime.date@version=2(2026-09-09)".
func (c *AirflowClient) GetXComEntries(task model.TaskInstance) ([]model.XComEntry, error) {
	prefix, err := c.api()
	if err != nil {
		return nil, err
	}
	listPath := taskInstancePath(prefix, task.DagID, task.RunID, task.TaskID) + "/xcomEntries"
	q := url.Values{}
	if task.Mapped {
		q.Set("map_index", strconv.Itoa(task.MapIndex))
	}
	var entries []model.XComEntry
	err = c.eachPage(listPath, q, func(data []byte) (int, int, error) {
		var resp airflowXComResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return 0, 0, err
		}
		for _, e := range resp.XComEntries {
			// Keep only this copy's entries in case the server ignores the map_index filter.
			if e.MapIndex != nil && *e.MapIndex != task.AirflowMapIndex() {
				continue
			}
			entries = append(entries, model.XComEntry{Key: e.Key, Value: c.getXComValue(listPath, e.Key, task.AirflowMapIndex())})
		}
		return len(resp.XComEntries), resp.TotalEntries, nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing XCom of %s: %w", task.Label(), err)
	}
	return entries, nil
}

func (c *AirflowClient) getXComValue(listPath, key string, mapIndex int) string {
	path := fmt.Sprintf("%s/%s?map_index=%d", listPath, url.PathEscape(key), mapIndex)
	data, err := c.doRequest("GET", path, nil)
	if err != nil {
		return "(error: " + err.Error() + ")"
	}
	var full airflowXComEntry
	if err := json.Unmarshal(data, &full); err != nil {
		return "(error: " + err.Error() + ")"
	}
	return xcomText(full.Value)
}

// xcomText shows a value as Airflow 2 sends it, a string, or as the JSON Airflow 3 sends by default.
func xcomText(raw json.RawMessage) string {
	var s string
	if string(raw) != "null" && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// --- DAG Detail (task graph) ---

type airflowDAGDetailResponse struct {
	DagID     string `json:"dag_id"`
	FileToken string `json:"file_token"`
	FileLoc   string `json:"fileloc"`
}

type airflowTasksResponse struct {
	Tasks []airflowTaskDetail `json:"tasks"`
}

type airflowTaskDetail struct {
	TaskID            string   `json:"task_id"`
	DownstreamTaskIDs []string `json:"downstream_task_ids"`
}

func (c *AirflowClient) GetDAGDetail(dagID string) (model.DAGDetail, error) {
	prefix, err := c.api()
	if err != nil {
		return model.DAGDetail{}, err
	}
	path := fmt.Sprintf("%s/dags/%s", prefix, url.PathEscape(dagID))
	data, err := c.doRequest("GET", path+"/details", nil)
	if err != nil {
		return model.DAGDetail{}, fmt.Errorf("get DAG detail: %w", err)
	}
	var resp airflowDAGDetailResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return model.DAGDetail{}, fmt.Errorf("parsing DAG detail: %w", err)
	}
	// details has no task list in any Airflow version; the dependencies come from the tasks endpoint.
	data, err = c.doRequest("GET", path+"/tasks", nil)
	if err != nil {
		return model.DAGDetail{}, fmt.Errorf("get DAG tasks: %w", err)
	}
	var tasksResp airflowTasksResponse
	if err := json.Unmarshal(data, &tasksResp); err != nil {
		return model.DAGDetail{}, fmt.Errorf("parsing DAG tasks: %w", err)
	}
	tasks := make([]model.TaskDep, len(tasksResp.Tasks))
	for i, t := range tasksResp.Tasks {
		tasks[i] = model.TaskDep{TaskID: t.TaskID, DownstreamIDs: t.DownstreamTaskIDs}
	}
	return model.DAGDetail{
		DagID:     resp.DagID,
		FileToken: resp.FileToken,
		FileLoc:   resp.FileLoc,
		Tasks:     tasks,
	}, nil
}

// --- DAG Source ---

func (c *AirflowClient) GetDAGSource(detail model.DAGDetail) (string, error) {
	prefix, err := c.api()
	if err != nil {
		return "", err
	}
	key := detail.FileToken
	if prefix == apiV2 {
		key = detail.DagID
	}
	// Both versions send the bare file for text/plain; Airflow 3 would wrap it in JSON otherwise.
	data, err := c.request("GET", prefix+"/dagSources/"+url.PathEscape(key), "text/plain", nil)
	if err != nil {
		return "", fmt.Errorf("get DAG source: %w", err)
	}
	return string(data), nil
}

// --- Import Errors ---

type airflowImportErrorsResponse struct {
	ImportErrors []airflowImportError `json:"import_errors"`
	TotalEntries int                  `json:"total_entries"`
}

type airflowImportError struct {
	Filename   string  `json:"filename"`
	StackTrace string  `json:"stack_trace"`
	Timestamp  *string `json:"timestamp"`
}

func (c *AirflowClient) ListImportErrors() ([]model.ImportError, error) {
	prefix, err := c.api()
	if err != nil {
		return nil, err
	}
	var errs []model.ImportError
	err = c.eachPage(prefix+"/importErrors", nil, func(data []byte) (int, int, error) {
		var resp airflowImportErrorsResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return 0, 0, err
		}
		for _, e := range resp.ImportErrors {
			errs = append(errs, model.ImportError{
				Filename:   e.Filename,
				StackTrace: e.StackTrace,
				Timestamp:  parseTime(e.Timestamp),
			})
		}
		return len(resp.ImportErrors), resp.TotalEntries, nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing import errors: %w", err)
	}
	return errs, nil
}

func mapTaskState(state string) string {
	// Airflow uses various state names; normalize common ones
	switch state {
	case "success", "failed", "running", "skipped", "upstream_failed":
		return state
	case "up_for_retry":
		return state
	case "queued", "scheduled", "deferred":
		return "running"
	case "removed", "restarting":
		return state
	default:
		return state
	}
}
