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
	cut      error
}

func (e *Engine) playCallBatch(ctx context.Context, spec ScoreStep, steps []Step, keys, lines, kept []string, runDir string, snapshot *workSnapshot, head headState, appendIndex func(string), indexErr *error) (string, []string, error) {
	for _, line := range lines {
		appendIndex(line)
	}
	if *indexErr != nil {
		return "", kept, *indexErr
	}
	final := make([]callResult, len(steps))
	played := make([]bool, len(steps))
	pending := make([]int, len(steps))
	for i := range pending {
		pending[i] = i
	}
	var batchErr error
	for len(pending) > 0 {
		roundSteps := make([]Step, len(pending))
		roundKeys := make([]string, len(pending))
		for j, i := range pending {
			roundSteps[j], roundKeys[j] = steps[i], keys[i]
		}
		rs, started, held, blocked, reports, nextKept, err := e.playCallRound(ctx, spec, roundSteps, roundKeys, kept, runDir, snapshot, head)
		kept = nextKept
		if err != nil {
			for _, report := range reports {
				report(false)
			}
			batchErr = err
			for j, i := range pending {
				if started[j] {
					steps[i] = roundSteps[j]
					final[i] = rs[j]
					played[i] = true
				} else {
					final[i].err = err
				}
			}
			break
		}
		next := []int{}
		failed := map[string]error{}
		for j, i := range pending {
			if started[j] {
				steps[i] = roundSteps[j]
				final[i] = rs[j]
				played[i] = true
			}
		}
		if !blocked && ctx.Err() == nil {
			for j, i := range pending {
				if !started[j] || stopped(rs[j].cut) == nil || !e.fallbackOn(roundSteps[j].Chair) {
					continue
				}
				if err := e.replaceStopped(ctx, &steps[i], rs[j].cut, FallbackPoint{}); err != nil {
					final[i].err = err
					failed[keys[i]] = err
				} else {
					next = append(next, i)
				}
			}
		}
		replaying := len(next) > 0 && len(roundSteps) == 1
		for _, report := range reports {
			report(replaying)
		}
		for j, i := range pending {
			if !held[j] {
				continue
			}
			if blocked {
				final[i].err = errors.New("a request in this batch changed the worktree or run files; work restored")
			} else if err := failed[keys[i]]; err != nil {
				final[i].err = err
			} else if ctx.Err() != nil {
				final[i].err = ctx.Err()
			} else {
				next = append(next, i)
			}
		}
		ordered := make([]int, 0, len(next))
		for _, i := range pending {
			for _, n := range next {
				if i == n {
					ordered = append(ordered, n)
					break
				}
			}
		}
		pending = ordered
	}
	text := "Replies from the previous turn:\n"
	for i, step := range steps {
		r := final[i]
		line := fmt.Sprintf("turn=%d request=%d part=%s chair=%s", step.Turn, step.Request, step.PartName, firstSet(step.Chair.Address, step.Chair.String()))
		if r.err != nil {
			prefix := ""
			if !played[i] {
				prefix = "not started: "
			}
			line += " failed=" + prefix + cleanText(cancellationReason(ctx, r.err))
			text += fmt.Sprintf("%s %s failed: %s\n", step.PartName, firstSet(step.Chair.Address, step.Chair.String()), cleanText(r.err.Error()))
		} else if !played[i] {
			line += " failed=not started: " + cleanText(cancellationReason(ctx, ctx.Err()))
		} else {
			line += " reply=" + step.ReplyPath
			text += fmt.Sprintf("%s %s reply: %s\n", step.PartName, firstSet(step.Chair.Address, step.Chair.String()), step.ReplyPath)
		}
		if played[i] {
			line += " duration=" + secs(r.duration.Milliseconds()).String()
		}
		appendIndex(line)
	}
	if batchErr != nil {
		return "", kept, batchErr
	}
	if *indexErr != nil {
		return "", kept, *indexErr
	}
	if ctx.Err() != nil {
		return "", kept, ctx.Err()
	}
	return text, kept, nil
}

