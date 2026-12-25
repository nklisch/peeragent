---
id: a-launched-id-reaches-the-newest-turn
kind: story
stage: implementing
tags: [infra, tests, docs]
parent: null
depends_on: []
release_binding: null
gate_origin: null
created: 2026-12-24
updated: 2026-12-24
---

# The id a launch prints reaches the job's newest turn

Each resume of a parked turn is a new job with a new id, and the launcher holds the first. In eight days 101 of 2,350
messages went to an id whose job ran on under a later one; the median came 26 minutes late and 10 were never carried on.
`--cancel` on a parked turn answers `success` and changes nothing, so work given to someone else can't be retired.

About 200 lines in today's shape. **It is where this stops for now:** a wanted turn is still resumed late when its follower
died (48 of 4,576 by over five minutes), and one id for the whole job waits in `one-job-from-launch-to-hand-off`.

## What becomes true

1. **`--cancel` ends a parked turn.** Nobody resumes it later, a follower of an older release included, and every reader
   sees it: `turn_end.kind: canceled` with the reason and status `cancelled` in `job.json`, `result.json`, the archived
   result and the index entry, written under the terminal lock. Its report, record and session stay. The answer names the
   heavy jobs it leaves.
2. **`tell` and `--cancel` follow the claims from the id given to the newest turn,** and the answer names the turn reached.
3. **A second follower waits as long as the first lives,** and says once whom it waits for. It gives up after 30 seconds
   today and reports "no job".
4. **The launcher is found by its session id,** so `say` reaches a session that was restarted. Its registry entry goes only
   when its socket is refused or does not exist, never after a timeout or a canceled command. A resumed turn started
   outside a Claude session takes the launcher of the turn it resumes (1,773 of 4,587 have none).
5. **`list --parked` says who follows each turn and since when,** or that no follower is recorded, with the `wait` command.

## Rules

- One function walks the claims, for `tell`, `--cancel` and their answers. It ends at a turn with no claim or a spent
  one.
- `tell` appends under the reached turn's lock, and only while that turn has no live claim; else it walks on. Claims are
  written under the same lock, so a message is either carried by the resume or reaches its turn.
- `--cancel` repeats the walk when the turn it reached was claimed meanwhile. If the claimer lives and its job does not
  exist yet, it waits up to 30 seconds for that job and cancels it; past that it exits 1 and names both ids. Spending such
  a claim does not stop a live claimer: `claimSuspendedTurn` replaces a failed claim. A resume that was created and never
  started, its claimer gone, is canceled with its turn.
- A failed resume that a follower would try again (`unbegunResume` with tries left) is open, not ended: `--cancel` spends
  its claim too.
- On a job whose newest turn has ended, `--cancel` answers with that turn's result and exit 0, as on any finished job
  today, and says that nothing was canceled.
- Against a resume by hand the turn's lock decides. `claimSuspendedTurn` reads the turn's end before it takes the lock; it
  has to read it again inside.
- `jobScopeRecorder` returns an error for a job that has ended. It returns nothing today, so an agent whose turn was
  canceled while it started still starts, in a scope no cancel knows.
- A follower's record is one small file in the parked turn's folder: process identity, session name, since when. It goes
  when the follower leaves, and one whose process is gone does not count. A failed write is told and stops no wait.
  Followers of older releases write none, so the text says "no follower recorded", not "nobody".

## What must not change

- `--wait` and `--wait-any` watch the one turn they are given, resume nothing, print one JSON document and keep their exits
  0, 5 and 6. The role panel in voxlar-dngjen (`tools/studio_roles/members.py`) polls `--wait-any` and takes a parked turn
  for a failure.
- `job --json` keeps `turn_end`, `resume` and `status` in the values they have now. `tools/lib/offered_passes.py`, the work
  tracker and heavy's bound group parts read them.
- No new status or record that an older release would misread: followers of one run on for hours after an upgrade.

## Proof

- Cancel a parked turn while a follower of the previous release waits on it, then end the heavy job. One turn has run, the
  follower exits 1, and `job`, `--wait`, `--wait-any`, `--status`, `--result` and both listings say canceled in both
  releases. A trial of exactly this held once all four places were written; with `job.json` alone, `--wait` still said
  `success` and `suspended`.
- The same after the job's folder was removed.
- `tell` and `--cancel` with the first of three ids, while the third runs and while it is parked.
- `tell` and `--cancel` raced against a follower's claim: no message is left behind, and no turn runs on after a cancel
  that said `cancelled`.
- A first follower held past 30 seconds: the second hands back the same result.
- A session registered again under a new socket receives `say`. A timed-out probe leaves its entry.
- A killed follower no longer shows in `list --parked`.

`docs/CONTRACT.md` ("Turns", "Job Messages"), `docs/MESSAGING.md`, the help text and both skill copies change with it.
