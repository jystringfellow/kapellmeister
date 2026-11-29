package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jystringfellow/kapellmeister/internal/cao"
)

func fallbackEngine(t *testing.T) (*Engine, *fakeStepper, Step, *int) {
	t.Helper()
	e, f, _ := newEngine(t, passing)
	if err := PrepareRunDir(e.Config.Worktree, e.Config.RunID); err != nil {
		t.Fatal(err)
	}
	s := Step{Name: "implement", Round: 1, Chair: Chair{Address: "work.lead@test", Provider: "first", Profile: "a"}, ReplyPath: e.rel("fallback.md"), Prompt: "Do the work"}
	current := s.Chair
	next := 0
	e.Fallback = &SeatFallback{On: true, Watched: func(string) ([]string, bool) { return []string{"second"}, true }, Current: func(c Chair) Chair {
		if c.Address == current.Address {
			return current
		}
		return c
	}, Next: func(_ context.Context, stop *ProviderStop, p FallbackPoint) (Chair, error) {
		next++
		current.Provider = "second"
		current.Profile = "b"
		return current, nil
	}, Seat: func(context.Context, Chair, string) (Seat, error) { return Seat{TerminalID: "watched"}, nil }}
	e.Watcher = &fakeWatcher{terminals: []WatchedTerminal{{ID: "watched", Status: "idle"}}, screens: map[string]string{"watched": "Usage limit reached"}}
	f.actions["implement"] = func(s Step) {
		if s.Chair.Provider == "second" {
			f.write(s.ReplyPath, "done")
		}
	}
	f.errFor = func(s Step) error {
		if s.Chair.Provider == "first" {
			return errors.New("turn failed")
		}
		return nil
	}
	return e, f, s, &next
}

