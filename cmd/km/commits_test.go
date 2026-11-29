package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jystringfellow/kapellmeister/internal/loop"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRunCommitsListsCommitsSinceBase(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init"}, {"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base"}} {
		if _, err := gitOutput(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	base, _ := gitOutput(dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "work"), []byte("work"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "work"}, {"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "work"}} {
		if _, err := gitOutput(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	head, _ := gitOutput(dir, "rev-parse", "HEAD")
	got, err := runCommits(dir, base)
	if err != nil || !reflect.DeepEqual(got, []string{head}) {
		t.Fatalf("commits %v: %v", got, err)
	}
}

func TestDetachedFailureUsesTheRecordedBaseAndReportsCommits(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init"}, {"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "base"}} {
		if _, err := gitOutput(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	base, _ := gitOutput(dir, "rev-parse", "HEAD")
	if _, err := gitOutput(dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "lead"); err != nil {
		t.Fatal(err)
	}
	head, _ := gitOutput(dir, "rev-parse", "HEAD")
	stateDir := t.TempDir()
	recordDetachedFailure(context.Background(), stateDir, detachedLaunchRecord{RunID: "test", Worktree: dir, Base: base}, runState{Started: time.Now()}, errors.New("failed"))
	data, err := os.ReadFile(filepath.Join(stateDir, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sum ensembleSummary
	if err := json.Unmarshal(data, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Base != base || sum.Head != head || !sum.HeadMoved || !reflect.DeepEqual(sum.Commits, []string{head}) {
		t.Fatalf("summary %+v", sum)
	}
}

type committingRunStepper struct {
	t       *testing.T
	commits []string
	change  bool
}

func (f *committingRunStepper) Run(_ context.Context, step loop.Step) (loop.StepResult, error) {
	if f.change {
		for _, name := range []string{"first.txt", "second.txt"} {
			if err := os.WriteFile(filepath.Join(step.Dir, name), []byte(name), 0600); err != nil {
				return loop.StepResult{}, err
			}
			for _, args := range [][]string{{"add", name}, {"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", name}} {
				if _, err := gitOutput(step.Dir, args...); err != nil {
					return loop.StepResult{}, err
				}
			}
			sha, err := gitOutput(step.Dir, "rev-parse", "HEAD")
			if err != nil {
				return loop.StepResult{}, err
			}
			f.commits = append(f.commits, sha)
		}
		if err := os.WriteFile(filepath.Join(step.Dir, "dirty.txt"), []byte("dirty"), 0600); err != nil {
			return loop.StepResult{}, err
		}
	}
	err := os.WriteFile(filepath.Join(step.Dir, step.ReplyPath), []byte("```km-requests\n[]\n```"), 0600)
	return loop.StepResult{TerminalID: "terminal", Status: "completed"}, err
}
func (*committingRunStepper) Release(context.Context, string) error { return nil }

func TestRunResultReportsLeadCommitsAndUncommittedChangesFromBase(t *testing.T) {
	for _, change := range []bool{false, true} {
		t.Run(fmt.Sprint(change), func(t *testing.T) {
			standing := playStanding(t)
			base := safetyGit(t, standing.Worktree, "rev-parse", "HEAD")
			chair := loop.Chair{Provider: "p", Profile: "lead"}
			score := loop.Score{Parts: []loop.Part{{Name: "lead"}, {Name: "critic"}}, Steps: []loop.ScoreStep{{Name: "lead", Kind: loop.KindProduce, Part: "lead", Calls: []string{"critic"}, Turns: 2, Commits: true, Exits: []loop.Exit{{Name: "done", To: loop.Approved}}}}}
			f := &committingRunStepper{t: t, change: change}
			dir := t.TempDir()
			sum, err := runEnsemble(context.Background(), ensembleRun{RunID: "commits", StateDir: dir, Score: score, Stepper: f, Progress: io.Discard, Config: loop.Config{RunID: "commits", Worktree: standing.Worktree, Chairs: loop.Chairs{Parts: map[string][]loop.Chair{"lead": {chair}, "critic": {chair}}}, MaxRounds: 1}})
			if err != nil || sum.Outcome != loop.Approved {
				t.Fatalf("sum %+v err %v", sum, err)
			}
			result := recordedResult(t, dir)
			if sum.Base != base || !reflect.DeepEqual(sum.Commits, append([]string{}, f.commits...)) {
				t.Fatalf("sum %+v commits %v", sum, f.commits)
			}
			if !change {
				if got, ok := result["commits"].([]any); !ok || len(got) != 0 {
					t.Fatalf("commits = %#v", result["commits"])
				}
				return
			}
			for _, name := range []string{"first.txt", "second.txt", "dirty.txt"} {
				if !strings.Contains(sum.DiffStat, name) {
					t.Errorf("diff stat %q omits %s", sum.DiffStat, name)
				}
			}
			var output bytes.Buffer
			finishRun(&output, sum)
			if !strings.Contains(output.String(), "2 commit(s) since the base are on the worktree's HEAD; km pushed nothing") {
				t.Fatalf("output %s", output.String())
			}
		})
	}
}
