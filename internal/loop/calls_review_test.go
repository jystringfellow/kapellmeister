package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type callsWriter func([]byte) (int, error)

func (w callsWriter) Write(p []byte) (int, error) { return w(p) }

func TestUnstartedCallsSkipGuardsAndReportTheCancellationSignal(t *testing.T) {
	e, _ := otherScoreEngine(t)
	dir := filepath.Join(e.Config.Worktree, "run")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join("run", "index")
	path := filepath.Join(e.Config.Worktree, kept)
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	e.Progress = callsWriter(func(p []byte) (int, error) {
		cancel(&SignalError{Signal: syscall.SIGTERM})
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(filepath.Join(path, "child"), []byte("x"), 0600); err != nil {
			t.Error(err)
		}
		return len(p), nil
	})
	var lines []string
	var indexErr error
	steps := []Step{{Name: "draft", Turn: 1, Request: 1, PartName: "critic", ReplyPath: filepath.Join("run", "reply1")}, {Name: "draft", Turn: 1, Request: 2, PartName: "critic", ReplyPath: filepath.Join("run", "reply2")}}
	_, _, err := e.playCallBatch(ctx, ScoreStep{Name: "draft", Parallel: 2}, steps, []string{"1", "2"}, []string{"one", "two"}, []string{kept}, dir, nil, headState{}, func(s string) { lines = append(lines, s) }, &indexErr)
	if !errors.Is(err, context.Canceled) || len(lines) != 4 || !strings.Contains(lines[2], "not started: interrupted by SIGTERM") {
		t.Fatalf("err %v lines %v", err, lines)
	}
}

func TestSingleParallelRequestNamesItsChairWhenRunFileRestorationFails(t *testing.T) {
	e, f, _ := callsGuardEngine(t, 1)
	e.Score.Steps[0].Parallel = 2
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			path := filepath.Join(s.Dir, e.rel("draft-1.index.md"))
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Error(err)
			}
			if err := os.WriteFile(filepath.Join(path, "child"), []byte("x"), 0600); err != nil {
				t.Error(err)
			}
			f.write(s.ReplyPath, "reply")
			return
		}
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"}]\n```")
	}
	result := run(t, e)
	if result.Outcome != Failed || !strings.Contains(result.Reason, "request 1 by critic-1") || !strings.Contains(result.Reason, "changed km's run files") {
		t.Fatalf("result %+v", result)
	}
}

func TestBatchRestoreFailureNamesAllChairsAndSavedWork(t *testing.T) {
	e, f, records := callsGuardEngine(t, 2)
	e.Score.Steps[0].Parallel = 2
	commitFiles(t, e, map[string]string{".gitignore": "*.ign\n", "tracked": "base"})
	t.Cleanup(func() {
		if e.snapshotDir != "" {
			os.RemoveAll(e.snapshotDir)
		}
	})
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			if s.Request == 1 {
				path := filepath.Join(s.Dir, "tracked")
				if err := os.Remove(path); err != nil {
					t.Error(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(filepath.Join(path, "x.ign"), []byte("x"), 0600); err != nil {
					t.Error(err)
				}
			}
			f.write(s.ReplyPath, "reply")
			return
		}
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
	}
	result := run(t, e)
	if result.Outcome != Failed || !strings.Contains(result.Reason, "critic-1") || !strings.Contains(result.Reason, "critic-2") || !strings.Contains(result.Reason, e.snapshotDir) || !strings.Contains(result.Reason, "km cannot tell which one made the change") {
		t.Fatalf("result %+v", result)
	}
	if len(result.Restores) != 1 || result.Restores[0].Outcome != "restore failed" || !result.Restores[0].Unattributed || result.Restores[0].Saved != e.snapshotDir {
		t.Fatalf("restores %+v", result.Restores)
	}
	rec := restoreRecords(t, records)
	if len(rec) != 1 || rec[0].Chair != nil || rec[0].Restored {
		t.Fatalf("records %+v", rec)
	}
}

