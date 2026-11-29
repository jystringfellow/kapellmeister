package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/kapellmeister/internal/loop"
)

func TestARestoreThatFailedIsPrintedAsNotRestoredWithItsSavedWork(t *testing.T) {
	var out bytes.Buffer
	printRestores(&out, []loop.Restore{{Step: "draft", Round: 1, Chairs: []string{"critic-1 p:critic"}, Paths: []string{"tracked"}, Outcome: "restore failed", Saved: "/tmp/km-snapshot-1"}})
	if !strings.Contains(out.String(), "work NOT restored; saved in /tmp/km-snapshot-1") || strings.Contains(out.String(), "work restored") {
		t.Fatal(out.String())
	}
}

func TestReportDoesNotCountARestoreThatFailedAsRestored(t *testing.T) {
	root := recordRoot(t)
	sum := ensembleSummary{Result: loop.Result{RunID: "broken-run", Outcome: loop.Failed, Rounds: 1, Restores: []loop.Restore{{Step: "draft", Round: 1, Outcome: "restore failed", Saved: "/tmp/s"}}}}
	data, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "broken-run", "result.json"), string(data))
	out, _ := captureReport(t, root)
	if strings.Contains(out, "restored: 1\n") {
		t.Fatal(out)
	}
}

func TestOutcomeLinePrintsAReasonWithoutControlCharacters(t *testing.T) {
	var out bytes.Buffer
	printOutcome(&out, ensembleSummary{Result: loop.Result{Outcome: loop.Failed, Rounds: 1, Reason: "obstructs x\x1b[31m.ign"}})
	if strings.ContainsRune(out.String(), 0x1b) {
		t.Fatalf("%q", out.String())
	}
}

func TestARunFilesRestoreIsPrintedAsRunFiles(t *testing.T) {
	var out bytes.Buffer
	printRestores(&out, []loop.Restore{{Step: "draft", Round: 1, Chairs: []string{"critic-2 p:critic"}, Paths: []string{".kapellmeister/runs/r/draft-1.index.md"}, Outcome: "request failed", RunFiles: true}})
	if !strings.Contains(out.String(), "1 run files changed") || !strings.Contains(out.String(), "run files restored, request failed") || strings.Contains(out.String(), "paths changed") {
		t.Fatal(out.String())
	}
}
func TestUnattributedBatchRestoreNamesUncertainty(t *testing.T) {
	for _, outcome := range []string{"request failed", "restore failed"} {
		var out bytes.Buffer
		printRestores(&out, []loop.Restore{{Step: "lead", Chairs: []string{"one", "two"}, Outcome: outcome, Paths: []string{"file"}, Saved: "saved", Unattributed: true}})
		if !strings.Contains(out.String(), "cannot tell which chair") || !strings.Contains(out.String(), "one, two") {
			t.Errorf("output %q", out.String())
		}
		if outcome == "request failed" && !strings.Contains(out.String(), "every request in the batch failed") {
			t.Errorf("output %q", out.String())
		}
		if outcome == "restore failed" && (!strings.Contains(out.String(), "saved") || !strings.Contains(out.String(), "1 paths changed (file)")) {
			t.Errorf("output %q", out.String())
		}
	}
}

func TestUnattributedRunFilesRestoreNamesEveryFailedRequest(t *testing.T) {
	var out bytes.Buffer
	printRestores(&out, []loop.Restore{{Step: "lead", Chairs: []string{"one", "two"}, Paths: []string{"index"}, Outcome: "request failed", RunFiles: true, Unattributed: true}})
	for _, want := range []string{"one, two", "run files restored", "every request in the batch failed", "cannot tell which chair"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q: %s", want, out.String())
		}
	}
}

func TestAReplayedRestoreIsPrintedAsReplayed(t *testing.T) {
	for _, runFiles := range []bool{false, true} {
		var out bytes.Buffer
		printRestores(&out, []loop.Restore{{Step: "review", Round: 1, Chairs: []string{"first:a"}, Paths: []string{"damage"}, Outcome: "replayed", RunFiles: runFiles}})
		if !strings.Contains(out.String(), "replayed on the next agent") {
			t.Fatal(out.String())
		}
	}
}
