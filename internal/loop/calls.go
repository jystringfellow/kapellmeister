package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

type leadRequest struct {
	Part  string
	Brief string
}

func parseRequests(reply string, allowed []string, limit int) ([]leadRequest, error) {
	var block strings.Builder
	found, inside, selected := false, false, false
	var marker byte
	var width int
	for _, line := range strings.Split(reply, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if indent <= 3 && len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			c, n := trimmed[0], 0
			for n < len(trimmed) && trimmed[n] == c {
				n++
			}
			if n >= 3 {
				rest := strings.TrimSpace(trimmed[n:])
				if !inside {
					if c == '`' && strings.ContainsRune(rest, '`') {
						continue
					}
					inside, marker, width = true, c, n
					selected = rest == "km-requests"
					if selected {
						found = true
						block.Reset()
					}
					continue
				}
				if c == marker && n >= width && rest == "" {
					inside = false
					selected = false
					continue
				}
			}
		}
		if inside && selected {
			block.WriteString(line)
			block.WriteByte('\n')
		}
	}
	if inside && selected {
		return nil, fmt.Errorf("unclosed km-requests block")
	}
	if !found {
		return nil, fmt.Errorf("missing km-requests block")
	}
	var raw json.RawMessage
	decoder := json.NewDecoder(strings.NewReader(block.String()))
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("invalid km-requests JSON: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("invalid km-requests JSON: trailing data")
	}
	if len(raw) == 0 || raw[0] != '[' {
		return nil, fmt.Errorf("km-requests must be a JSON array")
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("invalid km-requests JSON array: %w", err)
	}
	if len(entries) > limit {
		return nil, fmt.Errorf("request count exceeds limit %d", limit)
	}
	requests := make([]leadRequest, 0, len(entries))
	for i, entry := range entries {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entry, &fields); err != nil || fields == nil {
			return nil, fmt.Errorf("request %d must be an object", i+1)
		}
		dec := json.NewDecoder(bytes.NewReader(entry))
		_, _ = dec.Token()
		seen := map[string]bool{}
		for dec.More() {
			token, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key := token.(string)
			if seen[key] {
				return nil, fmt.Errorf("request %d has duplicate field %q", i+1, key)
			}
			seen[key] = true
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				return nil, err
			}
		}
		for key := range fields {
			if key != "part" && key != "brief" {
				return nil, fmt.Errorf("request %d has unknown field %q", i+1, key)
			}
		}
		var request leadRequest
		part, hasPart := fields["part"]
		brief, hasBrief := fields["brief"]
		if !hasPart || bytes.Equal(part, []byte("null")) || json.Unmarshal(part, &request.Part) != nil || !slices.Contains(allowed, request.Part) {
			return nil, fmt.Errorf("request %d has invalid part", i+1)
		}
		if !hasBrief || bytes.Equal(brief, []byte("null")) || json.Unmarshal(brief, &request.Brief) != nil || strings.TrimSpace(request.Brief) == "" || len(request.Brief) > 32768 {
			return nil, fmt.Errorf("request %d has invalid brief", i+1)
		}
		requests = append(requests, request)
	}
	return requests, nil
}

func callsContract(spec ScoreStep, chairs map[string]int, turn int, message bool) string {
	var out strings.Builder
	out.WriteString("\nCalled parts and seated chairs:\n")
	limit := spec.Requests
	total := 0
	for _, part := range spec.Calls {
		noun := "chairs"
		if chairs[part] == 1 {
			noun = "chair"
		}
		fmt.Fprintf(&out, "- %s: %d %s\n", part, chairs[part], noun)
		total += chairs[part]
	}
	if limit == 0 {
		limit = total
	}
	noun := "requests"
	if limit == 1 {
		noun = "request"
	}
	fmt.Fprintf(&out, "Turns left including this one: %d. At most %d %s in one turn.\n", spec.Turns-turn+1, limit, noun)
	out.WriteString("Every request in a turn runs in parallel; work depending on another request goes in a later turn. Called chairs only reply and never edit the worktree. Requests in any other form are not played.\n")
	if turn == spec.Turns {
		out.WriteString("On this last turn no further requests will be played; finish and end with a km-requests fenced block holding [].\n")
	} else {
		out.WriteString("End your reply with a fenced block with info string km-requests containing a JSON array of {\"part\": \"...\", \"brief\": \"...\"}. Use [] when work is done and no more turns are wanted.\n")
	}
	if message {
		out.WriteString("Put the block inside the bracketed final message.\n")
	}
	return out.String()
}

