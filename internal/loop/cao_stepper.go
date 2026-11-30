package loop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jystringfellow/kapellmeister/internal/cao"
)

var ErrReuseRefused = errors.New("terminal reuse refused")

type reuseRefusedError struct{ error }

func (e reuseRefusedError) Is(target error) bool { return target == ErrReuseRefused }
func (e reuseRefusedError) Unwrap() error        { return e.error }

type runRequestError struct{ error }

func (e runRequestError) Unwrap() error { return e.error }

type seatReadinessTimeout struct{ error }

func (e seatReadinessTimeout) Unwrap() error { return context.DeadlineExceeded }

type CAOStepper struct {
	Session string
	Client  *cao.Client
}

func (c CAOStepper) Run(ctx context.Context, s Step) (StepResult, error) {
	if s.ReuseTerminal == "" {
		if err := s.Chair.CheckDefinition(s.Dir); err != nil {
			return StepResult{}, err
		}
	}
	if s.ReuseTerminal != "" {
		if err := c.Client.SetDescription(ctx, s.ReuseTerminal, s.Label); err != nil {
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				err = reuseRefusedError{err}
			}
			return StepResult{TerminalID: s.ReuseTerminal}, err
		}
	}
	req := cao.StepRequest{
		Provider:         s.Chair.Provider,
		Agent:            s.Chair.Profile,
		Model:            s.Chair.Model,
		Prompt:           s.Prompt,
		WorkingDirectory: s.Dir,
		ReuseTerminalID:  s.ReuseTerminal,
		Description:      s.Label,
		Timeout:          s.Timeout.Seconds(),
	}
	if s.Chair.NativeAgent != "" {
		req.Model = ""
	}
	if s.ReuseTerminal == "" {
		req.SessionName = c.Session
	}
	resp, err := c.Client.RunStep(ctx, req)
	if err != nil {
		var herr *cao.HTTPError
		if s.ReuseTerminal != "" && ctx.Err() == nil && errors.As(err, &herr) && herr.Status >= 400 && herr.Status < 500 {
			return StepResult{TerminalID: s.ReuseTerminal}, reuseRefusedError{err}
		}
		if errors.As(err, &herr) && herr.TerminalID != "" {
			return StepResult{TerminalID: herr.TerminalID}, err
		}
		if ctx.Err() == nil {
			err = runRequestError{err}
		}
		return StepResult{}, err
	}
	out := StepResult{TerminalID: resp.TerminalID, Status: resp.Status, LastMessage: resp.LastMessage}
	infoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if info, err := c.Client.Terminal(infoCtx, resp.TerminalID); err == nil {
		if info.Model != nil {
			out.ReportedModel = *info.Model
		}
		out.ModelHonored = info.ModelHonored
	}
	return out, nil
}

func (c CAOStepper) Release(ctx context.Context, terminalID string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := c.Client.DeleteTerminal(ctx, terminalID)
	var herr *cao.HTTPError
	if errors.As(err, &herr) && herr.Status == http.StatusNotFound {
		return nil
	}
	return err
}

func (c CAOStepper) Screen(ctx context.Context, terminalID string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := c.Client.Terminal(ctx, terminalID)
	if err != nil {
		return "", "", err
	}
	out, err := (CAOWatcher{Client: c.Client}).Output(ctx, terminalID)
	return info.SessionName, out, err
}

func (c CAOStepper) Seat(ctx context.Context, name string, chair Chair, dir string) (Seat, error) {
	if err := chair.CheckDefinition(dir); err != nil {
		return Seat{}, err
	}
	t, err := c.Client.CreateSession(ctx, name, cao.Launch{Provider: chair.Provider, Profile: chair.Profile, Model: chair.Model, WorkingDirectory: dir})
	var herr *cao.HTTPError
	if errors.As(err, &herr) && herr.TerminalID != "" {
		t.ID = herr.TerminalID
		if info, lookupErr := c.Client.Terminal(ctx, t.ID); lookupErr == nil {
			t = info
		}
	}
	seat := Seat{TerminalID: t.ID, Session: t.SessionName, Honored: t.ModelHonored}
	if t.Model != nil {
		seat.Model = *t.Model
	}
	return seat, err
}

