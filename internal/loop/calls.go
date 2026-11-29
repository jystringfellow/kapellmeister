package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type leadRequest struct {
	Part  string
	Brief string
}

func parseRequests(reply string, allowed []string, limit int) ([]leadRequest, error) {
	var block strings.Builder
	found, inside, selected := false, false, false
	count, closed, trailing := 0, false, false
	var marker byte
	var width int
	for _, line := range strings.Split(reply, "\n") {
		if closed && strings.TrimSpace(line) != "" {
			trailing = true
		}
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
						count++
						block.Reset()
					}
					continue
				}
				if c == marker && n >= width && rest == "" {
					inside = false
					if selected {
						closed = true
					}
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
	if count > 1 {
		return nil, fmt.Errorf("exactly one km-requests block is required")
	}
	if trailing {
		return nil, fmt.Errorf("km-requests block must end the reply")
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
		if !hasBrief || bytes.Equal(brief, []byte("null")) || json.Unmarshal(brief, &request.Brief) != nil {
			return nil, fmt.Errorf("request %d has invalid brief", i+1)
		}
		request.Brief = strings.ReplaceAll(request.Brief, "\r\n", "\n")
		for _, r := range request.Brief {
			if unicode.IsControl(r) && r != '\n' && r != '\t' {
				return nil, fmt.Errorf("request %d has invalid brief: control character %U; only newline and tab are allowed", i+1, r)
			}
		}
		if strings.TrimSpace(request.Brief) == "" || len(request.Brief) > 32768 {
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
	if spec.parallel() == 1 {
		out.WriteString("km plays requests one at a time; none is told another's reply, so dependent work goes in a later turn. Called chairs only reply and never edit the worktree. A request that edits or commits is undone and fails. Requests in any other form are not played.\n")
	} else {
		fmt.Fprintf(&out, "km plays up to %d requests at once, each chair playing one at a time; none is told another's reply, so dependent work goes in a later turn. Called chairs only reply and never edit the worktree. A request that edits or commits is undone and fails. When a turn has more than one request, km cannot tell which one made a change, so a change to the worktree, HEAD or km's run files is undone and fails every request of that turn. Requests in any other form are not played.\n", spec.parallel())
	}
	if turn == spec.Turns {
		out.WriteString("On this last turn no further requests will be played; finish and end with exactly one km-requests fenced block holding [], followed only by whitespace.\n")
	} else {
		out.WriteString("End your reply with exactly one fenced block with info string km-requests containing a JSON array of {\"part\": \"...\", \"brief\": \"...\"}. Use [] when work is done and no more turns are wanted; nothing but whitespace may follow the block.\n")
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
	runDir := filepath.Dir(filepath.Join(e.Config.Worktree, index))
	if err := e.writeRunFile(index, nil, 0600); err != nil {
		return "", err
	}
	kept := []string{index}
	var indexErr error
	appendIndex := func(line string) {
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
	previous, err := e.leadLookAt(spec, lookAt{})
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
		replacement := e.replacementBrief(spec, hand, path, chair)
		if replacement != "" {
			replacement += "\nRequest index: " + index + "\n" + results + callsContract(spec, counts, turn, chair.Reply == ReplyMessage)
		}
		var requests []leadRequest
		check := func(reply, source string) error {
			if source == ReplyScreen {
				return fmt.Errorf("screen reply drops fenced blocks")
			}
			var err error
			requests, err = parseRequests(reply, spec.Calls, limit)
			return err
		}
		before, err := e.headState()
		if err != nil {
			return "", err
		}
		lead := Step{LastTurn: turn == spec.Turns, Name: spec.Name, Round: round, Turn: turn, Chair: chair, ReplyPath: path, Prompt: prompt, replacementPrompt: replacement, Check: check}
		var earlier, accepted []string
		for _, file := range kept {
			if strings.Contains(file, ".request-") && !strings.HasSuffix(file, ".brief.md") {
				accepted = append(accepted, file)
			} else if strings.Contains(file, ".turn-") && !strings.Contains(file, ".request-") {
				earlier = append(earlier, file)
			}
		}
		lead.fallbackLead = fmt.Sprintf("You replace the lead of this step, whose provider stopped serving at turn %d. Its unwritten reasoning is lost. Before acting, read the request index %s, the earlier turn files %s and the accepted replies %s.", turn, index, firstSet(strings.Join(earlier, ", "), "none"), firstSet(strings.Join(accepted, ", "), "none"))
		if spec.Commits {
			cursor := before.Commit
			lead.commits = func() []string {
				after, err := e.headState()
				if err != nil || after.Ref != before.Ref {
					return nil
				}
				if _, err := e.gitOutput("--no-replace-objects", "merge-base", "--is-ancestor", cursor, after.Commit); err != nil {
					return nil
				}
				out, err := e.gitOutput("--no-replace-objects", "rev-list", "--reverse", "--topo-order", cursor+".."+after.Commit)
				if err != nil {
					return nil
				}
				cursor = after.Commit
				return strings.Fields(out)
			}
		}
		if err := e.clearRunPath(path); err != nil {
			return "", err
		}
		if spec.Writes == "reply" {
			errs, guardErr := e.readOnlySteps(ctx, []Step{lead})
			if guardErr != nil {
				err = guardErr
			} else {
				err = errs[0]
			}
		} else {
			_, err = e.replayStep(ctx, lead, true, spec.Commits)
		}
		if headErr := e.checkLeadHead(spec, round, turn, before); headErr != nil {
			return "", headErr
		}
		if err != nil {
			return "", err
		}
		kept = append(kept, path)
		if len(requests) == 0 {
			return path, nil
		}
		last := turn == spec.Turns
		var cp lookAt
		if !last {
			cp, err = e.leadLookAt(spec, previous)
			if err != nil {
				return "", err
			}
			previous = cp
		}
		steps := make([]Step, 0, len(requests))
		keys := make([]string, 0, len(requests))
		lines := make([]string, len(requests))
		for i, request := range requests {
			base := fmt.Sprintf("%s.turn-%d.request-%d%s", spec.Name, turn, i+1, suffix)
			briefPath, replyPath := e.rel(base+".brief.md"), e.rel(base+".md")
			if err := e.writeRunFile(briefPath, []byte(request.Brief), 0600); err != nil {
				return "", err
			}
			kept = append(kept, briefPath)
			if last {
				lines[i] = fmt.Sprintf("turn=%d request=%d part=%s brief=%s refused=turn limit reached", turn, i+1, request.Part, briefPath)
				e.record(Record{RunID: e.Config.RunID, Round: round, Step: "request-refused", Turn: turn, RequestedBy: spec.Name, Request: i + 1, Part: request.Part, Detail: "turn limit reached"})
				continue
			}
			available := e.Config.Chairs.Of(request.Part)
			chairIndex := cursors[request.Part] % len(available)
			called := available[chairIndex]
			key := "address:" + called.Address
			if called.Address == "" {
				key = fmt.Sprintf("part:%s:%d", request.Part, chairIndex)
			}
			keys = append(keys, key)
			cursors[request.Part]++
			prompt, err := e.requestBrief(request.Part, called, request.Brief, replyPath, cp.Line)
			if err != nil {
				return "", err
			}
			replacement := ""
			if part, ok := e.playingScore().Part(request.Part); ok && called.SuppliesPart(part.From, part.FromSHA256) {
				replacement, err = e.requestBrief(request.Part, ordinaryChair(called), request.Brief, replyPath, cp.Line)
				if err != nil {
					return "", err
				}
			}
			steps = append(steps, Step{Name: spec.Name, PartName: request.Part, Turn: turn, RequestedBy: spec.Name, Request: i + 1, Round: round, Chair: called, ChairName: fmt.Sprintf("%s-%d", request.Part, i+1), ReplyPath: replyPath, Prompt: prompt, replacementPrompt: replacement})
			lines[i] = fmt.Sprintf("turn=%d request=%d part=%s chair=%s brief=%s", turn, i+1, request.Part, firstSet(called.Address, called.String()), briefPath)
		}
		if last {
			e.progress("  %s: turn limit reached", spec.Name)
			e.record(Record{RunID: e.Config.RunID, Round: round, Step: "turn-limit", Turn: turn, RequestedBy: spec.Name, Detail: "turn limit reached"})
		} else {
			snapshot, snapErr := e.takeSnapshot()
			if snapErr != nil {
				return "", snapErr
			}
			head, headErr := e.headState()
			if headErr != nil {
				return "", headErr
			}
			results = "Replies from the previous turn:\n"
			if spec.parallel() > 1 {
				var batchErr error
				results, kept, batchErr = e.playCallBatch(ctx, spec, steps, keys, lines, kept, runDir, snapshot, head, appendIndex, &indexErr)
				if batchErr != nil {
					return "", batchErr
				}
			} else {
				for i, step := range steps {
					if err := ctx.Err(); err != nil {
						return "", err
					}
					appendIndex(lines[i])
					if indexErr != nil {
						return "", indexErr
					}
					if err := e.clearRunPath(step.ReplyPath); err != nil {
						return "", err
					}
					files, err := e.readRunFiles(kept)
					if err != nil {
						return "", fmt.Errorf("read km's run files before request %d: %w", step.Request, err)
					}
					var reqErr error
					for {
						if e.Fallback != nil && e.Fallback.Current != nil {
							step.Chair = e.Fallback.Current(step.Chair)
						}
						_, reqErr = e.step(ctx, step)
						cutErr := reqErr

						var reportTree func(bool)
						reqErr, reportTree, err = e.guardRequest(snapshot, head, step, reqErr)
						if err != nil {
							return "", err
						}
						if info, err := os.Lstat(runDir); err != nil || !info.IsDir() {
							if reportTree != nil {
								reportTree(false)
							}
							return "", e.recordRunDirectoryLost(step)
						}
						changed, err := e.restoreRunFiles(files)
						if err != nil {
							if reportTree != nil {
								reportTree(false)
							}
							return "", fmt.Errorf("request %d by %s changed km's run files: %w", step.Request, requestChair(step), err)
						}
						var reportFiles func(bool)
						if len(changed) > 0 {
							reqErr, reportFiles = e.recordRunFilesRestore(step, changed)
						} else if reqErr == nil {
							kept = append(kept, step.ReplyPath)
						}
						if stopped(cutErr) != nil && e.fallbackOn(step.Chair) && ctx.Err() == nil {
							if nextErr := e.replaceStopped(ctx, &step, cutErr, FallbackPoint{}); nextErr != nil {
								reqErr = nextErr
								if reportTree != nil {
									reportTree(false)
								}
								if reportFiles != nil {
									reportFiles(false)
								}
								break
							}
							if reportTree != nil {
								reportTree(true)
							}
							if reportFiles != nil {
								reportFiles(true)
							}
							continue
						}
						if reportTree != nil {
							reportTree(false)
						}
						if reportFiles != nil {
							reportFiles(false)
						}
						break
					}
					line := fmt.Sprintf("turn=%d request=%d part=%s chair=%s", step.Turn, step.Request, step.PartName, firstSet(step.Chair.Address, step.Chair.String()))
					if reqErr != nil {
						line += " failed=" + cleanText(cancellationReason(ctx, reqErr))
						results += fmt.Sprintf("%s %s failed: %s\n", step.PartName, firstSet(step.Chair.Address, step.Chair.String()), cleanText(reqErr.Error()))
					} else {
						line += " reply=" + step.ReplyPath
						results += fmt.Sprintf("%s %s reply: %s\n", step.PartName, firstSet(step.Chair.Address, step.Chair.String()), step.ReplyPath)
					}
					appendIndex(line)
					if indexErr != nil {
						return "", indexErr
					}
					if err := ctx.Err(); err != nil {
						return "", err
					}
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

type headState struct{ Commit, Ref string }

func (e *Engine) headState() (headState, error) {
	commit, err := e.gitOutput("rev-parse", "HEAD")
	if err != nil {
		return headState{}, err
	}
	ref, err := e.gitOutput("rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return headState{}, err
	}
	return headState{strings.TrimSpace(commit), strings.TrimSpace(ref)}, nil
}
func (e *Engine) restoreHead(h headState) error {
	if h.Ref == "HEAD" {
		return e.git("update-ref", "--no-deref", "HEAD", h.Commit)
	}
	if err := e.git("update-ref", h.Ref, h.Commit); err != nil {
		return err
	}
	return e.git("symbolic-ref", "HEAD", h.Ref)
}
func (e *Engine) checkLeadHead(spec ScoreStep, round, turn int, before headState) error {
	after, err := e.headState()
	if err != nil {
		return err
	}
	if after == before {
		return nil
	}
	if spec.Commits && after.Ref == before.Ref {
		_, ancestorErr := e.gitOutput("--no-replace-objects", "merge-base", "--is-ancestor", before.Commit, after.Commit)
		if ancestorErr == nil {
			return nil
		}
		var exit *exec.ExitError
		if !errors.As(ancestorErr, &exit) || exit.ExitCode() != 1 {
			return ancestorErr
		}
	}
	err = fmt.Errorf("lead HEAD moved from %s (%s) to %s (%s)", before.Commit, quotedText(before.Ref), after.Commit, quotedText(after.Ref))
	e.record(Record{RunID: e.Config.RunID, Step: spec.Name, Round: round, Turn: turn, Error: err.Error()})
	return err
}
func (e *Engine) restoreRequestChanges(snapshot *workSnapshot, before headState) (headState, []string, int, bool, error) {
	after, headErr := e.headState()
	state, stateErr := e.treeState()
	tree, treeErr := e.currentSnapshotTree(snapshot)
	if headErr == nil && stateErr == nil && treeErr == nil && after == before && state == snapshot.State && tree == snapshot.Tree {
		return after, nil, 0, false, nil
	}
	paths, more := []string{"(paths unavailable)"}, 0
	if treeErr == nil {
		var err error
		paths, more, err = e.snapshotPaths(snapshot, tree)
		if err != nil {
			paths = []string{"(paths unavailable)"}
		} else if tree == snapshot.Tree && after != before {
			paths = []string{"(HEAD only)"}
		}
	}
	restoreErr := e.restoreHead(before)
	if restoreErr != nil {
		e.keepSnapshot = true
		restoreErr = fmt.Errorf("restore HEAD: %w; saved work tree %s is in %s", restoreErr, snapshot.Tree, snapshot.Dir)
	} else {
		restoreErr = e.restoreSnapshot(snapshot)
	}
	return after, paths, more, true, restoreErr
}

func (e *Engine) guardRequest(snapshot *workSnapshot, before headState, step Step, reqErr error) (error, func(bool), error) {
	after, paths, more, changed, restoreErr := e.restoreRequestChanges(snapshot, before)
	if !changed {
		return reqErr, nil, nil
	}
	chair := step.Chair
	who := requestChair(step)
	change := "changed the worktree"
	if after != before {
		change = fmt.Sprintf("moved HEAD from %s (%s) to %s (%s)", before.Commit, quotedText(before.Ref), after.Commit, quotedText(after.Ref))
	}
	restore := Record{RunID: e.Config.RunID, Step: "restore", Round: step.Round, Turn: step.Turn, Request: step.Request, RequestedBy: step.RequestedBy, ChairName: step.ChairName, Chair: &chair, Paths: paths, PathsMore: more, TreeChanged: true, Error: "worktree modified"}
	if restoreErr != nil {
		e.restores = append(e.restores, Restore{Step: step.Name, Round: step.Round, Chairs: []string{who}, Paths: paths, PathsMore: more, Outcome: "restore failed", Saved: snapshot.Dir})
		restore.Detail = who + ": " + change + "; work not restored; saved in " + snapshot.Dir + "; step failed"
		e.record(restore)
		return nil, nil, fmt.Errorf("request %d by %s %s: %w", step.Request, who, change, restoreErr)
	}
	report := func(replayed bool) {
		outcome := "request failed"
		if replayed {
			outcome = "replayed"
		}
		e.restores = append(e.restores, Restore{Step: step.Name, Round: step.Round, Chairs: []string{who}, Paths: paths, PathsMore: more, Outcome: outcome})
		restore.Restored = true
		detail := "request failed"
		if replayed {
			detail = "request replayed"
		}
		restore.Detail = who + ": " + change + "; work restored; " + detail
		e.record(restore)
		e.progress("  %s %s: %s; work restored", who, change, strings.Join(paths, ", "))
	}
	if after != before {
		return errors.New("moved HEAD; work restored"), report, nil
	}
	return errors.New("changed the worktree; work restored"), report, nil
}

func requestChair(step Step) string {
	return strings.TrimSpace(step.ChairName + " " + step.Chair.String())
}

func quotedText(s string) string {
	quoted := strconv.Quote(s)
	return quoted[1 : len(quoted)-1]
}

type runFile struct {
	data []byte
	mode os.FileMode
}

func (e *Engine) readRunFiles(paths []string) (map[string]runFile, error) {
	files := map[string]runFile{}
	for _, rel := range paths {
		path := filepath.Join(e.Config.Worktree, rel)
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", rel)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		files[rel] = runFile{data: data, mode: info.Mode().Perm()}
	}
	return files, nil
}

func (e *Engine) restoreRunFiles(files map[string]runFile) ([]string, error) {
	var changed []string
	for rel, want := range files {
		path := filepath.Join(e.Config.Worktree, rel)
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm() == want.mode {
			if got, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(got, want.data) {
				continue
			}
		}
		if err := e.clearRunPath(rel); err != nil {
			return nil, err
		}
		if err := e.writeRunFile(rel, want.data, want.mode); err != nil {
			return nil, err
		}
		changed = append(changed, rel)
	}
	slices.Sort(changed)
	return changed, nil
}

func (e *Engine) clearRunPath(rel string) error {
	path := filepath.Join(e.Config.Worktree, rel)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return os.Remove(path)
}

func (e *Engine) writeRunFile(rel string, data []byte, mode os.FileMode) error {
	if err := e.clearRunPath(rel); err != nil {
		return err
	}
	path := filepath.Join(e.Config.Worktree, rel)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(path, mode)
	}
	return err
}

func (e *Engine) recordRunDirectoryLost(step Step) error {
	chair := step.Chair
	who := requestChair(step)
	e.record(Record{RunID: e.Config.RunID, Step: "restore", Round: step.Round, Turn: step.Turn, Request: step.Request, RequestedBy: step.RequestedBy, ChairName: step.ChairName, Chair: &chair, Error: "run directory removed or replaced", Detail: who + ": removed or replaced the run directory; nothing restored; step failed"})
	return fmt.Errorf("request %d by %s removed or replaced the run directory; nothing restored", step.Request, who)
}

func (e *Engine) recordRunFilesRestore(step Step, changed []string) (error, func(bool)) {
	chair := step.Chair
	who := requestChair(step)
	more := max(0, len(changed)-10)
	paths := changed[:min(10, len(changed))]
	report := func(replayed bool) {
		outcome, detail := "request failed", "request failed"
		if replayed {
			outcome, detail = "replayed", "request replayed"
		}
		e.restores = append(e.restores, Restore{Step: step.Name, Round: step.Round, Chairs: []string{who}, Paths: paths, PathsMore: more, Outcome: outcome, RunFiles: true})
		e.record(Record{RunID: e.Config.RunID, Step: "restore", Round: step.Round, Turn: step.Turn, Request: step.Request, RequestedBy: step.RequestedBy, ChairName: step.ChairName, Chair: &chair, Paths: paths, PathsMore: more, Restored: true, Error: "run files modified", Detail: who + ": changed km's run files; restored; " + detail})
		e.progress("  %s changed km's run files: %s; restored", who, strings.Join(paths, ", "))
	}
	return errors.New("changed km's run files; restored"), report
}

func callsNudge(last, message bool) string {
	text := "\nEnd the reply with exactly one km-requests fenced block containing a JSON array of {\"part\": \"...\", \"brief\": \"...\"}; use [] when done. Requests in any other form are not played. Nothing may follow the block.\n"
	if last {
		text += "This is the last turn: no further requests will be played; finish with [].\n"
	}
	if message {
		text += "Put the block inside the bracketed final message.\n"
	}
	return text
}