func (e *Engine) playCalls(ctx context.Context, spec ScoreStep, round int, chair Chair, hand handoff) (string, error) {
	counts := map[string]int{}
	total := 0
	for _, part := range spec.Calls {
		counts[part] = len(e.Config.Chairs.Of(part))
		total += counts[part]
		if counts[part] == 0 {
			return "", fmt.Errorf("no chairs configured for called part %q", part)
		}
	}
	limit := spec.Requests
	if limit == 0 {
		limit = total
	}
	suffix := ""
	if round > 0 {
		suffix = fmt.Sprintf("-%d", round)
	}
	index := e.rel(spec.Name + suffix + ".index.md")
	if err := os.WriteFile(filepath.Join(e.Config.Worktree, index), nil, 0600); err != nil {
		return "", err
	}
	var indexMu sync.Mutex
	var indexErr error
	appendIndex := func(line string) {
		indexMu.Lock()
		defer indexMu.Unlock()
		if indexErr != nil {
			return
		}
		file, err := os.OpenFile(filepath.Join(e.Config.Worktree, index), os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			indexErr = err
			return
		}
		_, indexErr = fmt.Fprintln(file, line)
		if err := file.Close(); indexErr == nil {
			indexErr = err
		}
	}
	previous, err := e.checkpoint("", spec.Writes != "reply")
	if err != nil {
		return "", err
	}
	cursors := map[string]int{}
	results := ""
	for turn := 1; turn <= spec.Turns; turn++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := e.lowDisk(); err != nil {
			return "", err
		}
		path := e.rel(fmt.Sprintf("%s.turn-%d%s.md", spec.Name, turn, suffix))
		prompt := e.brief(spec, hand, path, chair) + "\nRequest index: " + index + "\n" + results + callsContract(spec, counts, turn, chair.Reply == ReplyMessage)
		var requests []leadRequest
		check := func(reply, source string) error {
			if source == ReplyScreen {
				return fmt.Errorf("screen reply drops fenced blocks")
			}
			var err error
			requests, err = parseRequests(reply, spec.Calls, limit)
			return err
		}
		lead := Step{LastTurn: turn == spec.Turns, Name: spec.Name, Round: round, Turn: turn, Chair: chair, ReplyPath: path, Prompt: prompt, Check: check}
		if spec.Writes == "reply" {
			errs, guardErr := e.readOnlySteps(ctx, []Step{lead})
			if guardErr != nil {
				return "", guardErr
			}
			err = errs[0]
		} else {
			_, err = e.step(ctx, lead)
		}
		if err != nil {
			return "", err
		}
		if len(requests) == 0 {
			return path, nil
		}
		last := turn == spec.Turns
		var cp lookAt
		if !last {
			cp, err = e.checkpoint(previous.Ref, spec.Writes != "reply")
			if err != nil {
				return "", err
			}
			previous = cp
		}
		steps := make([]Step, 0, len(requests))
		lines := make([]string, len(requests))
		for i, request := range requests {
			base := fmt.Sprintf("%s.turn-%d.request-%d%s", spec.Name, turn, i+1, suffix)
			briefPath, replyPath := e.rel(base+".brief.md"), e.rel(base+".md")
			if err := os.WriteFile(filepath.Join(e.Config.Worktree, briefPath), []byte(request.Brief), 0600); err != nil {
				return "", err
			}
			if last {
				lines[i] = fmt.Sprintf("turn=%d request=%d part=%s brief=%s refused=turn limit reached", turn, i+1, request.Part, briefPath)
				e.record(Record{RunID: e.Config.RunID, Round: round, Step: "request-refused", Turn: turn, RequestedBy: spec.Name, Request: i + 1, Part: request.Part, Detail: "turn limit reached"})
				continue
			}
			available := e.Config.Chairs.Of(request.Part)
			called := available[cursors[request.Part]%len(available)]
			cursors[request.Part]++
			prompt, err := e.requestBrief(request.Part, called, request.Brief, replyPath, cp.Line)
			if err != nil {
				return "", err
			}
			steps = append(steps, Step{Name: spec.Name, PartName: request.Part, Turn: turn, RequestedBy: spec.Name, Request: i + 1, Concurrent: true, Round: round, Chair: called, ChairName: fmt.Sprintf("%s-%d", request.Part, i+1), ReplyPath: replyPath, Prompt: prompt})
			lines[i] = fmt.Sprintf("turn=%d request=%d part=%s chair=%s brief=%s", turn, i+1, request.Part, firstSet(called.Address, called.String()), briefPath)
		}
		if last {
			e.progress("  %s: turn limit reached", spec.Name)
			e.record(Record{RunID: e.Config.RunID, Round: round, Step: "turn-limit", Turn: turn, RequestedBy: spec.Name, Detail: "turn limit reached"})
		} else {
			for i := range steps {
				appendIndex(lines[i])
				steps[i].Ended = func(step Step, err error) {
					line := fmt.Sprintf("turn=%d request=%d part=%s chair=%s", step.Turn, step.Request, step.PartName, firstSet(step.Chair.Address, step.Chair.String()))
					if step.Retry > 0 {
						line += fmt.Sprintf(" retry=%d", step.Retry)
					}
					if err != nil {
						line += " failed=" + cleanText(cancellationReason(ctx, err))
					} else {
						line += " reply=" + step.ReplyPath
					}
					appendIndex(line)
				}
			}
			if indexErr != nil {
				return "", indexErr
			}
			errs, guardErr := e.readOnlyStepsThen(ctx, steps, nil)
			if indexErr != nil {
				return "", indexErr
			}
			if guardErr != nil {
				return "", guardErr
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			results = "Replies from the previous turn:\n"
			for i, step := range steps {
				if errs[i] != nil {
					reason := cleanText(errs[i].Error())
					results += fmt.Sprintf("%s %s failed: %s\n", step.PartName, firstSet(step.Chair.Address, step.Chair.String()), reason)
				} else {
					results += fmt.Sprintf("%s %s reply: %s\n", step.PartName, firstSet(step.Chair.Address, step.Chair.String()), step.ReplyPath)
				}
			}
		}
		if last {
			for _, line := range lines {
				appendIndex(line)
			}
			if indexErr != nil {
				return "", indexErr
			}
		}
		if last {
			return path, nil
		}
	}
	return "", fmt.Errorf("step %s has no turns", spec.Name)
}
