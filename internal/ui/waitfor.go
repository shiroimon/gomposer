package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shiroimon/gomposer/internal/config"
)

// cliTimeout bounds one gcloud / bq call so a hung CLI cannot keep the job spinner up forever.
const cliTimeout = 30 * time.Second

// cliRun runs an external CLI and returns its stdout; on failure the error carries stderr and stdout,
// because bq prints its errors to stdout. Replaced in tests.
var cliRun = func(name string, args ...string) ([]byte, error) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, fmt.Errorf("%s CLI not found", name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()+"\n"+string(out)))
	}
	return out, nil
}

// WaitTarget is one object a sensor polls for, taken from the line the sensor logs on each poke.
type WaitTarget struct {
	Kind string // "gcs" or "bq"
	Name string // gs://bucket/object or project:dataset.table
}

// Airflow's Google provider logs these on every poke; the rendered names are not exposed elsewhere
// without per-operator field knowledge.
var (
	gcsSensorLine = regexp.MustCompile(`Sensor checks existence of : ([^,\s]+), (\S+)`)
	bqSensorLine  = regexp.MustCompile(`Sensor checks existence of table: (\S+:\S+)`)
)

// ParseWaitTargets returns the targets in entries (newest first), keeping only the run of the
// newest entry so a filter without an execution date does not mix days. lastPoll is the newest line.
func ParseWaitTargets(entries []logEntry) (targets []WaitTarget, lastPoll time.Time) {
	seen := map[WaitTarget]bool{}
	run := ""
	for i, e := range entries {
		if i == 0 {
			run = e.Labels["execution-date"]
		} else if e.Labels["execution-date"] != run {
			continue
		}
		var t WaitTarget
		if m := gcsSensorLine.FindStringSubmatch(e.TextPayload); m != nil {
			t = WaitTarget{Kind: "gcs", Name: "gs://" + m[1] + "/" + m[2]}
		} else if m := bqSensorLine.FindStringSubmatch(e.TextPayload); m != nil {
			t = WaitTarget{Kind: "bq", Name: m[1]}
		} else {
			continue
		}
		if e.Timestamp.After(lastPoll) {
			lastPoll = e.Timestamp
		}
		if !seen[t] {
			seen[t] = true
			targets = append(targets, t)
		}
	}
	return targets, lastPoll
}

var trailingDate = regexp.MustCompile(`(\d{8})$`)

// PreviousDayName shifts a trailing YYYYMMDD back one day, so today's target can be compared with
// when yesterday's arrived. ok is false when the name does not end in a date.
func PreviousDayName(name string) (string, bool) {
	m := trailingDate.FindString(name)
	if m == "" {
		return "", false
	}
	d, err := time.Parse("20060102", m)
	if err != nil {
		return "", false
	}
	return strings.TrimSuffix(name, m) + d.AddDate(0, 0, -1).Format("20060102"), true
}

// Presence is what a CLI says about a target right now.
type Presence struct {
	State      string // "present", "missing", or "unknown" when the CLI could not tell
	CreatedAt  time.Time
	ModifiedAt time.Time
	Rows       int64 // BigQuery tables only; -1 when not reported
	Detail     string
}

