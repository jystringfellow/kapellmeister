package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/kapellmeister/internal/ensemble"
	"github.com/jystringfellow/kapellmeister/internal/loop"
)

func callsCommandFixture(t *testing.T) ensemble.Standing {
	t.Helper()
	s := playStanding(t)
	writeFile(t, loop.UserConfigPath(loop.Home()), builtInAgentConfig)
	writeFile(t, filepath.Join(loop.Home(), "scores/calls.toml"), "[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=2\nnext={done='approved'}\n")
	for _, part := range []string{"lead", "critic"} {
		writeFile(t, filepath.Join(loop.Home(), "parts", part+".md"), "Instructions")
	}
	writeFile(t, filepath.Join(loop.Home(), "ensembles/score.toml"), "score='calls'\n[sections.strings.chairs.lead]\npart='lead'\nagents=['codex']\n")
	s.Chairs = s.Chairs[:2]
	for i, part := range []string{"lead", "critic"} {
		s.Chairs[i].Part = part
	}
	savePlayStanding(t, s)
	return s
}

func TestPlayCommandRefusesCallsBeforeContactingCAO(t *testing.T) {
	s := callsCommandFixture(t)
	var contacted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacted.Store(true)
		http.Error(w, "unexpected CAO request", http.StatusBadRequest)
	}))
	defer server.Close()
	_, err := capturePlay(t, []string{s.Session, "-cao", server.URL})
	if err == nil || !strings.Contains(err.Error(), "step lead has calls; standing ensembles do not play calls yet") || contacted.Load() {
		t.Fatalf("error = %v, contacted CAO = %v", err, contacted.Load())
	}
}

func TestEnsembleCheckAndAuditionRefuseAnUnseatedCalledPart(t *testing.T) {
	s := callsCommandFixture(t)
	path := filepath.Join(loop.Home(), "ensembles/score.toml")
	if code, out := runCheck(t, "ensemble", "check", "-worktree", s.Worktree, path); code != 1 || !strings.Contains(out, "seats no critic") {
		t.Errorf("ensemble check: code %d, %s", code, out)
	}
	var contacted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacted.Store(true)
		http.Error(w, "unexpected CAO request", http.StatusBadRequest)
	}))
	defer server.Close()
	if code, out := runCheck(t, "audition", "-worktree", s.Worktree, "-ensemble", "score", "-cao", server.URL); code != 1 || !strings.Contains(out, "seats no critic") || contacted.Load() {
		t.Fatalf("audition: code %d, contacted CAO = %v, %s", code, contacted.Load(), out)
	}
}

func TestStatusJSONShowsParallelCalledRequestsAsActiveSteps(t *testing.T) {
	root, state := statusDataFixture(t)
	var score, seating any
	json.Unmarshal([]byte(`{"name":"sample","steps":[{"name":"lead","kind":"produce","part":"leader","calls":["critic"],"turns":3,"next":{"done":"approved"}}]}`), &score)
	json.Unmarshal([]byte(`{"name":"sample","sections":[{"name":"s","chairs":[{"address":"s.lead@sample","name":"lead","part":"leader"},{"address":"s.one@sample","name":"one","part":"critic"},{"address":"s.two@sample","name":"two","part":"critic"}]}]}`), &seating)
	state["score"], state["seating"] = score, seating
	state["playing"] = []any{
		map[string]any{"step": "lead", "part": "critic", "chair_name": "critic-1", "chair": "s.one@sample", "terminal": "first", "round": 1, "started": statusNow},
		map[string]any{"step": "lead", "part": "critic", "chair_name": "critic-2", "chair": "s.two@sample", "terminal": "second", "round": 1, "started": statusNow},
	}
	saveStatusData(t, root, state)
	writeFile(t, filepath.Join(root, "data", "telemetry.jsonl"), "")
	row := statusDataRow(t, root)
	active := row["playing"].([]any)
	if len(active) != 2 {
		t.Fatalf("playing = %v", active)
	}
	for i, terminal := range []string{"first", "second"} {
		step := active[i].(map[string]any)
		chair := dataChairs(t, row)[i+1]
		if step["step"] != "lead" || step["chair"] != chair["address"] || chair["part"] != "critic" || chair["state"] != "playing" || chair["terminal"] != terminal {
			t.Errorf("step = %v, chair = %v", step, chair)
		}
	}
	current := row["current"].([]any)
	if len(current) != 1 {
		t.Fatalf("current = %v", current)
	}
	lead := current[0].(map[string]any)
	chairs := lead["chairs"].([]any)
	if lead["step"] != "lead" || len(chairs) != 2 || chairs[0] != "s.one@sample" || chairs[1] != "s.two@sample" {
		t.Fatalf("current = %v", current)
	}
}