func TestAStoppedTurnReplaysOnTheNextAgentAndKeepsItsSeat(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	if *next != 1 || len(f.steps) != 2 || f.steps[1].Chair.Provider != "second" {
		t.Fatalf("next=%d steps=%+v", *next, f.steps)
	}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	if f.steps[2].Chair.Provider != "second" {
		t.Fatal("replacement did not persist")
	}
}
func TestASeatCallThatTimesOutFallsBackWithoutRetrying(t *testing.T) {
	e, _, s, next := fallbackEngine(t)
	seats := 0
	e.Fallback.Seat = func(_ context.Context, c Chair, _ string) (Seat, error) {
		seats++
		if c.Provider == "first" {
			return Seat{}, context.DeadlineExceeded
		}
		return Seat{TerminalID: "watched"}, nil
	}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	if seats != 2 || *next != 1 {
		t.Fatalf("seats=%d next=%d", seats, *next)
	}
}
func TestACAOErrorBeforeTheFirstCueFallsBack(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	f.errFor = func(s Step) error {
		if s.Chair.Provider == "first" {
			return reuseRefusedError{&cao.HTTPError{Status: 400, Body: "bad terminal"}}
		}
		return nil
	}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	if *next != 1 {
		t.Fatal("no fallback")
	}
}
func TestAProcessingPaneAndOrdinaryFailuresNeverFallBack(t *testing.T) {
	for _, kind := range []string{"processing", "no signal", "cancelled", "refused"} {
		t.Run(kind, func(t *testing.T) {
			e, f, s, next := fallbackEngine(t)
			switch kind {
			case "processing":
				e.Watcher.(*fakeWatcher).terminals[0].Status = "processing"
			case "no signal":
				e.Watcher.(*fakeWatcher).screens["watched"] = "still working"
			case "refused":
				f.errFor = func(Step) error { return replyRefused{errors.New("bad reply")} }
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if kind == "cancelled" {
				cancel()
			}
			_, err := e.replayStep(ctx, s, true, false)
			if err == nil || *next != 0 {
				t.Fatalf("err=%v next=%d", err, *next)
			}
		})
	}
}
func TestWithSeatFallbackOffTheFailureNamesTheProviderTextAndLaterAgents(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	e.Fallback.On = false
	e.Watcher.(*fakeWatcher).terminals[0].ID = "t1"
	e.Watcher.(*fakeWatcher).screens["t1"] = "Usage limit reached"
	_, err := e.replayStep(context.Background(), s, true, false)
	if err == nil || !strings.Contains(err.Error(), "seat_fallback is off") || !strings.Contains(err.Error(), "Usage limit reached") || !strings.Contains(err.Error(), "second") || *next != 0 || len(f.steps) != 1 {
		t.Fatalf("err=%v next=%d steps=%d", err, *next, len(f.steps))
	}
}
func TestAStoppedEditingTurnRestoresTheIndexAndKeepsPartialWork(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	f.write("original.txt", "before")
	if err := e.git("add", "original.txt"); err != nil {
		t.Fatal(err)
	}
	before := snapshotGit(t, e, "diff", "--cached")
	f.actions["implement"] = func(s Step) {
		if s.Chair.Provider == "first" {
			f.write("original.txt", "partial")
			f.write("extra.txt", "partial")
			_ = e.git("add", "--all")
		} else {
			if got := readRel(t, e, "original.txt"); got != "before" {
				t.Fatalf("mixed partial work: %q", got)
			}
			if _, err := os.Stat(filepath.Join(e.Config.Worktree, "extra.txt")); !os.IsNotExist(err) {
				t.Fatal("extra path survived")
			}
			if got := snapshotGit(t, e, "diff", "--cached"); got != before {
				t.Fatal("index not restored")
			}
			f.write(s.ReplyPath, "done")
		}
	}
	saved := ""
	old := e.Fallback.Next
	e.Fallback.Next = func(ctx context.Context, stop *ProviderStop, p FallbackPoint) (Chair, error) {
		saved = p.Saved
		return old(ctx, stop, p)
	}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	if saved == "" {
		t.Fatal("no saved partial work")
	}
	defer os.RemoveAll(saved)
	if _, err := os.Stat(filepath.Join(saved, "snapshot.json")); err != nil {
		t.Fatal(err)
	}
}

func TestTheBlockerPollCutsOnlyAfterTwoMatchingIdleScreensAndNoReply(t *testing.T) {
	for _, kind := range []string{"idle", "processing", "reply", "changed"} {
		t.Run(kind, func(t *testing.T) {
			e, f, s, _ := fallbackEngine(t)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			s.stopCancel = cancel
			s.ReuseTerminal = "watched"
			s.Label = "label"
			w := e.Watcher.(*fakeWatcher)
			w.terminals[0].Description = s.Label
			if kind == "processing" {
				w.terminals[0].Status = "processing"
			}
			if kind == "reply" {
				f.write(s.ReplyPath, "accepted reply")
			}
			finish := e.watchStep(s)
			defer finish()
			e.pollBlockers(ctx)
			if ctx.Err() != nil {
				t.Fatal("cut on first poll")
			}
			if kind == "changed" {
				w.screens["watched"] = "Credit balance is too low"
			}
			e.pollBlockers(ctx)
			if (stopped(context.Cause(ctx)) != nil) != (kind == "idle") {
				t.Fatalf("cause=%v", context.Cause(ctx))
			}
		})
	}
}
func TestOnlyTheStoppedReviewerReplaysAndItsChangesAreRestored(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	s.Name = "review"
	other := s
	other.Chair = Chair{Address: "other", Provider: "good", Profile: "review"}
	other.ReplyPath = e.rel("other.md")
	old := e.Fallback.Watched
	e.Fallback.Watched = func(addr string) ([]string, bool) {
		if addr == "other" {
			return nil, false
		}
		return old(addr)
	}
	var callsMu sync.Mutex
	calls := map[string]int{}
	f.actions["review"] = func(s Step) {
		callsMu.Lock()
		calls[s.Chair.Provider]++
		callsMu.Unlock()
		if s.Chair.Provider == "first" {
			f.write("damage", "partial")
		} else {
			if _, err := os.Stat(filepath.Join(f.dir, "damage")); !os.IsNotExist(err) {
				t.Fatal("partial work survived")
			}
			f.write(s.ReplyPath, "APPROVE")
		}
	}
	// Run each reviewer separately here; the batch test below verifies mixed success.
	errs, err := e.readOnlySteps(context.Background(), []Step{s})
	if err != nil || errs[0] != nil {
		t.Fatalf("errs=%v err=%v", errs, err)
	}
	errs, err = e.readOnlySteps(context.Background(), []Step{s, other})
	if err != nil || errs[0] != nil || errs[1] != nil {
		t.Fatalf("errs=%v err=%v", errs, err)
	}
	if calls["first"] != 1 || calls["good"] != 1 {
		t.Fatalf("calls=%v", calls)
	}
}

type unreleasableStepper struct{ *fakeStepper }

func (f unreleasableStepper) Release(context.Context, string) error {
	return errors.New("delete refused")
}
func TestAnEditingTurnWhoseTerminalCannotBeEndedIsNotReplayed(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	defer e.cleanupSnapshot()
	e.Stepper = unreleasableStepper{f}
	_, err := e.replayStep(context.Background(), s, true, false)
	if err == nil || !strings.Contains(err.Error(), "could not be ended") || *next != 0 || len(f.steps) != 1 {
		t.Fatalf("err=%v next=%d", err, *next)
	}
}
func TestACommittingLeadWhoseHEADMovedFailsInsteadOfReplaying(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	defer e.cleanupSnapshot()
	after := ""
	f.actions["implement"] = func(Step) { after = commitFile(t, e, "committed") }
	_, err := e.replayStep(context.Background(), s, true, true)
	head, _ := e.headState()
	if err == nil || !strings.Contains(err.Error(), "HEAD moved during the cut-off turn") || *next != 0 || head.Commit != after {
		t.Fatalf("err=%v next=%d head=%+v", err, *next, head)
	}
}
func TestAReplacementOfAResumePartStartsFreshAndRecordsLostConversation(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	old := e.Fallback.Next
	lost := false
	e.Fallback.Next = func(ctx context.Context, stop *ProviderStop, p FallbackPoint) (Chair, error) {
		lost = p.MemoryLost
		return old(ctx, stop, p)
	}
	_, err := e.replayStep(context.Background(), s, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !lost || len(f.steps) != 2 || f.steps[1].Memory != "fresh" || !strings.Contains(f.steps[1].MemoryReason, "earlier conversation is lost") {
		t.Fatalf("lost=%v steps=%+v", lost, f.steps)
	}
}
func TestASeatFailureWithSeatFallbackOffAndAChairWithoutLaterAgentsFailAsToday(t *testing.T) {
	for _, off := range []bool{false, true} {
		t.Run(fmt.Sprint(off), func(t *testing.T) {
			e, _, s, next := fallbackEngine(t)
			seats := 0
			e.Fallback.Seat = func(context.Context, Chair, string) (Seat, error) { seats++; return Seat{}, errors.New("boot failure") }
			if off {
				e.Fallback.On = false
			} else {
				e.Fallback.Watched = func(string) ([]string, bool) { return nil, false }
			}
			_, err := e.replayStep(context.Background(), s, true, false)
			if err == nil || seats != 0 || *next != 0 || strings.Contains(err.Error(), "stopped serving") {
				t.Fatalf("err=%v seats=%d next=%d", err, seats, *next)
			}
		})
	}
}
func TestAMissingReplyWithAProviderStopSkipsTheNudge(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	f.errFor = nil
	_, err := e.replayStep(context.Background(), s, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.steps) != 2 || strings.Contains(f.steps[1].Name, "nudge") {
		t.Fatalf("steps=%+v", f.steps)
	}
}
func TestAReplacementLeadReadsEarlierTurnsAndAcceptedRepliesWithoutResettingTheTurn(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	e.Score = Score{Parts: []Part{{Name: "lead", Memory: MemoryResume}, {Name: "critic"}}, Steps: []ScoreStep{{Name: "draft", Part: "lead", Kind: KindProduce, Calls: []string{"critic"}, Turns: 3, Exits: []Exit{{Name: "done", To: Approved}}}}}
	e.Config.Chairs.Parts = map[string][]Chair{"lead": {s.Chair}, "critic": {{Address: "other", Provider: "good", Profile: "critic"}}}
	e.Fallback.Watched = func(addr string) ([]string, bool) { return []string{"second"}, addr == s.Chair.Address }
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			f.write(s.ReplyPath, "accepted")
			return
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
			return
		}
		if s.Chair.Provider == "first" {
			return
		}
		for _, want := range []string{"stopped serving at turn 2", "draft-1.index.md", "earlier turn files", "draft.turn-1-1.md", "accepted replies", "draft.turn-1.request-1-1.md"} {
			if !strings.Contains(s.Prompt, want) {
				t.Errorf("missing %q: %s", want, s.Prompt)
			}
		}
		f.write(s.ReplyPath, "```km-requests\n[]\n```")
	}
	f.errFor = func(s Step) error {
		if s.Request == 0 && s.Turn == 2 && s.Chair.Provider == "first" {
			return errors.New("cut off")
		}
		return nil
	}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("%+v", result)
	}
	if len(f.steps) != 4 || f.steps[3].Turn != 2 {
		t.Fatalf("steps=%+v", f.steps)
	}
}
func TestAStoppedRequestReplaysWithTheSameBriefAndClearedReplyUnderItsGuard(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	e.Score = Score{Parts: []Part{{Name: "lead"}, {Name: "critic"}}, Steps: []ScoreStep{{Name: "draft", Part: "lead", Kind: KindProduce, Calls: []string{"critic"}, Parallel: 1, Turns: 2, Exits: []Exit{{Name: "done", To: Approved}}}}}
	e.Config.Chairs.Parts = map[string][]Chair{"critic": {s.Chair}, "lead": {{Address: "other", Provider: "good", Profile: "lead"}}}
	e.Fallback.Watched = func(addr string) ([]string, bool) { return []string{"second"}, addr == s.Chair.Address }
	var brief, path string
	f.actions["draft"] = func(s Step) {
		if s.Request == 0 {
			if s.Turn == 1 {
				f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect carefully\"}]\n```")
			} else {
				f.write(s.ReplyPath, "```km-requests\n[]\n```")
			}
			return
		}
		if s.Chair.Provider == "first" {
			brief, path = s.Prompt, s.ReplyPath
			f.write("damage", "bad")
			f.write(s.ReplyPath, "partial")
			return
		}
		if s.Prompt != brief || s.ReplyPath != path {
			t.Fatal("request inputs changed")
		}
		if _, err := os.Stat(filepath.Join(f.dir, path)); !os.IsNotExist(err) {
			t.Fatal("reply was not cleared")
		}
		if _, err := os.Stat(filepath.Join(f.dir, "damage")); !os.IsNotExist(err) {
			t.Fatal("request guard did not restore")
		}
		f.write(s.ReplyPath, "accepted")
	}
	f.errFor = func(s Step) error {
		if s.Request > 0 && s.Chair.Provider == "first" {
			return errors.New("cut off")
		}
		return nil
	}
	result := run(t, e)
	if result.Outcome != Approved {
		t.Fatalf("%+v", result)
	}
	index := readRel(t, e, ".kapellmeister/runs/r1/draft-1.index.md")
	if strings.Count(index, " reply=") != 1 || strings.Contains(index, " failed=") {
		t.Fatal(index)
	}
}

