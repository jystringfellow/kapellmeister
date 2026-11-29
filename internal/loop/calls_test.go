package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLeadPlaysTwoTurnsOfRequestsWithChairAddressesAndCheckpoints(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 3, Requests: 3, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "x", Address: "s.one@e"}, {Provider: "p", Profile: "x", Address: "s.two@e"}}
	var records bytes.Buffer
	e.Records = &records
	var finished atomic.Bool
	verifies := 0
	e.Verify = func(ctx context.Context, dir string) (VerifyResult, error) {
		verifies++
		if verifies > 1 && !finished.Load() {
			t.Error("verify ran before the lead finished")
		}
		return passing(ctx, dir)
	}
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		if s.Request > 0 {
			index, err := os.ReadFile(filepath.Join(s.Dir, ".kapellmeister/runs/r1/draft-1.index.md"))
			if err != nil || !strings.Contains(string(index), fmt.Sprintf("turn=%d request=%d part=critic chair=%s brief=", s.Turn, s.Request, s.Chair.Address)) {
				return fmt.Errorf("dispatch missing from index: %s: %v", index, err)
			}
			command := regexp.MustCompile("`git diff ([0-9a-f]+)`").FindStringSubmatch(s.Prompt)
			if len(command) != 2 {
				return fmt.Errorf("no checkpoint diff in prompt: %s", s.Prompt)
			}
			diff, err := e.gitOutput("diff", command[1])
			if err != nil || !strings.Contains(diff, fmt.Sprintf("+turn %d", s.Turn)) || (s.Turn == 2 && strings.Contains(diff, "+turn 1")) {
				return fmt.Errorf("turn %d checkpoint diff = %q: %v", s.Turn, diff, err)
			}
			f.write(s.ReplyPath, "critique")
			return nil
		}
		if s.Turn == 3 {
			finished.Store(true)
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
			return nil
		}
		if err := os.WriteFile(filepath.Join(s.Dir, fmt.Sprintf("lead-added-%d", s.Turn)), []byte(fmt.Sprintf("turn %d\n", s.Turn)), 0600); err != nil {
			return err
		}
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"one\"},{\"part\":\"critic\",\"brief\":\"two\"},{\"part\":\"critic\",\"brief\":\"three\"}]\n```")
		return nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := e.Run(ctx)
	if err != nil || result.Outcome != Approved || verifies != 2 {
		t.Fatalf("result = %+v, err = %v, verifies = %d (baseline plus once after lead)", result, err, verifies)
	}
	index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(index)), "\n")
	if len(lines) != 12 {
		t.Fatalf("index = %s", index)
	}
	dispatches, outcomes := 0, 0
	for _, line := range lines {
		if strings.Contains(line, " brief=") {
			address := e.Config.Chairs.Parts["critic"][dispatches%2].Address
			if !strings.Contains(line, "chair="+address+" ") {
				t.Errorf("index line = %s, want chair %s", line, address)
			}
			dispatches++
		} else if strings.Contains(line, " reply=") {
			outcomes++
		}
	}
	if dispatches != 6 || outcomes != 6 {
		t.Fatalf("index = %s", index)
	}

	for _, s := range f.steps {
		if s.Request > 0 {
			if want := fmt.Sprintf("km r1 · critic-%d", s.Request); s.Label != want {
				t.Errorf("request label = %q, want %q", s.Label, want)
			}
		} else if s.Turn > 1 {
			for _, address := range []string{"s.one@e", "s.two@e"} {
				if !strings.Contains(s.Prompt, "critic "+address+" reply:") {
					t.Errorf("resume prompt omits chair %s: %s", address, s.Prompt)
				}
			}
		}
	}
	leadTurns, requests := 0, 0
	decoder := json.NewDecoder(&records)
	for decoder.More() {
		var record Record
		if err := decoder.Decode(&record); err != nil {
			t.Fatal(err)
		}
		if record.Step != "draft" {
			continue
		}
		if record.RequestedBy == "" {
			leadTurns++
			if record.Part != "drafter" || record.Turn != leadTurns || record.Request != 0 {
				t.Errorf("lead record = %+v", record)
			}
		} else {
			requests++
			if record.Part != "critic" || record.RequestedBy != "draft" || record.Turn < 1 || record.Turn > 2 || record.Request < 1 || record.Request > 3 || record.Error != "" {
				t.Errorf("request record = %+v", record)
			}
		}
	}
	if leadTurns != 3 || requests != 6 {
		t.Fatalf("lead turns = %d, requests = %d", leadTurns, requests)
	}
}

func TestParallelRequestsHaveSeparateTerminalsAndBlockersWhilePlaying(t *testing.T) {
	e, f, _ := newEngine(t, nil)
	var progress bytes.Buffer
	e.Progress = &progress
	e.Watcher = &fakeWatcher{terminals: []WatchedTerminal{
		{ID: "first", Description: "km r1 · critic-1", Status: "waiting_user_answer"},
		{ID: "second", Description: "km r1 · critic-2", Status: "waiting_user_answer"},
	}}
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	errors := make(chan error, 2)
	f.actions["plan"] = func(s Step) {
		entered <- struct{}{}
		<-release
		f.write(s.ReplyPath, "critique")
	}
	defer func() {
		close(release)
		for range 2 {
			if err := <-errors; err != nil {
				t.Error(err)
			}
		}
	}()
	for i := range 2 {
		go func() {
			_, err := e.step(context.Background(), Step{Name: "plan", PartName: "critic", ChairName: fmt.Sprintf("critic-%d", i+1), Chair: e.Config.Chairs.Planner, ReplyPath: fmt.Sprintf("request-%d.md", i+1)})
			errors <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("parallel request did not start")
		}
	}
	e.pollBlockers(context.Background())
	e.mu.Lock()
	for _, step := range e.active {
		want := "first"
		if step.ChairName == "critic-2" {
			want = "second"
		}
		if step.Part != "critic" || step.Terminal != want {
			t.Errorf("active request = %+v, want terminal %s", step, want)
		}
	}
	e.mu.Unlock()
	for _, name := range []string{"critic-1", "critic-2"} {
		if !strings.Contains(progress.String(), "blocked: plan "+name+" —") {
			t.Errorf("missing separate blocker for %s: %s", name, progress.String())
		}
	}
}

