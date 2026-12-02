---
id: agy-account-pool
kind: epic
stage: implementing
tags: [infra, security]
parent: null
depends_on: []
release_binding: null
gate_origin: null
created: 2026-12-01
updated: 2026-12-01
---

# Gemini jobs rotate across several Antigravity accounts

## Brief

`peeragent --agent gemini` runs Neon, Carbon and Opus through one Google Antigravity account: the
desktop's sign-in. When its quota runs out the job stops and someone switches the account by hand.
This epic gives peeragent a pool of signed-in accounts: each quota group stays on one account until it is spent, a job that meets
one account's quota continues on another, and the designer sees the accounts and signs them in from
the terminal or a local page. No call is made to Google's internal APIs; the pool learns about quota
from its own jobs' stops.

The design is `.work/attachments/agy-account-pool/design.md`; the page mock is
`page-mock.html` beside it. Each stage's contract is its feature body.

Not in this epic: Codex or Claude accounts, the interactive `agy` CLI, reading usage percentages
(none is available without Google's internal APIs), cleaning account conversation stores.

## Decisions in force

- Everything lives in peeragent. T3 Code is an optional viewer through its user-hosted HTTP quota
  source, with no change to T3; peeragent never reads T3's provider folders.
- One Gemini runner: `agy acp`. With no pool it uses agy's default folder and sign-in, so the print
  runner is deleted and old sessions still resume.
- Each pool account is a folder passed as `--gemini-dir`, started with `SSH_CONNECTION` set so agy
  keeps the sign-in in the folder (on agy 1.5.21 it otherwise uses the desktop's keyring account).
  The folder's `config` links to the user's `~/.gemini/config`.
- Quota holds are per account and quota group, and an account has two groups: every Gemini model
  (Neon, Carbon and the rest) shares one, and every non-Google model on Antigravity (Opus and any other
  Claude or GPT model) shares the other. A stop on one model holds its whole group on that account.
- Each quota group has one active account, and every job of the group goes to it, parallel jobs
  included, until its quota for the group is spent: no spreading, so the prompt cache stays warm.
  The next account then takes over: the soonest known reset of the group's quota first (resets the
  pool has been told, carried forward by their period; unknown last), then priority, then least
  recently used. No lease table.
- A turn's end is classified from the stop reason, the streamed text, stderr and agy's log; the
  conversation database is a fallback only.
- `--account NAME` pins a job; `--profile` stays Codex's.

## Settled by the designer

- Everything lives in peeragent; he looks at the page first, with the terminal's `status` and T3's
  Limits view beside it.
- A job whose account runs out after work began continues on the next account, in a fresh
  conversation that reads the worktree; `--account NAME` still pins a job that should stop instead.
- Quota groups are as above: all Gemini models share one, all non-Google models another.

## Stages

1. `agy-account-pool-acp-runner`: Gemini jobs run through agy's ACP server. Starts first; needs
   nothing from the designer.
2. `agy-account-pool-rotation`: jobs stay on one account until it is spent, then move on; terminal
   sign-in and status; the picker's rule changes. Its core and commands can be written beside
   stage 1; its failover lands after. Needs the designer's sign-ins to prove on real accounts.
3. `agy-account-pool-page`: the local page, sign-in from the page, notifications, the T3 feed.
   After stage 2.

## Left to confirm signed in

`python3 -I /storage/scratch/peeragent/account-router/spike/confirm_signed_in.py slot-b` signs one
account into a throwaway folder and prints the credential's file name, the model and effort option
ids, a real turn's update kinds and stop reason, and a resume from a new process. The design's
"What the spike confirmed, and what is left" says what each answer changes.
