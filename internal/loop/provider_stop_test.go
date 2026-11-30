package loop

import (
	"context"
	"strings"
	"testing"
)

func TestEveryProviderStopPatternMatchesItsMessageAndNotItsNearMiss(t *testing.T) {
	cases := []struct{ positive, near string }{
		{"You've hit your usage limit", "You might hit your usage limit"},
		{"You have reached your usage limit", "You have nearly reached your usage limit"},
		{"YOU’VE REACHED YOUR Fable LIMIT", "You have reached a usage limit"},
		{"You’re out of usage credits", "You're not out of usage credits"},
		{"You are out of usage credits", "You are not out of usage credits"},
		{"Your org is out of usage", "Your org is not out of usage"},
		{"Usage limit reached", "Usage limit nearly reached"},
		{"Credit balance is too low", "Credit balance is not too low"},
		{"Exceeded its Copilot budget", "Exceeded its projected Copilot budget"},
		{"Individual quota reached", "Individual quota nearly reached"},
		{"Exceeded retry limit, last status: 429", "Exceeded retry limit, last status: 500"},
	}
	for _, tc := range cases {
		t.Run(tc.positive, func(t *testing.T) {
			if got := FindProviderStop(tc.positive, ""); got == "" {
				t.Errorf("did not match %q", tc.positive)
			}
			if got := FindProviderStop(tc.near, ""); got != "" {
				t.Errorf("matched near miss %q: %q", tc.near, got)
			}
		})
	}
}

func TestProviderStopsDoNotIncludePermissionRequestsAuthenticationOrAgentProse(t *testing.T) {
	for _, screen := range []string{
		"Usage limit reached\nDo you want to proceed?\nEsc to cancel",
		"● Usage limit reached\nDo you want to proceed?",
		"Please run /login",
		"Please log out and sign in again",
		"The documentation now says \"Usage limit reached\".",
		"Usage limit reached is a phrase the documentation uses.",
		"Usage limit reached. The test now checks this phrase.",
		"Usage limit reached\nPlease run /login",
		"You've reached your policy limit",
		"You've reached your safety limit",
	} {
		if got := FindProviderStop(screen, ""); got != "" {
			t.Errorf("unexpected provider stop: %q", got)
		}
	}
}

func TestAvailabilityBannerMayHaveALeadingMarkerOrAKnownDisplaySuffix(t *testing.T) {
	for _, line := range []string{
		"Usage limit reached ∙ resets 3pm",
		"You've hit your usage limit. Upgrade to continue.",
		"⎿ Usage limit reached",
	} {
		if got := FindProviderStop(line, ""); got != line {
			t.Errorf("banner=%q matched=%q", line, got)
		}
	}
}

func TestUnconfirmedAvailabilityBannerFormsAndTheirNearMisses(t *testing.T) {
	for _, tc := range []struct{ name, positive, near string }{
		{"unconfirmed filled bullet", "● Usage limit reached", "● Usage limit reached is an example"},
		{"unconfirmed CLI bullet", "⏺ Usage limit reached", "⏺ The documentation says Usage limit reached"},
		{"unconfirmed five-hour limit", "5-hour limit reached ∙ resets 2pm", "5-hour limit nearly reached"},
		{"unconfirmed weekly limit", "Weekly limit reached ∙ resets 3pm", "Weekly limit reached ∙ permission denied"},
		{"unconfirmed reset sentence", "You've hit your usage limit. Your limit will reset at 3pm.", "You've hit your usage limit. Your limit will reset at 3pm. This is an example."},
		{"unconfirmed wrapped banner", "You've hit your usage\nlimit ∙ resets 3pm", "You've hit your usage\nlimit ∙ access denied"},
		{"unconfirmed structured rate limit", `API Error: 429 {"type":"error","error":{"type":"rate_limit_error"}}`, `API Error: 429 {"type":"error","error":{"type":"authentication_error"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FindProviderStop(tc.positive, ""); got == "" {
				t.Errorf("did not match %q", tc.positive)
			}
			if got := FindProviderStop(tc.near, ""); got != "" {
				t.Errorf("matched near miss %q: %q", tc.near, got)
			}
			if got := FindProviderStop(tc.positive, tc.positive); got != "" {
				t.Errorf("matched quoted banner: %q", got)
			}
		})
	}
}

func TestUnconfirmedWrappedBannerMustFitInsideTheLastEightLines(t *testing.T) {
	screen := "You've hit your usage\nlimit ∙ resets 3pm\n" + strings.Repeat("ordinary line\n", 7)
	if got := FindProviderStop(screen, ""); got != "" {
		t.Fatalf("matched outside the pane window: %q", got)
	}
}

func TestAQuotedOrTruncatedStructuredRateLimitIsNotAStop(t *testing.T) {
	for _, screen := range []string{
		"API Error: 429 rate_limit_error is an example",
		`API Error: 429 {"type":"rate_limit_error"} trailing prose`,
		`API Error: 429 {"type":"rate_limit_error","message":"access denied"}`,
		`API Error: 429 {"type":"authentication_error","error":{"type":"rate_limit_error"}}`,
	} {
		if got := FindProviderStop(screen, ""); got != "" {
			t.Errorf("unexpected provider stop: %q", got)
		}
	}
}

func TestOverlongAvailabilityLineIsNotAStop(t *testing.T) {
	if got := FindProviderStop("Usage limit reached ∙ resets "+strings.Repeat("x", 300), ""); got != "" {
		t.Fatalf("overlong line matched: %q", got)
	}
}

func TestAProviderStopIsReadOnlyFromTheLastLinesOfThePane(t *testing.T) {
	screen := "Usage limit reached\n" + strings.Repeat("ordinary line\n", 8)
	if got := FindProviderStop(screen, ""); got != "" {
		t.Fatalf("matched old line: %q", got)
	}
}

func TestAPhraseQuotedFromThePromptIsNotAStop(t *testing.T) {
	if got := FindProviderStop("│ Usage limit reached", "Report when Usage limit reached in the pane"); got != "" {
		t.Fatalf("matched prompt: %q", got)
	}
}

func TestABoxedPhraseQuotedFromThePromptIsNotAStop(t *testing.T) {
	if got := FindProviderStop("│ Usage limit reached │", "Report when Usage limit reached in the pane"); got != "" {
		t.Fatalf("matched prompt: %q", got)
	}
}

func TestAProviderStopIsReadOnlyFromAnEligibleTerminalStatus(t *testing.T) {
	for _, tc := range []struct {
		status string
		match  bool
	}{{"idle", true}, {"completed", true}, {"error", true}, {"waiting_user_answer", false}, {"processing", false}, {"unknown", false}, {"", false}} {
		t.Run(tc.status, func(t *testing.T) {
			w := &fakeWatcher{terminals: []WatchedTerminal{{ID: "t", Status: tc.status}}, screens: map[string]string{"t": "Usage limit reached"}}
			e := &Engine{Watcher: w}
			got, err := e.providerStopLine(context.Background(), "t", "")
			if err != nil || (got != "") != tc.match {
				t.Fatalf("status=%q got=%q err=%v", tc.status, got, err)
			}
			if !tc.match && len(w.reads) != 0 {
				t.Fatalf("screen read for %q", tc.status)
			}
		})
	}
	w := &fakeWatcher{screens: map[string]string{"t": "Usage limit reached"}}
	if got, err := (&Engine{Watcher: w}).providerStopLine(context.Background(), "t", ""); got != "" || err != nil {
		t.Fatalf("unlisted terminal matched: %q err=%v", got, err)
	}
}