func (e *Engine) playCallRound(ctx context.Context, spec ScoreStep, steps []Step, keys, kept []string, runDir string, snapshot *workSnapshot, head headState) ([]callResult, []bool, []bool, bool, []func(bool), []string, error) {
	results := make([]callResult, len(steps))
	started := make([]bool, len(steps))
	pending := make([]bool, len(steps))
	held := make([]bool, len(steps))
	reports := []func(bool){}
	fail := func(err error) ([]callResult, []bool, []bool, bool, []func(bool), []string, error) {
		return results, started, held, false, reports, kept, err
	}
	failGuard := func(err error) ([]callResult, []bool, []bool, bool, []func(bool), []string, error) {
		for i := range results {
			if started[i] {
				results[i].err = err
			}
		}
		return fail(err)
	}
	for i, step := range steps {
		pending[i] = true
		if err := e.clearRunPath(step.ReplyPath); err != nil {
			return fail(err)
		}
	}
	dirInfo, err := os.Lstat(runDir)
	if err != nil {
		return fail(err)
	}
	files, err := e.readRunFiles(kept)
	if err != nil {
		if len(steps) == 1 {
			return fail(fmt.Errorf("read km's run files before request %d: %w", steps[0].Request, err))
		}
		return fail(fmt.Errorf("read km's run files before requests %s: %w", batchRequests(steps), err))
	}
	noun := "requests"
	if len(steps) == 1 {
		noun = "request"
	}
	e.progress("  %s turn %d: %d %s, up to %d at once", spec.Name, steps[0].Turn, len(steps), noun, spec.parallel())
	busy := map[string]bool{}
	stoppedKeys := map[string]bool{}
	done := make(chan callResult, len(steps))
	running := 0
	var startErr error
	for {
		if ctx.Err() == nil && startErr == nil {
			for i, step := range steps {
				if running >= spec.parallel() || ctx.Err() != nil {
					break
				}
				if !pending[i] || busy[keys[i]] || stoppedKeys[keys[i]] {
					continue
				}
				if err := e.clearRunPath(step.ReplyPath); err != nil {
					startErr = err
					break
				}
				if e.Fallback != nil && e.Fallback.Current != nil {
					step.Chair = e.Fallback.Current(step.Chair)
					steps[i] = step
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
					done <- callResult{index: i, err: err, duration: d, cut: err}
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
		if stop := stopped(r.err); stop != nil && stop.ReleaseError == nil && ctx.Err() == nil && e.fallbackOn(steps[r.index].Chair) {
			stoppedKeys[keys[r.index]] = true
		}
	}
	for i := range pending {
		held[i] = pending[i] && stoppedKeys[keys[i]]
	}
	active := []Step{}
	for i, step := range steps {
		if started[i] {
			active = append(active, step)
		}
	}
	blocked := false
	if len(active) > 0 {
		restoreCount := len(e.restores)
		if len(steps) == 1 {
			var report func(bool)
			results[0].err, report, err = e.guardRequest(snapshot, head, steps[0], results[0].err)
			if report != nil {
				reports = append(reports, report)
			}
		} else {
			err = e.guardCallBatch(snapshot, head, active, results, started)
			blocked = len(e.restores) > restoreCount
		}
		if err != nil {
			return failGuard(err)
		}
		if info, err := os.Lstat(runDir); err != nil || !info.IsDir() || len(steps) > 1 && !os.SameFile(dirInfo, info) {
			if len(steps) == 1 {
				return failGuard(e.recordRunDirectoryLost(steps[0]))
			}
			return failGuard(e.batchDirectoryLost(active))
		}
		changed, err := e.restoreRunFiles(files)
		if err != nil {
			if len(steps) == 1 {
				return failGuard(fmt.Errorf("request %d by %s changed km's run files: %w", steps[0].Request, requestChair(steps[0]), err))
			}
			return failGuard(fmt.Errorf("%s: a request in this batch changed km's run files; km cannot tell which one made the change: %w", batchChairs(active), err))
		}
		if len(changed) > 0 {
			if len(steps) == 1 {
				var report func(bool)
				results[0].err, report = e.recordRunFilesRestore(steps[0], changed)
				reports = append(reports, report)
			} else {
				blocked = true
				e.batchRunFilesRestore(active, changed)
				for i := range results {
					results[i].err = errors.New("a request in this batch changed km's run files; restored")
				}
			}
		} else if !blocked {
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
	if startErr != nil {
		return fail(startErr)
	}
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	return results, started, held, blocked, reports, kept, nil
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
