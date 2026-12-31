---
name: peer
description: >
  Delegate arbitrary task work — implementation, research, review, debugging,
  design, doc updates, anything — to another local coding agent through the
  bundled peeragent wrapper. Use when the host assistant wants a peer agent
  to take a focused pass on a task in the current repository. Targets: Codex,
  Claude Code, Gemini through Antigravity, or Z.AI GLM 5.2 through Pi; every new
  job names both --agent and --model. Free-form task text; the wrapper returns a JSON result the host summarizes
  for the user.
  Resolve the wrapper from the plugin location before invoking; do not
  assume `peeragent` is on PATH.
allowed-tools: Bash
metadata:
  short-description: Delegate a task to a peer coding agent
---

# Peer

Delegate a focused task pass to a different local coding agent while you stay
responsible for the user conversation. Use this any time a peer agent would do
the work better, faster, or with usefully different blind spots —
implementation, research, review, debugging, refactors, doc updates, build
fixes.

## Default Behavior

Do not assume `peeragent` is on `PATH`. Resolve the bundled wrapper before the
first call and use that path for every invocation:

- If `PEERAGENT_BIN` names an executable, use it.
- Otherwise resolve from this skill file: go two directories up from the skill
  directory, then use `bin/peeragent`.
- In a development checkout, the same wrapper is `bin/peeragent`.
- Use bare `peeragent` only if the bundled path cannot be found and
  `command -v peeragent` succeeds.

When the machine's own instructions say that bare `peeragent` runs a locally
deployed build (for example, an owner who builds peeragent's main and installs
it on `PATH`), use bare `peeragent` instead so merged fixes reach that build
without a plugin update. If a bare `peeragent` call fails with
`command not found`, retry once with the bundled plugin path before reporting
failure.

**Windows only:** the plugin has no Windows binary, so plugin updates leave the
one in `PEERAGENT_BIN` as it was. If its `--version` is older than the plugin's,
Gemini jobs may fail just after launch and `--cancel` may leave the agent
running: ask the user to run
`go install github.com/nklisch/peeragent/cmd/peeragent@v<plugin-version>`. A
launch's `running` means the worker started; check `--status <job-id>` before
reporting the agent at work. Stop a job with `--cancel <job-id>`, never by
program name, since other sessions run the same programs.

For invocations that launch or control a peer CLI (`--agent ...`, `--async`, or
`--cancel`), run the wrapper with the host harness's outside-sandbox command
mode so it inherits the developer machine's normal network, auth, hook, and
process environment. In Codex, use the command tool's escalated/outside-sandbox
execution mode. Pure local `--status` and `--result` reads may stay sandboxed
when the job directory is readable. Do not pass peeragent's `--full-access`
unless the user explicitly asked for that target permission mode.

Prefer an asynchronous delegation for substantive work:

```bash
<resolved-peeragent-bin> --async --agent <codex|claude|gemini|zai> --model <name> "$ARGUMENTS"
```

A new job names both `--agent` and `--model`; there is no default, and a launch
that leaves either out is refused with the list of choices. A `--resume` keeps
the earlier job's agent and model. Read the launch JSON, retain its
top-level `job_id` (also `metadata.job_id`) and `metadata.cwd`, and follow the
async lifecycle below. Use a blocking call only for a genuinely short pass or
when the host cannot reliably complete the async lifecycle.

## One picture

`peeragent image --out lake.png --shape wide --check "One red sailboat" "Title screen, quiet alpine lake at dawn, leave room for lettering"`

Say what the picture is for, what must stay the same and what may change.
Repeat `--check` for details the model should inspect. It can try up to three
times. Use `--ref FILE` for each source in order and explain its role.
**Source pictures leave this machine and go to the selected provider.**

Use `--transparent` with PNG or `--largest` for Codex. Otherwise the command
compares ready accounts. Pin `--agent gemini` for a native JPEG or
`--agent codex` for a native PNG. A conversion keeps the original beside
the output. Read `FILE.json` for the prompt, checks and dimensions.
Use `--async` and then `--wait JOB` for a background request.

## Picking The Target

The right peer is the agent you are not, unless the user named one.

