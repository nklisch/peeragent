# Quota scheduling for the agy account pool: simulation report

The simulation behind the stagger. Its code and plots are in `/storage/scratch/peeragent/quota-scheduling/` until the
feature lands: `sim.py`, `experiments.py` (2,200 runs in about 25 s), `tables.py`,
`compact.py`, `plots.py`, `results/` (`compact.md`, `main.md`, `reach.md`, `unequal.md`, `five.md`, `demand.md`,
`summary.json`, `rows.json`) and `plots/` (`longest_dry_vs_ratio.png`, `timeline_opus.png`, `drift.png`). It read only
`quota.json`, `state.json`, `events.jsonl`, `pool.json` and `internal/agypool/choose.go`, `quota.go`; never `accounts/`.

## Recommendation

Stagger each quota group's weekly windows evenly across the week and start each week with a tiny job at its slot.
Today's order stays exactly as it is. Leave the five-hour windows alone. Total work stays the same; the longest stretch
with every account spent drops from 4–6 days to 1½–2 days for Opus.

## The rule, per group (N accounts)

1. Each account gets a weekly start slot 7/N days after the previous one (every 56 hours for three accounts).
2. When an account's week ends, the pool's own priming job (a tiny real model call) starts its next week at its slot.
   It runs whether or not work is waiting. If the slot has already passed, it primes at once.
3. If a week ends before its slot, the account is held out of that group until the slot comes.
4. Among accounts with a running week, the soonest weekly reset is still used first, and a five-hour limit only routes
   work around an account (the designer's rule, unchanged).
5. The five-hour windows are neither primed nor staggered.

## What the designer would feel

Opus-like demand (four jobs needing about 5.6 times what three accounts supply), r (one five-hour window's quota as a
share of a week's) 0.2–0.5:

- Longest dry stretch: today about 134–138 h (100–112 with a 36-hour quiet stretch a week); staggered 34–46 h. Gemini:
  74 h today against 25 staggered. `plots/timeline_opus.png`: today three accounts burn out within about a day, then
  5½ days of nothing; staggered, three bursts about 2⅓ days apart.
- Cost in total work: one-time and small. Reaching the slots holds accounts idle: 50–92 h from a fresh or aligned
  start, 21–37 h from the live state. On the live Opus start with a quiet stretch a week, the stagger trails "prime
  each week at reset" by a steady 0.27 account-weeks at 8, 16 and 32 weeks. Today's order keeps falling behind priming
  in every week with a quiet stretch: 1.4 account-weeks behind by 16 weeks and 2.2 by 32 for Opus, 4.0 by 32 for
  Gemini (about 4% of supply).
- Fewer mid-job account moves, so more prompt caching: Opus 58 to 15 per 100 jobs at r = 0.2.
- A partial stagger buys almost nothing: at 0.6 of the spacing most of the benefit is gone.

## On "start a job on any waiting window"

- Priming each weekly window at once is right for total work: it never loses more than the priming job's cost, and
  gains 2–4% whenever there are quiet stretches.
- Priming the five-hour windows wastes 0.5–2.5% of all quota for nothing.
- Priming an idle account right now can lengthen dry stretches by putting it in step with the others. Live Gemini:
  priming nklisch now gives a 74-hour worst dry stretch, against 53 under today's order and 25 if primed at its slot.

## Theory

1. A window that starts at first use and fully refills at its end gains nothing by sitting unstarted: starting it early
   only moves its refill earlier. Priming never loses total work; a gap between one window ending and the next
   starting is quota that never arrives.
2. Priming gains only when a week has ended and nobody starts the next one (quiet stretches, or an unstarted account
   left for last). Under constant heavy demand it gains nothing (99.9% against 100%).
3. Total time with every account spent is fixed by supply against demand; no ordering moves it by more than 1–2% (74 h
   a week Gemini, 138 Opus in the simulation). A policy only decides how it is cut up: resets in step put it in one
   block; an even stagger cuts it into N pieces, the longest approaching (dry hours per week) ÷ N. This is how priming
   can lose: by putting resets in step.
4. No pacing is needed for total work. Pacing is a choice of feel: cap jobs on the working account to what is left ÷
   hours until the next slot ÷ one job's burn, at least one job. About the same total; dry stretch 0 h Gemini, 16 h
   Opus (the one-job floor); some work waits nearly all week.
5. Five-hour windows just follow the weekly order; staggering them gave identical results at r ≥ 0.1.
6. Total work doesn't depend on r above about 0.1; the longest dry stretch does. Crossover near r ≈ 5·N/168 (about
   0.09 for three accounts). Opus's live r is at least 0.23 (myydraal's Opus week spent 0.70 over at most three
   five-hour windows, the last run to zero).

## Stagger specifics

- Reaching it from an aligned start takes one cycle: hold the second account 56 h and the third 112.
- Priming at reset keeps an even stagger exactly. Today's order keeps it under constant demand; through a weekly 36-hour
  quiet stretch it drifts toward lockstep (smallest gap 56 to 13 h in 8 weeks; Opus worst dry stretch 34 to 89 h,
  `plots/drift.png`). Drift equals the time an account sits idle past its reset.
