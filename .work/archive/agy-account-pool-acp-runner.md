---
id: agy-account-pool-acp-runner
kind: feature
stage: done
tags: [infra, tests, docs, security]
parent: agy-account-pool
depends_on: []
release_binding: null
created: 2026-12-01
updated: 2026-12-01
---

# Gemini jobs run through agy's ACP server

Read with the epic's design, `.work/attachments/agy-account-pool/design.md` (sections "The ACP
runner", "Classifying how an attempt ended", "Corrections"). The code is the truth where they
disagree.

## What this stage gives

Every `--agent gemini` job (Neon, Carbon, Opus) runs through `agy acp` instead of `agy --print`, on
agy's default folder and sign-in: the same account, the same conversations, resumable either way.
Nothing changes for the designer except that the prompt no longer sits in the process list. What it
builds is what the pool stage needs: a runner that can be pointed at an account folder, typed stop
reasons, and a before-work/after-work verdict per attempt.

- In the code: the ACP client, the runner, the turn classifier, the folder options (`GeminiDir`,
  `AppDataDir`, extra environment) that the pool stage fills. No pool yet.
- Reached by doing: any `peeragent --agent gemini ...` job, async or blocking, fresh or `--resume`.
- Seen: the same job results as today (`success`, `usage_limited` with `usage_resets_at`,
  `auth_required`, `capacity_exhausted`, `failed`), and progress events in `--status`.

## Reference map

- Replaces: `internal/gemini/exec.go` (print-mode argv, stream-json parser) and
  `internal/gemini/exec_test.go`. Keep its diagnostics (`isUsageLimitDiagnostic`, `usageResetsIn`,
  `isAuthDiagnostic`, `isCapacityDiagnostic`) as the seed of the classifier, widened to T3's
  patterns.
- Wires through: `internal/app/execute.go` (`targetExecutor`, `ResultFromExecution`),
  `internal/executil` (job environment, terminal-env stripping, process-group ownership in
  `owned_unix.go`, progress in `progress.go`), `cmd/peeragent/main.go` (`runAsyncJob` attempts,
  `--cancel`).
- T3 Code, read from `git -C ~/dev/t3code show origin/main:PATH` (never its working tree):
  `apps/server/src/provider/acp/AntigravityAcpSupport.ts` (version gate, model and `thought_level`
  options, permission modes), `AntigravityTurnOutcome.ts` and its test fixtures (error patterns,
  reset parsing: `quotaResetTimeStamp`, `quotaResetDelay`, `retryDelay`, `Resets in`; `refusal` as
  the quota stop; `VALIDATION_REQUIRED`; `INVALID_THINKING_SIGNATURE`),
  `antigravityAuthSupport.ts` (`buildAntigravityAcpSpawnInput`, environment),
  `AntigravityProtocol.ts` (update kinds, `interaction_` questions). The fork branch
  `patched-antigravity` has 1.5's JSON quota payloads in `AntigravityTurnOutcome.test.ts` and
  `--dangerously-skip-permissions` on full access.
- Spike: `/storage/scratch/peeragent/account-router/spike/acp_probe.py` and `out/` (offline
  initialize, session errors, log lines).

## Behaviours

- `initialize` names peeragent honestly and refuses agy older than 1.5.15 with an upgrade message
  (the first agy whose prompt stays open until the turn's background work ends).
- A fresh job: `session/new`, mode `accept-edits`, model and effort set through the config options,
  the prompt over stdin as a text block. `--resume`: `session/resume`, falling back to
  `session/load`; a session from the print runner resumes.
- Progress: message text and `tool:<title>` events reach `--status`; `agent_session` is recorded as
  soon as the session exists. The final message is the agent text after the last tool call.
- Classification as the design's table says. Each attempt also returns whether it ended before work.
  The quota stop keeps today's contract: `usage_limited`, `metadata.usage_resets_at`.
- `--cancel`: `session/cancel`, then the existing process-group stop.
- A permission request is answered allow-once; a native question (`interaction_` id) is cancelled.
- agy's log for each attempt is written into the job folder and its path kept in the result, so the
  first real quota stop shows where the reset text arrives.

## Rests on

Nothing in flight. `terminal-environment-isolation` (at review) touches target environments; build
on whatever of it is on main.

## Checks

A fake `agy` built from the test binary (the pattern `installFakeClaude` uses in
`cmd/peeragent/final_message_test.go`), speaking ACP from a per-test script:

- a fresh turn streams text and a tool call and ends `end_turn`: success, final message, session
  recorded; negative control: the same turn with a trailing error message is not a success;
- `refusal` with each reset form (timestamp, delay, retry delay, `Resets in`) and with none:
  `usage_limited` with the right `usage_resets_at`, or the one-hour default; negative control: a
  plain 429 without a quota reason is a capacity stop;
- `-32000` at `session/new` and at `session/prompt`: `auth_required`;
- `--resume` uses `session/resume`, and `session/load` when resume fails;
- before-work verdict: an error first is before work; a tool call then an error is not;
- the prompt is absent from the fake agent's argv;
- `--cancel` reaches `session/cancel` and the process ends.

One real run on the desktop's default sign-in, at the lowest cost: `peeragent --agent gemini --model
neon --effort low "Reply with ok"`, then `--resume` of its session with one more short prompt, and
the same for `--model opus --effort low`; and `--resume` of one session the print runner made
before the change (from `peeragent --jobs --all`), with the same short prompt. Record the update
kinds and option ids it saw in the hand-back. No other real run.

## Traps

- `--sandbox` must stay before `--dangerously-skip-permissions`, as in the print runner.
- Model and effort option ids are only listed signed in with network; read them from
  `configOptions`, do not hard-code values the agent did not offer. Opus has no `xhigh`.
- One JSON-RPC message a line; requests from the agent arrive interleaved with updates.
- Closing stdin at the end stops any command agy left running, as print mode does.

## Deletes

The print runner and its tests; the `agy --print` text in `docs/SPEC.md`, `docs/CONTRACT.md`,
`docs/ARCHITECTURE.md`, `README.md`, both copies of the peer skill; adds the changelog line. Closes
`gate-security-gemini-prompt-argv` (move it per the conventions).

## Size

About 1,500 to 2,500 lines written with tests; about 850 deleted.

## Owed after deploy

The next live quota stop on the deployed build ends `usage_limited` with its reset; it decides nothing unless it fails.