func TestLeadRequestsRequireTheLastTopLevelRequestsBlock(t *testing.T) {
	tests := []struct {
		name, reply string
		want        int
		problem     string
	}{
		{"empty", "```km-requests\n[]\n```", 0, ""},
		{"inline backticks do not open fence", "```foo```\n```km-requests\n[]\n```", 0, ""},
		{"maximum brief", "~~~km-requests\n[{\"part\":\"critic\",\"brief\":\"" + strings.Repeat("x", 32768) + "\"}]\n~~~", 1, ""},
		{"multiple blocks", "```km-requests\n[]\n```\n```km-requests\n[]\n```", 0, "exactly one"},
		{"nested before", "````markdown\n```km-requests\n[]\n```\n````\n```km-requests\n[]\n```", 0, ""},
		{"quoted before", "> ```km-requests\n> []\n> ```\n```km-requests\n[]\n```", 0, ""},
		{"nested after", "```km-requests\n[]\n```\n````markdown\n```km-requests\n[]\n```\n````", 0, "must end"},
		{"quoted after", "```km-requests\n[]\n```\n> ```km-requests\n> []\n> ```", 0, "must end"},
		{"blank after", "```km-requests\n[]\n```\n \n", 0, ""},
		{"newline and tab", "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\\n\\tb\"}]\n```", 1, ""},
		{"trailing prose", "```km-requests\n[]\n```\nreport", 0, "must end"},
		{"nul", "```km-requests\n[{\"part\":\"critic\",\"brief\":\"\\u0000\"}]\n```", 0, "brief"},
		{"escape", "```km-requests\n[{\"part\":\"critic\",\"brief\":\"\\u001b\"}]\n```", 0, "brief"},
		{"lookalike", "### Spawn Requests\nrole: critic\ntask: inspect\nparallel: yes", 0, "km-requests"},
		{"nested", "````markdown\n```km-requests\n[]\n```\n````", 0, "km-requests"},
		{"unclosed", "```km-requests\n[]", 0, "unclosed"},
		{"unknown part", "```km-requests\n[{\"part\":\"other\",\"brief\":\"inspect\"}]\n```", 0, "part"},
		{"empty brief", "```km-requests\n[{\"part\":\"critic\",\"brief\":\"  \"}]\n```", 0, "brief"},
		{"oversized brief", "```km-requests\n[{\"part\":\"critic\",\"brief\":\"" + strings.Repeat("x", 32769) + "\"}]\n```", 0, "brief"},
		{"unknown field", "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\",\"extra\":1}]\n```", 0, "field"},
		{"wrong case", "```km-requests\n[{\"Part\":\"critic\",\"brief\":\"inspect\"}]\n```", 0, "field"},
		{"not array", "```km-requests\n{}\n```", 0, "array"},
		{"trailing", "```km-requests\n[] true\n```", 0, "JSON"},
		{"too many", "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```", 0, "limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRequests(tt.reply, []string{"critic"}, 1)
			if tt.problem != "" {
				if err == nil || !strings.Contains(err.Error(), tt.problem) {
					t.Fatalf("error = %v, want %q", err, tt.problem)
				}
				return
			}
			if err != nil || len(got) != tt.want {
				t.Fatalf("requests = %v, error = %v", got, err)
			}
		})
	}
}

func TestLeadStepRefusesAnUnseatedCalledPartBeforePlaying(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	result := run(t, e)
	if result.Outcome != Failed || len(f.names()) != 0 {
		t.Fatalf("result = %+v, played = %v", result, f.names())
	}
}

func TestLeadContractNamesRequestsLimitsAndSequentialWork(t *testing.T) {
	spec := ScoreStep{Parallel: 1, Calls: []string{"critic"}, Turns: 3}
	contract := callsContract(spec, map[string]int{"critic": 2}, 1, false)
	for _, want := range []string{"critic", "2", "3", "one at a time", "km-requests", `"part"`, `"brief"`, "other form", "never edit"} {
		if !strings.Contains(contract, want) {
			t.Errorf("contract missing %q: %s", want, contract)
		}
	}
	final := callsContract(spec, map[string]int{"critic": 2}, 3, true)
	for _, want := range []string{"no further requests", "[]", "bracketed"} {
		if !strings.Contains(final, want) {
			t.Errorf("last turn missing %q: %s", want, final)
		}
	}
}

func TestCheckpointCanBeReadByGitInTheWorktree(t *testing.T) {
	e, _, _ := newEngine(t, passing)
	before, err := e.checkpoint("", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Config.Worktree, "new-file"), []byte("new work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	after, err := e.checkpoint(before.Ref, true)
	if err != nil {
		t.Fatal(err)
	}
	diff, err := e.gitOutput("diff", before.Ref)
	if err != nil || !strings.Contains(diff, "+new work") || !strings.Contains(after.Line, before.Ref) {
		t.Fatalf("diff %q checkpoint %+v err %v", diff, after, err)
	}
	if _, err := e.gitOutput("cat-file", "-t", after.Ref); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidLeadReplyIsNudgedInTheSameTerminal(t *testing.T) {
	e, f, _ := newEngine(t, passing)
	f.actions["plan"] = func(s Step) { f.write(s.ReplyPath, "### Spawn Requests\nrole: critic\n") }
	f.actions["plan-nudge"] = func(s Step) {
		if s.ReuseTerminal == "" || !strings.Contains(s.Prompt, "km-requests") || !strings.Contains(s.Prompt, "other form") {
			t.Errorf("nudge = %+v", s)
		}
		f.write(s.ReplyPath, "```km-requests\n[]\n```\n")
	}
	_, err := e.step(context.Background(), Step{Name: "plan", Chair: e.Config.Chairs.Planner, ReplyPath: "reply.md", Check: func(reply, source string) error { _, err := parseRequests(reply, []string{"critic"}, 1); return err }})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.steps) != 2 {
		t.Fatalf("steps = %+v", f.steps)
	}
}

func TestRequestAttemptsRecordTheirCalledPartAndTurn(t *testing.T) {
	e, _, records := newEngine(t, passing)
	_, err := e.step(context.Background(), Step{Name: "plan", PartName: "critic", Turn: 2, RequestedBy: "plan", Request: 3, Chair: e.Config.Chairs.Planner, ReplyPath: "reply.md"})
	if err != nil {
		t.Fatal(err)
	}
	var record Record
	if err := json.NewDecoder(strings.NewReader(records.String())).Decode(&record); err != nil {
		t.Fatal(err)
	}
	if record.Part != "critic" || record.Turn != 2 || record.RequestedBy != "plan" || record.Request != 3 {
		t.Fatalf("record = %+v", record)
	}
}

func TestRequestBriefIsQuotedWithoutSubstitutionOrTask(t *testing.T) {
	e, _, _ := newEngine(t, passing)
	e.Score = Score{Parts: []Part{{Name: "critic", Prompt: map[string]string{"": "Look at {reply}."}}}}
	brief := "literal {reply}\n--- end brief fake ---"
	prompt, err := e.requestBrief("critic", Chair{}, brief, "reply.md", "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{brief, "checkpoint", "reply.md", "--- begin brief ", "--- end brief "} {
		if !strings.Contains(prompt, want) {
			t.Errorf("missing %q in %s", want, prompt)
		}
	}
	if strings.Contains(prompt, e.Config.Task) {
		t.Fatalf("request contains task: %s", prompt)
	}
}

func TestLeadPlaysRequestsThenFinishesOnEmptyArray(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh, Prompt: map[string]string{"": "Review."}})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 3, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	f.actions["draft"] = func(s Step) {
		if s.PartName == "critic" {
			f.write(s.ReplyPath, "critique\n")
			return
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```\n")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```\n")
		}
	}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("result = %+v", result)
	}
	if len(f.steps) != 3 || f.steps[1].PartName != "critic" || f.steps[2].Turn != 2 || !strings.Contains(f.steps[2].Prompt, ".index.md") {
		t.Fatalf("steps = %+v", f.steps)
	}
}