- Unequal accounts (weekly sizes 2, 1, 0.5): an uneven stagger (gap after an account = its spend time plus an equal
  share of the dry time) gives Gemini 18 h against 33 even and 58 today. For Opus even and uneven are the same (35 h
  against 120 today).

## Tables

Each cell: work as a share of nominal supply / worst longest dry stretch (h) / p95 longest dry stretch (h), 5 seeds ×
weeks 2–8. Last three columns at r = 0.2: priming cost (account-weeks of 24), mid-job moves per 100 jobs, hours held
idle while dry. Policies: a today's order; b prime every waiting window, weekly and five-hour; c prime each weekly
window at reset; d round-robin; e stagger; e2 stagger at 0.6 of the spacing; f stagger with pacing.

### Gemini, fresh start, constant unlimited demand

| policy | r=0.05 | r=0.1 | r=0.2 | r=0.3 | r=0.5 | primer | moves | held |
|---|---|---|---|---|---|---|---|---|
| a | 100.0/68/68 | 100.0/65/65 | 100.0/74/74 | 100.0/74/74 | 100.0/74/74 | 0 | 3.3 | 0 |
| b | 98.0/68/68 | 98.3/70/70 | 98.1/76/76 | 98.1/76/76 | 98.1/76/76 | 0.445 | 2.5 | 0 |
| c | 99.9/68/68 | 99.9/68/68 | 99.9/74/74 | 99.9/74/74 | 99.9/74/74 | 0.024 | 2.5 | 0 |
| d | 100.0/68/68 | 100.0/74/74 | 100.0/74/74 | 100.0/74/74 | 100.0/74/74 | 0 | 2.3 | 0 |
| e | 98.0/3/3 | 99.9/8/8 | 99.9/25/25 | 99.9/25/25 | 99.9/25/25 | 0.024 | 3.8 | 50 |
| e2 | 99.9/4/4 | 99.9/48/48 | 99.9/69/69 | 99.9/69/69 | 99.9/69/69 | 0.024 | 3.8 | 5 |
| f | 98.0/3/3 | 99.9/1/1 | 99.9/0/0 | 99.9/0/0 | 99.9/0/0 | 0.024 | 1.5 | 0 |

### Gemini, live start, one 36-hour quiet stretch a week

| policy | r=0.05 | r=0.1 | r=0.2 | r=0.3 | r=0.5 | primer | moves | held |
|---|---|---|---|---|---|---|---|---|
| a | 99.1/28/26 | 98.0/52/45 | 98.5/67/57 | 98.5/67/57 | 98.5/67/57 | 0 | 3.6 | 0 |
| b | 98.0/29/26 | 100.0/55/50 | 100.6/69/61 | 100.6/69/61 | 100.6/69/61 | 0.446 | 3.7 | 0 |
| c | 100.3/28/25 | 101.7/54/49 | 102.3/68/60 | 102.3/68/60 | 102.3/68/60 | 0.024 | 3.8 | 0 |
| d | 99.3/28/28 | 99.9/55/48 | 99.9/68/58 | 99.9/68/58 | 99.9/68/58 | 0 | 2.6 | 0 |
| e | 98.1/3/3 | 100.4/8/8 | 101.8/25/25 | 101.8/25/25 | 101.8/25/25 | 0.023 | 3.8 | 37 |
| e2 | 99.8/3/3 | 101.1/41/39 | 102.1/63/59 | 102.1/63/59 | 102.1/63/59 | 0.024 | 3.9 | 3 |
| f | 98.0/3/3 | 100.4/2/2 | 100.3/0/0 | 100.3/0/0 | 100.3/0/0 | 0.023 | 2.6 | 0 |

### Opus, fresh start, constant unlimited demand

| policy | r=0.05 | r=0.1 | r=0.2 | r=0.3 | r=0.5 | primer | moves | held |
|---|---|---|---|---|---|---|---|---|
| a | 100.0/72/72 | 100.0/120/120 | 100.0/138/138 | 100.0/134/134 | 100.0/138/138 | 0 | 57.6 | 0 |
| b | 98.0/72/72 | 99.0/120/120 | 99.4/137/137 | 99.4/138/137 | 99.5/138/138 | 0.152 | 41.6 | 0 |
| c | 99.9/72/72 | 99.9/120/120 | 99.9/137/137 | 99.9/138/138 | 99.9/138/138 | 0.024 | 49.7 | 0 |
| d | 100.0/72/72 | 100.0/120/120 | 100.0/138/138 | 100.0/138/138 | 100.0/138/138 | 0 | 32.2 | 0 |
| e | 98.2/4/4 | 99.9/10/10 | 99.9/34/34 | 99.9/40/40 | 99.9/46/46 | 0.024 | 14.7 | 92 |
| e2 | 99.9/5/5 | 99.9/55/55 | 99.9/79/79 | 99.9/85/85 | 99.9/91/91 | 0.024 | 14.7 | 47 |
| f | 98.2/4/4 | 99.9/7/7 | 99.9/16/16 | 99.9/16/16 | 99.9/16/16 | 0.024 | 3.8 | 32 |