func TestBatchReportsAnUnusableFinishedReplyAsFailedAndContinues(t *testing.T) {
	for _, kind := range []string{"remove", "directory", "symlink"} {
		for _, laterTurn := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/later-turn=%t", kind, laterTurn), func(t *testing.T) {
				e, f, _ := callsGuardEngine(t, 2)
				e.Score.Steps[0].Parallel = 4
				if laterTurn {
					e.Score.Steps[0].Turns = 3
				}
				e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "x", Address: "one"}, {Provider: "p", Profile: "x", Address: "two"}}
				target := filepath.Join(t.TempDir(), "target")
				if err := os.WriteFile(target, []byte("untouched"), 0600); err != nil {
					t.Fatal(err)
				}
				finished := make(chan struct{})
				e.Progress = callsWriter(func(p []byte) (int, error) {
					if strings.Contains(string(p), "draft turn 1 request 1 critic one: replied in ") {
						close(finished)
					}
					return len(p), nil
				})
				var resumed string
				laterPlayed := false
				f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
					if s.Request > 0 {
						if s.Turn == 1 && s.Request == 2 {
							select {
							case <-finished:
							case <-ctx.Done():
								return ctx.Err()
							}
							path := filepath.Join(s.Dir, e.rel("draft.turn-1.request-1-1.md"))
							if err := os.Remove(path); err != nil {
								t.Error(err)
							}
							switch kind {
							case "directory":
								if err := os.Mkdir(path, 0700); err != nil {
									t.Error(err)
								}
							case "symlink":
								if err := os.Symlink(target, path); err != nil {
									t.Error(err)
								}
							}
						}
						if s.Turn == 2 {
							laterPlayed = true
						}
						f.write(s.ReplyPath, "reply")
						return nil
					}
					switch {
					case s.Turn == 1:
						f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
					case s.Turn == 2:
						resumed = s.Prompt
						if laterTurn {
							f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"later\"}]\n```")
						} else {
							f.write(s.ReplyPath, "```km-requests\n[]\n```")
						}
					default:
						f.write(s.ReplyPath, "```km-requests\n[]\n```")
					}
					return nil
				}}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				result, err := e.Run(ctx)
				if err != nil || result.Outcome != Approved || laterPlayed != laterTurn {
					t.Fatalf("result %+v err %v later request played %t", result, err, laterPlayed)
				}
				const reason = "reply missing or not a regular file after batch"
				if !strings.Contains(resumed, "critic one failed: "+reason) || !strings.Contains(resumed, "critic two reply:") || strings.Contains(resumed, "draft.turn-1.request-1-1.md") || strings.Contains(resumed, target) {
					t.Errorf("previous turn results: %s", resumed)
				}
				index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
				if err != nil || !strings.Contains(string(index), "turn=1 request=1 part=critic chair=one failed="+reason+" duration=") || !strings.Contains(string(index), "turn=1 request=2 part=critic chair=two reply=") {
					t.Errorf("index %s: %v", index, err)
				}
				data, err := os.ReadFile(target)
				if err != nil || string(data) != "untouched" {
					t.Errorf("symlink target %q: %v", data, err)
				}
			})
		}
	}
}

func TestBatchRunDirectoryRemovalOrReplacementFailsNamingAllChairs(t *testing.T) {
	for _, kind := range []string{"remove", "replace"} {
		t.Run(kind, func(t *testing.T) {
			e, f, records := callsGuardEngine(t, 2)
			e.Score.Steps[0].Parallel = 2
			f.actions["draft"] = func(s Step) {
				if s.Request > 0 {
					f.write(s.ReplyPath, "reply")
					if s.Request == 2 {
						dir := filepath.Dir(filepath.Join(s.Dir, s.ReplyPath))
						if kind == "remove" {
							if err := os.RemoveAll(dir); err != nil {
								t.Error(err)
							}
						} else {
							if err := os.Rename(dir, dir+".moved"); err != nil {
								t.Error(err)
							}
							if err := os.Symlink(dir+".moved", dir); err != nil {
								t.Error(err)
							}
						}
					}
					return
				}
				f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
			}
			f.actions["draft-nudge"] = func(Step) {}
			result := run(t, e)
			if result.Outcome != Failed || !strings.Contains(result.Reason, "critic-1") || !strings.Contains(result.Reason, "critic-2") || !strings.Contains(result.Reason, "nothing restored") {
				t.Fatalf("result %+v", result)
			}
			rec := restoreRecords(t, records)
			if len(rec) != 1 || rec[0].Chair != nil || rec[0].ChairName != "" || rec[0].Restored {
				t.Fatalf("records %+v", rec)
			}
		})
	}
}

