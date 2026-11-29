package loop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type callResult struct {
	index    int
	err      error
	duration time.Duration
}

func (e *Engine) playCallBatch(ctx context.Context, spec ScoreStep, steps []Step, keys, lines, kept []string, runDir string, snapshot *workSnapshot, head headState, appendIndex func(string), indexErr *error) (string, []string, error) {
	for _, line := range lines {
		appendIndex(line)
	}
	if *indexErr != nil {
		return "", kept, *indexErr
	}
	for _, step := range steps {
		if err := e.clearRunPath(step.ReplyPath); err != nil {
			return "", kept, err
		}
	}
	dirInfo, err := os.Lstat(runDir)
	if err != nil {
		return "", kept, err
	}
	files, err := e.readRunFiles(kept)
	if err != nil {
		if len(steps) == 1 {
			return "", kept, fmt.Errorf("read km's run files before request %d: %w", steps[0].Request, err)
		}
		return "", kept, fmt.Errorf("read km's run files before requests %s: %w", batchRequests(steps), err)
	}
	noun := "requests"
	if len(steps) == 1 {
		noun = "request"
	}
	e.progress("  %s turn %d: %d %s, up to %d at once", spec.Name, steps[0].Turn, len(steps), noun, spec.parallel())
	pending := make([]bool, len(steps))
	for i := range pending {
		pending[i] = true
	}
	results := make([]callResult, len(steps))
	started := make([]bool, len(steps))
	busy := map[string]bool{}
	done := make(chan callResult, len(steps))
	running := 0
	var startErr error
	for {
		if ctx.Err() == nil && startErr == nil {
			for i, step := range steps {
				if ctx.Err() != nil {
					break
				}
				if running >= spec.parallel() {
					break
				}
				if !pending[i] || busy[keys[i]] {
					continue
				}
				if err := e.clearRunPath(step.ReplyPath); err != nil {
					startErr = err
					break
				}
				pending[i] = false
				started[i] = true
				busy[keys[i]] = true
				running++
				go func(i int, step Step) {
					start := time.Now()
					_, err := e.step(ctx, step)
					d := time.Since(start)
					outcome := "replied"
					if err != nil {
						outcome = "failed"
					}
					e.progress("  %s turn %d request %d %s %s: %s in %s", step.Name, step.Turn, step.Request, step.PartName, firstSet(step.Chair.Address, step.Chair.String()), outcome, secs(d.Milliseconds()))
					done <- callResult{i, err, d}
				}(i, step)
			}
		}
		if running == 0 {
			break
		}
		r := <-done
		results[r.index] = r
		busy[keys[r.index]] = false
		running--
	}
	active := []Step{}
	for i, step := range steps {
		if started[i] {
			active = append(active, step)
		}
	}
	if len(active) > 0 {
		var guardErr error
		if len(steps) == 1 && len(active) == 1 {
			results[0].err, guardErr = e.guardRequest(snapshot, head, steps[0], results[0].err)
		} else if len(active) > 0 {
			guardErr = e.guardCallBatch(snapshot, head, active, results, started)
		}
		if guardErr != nil {
			return "", kept, guardErr
		}
		if info, err := os.Lstat(runDir); err != nil || !info.IsDir() || len(steps) > 1 && !os.SameFile(dirInfo, info) {
			if len(steps) == 1 {
				return "", kept, e.recordRunDirectoryLost(steps[0])
			}
			return "", kept, e.batchDirectoryLost(active)
		}
		changed, err := e.restoreRunFiles(files)
		if err != nil {
			if len(steps) == 1 {
				return "", kept, fmt.Errorf("request %d by %s changed km's run files: %w", steps[0].Request, requestChair(steps[0]), err)
			}
			return "", kept, fmt.Errorf("%s: a request in this batch changed km's run files; km cannot tell which one made the change: %w", batchChairs(active), err)
		}
		if len(changed) > 0 {
			if len(steps) == 1 {
				results[0].err = e.recordRunFilesRestore(steps[0], changed)
			} else {
				e.batchRunFilesRestore(active, changed)
				for i := range results {
					results[i].err = errors.New("a request in this batch changed km's run files; restored")
				}
			}
		} else {
			for i, step := range steps {
				if started[i] && results[i].err == nil {
					if len(steps) > 1 {
						info, err := os.Lstat(filepath.Join(e.Config.Worktree, step.ReplyPath))
						if err != nil || !info.Mode().IsRegular() {
							results[i].err = errors.New("reply missing or not a regular file after batch")
							continue
						}
					}
					kept = append(kept, step.ReplyPath)
				}
			}
		}
	}
	text := "Replies from the previous turn:\n"
	for i, step := range steps {
		r := results[i]
		line := fmt.Sprintf("turn=%d request=%d part=%s chair=%s", step.Turn, step.Request, step.PartName, firstSet(step.Chair.Address, step.Chair.String()))
		if !started[i] {
			reason := ctx.Err()
			if reason == nil {
				reason = startErr
			}
			line += " failed=not started: " + cleanText(cancellationReason(ctx, reason))
		} else if r.err != nil {
			line += " failed=" + cleanText(cancellationReason(ctx, r.err))
			text += fmt.Sprintf("%s %s failed: %s\n", step.PartName, firstSet(step.Chair.Address, step.Chair.String()), cleanText(r.err.Error()))
		} else {
			line += " reply=" + step.ReplyPath
			text += fmt.Sprintf("%s %s reply: %s\n", step.PartName, firstSet(step.Chair.Address, step.Chair.String()), step.ReplyPath)
		}
		if started[i] {
			line += " duration=" + secs(r.duration.Milliseconds()).String()
		}
		appendIndex(line)
	}
	if *indexErr != nil {
		return "", kept, *indexErr
	}
	if startErr != nil {
		return "", kept, startErr
	}
	if ctx.Err() != nil {
		return "", kept, ctx.Err()
	}
	return text, kept, nil
}

