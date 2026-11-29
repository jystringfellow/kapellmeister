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