func TestBatchRunFileChangesFailEveryRequestWithoutKeepingReplies(t *testing.T) {
	e, f, _ := callsGuardEngine(t, 2)
	e.Score.Steps[0].Parallel = 2
	e.Score.Steps[0].Turns = 3
	var resumed string
	f.actions["draft"] = func(s Step) {
		switch {
		case s.Request > 0:
			if s.Turn == 1 && s.Request == 1 {
				file, err := os.OpenFile(filepath.Join(s.Dir, e.rel("draft-1.index.md")), os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Error(err)
				} else {
					file.WriteString("tampered\n")
					file.Close()
				}
			}
			if s.Turn == 2 {
				path := filepath.Join(s.Dir, e.rel("draft.turn-1.request-1-1.md"))
				if err := os.WriteFile(path, []byte("not kept"), 0644); err != nil {
					t.Error(err)
				}
			}
			f.write(s.ReplyPath, "reply")
		case s.Turn == 1:
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
		case s.Turn == 2:
			resumed = s.Prompt
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"later\"}]\n```")
		default:
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	result := run(t, e)
	if result.Outcome != Approved || strings.Count(resumed, "failed: a request in this batch changed km's run files; restored") != 2 || len(result.Restores) != 1 || !result.Restores[0].RunFiles || !result.Restores[0].Unattributed {
		t.Fatalf("result %+v prompt %s", result, resumed)
	}
	index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
	if err != nil || strings.Contains(string(index), "tampered") || strings.Count(string(index), " reply=") != 1 {
		t.Fatalf("index %s: %v", index, err)
	}
}

func TestBatchRepliesAreKeptAndRestoredWhenALaterTurnChangesThem(t *testing.T) {
	e, f, _ := callsGuardEngine(t, 2)
	e.Score.Steps[0].Parallel = 2
	e.Score.Steps[0].Turns = 3
	var resumed string
	f.actions["draft"] = func(s Step) {
		switch {
		case s.Request > 0:
			if s.Turn == 2 && s.Request == 1 {
				path := filepath.Join(s.Dir, e.rel("draft.turn-1.request-1-1.md"))
				if err := os.WriteFile(path, []byte("tampered"), 0644); err != nil {
					t.Error(err)
				}
			}
			f.write(s.ReplyPath, "original")
		case s.Turn < 3:
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
		default:
			resumed = s.Prompt
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	result := run(t, e)
	data, err := os.ReadFile(filepath.Join(result.RunDir, "draft.turn-1.request-1-1.md"))
	if result.Outcome != Approved || err != nil || string(data) != "original" || strings.Count(resumed, "a request in this batch changed km's run files; restored") != 2 {
		t.Fatalf("result %+v reply %q err %v prompt %s", result, data, err, resumed)
	}
}

func TestQueuedBatchRequestDoesNotAcceptAPlantedReply(t *testing.T) {
	e, f, _ := callsGuardEngine(t, 2)
	e.Score.Steps[0].Parallel = 2
	var resumed string
	nudged := 0
	f.actions["draft"] = func(s Step) {
		switch {
		case s.Request == 1:
			if err := os.WriteFile(filepath.Join(s.Dir, strings.Replace(s.ReplyPath, "request-1", "request-2", 1)), []byte("forged"), 0600); err != nil {
				t.Error(err)
			}
			f.write(s.ReplyPath, "reply")
		case s.Request == 2:
		case s.Turn == 1:
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
		default:
			resumed = s.Prompt
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	f.actions["draft-nudge"] = func(s Step) {
		if s.Request == 2 {
			nudged++
		}
	}
	result := run(t, e)
	if result.Outcome != Approved || nudged != 1 || strings.Count(resumed, "failed:") != 1 || !strings.Contains(resumed, "reply:") {
		t.Fatalf("result %+v nudges %d prompt %s", result, nudged, resumed)
	}
}

func TestSingleRequestOnParallelStepAttributesWorktreeChanges(t *testing.T) {
	e, f, _ := callsGuardEngine(t, 1)
	e.Score.Steps[0].Parallel = 2
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			if err := os.WriteFile(filepath.Join(s.Dir, "changed"), []byte("x"), 0600); err != nil {
				t.Error(err)
			}
			f.write(s.ReplyPath, "reply")
			return
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"}]\n```")
		} else {
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	result := run(t, e)
	if result.Outcome != Approved || len(result.Restores) != 1 || result.Restores[0].Unattributed || len(result.Restores[0].Chairs) != 1 || !strings.Contains(result.Restores[0].Chairs[0], "critic-1") {
		t.Fatalf("result %+v", result)
	}
}

func TestCallsRespectDefaultAndExplicitParallelLimitsAsSlotsRefill(t *testing.T) {
	for _, tc := range []struct {
		name            string
		parallel, limit int
	}{{"default", 0, 4}, {"explicit", 2, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := otherScoreEngine(t)
			e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
			e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 5, Parallel: tc.parallel, Exits: []Exit{{Name: "done", To: Approved}}}}
			for i := 1; i <= 5; i++ {
				e.Config.Chairs.Parts["critic"] = append(e.Config.Chairs.Parts["critic"], Chair{Provider: "p", Profile: "x", Address: fmt.Sprintf("chair-%d", i)})
			}
			start := make(chan int, 5)
			release := make([]chan struct{}, 5)
			for i := range release {
				release[i] = make(chan struct{})
			}
			var active atomic.Int32
			f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
				if s.Request > 0 {
					if active.Add(1) > int32(tc.limit) {
						t.Errorf("limit %d exceeded", tc.limit)
					}
					start <- s.Request
					select {
					case <-release[s.Request-1]:
					case <-ctx.Done():
						active.Add(-1)
						return ctx.Err()
					}
					active.Add(-1)
					f.write(s.ReplyPath, "reply")
					return nil
				}
				if s.Turn == 1 {
					f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"1\"},{\"part\":\"critic\",\"brief\":\"2\"},{\"part\":\"critic\",\"brief\":\"3\"},{\"part\":\"critic\",\"brief\":\"4\"},{\"part\":\"critic\",\"brief\":\"5\"}]\n```")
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
			for range tc.limit {
				select {
				case n := <-start:
					seen[n] = true
				case <-ctx.Done():
					t.Fatal("initial requests did not start")
				}
			}
			for i := 1; i <= tc.limit; i++ {
				if !seen[i] {
					t.Errorf("initial requests %v", seen)
				}
			}
			for next := tc.limit + 1; next <= 5; next++ {
				close(release[next-tc.limit-1])
				select {
				case n := <-start:
					if n != next {
						t.Errorf("started %d, want %d", n, next)
					}
				case <-ctx.Done():
					t.Fatal("queued request did not start")
				}
			}
			for i := 5 - tc.limit; i < 5; i++ {
				close(release[i])
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCallsTreatSharedAddressesAcrossPartsAsOneChair(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh}, Part{Name: "researcher", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic", "researcher"}, Turns: 2, Requests: 3, Parallel: 3, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "x", Address: "shared"}, {Provider: "p", Profile: "x", Address: "free"}}
	e.Config.Chairs.Parts["researcher"] = []Chair{{Provider: "p", Profile: "x", Address: "shared"}}
	start := make(chan int, 3)
	release := make(chan struct{})
	var shared atomic.Int32
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		if s.Request > 0 {
			if s.Chair.Address == "shared" && shared.Add(1) != 1 {
				t.Error("shared chair played twice")
			}
			start <- s.Request
			if s.Request == 1 {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if s.Chair.Address == "shared" {
				shared.Add(-1)
			}
			f.write(s.ReplyPath, "reply")
			return nil
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"1\"},{\"part\":\"researcher\",\"brief\":\"2\"},{\"part\":\"critic\",\"brief\":\"3\"}]\n```")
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
	for range 2 {
		select {
		case n := <-start:
			seen[n] = true
		case <-ctx.Done():
			t.Fatal("free chairs did not start")
		}
	}
	if !seen[1] || !seen[3] || seen[2] {
		t.Errorf("started %v", seen)
	}
	close(release)
	select {
	case n := <-start:
		if n != 2 {
			t.Errorf("started %d", n)
		}
	case <-ctx.Done():
		t.Error("shared chair did not start")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCallsReportFailuresAndTimeoutsWithoutLosingOtherReplies(t *testing.T) {
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 3, Parallel: 3, Exits: []Exit{{Name: "done", To: Approved}}}}
	for i := 1; i <= 3; i++ {
		e.Config.Chairs.Parts["critic"] = append(e.Config.Chairs.Parts["critic"], Chair{Provider: "p", Profile: "x", Address: fmt.Sprintf("chair-%d", i)})
	}
	var resumed string
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		switch s.Request {
		case 1:
			return errors.New("request error")
		case 2:
			return context.DeadlineExceeded
		case 3:
			f.write(s.ReplyPath, "reply")
			return nil
		}
		if s.Turn == 1 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"1\"},{\"part\":\"critic\",\"brief\":\"2\"},{\"part\":\"critic\",\"brief\":\"3\"}]\n```")
		} else {
			resumed = s.Prompt
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
		return nil
	}}
	result := run(t, e)
	for _, want := range []string{"critic chair-1 failed: request error", "critic chair-2 failed: context deadline exceeded", "critic chair-3 reply:"} {
		if result.Outcome != Approved || !strings.Contains(resumed, want) {
			t.Errorf("result %+v missing %q in %s", result, want, resumed)
		}
	}
}

func TestParallelCallsContractExplainsIndependentRequests(t *testing.T) {
	contract := callsContract(ScoreStep{Calls: []string{"critic"}, Turns: 2, Parallel: 3}, map[string]int{"critic": 2}, 1, false)
	for _, want := range []string{"up to 3 requests at once", "none is told another's reply", "dependent work goes in a later turn", "never edit", "other form"} {
		if !strings.Contains(contract, want) {
			t.Errorf("missing %q: %s", want, contract)
		}
	}
}

func TestCallsProgressAndRecordsShowParallelDurationsOnlyForParallelPlay(t *testing.T) {
	for _, parallel := range []int{1, 2} {
		t.Run(fmt.Sprint(parallel), func(t *testing.T) {
			e, f := otherScoreEngine(t)
			e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
			e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Requests: 2, Parallel: parallel, Exits: []Exit{{Name: "done", To: Approved}}}}
			e.Config.Chairs.Parts["critic"] = []Chair{{Provider: "p", Profile: "x", Address: "one"}, {Provider: "p", Profile: "x", Address: "two"}}
			if parallel == 2 {
				f.errFor = func(s Step) error {
					if s.Request == 2 {
						return errors.New("request failed")
					}
					return nil
				}
			}
			var progress, records bytes.Buffer
			e.Progress = &progress
			e.Records = &records
			f.actions["draft"] = func(s Step) {
				if s.Request > 0 {
					index, err := os.ReadFile(filepath.Join(s.Dir, e.rel("draft-1.index.md")))
					if err != nil || !strings.Contains(string(index), fmt.Sprintf("request=%d part=critic chair=%s brief=", s.Request, s.Chair.Address)) {
						t.Errorf("dispatch index %s: %v", index, err)
					}
					f.write(s.ReplyPath, "reply")
					return
				}
				if s.Turn == 1 {
					f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"1\"},{\"part\":\"critic\",\"brief\":\"2\"}]\n```")
				} else {
					f.write(s.ReplyPath, "```km-requests\n[]\n```")
				}
			}
			result := run(t, e)
			if result.Outcome != Approved {
				t.Fatalf("result %+v", result)
			}
			index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
			if err != nil {
				t.Fatal(err)
			}
			if parallel == 1 {
				if strings.Contains(progress.String(), "up to 1 at once") || strings.Contains(progress.String(), "draft turn 1 request") || strings.Contains(string(index), "duration=") {
					t.Fatalf("progress %s index %s", progress.String(), index)
				}
			} else {
				for _, want := range []string{"draft turn 1: 2 requests, up to 2 at once", "draft turn 1 request 1 critic one: replied in ", "draft turn 1 request 2 critic two: failed in "} {
					if !strings.Contains(progress.String(), want) {
						t.Errorf("missing %q in %s", want, progress.String())
					}
				}
				if strings.Count(string(index), "duration=") != 2 {
					t.Errorf("index %s", index)
				}
			}
			decoder := json.NewDecoder(&records)
			count := 0
			for decoder.More() {
				var record map[string]any
				if err := decoder.Decode(&record); err != nil {
					t.Fatal(err)
				}
				if record["requested_by"] == "draft" && record["step"] == "draft" {
					count++
					if _, ok := record["duration_ms"].(float64); !ok {
						t.Errorf("record %+v", record)
					}
				}
			}
			if count != 2 {
				t.Fatalf("request records %d", count)
			}
		})
	}
}

func TestAnUnstartedBatchDoesNotBlameAChairForAChangedRunDirectory(t *testing.T) {
	for _, kind := range []string{"cancelled", "clear failure"} {
		t.Run(kind, func(t *testing.T) {
			e, _ := otherScoreEngine(t)
			dir := filepath.Join(e.Config.Worktree, "run")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join("run", "index")
			if err := os.WriteFile(filepath.Join(e.Config.Worktree, kept), []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reply := filepath.Join("run", "reply")
			e.Progress = callsWriter(func(p []byte) (int, error) {
				if kind == "cancelled" {
					cancel()
					if err := os.RemoveAll(dir); err != nil {
						t.Error(err)
					}
				} else {
					path := filepath.Join(e.Config.Worktree, reply)
					if err := os.Mkdir(path, 0700); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(filepath.Join(path, "child"), []byte("x"), 0600); err != nil {
						t.Error(err)
					}
				}
				return len(p), nil
			})
			step := Step{Name: "draft", Turn: 1, Request: 1, PartName: "critic", ReplyPath: reply}
			var indexErr error
			_, _, err := e.playCallBatch(ctx, ScoreStep{Name: "draft", Parallel: 2}, []Step{step}, []string{"chair"}, []string{"dispatch"}, []string{kept}, dir, nil, headState{}, func(string) {}, &indexErr)
			if err == nil || strings.Contains(err.Error(), "request 1 by") || strings.Contains(err.Error(), "run directory") {
				t.Fatalf("error %v", err)
			}
			if kind == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("error %v", err)
			}
		})
	}
}

func TestBatchHeadRestoreFailureNamesRefsChairsAndSavedWork(t *testing.T) {
	e, _ := otherScoreEngine(t)
	if err := os.MkdirAll(filepath.Join(e.Config.Worktree, filepath.Dir(e.rel("snapshot.json"))), 0700); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.takeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if e.snapshotDir != "" {
			os.RemoveAll(e.snapshotDir)
		}
	})
	after, err := e.headState()
	if err != nil {
		t.Fatal(err)
	}
	before := headState{Commit: after.Commit, Ref: "refs/heads/invalid ref"}
	steps := []Step{{Name: "draft", Round: 1, Turn: 1, RequestedBy: "draft", ChairName: "critic-1", Chair: scoreChair("critic")}, {Name: "draft", Round: 1, Turn: 1, RequestedBy: "draft", ChairName: "critic-2", Chair: scoreChair("critic")}}
	err = e.guardCallBatch(snapshot, before, steps, make([]callResult, 2), []bool{true, true})
	if err == nil {
		t.Fatal("restore succeeded with invalid ref")
	}
	for _, want := range []string{"critic-1", "critic-2", before.Commit, quotedText(before.Ref), snapshot.Dir} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if len(e.restores) != 1 || e.restores[0].Outcome != "restore failed" || !e.restores[0].Unattributed || e.restores[0].Saved != snapshot.Dir {
		t.Fatalf("restores %+v", e.restores)
	}
}