type fallbackUsageMeter struct{}

func (fallbackUsageMeter) Open(_ context.Context, s Step) (func() Usage, error) {
	return func() Usage {
		tokens := Tokens{InputTokens: 100, OutputTokens: 10}
		if s.Chair.Provider == "second" {
			tokens.InputTokens = 200
		}
		return Usage{Known: true, Tokens: &tokens, Models: map[string]Tokens{s.Chair.Provider: tokens}}
	}, nil
}
func TestUsageGoesToTheProviderThatPlayedEachTurn(t *testing.T) {
	e, _, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	e.Meter = fallbackUsageMeter{}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(e.Records.(*bytes.Buffer).Bytes()))
	seen := map[string]int64{}
	for dec.More() {
		var rec Record
		if err := dec.Decode(&rec); err != nil {
			t.Fatal(err)
		}
		if rec.Usage != nil {
			seen[rec.Chair.Provider] += rec.Usage.InputTokens
			if _, ok := rec.Usage.Models[rec.Chair.Provider]; !ok {
				t.Fatal(rec)
			}
		}
	}
	if seen["first"] != 100 || seen["second"] != 200 {
		t.Fatal(seen)
	}
}
func TestTheBlockerPollEndsAStuckAttemptAndRecordsTheProviderMessage(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	defer e.cleanupSnapshot()
	f.contextActions = map[string]func(context.Context, Step) error{"implement": func(ctx context.Context, step Step) error {
		if step.Chair.Provider == "second" {
			f.write(step.ReplyPath, "done")
			return nil
		}
		e.pollBlockers(ctx)
		if ctx.Err() != nil {
			t.Fatal("cancelled after one poll")
		}
		e.pollBlockers(ctx)
		return ctx.Err()
	}}
	out, err := e.replayStep(context.Background(), s, true, false)
	if err != nil || out.TerminalID == "" || *next != 1 {
		t.Fatalf("out=%+v err=%v next=%d", out, err, *next)
	}
	records := e.Records.(*bytes.Buffer).String()
	if strings.Contains(records, "context canceled") || !strings.Contains(records, "Usage limit reached") {
		t.Fatal(records)
	}
}

