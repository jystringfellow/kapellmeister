package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/kapellmeister/internal/cao"
	"github.com/jystringfellow/kapellmeister/internal/ensemble"
	"github.com/jystringfellow/kapellmeister/internal/loop"
)

func TestAMidRunCandidateSkipsABlockedProviderAndReusesAPassedCandidate(t *testing.T) {
	f := &fallbackCAO{}
	path, args := fallbackFixture(t, f, false)
	raw, _ := os.ReadFile(path)
	data := string(raw)
	writeFile(t, path, strings.ReplaceAll(data, "['a', 'b']", "['a', 'missing', 'same', 'b']"))
	s, err := loop.LoadSettings(loop.Home(), args[3])
	if err != nil {
		t.Fatal(err)
	}
	s.Score.Score = loop.DefaultScore()
	spec, _, err := ensemble.Find("thorough", loop.Home(), args[3], s.Defined)
	if err != nil {
		t.Fatal(err)
	}
	members, err := spec.Bind(s.Defined, s.Agents)
	if err != nil {
		t.Fatal(err)
	}
	chairs, err := ensemble.ChairsFor(s.Score.Score, members)
	if err != nil {
		t.Fatal(err)
	}
	client := cao.NewClient(args[5])
	_ = client
	r := &runSeatFallback{}
	policy := s.Policy
	members, changes, _, err := preflightSeats(context.Background(), client, args[3], s, spec, members, chairs, &policy, nil, r)
	if err != nil {
		t.Fatal(err)
	}
	r.configure(client, args[3], s, spec, members, changes, &policy, nil)
	hooks := r.hooks("podium")
	if hooks == nil {
		t.Fatal("mid-run fallback was not wired")
	}
	var chair loop.Chair
	for _, m := range members {
		if m.Name == "lead" {
			chair = m.Chair
			chair.Address = m.Address(spec.Name)
		}
	}
	next, err := hooks.Next(context.Background(), &loop.ProviderStop{Chair: chair, Text: "Usage limit reached"}, loop.FallbackPoint{Step: "review", Round: 2})
	if err != nil {
		t.Fatal(err)
	}
	if next.Provider != "pb" || next.Address != chair.Address {
		t.Fatalf("next=%+v", next)
	}
	if f.checked["pb"] != 1 {
		t.Fatalf("passed candidate checked again: %v", f.checked)
	}
	if len(r.changes) != 1 || len(r.changes[0].Tried) != 2 {
		t.Fatalf("changes=%+v", r.changes)
	}
}