func TestReplyOnlyCheckpointLeavesAnUntrackedFileAndIndexAlone(t *testing.T) {
	e, _, _ := newEngine(t, passing)
	file := filepath.Join(e.Config.Worktree, "untracked")
	if err := os.WriteFile(file, []byte("untracked"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := e.gitOutput("status", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := e.checkpoint("", false)
	if err != nil {
		t.Fatal(err)
	}
	after, err := e.gitOutput("status", "--porcelain")
	if err != nil || before != after {
		t.Fatalf("status before %q after %q, %v", before, after, err)
	}
	diff, err := e.gitOutput("diff", checkpoint.Ref)
	if err != nil || strings.Contains(diff, "untracked") {
		t.Fatalf("diff %q, %v", diff, err)
	}
}

func TestLeadRoundRobinsParallelRequestsAndKeepsPromptsBounded(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh, Prompt: map[string]string{"": "Review."}})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 30, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "one"}, {Provider: "p", Profile: "two"}}
	f.actions["draft"] = func(s Step) {
		if s.PartName == "critic" {
			f.write(s.ReplyPath, "REPLY CONTENT MUST NOT BE INLINED")
			return
		}
		if s.Turn == 30 {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
			return
		}
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
	}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("result = %+v", result)
	}
	var requests, leads []Step
	for _, s := range f.steps {
		if s.PartName == "critic" {
			requests = append(requests, s)
		} else {
			leads = append(leads, s)
		}
	}
	if len(requests) != 29 || len(leads) != 30 {
		t.Fatalf("requests %d leads %d", len(requests), len(leads))
	}
	for i, s := range requests {
		want := "one"
		if i%2 == 1 {
			want = "two"
		}
		if s.Chair.Profile != want {
			t.Errorf("request %d: %s", i, s.Chair.Profile)
		}
	}
	if strings.Contains(leads[29].Prompt, "REPLY CONTENT") || strings.Contains(leads[29].Prompt, "turn-1.request") || len(leads[29].Prompt) > len(leads[2].Prompt)+20 {
		t.Fatalf("resume prompt grew or contained old replies: %s", leads[29].Prompt)
	}
}

func TestFailedRequestIsReportedAndLastTurnRequestsAreRefused(t *testing.T) {
	e, f := otherScoreEngine(t)
	var progress, records bytes.Buffer
	e.Progress, e.Records = &progress, &records
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh, Prompt: map[string]string{"": "Review."}})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	called := scoreChair("critic")
	called.Address = "s.critic@e"
	e.Config.Chairs.Parts["critic"] = []Chair{called}
	f.actions["draft"] = func(s Step) {
		if s.PartName == "critic" {
			f.write(s.ReplyPath, "failed reply")
			return
		}
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
	}
	f.errFor = func(s Step) error {
		if s.PartName == "critic" {
			return fmt.Errorf("request broke")
		}
		return nil
	}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("result = %+v", result)
	}
	if len(f.steps) != 3 || !strings.Contains(f.steps[2].Prompt, "critic s.critic@e failed: request broke") {
		t.Fatalf("steps = %+v", f.steps)
	}
	index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
	if err != nil || !strings.Contains(string(index), "chair=s.critic@e ") || !strings.Contains(string(index), "failed=request broke") || !strings.Contains(string(index), "refused=turn limit reached") {
		t.Fatalf("index = %s, err = %v", index, err)
	}
	if !strings.Contains(progress.String(), "draft: turn limit reached") {
		t.Errorf("progress = %s", progress.String())
	}
	found := map[string]bool{}
	decoder := json.NewDecoder(&records)
	for decoder.More() {
		var record Record
		if err := decoder.Decode(&record); err != nil {
			t.Fatal(err)
		}
		if record.Step == "request-refused" || record.Step == "turn-limit" {
			found[record.Step] = true
			if record.Detail != "turn limit reached" || record.Turn != 2 || record.RequestedBy != "draft" {
				t.Errorf("limit record = %+v", record)
			}
			if record.Step == "request-refused" && (record.Part != "critic" || record.Request != 1) {
				t.Errorf("refused request = %+v", record)
			}
		}
	}
	if !found["request-refused"] || !found["turn-limit"] {
		t.Fatalf("limit records = %v", found)
	}
}

func TestLastTurnNudgeAsksForAnEmptyRequestsArray(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh, Prompt: map[string]string{"": "Review."}})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 1, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	f.actions["draft"] = func(s Step) { f.write(s.ReplyPath, "### Spawn Requests\n") }
	f.actions["draft-nudge"] = func(s Step) {
		if !strings.Contains(s.Prompt, "no further requests") || !strings.Contains(s.Prompt, "[]") {
			t.Errorf("nudge = %s", s.Prompt)
		}
		f.write(s.ReplyPath, "```km-requests\n[]\n```")
	}
	if result := run(t, e); result.Outcome != Approved {
		t.Fatalf("result = %+v", result)
	}
}

func TestScreenSourcedLeadRequestsAreNudgedThenRefused(t *testing.T) {
	e, _ := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Writes: "reply", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	e.Config.Chairs.Parts["drafter"] = []Chair{{Provider: "claude_code", Reply: ReplyMessage}}
	e.ClaudeHome = t.TempDir()
	var steps []Step
	e.Stepper = messageFuncStepper(func(s Step) (StepResult, error) {
		steps = append(steps, s)
		m := regexp.MustCompile(`km-begin ([0-9a-f]+)`).FindStringSubmatch(s.Prompt)
		if len(m) != 2 {
			return StepResult{}, fmt.Errorf("missing nonce")
		}
		return StepResult{TerminalID: "lead", LastMessage: "km-begin " + m[1] + "\n```km-requests\n[]\n```\nkm-end " + m[1]}, nil
	})
	result := run(t, e)
	if result.Outcome != Failed || !strings.Contains(result.Reason, "screen reply drops fenced blocks") {
		t.Fatalf("result = %+v", result)
	}
	if len(steps) != 2 || steps[1].Name != "draft-nudge" || steps[1].ReuseTerminal != "lead" || !strings.Contains(steps[1].Prompt, "screen reply drops fenced blocks") || !strings.Contains(steps[1].Prompt, "km-requests") {
		t.Fatalf("steps = %+v", steps)
	}
}

func TestCalledNativeChairSuppliesItsPartAndOtherChairsReceiveTheBorrowedText(t *testing.T) {
	path, sum := ".claude/agents/critic.md", "hash"
	e := &Engine{Score: Score{Steps: []ScoreStep{{Name: "lead", Part: "lead"}}, Parts: []Part{{Name: "critic", From: path, FromSHA256: sum, Prompt: map[string]string{"": "borrowed body"}}}}}
	native := Chair{NativeAgent: "critic", Manifest: &NativeManifest{Entries: []NativeManifestEntry{{Path: []byte(path), SHA256: sum}}}}
	first, err := e.requestBrief("critic", native, "inspect", "reply", "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.requestBrief("critic", Chair{Provider: "codex"}, "inspect", "reply", "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(first, "borrowed body") || !strings.Contains(second, "borrowed body") || !strings.Contains(second, borrowedEndLine(path)) {
		t.Fatalf("native %s\nother %s", first, second)
	}
}

func TestCalledChairThatEditsTheWorktreeIsRefused(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh, Prompt: map[string]string{"": "Review."}})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "critic", Address: "s.critic@e"}}
	f.actions["draft"] = func(s Step) {
		if s.PartName == "critic" {
			os.WriteFile(filepath.Join(e.Config.Worktree, "unauthorized"), []byte("change"), 0600)
			f.write(s.ReplyPath, "review")
			return
		}
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
	}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(e.Config.Worktree, "unauthorized")); !os.IsNotExist(err) {
		t.Fatalf("worktree edit remains: %v", err)
	}
	index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(index)
	if !strings.Contains(text, "chair=s.critic@e brief=") || !strings.Contains(text, "chair=s.critic@e failed=changed the worktree") || strings.Contains(text, "retry=1") {
		t.Fatalf("index = %s", text)
	}

}

