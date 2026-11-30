package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/jystringfellow/kapellmeister/internal/ensemble"
	"github.com/jystringfellow/kapellmeister/internal/loop"
)

const defaultEnsembleName = "default"

var ensembleHelp = "ensemble to seat: a file in " + ensemble.RepoDir + "/NAME.toml or " + loop.Home() + "/" + ensemble.UserDir + "/NAME.toml, or [ensembles.NAME] in " + loop.UserConfigPath(loop.Home()) + "; role flags override only [ensembles] and [chairs] (default: your [chairs])"

func auditionCommand(args []string) error {
	fs := flag.NewFlagSet("audition", flag.ContinueOnError)
	worktree := fs.String("worktree", "", "git worktree the chairs start in")
	name := fs.String("ensemble", "", ensembleHelp)
	roles := chairFlags(fs, loop.AllRoles()...)
	timeout := fs.Duration("timeout", 0, "how long each chair gets to close its cue (default [run] preflight_timeout, else 4m)")
	keep := fs.Bool("keep", false, "leave the ensemble's CAO session running after the audition")
	caoURL := fs.String("cao", "", "cao-server URL (default $CAO_API_BASE_URL, then [cao] url, else http://127.0.0.1:9889)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *worktree == "" {
		return errors.New("-worktree is required")
	}
	wt, err := worktreeDir(*worktree)
	if err != nil {
		return err
	}
	s, err := loop.LoadSettings(loop.Home(), wt)
	if err != nil {
		return err
	}
	s, chairs, members, err := lineUp(s, wt, *name, roles)
	if err != nil {
		return err
	}
	if err := resolveEnsembleMembers(wt, *name, s.Defined, members, os.Stdout); err != nil {
		return err
	}
	if len(members) > 0 {
		chairs, err = ensemble.ChairsFor(s.Score.Score, members)
		if err != nil {
			return err
		}
	}
	for _, note := range s.Score.Score.CommitNotes() {
		fmt.Fprintln(os.Stdout, note)
	}
	if *timeout == 0 {
		*timeout = s.PreflightTimeout
	}
	km, err := os.Executable()
	if err != nil {
		return err
	}
	policy := s.Policy
	sizeMembers(policy, members)
	ctx, stop := loop.SignalContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	client := newClient(firstNonEmpty(*caoURL, s.CAOURL), s, os.Stdout)
	if err := ensureProfiles(ctx, client, &policy, stepChairs(chairs, s.Score.Score)); err != nil {
		return err
	}
	ensembleName := firstNonEmpty(*name, defaultEnsembleName)
	fmt.Printf("→ audition %s: %d chair(s)\n", ensembleName, len(members))
	fmt.Printf("seat fallback %s for km run; audition does not fall back\n", map[bool]string{true: "on", false: "off"}[s.SeatFallback])
	audition := ensemble.Audition{Client: client, Ensemble: ensembleName, Worktree: wt, Members: members, Timeout: *timeout, KM: km, Keep: *keep}
	report, err := audition.Run(ctx)
	if err != nil {
		return err
	}
	fillChairPermissions(ctx, client, &report, members)
	if err := writeJSON(filepath.Join(filepath.Dir(report.Queue), "report.json"), report); err != nil {
		return err
	}
	printAudition(os.Stdout, report, *keep)
	if !report.OK {
		if s.SeatFallback && *name != "" {
			spec, found, err := ensemble.Find(*name, loop.Home(), wt, s.Defined)
			if err != nil {
				return err
			}
			if found {
				auditionAlternatives(ctx, audition, s, spec, report, &policy, os.Stdout)
			}
		}
		failed := failedChairs(report)
		return fmt.Errorf("audition failed for %d chair(s): %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}

func auditionAlternatives(ctx context.Context, audition ensemble.Audition, s loop.Settings, spec ensemble.Spec, report ensemble.Report, policy *loop.Policy, out io.Writer) {
	blocked := map[string]bool{}
	for i, result := range report.Chairs {
		if !result.OK {
			blocked[audition.Members[i].Chair.Provider] = true
		}
	}
	for i, result := range report.Chairs {
		if result.OK || ctx.Err() != nil {
			continue
		}
		primary := audition.Members[i]
		_, later := spec.Listed(primary.Section, primary.Name, s.Agents, s.Defined)
		if len(later) == 0 {
			continue
		}
		kind := "cue failed"
		if strings.HasPrefix(result.Problem, "boot:") {
			kind = "boot failed"
		}
		status := "no eligible alternative"
		for _, entry := range later {
			if !ensemble.Eligible(entry, s.Agents) || ctx.Err() != nil {
				continue
			}
			next, err := spec.Seat(s.Defined, primary.Section, primary.Name, entry)
			if err != nil || blocked[next.Chair.Provider] {
				continue
			}
			next.Chair = next.Chair.WithDefinitionOf(primary.Chair)
			if err := checkPin(*policy, next.Part, next.Address(spec.Name), entry, next.Chair); err != nil {
				continue
			}
			if err := ensureProfilesTo(ctx, audition.Client, policy, memberSteps(next, s.Score.Score, policy), out); err != nil {
				status = entry + " could not be checked: " + plain(err.Error())
				continue
			}
			trialAudition := audition
			trialAudition.Members = []ensemble.Member{next}
			trialAudition.Keep = false
			sizeMembers(*policy, trialAudition.Members)
			trial, err := trialAudition.Run(ctx)
			if err != nil {
				status = next.Chair.String() + " could not be checked: " + plain(err.Error())
				break
			}
			status = next.Chair.String() + " failed"
			if trial.OK {
				status = next.Chair.String() + " ok"
				break
			}
		}
		fmt.Fprintf(out, "%s  %s %s; fallback %s\n", result.Address, primary.Chair.String(), kind, status)
	}
}

func printAudition(w io.Writer, r ensemble.Report, kept bool) {
	printChairTable(w, r, "CUE")
	if kept && r.Session != "" {
		fmt.Fprintf(w, "session %s kept; attach with `tmux attach -t %s`\n", r.Session, r.Session)
	}
	unguarded := 0
	for _, chair := range r.Chairs {
		if chair.Unguarded {
			unguarded++
		}
	}
	printPermissionNote(w, unguarded)
}

func printChairTable(w io.Writer, r ensemble.Report, cueHeader string) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	permissions := false
	for _, chair := range r.Chairs {
		if chair.Permissions != "" {
			permissions = true
			break
		}
	}
	fmt.Fprintf(tw, "CHAIR\tAGENT\tBOOT\t%s\tRESULT", cueHeader)
	if permissions {
		fmt.Fprint(tw, "\tPERMISSIONS")
	}
	fmt.Fprintln(tw)
	for _, c := range r.Chairs {
		result := "ok"
		if !c.OK {
			result = c.Problem
		}
		cue := "-"
		if c.CueMS > 0 {
			cue = millis(c.CueMS)
		}
		chair := c.Chair
		if c.Reply == loop.ReplyMessage {
			chair += " reply message"
		}
		if c.NativeAgent != "" {
			chair += " (native agent " + c.NativeAgent + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s", c.Address, chair, millis(c.BootMS), cue, result)
		if permissions {
			fmt.Fprintf(tw, "\t%s", c.Permissions)
		}
		fmt.Fprintln(tw)
	}
	tw.Flush()
}

func millis(ms int64) string {
	return (time.Duration(ms) * time.Millisecond).Round(100 * time.Millisecond).String()
}

func cueCommand(args []string) error {
	if len(args) == 0 || args[0] != "done" {
		return errors.New("usage: km cue done -queue FILE CUE [NOTE]")
	}
	fs := flag.NewFlagSet("cue done", flag.ContinueOnError)
	queue := fs.String("queue", "", "the cue queue file named in the cue")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *queue == "" || fs.NArg() == 0 {
		return errors.New("usage: km cue done -queue FILE CUE [NOTE]")
	}
	if err := ensemble.Close(*queue, fs.Arg(0), os.Getenv("CAO_TERMINAL_ID"), strings.Join(fs.Args()[1:], " ")); err != nil {
		return err
	}
	fmt.Println("cue", fs.Arg(0), "closed")
	return nil
}
