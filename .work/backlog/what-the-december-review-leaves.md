---
id: what-the-december-review-leaves
kind: story
stage: drafting
tags: [infra, refactor, tests]
parent: null
depends_on: []
release_binding: null
gate_origin: null
created: 2026-12-25
updated: 2026-12-25
---

# What the review of the whole program leaves open

Each is worth doing on its own; none blocks another.

- **The account hand-off is written twice.** `internal/gemini/accounts.go` and `internal/codex/accounts.go` hold the
  same loop, records and refusals, and `gemini` has its own copy of `accountpool.ContinuationPrompt`. One loop in
  `accountpool` with an adapter for "run once" and "what ended it" removes about 300 lines and gives Claude jobs
  `before_work`, overload and sign-in stops, which they lack: no Claude resume that never began is tried again.
- **A usage limit is handed back at once.** `docs/CONTRACT.md` and a comment in `internal/app/turns.go` say a Codex
  resume retries a usage stop three times; the code does not. Correct the text or build the wait (see
  `one-job-from-launch-to-hand-off`).
- **The gateway tries an overloaded provider three times,** and Claude Code retries by itself on top. Once the accounts
  are tried, hand the answer back.
- **The import and rollback of the older Claude proxy and its session grants** (`transfer.go`, most of `grants.go`, about
  500 lines) can go once the 30-day grants of the December 11 cutover have run out, in mid-January 2027.
- **`agypool` and `codexpool` still have about 25 functions that only add their `Spec`** to an `accountpool` call. Most
  callers are inside the packages or their tests.
- **The Test workflow is red on Windows and macOS,** with failures older than these releases (paths, process and git
  tests). Until it is green it warns of nothing.
- **`cmd/peeragent` has about 160 tests that start real processes one after another,** 8 to 15 minutes a release. What needs no
  process belongs in `internal/app`; files named `round4`, `round5` and `friction_1030` should say what they protect.

`--wait` and `--wait-any` stay as they are: they watch one turn, and voxlar-dngjen's role panel relies on it.