func TestStandingEnsemblesRefuseCalls(t *testing.T) {
	score := loop.Score{Name: "example", Steps: []loop.ScoreStep{{Name: "lead", Calls: []string{"critic"}}}}
	err := refuseStandingCalls(score)
	if err == nil || !strings.Contains(err.Error(), "standing ensembles do not play calls yet") || !strings.Contains(err.Error(), "lead") {
		t.Fatalf("error = %v", err)
	}
	if err := refuseStandingCalls(loop.DefaultScore()); err != nil {
		t.Fatal(err)
	}
}

func TestCalledChairsAreIncludedInPreflightAndTierPolicy(t *testing.T) {
	score := loop.Score{Name: "example", Source: "user", Parts: []loop.Part{{Name: "lead"}, {Name: "critic"}}, Steps: []loop.ScoreStep{{Name: "lead", Part: "lead", Kind: loop.KindProduce, Calls: []string{"critic"}}}}
	chair := loop.Chair{Provider: "codex", Profile: "critic"}
	chairs := loop.Chairs{Parts: map[string][]loop.Chair{"critic": {chair}}}
	got := stepChairs(chairs, score)
	if len(got["part:critic"]) != 1 {
		t.Fatalf("preflight chairs = %+v", got)
	}
	policy, err := loop.DefaultPolicy().ForScore(score)
	if err != nil {
		t.Fatal(err)
	}
	if steps := memberSteps(ensemble.Member{Part: "critic", Chair: chair}, score, &policy); len(steps["part:critic"]) != 1 {
		t.Fatalf("fallback chairs = %+v", steps)
	}
}

func TestCalledPartsDoNotAcquireImplementerWorkColumns(t *testing.T) {
	run := reportPartRun{outline: &loop.ScoreOutline{Rounds: 1, Steps: []loop.StepOutline{{Name: "lead", Kind: "produce", Part: "lead", Calls: []string{"critic"}}}}, partKinds: map[string]map[string]bool{"critic": {"produce": true}}}
	if got := run.workPart("critic"); got != "" {
		t.Fatalf("work part = %q", got)
	}
}