func batchChairs(steps []Step) string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = requestChair(s)
	}
	return strings.Join(names, ", ")
}
func batchRequests(steps []Step) string {
	numbers := make([]string, len(steps))
	for i, s := range steps {
		numbers[i] = fmt.Sprint(s.Request)
	}
	return strings.Join(numbers, ", ")
}

func batchChairList(steps []Step) []string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = requestChair(s)
	}
	return names
}

func (e *Engine) guardCallBatch(snapshot *workSnapshot, before headState, steps []Step, results []callResult, started []bool) error {
	after, paths, more, changed, restoreErr := e.restoreRequestChanges(snapshot, before)
	if !changed {
		return nil
	}
	step := steps[0]
	who := batchChairs(steps)
	change := "changed the worktree"
	leadChange := change
	if after != before {
		leadChange = "moved HEAD"
		change = fmt.Sprintf("moved HEAD from %s (%s) to %s (%s)", before.Commit, quotedText(before.Ref), after.Commit, quotedText(after.Ref))
	}
	record := Record{RunID: e.Config.RunID, Step: "restore", Round: step.Round, Turn: step.Turn, RequestedBy: step.RequestedBy, Paths: paths, PathsMore: more, TreeChanged: true, Error: "worktree modified"}
	entry := Restore{Step: step.Name, Round: step.Round, Chairs: batchChairList(steps), Paths: paths, PathsMore: more, Unattributed: true, Outcome: "request failed"}
	detail := who + ": a request in this batch " + change + "; km cannot tell which one made the change"
	if restoreErr != nil {
		entry.Outcome = "restore failed"
		entry.Saved = snapshot.Dir
		e.restores = append(e.restores, entry)
		record.Detail = detail + "; work not restored; saved in " + snapshot.Dir
		e.record(record)
		return fmt.Errorf("%s: %w", detail, restoreErr)
	}
	e.restores = append(e.restores, entry)
	record.Restored = true
	record.Detail = detail + "; work restored; every request failed"
	e.record(record)
	e.progress("  %s; %s; work restored", detail, strings.Join(paths, ", "))
	for i := range results {
		if started[i] {
			results[i].err = errors.New("a request in this batch " + leadChange + "; work restored")
		}
	}
	return nil
}
func (e *Engine) batchDirectoryLost(steps []Step) error {
	who := batchChairs(steps)
	s := steps[0]
	detail := who + ": run directory removed or replaced; nothing restored; km cannot tell which one made the change"
	e.record(Record{RunID: e.Config.RunID, Step: "restore", Round: s.Round, Turn: s.Turn, RequestedBy: s.RequestedBy, Error: "run directory removed or replaced", Detail: detail})
	return errors.New(detail)
}
func (e *Engine) batchRunFilesRestore(steps []Step, changed []string) {
	s := steps[0]
	who := batchChairs(steps)
	more := max(0, len(changed)-10)
	paths := changed[:min(10, len(changed))]
	detail := who + ": a request in this batch changed km's run files; km cannot tell which one made the change; restored; every request failed"
	e.restores = append(e.restores, Restore{Step: s.Name, Round: s.Round, Chairs: batchChairList(steps), Paths: paths, PathsMore: more, Outcome: "request failed", RunFiles: true, Unattributed: true})
	e.record(Record{RunID: e.Config.RunID, Step: "restore", Round: s.Round, Turn: s.Turn, RequestedBy: s.RequestedBy, Paths: paths, PathsMore: more, Restored: true, Error: "run files modified", Detail: detail})
	e.progress("  %s: %s", detail, strings.Join(paths, ", "))
}
