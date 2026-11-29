package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAFailedRunOfAnyScoreReportsItsUncommittedChanges(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "work.txt"}, {"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "base"}} {
		if _, err := gitOutput(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	base, _ := gitOutput(dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	recordDetachedFailure(context.Background(), stateDir, detachedLaunchRecord{RunID: "plain", Worktree: dir, Base: base}, runState{Started: time.Now()}, errors.New("failed"))
	data, err := os.ReadFile(filepath.Join(stateDir, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sum ensembleSummary
	if err := json.Unmarshal(data, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.HeadMoved || sum.LeadMayCommit || len(sum.Commits) != 0 || !strings.Contains(sum.DiffStat, "work.txt") {
		t.Fatalf("summary %+v", sum)
	}
	var out bytes.Buffer
	finishRun(&out, sum)
	if !strings.Contains(out.String(), "changes   "+dir) || !strings.Contains(out.String(), "work.txt") || strings.Contains(out.String(), "pushed") {
		t.Fatal(out.String())
	}
}
