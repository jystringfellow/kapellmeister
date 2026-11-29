package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/kapellmeister/internal/loop"
)

func restoreSummary() ensembleSummary {
	return ensembleSummary{Result: loop.Result{RunID: "restore-run", Outcome: loop.Approved, Rounds: 1, Restores: []loop.Restore{{Step: "gate", Round: 1, Chairs: []string{"p:x"}, Paths: []string{"main.go", "new.go"}, Outcome: "retried"}}}}
}

func TestRunPrintsTheRestoreLinesInItsSummary(t *testing.T) {
	var out bytes.Buffer
	if err := finishRun(&out, restoreSummary()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "restored  gate[1] p:x: 2 paths changed (main.go, new.go), work restored, step retried") {
		t.Fatal(out.String())
	}
}

func TestWaitShowsTheRestoreAndRetryOfARun(t *testing.T) {
	root := recordRoot(t)
	data, err := json.Marshal(restoreSummary())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "restore-run", "result.json"), string(data))
	out, diag, code := waitSubprocess(t, "restore-run", root)
	if code != 0 || diag != "" || !strings.Contains(out, "work restored, step retried") {
		t.Fatalf("%d %s %s", code, out, diag)
	}
}

func TestReportCountsRunsWithRestoresAndLeavesOtherOutputUnchanged(t *testing.T) {
	root := recordRoot(t)
	reportFixture(t, root, "plain", "", "app", "quick", "approved")
	before, _ := captureReport(t, root)
	data, err := json.Marshal(restoreSummary())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "restore-run", "result.json")
	writeFile(t, path, string(data))
	doc := reportJSON(t, root)
	totals := doc["totals"].(map[string]any)
	if totals["restores"] != float64(1) || totals["retries"] != float64(1) {
		t.Fatalf("%v", totals)
	}
	found := false
	for _, row := range doc["runs"].([]any) {
		r := row.(map[string]any)
		if r["run_id"] == "restore-run" {
			found = r["restores"] == float64(1) && r["retries"] == float64(1)
		}
	}
	if !found {
		t.Fatalf("%v", doc)
	}
	out, _ := captureReport(t, root)
	if !strings.Contains(out, "restored: 1\n") || !strings.Contains(out, "retried: 1\n") {
		t.Fatal(out)
	}
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	after, _ := captureReport(t, root)
	if before != after {
		t.Fatalf("plain output changed:\n%s\n%s", before, after)
	}
}

func TestARestoreRecordDoesNotCountAsAnUnattributedStepInTheReport(t *testing.T) {
	root := recordRoot(t)
	partsFixture(t, root, "one", "approved", 1, map[string]any{"step": "restore", "restored": true, "paths": []string{"main.go"}})
	p := partsDocument(t, root)
	if len(p["rows"].([]any)) != 0 || p["unattributed_steps"] != float64(0) {
		t.Fatalf("%v", p)
	}
}

func TestReportCountsRunsWhereVerifyPassedOnlyAfterARetryUnderItsOwnNameApartFromRetriedSteps(t *testing.T) {
	root := recordRoot(t)
	sum := ensembleSummary{Result: loop.Result{RunID: "flaky-run", Outcome: loop.Approved, Rounds: 2, VerifyRetried: []loop.VerifyRetry{{Round: 1, Attempts: 2}, {Round: 2, Attempts: 2}}}}
	data, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "flaky-run", "result.json"), string(data))
	doc := reportJSON(t, root)
	totals := doc["totals"].(map[string]any)
	if totals["verify_retried_runs"] != float64(1) || totals["retries"] != nil {
		t.Fatalf("%v", totals)
	}
	if run := doc["runs"].([]any)[0].(map[string]any); len(run["verify_retried"].([]any)) != 2 || run["retries"] != nil {
		t.Fatalf("%v", run)
	}
	out, _ := captureReport(t, root)
	if !strings.Contains(out, "verify retried: 1\n") || strings.Contains(out, "\nretried: ") {
		t.Fatal(out)
	}
}

func TestRequestFailureRestoreIsPrintedAsRequestFailed(t *testing.T) {
	var out bytes.Buffer
	printRestores(&out, []loop.Restore{{Step: "draft", Round: 1, Chairs: []string{"critic-1 p:x"}, Paths: []string{"stray"}, Outcome: "request failed"}})
	if !strings.Contains(out.String(), "work restored, request failed") {
		t.Fatal(out.String())
	}
}