func TestAnUnchangedReviewBatchReplaysOnlyItsStoppedChair(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	s.Name = "review"
	other := s
	other.Chair = Chair{Provider: "good", Profile: "b", Address: "other"}
	other.ReplyPath = e.rel("other.md")
	e.Fallback.Watched = func(addr string) ([]string, bool) { return []string{"second"}, addr == s.Chair.Address }
	var mu sync.Mutex
	counts := map[string]int{}
	f.actions["review"] = func(s Step) {
		mu.Lock()
		counts[s.Chair.Provider]++
		mu.Unlock()
		if s.Chair.Provider != "first" {
			f.write(s.ReplyPath, "APPROVE")
		}
	}
	errs, err := e.readOnlySteps(context.Background(), []Step{s, other})
	if err != nil || errs[0] != nil || errs[1] != nil {
		t.Fatalf("errs=%v err=%v", errs, err)
	}
	if counts["first"] != 1 || counts["second"] != 1 || counts["good"] != 1 {
		t.Fatal(counts)
	}
}
func TestAnOrdinaryMissingReplyAndItsNudgeNeverCauseFallback(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	defer e.cleanupSnapshot()
	f.errFor = nil
	e.Watcher.(*fakeWatcher).screens["watched"] = "normal terminal"
	f.actions["implement"] = func(Step) {}
	f.actions["implement-nudge"] = func(Step) {}
	_, err := e.replayStep(context.Background(), s, true, false)
	if !errors.Is(err, errNoReply) || *next != 0 || len(f.steps) != 2 || f.steps[1].Name != "implement-nudge" {
		t.Fatalf("err=%v next=%d steps=%+v", err, *next, f.steps)
	}
}
func TestAnUnwatchedNativeChairNeverFallsBackMidRun(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	e.Fallback.Current = nil
	e.Fallback.Watched = func(string) ([]string, bool) { return nil, false }
	s.Chair.NativeAgent = "native"
	_, err := e.replayStep(context.Background(), s, true, false)
	if err == nil || *next != 0 || len(f.steps) != 1 || f.steps[0].ReuseTerminal != "" {
		t.Fatalf("err=%v next=%d steps=%+v", err, *next, f.steps)
	}
}
func TestAReadOnlyGuardFailureDoesNotChangeTheSeat(t *testing.T) {
	e, f, s, next := fallbackEngine(t)
	defer e.cleanupSnapshot()
	s.Name = "review"
	f.errFor = nil
	f.actions["review"] = func(s Step) { f.write("damage", fmt.Sprint(s.Retry)); f.write(s.ReplyPath, "APPROVE") }
	_, err := e.readOnlySteps(context.Background(), []Step{s})
	if err == nil || *next != 0 {
		t.Fatalf("err=%v next=%d", err, *next)
	}
}
func TestAStoppedEditingTurnRestoresHEADBeforeReplaying(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	before, _ := e.headState()
	saved := ""
	old := e.Fallback.Next
	e.Fallback.Next = func(ctx context.Context, stop *ProviderStop, p FallbackPoint) (Chair, error) {
		saved = p.Saved
		return old(ctx, stop, p)
	}
	f.actions["implement"] = func(s Step) {
		if s.Chair.Provider == "first" {
			commitFile(t, e, "partial-commit")
			return
		}
		after, _ := e.headState()
		if after != before {
			t.Fatal("HEAD was not restored")
		}
		if _, err := os.Stat(filepath.Join(f.dir, "partial-commit")); !os.IsNotExist(err) {
			t.Fatal("committed partial work survived")
		}
		f.write(s.ReplyPath, "done")
	}
	_, err := e.replayStep(context.Background(), s, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if saved == "" {
		t.Fatal("HEAD movement was not saved")
	}
	defer os.RemoveAll(saved)
}

func TestTransientSeatErrorsUseTheUsualRetriesBeforeFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, s, next := fallbackEngine(t)
		e.Meter = fallbackUsageMeter{}
		var tries []time.Duration
		start := time.Now()
		e.Fallback.Seat = func(_ context.Context, c Chair, _ string) (Seat, error) {
			if c.Provider == "first" {
				tries = append(tries, time.Since(start))
				return Seat{}, &cao.HTTPError{Status: 503, Body: "boot unavailable"}
			}
			return Seat{TerminalID: "watched"}, nil
		}
		_, err := e.replayStep(context.Background(), s, false, false)
		if err != nil || *next != 1 || !reflect.DeepEqual(tries, []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second}) {
			t.Fatalf("err=%v next=%d tries=%v", err, *next, tries)
		}
		dec := json.NewDecoder(bytes.NewReader(e.Records.(*bytes.Buffer).Bytes()))
		var cut Record
		if err := dec.Decode(&cut); err != nil {
			t.Fatal(err)
		}
		if cut.Usage != nil || !strings.Contains(cut.Error, "boot error: boot unavailable") && !strings.Contains(cut.Error, "boot unavailable") {
			t.Fatalf("boot record=%+v", cut)
		}
	})
}

