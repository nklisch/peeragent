# Design: one job from launch to hand-off, and its next turn needs someone who still wants it

**Not ready to build.** The shape held in review and several rules below did not. The item's "Before building" corrects them
and wins where the two differ.

Counts come from about 9,300 job records of eight days on one workstation. *Tried* means a throwaway trial against the
repository's fake agent and a fake `heavy`, the machine's job queue. *Guess* is marked.

## The shape

A job is one order, from launch to hand-off, under one id. Its own worker process waits between its turns. The worker no
longer exits when a turn parks, and no other process has to notice and start a second job.

```
launch J ─► turn 1 ─parks─► waiting ─► somebody listens? ─yes─► turn 2 ─► … ─► hand-off
                                              └─no─► ready: J asks its launcher, and stays ready
```

1. **One gate starts every turn.** Under the job's lock, only the registered current worker clears the wait and counts the
   turn. *Tried:* 400 kills with eight processes racing to bring the job back; no turn started twice.
2. **The wait is always kept; the next turn needs a listener:** a living `peeragent wait J`, a blocking call, or a launch
   that said `--unattended`. Without one the job is *ready* and asks its launcher once: "J can go on and nobody follows
   it. `peeragent wait J` goes on, `peeragent --cancel J` ends it."
3. **`peeragent wait J` is the listener, and it brings back J's worker if that died.** Whatever may go on has a living
   process that wants it, so no service and no timer is needed.
4. **Giving work away is one step:** `--cancel J`, or `--replace J` on the launch that takes over.

## Why

| Harm in eight days | Count | Mended here by |
|---|---|---|
| A message to an old id while a later turn runs | 101 of 2,350; median 26 minutes late, 10 never carried on | One id |
| `--cancel` on a parked job says "success" and does nothing | Leaves no trace | One id |
| A wanted turn resumed over 5 minutes late | 48 of 4,576, 22 hours in all; 9 in 10 came within 3 seconds | The worker waits; the launcher is asked |
| A job whose work was given away would wake | 13 parked turns nobody followed; none was still wanted | The listener rule |
| A restarted session misses an end | 13 restarts; misses not counted | A notice at session start |
| A usage limit is handed back at once | 11, never twice in one order | A wait with a time |

A wrong wake runs to the hand-off: half take under 23 agent minutes, 1 in 10 over 116, in a folder another agent may hold.
A wrong hold costs one line to a living launcher, or the time until a session returns. So the gate fails on the side of
holding.

**A line in the inbox does wake an idle Claude session:** 38 of 38 lines that arrived at an idle session were answered, half
within 5 seconds, the slowest after 25. It needs the user's setting `crossSessionInbound: accept` and a Unix socket.
Where it can't ask, the job stands as ready in the list. 673 of the 688 orders that parked were launched by a Claude session.

## The rules

**Record.** `job.json` gains `waiting {for, set, until, since, ready_at}` and `turns`. The save that ends a parked turn
writes `waiting` and keeps the job `running`. While it waits, the job still shows `turn_end.kind: suspended` with its wait
set and stands in `list --parked`, so outside readers need no change.

**End of a turn,** decided once under the lock: a wait set means waiting; else mail the turn never read means one more turn
with it (39 of 452 hand-offs had some); else the turn's honest end.

**Gate.** Under the lock it reads attempt, worker, the latest wait set, folder and account again. A missing folder or
account ends the job with that reason. A record that can't be written starts nothing.

**Turn number.** Each turn's processes get `PEERAGENT_TURN`. `park`, `finish` and `inbox` check it under the lock and are
refused when it is another turn's or no turn runs. *Tried:* without it, a helper left from turn one finished turn two and
dropped its wait.

**Locator.** `index/running/J` holds the id and folder, written before the first spawn. Readers go from it to the job's
record, never through the capped `index/jobs`. It goes only once the result is on disk; once ends are tracked, the
unheard note is written before it goes.

**The waiting worker** runs `heavy wait` in ten-minute slices, so heavy's client can become its 0.1 MB program; reads its
job file every two seconds; replaces itself with the installed release when it begins to wait, keeping its process
identity (Linux and macOS); and sets its memory-kill rank to that of a session, since workers start at a rank that is
killed first.

**Listener.** A small file with a process identity in the job's folder. A dead listener does not count.

**Repair.** `wait J` brings J's worker back within two seconds. Any launch and any `wait` brings back every dead waiting
worker. Queries repair nothing. `peeragent recover J` replaces a waiting job's worker, alive or not: a waiting job runs no
agent, so that is always safe.

**Cancel** writes the end under the gate's lock, stops the worker and names the heavy jobs it leaves. *Tried:* 200 cancels
raced against the gate; no turn began once cancel had answered.

**Replace.** `--replace OLD` cancels OLD, confirms that its agent is gone, and only then creates the new job. If it can't
confirm, it refuses to launch and says so.

**A resume by hand:** `--resume J "text"` on a waiting job ends the wait and gives J that text as its next turn, under the
same id.

**Memory.** A waiting worker holds 4 to 7 MB; 16 of them 60 to 105 MB, where one shared process holds 19. If 32 waits with
their clients come to hold over 300 MB, waiting is centralized under the same ids.

## Rejected

- **One follower for all jobs, as a service.** Its gain is starting turns while no launcher lives, which is where the
  unwanted ones were. It keeps an id per turn and adds a program to install, watch and update on three systems.
- **A timer that repairs.** A job nobody listens to can't go on anyway, and a listener repairs its own. It earns a place if
  `--unattended` launches become common.
- **Reading from the folder that work was given away.** A new commit or another job in the folder marked 40 turns that
  went on, unwanted or not, and missed 5 of the 13 that were given away. It is told in the prompt and at the launch, and
  cancels nothing.
- **Following the chain of ids** in `tell` and `--cancel`. About 200 lines (guess) that mend the first two harms and keep the
  rest. This is what is built for now: `a-launched-id-reaches-the-newest-turn`.

## What would change the shape

Waiting workers that hang while alive more than about once a week, in a way one process would not; or nights where work
must go on with no session alive becoming normal.

## Open

- Nothing was tried on Windows or macOS.
- An agent that outlives its worker is stopped by its systemd scope on Linux; elsewhere nothing finds it.
- Work given away while a `wait` still runs, by someone who does not use `--replace`.
