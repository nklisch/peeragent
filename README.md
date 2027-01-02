# Peeragent

Peeragent is a Claude Code, Codex, and Antigravity (`agy`) plugin that lets a
host assistant delegate arbitrary task work to a peer local coding agent —
Codex, Claude Code, Gemini through Google Antigravity, or Z.AI GLM 5.2 through
Pi.

Use it when you are working in Claude Code, Codex, or Antigravity and want
another local agent/model to take a focused task pass — implementation,
research, review, debugging, refactors, docs, build fixes, anything. The host
assistant keeps the conversation with you; the peer agent inspects or edits the
repo, runs verification when it can, and returns a small result for the host to
summarize.

## What It Can Call

Peeragent wraps local CLIs you already have installed:

- `codex`: OpenAI Codex CLI through `codex exec`
- `gemini`: Gemini (and Claude Opus) through Google Antigravity CLI's ACP server, `agy acp`
- `claude`: Claude Code CLI through `claude --print`
- `zai`: Z.AI GLM 5.2 through Pi, `pi --provider zai --model glm-5.2 -p`

It does not include accounts, API keys, Codex, Claude Code, Antigravity, Pi,
or Z.AI access. Install and authenticate/configure the target CLIs you want to
use before delegating work.

## Install From The Marketplace

Claude Code:

```sh
claude plugin marketplace add nklisch/peeragent
claude plugin install peeragent@peeragent
```

Codex:

```sh
codex plugin marketplace add nklisch/peeragent
codex plugin add peeragent@peeragent
```

Google Antigravity (`agy`):

```sh
agy plugin install https://github.com/nklisch/peeragent/tree/main/plugin
```

Pi:

```sh
pi install git:github.com/nklisch/peeragent@v0.43.14
```

The Pi package loads the `peer` skill from `plugin/skills`, so its wrapper
resolution lands on the bundled `plugin/bin/peeragent` shim and committed
platform binaries.

On the four supported platforms (linux amd64/arm64, darwin amd64/arm64),
the plugin runs immediately with no download and no Go toolchain required —
prebuilt binaries are committed in `plugin/bin/<goos>-<goarch>/peeragent`.

On any other platform, install from source (requires Go 1.25 or newer):
`go install github.com/nklisch/peeragent/cmd/peeragent@latest` (or pin
`@v<plugin-version>` to match your installed plugin), then set `PEERAGENT_BIN`
to the installed binary (typically `$(go env GOPATH)/bin/peeragent`).
Prebuilt release archives for the four supported platforms are also published at
https://github.com/nklisch/peeragent/releases for manual install. If your
platform is misdetected, set `PEERAGENT_TARGET_OVERRIDE=<goos>-<goarch>` to
select a present binary.

On Windows, agent CLIs installed through npm can be launched through their
`.cmd` shims, including from paths with spaces and parentheses. The shared
runner preserves quoted arguments and shell characters when a shim forwards
`%*` to a native executable. Arguments travel through process-local environment
variables and expand after shell parsing, preserving multiline tasks without
interpreting their contents as commands. This requires the shim to preserve
delayed expansion at its forwarding command, as npm shims do. Native launches
retain their normal argument handling. Codex prompts are sent through stdin
for both new and resumed sessions, so large tasks (including `--prompt-file`
input) bypass Windows command-line limits. Other targets still pass prompts as
arguments: a quoted argument exceeding cmd.exe's 8191-character limit is
rejected before launch; use a native agent executable for those tasks.

Claude Code's POSIX cache wrapper follows the active install named in
`plugins/installed_plugins.json`, so a session's older PATH entry can pick up an
updated plugin without restarting. This requires the older wrapper to contain
the forwarding logic, and Python 3 or jq to read the record. Missing records or
readers keep the current install running. `PEERAGENT_BIN` and source checkout
builds retain precedence. Codex currently has no equivalent install-path record;
its wrapper keeps the existing selection.

## Using It

The plugin exposes one skill in Claude Code, Codex, and Pi:

- `/peer`: delegate a focused task pass to a peer local coding agent

Example prompts:

```text
/peer --agent codex --model luna --effort high Fix the failing parser test and run the relevant test package.
/peer --agent claude --model fable --effort xhigh Refactor the result formatter and update its tests.
/peer --agent gemini Inspect the CLI docs and patch stale usage text.
/peer --agent zai --effort xhigh Ask GLM 5.2 to audit the retry edge cases.
```

The host assistant remains responsible for reading the wrapper result and
explaining the outcome to you. For substantive work, the skill prefers
`--async`, starts `peeragent wait <job-id>` through native background monitors
or completion wake-ups when available, and reads the hand-off result.

## Why Peeragent Uses Skills And A CLI

Peeragent deliberately uses a host skill that invokes the bundled CLI instead of
registering an MCP server. The skill prefers `--async` for substantive work and
runs `peeragent wait <job-id>` through native host monitoring or completion
wake-ups when available. Short tasks can remain blocking; `peeragent job`,
`--result` and `--wait` provide explicit job controls.

MCP is not registered because it provides request/response tools, not a portable
completion wake-up for detached work. Blocking calls compete with host MCP
timeouts; async MCP calls return before completion and depend on the model
remembering to poll. The CLI instead provides an attached `--wait` process that
a host's native monitor can observe. Native host agent channels can provide lifecycle
notifications, but that is a host capability rather than something a generic
peeragent MCP server can reproduce.

## Agent Equivalence And Defaults

Peeragent does not automatically replace a host assistant's normal sub-agent
pattern. If you want that behavior, add a project instruction to `CLAUDE.md` or
`AGENTS.md` telling the host when to delegate through `/peer`.

The `sol` alias selects `gpt-6.2-sol`; `astra` selects `gpt-6.3-astra`; `luna`
selects `gpt-6-luna`, and `terra` selects `gpt-6.1-terra`. Explicit
`gpt-6.2-astra`, `gpt-6.1-sol`, `gpt-6-astra`, `gpt-6-sol`, `gpt-5.6-luna`, `gpt-5.6-terra`, and
`gpt-5.6-sol` IDs remain supported.

Use GPT-6 for routine Codex work and jump to GPT-6.3 Astra for the most
demanding passes. Luna is the fast default, Sol is the higher-capability GPT-6.2 tier,
Astra is the GPT-6.3 flagship above Sol, and Terra is an optional bridge when
Luna is not enough but Sol is more than the task needs:

| Desired delegated pass | Recommended Codex target | Rough Claude tier |
| --- | --- | --- |
| Fast or routine | `--agent codex --model luna --effort high` | Sonnet-class |
| Lots of routine work | `--agent codex --model luna --effort xhigh` | Strong general-purpose pass |
| Middle bridge | `--agent codex --model terra --effort high` (or `xhigh`) | Between the general and flagship tiers |
| Opus-tier | `--agent codex --model sol --effort low` (or `medium`) | `--agent claude --model opus --effort xhigh` |
| Fable-tier | `--agent codex --model sol --effort high` (or `xhigh`) | `--agent claude --model fable --effort high` (or `xhigh`) |
| GPT-6.3 flagship | `--agent codex --model astra --effort high` (or `xhigh`) | Above Fable-tier |