### Opus, live start, one 36-hour quiet stretch a week

| policy | r=0.05 | r=0.1 | r=0.2 | r=0.3 | r=0.5 | primer | moves | held |
|---|---|---|---|---|---|---|---|---|
| a | 94.6/27/15 | 98.0/76/64 | 100.7/100/88 | 101.4/105/93 | 102.0/112/99 | 0 | 28.9 | 0 |
| b | 94.5/4/4 | 98.9/29/29 | 102.0/53/53 | 103.0/59/59 | 103.2/65/65 | 0.166 | 21.0 | 0 |
| c | 96.8/4/4 | 100.0/29/29 | 102.6/53/53 | 103.4/59/59 | 103.4/65/65 | 0.024 | 22.3 | 0 |
| d | 94.7/27/16 | 98.0/76/65 | 100.8/100/88 | 101.5/106/94 | 102.0/112/99 | 0 | 26.0 | 0 |
| e | 95.8/4/4 | 99.2/10/10 | 100.9/34/34 | 101.8/40/40 | 102.6/46/46 | 0.024 | 19.8 | 21 |
| e2 | 96.8/4/4 | 100.0/29/29 | 102.6/53/53 | 103.4/59/59 | 103.4/65/65 | 0.024 | 22.3 | 0 |
| f | 95.7/4/4 | 99.0/7/7 | 100.0/16/16 | 100.1/16/16 | 100.1/16/16 | 0.024 | 4.7 | 19 |

Live starts exceed 100% because windows already open at the start add quota. Live Opus at r = 0.05 leaves 0.25 of a
week unspent under every policy alike, from the starting state.

## What the pool would change (`internal/agypool`)

1. A priming job per account and group (a Neon prompt for Gemini, an Opus prompt for the Opus group), run by the
   pool's serve process at each slot. The quota summary probe does not start a window; a real model call is needed.
2. A slot plan per group, 7/N days apart, recomputed when an account is added, removed, enabled or disabled. Simulated
   rule: an account may start a week only once 7/N days have passed since the latest weekly start among the group's
   other accounts. Untested refinement: pick the slots once so the total hold is smallest (for today's Gemini state it
   halves the holds, 67 to 34 h).
3. A hold in `Choose`: an account whose week ended before its slot is not a candidate for that group. A pinned
   `--account` job still takes it, shifting that account's slot. `compareNext`, the 10% step-around and sticky jobs
   stay. With priming, every account has a known reset, so "unstarted goes last" stops mattering.
4. Optional pacing cap, the designer's choice.
5. A reading history: append every quota reading of both windows to a file (the pool keeps only the latest today).

### Applied to the live state (2026-12-02 22:47Z, simulated rule)

Opus is nearly staggered by chance: nklisch week ends Dec 4 03:48, slot Dec 4 12:22 (hold about 8½ h); nklisch2 ends
Dec 7 06:38, slot passed (prime at once); myydraal ends Dec 9 04:22, slot Dec 9 14:38 (hold about 10 h). One more hold
of about 10 h (nklisch at Dec 11 22:38) and the spacing is even.

Gemini: nklisch unstarted, the other two started 22 h apart. Simulated rule: prime nklisch at Dec 4 12:22, then hold
myydraal about 34 h after Dec 9 04:22 and nklisch about 34 h once more. Hold-minimising plan: prime nklisch at Dec 5
22:03 and hold only myydraal, about 34 h. Gemini isn't saturated today, so staggering it costs and changes nothing
until Gemini work grows.

## Unknowns and the reading that settles each

| Unknown | Assumed | What settles it |
|---|---|---|
| r per group | swept 0.05–0.5; Opus ≥ 0.23; Gemini unknown (≤ about 0.75) | two readings of both windows on one account within one five-hour window: drop in weekly ÷ drop in five-hour |
| priming job's cost | 0.1% of a week | both fractions just before and after one priming job |
| whether a weekly reset refills the five-hour window | it doesn't | the reading right after a weekly reset |
| fixed or rolling five-hour windows | fixed (Opus fits: started 17:52:43, told reset 22:52:43; Gemini unchecked) | readings across one window |
| demand per group | Gemini 4 jobs at 0.8%/job-hour; Opus 4 at 2.5% | the reading history |
| account tiers | equal | the weekly drop for the same job on two accounts |

Model limits: 5-minute steps; steady burn per job; random job sizes; any account runs every job at once; one random
36-hour quiet block a week; agy's "Orchestrator" groups not modelled; nothing measured on the real pool; `state.json`'s
older single-fraction reading disagrees with `quota.json`, so only `quota.json` was used.
