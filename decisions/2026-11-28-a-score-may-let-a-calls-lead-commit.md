# A score may let a calls lead commit

Chairs never commit unless the score opts a `calls` lead in with `commits = true`. Called chairs
never commit. Every chair is told never to push, pull, merge, stash, amend, rebase, reset, create
branches, switch branches, or rewrite history in any other way.

A lead's own skill may commit per phase and gate reviews on that commit; forbidding commits makes
it deviate from its skill.

km enforces only that HEAD stays or moves forward on the same branch state, checked after each lead
turn. The rest of the list is instruction: km cannot see a push, and a stash, a tag, a merge or a
commit stranded on another branch passes the check. Later steps and the run's result diff from the
run's base commit, so the lead's commits count as the run's change.

Rejected:
- km commits for the lead at turn boundaries: the lead's skill decides when to commit, and its
  gates depend on those commits.
- commits for every produce chair: only a lead that runs its own harness needs them.
- a km-owned scratch branch folded back at the end: it moves the lead's commits away from the
  branch its skill expects.
- forbidding commits and reviewing through checkpoint trees: this is what the lead's skill deviates
  from.
