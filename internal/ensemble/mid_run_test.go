package ensemble

import (
	"encoding/json"
	"testing"
)

func TestAMidRunChangeLineSaysWhereItHappenedAndBothProviders(t *testing.T) {
	change := SeatChange{Address: "review.lead@thorough", BlockedAgent: "copilot", BlockedProvider: "copilot_cli", SeatedAgent: "claude", SeatedProvider: "claude_code", Reason: "Usage limit reached", Mid: &MidRun{Step: "review", Round: 2}}
	want := "review.lead@thorough: copilot (copilot_cli) stopped serving at review round 2 (untrusted text from the agent's pane: Usage limit reached); claude (claude_code) takes the seat"
	if got := SeatLines([]SeatChange{change}, nil)[0]; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAPreflightChangeKeepsItsLineAndJSONByteForByte(t *testing.T) {
	change := SeatChange{Address: "review.lead@thorough", BlockedAgent: "a", SeatedAgent: "b", Reason: "limit"}
	want := "review.lead@thorough: a was BLOCKED (untrusted text from the agent's pane: limit); b takes the seat"
	if got := SeatLines([]SeatChange{change}, nil)[0]; got != want {
		t.Fatalf("got %q", got)
	}
	b, err := json.Marshal(change)
	if err != nil {
		t.Fatal(err)
	}
	expected := `{"address":"review.lead@thorough","blocked_agent":"a","blocked_provider":"","reason":"limit","seated_agent":"b","seated_provider":"","tried":[],"overlaps":[]}`
	if string(b) != expected {
		t.Fatalf("got %s", b)
	}
}

func TestAMidRunSeatFailureDescribesItsLocationAndSavedWork(t *testing.T) {
	change := SeatChange{Address: "a", BlockedAgent: "one", BlockedProvider: "p", SeatedAgent: "two", SeatedProvider: "q", Reason: "boot failed", Mid: &MidRun{Step: "calls", Round: 1, Turn: 2, Request: 3, SeatFailed: true, MemoryLost: true, Saved: "/tmp/snapshot", Paths: []string{"a.go", "b.go"}, PathsMore: 2}}
	want := "a: one (p) could not be seated at calls round 1 turn 2 request 3 (untrusted boot error: boot failed); two (q) takes the seat; its earlier conversation is lost; partial work saved in /tmp/snapshot (a.go, b.go (+2 more))"
	if got := SeatLines([]SeatChange{change}, nil)[0]; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
