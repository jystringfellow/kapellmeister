package loop

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/jystringfellow/kapellmeister/internal/cao"
)

type WatchedTerminal struct{ ID, Session, Status, Description string }

type Watcher interface {
	Terminals(context.Context) ([]WatchedTerminal, error)
	Output(context.Context, string) (string, error)
}

type CAOWatcher struct {
	Client  *cao.Client
	Session string
}

func (w CAOWatcher) Terminals(ctx context.Context) ([]WatchedTerminal, error) {
	terminals, err := w.Client.SessionTerminals(ctx, w.Session)
	if err != nil {
		return nil, err
	}
	out := make([]WatchedTerminal, 0, len(terminals))
	for _, t := range terminals {
		out = append(out, WatchedTerminal{ID: t.ID, Session: t.TmuxSession, Status: t.Status, Description: t.Description})
	}
	return out, nil
}

func (w CAOWatcher) Output(ctx context.Context, id string) (string, error) {
	raw, err := w.Client.Output(ctx, id)
	if err != nil || !strings.Contains(raw, "\x1b") {
		return raw, err
	}
	return renderScreen(raw), nil
}

func renderScreen(raw string) (screen string) {
	emulator := vt.NewEmulator(220, 50)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(io.Discard, emulator)
	}()
	defer func() {
		if replies, ok := emulator.InputPipe().(io.Closer); ok {
			_ = replies.Close()
			<-drained
		}
		if recover() != nil {
			screen = ""
		}
	}()
	_, _ = emulator.WriteString(raw)
	return emulator.String()
}

type blockedChair struct {
	terminal   WatchedTerminal
	step       Step
	name, line string
}

type watchState struct {
	sync.Mutex
	next     uint64
	running  map[uint64]Step
	blocked  map[string]blockedChair
	finished map[string]bool
	stops    map[string]string
}