type interruptedWatcher struct {
	*fakeWatcher
	fail bool
}

func (w *interruptedWatcher) Terminals(ctx context.Context) ([]WatchedTerminal, error) {
	if w.fail {
		return nil, errors.New("listing failed")
	}
	return w.fakeWatcher.Terminals(ctx)
}
func TestAFailedListingBreaksTheSequenceOfProviderStopPolls(t *testing.T) {
	e, _, s, _ := fallbackEngine(t)
	w := &interruptedWatcher{fakeWatcher: e.Watcher.(*fakeWatcher)}
	e.Watcher = w
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	s.stopCancel = cancel
	s.ReuseTerminal = "watched"
	finish := e.watchStep(s)
	defer finish()
	e.pollBlockers(ctx)
	w.fail = true
	e.pollBlockers(ctx)
	w.fail = false
	e.pollBlockers(ctx)
	if ctx.Err() != nil {
		t.Fatal("listing failure did not break consecutive matches")
	}
	e.pollBlockers(ctx)
	if stopped(context.Cause(ctx)) == nil {
		t.Fatal("two fresh matches did not cut the turn")
	}
}

func TestAGuardAfterFallbackNamesTheProviderThatActuallyReplayed(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	s.Name = "review"
	f.actions["review"] = func(s Step) {
		if s.Chair.Provider == "second" {
			f.write("damage", fmt.Sprint(s.Retry))
			f.write(s.ReplyPath, "APPROVE")
		}
	}
	_, err := e.readOnlySteps(context.Background(), []Step{s})
	if err == nil || !strings.Contains(err.Error(), "review chair second:b modified") {
		t.Fatalf("err=%v", err)
	}
}