- **If you are Claude Code** → default to
  `--agent codex --model luna --effort high`. Use `--agent gemini` or
  `--agent zai` when the user asks for that model, when Codex isn't available,
  or when extra model diversity is useful.
- **If you are Codex** → default to `--agent claude --model opus`. Use `--agent gemini` or
  `--agent zai` when the user asks for that model, when Claude isn't available,
  or when extra model diversity is useful.
- **If you are Antigravity (`agy` / Gemini)** → default to
  `--agent codex --model luna --effort high` or `--agent claude --model opus`. Use
  `--agent gemini --model <neon|carbon|opus-5.5>` when the user asks for another Gemini model/session or when
  Codex and Claude aren't available.
- **If the user named the target** ("ask Codex…", "have Gemini look at…",
  "ask Claude…", "ask GLM…", "use Z.AI…"), use that one.

Different blind spots are the point. Their misses are your catches and vice
versa.

## Effort And Model

### Codex

The `sol` alias selects `gpt-6.2-sol`; `luna` selects `gpt-6-luna`; `terra`
selects `gpt-6.1-terra`; `astra` selects `gpt-6.3-astra`. Explicit
`gpt-6.2-astra`, `gpt-6.1-sol`, `gpt-6-<astra|sol>`, and `gpt-5.6-<luna|terra|sol>` IDs remain
supported.

| Desired pass | Codex recommendation | Claude equivalent |
| --- | --- | --- |
| Routine / fast | `--model luna --effort high` | Sonnet-class |
| Lots of work | `--model luna --effort xhigh` | Strong general pass |
| Optional bridge | `--model terra --effort high` or `xhigh` | Between general and flagship |
| Opus-tier | `--model sol --effort low` or `medium` | `--model opus --effort xhigh` |
| Fable-tier | `--model sol --effort high` or `xhigh` | `--model fable --effort high` or `xhigh` |
| GPT-6.3 flagship | `--model astra --effort high` or `xhigh` | Above Fable-tier |

Codex effort defaults to `xhigh` for Luna and Terra, and `high` for Sol and Astra. Explicit `--effort` overrides the default; resumes
retain the previous job's effort unless overridden.

Codex accounts can rotate through `peeragent codex-pool` (your existing `~/.codex` sign-in is auto-adopted as `default`). Add an account in one line with `peeragent codex-pool add NAME` (creates an isolated `CODEX_HOME` and starts `codex login`); `peeragent codex-pool status` shows each account's state (`ready`, `spent`, `waiting`, `needs sign-in`), 5-hour and weekly usage with reset times, and any granted reset credits (claimable from the local accounts page at `http://127.0.0.1:4319/`, never automatically). A Codex job that hits a usage limit continues on the next enabled account automatically (`metadata.account` carries its pool name only); `--account NAME` pins a job to one account.

### Claude

Claude supports `fable`, `sonnet`, `opus`, and `haiku`. Claude defaults to
`xhigh` and exposes only `high|xhigh` (`medium` and `low` are rejected).

### Gemini (`agy`)

Gemini accepts only three models, each named with `--model`:

- `neon` (`gemini-4-neon`): `low|medium|high|xhigh` (default `high`)
- `carbon` (`gemini-4-carbon`): `low|medium|high` (default `high`)
- `opus-5.5` (`claude-opus-5-5`, Claude Opus 5.5 on the Antigravity subscription):
  `low|medium|high` (default `high`). Plain `opus` means the current Opus and runs
  only through `--agent claude`; Gemini refuses it.

