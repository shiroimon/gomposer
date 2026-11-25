package ui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/shiroimon/gomposer/internal/api"
	"github.com/shiroimon/gomposer/internal/config"
	"github.com/shiroimon/gomposer/internal/model"
)

func press(mdl tea.Model, keys ...string) tea.Model {
	for _, k := range keys {
		var msg tea.KeyMsg
		switch k {
		case "enter":
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		default:
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		var cmd tea.Cmd
		mdl, cmd = mdl.Update(msg)
		mdl = settle(mdl, cmd)
	}
	return mdl
}

// settle finishes the API call a key started and delivers its result, as Bubble Tea would in the background.
// Other commands are dropped, so status timers do not make tests sleep.
func settle(mdl tea.Model, cmd tea.Cmd) tea.Model {
	for cmd != nil {
		if am, ok := mdl.(AppModel); !ok || am.job == "" {
			return mdl
		}
		mdl, cmd = mdl.Update(cmd())
	}
	return mdl
}

func loadedApp(t *testing.T, cfg *config.Config) (tea.Model, *api.MockDataSource) {
	t.Helper()
	ds := api.NewMockDataSource()
	dags, err := ds.ListDAGs()
	if err != nil {
		t.Fatal(err)
	}
	var mdl tea.Model = NewAppModel(ds, 0, cfg, "qa")
	mdl, _ = mdl.Update(dagsLoadedMsg{dags: dags})
	mdl, _ = mdl.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	return mdl, ds
}

func TestAirflowWebURL(t *testing.T) {
	task := model.TaskInstance{TaskID: "grp.task"}
	mapped := model.TaskInstance{TaskID: "t", Mapped: true, MapIndex: 2}
	for _, c := range []struct {
		name, got, want string
	}{
		{"v2 task", AirflowWebURL("https://af.example.com/", 2, "my dag", "scheduled__2026-10-01T00:00:00+00:00", task, "logs"),
			"https://af.example.com/dags/my%20dag/grid?dag_run_id=scheduled__2026-10-01T00%3A00%3A00%2B00%3A00&tab=logs&task_id=grp.task"},
		{"v2 DAG", AirflowWebURL("https://af", 2, "d", "", model.TaskInstance{}, ""), "https://af/dags/d/grid"},
		{"v2 mapped", AirflowWebURL("https://af", 2, "d", "r", mapped, "logs"), "https://af/dags/d/grid?dag_run_id=r&map_index=2&tab=logs&task_id=t"},
		{"v3 DAG", AirflowWebURL("https://af/", 3, "my dag", "", model.TaskInstance{}, "graph"), "https://af/dags/my%20dag"},
		{"v3 run", AirflowWebURL("https://af", 3, "d", "manual__x", model.TaskInstance{}, ""), "https://af/dags/d/runs/manual__x"},
		{"v3 mapped", AirflowWebURL("https://af", 3, "d", "r", mapped, "logs"), "https://af/dags/d/runs/r/tasks/t/mapped/2"},
	} {
		if c.got != c.want {
			t.Errorf("%s:\ngot  %s\nwant %s", c.name, c.got, c.want)
		}
	}
}

func TestRuns_DownOnLastRowLoadsMore(t *testing.T) {
	mdl, ds := loadedApp(t, nil)
	am := mdl.(AppModel)
	dag, _ := am.dagList.SelectedDAG()
	base := time.Now().Add(-100 * time.Hour)
	var runs []model.DAGRun
	for i := range 30 {
		runs = append(runs, model.DAGRun{DagID: dag.ID, RunID: fmt.Sprintf("r%02d", i), State: "success", StartDate: base.Add(time.Duration(i) * time.Hour)})
	}
	ds.DAGRuns[dag.ID] = runs

	am = press(am, "enter").(AppModel)
	if am.dagRunList.Len() != runsPage || !am.dagRunList.HasMore() {
		t.Fatalf("first page: %d runs, has more %v", am.dagRunList.Len(), am.dagRunList.HasMore())
	}
	for range runsPage - 1 {
		am = press(am, "j").(AppModel)
	}
	am = press(am, "j").(AppModel)
	if am.dagRunList.Len() != 30 || am.dagRunList.HasMore() {
		t.Fatalf("after load more: %d runs, has more %v", am.dagRunList.Len(), am.dagRunList.HasMore())
	}
	if r, _ := am.dagRunList.SelectedRun(); r.RunID != "r04" {
		t.Errorf("cursor should move onto the first older run, on %s", r.RunID)
	}
}

// failingRuns is a data source whose run list cannot be read.
type failingRuns struct{ *api.MockDataSource }

func (failingRuns) ListDAGRuns(string, int) ([]model.DAGRun, int, error) {
	return nil, 0, errors.New("API error 403: forbidden")
}

func TestRuns_ShowsLoadError(t *testing.T) {
	var mdl tea.Model = NewAppModel(failingRuns{api.NewMockDataSource()}, 0, nil, "qa")
	mdl, _ = mdl.Update(dagsLoadedMsg{dags: []model.DAG{{ID: "d"}}})
	mdl, _ = mdl.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	mdl = press(mdl, "enter")
	if view := mdl.View(); !strings.Contains(view, "Could not load DAG runs") || !strings.Contains(view, "403") {
		t.Errorf("error not shown:\n%s", view)
	}
}

func TestMappedTask_RowsAndLogPerCopy(t *testing.T) {
	mdl, _ := loadedApp(t, nil)
	am := mdl.(AppModel)
	for {
		if d, _ := am.dagList.SelectedDAG(); d.ID == "master_table_update" {
			break
		}
		am = press(am, "j").(AppModel)
	}
	am = press(am, "enter", "enter").(AppModel)
	if !strings.Contains(am.View(), "transform_master_table_update[2]") {
		t.Fatalf("mapped copies not listed:\n%s", am.View())
	}
	am = press(am, "j", "j", "j").(AppModel) // extract, then transform[0], [1], [2]
	task, _ := am.taskInstanceList.SelectedTask()
	if !task.Mapped || task.MapIndex != 2 {
		t.Fatalf("selected %+v", task)
	}
	am = press(am, "enter").(AppModel)
	if am.tab != TabLogs || am.logView.Task().Label() != "transform_master_table_update[2]" || !strings.Contains(am.logView.rawContent, "transform_master_table_update[2]") {
		t.Errorf("log of the wrong copy: %s", am.logView.Task().Label())
	}
}

func TestProblemList_SortsFailedFirst(t *testing.T) {
	now := time.Now()
	p := NewProblemListModel([]model.TaskInstance{
		{TaskID: "run_old", State: "running", StartDate: now.Add(-2 * time.Hour)},
		{TaskID: "retry", State: "up_for_retry", StartDate: now},
		{TaskID: "fail_old", State: "failed", StartDate: now.Add(-time.Hour)},
		{TaskID: "fail_new", State: "failed", StartDate: now},
	}, now.Add(-problemWindow))
	var got []string
	for _, t := range p.tasks {
		got = append(got, t.TaskID)
	}
	if strings.Join(got, ",") != "fail_new,fail_old,retry,run_old" {
		t.Errorf("order: %v", got)
	}
}

func TestOpenInAirflow_UsesWebserverURL(t *testing.T) {
	var opened string
	orig := openBrowser
	openBrowser = func(u string) error { opened = u; return nil }
	defer func() { openBrowser = orig }()

	cfg := &config.Config{Environments: map[string]config.Environment{"qa": {WebserverURL: "https://af"}}}
	mdl, _ := loadedApp(t, cfg)
	am := mdl.(AppModel)
	dag, _ := am.dagList.SelectedDAG()
	press(mdl, "o")
	if opened != "https://af/dags/"+dag.ID+"/grid?tab=graph" {
		t.Errorf("opened %q", opened)
	}

	opened = ""
	mdl, _ = loadedApp(t, nil)
	mdl = press(mdl, "o")
	if opened != "" || !strings.Contains(mdl.(AppModel).statusMsg, "webserver_url") {
		t.Errorf("without config: opened %q, status %q", opened, mdl.(AppModel).statusMsg)
	}
}

func TestProblems_EnterJumpsToTask(t *testing.T) {
	mdl, ds := loadedApp(t, nil)
	mdl = press(mdl, "!")
	am := mdl.(AppModel)
	if am.overlay != overlayProblems {
		t.Fatal("problems overlay did not open")
	}
	want, ok := am.problems.Selected()
	if !ok {
		t.Fatal("mock has no problem tasks")
	}
	if p, _ := ds.ListProblemTaskInstances(time.Now().Add(-problemWindow)); len(p) == 0 {
		t.Fatal("mock returned no problems")
	}
	am = press(mdl, "enter").(AppModel)
	if am.overlay != overlayNone || am.tab != TabTaskInstances {
		t.Fatalf("overlay %d tab %s", am.overlay, tabNames[am.tab])
	}
	got, _ := am.taskInstanceList.SelectedTask()
	if got.DagID != want.DagID || got.RunID != want.RunID || got.TaskID != want.TaskID {
		t.Errorf("jumped to %s/%s/%s, want %s/%s/%s", got.DagID, got.RunID, got.TaskID, want.DagID, want.RunID, want.TaskID)
	}
}

// openFailedRunTasks lands on the Tasks tab of a run that has a failed task, cursor on it.
func openFailedRunTasks(t *testing.T) (tea.Model, model.TaskInstance) {
	t.Helper()
	mdl, _ := loadedApp(t, nil)
	mdl = press(mdl, "!", "enter")
	am := mdl.(AppModel)
	task, _ := am.taskInstanceList.SelectedTask()
	if task.State != "failed" {
		t.Fatalf("expected a failed task, got %s", task.State)
	}
	return mdl, task
}

func TestClearDialog_PreviewThenClear(t *testing.T) {
	mdl, task := openFailedRunTasks(t)
	am := press(mdl, "c").(AppModel)
	if am.clear == nil || !am.clear.opts.IncludeDownstream {
		t.Fatal("single-task clear should start with downstream on")
	}
	if !strings.Contains(am.View(), "[d]ownstream:on") {
		t.Error("options line not shown")
	}
	am = press(am, "enter").(AppModel)
	if am.overlay != overlayClearPreview || len(am.clear.preview) == 0 || am.clear.preview[0] != task.TaskID {
		t.Fatalf("preview: overlay %d ids %v", am.overlay, am.clear.preview)
	}
	before, _ := am.taskInstanceList.SelectedTask()
	if before.State != "failed" {
		t.Fatal("dry run changed state")
	}

	am = press(am, "y").(AppModel)
	if am.clear != nil || am.overlay != overlayNone {
		t.Fatal("dialog not closed after clear")
	}
	after, _ := am.taskInstanceList.SelectedTask()
	if after.State == "failed" {
		t.Errorf("task still failed after clear; status %q", am.statusMsg)
	}
}

func TestClearDialog_EscCancels(t *testing.T) {
	mdl, _ := openFailedRunTasks(t)
	am := press(mdl, "c", "enter", "esc").(AppModel)
	if am.clear != nil || am.overlay != overlayNone {
		t.Fatal("esc on preview did not cancel")
	}
	got, _ := am.taskInstanceList.SelectedTask()
	if got.State != "failed" {
		t.Error("cancelled clear still changed state")
	}
}

func TestTaskMark_ConfirmSetsState(t *testing.T) {
	mdl, _ := openFailedRunTasks(t)
	am := press(mdl, "s", "n").(AppModel)
	if got, _ := am.taskInstanceList.SelectedTask(); got.State != "failed" {
		t.Fatal("declined mark changed state")
	}
	am = press(am, "s", "y").(AppModel)
	if got, _ := am.taskInstanceList.SelectedTask(); got.State != "success" {
		t.Errorf("state %s, status %q", got.State, am.statusMsg)
	}
}

func TestRunInfo_OverlayShowsType(t *testing.T) {
	mdl, _ := loadedApp(t, nil)
	am := press(mdl, "enter", "i").(AppModel)
	if am.overlay != overlayRunInfo || !strings.Contains(am.overlayContent, "scheduled") {
		t.Errorf("overlay %d content %q", am.overlay, am.overlayContent)
	}
}

func TestDAGsHelp_MoreListsHiddenKeys(t *testing.T) {
	mdl, _ := loadedApp(t, nil)
	view := mdl.View()
	for _, hidden := range []string{"space select", "S source", "G graph", "diagnose"} {
		if strings.Contains(view, hidden) {
			t.Errorf("help bar should not show %q", hidden)
		}
	}
	if !strings.Contains(view, "? more") {
		t.Error("help bar should offer ? more")
	}
	am := press(mdl, "?").(AppModel)
	if am.overlay != overlayKeys {
		t.Fatal("? did not open the key list")
	}
	for _, d := range []string{"select (for bulk pause)", "source", "graph", "filter", "open in Airflow"} {
		if !strings.Contains(am.overlayContent, d) {
			t.Errorf("key list missing %q", d)
		}
	}
	if am = press(am, "esc").(AppModel); am.overlay != overlayNone {
		t.Error("esc should close the key list")
	}
}

func TestWaitFor_OverlayWithoutProject(t *testing.T) {
	mdl, _ := openFailedRunTasks(t)
	am := press(mdl, "w").(AppModel)
	if am.overlay != overlayWaitFor || !strings.Contains(am.overlayContent, "set gcp_project") {
		t.Fatalf("overlay %d content %q", am.overlay, am.overlayContent)
	}
	if !strings.Contains(am.View(), "Waiting for: ") {
		t.Error("title not shown")
	}
	am = press(am, "esc").(AppModel)
	if am.overlay != overlayNone {
		t.Error("esc did not close the overlay")
	}
}