func (e *Engine) startWatcher(ctx context.Context) func() {
	if e.Watcher == nil || e.Config.BlockerPoll <= 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(e.Config.BlockerPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pollCtx, stop := context.WithTimeout(ctx, 15*time.Second)
				e.pollBlockers(pollCtx)
				stop()
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (e *Engine) watchStep(s Step) func() {
	if s.ChairName == "" {
		s.ChairName = firstSet(s.Chair.Address, s.PartName, e.playingScore().StepPart(s.Name))
		if s.ChairName == "" && strings.HasPrefix(s.Name, "classify-") {
			s.ChairName = e.playingScore().Classifier
		}
	}
	e.watch.Lock()
	if e.watch.running == nil {
		e.watch.running = map[uint64]Step{}
		e.watch.blocked = map[string]blockedChair{}
	}
	e.watch.next++
	id := e.watch.next
	e.watch.running[id] = s
	delete(e.watch.stops, s.ReuseTerminal)
	e.watch.Unlock()
	finished := make(chan struct{})
	if e.Watcher != nil && e.Config.BlockerPoll > 0 && s.ReuseTerminal == "" && s.Label != "" {
		go e.lookUpTerminal(id, s.Label, finished)
	}
	return func() {
		close(finished)
		e.watch.Lock()
		defer e.watch.Unlock()
		delete(e.watch.running, id)
		delete(e.watch.stops, s.ReuseTerminal)
		e.watch.next++
		for _, other := range e.watch.running {
			if other.Label == s.Label {
				return
			}
		}
		for terminal, b := range e.watch.blocked {
			if b.terminal.Description == s.Label || len(e.watch.running) == 0 {
				e.reportBlocker("unblocked", b)
				delete(e.watch.blocked, terminal)
			}
		}
	}
}

var terminalLookups = []time.Duration{2 * time.Second, 3 * time.Second, 5 * time.Second}

func (e *Engine) lookUpTerminal(id uint64, label string, finished <-chan struct{}) {
	for _, wait := range terminalLookups {
		timer := time.NewTimer(wait)
		select {
		case <-finished:
			timer.Stop()
			return
		case <-timer.C:
		}
		e.watch.Lock()
		_, running := e.watch.running[id]
		generation := e.watch.next
		e.watch.Unlock()
		if !running {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		terminals, err := e.Watcher.Terminals(ctx)
		cancel()
		if err != nil {
			continue
		}
		e.assignTerminals(generation, terminals)
		e.mu.Lock()
		found := false
		for _, step := range e.active {
			found = found || step.label == label && step.Terminal != ""
		}
		e.mu.Unlock()
		if found {
			return
		}
	}
}

func (e *Engine) rememberFinishedTerminal(id string) {
	if id == "" {
		return
	}
	e.watch.Lock()
	defer e.watch.Unlock()
	if e.watch.finished == nil {
		e.watch.finished = map[string]bool{}
	}
	e.watch.finished[id] = true
}

func (e *Engine) pollBlockers(ctx context.Context) {
	e.watch.Lock()
	if len(e.watch.running) == 0 {
		e.watch.Unlock()
		return
	}
	generation := e.watch.next
	e.watch.Unlock()
	terminals, err := e.Watcher.Terminals(ctx)
	if err != nil {
		e.watch.Lock()
		e.watch.stops = nil
		e.watch.Unlock()
		return
	}
	e.assignTerminals(generation, terminals)
	seen := map[string]bool{}
	for _, terminal := range terminals {
		e.watch.Lock()
		active := len(e.watch.running) > 0 && e.watch.next == generation
		e.watch.Unlock()
		if !active {
			e.watch.Lock()
			e.watch.stops = nil
			e.watch.Unlock()
			return
		}
		seen[terminal.ID] = true
		line := ""
		var playing Step
		e.watch.Lock()
		for _, step := range e.watch.running {
			if step.ReuseTerminal == terminal.ID {
				playing = step
				break
			}
		}
		e.watch.Unlock()
		watchStop := playing.stopCancel != nil && e.fallbackOn(playing.Chair) && providerStopStatus(terminal.Status)
		stopLine := ""
		if terminal.Status == "waiting_user_answer" || terminal.Status == "processing" || watchStop {
			screen, err := e.Watcher.Output(ctx, terminal.ID)
			if err != nil {
				e.watch.Lock()
				delete(e.watch.stops, terminal.ID)
				e.watch.Unlock()
				continue
			}
			if terminal.Status == "waiting_user_answer" || terminal.Status == "processing" {
				line = FindPermissionDialog(screen)
			}
			if watchStop {
				stopLine = FindProviderStop(screen, firstSet(playing.stopPrompt, playing.Prompt))
			}
			if line == "" && terminal.Status == "waiting_user_answer" {
				line = "waiting for an answer"
			}
		}
		e.watch.Lock()
		if len(e.watch.running) == 0 || e.watch.next != generation {
			e.watch.stops = nil
			e.watch.Unlock()
			return
		}
		if e.watch.stops == nil {
			e.watch.stops = map[string]string{}
		}
		if stopLine != "" && stopLine == e.watch.stops[terminal.ID] {
			reply, readErr := os.ReadFile(filepath.Join(e.Config.Worktree, playing.ReplyPath))
			if (readErr == nil && strings.TrimSpace(string(reply)) == "") || errors.Is(readErr, os.ErrNotExist) {
				playing.stopCancel(&ProviderStop{Chair: playing.Chair, Text: stopLine})
			}
		}
		e.watch.stops[terminal.ID] = stopLine
		previous, blocked := e.watch.blocked[terminal.ID]
		if line == "" && blocked {
			e.reportBlocker("unblocked", previous)
			delete(e.watch.blocked, terminal.ID)
		}
		if line != "" && (!blocked || line != previous.line) {
			b := e.blockedChair(terminal, line)
			e.watch.blocked[terminal.ID] = b
			e.reportBlocker("blocked", b)
		}
		e.watch.Unlock()
	}
	e.watch.Lock()
	defer e.watch.Unlock()
	for id := range e.watch.stops {
		if !seen[id] {
			delete(e.watch.stops, id)
		}
	}
	for id, b := range e.watch.blocked {
		if !seen[id] {
			e.reportBlocker("unblocked", b)
			delete(e.watch.blocked, id)
		}
	}
}

func (e *Engine) assignTerminals(generation uint64, terminals []WatchedTerminal) {
	e.watch.Lock()
	defer e.watch.Unlock()
	if e.watch.next != generation || len(e.watch.running) == 0 {
		return
	}
	running := map[string]int{}
	for _, step := range e.watch.running {
		running[step.Label]++
	}
	listed := map[string]int{}
	ids := map[string]string{}
	for _, terminal := range terminals {
		if e.watch.finished[terminal.ID] {
			continue
		}
		listed[terminal.Description]++
		ids[terminal.Description] = terminal.ID
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	playing := map[string]int{}
	for _, step := range e.active {
		playing[step.label]++
	}
	changed := false
	for _, step := range e.active {
		if step.Terminal != "" || step.label == "" || running[step.label] != 1 || listed[step.label] != 1 || playing[step.label] != 1 {
			continue
		}
		if id := ids[step.label]; id != "" {
			step.Terminal = id
			changed = true
		}
	}
	if changed {
		e.notifyPlaying(e.round)
	}
}

func (e *Engine) blockedChair(t WatchedTerminal, line string) blockedChair {
	b := blockedChair{terminal: t, line: line, name: t.Description, step: Step{Name: t.Description}}
	if b.name == "" {
		b.name = t.ID
		b.step.Name = t.ID
	}
	var ids []uint64
	for id, s := range e.watch.running {
		if s.Label == t.Description {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(ids) > 0 {
		b.step = e.watch.running[ids[0]]
		var chairs []string
		for _, id := range ids {
			if name := e.watch.running[id].ChairName; name != "" {
				chairs = append(chairs, name)
			}
		}
		sort.Strings(chairs)
		b.step.ChairName = strings.Join(chairs, "/")
		b.name = strings.TrimSpace(label(b.step.Name, b.step.Round) + " " + b.step.ChairName)
	}
	return b
}

func (e *Engine) reportBlocker(event string, b blockedChair) {
	if event == "blocked" {
		e.progress("  blocked: %s — %s — attach with tmux attach -t %s", b.name, b.line, b.terminal.Session)
	} else {
		e.progress("  unblocked: %s", b.name)
	}
	rec := Record{RunID: e.Config.RunID, Step: event, BlockedStep: b.step.Name, Round: b.step.Round, ChairName: b.step.ChairName, TerminalID: b.terminal.ID, Detail: b.line}
	if b.step.RequestedBy != "" {
		chair := b.step.Chair
		rec.Part, rec.Chair = b.step.PartName, &chair
	}
	e.record(rec)
}