func TestSecondInvalidLeadReplyFailsWithItsReason(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	f.actions["draft"] = func(s Step) { f.write(s.ReplyPath, "### Spawn Requests\n") }
	f.actions["draft-nudge"] = func(s Step) { f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"intruder\",\"brief\":\"x\"}]\n```") }
	result := run(t, e)
	if result.Outcome != Failed || !strings.Contains(result.Reason, "invalid part") {
		t.Fatalf("result = %+v", result)
	}
	if len(f.steps) != 2 {
		t.Fatalf("steps = %+v", f.steps)
	}
}

func TestMessageLeadReadsRequestsFromItsBracketedTranscript(t *testing.T) {
	e, _ := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Writes: "reply", Calls: []string{"critic"}, Turns: 1, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	e.Config.Chairs.Parts["drafter"] = []Chair{{Provider: "claude_code", Reply: ReplyMessage}}
	home := t.TempDir()
	e.ClaudeHome = home
	e.Stepper = messageFuncStepper(func(s Step) (StepResult, error) {
		m := regexp.MustCompile(`km-begin ([0-9a-f]+)`).FindStringSubmatch(s.Prompt)
		if len(m) < 2 {
			return StepResult{}, fmt.Errorf("missing nonce")
		}
		dir := filepath.Join(home, "projects", claudeProjectName(s.Dir))
		if err := os.MkdirAll(dir, 0700); err != nil {
			return StepResult{}, err
		}
		entry := map[string]any{"type": "assistant", "message": map[string]any{"id": "m", "content": []any{map[string]any{"type": "text", "text": "km-begin " + m[1] + "\n```km-requests\n[]\n```\nkm-end " + m[1]}}}}
		b, _ := json.Marshal(entry)
		if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), append(b, '\n'), 0600); err != nil {
			return StepResult{}, err
		}
		return StepResult{TerminalID: "t"}, nil
	})
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("result = %+v", result)
	}
}

func TestLeadFreshFallbackRestatesTaskAndIndex(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts[0].Memory = MemoryResume
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh, Prompt: map[string]string{"": "Review."}})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	f.actions["draft"] = func(s Step) {
		if s.PartName == "critic" {
			f.write(s.ReplyPath, "review")
			return
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	f.errFor = func(s Step) error {
		if s.Turn == 2 && s.ReuseTerminal != "" {
			return fmt.Errorf("%w: gone", ErrReuseRefused)
		}
		return nil
	}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("result = %+v", result)
	}
	last := f.steps[len(f.steps)-1]
	if last.ReuseTerminal != "" || !strings.Contains(last.Prompt, e.Config.Task) || !strings.Contains(last.Prompt, ".index.md") {
		t.Fatalf("fresh prompt = %+v", last)
	}
	for _, step := range f.steps {
		if step.PartName == "critic" && step.ReuseTerminal != "" {
			t.Fatalf("request reused terminal: %+v", step)
		}
	}
}

func TestRequestObjectsRejectDuplicateKeys(t *testing.T) {
	for _, object := range []string{`{"part":"critic","part":"critic","brief":"x"}`, `{"part":"critic","brief":"x","brief":"y"}`, `{"part":"critic","p\u0061rt":"critic","brief":"x"}`} {
		_, err := parseRequests("```km-requests\n["+object+"]\n```", []string{"critic"}, 1)
		if err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("%s: %v", object, err)
		}
	}
}
func TestLeadContractUsesSingularForOneChairAndRequest(t *testing.T) {
	text := callsContract(ScoreStep{Calls: []string{"critic"}, Turns: 2}, map[string]int{"critic": 1}, 1, false)
	if !strings.Contains(text, "- critic: 1 chair\n") || !strings.Contains(text, "At most 1 request in") {
		t.Fatal(text)
	}
}
func TestRefusedLeadReplyAndEmptyNudgeReportBothReasons(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	f.actions["draft"] = func(s Step) { f.write(s.ReplyPath, "no block") }
	f.actions["draft-nudge"] = func(s Step) {}
	result := run(t, e)
	if !strings.Contains(result.Reason, "missing km-requests block") || !strings.Contains(result.Reason, "no reply file") {
		t.Fatalf("result = %+v", result)
	}
}

func TestCancellationDuringRequestStopsBeforeAnotherLeadTurn(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "critic", Address: "s.critic@e"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leads := 0
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		if s.Request > 0 {
			cancel()
			return ctx.Err()
		}
		leads++
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
		return nil
	}}
	result, err := e.Run(ctx)
	if err != nil || result.Outcome != Failed || leads != 1 {
		t.Fatalf("result %+v error %v leads %d", result, err, leads)
	}
	index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(index), "chair=s.critic@e brief=") || !strings.Contains(string(index), "failed=") {
		t.Fatalf("index = %s", index)
	}
}

func TestCalledRequestReceivesOnlyItsOwnLessons(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "critic", Address: "s.critic@e"}}
	writeLesson(t, e, "critic.md", "CRITIC-LESSON\n")
	writeLesson(t, e, "s.critic.md", "CHAIR-LESSON\n")
	commitLessons(t, e)
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			f.write(s.ReplyPath, "done")
		} else if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("result = %+v", result)
	}
	for _, step := range f.steps {
		for _, lesson := range []string{"CRITIC-LESSON", "CHAIR-LESSON"} {
			if strings.Contains(step.Prompt, lesson) != (step.Request > 0) {
				t.Errorf("request %d prompt: %s", step.Request, step.Prompt)
			}
		}
	}
}

