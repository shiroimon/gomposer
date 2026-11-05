package ui

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiroimon/gomposer/internal/model"
)

func sampleDAGRuns() []model.DAGRun {
	now := time.Now()
	return []model.DAGRun{
		{DagID: "dag_a", RunID: "run_1", State: "success", StartDate: now.Add(-3 * time.Hour), EndDate: now.Add(-2 * time.Hour)},
		{DagID: "dag_a", RunID: "run_2", State: "failed", StartDate: now.Add(-2 * time.Hour), EndDate: now.Add(-1 * time.Hour)},
		{DagID: "dag_a", RunID: "run_3", State: "running", StartDate: now.Add(-30 * time.Minute)},
	}
}

func TestDAGRunListModel_CursorNavigation(t *testing.T) {
	m := NewDAGRunListModel("dag_a", sampleDAGRuns(), 0)

	if run, ok := m.SelectedRun(); !ok || run.RunID != "run_1" {
		t.Errorf("expected run_1 initially, got %q", run.RunID)
	}

	m.CursorDown()
	if run, _ := m.SelectedRun(); run.RunID != "run_2" {
		t.Errorf("expected run_2, got %q", run.RunID)
	}

	m.CursorDown()
	m.CursorDown() // should not go past last
	if run, _ := m.SelectedRun(); run.RunID != "run_3" {
		t.Errorf("expected run_3, got %q", run.RunID)
	}

	m.CursorUp()
	m.CursorUp()
	m.CursorUp() // should not go past first
	if run, _ := m.SelectedRun(); run.RunID != "run_1" {
		t.Errorf("expected run_1, got %q", run.RunID)
	}
}

func TestDAGRunListModel_ViewContainsRuns(t *testing.T) {
	m := NewDAGRunListModel("dag_a", sampleDAGRuns(), 0)
	view := m.View()

	for _, id := range []string{"run_1", "run_2", "run_3"} {
		if !strings.Contains(view, id) {
			t.Errorf("expected view to contain %q", id)
		}
	}

	for _, state := range []string{"success", "failed", "running"} {
		if !strings.Contains(view, state) {
			t.Errorf("expected view to contain state %q", state)
		}
	}
}

func TestDAGRunListModel_EmptyList(t *testing.T) {
	m := NewDAGRunListModel("dag_a", nil, 0)
	view := m.View()

	if !strings.Contains(view, "No DAG Runs found") {
		t.Error("expected 'No DAG Runs found' for empty list")
	}

	_, ok := m.SelectedRun()
	if ok {
		t.Error("expected no selected run for empty list")
	}
}

func TestDAGRunListModel_DagID(t *testing.T) {
	m := NewDAGRunListModel("my_dag", nil, 0)
	if m.DagID() != "my_dag" {
		t.Errorf("expected 'my_dag', got %q", m.DagID())
	}
}

func TestDetectFalseSuccess_Concurrent(t *testing.T) {
	var runs []model.DAGRun
	for i := 0; i < 25; i++ {
		runs = append(runs, model.DAGRun{DagID: "d", RunID: fmt.Sprintf("run_%d", i), State: "success"})
	}
	runs = append(runs, model.DAGRun{DagID: "d", RunID: "run_failed", State: "failed"})

	var calls int32
	found := DetectFalseSuccess(runs, func(dagID, runID string) ([]model.TaskInstance, error) {
		atomic.AddInt32(&calls, 1)
		if runID == "run_3" || runID == "run_17" {
			return []model.TaskInstance{{TaskID: "a", State: "upstream_failed"}}, nil
		}
		if runID == "run_5" {
			return nil, errors.New("boom")
		}
		return []model.TaskInstance{{TaskID: "a", State: "success"}}, nil
	})

	if calls != 25 {
		t.Errorf("expected 25 lookups (success runs only), got %d", calls)
	}
	if len(found) != 2 || !found["run_3"] || !found["run_17"] {
		t.Errorf("unexpected falseSuccess: %v", found)
	}
}

func TestDAGRunListModel_LoadMoreHint(t *testing.T) {
	runs := []model.DAGRun{{DagID: "d", RunID: "a"}, {DagID: "d", RunID: "b"}}
	m := NewDAGRunListModel("d", runs, 40)
	if !m.HasMore() || !strings.Contains(m.CountLabel(), "latest 2 of 40") || !strings.Contains(m.CountLabel(), "loads more") {
		t.Errorf("label %q", m.CountLabel())
	}
	if m.OnLastRow() {
		t.Error("cursor starts on the first row")
	}
	m.CursorDown()
	if !m.OnLastRow() {
		t.Error("cursor should be on the last row")
	}
	m.UpdateTotal(2)
	if m.HasMore() || m.CountLabel() != "2 runs" {
		t.Errorf("label %q", m.CountLabel())
	}
}

func TestDAGRunListModel_LoadErrorShownWhenEmpty(t *testing.T) {
	m := NewDAGRunListModel("d", nil, 0)
	m.SetLoadError(errors.New("API error 500"))
	if !strings.Contains(m.View(), "API error 500") {
		t.Errorf("view %q", m.View())
	}
}
