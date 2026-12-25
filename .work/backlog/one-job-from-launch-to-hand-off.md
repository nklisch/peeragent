---
id: one-job-from-launch-to-hand-off
kind: feature
tags: [infra, tests, docs]
parent: null
depends_on: [a-launched-id-reaches-the-newest-turn]
created: 2026-12-24
updated: 2026-12-24
---

# One job, one id, from launch to hand-off

A job's own worker waits between its turns and starts the next one itself, under the id its launch printed, as long as
someone listens. No `wait` has to survive for the wait to be kept. The design, with its counts and trials, is
`.work/attachments/one-job-from-launch-to-hand-off/design.md`.

## What brings it back

- Late resumes hurt again. The level accepted now is 48 of 4,576 over five minutes late in eight days, 22 hours in all.
- A second machine needs it, a Windows laptop or one where work must go on with no session alive.

Two parts stand without it, if they are wanted first: a session told at its start which of its jobs ended or stand ready,
and an opt-in wait for a usage limit's reset (11 limits in eight days).

## Before building

The shape held in review; the way to it did not. Where the design says otherwise, this list wins. *Tried* means shown on
fakes.

- **Older programs must not touch a waiting job.** Under status `running`, v0.42.8 settles it as interrupted and drops the
  wait, and its worker sends the first prompt again (tried). Use a status it leaves alone and a worker entry it refuses.
- **Reopening an older parked turn:** a claim that names the turn itself, written before the record, makes an older
  follower spin (2,128 times in 1.5 seconds) or run the first turn again (tried). Write it last, or let old turns drain.
- **The gate honors a result already written.** A cancel killed between `result.json` and `job.json` still lets the next
  turn start (tried). Take the terminal lock.
- **Save the wait before clearing the set,** and stamp the set and the report with their turn. A full disk loses the wait
  in one order and parks the next turn falsely in the other (tried).
- **Flush the record and the running marker,** and the state "turn begins" before the agent starts. After a power loss an
  uncertain turn is interrupted, never repeated.
- **Reserve the launch key before the start.** It is written afterward, so a crash lets a retry start a second job.
- **Only a successful park waits, and only a clean finish earns a turn for late mail.** Say what becomes of the report the
  turn before it handed in.
- **Replacing a live waiting worker takes a new attempt under the lock,** with listener, wait set and readiness read again
  there. Listener records stay outside the agent's own folder. A blocking caller must not settle the job when its first
  worker goes.
- **A restarted session has to be told in the first release.** Its old socket is dead, and a printed end that nobody read
  must not clear the reminder.
- **Work promised as unattended needs a timer.** After a memory crash neither listener nor worker is left, and the next
  launch can be five hours away.
- **Windows:** ending a process tree, an identity that survives a reboot, and a detached worker are not built. Nothing was
  tried there or on macOS.
- **Callers:** `--wait` and `--wait-any` stay on one turn with one document; the folder of parked turns is read until the
  old ones are gone; heavy finds the wait set in `turn_end`; a blocking call exits 1 on `unfinished`.
- **What the new loop must keep:** capacity retries without a listener, three tries of a resume that never began, scope
  numbers that never repeat, and the running marker's format, which the account pools share.