func (c CAOStepper) SeatIn(ctx context.Context, chair Chair, dir string) (Seat, error) {
	if err := chair.CheckDefinition(dir); err != nil {
		return Seat{}, err
	}
	t, err := c.Client.AddTerminal(ctx, c.Session, cao.Launch{Provider: chair.Provider, Profile: chair.Profile, Model: chair.Model, WorkingDirectory: dir, DeferInit: true})
	var herr *cao.HTTPError
	if errors.As(err, &herr) && herr.TerminalID != "" {
		t.ID = herr.TerminalID
		if info, lookupErr := c.Client.Terminal(ctx, t.ID); lookupErr == nil {
			t = info
		}
	}
	if err == nil {
		t, err = c.waitSeatReady(ctx, t)
	} else if t.ID == "" && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		if _, probeErr := c.Client.SessionTerminals(ctx, c.Session); probeErr != nil {
			err = fmt.Errorf("%w; checking CAO session: %v", err, probeErr)
		} else {
			err = fmt.Errorf("%w; CAO session is reachable but launch ownership is unconfirmed", err)
		}
	}
	seat := Seat{TerminalID: t.ID, Session: t.SessionName, Honored: t.ModelHonored}
	if t.Model != nil {
		seat.Model = *t.Model
	}
	return seat, err
}

func seatReady(t cao.Terminal) (bool, error) {
	if t.ID == "" {
		return false, runRequestError{errors.New("CAO did not identify the new terminal")}
	}
	if t.Status == "waiting_user_answer" {
		return false, runRequestError{fmt.Errorf("CAO terminal %s is waiting for an answer", t.ID)}
	}
	if failure := t.DeferredInitFailure; failure != nil {
		message := cleanText(failure.Message)
		err := fmt.Errorf("CAO initialization failure: %s", message)
		lower := strings.ToLower(message)
		if failure.Kind == "provider_init_error" && failure.ExceptionType == "TimeoutError" &&
			strings.Contains(lower, " initialization timed out after ") && !strings.Contains(lower, "shell initialization") &&
			FindBlocker(message) == "" && !providerAccessWording.MatchString(message) {
			return false, seatReadinessTimeout{err}
		}
		return false, runRequestError{err}
	}
	switch t.Status {
	case "idle", "completed":
		return true, nil
	case "unknown", "processing":
		return false, nil
	default:
		return false, runRequestError{fmt.Errorf("CAO terminal %s is not ready (status %q)", t.ID, t.Status)}
	}
}

func (c CAOStepper) waitSeatReady(ctx context.Context, t cao.Terminal) (cao.Terminal, error) {
	limit := c.Client.LaunchTimeout
	if limit <= 0 {
		limit = 90 * time.Second
	}
	readyCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	read := func(ctx context.Context) error {
		info, err := c.Client.Terminal(ctx, t.ID)
		if err != nil {
			return err
		}
		if info.ID != t.ID {
			return errors.New("CAO returned a different terminal while checking readiness")
		}
		t = info
		return nil
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ready, err := seatReady(t); ready || err != nil {
			return t, err
		}
		if err := read(readyCtx); err != nil && readyCtx.Err() == nil {
			return t, runRequestError{err}
		}
		if ready, err := seatReady(t); ready || err != nil {
			return t, err
		}
		select {
		case <-ticker.C:
		case <-readyCtx.Done():
			if ctx.Err() != nil {
				return t, ctx.Err()
			}
			if err := read(ctx); err != nil {
				return t, runRequestError{err}
			}
			if ready, err := seatReady(t); ready || err != nil {
				return t, err
			}
			screen, err := (CAOWatcher{Client: c.Client}).Output(ctx, t.ID)
			if err != nil {
				return t, runRequestError{err}
			}
			if t.Status != "unknown" || FindBlocker(screen) != "" || FindPermissionDialog(screen) != "" || providerAccessWording.MatchString(screen) {
				return t, runRequestError{fmt.Errorf("CAO terminal %s did not become ready", t.ID)}
			}
			return t, seatReadinessTimeout{fmt.Errorf("CAO terminal %s did not become ready within %s", t.ID, limit)}
		}
	}
}

func (c CAOStepper) Unseat(ctx context.Context, session string) error {
	err := c.Client.DeleteSession(ctx, session)
	var herr *cao.HTTPError
	if errors.As(err, &herr) && herr.Status == http.StatusNotFound {
		return nil
	}
	return err
}
