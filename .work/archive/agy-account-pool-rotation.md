---
id: agy-account-pool-rotation
kind: feature
stage: done
tags: [infra, security, tests, docs]
parent: agy-account-pool
depends_on: [agy-account-pool-acp-runner]
release_binding: null
created: 2026-12-01
updated: 2026-12-01
---

# Gemini jobs stay on one account until it is spent, then move on

Read with the epic's design, `.work/attachments/agy-account-pool/design.md` (sections "Accounts and
their folders" through "Commands", and "The studio's model picker"). The code is the truth where
they disagree.

## What this stage gives

The designer signs each Google account in once from the terminal, and from then on Gemini and Opus
jobs pick accounts by themselves: each quota group stays on one active account, parallel jobs
included, so the prompt cache stays warm, and moves to the next account only when that one runs out. He no longer switches accounts by hand; a job stops `usage_limited` only when every account is
spent for that model, with the time the first comes back. `peeragent agy-pool status` shows where
each account stands.

- In the code: the pool core (`internal/agypool`: state, choosing formula, classification to state
  changes), its store (`pool.json`, `state.json`, `events.jsonl`, `pool.lock`), the failover loop,
  the `agy-pool` commands, `--account`.
- Reached by doing: `peeragent agy-pool add NAME` for each account, then any Gemini job.
- Seen: `agy-pool status`, job results' `metadata.account`, `metadata.attempts`,
  `metadata.usage_scope`. The page is the next stage.

## Reference map

- claude-unlimited (read only; it has an uncommitted edit that is not ours):
  `claude_unlimited/router.py` (pure core, exclusion of accounts already tried,
  `_cooldown_deadline`, `observe`, the sticky lane a family, `rotation_key`'s reset-first order),
  `cli.py` (`add_account`, `reauth`: the vendor CLI on an isolated folder). Its usage probe and
  secret store are left out (design, "What the references had").
- T3 Code: `antigravityAuthSupport.ts` (`prepareAntigravityProfile`: 0700 folders, `settings.json`,
  `SSH_CONNECTION`), `Drivers/AntigravityDriver.ts` (`codeLogin`: `--login` with no display, the
  `https://accounts.google.com/` line, the code to stdin, exit 0).
- peeragent: the runner stage's folder options and before-work verdict; `internal/jobs` index
  (`IndexedJobs`, `JobIndexEntry`, `ProcessIdentity`) for running jobs; `internal/app/session.go`
  (`resumeOptions`) for a session's latest job; `cmd/peeragent/main.go` (`runAsyncJob`);
  `internal/input` (subcommands as `say`/`tell` are parsed; `--account`).

## Behaviours

- `add NAME` makes the folder (0700), writes `settings.json`, links `config` to `~/.gemini/config`,
  signs in (link opened in the browser or printed; code typed in the terminal), then `test`.
  `login NAME` signs in again and clears the account's sign-in and verification flags.
- Every agy start for a pool account sets `SSH_CONNECTION`; with no account configured the runner
  uses agy's defaults as in the runner stage.
- A job's attempt picks by the formula: enabled, automatic, signed in, not cooling, the model's
  quota group not held, not tried; the session's own account on a resume, else the group's active
  account; else the soonest known reset for the group, priority, least recently used, name, and
  that account becomes active. Choice and the write naming the job's account happen under
  `pool.lock`.
- Each attempt's end changes state per the design's table, appends to `events.jsonl`, and fails over:
  before work with the same prompt; after work, or a resume whose account has no room, in a fresh
  conversation with the continuation prompt.
- No candidate: `usage_limited` with `usage_scope: "pool"` and the earliest return, or
  `auth_required` naming accounts and the login command, or `capacity_exhausted` when only cooldowns
  block.
- `--account NAME` pins; its stops are recorded; no substitute; `usage_scope: "account"`.
- `status [--json]`, `enable`, `disable`, `priority`, `remove --yes`, `test`.

## Rests on

`agy-account-pool-acp-runner` for the folder options and the before-work verdict. The pool core,
store, commands and sign-in can be written beside the runner stage; the failover loop lands after
it.

## Checks

Pure-core cases with the clock passed in, each with its negative control:

- one active account: three accounts, four parallel Neon jobs all land on the group's active account;
  once its Gemini group is spent, the next job (and a job failing over) goes to the account whose
  known Gemini reset is soonest (unknown last, priority breaking ties) and that account becomes
  active; a reset told once and seen again carries forward by its period; the spent one does not take the group back when its hold
  ends while the new one has room;
- a hold from a Neon stop holds Carbon too on that account (one Gemini group) and leaves Opus
  choosable (the non-Google group); it lapses at its time;
- cooldown: explicit retry delay capped at 30 minutes; without one, 30 s doubling to 30 minutes;
  success resets the streak;
- needs sign-in and needs verification exclude the account until `login`;
- a manual-only account is never chosen unpinned, and is chosen by `--account`;
- no candidate: the earliest return across accounts; `auth_required` lists the right names.

Job-level cases with the fake agy from the runner stage and two or three throwaway account folders:

- a quota stop before work moves the same prompt to the next account under one job id;
- a quota stop after a tool call continues in a fresh conversation with the continuation prompt;
- every account held: `usage_limited`, `usage_scope: "pool"`, earliest `usage_resets_at`;
- `--resume` goes to the session's account; when that account is held, it continues elsewhere;
- jobs started together land on the same active account, and the group moves once (the lock);
- every pool spawn carries `SSH_CONNECTION`; the no-pool spawn does not.

One real check needs the designer: he runs `peeragent agy-pool add NAME` for his accounts (or the
spike's `confirm_signed_in.py` first), and one short Neon job per account runs on it
(`--account NAME --effort low`). The builder asks for this at hand-back and does not sign in
anything itself.

## The picker

When this lands, change the comment block in `~/dev/workstations/config/model-pick.toml` as the
design's "The studio's model picker" says: no account switching by the designer; down only on a
`usage_scope: "pool"` stop, by model (`neon`) or source (`agy`), until `usage_resets_at`; delete the
line about Neon's quota being the same account's. That repository is not peeragent's; the change is
made by whoever lands this stage, in its own commit there.

## Traps

- A pool spawn without `SSH_CONNECTION` silently uses the desktop's account.
- Never open the credential file; sign-in state comes from agy's answers.
- Holds are UTC instants; comparisons are with now.
- `--profile` stays Codex's.
- Removing an account deletes its conversations: `remove` asks for `--yes` and says so.

## Deletes

Nothing beside what it replaces; the docs gain `--account`, `agy-pool` and the new metadata fields
(`docs/SPEC.md`, `docs/CONTRACT.md`, `docs/ARCHITECTURE.md`, `README.md`, both peer skill copies,
changelog).

## Size

About 2,000 to 3,000 lines written with tests.

## Owed after deploy

One `agy-pool add` sign-in on the deployed build shows Google's link, accepts the pasted code without echo, and adds the account; it decides nothing unless it fails.
