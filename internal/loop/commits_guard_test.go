package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func commitFile(t *testing.T, e *Engine, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.Config.Worktree, name), []byte(name), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.git("add", name); err != nil {
		t.Fatal(err)
	}
	if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", name); err != nil {
		t.Fatal(err)
	}
	head, err := e.gitOutput("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(head)
}

func committingLeadEngine(t *testing.T) (*Engine, *fakeStepper) {
	t.Helper()
	e, f := otherScoreEngine(t)
	e.Score.Parts = append(e.Score.Parts, Part{Name: "critic", Memory: MemoryFresh})
	e.Score.Steps = []ScoreStep{{Name: "draft", Kind: KindProduce, Part: "drafter", Calls: []string{"critic"}, Turns: 2, Commits: true, Exits: []Exit{{Name: "done", To: Approved}}}}
	e.Config.Chairs.Parts["critic"] = []Chair{scoreChair("critic")}
	return e, f
}

func sideBranch(t *testing.T, e *Engine) {
	t.Helper()
	commitFile(t, e, "base-work")
	if err := e.git("checkout", "-q", "-b", "side", "HEAD~1"); err != nil {
		t.Fatal(err)
	}
	commitFile(t, e, "side-work")
	if err := e.git("checkout", "-q", "-"); err != nil {
		t.Fatal(err)
	}
}

func TestCommittingLeadThatAmendsOrRebasesFailsTheStepNamingBothHeads(t *testing.T) {
	for _, action := range []string{"amend", "rebase"} {
		t.Run(action, func(t *testing.T) {
			e, f := committingLeadEngine(t)
			sideBranch(t, e)
			before, err := e.headState()
			if err != nil {
				t.Fatal(err)
			}
			f.actions["draft"] = func(s Step) {
				var err error
				if action == "amend" {
					err = e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--amend", "-m", "amended")
				} else {
					err = e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "rebase", "-q", "side")
				}
				if err != nil {
					t.Error(err)
				}
				f.write(s.ReplyPath, "```km-requests\n[]\n```")
			}
			result := run(t, e)
			after, _ := e.headState()
			if result.Outcome != Failed || after.Commit == before.Commit || !strings.Contains(result.Reason, before.Commit) || !strings.Contains(result.Reason, after.Commit) {
				t.Fatalf("result %+v before %+v after %+v", result, before, after)
			}
		})
	}
}

func TestAMergeByACommittingLeadPassesTheForwardOnlyCheck(t *testing.T) {
	e, f := committingLeadEngine(t)
	sideBranch(t, e)
	f.actions["draft"] = func(s Step) {
		if err := e.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "merge", "-q", "--no-ff", "-m", "merge side", "side"); err != nil {
			t.Error(err)
		}
		f.write(s.ReplyPath, "```km-requests\n[]\n```")
	}
	if result := run(t, e); result.Outcome != Approved {
		t.Fatalf("result %+v", result)
	}
}

func TestCalledResetAfterACommittingLeadRestoresTheLeadsHeadAndWork(t *testing.T) {
	e, f := committingLeadEngine(t)
	var leadHead string
	f.actions["draft"] = func(s Step) {
		switch {
		case s.Request > 0:
			if err := e.git("reset", "-q", "--hard", "HEAD~1"); err != nil {
				t.Error(err)
			}
			f.write(s.ReplyPath, "reply")
		case s.Turn == 1:
			leadHead = commitFile(t, e, "committed")
			os.WriteFile(filepath.Join(s.Dir, "committed"), []byte("lead work"), 0600)
			f.write(s.ReplyPath, "```km-requests\n[{\"part\":\"critic\",\"brief\":\"inspect\"}]\n```")
		default:
			if !strings.Contains(s.Prompt, "failed: moved HEAD; work restored") {
				t.Errorf("prompt %s", s.Prompt)
			}
			f.write(s.ReplyPath, "```km-requests\n[]\n```")
		}
	}
	result := run(t, e)
	head, _ := e.gitOutput("rev-parse", "HEAD")
	work, err := os.ReadFile(filepath.Join(e.Config.Worktree, "committed"))
	if result.Outcome != Approved || strings.TrimSpace(head) != leadHead || err != nil || string(work) != "lead work" {
		t.Fatalf("result %+v head %s lead %s work %q %v", result, head, leadHead, work, err)
	}
}

func TestASecondRoundOfACommittingLeadKeepsTheFirstRoundsCommits(t *testing.T) {
	e, f := committingLeadEngine(t)
	base, err := e.headState()
	if err != nil {
		t.Fatal(err)
	}
	e.Config.MaxRounds = 2
	e.Score.Steps[0].Exits = []Exit{{Name: "done", To: "inspect"}}
	e.Score.Steps = append(e.Score.Steps, ScoreStep{Name: "inspect", Kind: KindReview, Part: "checker", Reads: []string{"draft"}, Exits: []Exit{{Name: "approve", To: Approved}, {Name: "changes", To: "draft"}}})
	var commits []string
	f.actions["draft"] = func(s Step) {
		commits = append(commits, commitFile(t, e, "round-"+string(rune('0'+s.Round))))
		f.write(s.ReplyPath, "```km-requests\n[]\n```")
	}
	reviews := 0
	f.actions["inspect"] = func(s Step) {
		reviews++
		if reviews == 1 {
			f.write(s.ReplyPath, "CHANGES\n")
		} else {
			f.write(s.ReplyPath, "APPROVE\n")
		}
	}
	result := run(t, e)
	out, _ := e.gitOutput("rev-list", "--reverse", base.Commit+"..HEAD")
	if result.Outcome != Approved || result.Rounds != 2 || strings.Join(strings.Fields(out), " ") != strings.Join(commits, " ") || len(commits) != 2 {
		t.Fatalf("result %+v commits %v history %s", result, commits, out)
	}
}

func TestCommittingLeadWithNoNewCommitGivesNoEmptyRange(t *testing.T) {
	e, _ := otherScoreEngine(t)
	spec := ScoreStep{Commits: true}
	previous, err := e.leadLookAt(spec, lookAt{})
	if err != nil {
		t.Fatal(err)
	}
	same, err := e.leadLookAt(spec, previous)
	if err != nil || !strings.Contains(same.Line, "The lead's HEAD is "+same.Head) || strings.Contains(same.Line, "git diff "+previous.Head+" "+same.Head) {
		t.Fatalf("same %+v: %v", same, err)
	}
}

func TestTheCommittingLeadIsForbiddenToMergeOrPull(t *testing.T) {
	for _, word := range []string{"push", "pull", "merge", "stash", "amend", "rebase", "reset", "create branches", "switch branches", "rewrite history in any other way"} {
		if !strings.Contains(mayCommitLine, word) {
			t.Errorf("missing %q: %s", word, mayCommitLine)
		}
	}
}
