package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