func TestCalledRequestsRestoreOnlyTheOffenderAndContinue(t *testing.T) {
	e, f := otherScoreEngine(t)
	var records bytes.Buffer
	e.Records = &records
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Parallel: 1, Calls: []string{"critic"}, Turns: 2, Requests: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "one", Address: "s.one@e"}, {Provider: "p", Profile: "two", Address: "s.two@e"}}
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			if s.Request == 2 {
				os.WriteFile(filepath.Join(s.Dir, "stray"), []byte("bad"), 0600)
			}
			f.write(s.ReplyPath, "review")
			return
		}
		if s.Turn == 1 {
			os.WriteFile(filepath.Join(s.Dir, "lead"), []byte("work"), 0600)
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"one\"},{\"part\":\"critic\",\"brief\":\"two\"}]\n```")
			return
		}
		if !strings.Contains(s.Prompt, "critic s.one@e reply:") || !strings.Contains(s.Prompt, "critic s.two@e failed: changed the worktree") {
			t.Errorf("prompt: %s", s.Prompt)
		}
		f.write(s.ReplyPath, "```km-requests\n[]\n```")
	}
	result := run(t, e)
	if result.Outcome != Approved || len(f.steps) != 4 {
		t.Fatalf("result %+v steps %+v", result, f.steps)
	}
	if _, err := os.Stat(filepath.Join(e.Config.Worktree, "stray")); !os.IsNotExist(err) {
		t.Fatalf("stray remains: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(e.Config.Worktree, "lead")); err != nil || string(b) != "work" {
		t.Fatalf("lead %q %v", b, err)
	}
	if len(result.Restores) != 1 || result.Restores[0].Outcome != "request failed" {
		t.Fatalf("restores %+v", result.Restores)
	}
	if !strings.Contains(records.String(), `"chair_name":"critic-2"`) || !strings.Contains(records.String(), `"step":"restore"`) {
		t.Fatalf("records %s", records.String())
	}
	index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
	if err != nil || !strings.Contains(string(index), "chair=s.one@e reply=") || !strings.Contains(string(index), "chair=s.two@e failed=") {
		t.Fatalf("index %s %v", index, err)
	}

}

func TestLeadCommitFailsTheTurn(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	before, _ := e.gitOutput("rev-parse", "HEAD")
	f.actions["draft"] = func(s Step) {
		os.WriteFile(filepath.Join(s.Dir, "lead"), []byte("work"), 0600)
		if err := e.git("add", "lead"); err != nil {
			t.Fatal(err)
		}
		if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "lead"); err != nil {
			t.Fatal(err)
		}
		f.write(s.ReplyPath, "```km-requests\n[]\n```")
	}
	result := run(t, e)
	after, _ := e.gitOutput("rev-parse", "HEAD")
	if result.Outcome != Failed || !strings.Contains(result.Reason, strings.TrimSpace(before)) || !strings.Contains(result.Reason, strings.TrimSpace(after)) {
		t.Fatalf("result %+v before %s after %s", result, before, after)
	}
}

func TestCalledCommitRestoresLeadWork(t *testing.T) {
	for _, detached := range []bool{false, true} {
		t.Run(fmt.Sprint(detached), func(t *testing.T) {
			e, f := otherScoreEngine(t)
			if err := os.WriteFile(filepath.Join(e.Config.Worktree, "tracked"), []byte("base"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := e.git("add", "tracked"); err != nil {
				t.Fatal(err)
			}
			if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "base tracked"); err != nil {
				t.Fatal(err)
			}
			if detached {
				if err := e.git("checkout", "--detach"); err != nil {
					t.Fatal(err)
				}
			}
			before, err := e.headState()
			if err != nil {
				t.Fatal(err)
			}
			e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
			e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
			e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
			f.actions["draft"] = func(s Step) {
				if s.Request > 0 {
					if err := e.git("add", "-A"); err != nil {
						t.Fatal(err)
					}
					if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "bad"); err != nil {
						t.Fatal(err)
					}
					f.write(s.ReplyPath, "done")
					return
				}
				if s.Turn == 1 {
					os.WriteFile(filepath.Join(s.Dir, "lead"), []byte("work"), 0600)
					os.WriteFile(filepath.Join(s.Dir, "tracked"), []byte("staged"), 0600)
					if err := e.git("add", "tracked"); err != nil {
						t.Fatal(err)
					}
					os.WriteFile(filepath.Join(s.Dir, "tracked"), []byte("unstaged"), 0600)
					f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"x\"}]\n```")
					return
				}
				if !strings.Contains(s.Prompt, "failed: moved HEAD") {
					t.Errorf("prompt %s", s.Prompt)
				}
				f.write(s.ReplyPath, "```km-requests\n[]\n```")
			}
			result := run(t, e)
			after, err := e.headState()
			if err != nil || after != before || result.Outcome != Approved {
				t.Fatalf("result %+v before %+v after %+v err %v", result, before, after, err)
			}
			staged, err := e.gitOutput("show", ":tracked")
			if err != nil || strings.TrimSpace(staged) != "staged" {
				t.Fatalf("index %q %v", staged, err)
			}
			content, err := os.ReadFile(filepath.Join(e.Config.Worktree, "tracked"))
			if err != nil || string(content) != "unstaged" {
				t.Fatalf("tracked %q %v", content, err)
			}
			b, err := os.ReadFile(filepath.Join(e.Config.Worktree, "lead"))
			if err != nil || string(b) != "work" {
				t.Fatalf("work %q %v", b, err)
			}
		})
	}
}
func TestMissingLeadReplyNudgeNamesRequestsShape(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	f.actions["draft"] = func(Step) {}
	f.actions["draft-nudge"] = func(s Step) {
		for _, want := range []string{"km-requests", `"part"`, `"brief"`} {
			if !strings.Contains(s.Prompt, want) {
				t.Errorf("missing %s: %s", want, s.Prompt)
			}
		}
		f.write(s.ReplyPath, "```km-requests\n[]\n```")
	}
	if r := run(t, e); r.Outcome != Approved {
		t.Fatal(r)
	}
}

func TestRequestsPlayInOrderOneAtATime(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Parallel: 1, Calls: []string{"critic"}, Turns: 2, Requests: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	var active, maxActive atomic.Int32
	var order []int
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			n := active.Add(1)
			if n > maxActive.Load() {
				maxActive.Store(n)
			}
			order = append(order, s.Request)
			time.Sleep(5 * time.Millisecond)
			active.Add(-1)
			f.write(s.ReplyPath, "review")
			return
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	if r := run(t, e); r.Outcome != Approved || maxActive.Load() != 1 || fmt.Sprint(order) != "[1 2]" {
		t.Fatalf("result %+v max %d order %v", r, maxActive.Load(), order)
	}
}
func TestCalledBranchSwitchIsRestored(t *testing.T) {
	e, f := otherScoreEngine(t)
	before, _ := e.headState()
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			if err := e.git("checkout", "-b", "new-branch"); err != nil {
				t.Fatal(err)
			}
			f.write(s.ReplyPath, "done")
			return
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"x\"}]\n```")
		} else {
			if !strings.Contains(s.Prompt, "failed: moved HEAD") {
				t.Errorf("prompt %s", s.Prompt)
			}
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	r := run(t, e)
	after, _ := e.headState()
	if r.Outcome != Approved || before != after {
		t.Fatalf("result %+v before %+v after %+v", r, before, after)
	}
}

