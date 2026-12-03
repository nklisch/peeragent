---
id: agy-pool-staggered-weekly-windows
kind: feature
stage: implementing
tags: [infra, tests, docs]
parent: null
depends_on: []
release_binding: null
created: 2026-12-02
updated: 2026-12-02
---

# agy pool: staggered weekly windows with priming jobs

When every account in a quota group is spent, the next one comes back within about 7/N days instead of after most of a
week. Each group's weekly windows start at even slots, and the pool starts each week itself with a tiny job at its
slot.

The rule is the design's "The stagger [accepted]" (`../../attachments/agy-account-pool/design.md`, under "Choosing an
account"). The simulation and its figures are in
[report.md](../../attachments/agy-pool-staggered-weekly-windows/report.md).

## What becomes true

- **A slot plan per quota group.** Each enabled account gets a weekly start slot, 7/N days after the previous one. The
  plan is recomputed when an account is added, removed, enabled or disabled. The simulated rule: an account may start a
  week only once 7/N days have passed since the latest weekly start among the group's other accounts. A plan that
  picks the slots once to make the total hold smallest is untested; it may be tried and reported against the
  simulated rule.
- **A priming job at each slot.** The serve process runs one tiny real model call for each account and group (an
  Opus-group model for Opus, a Gemini model for Gemini) at the account's slot. It runs whether or not work is waiting,
  and at once when the slot has already passed. The quota summary probe does not start a window; only a model call
  does.
- **A hold in the choice.** An account whose week ended before its slot is not a candidate for that group until the
  slot comes.
  - A job pinned with `--account` still takes the account, and that shifts its slot.
  - The order, the step-around below a tenth, sticky jobs and resumed sessions stay as they are.
  - A pool stop's `usage_resets_at` counts slots.
- **Five-hour windows are never primed.** Use is not paced.
- **The page and `status` show each account's slot,** "waiting for its slot until T" while held, and the next priming.
- **A reading history.** Every quota reading of both windows is appended beside `quota.json`, with a bounded size. It
  settles the simulation's unknowns: the ratio of a five-hour window to a week, the priming job's cost, and whether
  the five-hour windows are fixed or rolling.
- **The docs are rewritten in place:** the order passages in `docs/CONTRACT.md`, `docs/SPEC.md`, `README.md` and
  `docs/ARCHITECTURE.md`.

## Out

- Pacing.
- Priming or staggering five-hour windows.
- Any call to Google's services other than agy's own model call and its loopback language server.
- `ClaimBankedQuotaReset`.

## Evidence that closes it

Tests, each with its control:
- A held account is not chosen before its slot (control: after the slot, it is chosen).
- A pinned `--account` job takes a held account.
- Priming fires once at the slot (controls: not before it, and not twice).
- A passed slot primes at once.
- Five-hour windows are never primed.
- The plan recomputes when an account is added or disabled.

Also the plan printed against the live pool, read only. Then the first slot passing on the live pool, with the priming
job's quota cost read before and after it.

## Left

- The one-time move of priming records from `quota.json` into `prime.json` drops them without writing `prime.json`.
  No live records existed at the deploy, so it moved nothing. Delete the move, or write `prime.json` when it moves
  records.
- A retry may prime again a week that the failed attempt did start: one tiny prompt, with no lockstep.
- If serve stops between launching a priming job and reading its id, that worker has no handle. Systemd stops it with
  the service.
