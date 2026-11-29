package loop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAnInterruptedBatchReportsItsFailedRestoreAndSavedWork(t *testing.T) {
	e, f, _ := callsGuardEngine(t, 2)
	e.Score.Steps[0].Parallel = 2
	e.Config.Chairs.Parts["critic"] = []Chair{{Address: "one"}, {Address: "two"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	secondStarted := make(chan struct{})
	f.contextActions = map[string]func(context.Context, Step) error{"draft": func(ctx context.Context, s Step) error {
		if s.Request == 0 {
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
			return nil
		}
		f.write(s.ReplyPath, "reply")
		if s.Request == 2 {
			close(secondStarted)
			<-ctx.Done()
			return nil
		}
		<-secondStarted
		f.write("stray", "damage")
		head, err := e.headState()
		if err != nil {
			t.Error(err)
			cancel()
			return nil
		}
		lock, err := e.gitOutput("rev-parse", "--git-path", head.Ref+".lock")
		if err != nil {
			t.Error(err)
			cancel()
			return nil
		}
		lock = strings.TrimSpace(lock)
		if !filepath.IsAbs(lock) {
			lock = filepath.Join(s.Dir, lock)
		}
		if err := os.WriteFile(lock, nil, 0600); err != nil {
			t.Error(err)
		}
		t.Cleanup(func() { os.Remove(lock) })
		cancel()
		return nil
	}}
	t.Cleanup(func() {
		if e.snapshotDir != "" {
			os.RemoveAll(e.snapshotDir)
		}
	})
	result, err := e.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Reason, "restore HEAD:") || e.snapshotDir == "" || !strings.Contains(result.Reason, e.snapshotDir) {
		t.Errorf("restore failure and saved work missing from result: %+v", result)
	}
	if len(result.Restores) != 1 || result.Restores[0].Outcome != "restore failed" || result.Restores[0].Saved != e.snapshotDir {
		t.Errorf("restores %+v", result.Restores)
	}
	index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
	if err != nil || strings.Count(string(index), " failed=") != 2 || strings.Contains(string(index), " reply=") || !strings.Contains(string(index), "restore HEAD:") {
		t.Fatalf("index=%s err=%v", index, err)
	}
}

func TestABatchThatCannotStartARequestKeepsEveryOutcomeInItsIndex(t *testing.T) {
	for _, round := range []string{"initial", "replay"} {
		t.Run(round, func(t *testing.T) {
			e, f, _ := callsGuardEngine(t, 3)
			e.Score.Steps[0].Parallel = 2
			e.Config.Chairs.Parts["critic"] = []Chair{{Address: "one"}, {Address: "two"}, {Address: "three"}}
			lastChair := "three"
			if round == "replay" {
				first := Chair{Address: "one", Provider: "first", Profile: "a"}
				current := first
				e.Config.Chairs.Parts["critic"] = []Chair{first, {Address: "two"}}
				lastChair = "one"
				e.Fallback = &SeatFallback{
					On:      true,
					Watched: func(addr string) ([]string, bool) { return []string{"b"}, addr == first.Address },
					Current: func(c Chair) Chair {
						if c.Address == first.Address {
							return current
						}
						return c
					},
					Next: func(context.Context, *ProviderStop, FallbackPoint) (Chair, error) {
						current.Provider, current.Profile = "second", "b"
						return current, nil
					},
					Seat: func(context.Context, Chair, string) (Seat, error) { return Seat{TerminalID: "watched"}, nil },
				}
				f.errFor = func(s Step) error {
					if s.Request == 1 && s.Chair.Provider == "first" {
						return &ProviderStop{Chair: s.Chair, Text: "Usage limit reached"}
					}
					return nil
				}
			}
			planted := make(chan struct{})
			f.actions["draft"] = func(s Step) {
				switch s.Request {
				case 0:
					f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"},{\"part\":\"critic\",\"brief\":\"c\"}]\n```")
				case 1:
					if s.Chair.Provider == "first" {
						f.write(s.ReplyPath, "partial")
						close(planted)
						return
					}
					path := filepath.Join(s.Dir, strings.Replace(s.ReplyPath, "request-1", "request-3", 1))
					if err := os.Mkdir(path, 0700); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(filepath.Join(path, "child"), []byte("x"), 0600); err != nil {
						t.Error(err)
					}
					f.write(s.ReplyPath, "reply one")
					if round == "initial" {
						close(planted)
					}
				case 2:
					<-planted
					f.write(s.ReplyPath, "reply two")
				default:
					t.Errorf("request %d should not have started", s.Request)
				}
			}
			result := run(t, e)
			if result.Outcome != Failed || !strings.Contains(result.Reason, "directory not empty") {
				t.Fatalf("result %+v", result)
			}
			index, err := os.ReadFile(filepath.Join(result.RunDir, "draft-1.index.md"))
			if err != nil || strings.Count(string(index), " reply=") != 2 || !strings.Contains(string(index), "request=3 part=critic chair="+lastChair+" failed=not started:") {
				t.Fatalf("index=%s err=%v", index, err)
			}
		})
	}
}