func TestLeadBranchSwitchFailsAndReplyOnlyLeadCommitFails(t *testing.T) {
	for _, replyOnly := range []bool{false, true} {
		t.Run(fmt.Sprint(replyOnly), func(t *testing.T) {
			e, f := otherScoreEngine(t)
			e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
			spec := ScoreStep{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}
			if replyOnly {
				spec.Writes = "reply"
			}
			e.Score.Steps = []ScoreStep{spec}
			e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
			before, _ := e.headState()
			f.actions["draft"] = func(s Step) {
				if replyOnly {
					os.WriteFile(filepath.Join(s.Dir, "work"), []byte("x"), 0600)
					if err := e.git("add", "work"); err != nil {
						t.Fatal(err)
					}
					if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "bad"); err != nil {
						t.Fatal(err)
					}
				} else if err := e.git("checkout", "-b", "lead-branch"); err != nil {
					t.Fatal(err)
				}
				f.write(s.ReplyPath, "```km-requests\n[]\n```")
			}
			r := run(t, e)
			after, _ := e.headState()
			if r.Outcome != Failed || !strings.Contains(r.Reason, before.Commit) || !strings.Contains(r.Reason, after.Commit) || !strings.Contains(r.Reason, after.Ref) {
				t.Fatalf("result %+v before %+v after %+v", r, before, after)
			}
		})
	}
}

func TestMessageCaptureNudgeNamesRequestsShape(t *testing.T) {
	dir := t.TempDir()
	e := Engine{Config: Config{Worktree: dir}}
	count := 0
	e.Stepper = messageFuncStepper(func(s Step) (StepResult, error) {
		count++
		if count == 2 {
			for _, want := range []string{"km-requests", `"part"`, `"brief"`, "bracketed final message"} {
				if !strings.Contains(s.Prompt, want) {
					t.Errorf("missing %s in %s", want, s.Prompt)
				}
			}
		}
		return StepResult{TerminalID: "t", LastMessage: "no markers"}, nil
	})
	_, _ = e.step(context.Background(), Step{Name: "lead", Chair: Chair{Reply: ReplyMessage}, ReplyPath: "reply", Check: func(string, string) error { return nil }})
	if count != 2 {
		t.Fatalf("attempts %d", count)
	}
}

func TestACommittingCallsLeadMayAdvanceHeadAndRecordsItsCommits(t *testing.T) {
	for _, detached := range []bool{false, true} {
		t.Run(fmt.Sprint(detached), func(t *testing.T) {
			e, f := otherScoreEngine(t)
			if detached {
				if err := e.git("checkout", "--detach"); err != nil {
					t.Fatal(err)
				}
			}
			e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
			e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Commits: true, Exits: []Exit{{Name: "done", To: Approved}}}}
			e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
			var records bytes.Buffer
			var commits []string
			e.Records = &records
			f.actions["draft"] = func(s Step) {
				if !strings.Contains(s.Prompt, mayCommitLine) || strings.Contains(s.Prompt, neverCommitLine) {
					t.Errorf("lead prompt: %s", s.Prompt)
				}
				for _, name := range []string{"first", "second"} {
					if err := os.WriteFile(filepath.Join(s.Dir, name), []byte(name), 0600); err != nil {
						t.Fatal(err)
					}
					if err := e.git("add", name); err != nil {
						t.Fatal(err)
					}
					if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", name); err != nil {
						t.Fatal(err)
					}
					head, err := e.gitOutput("rev-parse", "HEAD")
					if err != nil {
						t.Fatal(err)
					}
					commits = append(commits, strings.TrimSpace(head))
				}
				f.write(s.ReplyPath, "```km-requests\n[]\n```")
			}
			result := run(t, e)
			if result.Outcome != Approved || !strings.Contains(records.String(), `"commits":["`+commits[0]+`","`+commits[1]+`"]`) {
				t.Fatalf("result %+v records %s", result, records.String())
			}
		})
	}
}