// CheckPresence asks gcloud or bq whether a target exists, and when it was created.
func CheckPresence(t WaitTarget) Presence {
	switch t.Kind {
	case "gcs":
		out, err := cliRun("gcloud", "storage", "objects", "describe", t.Name, "--format=json")
		if err != nil {
			return classifyCLIError(err, "not found: 404", "")
		}
		var obj struct {
			CreationTime string `json:"creation_time"`
			UpdateTime   string `json:"update_time"`
		}
		if err := json.Unmarshal(out, &obj); err != nil {
			return Presence{State: "unknown", Rows: -1, Detail: "parsing gcloud output: " + err.Error()}
		}
		return Presence{State: "present", Rows: -1, CreatedAt: parseGCSTime(obj.CreationTime), ModifiedAt: parseGCSTime(obj.UpdateTime)}
	case "bq":
		// --headless: bq otherwise may stop to ask for a default project on first use.
		out, err := cliRun("bq", "--headless", "show", "--format=json", t.Name)
		if err != nil {
			return classifyCLIError(err, "Not found: Table", "Not found: Dataset")
		}
		var tbl struct {
			CreationTime     string `json:"creationTime"`
			LastModifiedTime string `json:"lastModifiedTime"`
			NumRows          string `json:"numRows"`
		}
		if err := json.Unmarshal(out, &tbl); err != nil {
			return Presence{State: "unknown", Rows: -1, Detail: "parsing bq output: " + err.Error()}
		}
		p := Presence{State: "present", Rows: -1}
		if ms, err := strconv.ParseInt(tbl.CreationTime, 10, 64); err == nil {
			p.CreatedAt = time.UnixMilli(ms)
		}
		if ms, err := strconv.ParseInt(tbl.LastModifiedTime, 10, 64); err == nil {
			p.ModifiedAt = time.UnixMilli(ms)
		}
		if n, err := strconv.ParseInt(tbl.NumRows, 10, 64); err == nil {
			p.Rows = n
		}
		return p
	}
	return Presence{State: "unknown", Rows: -1, Detail: "unsupported target kind " + t.Kind}
}

// classifyCLIError tells "does not exist" apart from "cannot see". BigQuery answers "Not found: Dataset"
// both when the dataset is missing and when the caller has no access to it, so that stays unknown.
func classifyCLIError(err error, missingMarker, hiddenMarker string) Presence {
	// bq wraps its messages at 80 columns, which can split a marker across lines.
	msg := strings.Join(strings.Fields(err.Error()), " ")
	switch {
	case strings.Contains(msg, missingMarker):
		return Presence{State: "missing", Rows: -1}
	case hiddenMarker != "" && strings.Contains(msg, hiddenMarker):
		return Presence{State: "unknown", Rows: -1, Detail: "dataset not found, or you have no access to it"}
	case strings.Contains(msg, "Access Denied") || httpForbidden.MatchString(msg):
		return Presence{State: "unknown", Rows: -1, Detail: "access denied"}
	}
	return Presence{State: "unknown", Rows: -1, Detail: msg}
}

var httpForbidden = regexp.MustCompile(`\b403\b`)

