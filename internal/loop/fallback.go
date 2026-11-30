package loop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jystringfellow/kapellmeister/internal/cao"
)

type ProviderStop struct {
	Chair        Chair
	Text         string
	Detail       string
	Lines        []string
	SeatFailed   bool
	ReleaseError error
}

func (s *ProviderStop) Error() string {
	if s.SeatFailed {
		return "provider could not be seated (untrusted boot error: " + s.Text + ")"
	}
	return "provider stopped serving (untrusted text from the agent's pane: " + s.Text + ")"
}

type FallbackPoint struct {
	Step                 string
	Round, Turn, Request int
	MemoryLost           bool
	Saved                string
	CutOffHead           string
	Paths                []string
	PathsMore            int
}
type SeatFallback struct {
	On      bool
	Session string
	Watched func(string) ([]string, bool)
	Current func(Chair) Chair
	Next    func(context.Context, *ProviderStop, FallbackPoint) (Chair, error)
	Seat    func(context.Context, Chair, string) (Seat, error)
}

func stopped(err error) *ProviderStop { var stop *ProviderStop; errors.As(err, &stop); return stop }
func (e *Engine) watched(c Chair) ([]string, bool) {
	if e.Fallback == nil || e.Fallback.Watched == nil || c.NativeAgent != "" {
		return nil, false
	}
	return e.Fallback.Watched(c.Address)
}
func (e *Engine) fallbackOn(c Chair) bool { _, ok := e.watched(c); return ok && e.Fallback.On }
func requestError(err error) bool {
	var request runRequestError
	if errors.As(err, &request) {
		return true
	}
	var httpErr *cao.HTTPError
	return errors.As(err, &httpErr) && httpErr.Status >= http.StatusBadRequest &&
		(httpErr.Status < http.StatusInternalServerError || httpErr.TerminalID == "")
}