func TestARunFallsBackMidRunAndReportsItEverywhere(t *testing.T) {
	f := &fallbackCAO{stopProvider: "pa", pane: "Usage limit reached"}
	_, args := fallbackFixture(t, f, false)
	observed := false
	f.fake.afterReply = func(_ string, name string) {
		if !strings.HasPrefix(name, "gate") || observed {
			return
		}
		observed = true
		current := fallbackRecord(t, onlyRunRecord(t), "current.json")
		if len(current["seats_changed"].([]any)) != 2 {
			t.Error(current)
		}
		var out bytes.Buffer
		if err := statusCommand([]string{"-json"}, &out, io.Discard); err != nil {
			t.Error(err)
		}
		if !strings.Contains(out.String(), `"mid_run"`) {
			t.Error(out.String())
		}
	}
	out, err := captureStdout(t, func() error { return runCommand(args) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !observed {
		t.Fatal("no live state observation")
	}
	for _, want := range []string{"seats changed", "a (pa) stopped serving at review round 1", "b (pb) takes the seat", "the ensemble played with 1 provider instead of 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q: %s", want, out)
		}
	}
	dir := onlyRunRecord(t)
	id := filepath.Base(dir)
	result := fallbackRecord(t, dir, "result.json")
	changes := result["seats_changed"].([]any)
	if len(changes) != 2 {
		t.Fatal(changes)
	}
	for _, raw := range changes {
		c := raw.(map[string]any)
		if c["mid_run"] == nil || c["blocked_provider"] != "pa" || c["seated_provider"] != "pb" {
			t.Fatal(c)
		}
	}
	for _, jsonMode := range []bool{false, true} {
		var report, wait bytes.Buffer
		reportArgs := []string{}
		waitArgs := []string{id}
		if jsonMode {
			reportArgs = []string{"-json"}
			waitArgs = []string{"-json", id}
		}
		if err := reportCommand(reportArgs, &report, io.Discard); err != nil {
			t.Fatal(err)
		}
		if err := waitCommand(waitArgs, &wait, io.Discard); err != nil {
			t.Fatal(err)
		}
		want := "stopped serving at review round 1"
		if jsonMode {
			want = `"mid_run"`
		}
		if !strings.Contains(report.String(), want) || !strings.Contains(wait.String(), want) {
			t.Fatalf("report=%s wait=%s", report.String(), wait.String())
		}
	}
	data, _ := os.ReadFile(filepath.Join(dir, "telemetry.jsonl"))
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var rec loop.Record
		_ = json.Unmarshal([]byte(line), &rec)
		if rec.Step == "fallback" && (!strings.Contains(rec.Detail, "round 1") || !strings.Contains(rec.Detail, "(pa)") || !strings.Contains(rec.Detail, "(pb)")) {
			t.Fatalf("incomplete fallback record: %+v", rec)
		}
	}
	if f.checked["pb"] != 1 {
		t.Fatalf("preflight was repeated: %v", f.checked)
	}
}
func TestSeatFallbackFalseByConfigOrFlagStopsMidRunFallback(t *testing.T) {
	for _, mode := range []string{"config", "flag"} {
		t.Run(mode, func(t *testing.T) {
			f := &fallbackCAO{stopProvider: "pa", pane: "Usage limit reached"}
			_, args := fallbackFixture(t, f, false)
			if mode == "flag" {
				args = append(args, "-seat-fallback=false")
			} else {
				p := filepath.Join(args[3], loop.ConfigFile)
				data, _ := os.ReadFile(p)
				writeFile(t, p, strings.Replace(string(data), "[run]", "[run]\nseat_fallback = false", 1))
			}
			out, err := captureStdout(t, func() error { return runCommand(args) })
			if err == nil || !strings.Contains(out, "seat_fallback is off") || strings.Contains(out, "takes the seat") {
				t.Fatalf("err=%v output=%s", err, out)
			}
		})
	}
}
func TestAMidRunExhaustedListNamesEveryAgentAndProviderTried(t *testing.T) {
	f := &fallbackCAO{stopProvider: "pa", pane: "Usage limit reached"}
	path, args := fallbackFixture(t, f, false)
	data, _ := os.ReadFile(path)
	writeFile(t, path, strings.ReplaceAll(string(data), "['a', 'b']", "['a', 'missing', 'same']"))
	out, err := captureStdout(t, func() error { return runCommand(args) })
	if err == nil {
		t.Fatal(out)
	}
	for _, want := range []string{"no listed agent can take the seat", "a (pa)", "missing (pc)", "not in [agents] available", "same (pa)", "provider pa was BLOCKED in this run"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s: %s", want, out)
		}
	}
}
func TestAMidRunSeatFailureIsReportedWithACleanBootError(t *testing.T) {
	f := &fallbackCAO{stopProvider: "pa", stopBoot: true}
	_, args := fallbackFixture(t, f, false)
	out, err := captureStdout(t, func() error { return runCommand(args) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "a (pa) could not be seated at review round 1 (boot error:") || strings.Contains(out, "\u202e") || strings.Contains(out, "\x1b") {
		t.Fatal(out)
	}
}

func TestAMidRunReplacementKeepsTheChairsConstraintsWithAResolvedProfile(t *testing.T) {
	f := &fallbackCAO{}
	path, args := fallbackFixture(t, f, false)
	data, _ := os.ReadFile(path)
	writeFile(t, path, strings.Replace(string(data), "[sections.review.chairs.lead]\n", "[sections.review.chairs.lead]\ntier = 'small'\nfocus = 'inspect locks'\ntimeout = '1m'\n", 1))
	user := loop.UserConfigPath(loop.Home())
	data, _ = os.ReadFile(user)
	writeFile(t, user, string(data)+"\n[tiers.pa]\nsmall = { model = 'small' }\n[tiers.pb]\nsmall = { model = 'small' }\n")
	s, err := loop.LoadSettings(loop.Home(), args[3])
	if err != nil {
		t.Fatal(err)
	}
	s.Score.Score = loop.DefaultScore()
	s.PreflightTimeout = 0
	spec, _, err := ensemble.Find("thorough", loop.Home(), args[3], s.Defined)
	if err != nil {
		t.Fatal(err)
	}
	members, err := spec.Bind(s.Defined, s.Agents)
	if err != nil {
		t.Fatal(err)
	}
	var chair loop.Chair
	for _, m := range members {
		if m.Name == "lead" {
			chair = m.Chair
			chair.Address = m.Address(spec.Name)
		}
	}
	policy := s.Policy
	r := &runSeatFallback{}
	r.configure(cao.NewClient(args[5]), args[3], s, spec, members, nil, &policy, io.Discard)
	chair.Profile += "-tier-effort"
	next, err := r.hooks("podium").Next(context.Background(), &loop.ProviderStop{Chair: chair, Text: "Usage limit reached"}, loop.FallbackPoint{Step: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if next.Provider != "pb" || next.Tier != chair.Tier || next.Timeout != chair.Timeout || next.Focus != chair.Focus {
		t.Fatalf("before=%+v after=%+v", chair, next)
	}
}

type fallbackCostMeter struct{}

func (fallbackCostMeter) Open(_ context.Context, s loop.Step) (func() loop.Usage, error) {
	return func() loop.Usage {
		model := "alpha"
		if s.Chair.Provider == "pb" {
			model = "beta"
		}
		tokens := loop.Tokens{InputTokens: 1000000}
		return loop.Usage{Known: true, Tokens: &tokens, Models: map[string]loop.Tokens{model: tokens}}
	}, nil
}
func TestMidRunUsageAndCostStayWithTheProviderThatPlayedEachAttempt(t *testing.T) {
	f := &fallbackCAO{stopProvider: "pa", pane: "Usage limit reached"}
	_, args := fallbackFixture(t, f, false)
	user := loop.UserConfigPath(loop.Home())
	data, _ := os.ReadFile(user)
	writeFile(t, user, string(data)+"\n[report.prices.alpha]\ninput=1\noutput=0\n[report.prices.beta]\ninput=3\noutput=0\n")
	s, err := loop.LoadSettings(loop.Home(), args[3])
	if err != nil {
		t.Fatal(err)
	}
	s.Score.Score = loop.DefaultScore()
	s.PreflightTimeout = 0
	spec, _, err := ensemble.Find("thorough", loop.Home(), args[3], s.Defined)
	if err != nil {
		t.Fatal(err)
	}
	members, err := spec.Bind(s.Defined, s.Agents)
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range members {
		members[i].Chair.Address = m.Address(spec.Name)
	}
	chairs, err := ensemble.ChairsFor(s.Score.Score, members)
	if err != nil {
		t.Fatal(err)
	}
	policy := s.Policy
	client := cao.NewClient(args[5])
	fallback := &runSeatFallback{}
	fallback.configure(client, args[3], s, spec, members, nil, &policy, io.Discard)
	dir := filepath.Join(loop.StateDir(), "runs", "fallback-cost")
	sum, err := runEnsemble(context.Background(), ensembleRun{RunID: "fallback-cost", StateDir: dir, Ensemble: spec.Name, Score: s.Score.Score, Members: members, Agents: s.Defined, SeatFallback: fallback, Meter: fallbackCostMeter{}, Config: loop.Config{RunID: "fallback-cost", Worktree: args[3], Chairs: chairs, MaxRounds: 1, ReplyGrace: time.Millisecond, StepTimeout: time.Second, SkipBaseline: true}, Stepper: loop.CAOStepper{Client: client, Session: "podium"}, Watcher: loop.CAOWatcher{Client: client, Session: "podium"}, Progress: io.Discard})
	if err != nil || sum.Outcome != loop.Approved {
		t.Fatalf("sum=%+v err=%v", sum, err)
	}
	found := map[string]int{}
	for _, raw := range partRows(t) {
		row := raw.(map[string]any)
		provider := row["provider"].(string)
		found[provider]++
		price := float64(1)
		if provider == "pb" {
			price = 3
		}
		steps := row["steps"].(float64)
		requireReportCost(t, row, steps*price, true)
		usage := row["usage"].(map[string]any)
		if usage["input_tokens"] != steps*1000000 {
			t.Fatal(row)
		}
	}
	if found["pa"] == 0 || found["pb"] == 0 {
		t.Fatalf("missing a provider: %v", found)
	}
}
func TestAMidRunBlockedCandidateIsTornDownBeforeTryingThePassedCandidate(t *testing.T) {
	f := &fallbackCAO{stopProvider: "pa", pane: "Usage limit reached", blocked: map[string]bool{"pc": true}}
	path, args := fallbackFixture(t, f, false)
	user := loop.UserConfigPath(loop.Home())
	data, _ := os.ReadFile(user)
	text := strings.Replace(string(data), "['a', 'b', 'same']", "['a', 'b', 'same', 'c']", 1) + "c = 'pc:blocked'\n"
	writeFile(t, user, text)
	data, _ = os.ReadFile(path)
	writeFile(t, path, strings.ReplaceAll(string(data), "['a', 'b']", "['a', 'c', 'b']"))
	out, err := captureStdout(t, func() error { return runCommand(args) })
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if f.checked["pc"] != 2 || f.checked["pb"] != 1 {
		t.Fatal(f.checked)
	}
	for id, p := range f.sessions {
		if p == "pc" && !slices.Contains(f.deleted, id) {
			t.Fatalf("blocked candidate leaked: %s", id)
		}
	}
	result := fallbackRecord(t, onlyRunRecord(t), "result.json")
	first := result["seats_changed"].([]any)[0].(map[string]any)
	if !strings.Contains(fmt.Sprint(first["tried"]), "c (pc)") {
		t.Fatal(first)
	}
}

func TestPlayDoesNotFallBackWhenAProviderStopsServing(t *testing.T) {
	s := playStanding(t)
	f := &fallbackCAO{stopProvider: "codex", pane: "Usage limit reached"}
	srv := f.serve(t)
	out, err := capturePlay(t, []string{s.Session, "-cao", srv.URL})
	if err == nil || strings.Contains(out, "takes the seat") || strings.Contains(out, "seat_fallback") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	if len(f.launches) != 0 {
		t.Fatalf("play booted fallback sessions: %+v", f.launches)
	}
}

func TestTuneDoesNotFallBackWhenAProviderStopsServing(t *testing.T) {
	root := tuneFixture(t)
	f := &tuneCAO{mode: "blocked", output: "Usage limit reached"}
	srv := f.serve(t)
	code, out := tuneCall(t, "verify", "-worktree", root, "-cao", srv.URL)
	if code != 1 || strings.Contains(out, "takes the seat") || strings.Contains(out, "seat_fallback") || len(f.seated) != 1 {
		t.Fatalf("code=%d seated=%v out=%s", code, f.seated, out)
	}
}
func TestANativeChairFallsBackMidRun(t *testing.T) {
	fakeProfileInstall(t)
	profiles := permissionCAO(t, map[string]cao.ProfilePermissions{"km-claude": {}, "km-codex": {}}, nil)
	f := &fallbackCAO{profileURL: profiles.URL, stopProvider: "claude_code", pane: "Usage limit reached"}
	path, args := fallbackFixture(t, f, false)
	data, _ := os.ReadFile(path)
	writeFile(t, path, strings.Replace(string(data), "agents = ['b']", "agents = ['claude', 'codex']\nnative_agent = 'demo'", 1))
	writeFile(t, filepath.Join(loop.Home(), "config.toml"), "[agents]\navailable = ['a', 'b', 'same', 'claude', 'codex']\n[agents.define]\na = 'pa:a'\nb = 'pb:b'\nsame = 'pa:other'\n")
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	writeFile(t, filepath.Join(home, "agents", "demo.md"), "---\nname: demo\n---\n")
	out, err := captureStdout(t, func() error { return runCommand(args) })
	if err != nil || !strings.Contains(out, "native definition no longer applies") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	found := false
	for _, launch := range f.launches {
		if launch.Provider == "codex" {
			found = true
			if strings.Contains(launch.Profile, "native") {
				t.Fatalf("native profile for codex: %+v", launch)
			}
		}
	}
	if !found {
		t.Fatal("replacement was not launched")
	}
	assertNativeDropOutputs(t, out)
	telemetry, err := os.ReadFile(filepath.Join(onlyRunRecord(t), "telemetry.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	ordinary := false
	for _, line := range strings.Split(string(telemetry), "\n") {
		var rec loop.Record
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Chair != nil && rec.Chair.Provider == "codex" {
			ordinary = true
			if rec.Chair.NativeAgent != "" || rec.Chair.Manifest != nil || strings.Contains(rec.Chair.Profile, "native") {
				t.Fatalf("replacement record=%+v", rec)
			}
		}
	}
	if !ordinary {
		t.Fatal("no codex telemetry")
	}
	result := fallbackRecord(t, onlyRunRecord(t), "result.json")
	changed, _ := result["native_files_changed"].([]any)
	if len(result["native_chairs"].([]any)) != 1 || len(changed) != 0 {
		t.Fatalf("native record=%v", result)
	}
}

func assertNativeDropOutputs(t *testing.T, out string) {
	t.Helper()
	lines := strings.Split(out, "\n")
	found := false
	for i, line := range lines {
		if strings.HasPrefix(line, "WARNING:") && strings.Contains(line, "native agent demo's") {
			if i == 0 || !strings.Contains(lines[i-1], "takes the seat") || strings.Contains(lines[i-1], "(native agent demo)") {
				t.Fatalf("seat warning not adjacent: %s", out)
			}
			found = true
		}
	}
	if !found || !strings.Contains(out, "seats changed") || strings.Count(out, "native agent demo's tools") < 2 {
		t.Fatalf("missing warnings: %s", out)
	}
	id := filepath.Base(onlyRunRecord(t))
	for _, jsonMode := range []bool{false, true} {
		var report, wait bytes.Buffer
		ra, wa := []string{}, []string{id}
		if jsonMode {
			ra = []string{"-json"}
			wa = []string{"-json", id}
		}
		if err := reportCommand(ra, &report, io.Discard); err != nil {
			t.Fatal(err)
		}
		if err := waitCommand(wa, &wait, io.Discard); err != nil {
			t.Fatal(err)
		}
		want := "native agent demo's tools"
		if jsonMode {
			want = `"native_dropped":true`
		}
		if !strings.Contains(report.String(), want) || !strings.Contains(wait.String(), want) {
			t.Fatalf("report=%s wait=%s", report.String(), wait.String())
		}
	}
}

func testMidRunTier(t *testing.T, agents, want string) {
	t.Helper()
	path, args := fallbackFixture(t, &fallbackCAO{}, false)
	data, _ := os.ReadFile(path)
	writeFile(t, path, strings.Replace(string(data), "['a', 'b']", agents, 1))
	user := loop.UserConfigPath(loop.Home())
	data, _ = os.ReadFile(user)
	writeFile(t, user, string(data)+"\n[tiers.pa]\nlarge = { model = 'large' }\n[tiers.pb]\nsmall = { model = 'small' }\nmedium = { model = 'medium' }\n")
	s, err := loop.LoadSettings(loop.Home(), args[3])
	if err != nil {
		t.Fatal(err)
	}
	s.Score.Score = loop.DefaultScore()
	s.PreflightTimeout = 0
	spec, _, err := ensemble.Find("thorough", loop.Home(), args[3], s.Defined)
	if err != nil {
		t.Fatal(err)
	}
	members, err := spec.Bind(s.Defined, s.Agents)
	if err != nil {
		t.Fatal(err)
	}
	var chair loop.Chair
	for _, m := range members {
		if m.Name == "lead" {
			chair = m.Chair
			chair.Address = m.Address(spec.Name)
		}
	}
	r := &runSeatFallback{}
	policy := s.Policy
	r.configure(cao.NewClient(args[5]), args[3], s, spec, members, nil, &policy, io.Discard)
	next, err := r.hooks("podium").Next(context.Background(), &loop.ProviderStop{Chair: chair, Text: "limit"}, loop.FallbackPoint{Step: "review"})
	if err != nil || next.Tier != want {
		t.Fatalf("next=%+v err=%v want tier %q", next, err, want)
	}
}
func TestAMidRunReplacementKeepsItsOwnAgentTierPin(t *testing.T) {
	testMidRunTier(t, "['a', 'b@small']", "small")
}
func TestAMidRunReplacementIsNotGivenThePreviousAgentsTierPin(t *testing.T) {
	testMidRunTier(t, "['a@large', 'b']", "")
}

func TestCurrentAndWatchedDoNotWaitForACandidatesPreflight(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	f := &fallbackCAO{beforeSeat: func(l cao.Launch) {
		if l.Provider == "pb" {
			close(entered)
			<-release
		}
	}}
	_, args := fallbackFixture(t, f, false)
	s, err := loop.LoadSettings(loop.Home(), args[3])
	if err != nil {
		t.Fatal(err)
	}
	s.Score.Score = loop.DefaultScore()
	spec, _, err := ensemble.Find("thorough", loop.Home(), args[3], s.Defined)
	if err != nil {
		t.Fatal(err)
	}
	members, err := spec.Bind(s.Defined, s.Agents)
	if err != nil {
		t.Fatal(err)
	}
	var chair loop.Chair
	for _, m := range members {
		if m.Name == "lead" {
			chair = m.Chair
			chair.Address = m.Address(spec.Name)
		}
	}
	r := &runSeatFallback{}
	policy := s.Policy
	r.configure(cao.NewClient(args[5]), args[3], s, spec, members, nil, &policy, io.Discard)
	hooks := r.hooks("podium")
	done := make(chan loop.Chair, 1)
	go func() {
		next, _ := hooks.Next(context.Background(), &loop.ProviderStop{Chair: chair, Text: "limit"}, loop.FallbackPoint{Step: "review"})
		done <- next
	}()
	released := false
	defer func() {
		if !released {
			close(release)
			<-done
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("preflight did not start")
	}
	observed := make(chan loop.Chair, 1)
	go func() { c := hooks.Current(chair); hooks.Watched(chair.Address); observed <- c }()
	select {
	case c := <-observed:
		if c.Provider != "pa" {
			t.Fatalf("current=%+v", c)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("state reads blocked during preflight")
	}
	close(release)
	released = true
	next := <-done
	if next.Provider != "pb" || hooks.Current(chair).Provider != "pb" {
		t.Fatalf("next=%+v current=%+v", next, hooks.Current(chair))
	}
}

func TestANativeChairWithOnlyLaterClaudeAgentsStaysUnwatchedMidRun(t *testing.T) {
	fakeProfileInstall(t)
	profiles := permissionCAO(t, map[string]cao.ProfilePermissions{"km-claude": {}, "km-claude2": {}}, nil)
	f := &fallbackCAO{profileURL: profiles.URL, stopProvider: "claude_code", pane: "Usage limit reached"}
	path, args := fallbackFixture(t, f, false)
	data, _ := os.ReadFile(path)
	writeFile(t, path, strings.Replace(string(data), "agents = ['b']", "agents = ['claude', 'claude2']\nnative_agent = 'demo'", 1))
	writeFile(t, filepath.Join(loop.Home(), "config.toml"), "[agents]\navailable = ['a', 'b', 'same', 'claude', 'claude2']\n[agents.define]\na = 'pa:a'\nb = 'pb:b'\nsame = 'pa:other'\nclaude2 = 'claude_code:km-claude2'\n")
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	writeFile(t, filepath.Join(home, "agents", "demo.md"), "---\nname: demo\n---\n")
	out, err := captureStdout(t, func() error { return runCommand(args) })
	if err == nil || strings.Contains(out, "takes the seat") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	for _, l := range f.launches {
		if strings.Contains(l.Profile, "claude2") {
			t.Fatalf("unexpected replacement: %+v", l)
		}
	}
}

func TestANativeChairFallsBackAfterABootFailure(t *testing.T) {
	fakeProfileInstall(t)
	profiles := permissionCAO(t, map[string]cao.ProfilePermissions{"km-claude": {}, "km-codex": {}}, nil)
	f := &fallbackCAO{profileURL: profiles.URL, stopProvider: "claude_code", stopBoot: true}
	path, args := fallbackFixture(t, f, false)
	data, _ := os.ReadFile(path)
	writeFile(t, path, strings.Replace(string(data), "agents = ['b']", "agents = ['claude', 'codex']\nnative_agent = 'demo'", 1))
	writeFile(t, filepath.Join(loop.Home(), "config.toml"), "[agents]\navailable = ['a', 'b', 'same', 'claude', 'codex']\n[agents.define]\na = 'pa:a'\nb = 'pb:b'\nsame = 'pa:other'\n")
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	writeFile(t, filepath.Join(home, "agents", "demo.md"), "---\nname: demo\n---\n")
	out, err := captureStdout(t, func() error { return runCommand(args) })
	if err != nil || !strings.Contains(out, "could not be seated") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	assertNativeDropOutputs(t, out)
}

func TestAClaudeAgentAfterAPreflightDropKeepsTheBoundNativeDefinition(t *testing.T) {
	fakeProfileInstall(t)
	profiles := permissionCAO(t, map[string]cao.ProfilePermissions{"km-claude": {}, "km-claude2": {}, "km-codex": {}}, nil)
	f := &fallbackCAO{profileURL: profiles.URL}
	path, args := fallbackFixture(t, f, false)
	raw, _ := os.ReadFile(path)
	writeFile(t, path, strings.Replace(string(raw), "agents = ['b']", "agents = ['claude', 'codex', 'claude2']\nnative_agent = 'demo'", 1))
	writeFile(t, filepath.Join(loop.Home(), "config.toml"), "[agents]\navailable = ['a', 'b', 'same', 'claude', 'codex', 'claude2']\n[agents.define]\na = 'pa:a'\nb = 'pb:b'\nsame = 'pa:other'\nclaude2 = 'claude_code:km-claude2'\n")
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	writeFile(t, filepath.Join(home, "agents", "demo.md"), "---\nname: demo\n---\n")
	settings, err := loop.LoadSettings(loop.Home(), args[3])
	if err != nil {
		t.Fatal(err)
	}
	settings.Score.Score = loop.DefaultScore()
	settings.PreflightTimeout = 0
	spec, _, err := ensemble.Find("thorough", loop.Home(), args[3], settings.Defined)
	if err != nil {
		t.Fatal(err)
	}
	members, err := spec.Bind(settings.Defined, settings.Agents)
	if err != nil {
		t.Fatal(err)
	}
	if err = resolveNativeMembers(args[3], spec.Portable(), members); err != nil {
		t.Fatal(err)
	}
	index := -1
	for i, m := range members {
		if m.Chair.NativeAgent == "demo" {
			index = i
			break
		}
	}
	if index < 0 {
		t.Fatal("native chair missing")
	}
	native := members[index]
	addr := native.Address(spec.Name)
	replacement, err := spec.Seat(settings.Defined, native.Section, native.Name, "codex")
	if err != nil {
		t.Fatal(err)
	}
	members[index] = replacement
	changes := []ensemble.SeatChange{{Address: addr, BlockedAgent: "claude", BlockedProvider: "claude_code", SeatedAgent: "codex", SeatedProvider: "codex", NativeAgent: "demo", NativeDropped: true}}
	r := &runSeatFallback{definitions: map[string]loop.Chair{addr: native.Chair}}
	policy := settings.Policy
	client := cao.NewClient(args[5])
	r.configure(client, args[3], settings, spec, members, changes, &policy, io.Discard)
	replacement.Chair.Address = addr
	got, err := r.next(context.Background(), &loop.ProviderStop{Chair: replacement.Chair, Text: "limit"}, loop.FallbackPoint{Step: "plan"})
	if err != nil {
		t.Fatal(err)
	}
	if got.NativeAgent != "demo" || got.Definition != native.Chair.Definition || got.DefinitionBase != native.Chair.DefinitionBase || got.Manifest != native.Chair.Manifest {
		t.Fatalf("got=%+v native=%+v", got, native.Chair)
	}
}