func TestANonTransientSeatErrorIsRetriedOnceBeforeFallingBack(t *testing.T) {
	e, _, s, next := fallbackEngine(t)
	tries := 0
	e.Fallback.Seat = func(_ context.Context, c Chair, _ string) (Seat, error) {
		if c.Provider == "first" {
			tries++
			return Seat{}, errors.New("boot failure")
		}
		return Seat{TerminalID: "watched"}, nil
	}
	_, err := e.replayStep(context.Background(), s, false, false)
	if err != nil || tries != 2 || *next != 1 {
		t.Fatalf("err=%v tries=%d next=%d", err, tries, *next)
	}
}

func TestASeatThatSucceedsOnItsRetryDoesNotFallBack(t *testing.T) {
	e, _, s, next := fallbackEngine(t)
	tries := 0
	e.Fallback.Seat = func(_ context.Context, c Chair, _ string) (Seat, error) {
		tries++
		if tries == 1 {
			return Seat{}, errors.New("boot failure")
		}
		return Seat{TerminalID: "watched"}, nil
	}
	_, err := e.seatForTurn(context.Background(), s)
	if err != nil || tries != 2 || *next != 0 {
		t.Fatalf("err=%v tries=%d next=%d", err, tries, *next)
	}
}

func TestNoSavedCopyIsLeftWhenNoReplacementIsFound(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	var saved string
	e.Fallback.Next = func(_ context.Context, _ *ProviderStop, p FallbackPoint) (Chair, error) {
		saved = p.Saved
		return Chair{}, errors.New("exhausted")
	}
	f.actions["implement"] = func(s Step) { f.write("partial-work", "work") }
	_, err := e.replayStep(context.Background(), s, true, false)
	if err == nil || saved == "" {
		t.Fatalf("err=%v saved=%q", err, saved)
	}
	if _, err := os.Stat(saved); !os.IsNotExist(err) {
		t.Fatalf("saved copy remains: %s (%v)", saved, err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "partial-work")); err != nil {
		t.Fatal(err)
	}
}

func TestSavingPartialWorkLeavesTheRunSnapshotRecord(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	snapshot, err := e.takeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	old := e.Fallback.Next
	e.Fallback.Next = func(ctx context.Context, stop *ProviderStop, p FallbackPoint) (Chair, error) {
		data, err := os.ReadFile(filepath.Join(e.Config.Worktree, e.rel("snapshot.json")))
		if err != nil {
			t.Fatal(err)
		}
		var record struct{ Directory, Tree string }
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		if record.Tree != snapshot.Tree {
			t.Errorf("snapshot tree changed: %s != %s", record.Tree, snapshot.Tree)
		}
		if record.Directory == p.Saved {
			t.Errorf("run snapshot overwritten with %s", p.Saved)
		}
		defer os.RemoveAll(p.Saved)
		return old(ctx, stop, p)
	}
	f.actions["implement"] = func(s Step) {
		if s.Chair.Provider == "first" {
			f.write("partial-work", "work")
		} else {
			f.write(s.ReplyPath, "done")
		}
	}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
}

func TestARestoreBeforeAFallbackReplayIsReportedAndLeavesTheGuardRetry(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	var progress bytes.Buffer
	e.Progress = &progress
	s.Name = "review"
	f.actions["review"] = func(s Step) {
		if s.Chair.Provider == "first" {
			f.write("damage", "partial")
		} else if s.Retry == 0 {
			f.write("stray", "change")
		}
		if s.Chair.Provider == "second" {
			f.write(s.ReplyPath, "APPROVE")
		}
	}
	_, err := e.readOnlySteps(context.Background(), []Step{s})
	if err != nil {
		t.Fatal(err)
	}
	if len(e.restores) != 2 || e.restores[0].Outcome != "replayed" || e.restores[1].Outcome != "retried" {
		t.Fatalf("restores=%+v", e.restores)
	}
	if !strings.Contains(strings.Join(e.restores[0].Chairs, ","), "first:a") || !strings.Contains(strings.Join(e.restores[0].Paths, ","), "damage") || !strings.Contains(progress.String(), "first:a") || !strings.Contains(progress.String(), "damage") {
		t.Fatalf("restore=%+v progress=%s", e.restores[0], progress.String())
	}
	records := restoreRecords(t, e.Records.(*bytes.Buffer))
	if len(records) != 2 || !records[0].TreeChanged || !records[0].Restored || !strings.Contains(records[0].Detail, "first:a") {
		t.Fatalf("records=%+v", records)
	}

}