func TestScoreShowJSONIncludesCallsAndTurns(t *testing.T) {
	t.Setenv(loop.HomeEnv, t.TempDir())
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scores"), 0700); err != nil {
		t.Fatal(err)
	}
	score := "[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=2\nnext={done='approved'}\n"
	if err := os.WriteFile(filepath.Join(dir, "scores", "sample.toml"), []byte(score), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "parts"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"lead", "critic"} {
		if err := os.WriteFile(filepath.Join(dir, "parts", part+".md"), []byte("instructions"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(loop.HomeEnv, dir)
	var out, stderr bytes.Buffer
	if err := scoreCommand([]string{"show", "-json", "sample"}, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	var outline loop.ScoreOutline
	if err := json.Unmarshal(out.Bytes(), &outline); err != nil {
		t.Fatal(err)
	}
	if len(outline.Steps) != 1 || outline.Steps[0].Turns != 2 || outline.Steps[0].Parallel != 4 || len(outline.Steps[0].Calls) != 1 {
		t.Fatalf("outline = %+v", outline)
	}
	out.Reset()
	if err := scoreCommand([]string{"show", "sample"}, &out, &stderr); err != nil || !strings.Contains(out.String(), "parallel = 4") {
		t.Fatalf("score = %s: %v", out.String(), err)
	}
}

func TestStatusKeepsRequestsOutOfTheTrailAndRecognizesCalledParts(t *testing.T) {
	root, state := statusDataFixture(t)
	var score, seating any
	json.Unmarshal([]byte(`{"name":"sample","steps":[{"name":"lead","kind":"produce","part":"leader","calls":["critic"],"turns":3,"next":{"done":"approved"}}]}`), &score)
	json.Unmarshal([]byte(`{"name":"sample","sections":[{"name":"a","chairs":[{"address":"a.lead@sample","name":"lead","part":"leader"},{"address":"a.critic@sample","name":"critic","part":"critic"}]}]}`), &seating)
	state["score"], state["seating"] = score, seating
	state["playing"] = []any{map[string]any{"step": "lead", "part": "leader", "chair": "a.lead@sample", "round": 1, "started": statusNow}}
	saveStatusData(t, root, state)
	writeFile(t, filepath.Join(root, "data", "telemetry.jsonl"), `{"step":"lead","round":1,"part":"critic","requested_by":"lead","request":1,"chair":{"address":"a.critic@sample"}}`+"\n")
	row := statusDataRow(t, root)
	trail := row["trail"].([]any)
	if len(trail) != 0 {
		t.Fatalf("trail = %v", trail)
	}
	chairs := dataChairs(t, row)
	if chairs[1]["state"] != "waiting" {
		t.Fatalf("called chair = %v", chairs[1])
	}
}

func TestReportSeparatesLeadAndCalledPartUsage(t *testing.T) {
	root := recordRoot(t)
	lead := partStep("lead", "alpha", "", 1)
	lead["part"] = "leader"
	lead["turn"] = 1
	request := partStep("lead", "beta", "", 1)
	request["part"] = "critic"
	request["turn"] = 1
	request["requested_by"] = "lead"
	request["request"] = 1
	dir := partsFixture(t, root, "one", "approved", 1, lead, request)
	outline := loop.ScoreOutline{Rounds: 1, Steps: []loop.StepOutline{{Name: "lead", Part: "leader", Kind: "produce", Calls: []string{"critic"}}}}
	data, _ := json.Marshal(map[string]any{"score": outline})
	writeFile(t, filepath.Join(dir, "current.json"), string(data))
	rows := partRows(t, root)
	if len(rows) != 2 {
		t.Fatalf("rows = %v", rows)
	}
	leader := partRow(t, rows, "leader", "alpha")
	critic := partRow(t, rows, "critic", "beta")
	requireNumbers(t, leader["usage"].(map[string]any), map[string]int{"input_tokens": 100})
	requireNumbers(t, critic["usage"].(map[string]any), map[string]int{"input_tokens": 100})
	if _, ok := critic["work"]; ok {
		t.Fatalf("critic work = %v", critic)
	}
}

type callsRecordWriter struct {
	mu      sync.Mutex
	lines   bytes.Buffer
	blocked chan struct{}
	once    sync.Once
}

func (w *callsRecordWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.lines.Write(p)
	var rec loop.Record
	if json.Unmarshal(p, &rec) == nil && rec.Step == "blocked" {
		w.once.Do(func() { close(w.blocked) })
	}
	return n, err
}

type callsBlockedWatcher struct{ active *atomic.Bool }

func (w callsBlockedWatcher) Terminals(context.Context) ([]loop.WatchedTerminal, error) {
	if w.active.Load() {
		return []loop.WatchedTerminal{{ID: "stuck", Description: "km r1 · critic-1", Status: "waiting_user_answer"}}, nil
	}
	return nil, nil
}
func (w callsBlockedWatcher) Output(context.Context, string) (string, error) { return "", nil }

type callsBlockedStepper struct {
	active  *atomic.Bool
	blocked <-chan struct{}
}

func (s callsBlockedStepper) Release(context.Context, string) error { return nil }
func (s callsBlockedStepper) Run(ctx context.Context, step loop.Step) (loop.StepResult, error) {
	text := "review"
	if step.Request > 0 && step.Turn == 2 {
		s.active.Store(true)
		select {
		case <-s.blocked:
		case <-ctx.Done():
			return loop.StepResult{}, ctx.Err()
		}
		s.active.Store(false)
	}
	if step.Request == 0 {
		if step.Turn < 3 {
			text = "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```"
		} else {
			text = "```km-requests\n[]\n```"
		}
	}
	err := os.WriteFile(filepath.Join(step.Dir, step.ReplyPath), []byte(text), 0600)
	return loop.StepResult{TerminalID: fmt.Sprintf("t-%d-%d", step.Turn, step.Request), Status: "completed"}, err
}
func TestStatusPutsABlockedRequestOnTheDispatchedCalledChair(t *testing.T) {
	worktree := t.TempDir()
	gitIn(t, worktree, "init", "-q")
	gitIn(t, worktree, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "--allow-empty", "-qm", "initial")
	score := loop.Score{Name: "sample", Parts: []loop.Part{{Name: "leader", Memory: loop.MemoryFresh}, {Name: "critic", Memory: loop.MemoryFresh}}, Steps: []loop.ScoreStep{{Name: "lead", Kind: loop.KindProduce, Part: "leader", Writes: "reply", Calls: []string{"critic"}, Turns: 3, Exits: []loop.Exit{{Name: "done", To: loop.Approved}}}}}
	chairs := loop.Chairs{Parts: map[string][]loop.Chair{"leader": {{Provider: "p", Profile: "lead", Address: "s.lead@sample"}}, "critic": {{Provider: "p", Profile: "critic", Address: "s.one@sample"}, {Provider: "p", Profile: "critic", Address: "s.two@sample"}}}}
	records := &callsRecordWriter{blocked: make(chan struct{})}
	var active atomic.Bool
	e := loop.Engine{Score: score, Config: loop.Config{RunID: "r1", Task: "test", Worktree: worktree, Chairs: chairs, MaxRounds: 1, BlockerPoll: time.Millisecond, ReplyGrace: time.Millisecond}, Records: records, Stepper: callsBlockedStepper{&active, records.blocked}, Watcher: callsBlockedWatcher{&active}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := e.Run(ctx)
	if err != nil || result.Outcome != loop.Approved {
		t.Fatalf("result %+v error %v", result, err)
	}
	root, state := statusDataFixture(t)
	var seating any
	json.Unmarshal([]byte(`{"name":"sample","sections":[{"name":"s","chairs":[{"address":"s.lead@sample","name":"lead","part":"leader"},{"address":"s.one@sample","name":"one","part":"critic"},{"address":"s.two@sample","name":"two","part":"critic"}]}]}`), &seating)
	state["score"], state["seating"], state["playing"] = score.Outline(false, false), seating, []any{}
	saveStatusData(t, root, state)
	var through strings.Builder
	var events []loop.Record
	for _, line := range strings.Split(strings.TrimSpace(records.lines.String()), "\n") {
		var rec loop.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Step == "blocked" || rec.Step == "unblocked" {
			events = append(events, rec)
		}
		through.WriteString(line + "\n")
		if rec.Step == "blocked" {
			break
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(records.lines.String()), "\n") {
		var rec loop.Record
		json.Unmarshal([]byte(line), &rec)
		if rec.Step == "unblocked" {
			events = append(events, rec)
		}
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v", events)
	}
	for _, rec := range events {
		if rec.Part != "critic" || rec.Chair == nil || rec.Chair.Address != "s.two@sample" || rec.ChairName != "critic-1" || rec.BlockedStep != "lead" {
			t.Fatalf("record = %+v", rec)
		}
	}
	path := filepath.Join(root, "data", "telemetry.jsonl")
	for _, cleared := range []bool{false, true} {
		telemetry := through.String()
		if cleared {
			telemetry = records.lines.String()
		}
		writeFile(t, path, telemetry)
		got := dataChairs(t, statusDataRow(t, root))
		for i, chair := range got {
			want := float64(0)
			if i == 2 && !cleared {
				want = 1
				if chair["terminal"] != "stuck" {
					t.Fatalf("chair = %v", chair)
				}
			}
			if chair["needs_input"].(map[string]any)["count"] != want {
				t.Fatalf("chairs = %v", got)
			}
		}
	}
}

type callsViolatingStepper struct{ requests int }

func (s *callsViolatingStepper) Release(context.Context, string) error { return nil }
func (s *callsViolatingStepper) Run(_ context.Context, step loop.Step) (loop.StepResult, error) {
	text := "```km-requests\n[]\n```"
	if step.Request > 0 {
		s.requests++
		if err := os.WriteFile(filepath.Join(step.Dir, "stray"), []byte("change"), 0600); err != nil {
			return loop.StepResult{}, err
		}
		text = "review"
	} else if step.Turn == 1 {
		text = "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```"
	}
	err := os.WriteFile(filepath.Join(step.Dir, step.ReplyPath), []byte(text), 0600)
	return loop.StepResult{TerminalID: "terminal", Status: "completed"}, err
}

func TestReportCountsARequestThatChangesTheWorktreeOnce(t *testing.T) {
	worktree := t.TempDir()
	gitIn(t, worktree, "init", "-q")
	gitIn(t, worktree, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "--allow-empty", "-qm", "initial")
	score := loop.Score{Name: "sample", Parts: []loop.Part{{Name: "leader", Memory: loop.MemoryFresh}, {Name: "critic", Memory: loop.MemoryFresh}}, Steps: []loop.ScoreStep{{Name: "lead", Kind: loop.KindProduce, Part: "leader", Writes: "reply", Calls: []string{"critic"}, Turns: 2, Exits: []loop.Exit{{Name: "done", To: loop.Approved}}}}}
	chairs := loop.Chairs{Parts: map[string][]loop.Chair{"leader": {{Provider: "p", Profile: "lead", Model: "alpha", Address: "s.lead@sample"}}, "critic": {{Provider: "p", Profile: "critic", Model: "beta", Address: "s.critic@sample"}}}}
	var records bytes.Buffer
	stepper := &callsViolatingStepper{}
	engine := loop.Engine{Score: score, Config: loop.Config{RunID: "r1", Task: "test", Worktree: worktree, Chairs: chairs, MaxRounds: 1, ReplyGrace: time.Millisecond}, Records: &records, Stepper: stepper}
	result, err := engine.Run(context.Background())
	if err != nil || result.Outcome != loop.Approved || stepper.requests != 1 {
		t.Fatalf("result %+v requests %d error %v", result, stepper.requests, err)
	}
	var restore loop.Record
	for _, line := range strings.Split(strings.TrimSpace(records.String()), "\n") {
		var rec loop.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Step == "restore" {
			restore = rec
		}
	}
	if !restore.TreeChanged || !restore.Restored || restore.Error != "worktree modified" || restore.ChairName != "critic-1" || restore.Chair == nil || restore.Chair.Address != "s.critic@sample" || restore.Request != 1 || restore.Turn != 1 {
		t.Fatalf("restore = %+v", restore)
	}
	root := recordRoot(t)
	dir := partsFixture(t, root, "one", "approved", 1)
	writeFile(t, filepath.Join(dir, "telemetry.jsonl"), records.String())
	data, err := json.Marshal(map[string]any{"score": score.Outline(false, false)})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "current.json"), string(data))
	parts := partsDocument(t, root)
	critic := partRow(t, parts["rows"].([]any), "critic", "beta")
	requireNumbers(t, critic, map[string]int{"runs": 1, "steps": stepper.requests, "step_errors": 0})
	requireNumbers(t, critic["usage"].(map[string]any), map[string]int{"unknown_steps": stepper.requests})
	if parts["unattributed_steps"] != float64(0) {
		t.Fatalf("parts = %v", parts)
	}
	if err := os.Remove(filepath.Join(dir, "current.json")); err != nil {
		t.Fatal(err)
	}
	parts = partsDocument(t, root)
	critic = partRow(t, parts["rows"].([]any), "critic", "beta")
	requireNumbers(t, critic, map[string]int{"runs": 1, "steps": stepper.requests, "step_errors": 0})
	requireNumbers(t, critic["usage"].(map[string]any), map[string]int{"unknown_steps": stepper.requests})
	if parts["unattributed_steps"] != float64(0) {
		t.Fatalf("parts without score = %v", parts)
	}
}

func TestScoreShowAndEnsembleCheckDisplayCommittingLead(t *testing.T) {
	s := callsCommandFixture(t)
	path := filepath.Join(loop.Home(), "scores/calls.toml")
	writeFile(t, path, "[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=2\ncommits=true\nnext={done='approved'}\n")
	ensemblePath := filepath.Join(loop.Home(), "ensembles/score.toml")
	writeFile(t, ensemblePath, "score='calls'\n[sections.strings.chairs.lead]\npart='lead'\nagents=['codex']\n[sections.strings.chairs.critic]\npart='critic'\nagents=['codex']\n")
	for _, args := range [][]string{{"show", "calls"}, {"show", "-json", "calls"}} {
		var out, diag bytes.Buffer
		if err := scoreCommand(args, &out, &diag); err != nil || !strings.Contains(out.String(), "commits") {
			t.Fatalf("show %v: %s %v", args, out.String(), err)
		}
	}
	for _, args := range [][]string{{"ensemble", "check", "-worktree", s.Worktree, ensemblePath}, {"ensemble", "check", "-json", "-worktree", s.Worktree, ensemblePath}} {
		code, out := runCheck(t, args...)
		if code != 0 || !strings.Contains(out, "the lead of step lead may commit") || !strings.Contains(out, "km pushes nothing") {
			t.Fatalf("check %v: %d %s", args, code, out)
		}
	}
}

func TestCommitNoticesAppearInRehearseAuditionAndRunOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			s := callsCommandFixture(t)
			key := ""
			if enabled {
				key = "commits=true\n"
			}
			writeFile(t, filepath.Join(loop.Home(), "scores/calls.toml"), "[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=2\n"+key+"next={done='approved'}\n")
			writeFile(t, filepath.Join(loop.Home(), "ensembles/score.toml"), "score='calls'\n[sections.strings.chairs.lead]\npart='lead'\nagents=['codex']\n[sections.strings.chairs.critic]\npart='critic'\nagents=['codex']\n")
			notice := "the lead of step lead may commit; the run leaves those commits on the worktree's HEAD; km pushes nothing"
			for name, invoke := range map[string]func() error{
				"rehearse": func() error {
					return rehearseCommand([]string{"-worktree", s.Worktree, "-ensemble", "score", "-task", "probe", "-cao", unreachableCAO})
				},
				"audition": func() error {
					return auditionCommand([]string{"-worktree", s.Worktree, "-ensemble", "score", "-cao", unreachableCAO})
				},
				"run": func() error {
					return runCommand([]string{"-worktree", s.Worktree, "-ensemble", "score", "-task", "probe", "-cao", unreachableCAO})
				},
			} {
				out, err := captureStdout(t, invoke)
				if err == nil || !strings.Contains(err.Error(), "connect") {
					t.Fatalf("%s did not reach CAO: output %s error %v", name, out, err)
				}
				if strings.Contains(out, notice) != enabled {
					t.Errorf("%s enabled %v output %s", name, enabled, out)
				}
			}
		})
	}
}