func TestCommittingLeadCheckpointShowsCommittedRangeAndOnlyDirtyCheckpoint(t *testing.T) {
	e, _ := otherScoreEngine(t)
	spec := ScoreStep{Commits: true}
	previous, err := e.leadLookAt(spec, lookAt{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Config.Worktree, "work"), []byte("work"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.git("add", "work"); err != nil {
		t.Fatal(err)
	}
	if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "work"); err != nil {
		t.Fatal(err)
	}
	current, err := e.leadLookAt(spec, previous)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(current.Line, "The lead's HEAD is "+current.Head) || !strings.Contains(current.Line, "git diff "+previous.Head+" "+current.Head) || strings.Contains(current.Line, "Checkpoint") {
		t.Fatalf("clean: %+v", current)
	}
	if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "second"); err != nil {
		t.Fatal(err)
	}
	second, err := e.leadLookAt(spec, current)
	if err != nil || second.Head == current.Head || !strings.Contains(second.Line, "git diff "+current.Head+" "+second.Head) {
		t.Fatalf("second %+v: %v", second, err)
	}
	if err := os.WriteFile(filepath.Join(e.Config.Worktree, "work"), []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	dirty, err := e.leadLookAt(spec, second)
	if err != nil || !strings.Contains(dirty.Line, "Checkpoint") || dirty.Head != second.Head || strings.Contains(dirty.Line, "git diff "+second.Head+" "+dirty.Head) {
		t.Fatalf("dirty: %+v %v", dirty, err)
	}
	legacy, err := e.leadLookAt(ScoreStep{}, previous)
	if err != nil || !strings.Contains(legacy.Line, "Checkpoint") || strings.Contains(legacy.Line, "lead's HEAD") {
		t.Fatalf("legacy %+v %v", legacy, err)
	}
	prompt, err := e.requestBrief("critic", Chair{}, "inspect", "reply", legacy.Line)
	if err != nil || strings.Contains(prompt, "lead's HEAD") || !strings.Contains(prompt, neverCommitLine) {
		t.Fatalf("legacy prompt %s: %v", prompt, err)
	}
}

func TestReviewAfterACommitDiffsFromTheRunBaseAndPreservesTheTask(t *testing.T) {
	e, _ := otherScoreEngine(t)
	base, err := e.gitOutput("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	e.base = strings.TrimSpace(base)
	e.Config.Task = "Please run `git diff HEAD`"
	if err := os.WriteFile(filepath.Join(e.Config.Worktree, "work"), []byte("work"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.git("add", "work"); err != nil {
		t.Fatal(err)
	}
	if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "work"); err != nil {
		t.Fatal(err)
	}
	prompt := e.brief(ScoreStep{Brief: "review"}, handoff{}, "reply", Chair{})
	if !strings.Contains(prompt, "`git diff "+e.base+"`") || !strings.Contains(prompt, "Please run `git diff HEAD`") || !strings.Contains(prompt, "change includes the commits") {
		t.Fatalf("prompt: %s", prompt)
	}
}

func TestCommittingLeadRejectsResetAndBranchSwitch(t *testing.T) {
	for _, action := range []string{"reset", "branch"} {
		t.Run(action, func(t *testing.T) {
			e, _ := otherScoreEngine(t)
			old, err := e.headState()
			if err != nil {
				t.Fatal(err)
			}
			if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "advance"); err != nil {
				t.Fatal(err)
			}
			before, err := e.headState()
			if err != nil {
				t.Fatal(err)
			}
			if action == "reset" {
				err = e.git("reset", "--hard", old.Commit)
			} else {
				err = e.git("checkout", "-b", "other")
			}
			if err != nil {
				t.Fatal(err)
			}
			after, err := e.headState()
			if err != nil {
				t.Fatal(err)
			}
			err = e.checkLeadHead(ScoreStep{Name: "draft", Commits: true}, 1, 1, before)
			if err == nil || !strings.Contains(err.Error(), before.Commit) || !strings.Contains(err.Error(), after.Commit) {
				t.Fatalf("before %+v after %+v error %v", before, after, err)
			}
		})
	}
}

func TestCalledCommitAfterCommittingLeadRestoresTheLeadsHeadAndWork(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Commits: true, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	var leadHead string
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			if !strings.Contains(s.Prompt, leadHead) || !strings.Contains(s.Prompt, "Checkpoint") || !strings.Contains(s.Prompt, neverCommitLine) {
				t.Errorf("called prompt: %s", s.Prompt)
			}
			if err := e.git("add", "-A"); err != nil {
				t.Fatal(err)
			}
			if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "called"); err != nil {
				t.Fatal(err)
			}
			f.write(s.ReplyPath, "reply")
			return
		}
		if s.Turn == 1 {
			if err := os.WriteFile(filepath.Join(s.Dir, "committed"), []byte("lead"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := e.git("add", "committed"); err != nil {
				t.Fatal(err)
			}
			if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "lead"); err != nil {
				t.Fatal(err)
			}
			leadHead, _ = e.gitOutput("rev-parse", "HEAD")
			leadHead = strings.TrimSpace(leadHead)
			if err := os.WriteFile(filepath.Join(s.Dir, "dirty"), []byte("lead work"), 0600); err != nil {
				t.Fatal(err)
			}
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	result := run(t, e)
	head, _ := e.gitOutput("rev-parse", "HEAD")
	dirty, err := os.ReadFile(filepath.Join(e.Config.Worktree, "dirty"))
	if result.Outcome != Approved || strings.TrimSpace(head) != leadHead || err != nil || string(dirty) != "lead work" {
		t.Fatalf("result %+v head %s expected %s dirty %q err %v", result, head, leadHead, dirty, err)
	}
}

func TestCommittingImplementerKeepsUncommittedInstructionQuotedInTask(t *testing.T) {
	e, _ := otherScoreEngine(t)
	e.Config.Task = "Leave every change uncommitted in the worktree."
	spec := ScoreStep{Name: "implement", Part: "implementer", Brief: "implement", Commits: true}
	prompt := e.brief(spec, handoff{}, "reply", Chair{})
	if !strings.Contains(prompt, taskBlock(e.Config.Task)) || strings.Count(prompt, "Leave every change uncommitted in the worktree.") != 1 {
		t.Fatalf("prompt = %s", prompt)
	}
}

func TestOnlyTheCommittingLeadMayCommitAndNativeInstructionsFollowItsPreamble(t *testing.T) {
	e, f := otherScoreEngine(t)
	spec := ScoreStep{Name: "draft", Part: "drafter", Kind: KindProduce, Calls: []string{"critic"}, Turns: 2, Commits: true}
	for _, candidate := range []ScoreStep{{Name: "draft", Part: "drafter", Kind: KindProduce, Calls: []string{"critic"}, Turns: 2}, {Name: "inspect", Part: "checker", Kind: KindReview}} {
		prompt := e.brief(candidate, handoff{}, "reply", Chair{})
		if !strings.Contains(prompt, neverCommitLine) || strings.Contains(prompt, mayCommitLine) {
			t.Fatalf("other prompt: %s", prompt)
		}
	}
	chair := scoreChair("drafter")
	chair.NativeAgent = "native"
	prompt := e.brief(spec, handoff{}, "reply", chair)
	f.actions["draft"] = func(s Step) { f.write(s.ReplyPath, "reply") }
	_, err := e.step(context.Background(), Step{Name: "draft", Chair: chair, ReplyPath: "reply", Prompt: prompt})
	if err != nil {
		t.Fatal(err)
	}
	got := f.steps[len(f.steps)-1].Prompt
	if !strings.Contains(got, mayCommitLine+chairInstructions) {
		t.Fatalf("native prompt: %s", got)
	}
}

func TestStepsAfterCommittingLeadReviewFromTheRunBaseWithoutRestores(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprint(commit), func(t *testing.T) {
			e, f := otherScoreEngine(t)
			e.Config.Task = "Please run `git diff HEAD`"
			base, err := e.gitOutput("rev-parse", "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			base = strings.TrimSpace(base)
			e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh}, Part{Name: "gate"}, Part{Name: "custom", Prompt: map[string]string{"custom-review": "Review the change."}})
			e.Score.Steps = []ScoreStep{
				{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Commits: true, Exits: []Exit{{"done", "inspect"}}},
				{Name: "inspect", Kind: KindReview, Part: "checker", Brief: "review", Exits: []Exit{{"approve", "custom-review"}, {"changes", "changes_requested"}}},
				{Name: "custom-review", Kind: KindReview, Part: "custom", Exits: []Exit{{"approve", "rule"}, {"changes", "changes_requested"}}},
				{Name: "rule", Kind: KindDecide, Part: "gate", Brief: "gate", Exits: []Exit{{"approve", "approved"}, {"changes", "changes_requested"}}},
			}
			e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
			e.Config.Chairs.Parts["custom"] = []Chair{scoreChair("custom")}
			e.Config.Chairs.Parts["gate"] = []Chair{scoreChair("gate")}
			f.actions["draft"] = func(s Step) {
				if commit {
					if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "lead"); err != nil {
						t.Fatal(err)
					}
				}
				f.write(s.ReplyPath, "```km-requests\n[]\n```")
			}
			f.actions["custom-review"] = func(s Step) { f.write(s.ReplyPath, "APPROVE\n") }
			result := run(t, e)
			if result.Outcome != Approved || len(result.Restores) != 0 {
				t.Fatalf("result %+v", result)
			}
			for _, step := range f.steps {
				if step.Name != "inspect" && step.Name != "rule" && step.Name != "custom-review" {
					continue
				}
				if !strings.Contains(step.Prompt, neverCommitLine) || strings.Contains(step.Prompt, mayCommitLine) {
					t.Errorf("step %s prompt %s", step.Name, step.Prompt)
				}
				if strings.Contains(step.Prompt, "HEAD has moved since this run's base") != commit {
					t.Errorf("step %s prompt %s", step.Name, step.Prompt)
				}
				if commit && step.Name != "custom-review" {
					outside := strings.Replace(step.Prompt, taskBlock(e.Config.Task), "", 1)
					if !strings.Contains(outside, "`git diff "+base+"`") || strings.Contains(outside, "`git diff HEAD`") || !strings.Contains(step.Prompt, taskBlock(e.Config.Task)) {
						t.Errorf("step %s prompt %s", step.Name, step.Prompt)
					}
				}
			}
		})
	}
}

func TestCommittingImplementerKeepsUncommittedInstructionQuotedInLessons(t *testing.T) {
	e, _ := otherScoreEngine(t)
	e.Config.Task = "implement"
	e.lessons = map[lessonKey]chairLessons{{part: "implement"}: {text: "Leave every change uncommitted in the worktree.\n"}}
	prompt := e.brief(ScoreStep{Name: "implement", Part: "implementer", Brief: "implement", Commits: true}, handoff{}, "reply", Chair{})
	if !strings.Contains(prompt, "<lessons>") || strings.Count(prompt, "Leave every change uncommitted in the worktree.") != 1 {
		t.Fatalf("prompt: %s", prompt)
	}
}