func TestARestoreFailureWithNothingSavedNamesNoSavedDirectory(t *testing.T) {
	e, _, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	old := e.Fallback.Next
	e.Fallback.Next = func(ctx context.Context, stop *ProviderStop, p FallbackPoint) (Chair, error) {
		ref, err := e.gitOutput("symbolic-ref", "-q", "HEAD")
		if err != nil {
			ref = "HEAD"
		}
		ref = strings.TrimSpace(ref)
		path, err := e.gitOutput("rev-parse", "--git-path", ref+".lock")
		if err != nil {
			t.Fatal(err)
		}
		path = strings.TrimSpace(path)
		if !filepath.IsAbs(path) {
			path = filepath.Join(e.Config.Worktree, path)
		}
		if err := os.WriteFile(path, []byte("lock"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(path) })
		return old(ctx, stop, p)
	}
	_, err := e.replayStep(context.Background(), s, true, false)
	if err == nil || strings.Contains(err.Error(), "partial work saved") {
		t.Fatalf("err=%v", err)
	}
}

func TestAMixedReadOnlyBatchDoesNotBlameAReplacementThatHasNotPlayed(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	s.Name = "review"
	good := s
	good.Chair = Chair{Address: "other@test", Provider: "good", Profile: "c"}
	good.ReplyPath = e.rel("good.md")
	e.Fallback.Watched = func(addr string) ([]string, bool) { return []string{"second"}, addr == s.Chair.Address }
	f.actions["review"] = func(step Step) {
		if step.Chair.Provider == "first" {
			f.write("damage", "x")
		} else {
			f.write(step.ReplyPath, "APPROVE")
		}
	}
	_, _ = e.readOnlySteps(context.Background(), []Step{s, good})
	if len(e.restores) == 0 || !strings.Contains(strings.Join(e.restores[0].Chairs, ","), "first:a") || strings.Contains(strings.Join(e.restores[0].Chairs, ","), "second:b") || !strings.Contains(strings.Join(e.restores[0].Chairs, ","), "good:c") {
		t.Fatalf("restores=%+v", e.restores)
	}
}
func TestAHeadMoveByAReplayedChairNamesTheReplacement(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	s.Name = "review"
	f.actions["review"] = func(step Step) {
		if step.Chair.Provider == "second" {
			commitFile(t, e, "damage")
		}
	}
	f.errFor = func(Step) error { return errors.New("cut") }
	_, err := e.readOnlySteps(context.Background(), []Step{s})
	if err == nil || !strings.Contains(err.Error(), "second:b") || !strings.Contains(err.Error(), "HEAD moved") {
		t.Fatalf("err=%v", err)
	}
}

func TestAChangedNativeDefinitionNeverTriggersFallback(t *testing.T) {
	e, _, s, next := fallbackEngine(t)
	seats := 0
	e.Fallback.Seat = func(context.Context, Chair, string) (Seat, error) { seats++; return Seat{}, ErrNativeDefinition }
	_, err := e.replayStep(context.Background(), s, true, false)
	if !errors.Is(err, ErrNativeDefinition) || seats != 1 || *next != 0 {
		t.Fatalf("err=%v seats=%d next=%d", err, seats, *next)
	}
}

func TestANativeReplacementReceivesTheBorrowedPartOnReplayAndLaterSteps(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	from := ".claude/agents/demo.md"
	source := scoreFileSource(t)
	source.Worktree = t.TempDir()
	scoreFileGit(t, source.Worktree, "init", "-q")
	scoreFileWrite(t, source.Home, "scores/small.toml", strings.Replace(smallScoreFile, "memory = \"fresh\"", "memory = \"fresh\"\nfrom = \""+from+"\"", 1))
	scoreFileWrite(t, source.Worktree, from, "---\ntools: Read\nmodel: example\n---\nborrowed body\n")
	scoreFileGit(t, source.Worktree, "add", ".")
	scoreFileGit(t, source.Worktree, "commit", "-qm", "fixture")
	loaded, err := LoadScore("small", source)
	if err != nil {
		t.Fatal(err)
	}
	e.Score = loaded.Score
	part, ok := e.Score.Part("drafter")
	if !ok {
		t.Fatal("missing part")
	}
	chair := Chair{Address: s.Chair.Address, Provider: "first", Profile: "a", NativeAgent: "demo", Manifest: &NativeManifest{Entries: []NativeManifestEntry{{Path: []byte(from), SHA256: part.FromSHA256}}}}
	spec := ScoreStep{Name: "draft", Part: "drafter", Kind: KindProduce, Writes: "reply"}
	s.Chair = chair
	s.Prompt = e.brief(spec, handoff{}, s.ReplyPath, chair)
	s.replacementPrompt = e.replacementBrief(spec, handoff{}, s.ReplyPath, chair)
	if strings.Contains(s.Prompt, "borrowed body") || !strings.Contains(s.replacementPrompt, "borrowed body") {
		t.Fatalf("native=%q replacement=%q", s.Prompt, s.replacementPrompt)
	}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	if len(f.steps) != 3 || !strings.Contains(f.steps[1].Prompt, "Instructions from "+from+" follow, quoted as written:") || !strings.Contains(f.steps[1].Prompt, borrowedEndLine(from)) || strings.Contains(f.steps[1].Prompt, "tools: Read") || strings.Contains(f.steps[1].Prompt, "model: example") || !strings.Contains(f.steps[1].Prompt, "borrowed body") || !strings.Contains(f.steps[2].Prompt, "borrowed body") {
		t.Fatalf("steps = %+v", f.steps)
	}
}