func (e *Engine) providerFailure(ctx context.Context, s Step, out StepResult, err error) error {
	var refused replyRefused
	if err == nil || ctx.Err() != nil || stopped(err) != nil || errors.As(err, &refused) || errors.Is(err, ErrReuseRefused) || requestError(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	later, ok := e.watched(s.Chair)
	if !ok {
		return err
	}
	line, probeErr := e.providerStopLine(ctx, out.TerminalID, firstSet(s.stopPrompt, s.Prompt))
	if probeErr != nil {
		return fmt.Errorf("%w; checking provider stop: %w", err, probeErr)
	}
	if line != "" {
		if !e.Fallback.On {
			return fmt.Errorf("%w; %s stopped serving (untrusted text from the agent's pane: %s); also lists %s; seat_fallback is off", err, s.Chair.Address, line, strings.Join(later, ", "))
		}
		return &ProviderStop{Chair: s.Chair, Text: line}
	}
	return err
}
func (e *Engine) seatForTurn(ctx context.Context, s Step) (Seat, error) {
	for n := 0; ; n++ {
		seat, err := e.Fallback.Seat(ctx, s.Chair, s.Dir)
		if err == nil {
			return seat, nil
		}
		hadTerminal := seat.TerminalID != ""
		if hadTerminal {
			if releaseErr := e.Stepper.Release(context.WithoutCancel(ctx), seat.TerminalID); releaseErr != nil {
				return seat, fmt.Errorf("%w; ending terminal: %w", err, releaseErr)
			}
			seat.TerminalID = ""
		}
		if ctx.Err() != nil {
			return seat, err
		}
		if requestError(err) && !transientSeatFailure(err, e.Fallback.Session) {
			return seat, err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			if hadTerminal && n == 0 {
				continue
			}
			var readiness seatReadinessTimeout
			if hadTerminal && errors.As(err, &readiness) {
				return seat, &ProviderStop{Chair: s.Chair, Text: cleanText(err.Error()), SeatFailed: true}
			}
			return seat, err
		}
		if !transientSeatFailure(err, e.Fallback.Session) {
			if n == 0 {
				continue
			}
			return seat, err
		}
		if n >= len(seatRetryBackoff) {
			return seat, err
		}
		timer := time.NewTimer(seatRetryBackoff[n])
		select {
		case <-ctx.Done():
			timer.Stop()
			return seat, ctx.Err()
		case <-timer.C:
		}
	}
}
func (e *Engine) clearFallbackReply(s Step) error {
	if s.ReplyPath == "" {
		return nil
	}
	for _, path := range []string{s.ReplyPath, s.ReplyPath + ".refused", s.ReplyPath + ".verdict", strings.TrimSuffix(s.ReplyPath, filepath.Ext(s.ReplyPath)) + ".verdict"} {
		if err := os.Remove(filepath.Join(e.Config.Worktree, path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
func (e *Engine) replaceStopped(ctx context.Context, s *Step, err error, p FallbackPoint) error {
	stop := stopped(err)
	if stop == nil || !e.fallbackOn(s.Chair) {
		return err
	}
	if stop.ReleaseError != nil {
		return fmt.Errorf("%v; cut-off terminal could not be ended: %w", stop, stop.ReleaseError)
	}
	p.Step, p.Round, p.Turn, p.Request = s.Name, s.Round, s.Turn, s.Request
	part := firstSet(s.PartName, e.playingScore().StepPart(s.Name))
	decl, _ := e.playingScore().Part(part)
	p.MemoryLost = decl.Memory == MemoryResume
	chair, nextErr := e.Fallback.Next(ctx, stop, p)
	if nextErr != nil {
		if p.Saved != "" {
			os.RemoveAll(p.Saved)
		}
		return nextErr
	}
	for _, line := range stop.Lines {
		e.progress("  seat    %s", line)
	}
	s.Chair = chair
	s.Assignment = Assignment{}
	s.ReuseTerminal = ""
	s.fallbackMemory = p.MemoryLost
	record := Record{RunID: e.Config.RunID, Step: "fallback", Round: s.Round, Turn: s.Turn, Request: s.Request, Part: part, Chair: &chair, Paths: p.Paths, PathsMore: p.PathsMore, Saved: p.Saved, CutOffHead: p.CutOffHead, Detail: firstSet(stop.Detail, stop.Error())}
	if err := e.clearFallbackReply(*s); err != nil {
		err = fmt.Errorf("clearing fallback reply: %w", err)
		if p.Saved != "" {
			err = fmt.Errorf("%w; partial work saved in %s", err, p.Saved)
		}
		record.Error = err.Error()
		e.record(record)
		return err
	}
	if s.fallbackLead != "" {
		s.Prompt = s.fallbackLead + "\n" + s.Prompt
		s.fallbackLead = ""
	}
	e.record(record)
	return nil
}
func (e *Engine) replayStep(ctx context.Context, s Step, editing, commits bool) (StepResult, error) {
	for {
		var snapshot *workSnapshot
		var head headState
		var err error
		if editing && e.fallbackOn(s.Chair) {
			snapshot, err = e.takeSnapshot()
			if err != nil {
				return StepResult{}, err
			}
			head, err = e.headState()
			if err != nil {
				return StepResult{}, err
			}
		}
		out, err := e.step(ctx, s)
		if stopped(err) == nil || !e.fallbackOn(s.Chair) || ctx.Err() != nil {
			return out, err
		}
		if stopped(err).ReleaseError != nil {
			return out, fmt.Errorf("%v; cut-off terminal could not be ended: %w", err, stopped(err).ReleaseError)
		}
		p := FallbackPoint{}
		if snapshot != nil {
			after, inspectErr := e.headState()
			if inspectErr != nil {
				return out, inspectErr
			}
			if commits && after != head {
				return out, fmt.Errorf("%v; HEAD moved during the cut-off turn; replaying would need history rewritten", err)
			}
			if after.Commit != head.Commit {
				p.CutOffHead = after.Commit
			}
			p.Saved, p.Paths, p.PathsMore, inspectErr = e.savePartial(snapshot)
			if inspectErr != nil {
				return out, inspectErr
			}
		}
		if nextErr := e.replaceStopped(ctx, &s, err, p); nextErr != nil {
			return out, nextErr
		}
		if snapshot != nil {
			if restoreErr := e.restoreHead(head); restoreErr != nil {
				if p.Saved != "" {
					return out, fmt.Errorf("%w; partial work saved in %s", restoreErr, p.Saved)
				}
				return out, restoreErr
			}
			if restoreErr := e.restoreSnapshot(snapshot); restoreErr != nil {
				if p.Saved != "" {
					return out, fmt.Errorf("%w; partial work saved in %s", restoreErr, p.Saved)
				}
				return out, restoreErr
			}
		}
	}
}
