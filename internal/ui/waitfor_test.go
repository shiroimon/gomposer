package ui

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/shiroimon/gomposer/internal/config"
)

func stubCLI(t *testing.T, fn func(name string, args ...string) ([]byte, error)) {
	t.Helper()
	orig := cliRun
	var mu sync.Mutex
	cliRun = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		return fn(name, args...)
	}
	t.Cleanup(func() { cliRun = orig })
}

func TestParseWaitTargets(t *testing.T) {
	ts := func(s string) time.Time { tm, _ := time.Parse(time.RFC3339, s); return tm }
	run := map[string]string{"execution-date": "2026-11-23T23:00:00+00:00"}
	entries := []logEntry{
		{Timestamp: ts("2026-11-25T00:40:00Z"), Labels: run, TextPayload: "Sensor checks existence of table: proj-a:ds.tbl_20261125"},
		{Timestamp: ts("2026-11-25T00:39:00Z"), Labels: run, TextPayload: "Sensor checks existence of table: proj-a:ds.tbl_20261125"},
		{Timestamp: ts("2026-11-25T00:38:00Z"), Labels: run, TextPayload: "Sensor checks existence of : bucket-x, upstream/20261125"},
		{Timestamp: ts("2026-11-24T00:38:00Z"), Labels: map[string]string{"execution-date": "2026-11-22T23:00:00+00:00"},
			TextPayload: "Sensor checks existence of table: proj-a:ds.tbl_20261124"},
	}
	targets, lastPoll := ParseWaitTargets(entries)
	want := []WaitTarget{{"bq", "proj-a:ds.tbl_20261125"}, {"gcs", "gs://bucket-x/upstream/20261125"}}
	if len(targets) != len(want) {
		t.Fatalf("targets = %v, want %v (the other run's table must be dropped)", targets, want)
	}
	for i := range want {
		if targets[i] != want[i] {
			t.Errorf("targets[%d] = %v, want %v", i, targets[i], want[i])
		}
	}
	if !lastPoll.Equal(ts("2026-11-25T00:40:00Z")) {
		t.Errorf("lastPoll = %v", lastPoll)
	}
}