Most callers can jump directly from Luna to Sol rather than routing through
Terra. Every new job names both `--agent` and `--model`: there is no default
agent or model, and a launch that leaves either out is refused with the list of
choices (a `--resume` keeps the earlier job's). Gemini through Antigravity takes
`neon` (Gemini 4 Neon), `carbon` (Gemini 4 Carbon) or `opus-5.5` (Claude Opus 5.5; plain `opus` means the current Opus and runs through `--agent claude`). Peeragent sets the
model and thinking level in agy's ACP session (agy 1.5.15 or later). Z.AI through Pi is fixed to `glm-5.2`;
`--model glm-5.2` is accepted for explicit metadata, and no other Z.AI models
are surfaced by peeragent.

Claude Code project snippet:

```markdown
## Peer Delegation

When you would normally use an implementation, research, or review sub-agent,
prefer `/peer` for concrete code changes, bug fixes, refactors, tests, docs
updates, build fixes, research passes, and review passes in this repository.

- Use `/peer --agent codex --model luna --effort high` for routine work and
  Luna at `xhigh` when there is lots of work. Jump to Sol at `low|medium` for an
  Opus-tier pass or `high|xhigh` for a Fable-tier pass; Terra is an optional
  bridge. Use GPT-6.3 Astra at `high|xhigh` for the most demanding passes.
- Use `/peer --agent claude --model fable` for the strongest Claude pass.
- Use `/peer --agent gemini` for a Gemini 3.7 Flash pass through Antigravity.
- Use `/peer --agent zai` for a Z.AI GLM 5.2 pass through Pi.
- Use `--effort xhigh` when the work is dense or the stakes are high.
- Research-only and review-only delegation are allowed.
- Do not use peeragent for planning-only orchestration work.
```

Codex project snippet:

```markdown
## Peer Delegation

When you would normally use an implementation, research, or review sub-agent,
prefer `/peer` for concrete code changes, bug fixes, refactors, tests, docs
updates, build fixes, research passes, and review passes in this repository.

- Use `/peer --agent claude --model fable --effort xhigh` for the strongest
  Claude pass; Opus, Sonnet, and Haiku remain available for lower tiers.
- Use `/peer --agent gemini` for a Gemini 3.7 Flash pass through Antigravity.
- Use `/peer --agent zai` for a Z.AI GLM 5.2 pass through Pi.
- For Codex, use GPT-6 Luna at `high` for routine work or `xhigh` for lots of
  work. Jump directly to Sol at `low|medium` for an Opus-tier pass or
  `high|xhigh` for a Fable-tier pass. Terra is an optional middle bridge. Use
  GPT-6.3 Astra at `high|xhigh` for the most demanding passes.
- Do not use peeragent for planning-only orchestration work.
```

## Generate or edit one image

```sh
peeragent image [--agent codex|gemini] --out FILE [--async] [--ref FILE]... \
  [--shape square|wide|tall] [--transparent] [--largest] [--check TEXT]... \
  (TEXT | --prompt-file F)
```

Describe the use, subject and constraints. Each reference goes to the provider.
The signed-in model uses its built-in tool and inspects up to three attempts.
The job waits by default. With `--async`, use `peeragent --wait JOB` to collect its result.

Codex (Astra) handles transparency and the largest native size. Otherwise
the command prefers the provider with more ready accounts, with Gemini
(Neon) first on a tie, and explains the choice on standard error.
Framing is a request. Neither tool takes exact pixel dimensions.

Choose PNG or JPEG by file extension. Converting a Gemini JPEG to PNG keeps
`FILE.original.jpg` byte for byte. The reverse conversion keeps
`FILE.original.png`. The worker decodes the picture and checks framing and
requested transparency. `FILE.json` records dimensions, sources, the tool
prompt and its provenance, attempts, refusals, observations and job ID.
A failed visual verdict leaves the picture and sidecar for inspection and fails the job.

## Direct CLI Usage

Clone and build for local development:

```sh
git clone https://github.com/nklisch/peeragent.git
cd peeragent
make build
```

Blocking mode is the default:

```sh
bin/peeragent --agent codex --model luna --effort high "Implement the requested change and run relevant tests."
bin/peeragent --agent gemini "Implement the requested change and run relevant tests."
bin/peeragent --agent claude "Implement the requested change and run relevant tests."
bin/peeragent --agent zai "Implement the requested change and run relevant tests."
```

Read task text from a file:

```sh
bin/peeragent --agent codex --model luna --prompt-file task.md
```

Run against another checkout:

```sh
bin/peeragent --cwd /path/to/repo --agent claude "Update the CLI help text."
```

Ask for human-readable output:

```sh
bin/peeragent --text --agent gemini "Fix the failing parser test."
```

Continue a prior target-agent session:

```sh
bin/peeragent --resume <job-id> "Check whether the revision addressed your prior concerns."
```

Every launch has a `metadata.job_id`, including blocking and resumed calls.
Text output prints the job id; blocking text calls also print it to stderr before waiting.
Blocking calls retain and collect their worker's exit. If it exits before writing
a terminal result, the job fails with the worker's exit status and a log path;
the caller returns failure and that exited worker does not block a later resume.
When available, JSON output includes `metadata.agent_session`. Use that value
for continuity inside one review loop. Start a fresh call without `--resume`
when you want an independent second opinion.

The default result is intentionally compact: for Codex JSONL output, peeragent
surfaces only the final completed agent message in `details`. Scripts should
read the complete, untrimmed handback from the top-level `final_message` string
(`null` while running, after a failed or resumable stop, or when the target produced
none). A failed result keeps its stop cause in `summary`, with the last agent
message in `details`; an interim update is not promoted to a final handback. If you need to
inspect the raw target stdout/stderr, open `metadata.log_path`; for continuity,
use `metadata.agent_session` to resume the target session.

Target agents start without the launching terminal's control environment by
default, preventing use of inherited pane/socket addresses to inject terminal
input. Use `--keep-terminal-env` for a deliberate need; the job records the
choice. See [the terminal environment policy](docs/TERMINAL_ENV.md) for the
complete variable list and scope. Authentication and ordinary shell settings
remain available.

## Models, Effort, Profiles, And Access

`--resume <job-id|agent-session>` accepts a peeragent job ID or an agent session ID
known to peeragent. A job ID selects that job's recorded session, agent, model,
account and directory. Conflicting `--agent` or `--model` values are refused.
A session ID uses the latest job's model unless you supply `--model`. Use
`--agent` to distinguish sessions shared by multiple agents. Unknown IDs and
jobs without a usable session exit 2 before launch, even with both flags.

On a resume, a nonempty `--prompt-file` or piped task replaces the assignment.
An inline follow-up, `--resume-unread`, or a wake-up after parking keeps the
latest assignment. If the work moves to a fresh conversation, peeragent
includes that assignment along with the latest instructions.

For older jobs, confirm the replacement prompt in the job that started the
follower. Earlier records did not distinguish inline messages from prompt
files. From the source checkout, run
`go run ./scripts/repair-assignment.go SOURCE OLD [TURN ...]` with the
replacement job ID, the obsolete assignment ID and any affected turn IDs.
This updates their saved origins and records the correction beside the
replacement prompt. If an older worker writes back the obsolete origin,
restarts using the updated executable still honor the correction for that
follower. A different origin is left alone.

Both forms inherit the latest effort unless overridden with `--effort`. Resumes use full access unless you pass `--sandbox`. Use `--cwd` to change the
working directory, for example when the original worktree was removed.
Launch and result metadata show
the resolved options. A new job must name `--agent` and `--model`; only a resume may omit them.

Codex, Gemini, Claude, and Z.AI GLM 5.2 support `--effort`. Codex defaults to
`xhigh` for Luna and Terra, and `high` for Sol and Astra. It accepts `low`,
`medium`, `high`, and `xhigh`. Gemini defaults to `high` effort (`neon` accepts `low`, `medium`, `high`, and
`xhigh`; `carbon` and `opus` accept `low`, `medium`, and `high`). Z.AI defaults to `high` and
accepts `medium`, `high`, and `xhigh`. Claude defaults to `xhigh` and accepts
only `high` or `xhigh` through peeragent:

```sh
bin/peeragent --agent codex --model luna --effort high "Implement the routine change."
bin/peeragent --agent codex --model luna --effort xhigh "Work through the large routine change."
bin/peeragent --agent codex --model sol --effort medium "Run an Opus-tier review."
bin/peeragent --agent codex --model sol --effort xhigh "Run a Fable-tier migration."
bin/peeragent --agent codex --model terra --effort high "Use the optional middle tier."
bin/peeragent --agent codex --model astra --effort xhigh "Run the GPT-6.3 flagship pass."
bin/peeragent --agent claude --model fable --effort xhigh "Untangle the hardest integration test."
bin/peeragent --agent claude --model opus --effort xhigh "Run an Opus pass."
bin/peeragent --agent gemini --model neon --effort high "Run a Gemini 4 Neon pass."
bin/peeragent --agent gemini --model carbon --effort high "Run a Gemini 4 Carbon pass."
bin/peeragent --agent gemini --model opus-5.5 --effort high "Run Opus 5.5 through Antigravity."
bin/peeragent --agent zai --model glm-5.2 --effort xhigh "Review the cross-module migration for hidden regressions."
```

Codex accepts the short aliases `astra`, `luna`, `terra`, and `sol` and passes
`astra` as `gpt-6.3-astra`, `luna` as `gpt-6-luna`, `sol` as `gpt-6.2-sol`,
and `terra` as `gpt-6.1-terra` to the Codex CLI. Explicit `gpt-6.2-astra`, `gpt-6.1-sol`,
`gpt-6-astra`, `gpt-6-sol`, and GPT-5.6 IDs are also supported. Claude
supports `--model
fable`, `--model sonnet`, `--model opus`, and `--model haiku`. Gemini accepts
only `neon` (`gemini-4-neon`,
`low|medium|high|xhigh`), `carbon` (`gemini-4-carbon`, `low|medium|high`) and
`opus-5.5` (`claude-opus-5-5`, Claude Opus 5.5 served by the Antigravity
subscription, `low|medium|high`). Peeragent passes the normalized model and
effort to `agy`; other Gemini models are rejected. When Antigravity answers with
its quota stop ("Individual quota reached ... Resets in 131h5m8s"), the job ends
`usage_limited` and `metadata.usage_resets_at` carries the reset time, unless an
account pool (below) has another account with room. For pooled jobs the reset
time always describes the provider's quota group. A pinned job can stop while
the pool reports that another account can take work immediately. Z.AI accepts only `--model glm-5.2`;
peeragent intentionally does not surface the other Z.AI models that Pi may
list.

```sh
bin/peeragent --agent gemini --model neon --effort xhigh "Implement the requested change."
bin/peeragent --agent gemini --model carbon --effort high "Implement the requested change."
bin/peeragent --agent zai --model glm-5.2 "Implement the requested change."
```

### Several Antigravity accounts

Gemini jobs can rotate across several Google accounts. Sign each in once:

```sh
peeragent agy-pool add             # opens Google's sign-in and prints its link; paste the code
                                   # (or the address of the page Google lands on) back;
                                   # the account is named by its email (the part before @)
peeragent agy-pool add personal --manual   # an explicit name; only used when a job names it
peeragent agy-pool                 # per account: ready, spent until, waiting for slot,
                                   # cooling, needs sign-in, and the accounts page's address
peeragent agy-pool plan            # read-only staggered weekly slots and holds per group
```

Every job of a quota group (all Gemini models; all non-Google models such as
Opus) goes to that group's one active account, so the prompt cache stays warm:
the account whose weekly limit resets soonest, then by priority; a 5-hour limit
only steps around an account. Weekly windows stagger evenly across each group's
N enabled automatic accounts, 7/N days apart: an account whose week ended
before its slot waits out of unpinned choices until its slot arrives, and
`peeragent agy-pool serve` starts each week at its slot with one tiny pinned
priming job for that group (five-hour windows are never primed, and use is not
paced). The pool reads each account's weekly and 5-hour
limits from agy itself, through agy's own `/usage` command in an ACP session of
an agy it started: a short-lived agy for an idle account, the page's Refresh or
`agy-pool test`, and a session of its own on a running job's agy, at most once
a minute and as each attempt ends. The command makes no model call. When agy's
answer no longer reads, the pool records that once per agy version and learns
limits from its jobs' quota stops until peeragent reads it again. Each pool stores current readings, history and the last 500 events
in `pool.sqlite` beside the editable `pool.json`. The first load imports
the previous quota and event files and leaves them as recovery copies.
New readings keep seven days of full detail and the latest reading per
account and group per UTC hour before that. A fresh reading at a configured limit holds the account for that group. A job that meets an account's
quota continues on the next account under the same job id (with the same prompt
before any work, otherwise in a fresh conversation told where the work began
and what to check before repeating anything), and ends `usage_limited` with
`metadata.usage_scope: "pool"` only when every account is spent or waiting for
its slot for its model (with `metadata.usage_resets_at` counting slots).
A resumed session goes back to the account it was opened on
(`metadata.session_account`) while it has room, even while waiting for its slot;
it continues elsewhere only when its first task
is still on disk, and otherwise waits for that account. `metadata.account`
names the account that served it and `metadata.attempts` lists each attempt.
`--account NAME` pins a job to one account (ignoring slot holds). `peeragent agy-pool login NAME`
signs an account in again, `test NAME` checks it without spending quota, and
`enable`, `disable`, `priority NAME N` and `remove NAME --yes` (which deletes
its conversations) manage the pool. The pool lives in
`~/.config/peeragent/agy-pool/` (`PEERAGENT_AGY_POOL_DIR` overrides it); with no
account in it Gemini runs on agy's own sign-in.

The pool has a local page: each account's state per quota group (ready, spent
until a time, waiting for its slot until a time, cooling, needs sign-in) with
live countdowns, each account's next weekly slot and the group's next priming
(including any failed priming job), each quota
group's weekly and 5-hour limits as agy reports them (each with a bar, its reset and how old
the reading is; an idle account is read by a short agy start at most every ten
minutes while the page is open), the tokens it has used since the group last
reset where agy has not reported (read from the account's own conversations on
this machine; a guide, not a quota), the jobs running on it, recent events, and Add account and Sign in again with a field for the code
Google's page leads to.

