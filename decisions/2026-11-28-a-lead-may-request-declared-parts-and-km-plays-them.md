# A lead may request declared parts and km plays them

This amends the 2026-11-19 rule that no chair chooses a step or messages another chair: a lead may
choose declared parts and brief their work. km validates, plays, records and bounds each request;
called chairs only reply. When one edits, commits or switches branches, the request fails, km restores the worktree, index and HEAD to what the lead left, and the run goes on. This lets a lead use roles on any agent km can seat, not just one vendor's
subagents.

We rejected having the lead call CAO handoff or assign: those terminals would be outside km's
records, usage, timeouts and chairs. We also rejected parsing a harness's own request format.

Matching a native subagent run exactly is not the goal.

km plays requests one at a time: a shared worktree cannot reliably attribute a change while two play. Parallel play and a separate worktree per request were not chosen.

The guard covers HEAD, the index, files git does not ignore, and km's own run files for the step; a request that removes or replaces the run directory fails the step. It does not cover other ignored files, git config, stashes or other refs. Chairs are ordinary agents that can write anywhere on the machine, so these guards catch mistakes and keep km's reports true; they are not a security boundary against a hostile chair. Under that model km's restore of its run files never follows a link out of the run directory, km never reports work as restored when it is not, and never reads a stale file as a fresh reply. Comparing and restoring refs was not chosen: every worktree of a repository shares them, so a restore could undo another worktree's change.

See [the decision allowing an opt-in committing lead](2026-11-28-a-score-may-let-a-calls-lead-commit.md).