func TestAReplacedReviewerReceivesBorrowedTextAndTheReadOnlyRetryInstruction(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	s.Name = "review"
	s.Chair.NativeAgent = "demo"
	s.Prompt = "native prompt"
	s.replacementPrompt = "borrowed body"
	e.Fallback.Current = func(c Chair) Chair { c.NativeAgent = ""; c.Provider = "second"; return c }
	f.errFor = nil
	f.actions["review"] = func(step Step) {
		if step.Retry == 0 {
			f.write("damage", "edited")
		}
		f.write(step.ReplyPath, "APPROVE")
	}
	_, err := e.readOnlySteps(context.Background(), []Step{s})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.steps) != 2 || !strings.Contains(f.steps[1].Prompt, "borrowed body") || !strings.Contains(f.steps[1].Prompt, readOnlyRetryPrompt(RunDirRel(e.Config.RunID))) {
		t.Fatalf("steps=%+v", f.steps)
	}
}

func TestAParallelReviewReplacementReceivesTheBorrowedPart(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	from := ".claude/agents/demo.md"
	native := Chair{Address: s.Chair.Address, Provider: "first", Profile: "a", NativeAgent: "demo", Manifest: &NativeManifest{Entries: []NativeManifestEntry{{Path: []byte(from), SHA256: "hash"}}}}
	spec := ScoreStep{Name: "review", Part: "writer", Kind: KindReview, Writes: "reply"}
	e.Score = Score{Name: "custom", Steps: []ScoreStep{spec}, Parts: []Part{{Name: "writer", From: from, FromSHA256: "hash", Prompt: map[string]string{"review": "borrowed body"}}}}
	e.Config.Chairs.Parts = map[string][]Chair{"writer": {native}}
	e.Fallback.Current = func(c Chair) Chair { c.NativeAgent = ""; c.Manifest = nil; c.Provider = "second"; return c }
	f.errFor = nil
	f.actions["review"] = func(step Step) { f.write(step.ReplyPath, "APPROVE") }
	_, err := e.parallelReplies(context.Background(), spec, 1, handoff{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.steps) != 1 || !strings.Contains(f.steps[0].Prompt, "borrowed body") || !strings.Contains(f.steps[0].Prompt, borrowedEndLine(from)) {
		t.Fatalf("steps=%+v", f.steps)
	}
}

func TestANativeDropAttributesUsageToTheReplacementProvider(t *testing.T) {
	e, f, s, _ := fallbackEngine(t)
	defer e.cleanupSnapshot()
	f.errFor = func(s Step) error {
		if s.Chair.Provider == "claude_code" {
			return errors.New("turn failed")
		}
		return nil
	}
	s.Chair.NativeAgent = "demo"
	s.Chair.Provider = "claude_code"
	current := s.Chair
	e.Meter = fallbackUsageMeter{}
	e.Fallback.Current = func(c Chair) Chair {
		if c.Address == current.Address {
			return current
		}
		return c
	}
	e.Fallback.Next = func(context.Context, *ProviderStop, FallbackPoint) (Chair, error) {
		current = ordinaryChair(current)
		current.Provider = "second"
		return current, nil
	}
	if _, err := e.replayStep(context.Background(), s, true, false); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int64{}
	dec := json.NewDecoder(bytes.NewReader(e.Records.(*bytes.Buffer).Bytes()))
	for dec.More() {
		var rec Record
		if err := dec.Decode(&rec); err != nil {
			t.Fatal(err)
		}
		if rec.Usage != nil {
			seen[rec.Chair.Provider] += rec.Usage.InputTokens
		}
	}
	if seen["claude_code"] != 100 || seen["second"] != 200 {
		t.Fatal(seen)
	}
}