```sh
peeragent agy-pool serve --open        # http://127.0.0.1:4319/, until Ctrl+C
peeragent agy-pool install-service     # Linux: a systemd user service that keeps it running
```

`install-service` writes `~/.config/systemd/user/peeragent-agy-pool.service`
and enables it; the unit it writes looks like this:

```ini
[Unit]
Description=peeragent: the Antigravity account pool's page
After=default.target

[Service]
ExecStart=/path/to/peeragent agy-pool serve --port 4319 --no-browser
Environment=PATH=...           # the shell's PATH, so the service finds agy
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
```

On Windows it prints how to start the page at sign-in instead. T3 Code's
Usage → Limits view can show the same accounts: add the HTTP source
`http://127.0.0.1:4319/t3/quota.json` under Settings → Providers → Usage
providers. Desktop notifications say when every account is spent for a quota
group or an account needs signing in; `"notifications_off": true` in
`pool.json` stops them.

### Accounts and usage limits

Run `peeragent claude-pool status` for usage and model routes or add `--json` for scripts.
Open the [local accounts page](http://127.0.0.1:4319/) to see each account's
state, model groups, remaining share and reset time. Expand a row for
all windows, history, running and recent jobs, and sign-in controls.

Each slider sets the share **used** before automatic placement moves on.
The defaults are 90% for five hours and 98% weekly. Adjust a slider on the
account row, then choose **Apply** to save that limit or **Cancel** to undo it.
Older reserves are folded into the visible stop once. The slider then sets
the entire limit. If every account is at its limit,
automatic placement waits unless a planned reset restores room. An explicit `--account NAME` can
go beyond a configured limit while the provider still has room.

### Claude Code gateway

Choose **+ Add** under Claude, give the account a label and complete Claude
Code's browser sign-in on the server machine. Each sign-in opens a dedicated
Chromium-family window. For an imported account, check the email shown on
its row. Signing in with a different subscription leaves the row signed out. Each sign-in has its own
`CLAUDE_CONFIG_DIR` under the user config directory's `peeragent/claude-pool`
(`PEERAGENT_CLAUDE_POOL_DIR` overrides the pool root). While the page is
open, Claude Code's stream JSON `get_usage` reports subscription windows
about every five minutes without sending a prompt. Missing windows and
reset times are shown as unavailable.

**Saved resets.** Claude can grant an account a saved reset that refills a spent
limit early. The page keeps them as **notes made by hand**, in
`saved-resets.json` beside the Claude pool. Claude lists them only for its own
apps, `get_usage` leaves them out, and peeragent does not ask under another
app's name, so claude.ai has the current list. Notes from releases that did
read it stay, with their date.

- **Add one** copies a reset down from claude.ai: the account, what it refills
  and when it expires. **Mark used** retires one, with **Undo** until it
  expires. A note past its expiry goes away by itself.
- The list puts first the reset that gives back the most: a used-up limit whose
  own refill is furthest away. Rows signed in to one Claude account name each
  other and their resets count once.
- **Use on claude.ai** names the reset, the limits now and the account to be
  signed in to, opens claude.ai's usage page in a Chromium-family browser window
  with a dedicated `--user-data-dir` profile kept for that account alone under
  peeragent's state folder (mode `0700` on Unix), and reads that account's usage
  through Claude Code when you come back. Sign in once per account; future opens
  reuse that profile. peeragent prefills nothing, reads no cookie, password,
  session or page content, passes no debugging, extension or scripting flags,
  and never spends a reset. Claude Code cannot either: its `/limit-reset`, where
  offered, is a different session reset that uses the weekly limit. The same
  works from a terminal:

  ```sh
  peeragent claude-pool open ACCOUNT
  peeragent claude-pool open --with-resets
  ```

  `--with-resets` works down the accounts in the page's suggested order, one
  window at a time (opening the next when you close one or press Enter), and
  opens duplicate rows of the same Claude account once. Set `PEERAGENT_BROWSER`
  to pin a specific Chromium-family browser executable if needed.
- A week found refilled early lifts the hold that waited for it, so the account
  takes work again, and the page asks whether the reset was used.
- Desktop reminders come a day and three hours before an unused reset expires,
  and when an account with one reaches its weekly limit. They work from the
  notes and the usage already read, with the page open or closed.

Codex rows show saved resets from Codex's own usage reply. Antigravity's
`/usage` does not report any.

The optional Linux gateway can switch accounts between turns and keep
Fable on its own account. The page previews routes until the gateway starts.
Installing the gateway unit leaves it off. The gateway shares the page's
usage reads, refreshes through Claude Code and honors provider holds.
See the [Claude cutover and rollback instructions](docs/CLAUDE_POOL.md)
before using `peeragent claude-pool import`. It moves refreshable logins
out of the stopped local claude-unlimited store.

**Split mode.** In the Claude section of Accounts or Command Center, choose
how many accounts to use. **All available** takes the highest-priority
signed-in automatic subscriptions with room for the requested model. When
one runs out, the next eligible account takes its place. With fewer
available, the gateway uses the ones that remain. Lower priority numbers
come first.

Choose **Top priorities only** for a fixed range. For example, **3 of the
top 5** stays within the five highest-priority enabled automatic subscriptions,
even if some are signed out or all five are spent.

Each selected account gets a session before the gateway assigns a second
one. Further sessions favor accounts with more room per recent session.
Repeat turns and subagents stay on their session's account while it can serve the model.
Fable, explicit pins and forced subagent routes keep their own rules.
**Force rebalance** previews new assignments for open Claude Code sessions
and sessions active in the last hour. Choose **Rebalance once** to apply
them on the next turn. A move can rebuild the prompt cache. Running replies
finish normally. Changing the counts alone leaves existing pins intact.
Turning split mode off clears the assignments. Each session can have up to
40 requests active across all of its subagents. Each subscription can serve
80 concurrent requests across sessions. The gateway shows active and
queued requests across sessions on the page.

Ready accounts appear first, followed by unavailable accounts and then
signed-out accounts. Renewal sorting works within these groups. Choose
**Mark canceled** to stop using an account and hide it under **Canceled
subscriptions**. **Restore and enable** returns it with its priority and
settings intact. Both actions are local and leave provider billing unchanged.

Track Claude subscription renewal and end dates in a private `renewals.json`
file beside the Claude pool store (never overwritten by pool updates and never
included in job results, logs, feeds or cross-frame messages):

```sh
peeragent claude-pool renewal set slot-a 2027-01-31 --renews --monthly
peeragent claude-pool renewal set slot-b 2027-02-15 --ends
peeragent claude-pool renewal list [--json]
peeragent claude-pool renewal remove slot-a
```

Each Claude card on the accounts page shows its next event and local
calendar-day countdown apart from quota (for example, `Renews Jan 31 · 47 days`),
highlights dates due within a week, and offers a **Soonest renewal first**
toggle. Past monthly or annual renewals project forward from the original anchor
day (clamping short months without losing the day) and are marked **Estimated**
until updated; past `ends` entries and `unknown` cadences show **Check billing**.
A missing or invalid `renewals.json` leaves the pool page, quota and routing
working, and the page reports what is wrong with the file.

### Several Codex accounts

Codex jobs can rotate across several OpenAI accounts using the same pool
machinery. Your existing single Codex sign-in (`~/.codex` or `$CODEX_HOME`) is
automatically adopted as `default` (priority `0`) on first use without copying
or moving its files. Add another account in one command:

```sh
peeragent codex-pool add NAME            # creates CODEX_HOME for NAME and starts `codex login`
peeragent codex-pool add NAME --device-auth  # one-time code sign-in, for a browser on another machine
peeragent codex-pool status              # per account: ready/spent/waiting/needs sign-in,
                                         # 5-hour & weekly usage with reset times, and reset offers
peeragent codex-pool refresh [NAME]      # read one account or all accounts immediately
peeragent codex-pool plan                # read-only staggered weekly slots and holds
```

peeragent never reads, prints, or stores Codex tokens beyond what `codex login`
writes into each account's own `CODEX_HOME`. Usage for each account's 5-hour
and weekly windows (with reset times, plan type, credit balance, and any
OpenAI-granted usage reset credits on offer) is read through `codex app-server`
and shown in `peeragent codex-pool status` as well as on the local accounts
page (`http://127.0.0.1:4319/`) beside the Antigravity accounts. When OpenAI
grants an account a usage reset credit, a **Claim reset** button appears beside
that account on the pool page. Review the credit count and expiration,
then choose **Confirm reset** to spend one credit.

The accounts page and pool status show the spend order for new automatic
work, with the reason for each position. Antigravity lists its independent
quota groups separately. Its limit controls apply across both groups on an
account. Claude keeps one row per account. Select a model family to see
its order. Pinned jobs and resumed sessions can follow a different route.

**Plan reset** lets you check or uncheck individual credits. These choices
survive restarts. For placement, the earlier of an account’s weekly reset and
its first planned credit expiration counts as its reset time. The pool uses
the earliest expiring checked credit when the account reaches its limit,
even when another account has room. It reads usage again and orders accounts
using their new reset times. The page and pool status explain when a planned
credit puts an account first and record automatic claims.

For a credit with a known expiry, check **Use before expiry** and choose
**Confirm reset**. This also marks it for use at the account’s limit. If
the credit remains unused, peeragent claims it 15 minutes before
expiry, or immediately if already inside that margin. You can choose a
custom local time instead. Keep either `claude-pool serve` (the Claude
gateway) or `agy-pool serve` (the combined pool page) running. One service
handles scheduled resets even with the browser closed or the account disabled.
It checks for edits every two seconds and wakes at each deadline. If it
stops, the other running service takes over. Clear **Use before expiry** to keep only the limit
trigger. Clear **Use at the account’s limit** to cancel both.

Peeragent retries failed scheduled claims every 30 seconds, more
often near expiry. On startup it catches up on overdue, unexpired credits.
Activity and `codex-pool status` record late claims, failures and missed
expiries. A credit cannot be redeemed after its expiry.

**Refresh** reads usage immediately. While the page is visible it checks
spent accounts and accounts with reset offers every few seconds. Codex can
renew its own sign-in without a prompt. A failed read shows when it failed
in place of the previous usage.

On the page, **Add Codex account** and **Sign in again** start Codex's browser
sign-in: the dialog shows a link to OpenAI's sign-in page, which hands the
sign-in back to Codex on this machine (`http://localhost:1455`), and the dialog
then says whether it finished. That port takes one browser sign-in at a time.
For a browser on another machine (a page reached through an SSH tunnel),
choose **Use a device code**: the dialog shows OpenAI's device page as a link
and the one-time code as plain text with a Copy button. In a terminal,
`codex-pool add` and `login` show Codex's own output as it is; written anywhere
else (a pipe, a log, an agent's shell) it is plain text, without terminal color
codes, as is every piece of Codex output peeragent shows.

Codex treats weekly start slots as preferences. An unused account starts
early if no started account can take the job. The account whose
weekly limit resets soonest goes first while both windows have room, then by priority,
and a Codex job that meets one account's usage limit or sign-in error
continues on the next enabled account automatically under the same job id.
`metadata.account` names the account by its pool name only, and `--account NAME`
pins a Codex job to one account. `peeragent codex-pool login NAME` signs an
account in again, `test NAME` checks sign-in and refreshes usage, and `enable`,
`disable`, `priority NAME N`, and `remove NAME --yes` (which leaves an adopted
`~/.codex` folder untouched) manage the pool. The pool lives in
`~/.config/peeragent/codex-pool/` (`PEERAGENT_CODEX_POOL_DIR` overrides it).

Codex also supports profiles:

```sh
bin/peeragent --agent codex --model luna --profile peeragent "Use this Codex profile."
```

Quick Z.AI GLM 5.2 configuration checks:

```sh
pi --list-models zai | grep -w 'glm-5.2'
pi --provider zai --model glm-5.2 --thinking high --no-session --no-tools -p 'Reply with OK.'
bin/peeragent --agent zai --text 'Reply with OK and do not edit files.'
```

If the Pi smoke test fails, configure Pi with `ZAI_API_KEY` or `/login` for the
ZAI provider, then retry. Peeragent's Z.AI target always uses `glm-5.2`; it does
not expose the other Z.AI models Pi may know about.

New and resumed jobs run with full access by default. Use trusted tasks and
repositories. Pass `--sandbox` to request the following target modes in the current checkout.

```text
codex exec --json --cd <repo> --sandbox workspace-write ...
agy acp --log-file <job>/agy-acp-<n>.log --sandbox \
  --dangerously-skip-permissions --add-dir <repo>
claude --print --output-format json --permission-mode auto --add-dir <repo> ...
pi --provider zai --model glm-5.2 --thinking <effort> --no-session -p ...
```

Gemini needs `--dangerously-skip-permissions` so it can run
shell commands and tests without an unavailable interactive prompt; its prompt,
mode, model and effort travel over the ACP session on stdin, never as arguments. Peeragent combines that auto-approval with Antigravity's terminal
sandbox and `accept-edits` mode. The sandbox contains spawned terminal
processes, but it does not confine Antigravity's direct file tools;
`--dangerously-skip-permissions` can approve writes outside the workspace. Treat
a Gemini delegation as a trusted local agent even without peeragent's
`--full-access`; that flag additionally removes terminal isolation. Pi exposes
no separate peeragent sandbox flag, so its delegation requires the same trusted
repository and machine context.

A parked job keeps an explicit sandbox when it wakes automatically. For a
manual resume, request `--sandbox` again to keep isolation.

```sh
bin/peeragent --agent claude --model opus --full-access "Run the trusted local migration."
```

`--worktree` is reserved for future isolated worktree execution. Today it
returns a clear JSON failure instead of silently changing how work is done.

Options are strict: unknown options such as `--list` and `--background`, and
missing or empty option values, exit with usage code `2` before starting work.
The source-checkout shim preserves those exit codes too.
Task text that looks like a mistyped control command, such as `outbox <job-id>`,
or a job id alone, exits `2` before launching an agent. The error lists real
commands. Use `--` or `--prompt-file` for intentional ambiguous task text.
`--text` only selects the output format and takes no value.

Use `--` to pass task text that starts with a dash or looks like a command:

```sh
bin/peeragent --agent codex --model luna -- --review-this-task
bin/peeragent --agent codex --model luna -- "review 20261027T161759Z-654b65f7"
```

## Machine configuration (`config.json`)

An optional machine-level file at `<user config dir>/peeragent/config.json`
(`~/.config/peeragent/config.json` on Linux; `PEERAGENT_CONFIG` overrides the
path, or `PEERAGENT_CONFIG=off` disables it) is off when absent so other users
are untouched:

```json
{
  "path_prepend": ["/path/to/shims"]
}
```

When `path_prepend` lists one or more absolute directories, peeragent prepends
them to `PATH` (and exports `PEERAGENT_PATH_PREPEND`) for every launched target
process (Codex, Claude, Gemini and Z.AI, including resumes and retries). For
Codex it passes `-c allow_login_shell=false`, and for Claude on Unix it sets
`CLAUDE_ENV_FILE`, so login-shell profile scripts cannot reorder tool
directories back ahead of the configured shims.

## Job messages

The launcher can reply to a running job — or queue a message on a finished job
with a recorded session for its next `--resume` — and any agent (a peer job or
a standalone Codex, Antigravity or Pi session) can message any live registered
Claude Code orchestrator by name without receiving terminal-control addresses:

```sh
peeragent sessions                           # list live registered Claude orchestrators (no tokens)
peeragent sessions --json                    # JSON Lines, one session per line
peeragent tell <job-id> [--cwd DIR] '<text>'  # launcher → job mailbox
peeragent tell <job-id> --prompt-file reply.md # read a longer reply from a file
peeragent tell --as <name> '<text>'          # orchestrator → standalone agent mailbox
peeragent inbox                              # job → print unread replies and mark read
peeragent inbox --as <name>                  # standalone agent → print unread replies and mark read
peeragent messages <job-id> [--cwd DIR]      # print both directions, oldest first
peeragent messages --as <name> [--json]      # print standalone agent history without marking read
peeragent messages <job-id> --json           # JSON Lines, one message per line
peeragent say "<text>"                       # job → native launcher inbox, or queued for review
peeragent say --to <session> "<text>"        # job → named live Claude orchestrator inbox
peeragent say --to <session> --as <name> "<text>" # standalone agent → named Claude orchestrator
peeragent say --prompt-file question.md      # file input also works for say (and say --to)
```

Whenever peeragent runs inside a Claude Code session (any user command: launch,
wait, tell, list, sessions, etc.), it records that session's name, socket, token
and session id in a private per-user registry under the state folder
(`sessions/`, directory mode `0700`, files mode `0600`, matching `launcher.json`).
The name comes from Claude Code's session metadata (`$CLAUDE_CONFIG_DIR/sessions/*.json`,
default `~/.claude/sessions/*.json`, never reading `.key` files), then
`CLAUDE_CODE_SESSION_NAME`/`CLAUDE_SESSION_NAME`, falling back to
`CLAUDE_CODE_SESSION_ID`. Entries whose sockets no longer accept a connection
are dropped when read. `peeragent sessions` lists each live orchestrator's name,
session id and last-seen time and never prints tokens.

Outbound messages always begin with a sender header:

```text
⟦peer · <agent> job <job-id> · <worktree basename>@<branch> · reply: peeragent tell <job-id> "…"⟧ <text>
⟦agent · <name> · reply: peeragent tell --as <name> "…"⟧ <text>
```

A peer job keeps its own job header and job inbox even when using `say --to`;
an agent outside peeragent passes `--as <name>` (letters, digits, `.`, `_`, `-`)
so the orchestrator can reply with `peeragent tell --as <name> "…"` into a
private per-name mailbox read with `peeragent inbox --as <name>`.

Body header brackets are replaced. Limits are 2,000 characters and three messages
per five minutes per sender (per job or per `--as` name). `say` help shows the
2,000-character cap; a rate-limit
refusal gives the exact UTC time when the next send is allowed. `messages`
includes timestamps, direction, sender, text and outbound delivery status, and
does not acknowledge or consume inbox replies. Message history stays in local
job files, per-name agent mailboxes and terminal result archives; compact indexed metadata has no history.
Without a safe native launcher inbox (or when a `--to` target is gone or
unreachable),
`say` retains the question as `queued` in the job's `--result` conversation (or
the named agent's outbox) and
prints an explicit queued receipt. It never writes to terminal input. Claude
Code launchers and registered sessions use their recorded local socket; nested jobs use the parent job's
mailbox. Herdr-only and unsupported launchers queue. Transport failures also queue, without automatic retries.
Native submission does not acknowledge acceptance or reading.

Single-quote reply text or use `--prompt-file`: backticks inside double quotes
execute in the shell before `tell` can read the message.

Both `tell` and `say` accept `--prompt-file <path>` alone or with positional text.
As with launch, positional text comes first, followed by trimmed file content,
separated by a blank line. Paths are relative to the calling process.

`tell` confirms persisted delivery, for example:
`delivered to job <id> (<agent>, <status>); unread 3, oldest 2h14m; the job reads its inbox between long steps`.
On a finished job with a recorded session, `tell` queues the message as unread and prints `queued for the session's next resume (<session>) on job <id> (<agent>, <status>); ...`; a finished job with no session is refused.
Delivery does not mean the job has read the reply. The count and oldest unread
age come from the delivery lock; the job may read the reply immediately afterward.
Status and job listings expose `oldest_unread_at` and `oldest_unread_age` alongside
`inbox_unread` (in metadata for single-job results). Text includes the age and
context when replies remain unread. Ages use whole seconds below a minute,
then whole minutes; future timestamps display `0s`. Missing timestamps display
`unknown`; an empty inbox has no oldest-unread fields. Entries reserved for a
running prompt are excluded until their reservation is released.

New jobs record `messaging_enabled` in `job.json`, and launch JSON reports that same saved state.
`tell` to a job without messaging prints `queued for the next --resume (N pending)`
when its agent session is known. Replies stay in the job folder and are appended after the next
resume prompt, clearly labelled as messages from the orchestrator. If no session is known,
`tell` exits non-zero and says the message was not queued; retry after the session is recorded.

For older jobs without that field, a saved messaging preamble or an outbound `say` entry proves messaging
support. Controls report `messaging_enabled: true` and `messaging_source` as
`inferred from prompt` or `inferred from outbox`, and show that source in text
and delivery confirmations. Explicit recorded flags remain authoritative.
Only jobs with neither evidence source get the pre-messaging warning; replies
are queued for `--resume` when a session is known. `--no-preamble` jobs get
a specific missing-preamble warning. Saving a legacy job's lifecycle preserves
an absent marker so later controls can still infer support from evidence.

Prompts instruct every target to check `peeragent inbox` after long steps and
before handback:

Use `peeragent say` only to ask a question you can't settle yourself, never for status or progress updates.
Your final handback carries the final status, so don't repeat it in a message.
After asking a question, watch your inbox for the answer: run `peeragent inbox` every few minutes, between steps,
until it arrives, and keep doing independent work meanwhile.

`--no-preamble` sends task text only. Each command inside a job announces unread
replies on stderr. Resumes append unread messages after the new
prompt and reserve them, hiding them from the running target's inbox and unread
count. Target output and an accepted turn mark them read; startup failure,
capacity/login refusal or interruption releases them. A dead worker's unresolved reservation recovers
on the next mailbox read. Later replies remain independently readable. Status shows `inbox_unread`,
`outbox_sent`, and `last_message_at`; results include the ordered `conversation`
after the agent message. See [messaging details](docs/MESSAGING.md).

## Job memory limits

On Linux, each agent attempt and its descendants run in a systemd user
scope. The worker stays outside to record the result. The default settings
in `internal/executil/memory.go` leave room for the agent, its tools and a
heavy client on a 30 GiB workstation. `MemoryHigh=6G` throttles direct builds,
`MemoryMax=8G` caps RAM and `MemorySwapMax=1G` bounds swap use. A scope
out-of-memory kill stops the whole attempt and records `memory_limit` in
the result. Route builds through heavy so its daemon can schedule them
separately under its own slice or on a compute host.

Check `metadata.memory_guard` for the limits or the fallback. Windows and
other systems without a usable systemd user scope run without these limits.
Limits apply per attempt. Concurrent jobs can still compete for host memory.

## Heavy integration

Delegated workers inherit `HEAVY_PARENT_SESSIONS`: the existing colon-separated
lineage plus the launcher's owner from `heavy whoami` when the client lists that
command, else the first of `HEAVY_SESSION`, `CODEX_THREAD_ID`,
`CLAUDE_CODE_SESSION_ID` and `CLAUDE_SESSION_ID`, the heavy client's own order.
The target keeps its own session variables. This lets heavyd authorize ancestor
sessions to manage delegated heavy work.

At handback, peeragent records queued or running heavy work in `pending_heavy_steps`
(`job`, `state`, `command`) and warns in text output. Ownership matches process ancestry
or the target's agent session, never just the directory. Linux also recognizes orphaned
clients that remain in the worker's process session. It reads `heavy ls --json`, falling
back to `$HEAVYD_DASHBOARD` (default `http://127.0.0.1:8473/api/overview`). Missing tools,
unsupported subcommands, or unavailable dashboards silently skip this optional check.
The warning records the handback snapshot; it does not wait for or cancel heavy steps.

Result and wait summaries contain the final handback, trimmed to 600 characters with
an ellipsis when needed. Details and text output keep the complete message.

## Async Jobs

For longer work, start a background job. For Codex, add opt-in
`--retry-capacity N` beside `--async` to resume after capacity stops (default
backoff `10m`; retries are disabled unless requested):

```sh
bin/peeragent --agent gemini --model neon --async "Refactor the result formatter and run tests."
```

Follow it to its hand-off, preferably through the host harness's native
background monitor:

```sh
bin/peeragent wait <job-id>
```

A peer that waits on a long heavy job runs `peeragent park <handle>...`
(`heavy:JOB_ID` as heavy's receipt prints it, a job number or an exit file) and
ends its turn;
`wait` resumes its session once at the first required failure (or when all
required handles end; `--all` waits through failures, `--first` wakes on the
first end), with their results and the command to re-park on any still-open
handles, and follows the new job, until a turn hands back. A turn that names its report with
`peeragent finish --report <file>` hands it back in `turn_end.report`, of the
kind the launch declared with `--returns`. `wait` exits `0` finished, `1`
unfinished (no declared report, or its heavy jobs still run), failed, canceled or limited, and `4` when a resume could not start (a removed
folder: `--fresh-in <dir>` continues the turn as a new conversation there).
A running turn with no event for an hour is told to the job's launcher once, with
the command it sits in and that command's age (on Linux); nothing is stopped.
Any number of followers resume a turn once. `peeragent job <job-id>` reads one
job's record and `peeragent list --session S | --checkout DIR | --parked` a
scope of them.

`--wait <job-id>` waits for one turn's end without resuming it, and
`--wait-any` for whichever of several turns ends first:

```sh
bin/peeragent --wait-any <job-id> <other-job-id>
```

All ids are checked before waiting; an unknown id exits `2`. Already finished
jobs return immediately. If several are terminal when checked, argument order
breaks the tie. Like `--wait`, terminal results exit `0` even for failed or
cancelled targets; inspect `status` and `metadata.exit_code` for their outcomes.

Both exit `6` when the job ended with its worktree removed and no final result
was kept (an older build's job, or a worker killed after the removal); the
summary opens `ended: its worktree was removed; its result was not kept`, and
`--result` exits `6` too. A job that finishes after its worktree is removed
keeps its result, so waiting on it returns its final message as usual, and a
job whose worktree is gone but whose worker is alive is still waited on.

Both exit `5` when the job ended with messages sent to it that it never read.
The result's summary then opens with an `UNREAD:` line, and its top-level
`inbox_unread` and `oldest_unread_age` say how many and how old. Resume such a
job with one command:

```sh
bin/peeragent --resume-unread <job-id>
```

It resumes the job's session as an async job (same agent, folder and access;
extra launch flags pass through) whose prompt is the unread messages.

Check status without waiting:

```sh
bin/peeragent --status <job-id>
```

`peeragent --jobs [--cwd DIR] [--all] [--json | --text]` lists every job in
that directory, including finished jobs and unindexed local jobs, newest first.
At a repository's main checkout that includes the kept jobs of its removed worktrees.
`--all` also includes retained metadata from removed worktrees, marked as
`indexed_only` with an explicit warning; one last known running whose worker is
gone or unknown lists as `interrupted`: its worktree was removed and its result
was not kept. A job whose record
cannot be read is one row saying what could not be read (`read_error`), and the
rest still list. It does not search arbitrary directories. JSON output is one object
per line, using the multi-job status fields: job id, agent, model, status,
`started_at` (creation time), `last_message_at` when available, and
`agent_session`. An empty JSON list produces no lines; `--text` prints a table.
`peeragent --version` prints the running binary's version. Status JSON carries
that version in `metadata.version` for one job and `version` in each multi-job
or listing row, even when the job was started by an older binary.

For several jobs, `--status <job-id> <other-job-id>` prints one compact JSON
record per line. Add `--text` for a table of status, model, effort, session,
start time, capacity backoff, current worktree HEAD when git is available,
and the last agent event time and a short single-line message preview.
Single-id status keeps its result format and adds `metadata.last_event_at`
and `metadata.last_message` when progress is available. `started_at` is the job's
launch time. HEAD is read once per worktree without inspecting changed files.

Both multi-job controls accept `<job-id>@<directory>` for unindexed jobs,
including paths with spaces when quoted. Each per-job directory wins over
`--cwd`; other ids use explicit `--cwd`, then the index, then the current
directory. For example:

```sh
bin/peeragent --wait-any <indexed-job-id> '<old-job-id>@/path with spaces/repo'
```

Fetch the current or final result:

```sh
bin/peeragent --result <job-id>
```

Codex session ids and the latest completed agent message are saved while the
job runs, so `--status` exposes `metadata.agent_session` before cancellation.
`--result` includes the message without truncation or points to
`metadata.message_path` (`message.txt`), including after failure or cancellation
and across capacity retries. `agent.log` fills live with timestamped Codex event
names and message previews; status reads only its last 8 KiB. Full reports stay
in `message.txt`, and raw attempt logs remain available through
`metadata.log_path` when written.

A Codex terminal event (`turn.completed`, `turn.failed`, `task_complete`, or a
message marked with a final phase) starts a five-second completion grace period.
During that period, status says “final message received, process still alive”.
If Codex stays alive, peeragent ends its own child and owned process group
(Windows Job Object on Windows), preserving the terminal event's outcome.
A `turn.completed` event is provisional: new turn, item, agent or tool activity
cancels its timer, and later completion starts fresh grace. Ordinary completed
messages without a final phase can be progress updates and do not start this
timer. Launcher exit alone does not limit how long worker output can drain.
An unterminated JSONL line is processed when stdout reaches EOF.

Cancel the job:

```sh
bin/peeragent --cancel <job-id>
```

This ends the job's worker, its agent and whatever the agent started, and
touches no other job. On Windows, a worker started by an older peeragent cannot
be stopped this way: the command fails and names the one that ends that worker.

Every job lives under `<state>/records/<checkout-hash>/.peeragent/jobs/<id>/`.
The state root defaults to the user cache's `peeragent` directory. Set
`PEERAGENT_STATE_DIR` to an absolute path outside checkout cleanup. The hash
uses the checkout root, or the target directory itself outside Git, so removing
a worktree or a scratch folder never takes a job's record, report or inbox.
Workspace-write Codex gets write access to its own job directory. Existing
Git-admin and checkout-local jobs keep their original files and locks. A state
folder that cannot hold records leaves a job outside Git in the directory's own
`.peeragent/jobs/`.

After worktree removal, use `--status ID`, `--jobs` from the repository, or
`--jobs --all` from anywhere. Each Git launch removes terminal record folders
older than 14 days across the store. Set `PEERAGENT_JOB_RETENTION` to a positive
Go duration such as `168h` to change that age. Repository cleanup should leave
the state directory alone and wait for any checkout-local jobs to finish.

Job controls find newly launched jobs by
id from any directory. `--resume <agent-session>` uses the directory recorded
when that session was last observed. An explicit `--cwd <path>` always
wins when it contains the job. If that folder has no such job and the index
knows its location, job reads use the indexed folder and report both paths in
`metadata.lookup_warning`. An unindexed miss returns `status: "not_found"`, exit
`4`, and names the folder searched. Older jobs and sessions without an index entry still need their original
directory or `--cwd`.

The lookup index lives at `<user-cache>/peeragent/index/` (Go's `os.UserCacheDir`:
`$XDG_CACHE_HOME` or `~/.cache` on Linux, `~/Library/Caches` on macOS, and
`%LocalAppData%` on Windows). `PEERAGENT_STATE_DIR` overrides the `peeragent`
state root. Its job entries retain compact metadata; session entries contain working
directories, keyed by agent and session id; short launch-lock files contain their holder process identity. Directories use mode `0700` and files `0600` on Unix. Clearing
only the index preserves job folders, but requires `--cwd` for lookup again. An index write
failure is reported in `metadata.index_warning`; the job still runs and can be
controlled with `--cwd`.

A terminal result is also copied to `index/results/` so `--result`, `--wait`,
`--status`, and `--cancel` can return it by id after its worktree is removed.
These snapshots contain only result JSON; prompt files and raw log files are
not copied. Snapshots expire after 14 days, and archiving a new result removes
expired snapshots. Repository job folders keep their existing lifetime.
Snapshots are a fallback for missing repository state; corrupt or unreadable
local state still reports its error. Clearing the index also clears these copies.
Jobs with neither retained metadata nor a full result snapshot need their
repository-local files.

Job metadata survives worktree removal in the per-user index for 14 days, up to
10,000 entries, with summaries capped at 600 Unicode characters. `--jobs --all`
keeps those jobs discoverable, including their session, model, effort and finish
time. When no full result archive remains, `--status` and `--result` return the
indexed summary and mark `metadata.indexed_only: true`. Resume with
`--resume <agent-session> --cwd <existing-replacement-worktree>` to keep the
saved model, effort and access mode without recreating the removed directory or its old mailbox.
Full result archives retain their separate 14-day lifetime and take precedence;
older archives are promoted into compact metadata during listing or resumption.

Each new job records its worker PID, process start time, and boot id when the
platform supplies one. Status, result, wait, wait-any and resume recognize a
worker from an earlier boot, a gone process, or a reused PID as terminal
`interrupted`, preserving the session and last message for resumption. A live
worker remains running; an unavailable identity probe alone does not prove death.
The same worker identity is retained in compact indexed metadata. Short job and
session locks use kernel locks that release on process exit, and recover owner
files left by a provably dead process.

Cancellation verifies the recorded worker identity before signalling. Legacy
records without a process start time can still be marked cancelled, but their
unverified PID is not signalled. A process can exit between identity verification
and signalling; kernel process handles are not retained across CLI invocations.

Resuming a session with a live running job is refused before launch with exit
`2`, saying where that job runs. This prevents two agents from
interleaving edits and session history. Terminal jobs and jobs whose recorded
process is gone do not block resumption. Use `--allow-concurrent-session` to
permit intentional overlap or bypass a stale launch lock. The check covers the
current directory and worktrees known to the per-user index; after clearing the
index, keep `--cwd` pointed at the worktree holding the running job.

Codex's explicit “Selected model is at capacity” stop, including during remote
context compaction, returns the terminal status `capacity_exhausted`, with `metadata.agent_session` when available.
An exhausted connection or transport failure before any model turn completes also
uses `capacity_exhausted` and the same retry budget and backoff.
Results, wait summaries and text output say `stopped: capacity_exhausted`, include
`--resume <session>` when known, and suggest `--retry-capacity N` for automatic recovery.
Scripts should read the JSON `status` field and match `capacity_exhausted`, rather than
matching human-readable summaries or the agent's own log text. Agent logs are preserved verbatim.
Blocking calls exit `1`. By default no retry occurs. To opt into up to twelve
additional attempts with a ten-minute delay:

```sh
bin/peeragent --async --agent codex --model luna --retry-capacity 12 "Implement the requested change."
```

Codex's “You've hit your usage limit” stop returns `usage_limited`. Its summary
and `failure_reason` preserve the provider's exact message, including a retry time
when present, and explain that `--retry-capacity` does not retry usage limits;
they clear at the reset or on an account switch. This includes a limit reached
after a capacity retry. A bare `turn.failed` marker retains the preceding error's
message and classification. Failed results expose the last error event's message
as `failure_reason`; the reason is retained in status, listings and indexed results.

Codex `max_output_tokens` stops return the terminal status `output_limit`,
with the captured `agent_session` and a resume command in the summary. Under
`--async --agent codex --retry-capacity N`, an output-limit stop consumes one
of the same N additional attempts as capacity recovery. It resumes the same
session immediately with a short continuation asking for a concise handback;
`--capacity-backoff` applies only to capacity stops. Each job gets at most one
automatic output-limit continuation, even if budget remains. Without a session,
with N=0, after that continuation, or after the shared budget is spent, the stop
is terminal. `metadata.capacity_retries` retains its existing name and counts
all additional attempts, including output-limit and login continuations. Other
failures are never retried.

A revoked or invalidated Codex login returns `auth_required`, preserving
`metadata.agent_session` and a resume hint. With the shared async retry budget,
peeragent resumes once immediately using the current login; it does not change
credentials. If that attempt still needs authentication, sign in and resume
manually. This continuation shares the N-attempt budget and is counted in
`metadata.capacity_retries`.

Codex's “failed to record rollout items: thread ... not found” diagnostic returns
`interrupted` only when no structured terminal outcome exists. The session is
preserved for manual resumption; interruptions are not retried automatically.
An explicit structured outcome always wins over stderr history. A Codex
cybersecurity policy refusal remains `failed`, with `failure: "policy_refusal"`
and a summary naming OpenAI's safety filter, including status and job listings.
`metadata.stop_reason: "provider_safety_filter"` identifies the stop, and
`metadata.stop_message` carries the exact provider diagnostic. The summary warns
that resuming the same history is likely to fail again; start a fresh session
for unrelated steps. Such refusals are never retried automatically.

`--capacity-backoff <duration>` changes the delay, for example `--capacity-backoff
5m`. Retry options require `--async --agent codex`, including when using
`--resume`; add `--async` to a resumed call to enable them. Each retry resumes
the same
session with a continuation prompt and preserves execution settings and the
job id; it never starts a replacement conversation. Without a session id, or
after the retry budget is spent, the capacity result is terminal. Jobs remain
`running` during the delay. `metadata.capacity_retries` records retries made.
Other failures are never retried. Each attempt keeps a raw log (`target.log`,
then `target-retry-N.log`); noisy Codex “Orphan custom tool call” lines are
omitted only from the visible stderr summary, remaining in the raw log.

Single-job JSON output mirrors `metadata.job_id` as top-level `job_id` for launch,
status and results. The repository directory remains `metadata.cwd`. `--wait`
writes exactly one JSON document to stdout, its terminal result; diagnostics and
unread-message notices use stderr. Multi-job status and job listings use JSONL.
An async launch with `--text` starts with `job <id>` on its own line. `--text`
selects the output format; put prompts after `--` or use `--prompt-file`.

## Repository Shape

This repo is shaped as a Claude Code marketplace, a Codex marketplace, and a
Pi package. The root is the development source; `plugin/` is the committed
install package that marketplaces point at.

```text
package.json                            # Pi package manifest, loads ./plugin/skills
.claude-plugin/marketplace.json        # Claude marketplace entry, source ./plugin
.agents/plugins/marketplace.json       # Codex marketplace entry, source ./plugin
plugin/.claude-plugin/plugin.json      # Claude plugin manifest
plugin/.codex-plugin/plugin.json       # Codex plugin manifest
plugin/plugin.json                     # Antigravity plugin manifest
plugin/skills/peer/SKILL.md
plugin/bin/peeragent
```

The root also keeps the same manifests, skill, and shim for local development.
Run `scripts/package-plugin.sh` after changing plugin metadata, the skill, or
the shim so `plugin/` stays in sync.

## Releasing

Marketplace installs use the committed `plugin/bin/<goos>-<goarch>/peeragent`
binaries directly. Release artifacts are those same four platform binaries
published as downloadable archives for manual install.

Build release archives locally:

```sh
make release VERSION=0.43.14
```

That writes:

```text
dist/release/peeragent_0.43.14_linux_amd64.tar.gz
dist/release/peeragent_0.43.14_linux_arm64.tar.gz
dist/release/peeragent_0.43.14_darwin_amd64.tar.gz
dist/release/peeragent_0.43.14_darwin_arm64.tar.gz
dist/release/checksums.txt
```

Publish a GitHub release from a machine with `gh` authenticated:

```sh
make publish-release VERSION=0.43.14
```

The GitHub Actions workflow in `.github/workflows/release.yml` also publishes
these assets whenever a `v*` tag is pushed, or when run manually with a version.

## Development

The supported minimum Go version for source builds and development is Go 1.25.

Run the test suite:

```sh
make test
```

Run the full validation script:

```sh
scripts/validate.sh
```

The validation script runs tests, builds the binary, builds release archives,
checks plugin and marketplace metadata, verifies README examples, and runs a
small shim smoke test.

## Troubleshooting

If delegation fails immediately, confirm the target CLI is installed and signed
in:

```sh
codex --version
agy --version
claude --version
pi --version
```

If peeragent reports it has no prebuilt binary for this platform (exit code 3),
note that the prebuilt platforms are linux/darwin on amd64/arm64. On those,
reinstall the plugin or download the matching archive from
https://github.com/nklisch/peeragent/releases. On any other platform, install
from source (requires Go 1.25 or newer): `go install github.com/nklisch/peeragent/cmd/peeragent@latest`
then set `PEERAGENT_BIN` to the installed binary. For source checkouts,
`make build` also produces a local `dist/peeragent` binary.

Job ids from indexed launches work from any directory. If lookup fails, check
whether the per-user index was cleared; use `--cwd` for an unindexed job whose
repository state remains. Removed worktrees require retained metadata or a result archive; a job with
neither still needs its original files. Metadata is retained for 14 days, up
to 10,000 entries. Use `--jobs --all` to recover a retained session ID.

### Gemini permissions and autonomy

Peeragent runs Gemini with `--dangerously-skip-permissions` because a job has
nobody to answer tool approvals. Without auto-approval, ordinary test
and build commands are soft-denied and autonomous coding is not viable. The
optional sandbox mode passes `--sandbox`, which contains terminal processes. Direct file
tools are not contained by that terminal sandbox and can write outside the
workspace when permissions are skipped, so use Gemini only with repositories
and task prompts you trust. `--full-access` removes the remaining terminal
sandbox.

Peeragent's `agy` integration needs Antigravity CLI 1.5.15 or newer, the first
whose ACP server keeps a prompt open until the turn's background work ends;
older versions stop the job with an upgrade message.

### Gemini auth times out every call

Antigravity (`agy`) stores its OAuth token in the system keyring (Keychain on
macOS, Credential Manager on Windows, libsecret on Linux). On headless Linux
without a desktop session, no Secret Service is running by default, so `agy`
falls through to a one-time browser flow that times out in non-interactive
mode and never persists a token. Symptoms: the wrapper returns immediately
with output containing `Authentication required` and `authentication timed
out` even after a successful interactive login.

Fix on Linux:

1. Install and start a libsecret provider:

   ```sh
   sudo dnf install gnome-keyring         # or: sudo apt install gnome-keyring
   eval "$(gnome-keyring-daemon --start --components=secrets,ssh)"
   ```

2. Use an empty-password default keyring so it auto-unlocks without prompts
   (Seahorse: delete the default keyring and create a new one with no
   password, then mark it default).

3. Run `agy` once interactively, complete the browser login, type a prompt
   to confirm, and exit cleanly. The token lands in libsecret under
   `service=gemini` and persists across runs.

4. Keep the daemon alive across logins by adding to your shell rc:

   ```bash
   if ! pgrep -f 'gnome-keyring-daemon.*--components=secrets' >/dev/null 2>&1; then
     eval "$(gnome-keyring-daemon --start --components=secrets,ssh 2>/dev/null)"
   fi
   ```

If the keyring is impractical (CI or locked-down hosts), Antigravity CLI 1.1.13
and newer can use `GEMINI_API_KEY` directly. Set `modelProvider` to `"gemini"`
in `~/.gemini/antigravity-cli/settings.json`, export `GEMINI_API_KEY`, and
optionally set `GOOGLE_GEMINI_BASE_URL` for a custom endpoint. This uses the
Gemini API route rather than an Antigravity subscription session.