func TestPreviousDayName(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"gs://b/upstream/20261125", "gs://b/upstream/20261124", true},
		{"p:ds.tbl_20260301", "p:ds.tbl_20260228", true},
		{"p:ds.tbl", "", false},
		{"p:ds.tbl_20261399", "", false},
	}
	for _, c := range cases {
		got, ok := PreviousDayName(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("PreviousDayName(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestCheckPresence(t *testing.T) {
	cases := []struct {
		name   string
		target WaitTarget
		out    string
		err    error
		want   Presence
	}{
		{
			name:   "gcs present",
			target: WaitTarget{"gcs", "gs://b/o"},
			out:    `{"name": "o", "creation_time": "2026-11-23T21:59:18+0000"}`,
			want:   Presence{State: "present", Rows: -1, CreatedAt: time.Date(2026, 11, 23, 21, 59, 18, 0, time.UTC)},
		},
		{
			name:   "gcs missing",
			target: WaitTarget{"gcs", "gs://b/o"},
			err:    errors.New("exit status 1: ERROR: (gcloud.storage.objects.describe) gs://b/o not found: 404."),
			want:   Presence{State: "missing", Rows: -1},
		},
		{
			name:   "bq present",
			target: WaitTarget{"bq", "p:d.t"},
			out:    `{"creationTime": "1795474946310", "numRows": "10088", "type": "TABLE"}`,
			want:   Presence{State: "present", Rows: 10088, CreatedAt: time.UnixMilli(1795474946310)},
		},
		{
			name:   "bq missing, message wrapped by bq",
			target: WaitTarget{"bq", "p:d.t"},
			err:    errors.New("exit status 2: BigQuery error in show operation: Not found:\nTable p:d.t"),
			want:   Presence{State: "missing", Rows: -1},
		},
		{
			name:   "bq dataset hidden",
			target: WaitTarget{"bq", "p:d.t"},
			err:    errors.New("exit status 2: BigQuery error in show operation: Not found: Dataset p:d"),
			want:   Presence{State: "unknown", Rows: -1, Detail: "dataset not found, or you have no access to it"},
		},
		{
			name:   "gcs forbidden",
			target: WaitTarget{"gcs", "gs://b/o"},
			err:    errors.New("exit status 1: ERROR: HTTPError 403: caller does not have storage.objects.get access"),
			want:   Presence{State: "unknown", Rows: -1, Detail: "access denied"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubCLI(t, func(string, ...string) ([]byte, error) { return []byte(c.out), c.err })
			got := CheckPresence(c.target)
			if got.State != c.want.State || got.Rows != c.want.Rows || got.Detail != c.want.Detail || !got.CreatedAt.Equal(c.want.CreatedAt) {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestCheckPresenceCommands(t *testing.T) {
	var calls []string
	stubCLI(t, func(name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return []byte(`{}`), nil
	})
	CheckPresence(WaitTarget{"gcs", "gs://b/o"})
	CheckPresence(WaitTarget{"bq", "p:d.t"})
	want := []string{
		"gcloud storage objects describe gs://b/o --format=json",
		"bq --headless show --format=json p:d.t",
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call %d = %q, want %q", i, calls[i], want[i])
		}
	}
}

func TestFetchWaitForMissingProject(t *testing.T) {
	called := false
	orig := gcloudRun
	gcloudRun = func(args ...string) ([]byte, error) { called = true; return nil, nil }
	t.Cleanup(func() { gcloudRun = orig })

	w := FetchWaitFor("", "mock", "d", "scheduled__2026-11-23T23:00:00+00:00", "t", nil, time.Now())
	if called {
		t.Error("gcloud must not run without a project")
	}
	if !strings.Contains(w.Notice, "mock mode") {
		t.Errorf("Notice = %q", w.Notice)
	}
}

func TestFetchWaitFor(t *testing.T) {
	var gotArgs []string
	stubGcloud(t, `[
		{"timestamp": "2026-11-25T00:40:00Z", "labels": {"execution-date": "2026-11-23T23:00:00+00:00"},
		 "textPayload": "Sensor checks existence of table: p:ds.tbl_20261125"}
	]`, &gotArgs)
	stubCLI(t, func(name string, args ...string) ([]byte, error) {
		if strings.HasSuffix(args[len(args)-1], "_20261124") {
			return []byte(`{"creationTime": "1795474946310", "numRows": "5"}`), nil
		}
		return nil, errors.New("exit status 2: Not found: Table p:ds.tbl_20261125")
	})

	w := FetchWaitFor("proj", "prod", "dag_a", "scheduled__2026-11-23T23:00:00+00:00", "wait_t", nil, time.Now())
	if w.Notice != "" {
		t.Fatalf("Notice = %q", w.Notice)
	}
	filter := gotArgs[2]
	for _, s := range []string{`labels."execution-date"="2026-11-23T23:00:00+00:00"`, `timestamp>="2026-11-23T23:00:00Z"`, `textPayload:"Sensor checks existence of"`} {
		if !strings.Contains(filter, s) {
			t.Errorf("filter lacks %s:\n%s", s, filter)
		}
	}
	if strings.Contains(filter, "try-number") {
		t.Error("filter must span every try: a cleared sensor keeps polling the same target")
	}
	if len(w.Checks) != 1 {
		t.Fatalf("Checks = %+v", w.Checks)
	}
	c := w.Checks[0]
	if c.Now.State != "missing" || c.PrevName != "p:ds.tbl_20261124" || c.Prev.State != "present" || c.Prev.Rows != 5 {
		t.Errorf("check = %+v", c)
	}

	out := ansi.Strip(w.Render(120))
	for _, s := range []string{"BQ   p:ds.tbl_20261125", "now       missing", "20261124  present  created ", "· 5 rows"} {
		if !strings.Contains(out, s) {
			t.Errorf("render lacks %q:\n%s", s, out)
		}
	}
}

func TestFetchWaitForNoSensorLines(t *testing.T) {
	stubGcloud(t, `[]`, nil)
	w := FetchWaitFor("proj", "prod", "d", "manual__2026-11-25T00:00:00+00:00", "t", nil, time.Now())
	if !strings.Contains(w.Notice, "No sensor poll lines") || len(w.Checks) != 0 {
		t.Errorf("got %+v", w)
	}
}

func TestGroupThousands(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 10088: "10,088", 1234567: "1,234,567"} {
		if got := groupThousands(in); got != want {
			t.Errorf("groupThousands(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestApplyHints(t *testing.T) {
	var gotArgv [][]string
	stubCLI(t, func(name string, args ...string) ([]byte, error) {
		gotArgv = append(gotArgv, append([]string{name}, args...))
		return []byte("shard  tables\n20261125  38\n20261124  41\n"), nil
	})
	hints := []config.WaitHint{
		{
			Match: "gs://notify/upstream/*",
			Note:  "Placed by the upstream team.",
			Links: []string{"https://example.com/runs?date={date_iso}"},
			Checks: []config.WaitHintCheck{
				{Label: "shards", Command: []string{"bq", "query", "where d in ('{date}', '{prev_date}')", "{name}"}},
			},
		},
		{Match: "gs://notify/other/*", Note: "must not match"},
	}
	checks := []WaitCheck{
		{Target: WaitTarget{"gcs", "gs://notify/upstream/20261125"}, Now: Presence{State: "missing"}},
		{Target: WaitTarget{"gcs", "gs://notify/upstream/20261124"}, Now: Presence{State: "present"}},
	}
	applyHints(checks, hints)

	if len(checks[1].Hints) != 0 || len(gotArgv) != 1 {
		t.Fatalf("a present target must not run hints; argv = %v", gotArgv)
	}
	if len(checks[0].Hints) != 1 {
		t.Fatalf("hints = %+v", checks[0].Hints)
	}
	want := []string{"bq", "query", "where d in ('20261125', '20261124')", "gs://notify/upstream/20261125"}
	if strings.Join(gotArgv[0], "|") != strings.Join(want, "|") {
		t.Errorf("argv = %q, want %q", gotArgv[0], want)
	}
	h := checks[0].Hints[0]
	if h.Links[0] != "https://example.com/runs?date=2026-11-25" {
		t.Errorf("link = %q", h.Links[0])
	}

	w := WaitFor{Checks: checks[:1]}
	out := ansi.Strip(w.Render(120))
	for _, s := range []string{
		"note      Placed by the upstream team.",
		"link      https://example.com/runs?date=2026-11-25",
		"check     shards",
		"               20261125  38", // output indented under the value column
	} {
		if !strings.Contains(out, s) {
			t.Errorf("render lacks %q:\n%s", s, out)
		}
	}
}

func TestRunHintCommand(t *testing.T) {
	stubCLI(t, func(string, ...string) ([]byte, error) {
		return nil, errors.New("exit status 2: Access Denied:\n  Table p:d.t")
	})
	if got := runHintCommand([]string{"bq"}); got != "(failed: exit status 2: Access Denied: Table p:d.t)" {
		t.Errorf("got %q", got)
	}
	if got := runHintCommand(nil); got != "(no command)" {
		t.Errorf("got %q", got)
	}

	stubCLI(t, func(string, ...string) ([]byte, error) {
		return []byte(strings.Repeat("row\n", hintOutputLines+5)), nil
	})
	got := strings.Split(runHintCommand([]string{"x"}), "\n")
	if len(got) != hintOutputLines+1 || got[len(got)-1] != "… 5 more lines" {
		t.Errorf("got %d lines, last %q", len(got), got[len(got)-1])
	}
}

func TestHintVarsWithoutDate(t *testing.T) {
	if got := hintVars("p:d.t").Replace("{name} {date}"); got != "p:d.t {date}" {
		t.Errorf("got %q", got)
	}
}

func TestApplyHintsUpstream(t *testing.T) {
	stubCLI(t, func(name string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "--headless show --format=json p:d.refreshed":
			return []byte(`{"creationTime": "1700000000000", "lastModifiedTime": "1795550703226", "numRows": "3"}`), nil
		case "storage objects describe gs://n/upstream/20261125 --format=json":
			return nil, errors.New("exit status 1: ERROR: gs://n/upstream/20261125 not found: 404.")
		}
		return nil, errors.New("unexpected " + strings.Join(args, " "))
	})
	checks := []WaitCheck{{Target: WaitTarget{"bq", "p:d.out_20261125"}, Now: Presence{State: "missing"}}}
	applyHints(checks, []config.WaitHint{{
		Match:    "p:d.out_*",
		Upstream: []string{"p:d.refreshed", "gs://n/upstream/{date}"},
	}})
	up := checks[0].Hints[0].Upstream
	if len(up) != 2 || up[0].Presence.State != "present" || up[1].Name != "gs://n/upstream/20261125" || up[1].Presence.State != "missing" {
		t.Fatalf("upstream = %+v", up)
	}
	out := ansi.Strip(WaitFor{Checks: checks}.Render(120))
	modified := "· modified " + time.UnixMilli(1795550703226).Local().Format("2006-01-02 15:04")
	for _, s := range []string{"upstream  p:d.refreshed", modified, "upstream  gs://n/upstream/20261125", "missing"} {
		if !strings.Contains(out, s) {
			t.Errorf("render lacks %q:\n%s", s, out)
		}
	}
}