func parseGCSTime(s string) time.Time {
	for _, layout := range []string{"2006-01-02T15:04:05-0700", time.RFC3339Nano} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// WaitCheck is one target with its current state and, for dated names, the previous day's.
type WaitCheck struct {
	Target   WaitTarget
	Now      Presence
	PrevName string // empty when the name does not end in a date
	Prev     Presence
	Hints    []HintResult // config hints matching a target that is not there yet
}

// HintResult is a config hint with its checks already run.
type HintResult struct {
	Note     string
	Links    []string
	Upstream []UpstreamState
	Checks   []HintOutput
}

type UpstreamState struct {
	Name     string
	Presence Presence
}

type HintOutput struct {
	Label  string
	Output string
}

// WaitFor is what a sensor task is waiting for, read from Cloud Logging and checked live.
type WaitFor struct {
	Summary     string // project and when the sensor last polled; empty when the query did not run
	Notice      string
	Checks      []WaitCheck
	CheckedAt   time.Time
	ExplorerURL string
}

// waitLookback bounds the log search when the run ID carries no logical date to anchor it.
const waitLookback = 7 * 24 * time.Hour

// FetchWaitFor finds the targets a sensor polled in this run and checks each of them now.
func FetchWaitFor(project, envName, dagID, runID, taskID string, hints []config.WaitHint, now time.Time) WaitFor {
	if project == "" {
		return WaitFor{Notice: missingProjectMsg(envName)}
	}
	execDate := ExecutionDateFromRunID(runID)
	since := now.Add(-waitLookback)
	if t, err := time.Parse(time.RFC3339Nano, execDate); err == nil {
		since = t
	}
	base := TaskLogFilter(dagID, taskID, execDate, 0)
	w := WaitFor{ExplorerURL: LogsExplorerURL(project, base, since, now)}

	filter := base + fmt.Sprintf("\ntimestamp>=\"%s\"\n", since.UTC().Format(time.RFC3339)) +
		`textPayload:"Sensor checks existence of"`
	entries, err := readLogs(project, filter, 50, "desc")
	if err != nil {
		w.Notice = fmt.Sprintf("(Cloud Logging query failed: %v)", err)
		return w
	}
	targets, lastPoll := ParseWaitTargets(entries)
	if len(targets) == 0 {
		w.Notice = "(No sensor poll lines in Cloud Logging for this run.\n" +
			" Only GCS object and BigQuery table existence sensors are recognized.)"
		return w
	}
	// Deferrable sensors log their target once before handing off to the triggerer, so this is not
	// necessarily the latest poke.
	w.Summary = fmt.Sprintf("project: %s · target last logged %s", project, lastPoll.Local().Format("2006-01-02 15:04:05"))
	w.Checks = checkAll(targets)
	applyHints(w.Checks, hints)
	w.CheckedAt = time.Now()
	return w
}

// checkAll runs every CLI call at once; each bq call takes seconds, and the previous day doubles them.
func checkAll(targets []WaitTarget) []WaitCheck {
	checks := make([]WaitCheck, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		checks[i].Target = t
		wg.Add(1)
		go func() {
			defer wg.Done()
			checks[i].Now = CheckPresence(t)
		}()
		if prev, ok := PreviousDayName(t.Name); ok {
			checks[i].PrevName = prev
			wg.Add(1)
			go func() {
				defer wg.Done()
				checks[i].Prev = CheckPresence(WaitTarget{Kind: t.Kind, Name: prev})
			}()
		}
	}
	wg.Wait()
	return checks
}

// hintOutputLines caps a check's output so one chatty command cannot push the rest off screen.
const hintOutputLines = 40

// applyHints attaches the hints whose pattern matches a target that is not there yet and runs their
// checks, all at once. Present targets skip them: the hints exist to explain a wait.
func applyHints(checks []WaitCheck, hints []config.WaitHint) {
	var wg sync.WaitGroup
	for i := range checks {
		c := &checks[i]
		if c.Now.State == "present" {
			continue
		}
		vars := hintVars(c.Target.Name)
		for _, h := range hints {
			if ok, _ := path.Match(h.Match, c.Target.Name); !ok {
				continue
			}
			r := HintResult{Note: h.Note, Upstream: make([]UpstreamState, len(h.Upstream)), Checks: make([]HintOutput, len(h.Checks))}
			for _, l := range h.Links {
				r.Links = append(r.Links, vars.Replace(l))
			}
			for j, u := range h.Upstream {
				name := vars.Replace(u)
				r.Upstream[j].Name = name
				wg.Add(1)
				go func() {
					defer wg.Done()
					r.Upstream[j].Presence = CheckPresence(targetFromName(name))
				}()
			}
			for j, hc := range h.Checks {
				r.Checks[j].Label = hc.Label
				argv := make([]string, len(hc.Command))
				for k, a := range hc.Command {
					argv[k] = vars.Replace(a)
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					r.Checks[j].Output = runHintCommand(argv)
				}()
			}
			c.Hints = append(c.Hints, r)
		}
	}
	wg.Wait()
}

// targetFromName tells the kind from the name's shape, so config can list targets as plain names.
func targetFromName(name string) WaitTarget {
	if strings.HasPrefix(name, "gs://") {
		return WaitTarget{Kind: "gcs", Name: name}
	}
	return WaitTarget{Kind: "bq", Name: name}
}

// hintVars fills the placeholders of a hint from the target name. Without a trailing date
// only {name} is filled, so a misconfigured command fails visibly instead of querying the wrong day.
func hintVars(name string) *strings.Replacer {
	pairs := []string{"{name}", name}
	if d := trailingDate.FindString(name); d != "" {
		if t, err := time.Parse("20060102", d); err == nil {
			pairs = append(pairs,
				"{date}", d,
				"{prev_date}", t.AddDate(0, 0, -1).Format("20060102"),
				"{date_iso}", t.Format("2006-01-02"))
		}
	}
	return strings.NewReplacer(pairs...)
}

func runHintCommand(argv []string) string {
	if len(argv) == 0 {
		return "(no command)"
	}
	out, err := cliRun(argv[0], argv[1:]...)
	if err != nil {
		return "(failed: " + strings.Join(strings.Fields(err.Error()), " ") + ")"
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) > hintOutputLines {
		more := len(lines) - hintOutputLines
		lines = append(lines[:hintOutputLines], fmt.Sprintf("… %d more lines", more))
	}
	return strings.Join(lines, "\n")
}

// waitIndent lines the overlay up with the list tables; waitLabelWidth aligns the sub-lines' values.
const (
	waitIndent     = "  "
	waitLabelWidth = 10
)

// Render lays out the checks, wrapping long names to width.
func (w WaitFor) Render(width int) string {
	var sb strings.Builder
	if w.Notice != "" {
		sb.WriteString(w.Notice + "\n")
	}
	sub := waitIndent + strings.Repeat(" ", 5)
	for _, c := range w.Checks {
		kind := map[string]string{"gcs": "GCS", "bq": "BQ"}[c.Target.Kind]
		name := strings.ReplaceAll(wrapText(c.Target.Name, width-len(sub)), "\n", "\n"+sub)
		fmt.Fprintf(&sb, "\n%s%-3s  %s\n", waitIndent, kind, name)
		fmt.Fprintf(&sb, "%s%-*s%s\n", sub, waitLabelWidth, "now", c.Now.describe())
		if c.PrevName != "" {
			label := trailingDate.FindString(c.PrevName)
			fmt.Fprintf(&sb, "%s%-*s%s\n", sub, waitLabelWidth, label, c.Prev.describe())
		}
		for _, h := range c.Hints {
			h.render(&sb, sub, width)
		}
	}
	if !w.CheckedAt.IsZero() {
		fmt.Fprintf(&sb, "\n%sChecked at %s. Times are local.\n", waitIndent, w.CheckedAt.Local().Format("15:04:05"))
	}
	return sb.String()
}

func (h HintResult) render(sb *strings.Builder, sub string, width int) {
	valueIndent := sub + strings.Repeat(" ", waitLabelWidth)
	field := func(label, value string) {
		value = strings.ReplaceAll(value, "\n", "\n"+valueIndent)
		fmt.Fprintf(sb, "%s%-*s%s\n", sub, waitLabelWidth, label, value)
	}
	if h.Note != "" {
		field("note", wrapText(strings.TrimSpace(h.Note), width-len(valueIndent)))
	}
	for _, l := range h.Links {
		field("link", l)
	}
	for _, u := range h.Upstream {
		field("upstream", wrapText(u.Name, width-len(valueIndent)))
		fmt.Fprintf(sb, "%s%s\n", valueIndent, u.Presence.describe())
	}
	for _, c := range h.Checks {
		field("check", c.Label)
		fmt.Fprintf(sb, "%s%s\n", valueIndent, strings.ReplaceAll(c.Output, "\n", "\n"+valueIndent))
	}
}

func (p Presence) describe() string {
	switch p.State {
	case "present":
		s := StateStyle("success").Render("present")
		if !p.CreatedAt.IsZero() {
			s += "  created " + p.CreatedAt.Local().Format("2006-01-02 15:04")
		}
		// Tables refreshed in place keep their creation time; only the modification shows today's load.
		if p.ModifiedAt.Sub(p.CreatedAt) > time.Minute {
			s += " · modified " + p.ModifiedAt.Local().Format("2006-01-02 15:04")
		}
		if p.Rows >= 0 {
			s += fmt.Sprintf(" · %s rows", groupThousands(p.Rows))
		}
		return s
	case "missing":
		return StateStyle("failed").Render("missing")
	}
	return StateStyle("up_for_retry").Render("unknown") + "  " + p.Detail
}

func groupThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