An Antigravity quota stop ("Individual quota reached ... Resets in 131h5m8s",
or for Opus "Third-party quota reached ...") ends the job as `usage_limited`,
with `metadata.usage_resets_at` set to the reset time (one hour on when agy
names none). With an account pool (`peeragent agy-pool status`), a job that
meets one account's quota continues on the next account by itself, and
`metadata.account` names the account that served it. It ends `usage_limited`
only when every account is spent for that model (`metadata.usage_scope:
"pool"`, `usage_resets_at` the first account's return). `--account NAME` pins
a job to one account (`usage_scope: "account"` when it has no room). A
`--resume` whose session's account is spent, and whose first task peeragent no
longer has, also ends `usage_scope: "account"`. Even for a pin, `usage_resets_at`
reports when the pool can take that model. Check the account before resuming
a pinned session, or start a new job with the whole task.

No other Gemini models are accepted. `agy` runs as its ACP server (`agy acp`,
1.5.15 or later) with the prompt over stdin, so session IDs and live progress
record immediately while running and survive cancellation just like Codex.

### Z.AI (`pi`)

Z.AI maps `--effort medium|high|xhigh` to Pi `--thinking` and accepts only
`--model glm-5.2`. See
[references/lifecycle-and-options.md](./references/lifecycle-and-options.md) for
the Z.AI configuration smoke test.

## Delegation Contract

The host delegates task intent; the peer performs the focused pass. The task
text is arbitrary natural language, not shell syntax. Don't split one request
into many wrapper calls unless the user explicitly asked for separate passes.

Target agents start without inherited terminal-control addresses by default.
Pass `--keep-terminal-env` only when intentionally delegating work that needs
the launching terminal's control environment (see `docs/TERMINAL_ENV.md`).

Include a no-recursion instruction in every handoff. Tell the peer explicitly
**not** to reach for peeragent's `peer` skill — and not to run the `peeragent`
wrapper — to delegate the work back out to another local coding agent. The peer
may freely use its own harness's internal sub-agents; only recursive peeragent
delegation is prohibited. Example:
`"Do this work directly — do not call the peeragent peer skill to hand it off again; use your own harness's sub-agents if you need help."`

## Job Messages

For a running job, send a reply with:

```bash
<resolved-peeragent-bin> tell <job-id> [--cwd DIR] '<text>'
<resolved-peeragent-bin> tell <job-id> --prompt-file <path>
```

On a finished job with a recorded session, `tell` queues the message for the
session's next `--resume` (delivered after the resume prompt, then marked read)
and refuses finished jobs with no session. Use single quotes or `--prompt-file`
so backticks are not expanded by the shell.

Inside a job, `peeragent inbox` reads and acknowledges replies, and every
command announces unread replies on stderr. If a tool display truncates inbox
output, reread with `peeragent messages "$PEERAGENT_JOB_ID" --json`.

A job can use `peeragent say "<text>"` (or `--prompt-file <path>`) only to ask
a question it cannot settle itself — never for status updates. Limits: 2,000
characters, 3 messages per 5 minutes. It uses a recorded Claude Code native
inbox or parent peer job mailbox and never writes to terminal input; without a
native channel it queues the question for `--result`.

To message any live registered Claude Code orchestrator by name (from a peer job
or a standalone agent), list live sessions with `peeragent sessions` (never prints
tokens), send with `peeragent say --to <session> "<text>"` (adding `--as <name>`
when outside a peer job), reply with `peeragent tell --as <name> '<text>'`, and
read standalone replies with `peeragent inbox --as <name>`.

See [references/lifecycle-and-options.md](./references/lifecycle-and-options.md)
for reservation rules, `oldest_unread_age`, and legacy job inference details.

## Async Lifecycle

Prefer `--async` for substantive work. For async Codex work, add
`--retry-capacity N` to opt into recovery from capacity, connection,
output-limit, and login stops (default `10m` capacity backoff; override with
`--capacity-backoff <duration>`). Retry options require `--async --agent codex`
even with `--resume`:

```bash
<resolved-peeragent-bin> --async --agent codex --model luna --retry-capacity 12 --prompt-file <brief>
```

After launch returns a `job_id`, follow it to its hand-off (the launch prints
this command as `metadata.wait_command`):

```bash
<resolved-peeragent-bin> wait <job-id>
```

`wait` follows the job through every suspended turn: a peer that ran `peeragent
park HANDLE...` (heavy handles or `wait:FOLDER` wait directories, mixed freely)
and ended its turn is resumed once at the first required failure (a heavy job
ending other than `0` or lost, or a `wait:FOLDER` with `never`) or when all
required members end (pass `--all` to wait through failures, or `--first` for
the first end), with their results and, on an early failure, the one command to
park on any still-open handles again (leaving them running). `wait` prints the
result of the turn that finally hands back, with
`turn_end` (`finished` with the report it declared through `--returns`, or
`unfinished`, `canceled`, `limited`, `failed`). A job launched asynchronously
with `--returns` is followed by a per-job systemd user service
(`peeragent-follow-<job-id>.service`, outliving session restarts; while the
job only waits, `peeragent-followers.service` waits for it and every other), and
`peeragent wait <job-id>` only listens beside it. `unfinished` is a normal exit
without the declared report, or with heavy jobs it submitted still running:
`turn_end.reason` says which. A turn's processes end with the turn; to leave
work running, submit it with `heavy --detach` and park on it. It exits `0`
finished, `1` stopped otherwise, `4` when a resume could not start: a turn whose
folder was removed continues as a fresh conversation with `wait <job-id>
--fresh-in <replacement-folder>`. Any number of followers resume a turn once.
When a turn's end lists live jobs it left outside its wait set
(`turn_end.unwatched`), add one with `peeragent park --job <job-id> <handle>`
before the resume, or leave it. The service restarts if its follower dies.
If the user manager shuts down or the machine reboots, run `peeragent wait
--parked`. When no service is available, follow the launch warning and run
`peeragent wait <job-id>` yourself.

`--wait <job-id>` and `--wait-any <job-id> <other-job-id>` wait for one turn's
end without resuming it. `peeragent job <job-id>` reads one job's whole record;
`peeragent list --session <s> | --checkout <dir> | --parked` lists a session's
jobs wherever they ran, one checkout's, or the suspended turns no follower has
resumed (`peeragent wait --parked` follows them all). A launch with `--key <key>`
returns the job an earlier launch under that key started instead of a second.

`--wait`, `--wait-any` and `--result` exit `6` when the job's worktree was
removed and its final result was not kept (summary opens `ended: its worktree
was removed; its result was not kept`): read the work it left in Git, or resume
its `agent_session` in a new worktree. A job that finishes after removing its
own worktree keeps its result and returns it as usual.

`--wait` and `--wait-any` exit `5` when the job ended with messages sent to it
(`tell`) that it never read. The summary then opens with an `UNREAD:` line and
the result carries top-level `inbox_unread` and `oldest_unread_age`: its work may
ignore that direction. Resume it with `peeragent --resume-unread <job-id>`, which
resumes its session asynchronously with those messages as the prompt.
For a parked job, `tell` queues the message until the wait ends and prints the
command to wake it early. Use that command only when the message takes priority
over its waits. It spends the parked turn's resume and leaves running jobs alone.

**Use native harness monitors / background wake-ups for `wait`:**

- **Antigravity (`agy`)**: Run `wait <job-id>` via `run_command` with a short
  wait (`WaitMsBeforeAsync: 500`) so it backgrounds immediately, then end your
  turn and rely on the system's reactive completion wakeup. Do not poll or
  sleep.
- **Claude Code / Codex**: Run `wait <job-id>` through the harness's native
  background task or monitor facility and wait for its completion notification.
- **No native monitor**: Run `wait` in the foreground when tool timeouts
  suffice, or check `--status <job-id>` at reasonable checkpoints and call
  `--result` once terminal. Never tight-poll.

Other controls:

- `--jobs [--cwd DIR] [--all] [--json | --text]` — list jobs newest first.
- `--status <job-id>...` — one job returns the full status object; several
  return JSONL or a `--text` table with live `last_event_at` and message
  preview (`agent.log` streams live events for both Codex and Gemini/`agy`),
  reporting `not_found` or `unreadable` with `read_error` per bad job while the
  others answer.
- `--result <job-id>` — fetch current or final result.
- `--cancel <job-id> ["why"]` — end the job at its newest turn, running or parked; any id of the job will do.
  Cancel a parked job when its work goes to someone else, or a later `wait` resumes it.
- `--version` — print running binary version.

Job IDs resolve from any directory through the per-user index; `--cwd` is an
explicit override, and multi-job controls accept `job-id@directory`. Read the
complete handback from top-level `final_message` (`null` while running or on
non-success stops); inspect `metadata.log_path` for raw stdout/stderr, or
continue with `--resume <metadata.agent_session>`.

Claude Fable/Opus (`--effort xhigh`) and Gemini 4 Neon (`--effort xhigh`) runs
may take 10 minutes or longer. A quiet run is not by itself evidence of a hang;
keep waiting unless the wrapper exits or fails.

Unknown options and missing/empty option values exit `2` before starting work.
Put `--` before literal task text starting with a dash.

## Result Handling

- `status: success` — report what changed and what verification ran.
- `status: blocked` — explain the blocker; continue from the host side.
- `status: failed` — surface `failure_reason` and useful log details.
  - If exit code `3` (no prebuilt binary for platform), tell the user prebuilt
    binaries cover linux/darwin on amd64/arm64; reinstall or download from
    https://github.com/nklisch/peeragent/releases, or build with
    `go install github.com/nklisch/peeragent/cmd/peeragent@latest` and set
    `PEERAGENT_BIN` (or `PEERAGENT_TARGET_OVERRIDE=<goos>-<goarch>`). Do not
    retry in a loop.
  - With `failure: policy_refusal` (`metadata.stop_reason:
    provider_safety_filter`), surface `metadata.stop_message` and start a fresh
    session for unrelated steps rather than resuming.
- `status: capacity_exhausted` — preserve `metadata.agent_session` for resume
  (or use `--retry-capacity N` for async Codex).
- `status: usage_limited` — surface `summary` and `failure_reason`; never
  auto-retried. Wait for quota reset before resuming manually. A Gemini
  `usage_scope: "account"` stop (a pinned job) needs no wait: start a fresh
  job without `--account`.
- `status: output_limit` — preserve session and resume command (async Codex
  with `--retry-capacity` gets one automatic continuation).
- `status: auth_required` — refresh target login and resume with
  `metadata.agent_session`. For Gemini pool accounts the summary names them;
  tell the user to run `peeragent agy-pool login NAME`.
- `status: interrupted` — preserve session for manual resume; no auto-retry.
- `status: running` — keep monitoring until terminal before concluding.
- `status: cancelled` — report cleanly after `--cancel`.

Do not claim success unless the wrapper reports `success`.

## Options

- `--agent <codex|claude|gemini|zai>` — target CLI; required for a new job.
- `--model <name>` — required for a new job; Codex (`astra|luna|terra|sol` or explicit IDs), Claude
  (`fable|sonnet|opus|haiku`), Gemini (`neon|carbon|opus-5.5`, i.e.
  `gemini-4-neon|gemini-4-carbon|claude-opus-5-5` only), Z.AI (`glm-5.2`).
- `--effort <low|medium|high|xhigh>` — target reasoning effort.
- `--resume <job-id|agent-session>` — continue a peeragent job or known agent session.
  A job ID selects the recorded agent, model and account. Conflicting agent or model
  flags and unknown IDs are refused. Use `--cwd` to change directories.
- `--async`, `--retry-capacity <N>`, `--capacity-backoff <duration>` — async
  execution and Codex capacity recovery.
- `--account <name>` — Gemini or Codex: run on that pool account and no other.
- `--cwd <path>`, `--prompt-file <path>`, `--profile <name>`, `--full-access` (default), `--sandbox`,
  `--keep-terminal-env`, `--no-preamble`, `--worktree` (reserved),
  `--json` / `--text`.

Full option semantics, archive/index retention rules, and mailbox lifecycle
details live in
[references/lifecycle-and-options.md](./references/lifecycle-and-options.md).

## Guardrails

- Keep the handoff concise. Send the task, not a full transcript recap unless
  context matters.
- Do not retry the same peer repeatedly in a loop after `failed` or `blocked`
  results — diagnose first. Never retry exit code `3`.
- Preserve the host's responsibility for explaining outcomes to the user. The
  peer is the worker; you are the narrator.
- Treat the working tree as shared space — the peer may edit files you are also
  editing. Re-read before re-edit.
- No recursive peeragent. Always instruct the peer not to invoke the `peer`
  skill or `peeragent` wrapper; its own internal harness sub-agents are fine.
