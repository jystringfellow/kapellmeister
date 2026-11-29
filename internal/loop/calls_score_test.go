package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCallsScoreValidatesDeclaredPartsAndLimits(t *testing.T) {
	base := "[[steps]]\nname = \"lead\"\nkind = \"produce\"\npart = \"lead\"\n%s\nnext = { done = \"approved\" }\n"
	cases := []struct {
		name, keys string
		valid      bool
	}{
		{"valid", "calls = [\"critic\"]\nturns = 999999\nrequests = 2", true},
		{"empty", "calls = []\nturns = 2", false},
		{"duplicate", "calls = [\"critic\", \"critic\"]\nturns = 2", false},
		{"invalid", "calls = [\"bad name\"]\nturns = 2", false},
		{"reserved", "calls = [\"podium\"]\nturns = 2", false},
		{"classifier", "calls = [\"classifier\"]\nturns = 2", false},
		{"built in", "calls = [\"reviewer\"]\nturns = 2", false},
		{"own part", "calls = [\"lead\"]\nturns = 2", false},
		{"missing turns", "calls = [\"critic\"]", false},
		{"zero turns", "calls = [\"critic\"]\nturns = 0", false},
		{"zero requests", "calls = [\"critic\"]\nturns = 2\nrequests = 0", false},
		{"turns alone", "turns = 1", false},
		{"requests alone", "requests = 1", false},
		{"all chairs", "calls = [\"critic\"]\nturns = 2\nchairs = \"all\"\nwrites = \"reply\"", false},
		{"escalate", "calls = [\"critic\"]\nturns = 2\nescalate = true", false},
		{"background", "calls = [\"critic\"]\nturns = 2\nbackground = true\nwrites = \"reply\"", false},
		{"sizes", "calls = [\"critic\"]\nturns = 2\nsizes = true", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text := strings.Replace(base, "%s", c.keys, 1)
			score, err := decodeScore(text, "score.toml", "example")
			if (err == nil) != c.valid {
				t.Fatalf("score = %+v, error = %v", score, err)
			}
			if c.name == "background" && !strings.Contains(err.Error(), "calls requires produce without chairs = all, background or escalate") {
				t.Fatalf("background refusal = %v", err)
			}
			if c.name == "reserved" && !strings.Contains(err.Error(), `called part "podium"`) {
				t.Fatalf("reserved part refusal = %v", err)
			}
			if c.valid {
				if len(score.Outline(false, false).Steps) != 1 || !strings.Contains(score.File(), "calls = ") {
					t.Fatalf("missing calls in output: %s", score.File())
				}
			}
		})
	}
}

func TestCallsAreRefusedOnEveryNonProduceKind(t *testing.T) {
	for _, kind := range []string{"review", "decide", "test"} {
		t.Run(kind, func(t *testing.T) {
			next := "next = { approve = 'approved', changes = 'changes_requested' }"
			if kind == "test" {
				next = "next = { approve = 'approved', changes = 'changes_requested', absent = 'approved' }"
			}
			text := "[[steps]]\nname='lead'\nkind='" + kind + "'\npart='lead'\ncalls=['critic']\nturns=2\n" + next
			_, err := decodeScore(text, "score.toml", "example")
			if err == nil || !strings.Contains(err.Error(), "step lead: calls requires produce") {
				t.Fatalf("%s error = %v", kind, err)
			}
		})
	}
}