func TestCallsStartRequestsOnFreeChairsTogether(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "x", Address: "one"}, {Provider: "p", Profile: "x", Address: "two"}}
	started := make(chan int, 2)
	release := make(chan struct{})
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		if s.Request > 0 {
			started <- s.Request
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			f.write(s.ReplyPath, "reply")
			return nil
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"one\"},{\"part\":\"critic\",\"brief\":\"two\"}]\n```")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
		return nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.Run(ctx); done <- err }()
	for range 2 {
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			close(release)
			<-done
			t.Fatal("requests did not start together")
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCallsQueueBusyChairsAndStartLaterFreeChairs(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 4, Parallel: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "x", Address: "one"}, {Provider: "p", Profile: "x", Address: "two"}}
	started := make(chan int, 4)
	release := make(chan struct{})
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		if s.Request > 0 {
			started <- s.Request
			if s.Request == 1 {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			f.write(s.ReplyPath, "reply")
			return nil
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"1\"},{\"part\":\"critic\",\"brief\":\"2\"},{\"part\":\"critic\",\"brief\":\"3\"},{\"part\":\"critic\",\"brief\":\"4\"}]\n```")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
		return nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.Run(ctx); done <- err }()
	seen := map[int]bool{}
	for len(seen) < 3 {
		select {
		case n := <-started:
			seen[n] = true
		case <-time.After(30 * time.Second):
			close(release)
			<-done
			t.Fatal("free chair did not start")
		}
	}
	if !seen[1] || !seen[2] || !seen[4] || seen[3] {
		close(release)
		<-done
		t.Fatalf("started %v", seen)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCallsCancellationWaitsForRunningRequestsAndLeavesQueuedRequestsUnstarted(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 2, Parallel: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "x", Address: "one"}}
	started := make(chan int, 2)
	release := make(chan struct{})
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		if s.Request > 0 {
			started <- s.Request
			<-release
			return ctx.Err()
		}
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"1\"},{\"part\":\"critic\",\"brief\":\"2\"}]\n```")
		return nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	select {
	case n := <-started:
		if n != 1 {
			t.Errorf("first request = %d", n)
		}
	case <-time.After(30 * time.Second):
		cancel()
		close(release)
		<-done
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case <-done:
		t.Error("returned before running request ended")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("run did not finish")
	}
	select {
	case n := <-started:
		t.Errorf("queued request %d started", n)
	default:
	}
	index, err := os.ReadFile(filepath.Join(e.Config.Worktree, e.rel("draft-1.index.md")))
	if err != nil || !strings.Contains(string(index), "request=2 part=critic chair=one failed=not started:") {
		t.Fatalf("index %s: %v", index, err)
	}
}

func TestCallsReportRepliesInRequestOrderWhenTheyFinishInReverse(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 2, Parallel: 2, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "x", Address: "one"}, {Provider: "p", Profile: "x", Address: "two"}}
	second := make(chan struct{})
	var resumed string
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		if s.Request > 0 {
			if s.Request == 1 {
				select {
				case <-second:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			f.write(s.ReplyPath, "reply")
			if s.Request == 2 {
				close(second)
			}
			return nil
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"1\"},{\"part\":\"critic\",\"brief\":\"2\"}]\n```")
		} else {
			resumed = s.Prompt
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
		return nil
	}}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("result %+v", result)
	}
	first, last := strings.Index(resumed, "critic one reply:"), strings.Index(resumed, "critic two reply:")
	if first < 0 || last < first {
		t.Fatalf("prompt %s", resumed)
	}
	index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(index)), "\n")
	if len(lines) != 4 || !strings.Contains(lines[2], "request=1 ") || !strings.Contains(lines[3], "request=2 ") || !strings.Contains(lines[2], "duration=") || !strings.Contains(lines[3], "duration=") {
		t.Fatalf("index %s", index)
	}
}

func TestAReplacedCalledChairReceivesItsBorrowedPart(t *testing.T) {
	e, f := otherScoreEngine(t)
	path := ".claude/agents/critic.md"
	native := Chair{Provider: "claude_code", Profile: "native", Address: "s.critic@e", NativeAgent: "critic", Manifest: &NativeManifest{Entries: []NativeManifestEntry{{Path: []byte(path), SHA256: "hash"}}}}
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh, From: path, FromSHA256: "hash", Prompt: map[string]string{"": "borrowed body"}})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 1, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{native}
	e.Fallback = &SeatFallback{Current: func(c Chair) Chair {
		if c.Address == native.Address {
			c.NativeAgent = ""
			c.Manifest = nil
			c.Provider = "codex"
		}
		return c
	}}
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			f.write(s.ReplyPath, "critique")
		} else if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	result, err := e.Run(context.Background())
	if err != nil || result.Outcome != Approved {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	found := false
	for _, step := range f.steps {
		if step.Request > 0 {
			found = true
			if step.Chair.Provider != "codex" || !strings.Contains(step.Prompt, "borrowed body") || !strings.Contains(step.Prompt, borrowedEndLine(path)) {
				t.Fatalf("step=%+v", step)
			}
		}
	}
	if !found {
		t.Fatal("no request")
	}
}

func TestAReplacedCallsLeadKeepsThePreambleAndBorrowedPartBeforeTheContract(t *testing.T) {
	e, f := otherScoreEngine(t)
	path := ".claude/agents/demo.md"
	native := Chair{Provider: "claude_code", Profile: "native", Address: "s.lead@e", NativeAgent: "demo", Manifest: &NativeManifest{Entries: []NativeManifestEntry{{Path: []byte(path), SHA256: "hash"}}}}
	e.Score.Parts[0].From = path
	e.Score.Parts[0].FromSHA256 = "hash"
	e.Score.Parts[0].Prompt["draft"] = "borrowed body"
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 1, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["drafter"] = []Chair{native}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "critic"}}
	current := native
	e.Fallback = &SeatFallback{On: true, Watched: func(addr string) ([]string, bool) { return []string{"codex"}, addr == native.Address }, Current: func(c Chair) Chair {
		if c.Address == native.Address {
			return current
		}
		return c
	}, Seat: func(_ context.Context, c Chair, _ string) (Seat, error) {
		if c.NativeAgent != "" {
			return Seat{}, fmt.Errorf("boot failed")
		}
		return Seat{TerminalID: "seat"}, nil
	}, Next: func(_ context.Context, _ *ProviderStop, _ FallbackPoint) (Chair, error) {
		current = ordinaryChair(native)
		current.Provider = "codex"
		return current, nil
	}}
	f.actions["draft"] = func(s Step) { f.write(s.ReplyPath, "```km-requests\n[]\n```") }
	result, err := e.Run(context.Background())
	if err != nil || result.Outcome != Approved {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	for _, step := range f.steps {
		if step.Name == "draft" {
			p := step.Prompt
			b := strings.Index(p, "borrowed body")
			i := strings.Index(p, "Request index:")
			if !strings.HasPrefix(p, "You replace the lead") || b < 0 || i < b || !strings.Contains(p, "km-requests") {
				t.Fatalf("prompt=%s", p)
			}
			return
		}
	}
	t.Fatal("no draft")
}
