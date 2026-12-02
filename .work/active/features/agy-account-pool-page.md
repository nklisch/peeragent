---
id: agy-account-pool-page
kind: feature
stage: implementing
tags: [infra, security, docs]
parent: agy-account-pool
depends_on: [agy-account-pool-rotation]
release_binding: null
created: 2026-12-01
updated: 2026-12-01
---

# A local page shows the accounts and signs them in

Read with the epic's design, `.work/attachments/agy-account-pool/design.md` ("The page and the T3
feed"), and the mock beside it, `page-mock.html`. The code is the truth where they disagree.

## What this stage gives

`peeragent agy-pool serve --open` opens a page in the designer's browser: a strip per model (how many
accounts are ready, when the first comes back), a card per account (each model ready, spent until a
time with a countdown, or cooling; the jobs running on it; enable, priority, Test, Sign in again,
Remove), recent events, and Add account with a field for the code Google's sign-in leads to. A
desktop notification tells him when a model's every account is spent or an account needs signing
in. T3 Code's Usage → Limits view can show the same accounts by adding one HTTP source.

- In the code: the server, the embedded page, the JSON the page reads, the sign-in relay, the T3
  feed, notifications.
- Reached by doing: `peeragent agy-pool serve --open`; or the server as a user service and T3's
  Settings → Providers → Usage providers → Add HTTP source with `http://127.0.0.1:4319/t3/quota.json`.
- Seen: the page and the notifications.

## Reference map

- claude-unlimited: `daemon.py` (loopback bind checked twice, Host allowlist, per-run CSRF token on
  writes, no CORS, strict CSP, credentials never in responses), `static/index.html` and
  `static/app.js` (`renderProfileCard`, `renderUsageBar`, `renderUsageReset`, polling paused while
  hidden), `notifications.py` (`notify-send` and its macOS and Windows counterparts, categories).
- T3 Code: `packages/contracts/src/providerUsageLimits.ts` (`HttpQuotaResponse`: `version: 1`,
  accounts with `id`, `label`, optional `providerInstanceId`, windows with `id`, `kind`, `label`,
  `usedPercent`, optional `resetsAt`; one bad account fails the whole read),
  `apps/server/src/usage/UsageLimitSources.ts` (GET, optional Bearer, 10 s timeout, 1 MiB cap),
  `AntigravityAuth.ts` (the code-paste panel's wording and phases).
- peeragent: the rotation stage's store and `status --json`, its sign-in code (shared, not copied).

## Behaviours

- Binds 127.0.0.1 only; refuses another Host; writes need the CSRF token the page was served with;
  never returns a credential or a token's path.
- The page polls `/api/pool` every 5 seconds while visible; countdowns tick in the page.
- Every button does what the matching `agy-pool` command does, through the same code.
- Sign in: the server starts the CLI's sign-in, opens Google's link in the browser and shows it with
  Copy, takes the code from the field, reports exit and runs `test`. One sign-in at a time per
  account.
- `/t3/quota.json`: one account per pool account; a window per held model and per cooldown
  (`usedPercent` 100, `resetsAt`); ready models omitted; `providerInstanceId` from the account's
  `t3_instance` when set.
- Notifications on: every account spent for a model; an account needing sign-in or verification.
  Once per event, deduplicated through `events.jsonl`; sent by the process that records the event;
  off switch in `pool.json`.
- README gains the user service unit for keeping the server running.

## Rests on

`agy-account-pool-rotation` (the store, the commands, the sign-in).

## Checks

- Server cases: a write without the token is refused; a foreign Host is refused; no response body
  carries a credential (scan every route's output for the account folder's credential file name and
  for `token`); each button route changes `pool.json` or `state.json` as its command does.
- T3 feed: decodes against T3's schema (a Go test with the schema's rules); a ready model is absent;
  negative control: an account with no holds yields an account with no windows, not an error.
- Notifications: an all-spent event notifies once; a second identical event does not.
- One picture of the page with three throwaway accounts in mixed states (a state file written by the
  test), taken in a browser by the builder, attached to the hand-back.

## Traps

- The page must stay usable on a narrow window.
- The sign-in relay must never log the code or the link's query.
- T3 reads every 5 minutes; that is T3's interval, not the page's.

## Deletes

Nothing.

## Size

About 1,200 to 2,000 lines, one embedded page included.
