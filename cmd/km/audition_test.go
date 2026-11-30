package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/kapellmeister/internal/ensemble"
	"github.com/jystringfellow/kapellmeister/internal/loop"
)

func TestAuditionReportsRunSeatFallbackWithoutSubstitutingChairs(t *testing.T) {
	for _, tc := range []struct{ setting, status string }{
		{"true", "on"},
		{"false", "off"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Setenv(loop.HomeEnv, t.TempDir())
			t.Setenv(loop.StateEnv, t.TempDir())
			writeFile(t, loop.UserConfigPath(loop.Home()), "[run]\nseat_fallback = "+tc.setting+"\n")
			srv := permissionCAO(t, nil, nil)
			args := []string{"-worktree", t.TempDir(), "-cao", srv.URL, "-timeout", "30s"}
			for _, role := range loop.ChairRoles {
				args = append(args, "-"+role, "other:chair:explicit")
			}
			out, err := captureStdout(t, func() error { return auditionCommand(args) })
			want := "seat fallback " + tc.status + " for km run; audition does not fall back"
			if err != nil || !strings.Contains(out, want) {
				t.Fatalf("err=%v, expected %q in %s", err, want, out)
			}
		})
	}
}

func TestAuditionChecksAListedAlternativeButKeepsTheFailedPrimaryStrict(t *testing.T) {
	for _, tc := range []struct {
		name, setting, status string
		failed                []string
		auditions             int
	}{
		{"alternative passes", "true", "pb:b ok", []string{"pa"}, 2},
		{"alternative fails", "true", "pb:b failed", []string{"pa", "pb"}, 2},
		{"fallback disabled", "false", "", []string{"pa"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(loop.HomeEnv, t.TempDir())
			t.Setenv(loop.StateEnv, t.TempDir())
			wt := t.TempDir()
			writeFile(t, loop.UserConfigPath(loop.Home()), "[agents]\navailable=['a','b','c']\n[agents.define]\na='pa:a'\nb='pb:b'\nc='pc:c'\n[run]\nseat_fallback="+tc.setting+"\n")
			writeFile(t, filepath.Join(loop.Home(), ensemble.UserDir, "trio.toml"), `[sections.leads.chairs.planner]
part = "planner"
agents = ["c"]
[sections.leads.chairs.implementer]
part = "implementer"
agents = ["a", "b"]
[sections.leads.chairs.reviewer]
part = "reviewer"
agents = ["c"]
[sections.leads.chairs.gate]
part = "gate"
agents = ["c"]
[sections.leads.chairs.classifier]
part = "classifier"
agents = ["c"]
`)
			srv := permissionCAO(t, nil, nil, tc.failed...)
			args := []string{"-worktree", wt, "-ensemble", "trio", "-cao", srv.URL, "-timeout", "30s"}
			out, err := captureStdout(t, func() error { return auditionCommand(args) })
			prefix := "leads.implementer@trio  pa:a boot failed; fallback "
			if err == nil || !strings.Contains(err.Error(), "audition failed for 1 chair") ||
				(tc.status != "" && !strings.Contains(out, prefix+tc.status)) ||
				(tc.status == "" && strings.Contains(out, prefix)) {
				t.Fatalf("err=%v out=%s", err, out)
			}
			runs, err := filepath.Glob(filepath.Join(wt, ".kapellmeister/runs/audition-*"))
			if err != nil || len(runs) != tc.auditions {
				t.Fatalf("auditions=%v err=%v", runs, err)
			}
		})
	}
}

func TestCueDoneClosesTheCueAsTheChairsCAOTerminal(t *testing.T) {
	t.Setenv("CAO_TERMINAL_ID", "16780b6d")
	queue := filepath.Join(t.TempDir(), "cues.jsonl")
	if err := cueCommand([]string{"done", "-queue", queue, "audition-gate-gate", "nothing to report"}); err != nil {
		t.Fatal(err)
	}
	closed, err := ensemble.Closures(queue)
	if err != nil {
		t.Fatal(err)
	}
	if c := closed["audition-gate-gate"]; c.Terminal != "16780b6d" || c.Note != "nothing to report" {
		t.Errorf("closure = %+v", c)
	}
}

func TestCueDoneNeedsAQueueAndACue(t *testing.T) {
	for _, args := range [][]string{{"done", "audition-x"}, {"done", "-queue", "q.jsonl"}, {"open", "-queue", "q.jsonl", "x"}} {
		if err := cueCommand(args); err == nil {
			t.Errorf("cue %v succeeded, want an error", args)
		}
	}
}

func TestAuditionNeedsAWorktree(t *testing.T) {
	t.Setenv(loop.HomeEnv, t.TempDir())
	if err := auditionCommand([]string{"-cao", unreachableCAO}); err == nil || err.Error() != "-worktree is required" {
		t.Errorf("audition error = %v, want -worktree is required", err)
	}
}

func TestAuditionRejectsAPinOnAProviderWithoutATierTableBeforeAnyCAOCall(t *testing.T) {
	t.Setenv(loop.HomeEnv, t.TempDir())
	writeFile(t, loop.UserConfigPath(loop.Home()), builtInAgentConfig)
	err := auditionCommand([]string{"-worktree", t.TempDir(), "-cao", unreachableCAO, "-reviewer", "myprov:myprof@large"})
	want := `reviewer: chair "myprov:myprof@large": no [tiers.myprov] to pin a tier against`
	if err == nil || err.Error() != want {
		t.Errorf("audition error = %v, want %s", err, want)
	}
}

func TestAuditionRejectsAnUnknownEnsembleBeforeAnyCAOCall(t *testing.T) {
	t.Setenv(loop.HomeEnv, t.TempDir())
	if err := auditionCommand([]string{"-worktree", t.TempDir(), "-cao", unreachableCAO, "-ensemble", "nope"}); err == nil {
		t.Error("audition of an unknown ensemble succeeded")
	}
}
