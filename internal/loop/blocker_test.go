package loop

import "testing"

func TestClaudeCodesPermissionPromptIsABlocker(t *testing.T) {
	screen := `Permission rule Bash(cp*) requires confirmation for this command.
 Do you want to proceed?
 ❯ 1. Yes
   2. No
Esc to cancel · Tab to amend`
	if got := FindBlocker(screen); got != "Permission rule Bash(cp*) requires confirmation for this command." {
		t.Fatalf("blocker = %q", got)
	}
}

func TestEveryExistingPromptKindRemainsABlocker(t *testing.T) {
	for _, line := range []string{"Do you trust the files in this folder?", "Hook needs review", "Please sign in", "Please log in", "Authentication required", "Please approve", "Allow Bash to run", "Do you want to proceed?"} {
		t.Run(line, func(t *testing.T) {
			if got := FindBlocker(line); got != line {
				t.Fatalf("blocker = %q", got)
			}
		})
	}
}

func TestAntigravityAutoModePlaceholderIsNotABlocker(t *testing.T) {
	const placeholder = "> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)"
	for _, model := range []string{"Gemini 4 Neon", "Claude Sonnet 5.5"} {
		t.Run(model, func(t *testing.T) {
			screen := placeholder + "\n? for shortcuts                                  auto · " + model + " · high"
			if got := FindBlocker(screen); got != "" {
				t.Errorf("idle screen reported as a blocker: %q", got)
			}
			const prompt = "Permission rule Bash(cp*) requires confirmation for this command."
			if got := FindBlocker(screen + "\n" + prompt); got != prompt {
				t.Errorf("blocker = %q, want %q", got, prompt)
			}
		})
	}
}