func TestCalledPartTextHasNoStepOrUnavailablePlaceholders(t *testing.T) {
	for _, text := range []string{"## step: lead\ntext", "look at {verify}", "look at {inputs}"} {
		if _, err := decodeCalledPart(text, "critic.md"); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
	got, err := decodeCalledPart("inspect {reply} and {check}", "critic.md")
	if err != nil || got[""] != "inspect {reply} and {check}" {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestCalledPartHasItsOwnTierPolicy(t *testing.T) {
	score, err := decodeScore("[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=2\nnext={done='approved'}\n", "score.toml", "example")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := DefaultPolicy().ForScore(score)
	if err != nil {
		t.Fatal(err)
	}
	if key := score.PartPolicyKey("critic"); key != "part:critic" || policy.Steps[key] != (StepPolicy{Tier: "medium", Min: "small", Max: "large"}) {
		t.Fatalf("key %q policy %+v", key, policy.Steps[key])
	}
}

func TestCalledPartsCannotPlayStepsOrResumeAndMustBeRequired(t *testing.T) {
	base := "[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=2\nnext={done='approved'}\n"
	for name, suffix := range map[string]string{
		"optional": "\n[parts.critic]\noptional=true\n",
		"resume":   "\n[parts.critic]\nmemory='resume'\n",
		"tokens":   "\n[parts.critic]\nresume_tokens=2\n",
		"steps":    "\n[parts.critic]\nresume_steps=2\n",
		"played":   "\n[[steps]]\nname='critique'\nkind='produce'\npart='critic'\nnext={done='approved'}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeScore(base+suffix, "score.toml", "example"); err == nil {
				t.Fatal("accepted invalid called part")
			}
		})
	}
	for _, suffix := range []string{"\n[parts.critic]\nmemory='fresh'\noptional=false\n", "\n[parts.critic]\nfrom='agent.md'\n"} {
		if _, err := decodeScore(base+suffix, "score.toml", "example"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMissingCalledPartFileReportsItsPath(t *testing.T) {
	home := t.TempDir()
	for _, dir := range []string{"scores", "parts"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "scores/x.toml"), []byte("[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=2\nnext={done='approved'}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "parts/lead.md"), []byte("instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadScore("x", ScoreSource{Home: home})
	if err == nil || !strings.Contains(err.Error(), filepath.Join(home, "parts/critic.md")) || !strings.Contains(err.Error(), "step lead") {
		t.Fatalf("error = %v", err)
	}
}

func TestCallsRequireTwoTurnsBecauseLastTurnPlaysNoRequests(t *testing.T) {
	_, err := decodeScore("[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=1\nnext={done='approved'}\n", "score.toml", "example")
	if err == nil || !strings.Contains(err.Error(), "last turn plays no requests") {
		t.Fatalf("error = %v", err)
	}
}

func TestCommitsIsOnlyAllowedOnCallsStepsThatEditTheWorktree(t *testing.T) {
	base := "[[steps]]\nname='lead'\nkind='produce'\npart='lead'\n%s\nnext={done='approved'}\n"
	for _, keys := range []string{"commits=true", "calls=['critic']\nturns=2\nwrites='reply'\ncommits=true"} {
		_, err := decodeScore(strings.Replace(base, "%s", keys, 1), "score.toml", "example")
		if err == nil || !strings.Contains(err.Error(), "commits is only for a calls step that edits the worktree") {
			t.Fatalf("%s: %v", keys, err)
		}
	}
	score, err := decodeScore(strings.Replace(base, "%s", "calls=['critic']\nturns=2\ncommits=true", 1), "score.toml", "example")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"review", "decide", "test"} {
		_, err := decodeScore("[[steps]]\nname='lead'\nkind='"+kind+"'\npart='lead'\ncommits=false\n", "score.toml", "example")
		if err == nil || !strings.Contains(err.Error(), "commits is only for a calls step that edits the worktree") {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if !score.Outline(false, false).Steps[0].Commits {
		t.Fatal("outline omits commits")
	}
	if !strings.Contains(score.File(), "commits = true") {
		t.Fatalf("missing commits: %s", score.File())
	}
}

func TestCallsParallelDefaultsToFourAndIsValidated(t *testing.T) {
	base := "[[steps]]\nname='lead'\nkind='produce'\npart='lead'\n%s\nnext={done='approved'}\n"
	for _, tc := range []struct{ keys, want string }{
		{"calls=['critic']\nturns=2", "parallel = 4"},
		{"calls=['critic']\nturns=2\nparallel=2", "parallel = 2"},
		{"calls=['critic']\nturns=2\nparallel=1", "parallel = 1"},
		{"calls=['critic']\nturns=2\nparallel=0", "parallel must be at least 1"},
		{"calls=['critic']\nturns=2\nparallel=-1", "parallel must be at least 1"},
		{"parallel=2", "parallel requires calls"},
	} {
		score, err := decodeScore(strings.Replace(base, "%s", tc.keys, 1), "score.toml", "example")
		if strings.HasPrefix(tc.want, "parallel =") {
			if err != nil || !strings.Contains(score.File(), tc.want) {
				t.Errorf("%s: file=%s err=%v", tc.keys, score.File(), err)
			}

			if err == nil {
				want := 4
				if strings.Contains(tc.keys, "parallel=2") {
					want = 2
				}
				if strings.Contains(tc.keys, "parallel=1") {
					want = 1
				}
				if got := score.Outline(false, false).Steps[0].Parallel; got != want {
					t.Errorf("outline parallel = %d, want %d", got, want)
				}
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.keys, err)
		}
	}
}

func TestCallsParallelRejectsNonInteger(t *testing.T) {
	_, err := decodeScore("[[steps]]\nname='lead'\nkind='produce'\npart='lead'\ncalls=['critic']\nturns=2\nparallel='2'\nnext={done='approved'}\n", "score.toml", "example")
	if err == nil {
		t.Fatal("accepted non-integer parallel")
	}
}
