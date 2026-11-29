package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jystringfellow/kapellmeister/internal/cao"
	"github.com/jystringfellow/kapellmeister/internal/ensemble"
	"github.com/jystringfellow/kapellmeister/internal/loop"
)

type runSeatFallback struct {
	mu                sync.Mutex
	nextMu            sync.Mutex
	client            *cao.Client
	worktree          string
	settings          loop.Settings
	spec              ensemble.Spec
	policy            *loop.Policy
	output            io.Writer
	cache             map[[5]string]loop.PreflightResult
	blocked           map[string]bool
	original, members []ensemble.Member
	changes           []ensemble.SeatChange
	later             map[string][]string
	agents            map[string]string
	history           map[string][]ensemble.TriedAgent
	definitions       map[string]loop.Chair
	changed           func([]ensemble.Member, []ensemble.SeatChange, []ensemble.ProvidersLost)
}

func (r *runSeatFallback) configure(client *cao.Client, wt string, s loop.Settings, spec ensemble.Spec, members []ensemble.Member, changes []ensemble.SeatChange, policy *loop.Policy, output io.Writer) {
	r.client, r.worktree, r.settings, r.spec, r.policy, r.output = client, wt, s, spec, policy, output
	if r.output == nil {
		r.output = io.Discard
	}
	r.original = slices.Clone(members)
	for _, c := range changes {
		for i, m := range r.original {
			if m.Address(spec.Name) == c.Address {
				r.original[i].Chair.Provider = c.BlockedProvider
			}
		}
	}
	r.members = slices.Clone(members)
	r.changes = slices.Clone(changes)
	r.later = map[string][]string{}
	r.agents = map[string]string{}
	r.history = map[string][]ensemble.TriedAgent{}
	if r.cache == nil {
		r.cache = map[[5]string]loop.PreflightResult{}
	}
	if r.blocked == nil {
		r.blocked = map[string]bool{}
	}
	for _, m := range members {
		first, later := spec.Listed(m.Section, m.Name, s.Agents, s.Defined)
		addr := m.Address(spec.Name)
		if len(later) == 0 || (m.Chair.NativeAgent != "" && !ensemble.HasNonNative(later, s.Defined)) {
			continue
		}
		r.later[addr] = slices.Clone(later)
		r.agents[addr] = first
		for _, c := range changes {
			if c.Address == addr {
				r.agents[addr] = c.SeatedAgent
				r.history[addr] = append(r.history[addr], ensemble.TriedAgent{Agent: c.BlockedAgent + " (" + c.BlockedProvider + ")", Reason: "BLOCKED (untrusted text from the agent's pane: " + c.Reason + ")"})
				for _, tried := range c.Tried {
					if resolved, err := s.Defined.ResolveChair(tried.Agent); err == nil {
						tried.Agent += " (" + resolved.Provider + ")"
					}
					r.history[addr] = append(r.history[addr], tried)
				}
				if i := slices.Index(later, c.SeatedAgent); i >= 0 {
					r.later[addr] = slices.Clone(later[i+1:])
				}
			}
		}
	}
}
func (r *runSeatFallback) hooks(session string) *loop.SeatFallback {
	return &loop.SeatFallback{On: r.settings.SeatFallback, Session: session,
		Watched: func(addr string) ([]string, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			later, ok := r.later[addr]
			return slices.Clone(later), ok
		},
		Current: func(c loop.Chair) loop.Chair {
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, m := range r.members {
				if c.Address != "" && m.Address(r.spec.Name) == c.Address {
					m.Chair.Address = c.Address
					return m.Chair
				}
			}
			return c
		},
		Seat: (loop.CAOStepper{Client: r.client, Session: session}).SeatIn,
		Next: r.next,
	}
}
func (r *runSeatFallback) next(ctx context.Context, stop *loop.ProviderStop, p loop.FallbackPoint) (loop.Chair, error) {
	r.nextMu.Lock()
	defer r.nextMu.Unlock()
	if err := ctx.Err(); err != nil {
		return loop.Chair{}, err
	}
	addr := stop.Chair.Address
	r.mu.Lock()
	index := -1
	for i, m := range r.members {
		if m.Address(r.spec.Name) == addr {
			index = i
			break
		}
	}
	if index < 0 {
		r.mu.Unlock()
		return loop.Chair{}, fmt.Errorf("unknown chair %s", addr)
	}
	r.blocked[stop.Chair.Provider] = true
	original := r.members[index]
	r.mu.Unlock()
	if original.Chair.Provider != stop.Chair.Provider {
		original.Chair.Address = addr
		return original.Chair, nil
	}
	location := p.Step
	if p.Round > 0 {
		location += fmt.Sprintf(" round %d", p.Round)
	}
	if p.Turn > 0 {
		location += fmt.Sprintf(" turn %d", p.Turn)
	}
	if p.Request > 0 {
		location += fmt.Sprintf(" request %d", p.Request)
	}
	reason := "stopped serving at " + location + " (untrusted text from the agent's pane: " + plain(stop.Text) + ")"
	if stop.SeatFailed {
		reason = "could not be seated at " + location + " (boot error: " + plain(stop.Text) + ")"
	}
	r.history[addr] = append(r.history[addr], ensemble.TriedAgent{Agent: r.agents[addr] + " (" + stop.Chair.Provider + ")", Reason: reason})
	var tried []ensemble.TriedAgent
	for {
		r.mu.Lock()
		if len(r.later[addr]) == 0 {
			r.mu.Unlock()
			break
		}
		agent := r.later[addr][0]
		r.later[addr] = r.later[addr][1:]
		r.mu.Unlock()
		candidateOriginal := original
		if def, ok := r.definitions[addr]; ok {
			candidateOriginal.Chair = candidateOriginal.Chair.WithDefinitionOf(def)
		}
		m, err := seatCandidate(ctx, r.client, r.settings, r.spec, candidateOriginal, agent, r.policy, r.blocked, "this run", r.output)
		provider := m.Chair.Provider
		if provider == "" {
			if resolved, resolveErr := r.settings.Defined.ResolveChair(agent); resolveErr == nil {
				provider = resolved.Provider
			}
		}
		named := agent
		if provider != "" {
			named += " (" + provider + ")"
		}
		if err == nil {
			var checks []loop.Chair
			for _, c := range memberChecks(m, r.settings.Score.Score, r.policy) {
				if _, ok := r.cache[loop.ChairConfigKey(c)]; !ok {
					checks = append(checks, c)
				}
			}
			var rs []loop.PreflightResult
			if len(checks) > 0 {
				rs, err = checkPreflight(ctx, r.client, r.worktree, r.settings.PreflightTimeout, r.settings.PreflightRetryWait, checks...)
			}
			for _, result := range rs {
				r.cache[loop.ChairConfigKey(result.Chair)] = result
				if !result.OK && !result.ProfileMissing {
					r.blocked[result.Chair.Provider] = true
				}
				if !result.OK && result.Session != "" {
					cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
					teardownErr := (loop.CAOStepper{Client: r.client}).Unseat(cleanup, result.Session)
					cancel()
					if teardownErr != nil {
						err = fmt.Errorf("preflight teardown: %w", teardownErr)
					}
				}
			}
			if err == nil {
				for _, c := range memberChecks(m, r.settings.Score.Score, r.policy) {
					if result, ok := r.cache[loop.ChairConfigKey(c)]; ok && !result.OK {
						err = fmt.Errorf("BLOCKED (untrusted text from the agent's pane: %s)", plain(result.Reason()))
						break
					}
				}
			}
		}
		if ctx.Err() != nil {
			return loop.Chair{}, ctx.Err()
		}
		if err != nil {
			refused := ensemble.TriedAgent{Agent: named, Reason: plain(err.Error())}
			tried = append(tried, refused)
			r.history[addr] = append(r.history[addr], refused)
			continue
		}
		r.mu.Lock()
		before := slices.Clone(r.members)
		m.Chair.Address = addr
		r.members[index] = m
		members := slices.Clone(r.members)
		r.mu.Unlock()
		change := ensemble.SeatChange{NativeAgent: original.Chair.NativeAgent, NativeDropped: original.Chair.NativeAgent != "" && m.Chair.NativeAgent == "", Address: addr, BlockedAgent: r.agents[addr], BlockedProvider: stop.Chair.Provider, Reason: plain(stop.Text), SeatedAgent: agent, SeatedProvider: m.Chair.Provider, Tried: tried, Reply: m.Chair.Reply, Mid: &ensemble.MidRun{Step: p.Step, Round: p.Round, Turn: p.Turn, Request: p.Request, SeatFailed: stop.SeatFailed, MemoryLost: p.MemoryLost, Saved: p.Saved, Paths: p.Paths, PathsMore: p.PathsMore}}
		changes := []ensemble.SeatChange{change}
		ensemble.FindOverlaps(r.spec.Name, before, members, changes)
		change = changes[0]
		stop.Detail = ensemble.SeatLines(changes, nil)[0]
		r.agents[addr] = agent
		r.changes = append(r.changes, change)
		lost := ensemble.LostProviders(r.original, members)
		stop.Lines = ensemble.SeatLines(changes, lost)
		if r.changed != nil {
			r.changed(members, slices.Clone(r.changes), lost)
		}
		return m.Chair, nil
	}
	lines := []string{addr + ": no listed agent can take the seat:"}
	for _, tried := range r.history[addr] {
		lines = append(lines, "  "+plain(tried.Agent)+": "+plain(tried.Reason))
	}
	return loop.Chair{}, fmt.Errorf("%s", strings.Join(lines, "\n"))
}