func replaceWithRealCopy(t *testing.T, dir string) {
	t.Helper()
	moved := dir + ".moved"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(moved)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(moved, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, entry.Name())
		if err := os.WriteFile(target, data, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAOneRequestTurnGuardsTheSameWhateverTheParallelLimit(t *testing.T) {
	outcomes := map[int]string{}
	for _, parallel := range []int{1, 4} {
		e, f, _ := callsGuardEngine(t, 1)
		e.Score.Steps[0].Parallel = parallel
		f.actions["draft"] = func(s Step) {
			switch {
			case s.Request > 0:
				replaceWithRealCopy(t, filepath.Dir(filepath.Join(s.Dir, s.ReplyPath)))
				f.write(s.ReplyPath, "review")
			case s.Turn == 1:
				f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"}]\n```")
			default:
				f.write(s.ReplyPath, "```km-requests\n[]\n```")
			}
		}
		f.actions["draft-nudge"] = func(Step) {}
		outcomes[parallel] = run(t, e).Outcome
	}
	if outcomes[1] != Approved || outcomes[4] != outcomes[1] {
		t.Fatalf("outcomes %v", outcomes)
	}
}

func TestABatchThatReplacesTheRunDirectoryWithARealDirectoryFailsNamingAllChairs(t *testing.T) {
	e, f, records := callsGuardEngine(t, 2)
	e.Score.Steps[0].Parallel = 2
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			f.write(s.ReplyPath, "reply")
			if s.Request == 2 {
				replaceWithRealCopy(t, filepath.Dir(filepath.Join(s.Dir, s.ReplyPath)))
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
	if rec := restoreRecords(t, records); len(rec) != 1 || rec[0].Restored {
		t.Fatalf("records %+v", rec)
	}
}

func TestABatchWhoseRunFilesCannotBeRestoredSaysKmCannotTellWhichChair(t *testing.T) {
	e, f, _ := callsGuardEngine(t, 2)
	e.Score.Steps[0].Parallel = 2
	f.actions["draft"] = func(s Step) {
		if s.Request > 0 {
			if s.Request == 2 {
				path := filepath.Join(s.Dir, e.rel("draft-1.index.md"))
				os.Remove(path)
				os.Mkdir(path, 0700)
				os.WriteFile(filepath.Join(path, "child"), []byte("x"), 0600)
			}
			f.write(s.ReplyPath, "reply")
			return
		}
		f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"a\"},{\"part\":\"critic\",\"brief\":\"b\"}]\n```")
	}
	result := run(t, e)
	if result.Outcome != Failed || !strings.Contains(result.Reason, "critic-1") || !strings.Contains(result.Reason, "critic-2") || !strings.Contains(result.Reason, "km cannot tell which") {
		t.Fatalf("result %+v", result)
	}
}

func TestAOneRequestTurnNamesTheRequestWhenKmsRunFilesCannotBeRead(t *testing.T) {
	e, _ := otherScoreEngine(t)
	dir := filepath.Join(e.Config.Worktree, "run")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var indexErr error
	steps := []Step{{Name: "draft", Turn: 1, Request: 3, PartName: "critic", ReplyPath: filepath.Join("run", "reply3")}}
	_, _, err := e.playCallBatch(t.Context(), ScoreStep{Name: "draft", Parallel: 4}, steps, []string{"1"}, []string{"one"}, []string{filepath.Join("run", "missing")}, dir, nil, headState{}, func(string) {}, &indexErr)
	if err == nil || !strings.HasPrefix(err.Error(), "read km's run files before request 3: ") {
		t.Fatalf("err %v", err)
	}
}

func TestParallelCallsContractTellsTheLeadASingleEditingRequestFails(t *testing.T) {
	sequential := callsContract(ScoreStep{Calls: []string{"critic"}, Turns: 2, Parallel: 1}, map[string]int{"critic": 2}, 1, false)
	parallel := callsContract(ScoreStep{Calls: []string{"critic"}, Turns: 2, Parallel: 3}, map[string]int{"critic": 2}, 1, false)
	const want = "A request that edits or commits is undone and fails."
	if !strings.Contains(sequential, want) || !strings.Contains(parallel, want) {
		t.Fatalf("sequential %s\nparallel %s", sequential, parallel)
	}
}
