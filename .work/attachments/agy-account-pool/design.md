# Gemini jobs rotate across several Antigravity accounts: the design

This design rests on code that runs: peeragent at `beadbd3` and `agy` 1.5.21 as probed offline on
this machine. Where a line says *to confirm signed in*, it rests on T3 Code's captured behaviour
(its `AntigravityTurnOutcome.ts` and adapter fixtures) until a signed-in run confirms it; the
section "What the spike confirmed, and what is left" lists those and the one command that settles
them. The starting design this replaces was a draft; its corrections are listed below with their
evidence.

## The target

- Each Google account is signed in once into its own folder under peeragent's account pool, from
  the terminal (`peeragent agy-pool add NAME`) or from a local page (Add account).
- Every `peeragent --agent gemini` job (Neon, Carbon, Opus through Antigravity) picks an account by
  itself: every job of a quota group goes to that group's one active account, parallel jobs
  included, until that account's quota for the group is spent; only then does the group move to the
  next account. Staying on one account keeps the provider's prompt cache warm.
- A job that meets an account's quota continues on the next account with room, without the
  orchestrator or the designer doing anything. Only when every enabled account is spent for that
  model does the job stop `usage_limited`, with the time the first account comes back.
- Gemini and Opus quotas are separate on Antigravity; an account spent on one still serves the
  other. Holds are kept per quota group.
- `peeragent agy-pool status` shows, per account and model, ready / spent until a time / cooling /
  needs sign-in, and the jobs running on it. `peeragent agy-pool serve` shows the same as a page
  with sign-in, enable, priority and test buttons, and feeds T3 Code's Usage → Limits view through
  T3's user-hosted quota source, with no change to T3.
- A desktop notification says when a model's every account is spent and when an account needs
  signing in again.
- No call is made to Google's APIs by peeragent, nor to agy's internal endpoints. What the pool
  knows about quota it learns from its own jobs' stops and from agy itself, through agy's supported
  interface: the `/usage` command in an ACP session of an agy the pool started answers with each
  quota group's weekly and 5-hour limits ("Reading quota from agy", below).

## Where each part lives

All of it lives in peeragent. T3 Code is an optional viewer through its existing HTTP quota source
(one settings entry, no code). claude-unlimited is the reference for the rules and the page.

| Part | Home |
|---|---|
| ACP client and the Gemini runner | `internal/gemini` (replaces the print runner) |
| Pool: accounts, state file, the choosing formula, turn classification | `internal/agypool` (pure core: no I/O, clock passed in) plus a thin store beside it |
| Failover across accounts inside one job | `internal/gemini`, through a small accounts port the pool implements |
| `agy-pool` commands, `--account` | `internal/input`, `cmd/peeragent` |
| Page, JSON for the page, T3 feed, notifications | `internal/agypool/web` (embedded page), `peeragent agy-pool serve` |

Why not T3 Code: T3 already has several Antigravity instances and a sign-in panel, but peeragent's
jobs do not run through T3, its fork follows an upstream pulled often and merged with conflicts,
and peeragent must never read T3's provider folders. Putting the router
there buys a second home for the same rules and a merge cost on every upstream pull. T3 stays a
viewer.

Why not a separate daemon like claude-unlimited's: claude-unlimited is a proxy, so it must be always
on. Here there is no proxy: each job reads and writes the pool's small state file under a lock, so
nothing has to run between jobs. The page server is started on demand, or kept as a user service
when T3 should read the pool.

## Accounts and their folders

- Pool root: `<os.UserConfigDir()>/peeragent/agy-pool/` (on this machine
  `~/.config/peeragent/agy-pool/`, on the home drive). `pool.json` holds the accounts (name,
  priority, enabled, automatic, optional `t3_instance`), `state.json` the holds, `events.jsonl` the
  recent events (trimmed to the last 500 lines on write), `pool.lock` the lock. Files 0600, folders
  0700.
- Each account is a folder `accounts/<name>/`, passed to agy as `--gemini-dir`. agy writes
  `antigravity-acp/` beneath it (`--app-data-dir antigravity-acp`, joined beneath the gemini dir even
  when absolute): the credential, `conversations/<session>.db`, `brain/`, `conversation_summaries.db`,
  logs. peeragent never opens the credential; the pool knows sign-in state from what agy answers.
- Before the first start, peeragent writes `antigravity-acp/settings.json` as
  `{"auth":{"type":"oauth-personal"}}` (T3 does the same) and makes `config` beneath the folder a
  link to the user's `~/.gemini/config`, so pool jobs see the same hooks, plugins, skills and MCP
  servers the print runner's jobs see today. Only the credential and the conversations are per
  account. (T3 links fewer files because it isolates hooks on purpose; here parity with today's jobs
  matters more.)
- Every start of agy for a pool account sets `SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0`. On 1.5.21
  that is what makes agy keep the sign-in in the folder; without it agy uses the one OS keyring
  entry, which is the desktop's account, whatever `--gemini-dir` says (proved by the spike).
  `AGY_ACP_FORCE_FILE_STORAGE` is ignored by this version.
- No pool configured: the runner starts `agy acp` with agy's own defaults, which are the desktop
  sign-in and `~/.gemini/antigravity-cli`: today's account and today's conversations.
- A session started before the pool (or with no pool) has no account in its job history; resuming
  it runs on agy's defaults, outside the pool.

## The state, and what is derived instead of stored

Stored in `state.json`, written atomically under `pool.lock`:

- Per account: `needs_sign_in` (since), `needs_verification` (with Google's validation URL),
  `cooldown_until` and `streak`, `last_used_at`.
- Per account and quota group (`gemini`, `non-google`): `held_until`, the stop's text for the page,
  and the resets the account was told for the group. A hold past its time is no hold: every reader
  compares with now, so nothing has to "recover"; a write drops past holds.
- In `quota.json` beside it, under the same lock (an older peeragent rewriting `state.json` cannot
  drop it): per account and quota group, agy's latest reading of each limit (share left, reset, when
  read, from a job's agy or a probe) and the newest read time seen; per account, when a job's agy was
  last asked, when a probe last ran, the probe reservation and the banked resets agy reported.
- Per quota group: its active account.

Derived, never stored:

- **Running jobs on an account:** the job index's running entries whose record names the account and
  whose worker is still alive. The job record already says what is running, so a lease table would
  be a second copy that can go stale; one index scan per attempt reads at most 10,000 small entries
  (the index's own cap, pruned at 30 days).
- **The account a session lives on:** the account named by that session's latest job record, found
  the way `resumeOptions` already finds the latest job of a session.

## Choosing an account

Candidates for a job's next attempt on model M are the accounts that are enabled, automatic, not
needing sign-in or verification, not cooling (`now >= cooldown_until`), not holding M
(`now >= held_until[M]`) and not yet tried in this job. M's quota group (every Gemini model is one
group, every non-Google model the other) has one active account, recorded in the state file; every
job of the group takes it, however many jobs already run there, because a warm prompt cache is worth
more than spreading.

**The order [required]:** the account whose weekly limit resets soonest goes first, and a 5-hour
limit only steps around an account. Candidates are ordered by their weekly limit's reset from agy's
latest reading (known while that week is in use), so a week's quota is used before it is lost; an
account whose weekly reset is unknown after every one known; ties and unknowns by priority (lower
first), then least recently used, then name. An account whose 5-hour limit is empty or below the
move-on threshold is skipped until that limit refills; one whose weekly limit is at 0 is skipped until
its weekly reset; neither decides the order. The first candidate in the order is the active account:
jobs stay on it until a limit steps around it (one account until its limit, not round robin, for the
prompt cache), and new jobs return to an account with a sooner weekly reset as soon as it is eligible
again. A resumed session stays on its own account while it has room.

**The stagger [accepted]:** each quota group's weekly windows start at even slots across the week,
7/N days apart for N enabled accounts, so that when every account is spent the wait for the next one
is short. A week begins at first use, so the pool starts each week itself with a tiny job at its
slot, and an account whose week ended before its slot waits out of that group until the slot comes.
Five-hour windows are neither started early nor staggered, and use is not paced. Among accounts with
a running week the order above holds unchanged. The simulation behind it is
`../agy-pool-staggered-weekly-windows/report.md`: total work about the same, and the longest stretch
with every Opus account spent falls from about 4½–5½ days to 1½–2.

- `--account NAME` (Gemini only; `--profile` stays Codex's): that account only, automatic or not.
  Its stops are recorded so unpinned jobs route round it; nothing is substituted. When it has no
  room the job stops `usage_limited` with `usage_scope: "account"`.
- `--resume SESSION`: the session's own account first, when it is a candidate.
- No candidate: the job stops. `usage_limited` with `usage_scope: "pool"` when holds are the reason,
  and `metadata.usage_resets_at` is the earliest time any enabled account takes M again (the later
  of its hold and its cooldown, minimised over accounts). `auth_required` when every account that is
  not spent needs signing in; the summary names them and says `peeragent agy-pool login NAME`.
  `capacity_exhausted` when only cooldowns stand in the way, as Gemini reports capacity today.

The choice and the write that names the job's account in its index entry happen under `pool.lock`,
so two jobs starting together see each other.

## Reading quota from agy

agy's ACP server offers a `usage` command (in its `available_commands_update` after
`session/new`). A `session/prompt` whose only text is `/usage` ends with `stopReason: "end_turn"`
in well under a second, makes no model call, and streams one `agent_message_chunk` of Markdown:

```
### Session
- Context: 0 / 1048576 tokens (0%)
- Total tokens: 0

### Quota
- **Gemini Models**
  - Weekly Limit Remaining: 65% (resets 2026-12-26 03:02 UTC)
  - Five Hour Limit Remaining: 63% (resets 2026-12-19 18:02 UTC)
- **Claude and GPT models**
  - Weekly Limit Remaining: 100%
  - Five Hour Limit Remaining: disabled
```

The percent is whole and the reset is printed to the minute in agy's zone (UTC above, under
`TZ=UTC`; otherwise the local abbreviation, which the pool reads in its own zone, the one agy
inherits). A full limit names no reset; a limit may read `disabled`, `<N> remaining` for a count,
or that its information is unavailable. `agy usage --json` reads only the default sign-in and
refuses `--gemini-dir`, so it cannot read a pool account. The pool asks only the local agy and
reads only the Quota section (`agypool.ParseUsage`, fixtures in `internal/agypool/testdata/usage`).
The reply names no banked resets; none are shown. Text that no longer reads is a
`usage_unreadable` event once per agy version, and the pool then works from its jobs' stops alone,
as if the host read no quota.

- **Sessions:** an ACP session runs one prompt at a time; `/usage` sent to a job's session while
  its turn runs waits for the turn to end. A second session on the same agy answers at once while
  the job's turn goes on, so a job's reads go to a session of their own, opened at the first read
  and kept for the agy's life, its updates routed by session id away from the job's reply. A probe
  reads on its own session, where no turn runs.
- **Groups:** a display name naming Gemini is the Gemini group; Claude or GPT the non-Google group;
  anything else is logged once as an event and left out. A disabled or unavailable limit is left
  out; a count counts as room while above 0.
- **When:** a running job's agy through the runner's watch hook, at most once a minute per account
  across every job, and once more as each attempt ends (not when it was cancelled); ending the watch
  abandons a read in flight, never waits on it. An idle account is probed when the page or the T3
  feed is polled, or before a choice that keeps it or moves the group (and again when a probe
  changes that choice), for the groups it lacks a reading of. The claim reads the job index under
  `pool.lock` (a read slower than five seconds claims nothing) and reserves the account for a minute
  from that moment; the probe and its agy's stop end inside the reservation. A job whose choice
  falls on it waits until the probe ends and probes again before it chooses, so a probe's agy and a
  job's never share an account. The probe: agy starts in the account's folder as for a job (`SSH_CONNECTION` set, the credential
  variables dropped), opens a session, sends `/usage` on it (no model call), and is stopped by its own pid with its process group; at most once every
  ten minutes per account. All three bounds are starting values.
- **What it changes:** a reading counts for ten minutes. While it counts, a group whose weekly or
  5-hour limit is empty holds the account until that limit refills (the later when both are), as a
  stop's hold does; a group whose lower limit is below a tenth left passes the account over while
  another candidate is above it, so the active account hands the group on before a job
  runs it dry mid-turn (a turn often spends a few hundredths of a five-hour window, and the jobs
  already there keep running). A resumed session keeps its own account while it has any room. A
  stale reading holds nothing and moves nothing; it only orders. Readings are ordered by when they
  were taken: an older one arriving late is dropped, even after the newer reading lapsed with its
  window, so a reading from before a reset never holds after it.
- **Resets:** the weekly limit's reset orders accounts (above) while that week is in use; a full
  limit's reset moves with the clock (a window from now) and says nothing. A limit past its reset
  counts as refilled. A reading never lifts a stop's hold.

## Classifying how an attempt ended

The runner reads the prompt's `stopReason`, the turn's streamed agent text, agy's stderr and agy's
log for this attempt (peeragent passes `--log-file` into the job folder). It does not open the
conversation database: peeragent has no dependencies today and a pure-Go SQLite would add a large
one to every committed binary. The database stays the fallback, taken only if the first real quota
stop shows its reset in none of those four.

| What agy said | Meaning | What changes |
|---|---|---|
| `end_turn`, no error text | success | the account's streak resets; `last_used_at` |
| `refusal`, or text with `QUOTA_EXHAUSTED` or `quota reached` (agy 1.5.21 streams an Opus quota stop as the turn's last message, `⚠ Third-party quota reached. ... Resets in 123h22m24s.`, and ends `end_turn`) | quota for M | hold (account, M) until the reset: `quotaResetTimeStamp`, else `quotaResetDelay`, else `retryDelay`, else `Resets in <duration>`; none found: one hour |
| `-32000 Authentication required` (session/new, resume, prompt), `You are not logged into Antigravity`, 401, `login required` | needs sign-in | `needs_sign_in` |
| 403 with `VALIDATION_REQUIRED` | Google wants the account verified | `needs_verification` with its URL |
| 429 without a quota reason, 5xx, 403 `PERMISSION_DENIED`, `at capacity`, `model overloaded`, `service unavailable` | busy | cooldown: an explicit retry delay capped at 30 minutes (streak to 0), else `min(30 s × 2^(streak−1), 30 min)` |
| `INVALID_THINKING_SIGNATURE` (Opus) | the saved conversation can no longer be sent | a fresh conversation on the same account, no state change |
| anything else | failed | as today |

The one-hour default for a refusal with no reset is a starting value: a hold that ends too early
costs one quick failed attempt before work, which moves on in seconds; one that ends too late idles
an account until then.

An attempt ended **before work** when it streamed no tool call and no agent text other than the
error itself. That replaces the starting design's database read for the planner step.

## Failover inside one job

- Before work: the next candidate, the same prompt, a new conversation.
- After work began, or a resumed session whose account has no room: the next candidate, a new
  conversation, and a continuation prompt: the task text, then that an earlier conversation on
  another account stopped at its quota, its work is in this worktree, and the agent reads
  `git status` and the diff and carries on. (This is the recommended answer to open question 3; the
  other answer stops the job `usage_limited` with `usage_scope: "account"` and leaves the hand-off
  to the orchestrator.)
- Each account is tried at most once per job and model. `metadata.account` names the account that
  served last; `metadata.attempts` lists each attempt's account, session, outcome and time.
- The job keeps one id throughout; `metadata.agent_session` is the last conversation.

## The ACP runner

`agy acp [--gemini-dir DIR --app-data-dir antigravity-acp] --log-file JOBDIR/agy-acp-N.log
[--sandbox] --dangerously-skip-permissions --add-dir CWD`, in the job's working directory, with
peeragent's job environment. `--sandbox` stays before the auto-approval flag, as in the print
runner. Over its stdin and stdout, JSON-RPC 2.0, one message a line:

1. `initialize` with `clientInfo {name: "peeragent", version}` and no file or terminal
   capabilities; refuse an agent older than 1.5.15 (`agentInfo.version`) with an upgrade message:
   1.5.15 is the first whose prompt stays open until the turn's background work ends, so before it
   closing agy at the prompt's answer could cut off a command the agent awaited.
2. `session/new {cwd, mcpServers: []}`, or `session/resume` for `--resume` (`session/load` as the
   fallback, which replays history as updates the runner ignores).
3. `session/set_mode accept-edits`; the model through the config option with id `model`, the effort
   through the option whose category is `thought_level` (ids are listed by the agent only when signed
   in with network; Opus has no `xhigh`).
4. `session/prompt` with the prompt as a text block: the prompt leaves argv. `session/update`
   notifications become peeragent's progress events: `agent_message_chunk` builds the message,
   `tool_call` reports `tool:<title>`; the final message is the agent text after the last tool call.
   Any `session/request_permission` is answered allow-once, as the print runner auto-approves.
5. The prompt's response ends the attempt. Cancellation sends `session/cancel`, then the job's own
   process-group stop as today. Closing stdin ends agy, including any command it left running.

Sessions made by the print runner live in `~/.gemini/antigravity-cli`, the same folder `agy acp`
uses by default, so they resume through the new runner.

## Commands

- `peeragent agy-pool add [NAME] [--priority N] [--manual] [--no-browser]`: makes the folder,
  signs it in, and registers it under NAME or, without one, the email agy reports. `login NAME`: signs in again and clears `needs_sign_in`/`needs_verification`.
- Sign-in: `agy acp --gemini-dir DIR --app-data-dir antigravity-acp --login` with `SSH_CONNECTION`
  set and no display. agy prints a Google link (redirect `https://antigravity.google/oauth-callback`)
  and waits for the code that page shows. peeragent opens the link in the browser (or prints it),
  relays the code typed in the terminal, and on exit 0 runs `test`.
- `test NAME`: `initialize` and `session/new` on the account, no prompt: proves the sign-in without
  spending quota.
- `status [--json]`: per account and model, the state with its time, running jobs, priority,
  enabled. `--json` is what the picker and the page read.
- `enable|disable NAME`, `priority NAME N`, `remove NAME --yes` (deletes the folder).
- `--account NAME` on a Gemini launch.
- `serve [--port 4319] [--open]` (stage 3).

## The page and the T3 feed

`peeragent agy-pool serve` binds 127.0.0.1 only, checks the Host header, requires a per-run CSRF
token on every write, sends no CORS headers and never returns a credential (claude-unlimited's
guards). One embedded HTML and script file, no build step, polling `/api/pool` every 5 seconds
while the tab is visible. The mock is `page-mock.html` beside this file.

- A strip per model: how many accounts are ready, cooling, spent, and when the first comes back.
- A card per account: name, sign-in state, priority; per model ready / spent until a time with a
  countdown / cooling with its countdown and reason; the running jobs with their ids and folders;
  last used; enable switch, priority up and down, Test, Sign in again, Remove (typed name).
- Recent events from `events.jsonl`: holds, hand-offs, sign-ins, pool spent.
- Add account and Sign in again: the server starts the same sign-in as the CLI, opens Google's link
  in the browser, shows a field for the code, sends it to agy and runs `test`.
- `/t3/quota.json`, T3's `version: 1` shape: one account per pool account (`id` its name,
  `label` "Antigravity · NAME", `providerInstanceId` from `t3_instance` when set); one window per
  held model (`kind: "other"`, `label` "Neon spent", `usedPercent: 100`, `resetsAt`) and one per
  cooldown. A ready model is left out: the pool does not know its usage, and a 0% bar would claim it
  does. T3 reads it every 5 minutes (Settings → Providers → Usage providers → Add HTTP source).
- Notifications through the platform's notifier (`notify-send` here): every account spent for a
  model, an account needing sign-in or verification; once per event, deduplicated by
  `events.jsonl`; off switch in `pool.json`. Sent by whichever process records the event (a job's
  worker or the page server).

## The studio's model picker

Today a Neon quota stop makes the orchestrator mark `gemini` down and ask the designer to switch the
Google account, and an Opus-on-agy stop marks `agy` down. With the pool:

- **The pool still has an account for that model:** nothing happens outside the job; it continues on
  the next account and never ends `usage_limited` for that reason. The picker keeps picking Neon and
  Opus-on-agy normally.
- **Every account is spent for that model** (`status: usage_limited`, `metadata.usage_scope:
  "pool"`): mark the model's source down until `metadata.usage_resets_at`, which is already the
  first account's return: `model-pick down neon --until T` for Neon (not the whole `gemini` family:
  Carbon and Opus may still have room), `model-pick down agy --until T` for Opus. The down event
  lapses by itself at T. The designer is not asked.
- **`usage_scope: "account"`** (a job pinned with `--account`): nothing is marked down; start a fresh
  job unpinned.
- **`auth_required`** naming pool accounts: tell the designer which account to sign in again.
- The comment block in `~/dev/workstations/config/model-pick.toml` changes to say this, and the line
  telling the orchestrator to mark `gemini` down when Neon's quota is the same account's goes: the
  quotas are separate. A later step can let the picker read `peeragent agy-pool status --json`
  instead of being told.

## Corrections to the starting design

1. **`--gemini-dir` alone does not isolate an account.** On 1.5.21 agy keeps Google sign-ins in one
   OS keyring entry unless `SSH_CONNECTION` is set; then it uses per-folder file storage. Spike log,
   throwaway folder: without it "authenticated via keyring" (the desktop account); with it "Using
   file-based token storage because SSH session detected". `AGY_ACP_FORCE_FILE_STORAGE=1` changed
   nothing.
2. **The credential file is not `antigravity-oauth-token`.** T3 reads it as
   `antigravity-acp/acp_token.json`; to confirm signed in. peeragent needs no name: it never opens
   it.
3. **Sign-in is a code-paste flow, not a browser round trip.** With `SSH_CONNECTION` set and no
   display, agy prints a Google link whose redirect is Antigravity's page; that page shows a code to
   paste back (seen in print mode in the spike; T3 drives `acp --login` this way).
4. **The top-level `agy` rejects `--gemini-dir`** ("flags provided but not defined") **and ignores
   `GEMINI_HOME`**: it reads `$HOME/.gemini/antigravity-cli`. Pointing the print runner at an account
   means changing `HOME` for every command the agent runs (git identity, rustup, cargo). So the
   runner moves to `agy acp`, for the reason the draft gave and this one.
5. **The fallback to the print runner is dropped.** `agy acp` with no folder flags uses the same
   folder and sign-in as the print runner (its help names `antigravity-cli` as the default app
   folder, and with no `SSH_CONNECTION` it takes the keyring sign-in), so one runner serves both
   cases and old sessions resume. The runner stage confirms it by resuming a print-made session.
6. **The conversation database is not the primary signal.** agy maps the model service's
   QUOTA_EXHAUSTED to ACP `stopReason: "refusal"` (typed), but the Opus (third-party) quota stop on
   1.5.21 ends `end_turn` with the quota text as the agent's message; the error text carries the
   reset either way. The database exists as the
   draft said (`antigravity-acp/conversations/<session>.db`, created at `session/new` before any
   prompt) but its `steps` table on 1.5.21 has an `error_details` column beside `step_payload`, which
   T3's reader does not read; and reading it would add the module's first dependency.
7. **`session/load` is the fallback, `session/resume` the method.** The agent offers `resume`,
   `load`, `close` and `list`; T3 resumes with `resume`.
8. **Holds are per quota group.** Every Gemini model shares one group and every non-Google model
   the other (settled): a stop on one model holds its whole group on that account.
9. **Separate five-hour and weekly limits.** agy's quota summary names both per group; each empty
   limit holds until its own reset, and a stop's hold stands beside them.
10. **Leases are derived from the job index**, not kept with process ids to reap; the order comes
    from agy's weekly resets (above).
11. **`--profile` is taken** (Codex's profile); pinning is `--account`.
12. **Pre-work versus mid-work is read from the stream**, not from a planner-step query.
13. **The account folders get the user's agy config by a link**, or pool jobs would lose the hooks,
    plugins and MCP servers today's jobs have.

## What the spike confirmed, and what is left

Run offline, in a private network namespace with no route out, on throwaway folders under
`/storage/scratch/peeragent/account-router/spike/` (probe `acp_probe.py`, outputs in `out/`). No
sign-in was made and no request reached Google. In the two runs without `SSH_CONNECTION`, agy loaded
the desktop keyring sign-in into its own memory; its network calls failed in the namespace, and the
folders it touched were deleted.

Confirmed:

- `agy acp` 1.5.21 takes `--gemini-dir`, `--app-data-dir`, `--login`, `--stdio` (the default),
  `--sandbox`, `--dangerously-skip-permissions`, `--add-dir`, `--log-file`, `--disable-telemetry`,
  `--process-per-session`.
- `initialize` answers offline in a quarter of a second: agent "Antigravity ACP Server" 1.5.21;
  `loadSession`; session capabilities `resume`, `close`, `load`, `list`, `additionalDirectories`;
  `auth.logout`; `_meta.antigravity` `{tier, systemPrompt.append}`; auth methods `oauth-personal`,
  `oauth-business`, `gemini-api-key`, `agent-platform`.
- Not signed in, `session/new`, `load`, `resume` and `list` answer `-32000 "Authentication
  required"`: a clean sign-in signal.
- Signed in (keyring, offline), `session/new` returns a session with modes `default`,
  `accept-edits`, `plan` and creates `conversations/<id>.db`; an unknown session answers `-32002`
  on load and `-32603` on resume.
- Token storage switches on `SSH_CONNECTION` only (correction 1). Plugin secrets live in
  `$HOME/.config/antigravity/plugin-secrets.json`, shared by every folder.
- The conversation database's tables (correction 6).
- Top-level `agy` rejects `--gemini-dir` and ignores `GEMINI_HOME` (correction 4).

Left to confirm signed in (one command for the designer, which signs one account into a throwaway
folder and prints each answer:
`python3 -I /storage/scratch/peeragent/account-router/spike/confirm_signed_in.py slot-b`):

- the credential's file name and mode, and that a prompt runs on the folder's account;
- the `model` and `thought_level` option ids and values, and setting them;
- the `session/update` kinds of a real turn and its `stopReason`;
- `session/resume` of a session from a new process;
- what `_meta.antigravity.tier` carries, and whether anything names the signed-in account.

The first real quota stop on the new runner (Opus, the third-party quota, agy 1.5.21) settled where
the reset arrives: the prompt answered `end_turn` with no `usage`; the turn's only agent message was
`⚠ Third-party quota reached. Please switch to Gemini models or upgrade your subscription to increase
your limits. Resets in 123h22m24s.`; agy's log held the same text as `agent executor error: ...
RESOURCE_EXHAUSTED (code 429): Third-party quota reached. ...`, with no JSON body; stderr was empty.
The database fallback is not needed.

## What the references had

claude-unlimited (`claude_unlimited/router.py`, `daemon.py`, `static/`):

- Pure router with the clock passed in: brought across, in Go, with per-model holds and no usage
  percentages.
- States eligible, draining, exhausted, cooldown, needs re-auth, disabled: reshaped. No draining
  (there is no usage percentage to cross a threshold); exhausted is per model; needs verification
  is added.
- Cooldown deadline (an explicit retry honoured up to 1800 s, else 30 s doubling to 1800 s): brought
  across whole.
- Spreading new branches by fewest assigned: left out. One active account a quota group keeps the
  prompt cache warm; the next account takes over only when the active one has no room.
- A 403 is never "needs re-auth": brought across.
- Sticky current account and soonest-reset ordering: brought across as each quota group's active
  account and the order of the next one, from the resets the pool was told.
- The usage probe of the provider's usage endpoint: left out (forbidden for Antigravity).
- Dashboard cards with status pills, reset countdowns, enable switch, priority, activity: brought
  across smaller, per model, with a cooldown countdown it lacks.
- Loopback bind, Host allowlist, CSRF on writes, no CORS: brought across.
- Sign-in by running the vendor's own CLI on an isolated folder: brought across. Its page only shows
  the command; this page relays the code, as T3 does.
- Refusing a re-auth into a different account: left out until agy names the account over ACP.
- Notifications "needs attention" (on) and "rotated" / "reset" (off): the first brought across.
- Secret store and always-on proxy daemon: left out (agy owns the credential; there is no proxy).

T3 Code (`apps/server/src/provider/acp/`, `antigravityAuthSupport.ts`, `Drivers/AntigravityDriver.ts`):

- Spawn flags, `SSH_CONNECTION`, auto-update off, `settings.json` auth type, 0700 folders: brought
  across; config linked as a folder instead of chosen files.
- Turn-outcome classification and its patterns: brought across, read from the stream and log.
- Code-paste sign-in: brought across.
- Version gate and an honest client name: brought across, the gate at 1.5.15 rather than T3's 1.5.1.
- User-hosted HTTP quota source: used as the viewer.
- Token-history reader over conversation databases: left out (SQLite and protobuf). T3 can show the
  pool's token history itself by listing the account folders in an instance's
  `ANTIGRAVITY_DATA_DIR`; that needs no code here.

## The designer's claude-unlimited fork, to follow

His fork of claude-unlimited (`~/dev/claude-unlimited`, read only; its notes are `docs/FORK.md`)
already carries the routing he wants here. Stages 2 and 3 read it before choosing their own shape:

- **One sticky lane a constrained family, seeded from the general pointer** so the first request
  after a split keeps its prompt cache (`feat/model-lanes`, commit `c9f1e97`, `router.py`). Here a
  lane is a quota group's active account.
- **Soonest reset first, priority breaking ties** (`rotation_key` and `model_reset_at` in `router.py`,
  in the uncommitted work on `feat/per-account-five-hour-check`). There the reset comes from read-only
  usage polling; here from the stops the pool is told, carried forward by their period, and the
  resets the local agy reports; Google's usage endpoints are not called.
- **Separate windows held apart:** a five-hour reset never clears a still-spent weekly window, and
  each has its own switch threshold (`docs/FORK.md`). Antigravity has named none yet; the state keeps
  room for more than one window a group.
- **A few attempts on the same account before another,** honouring a provider's retry wait up to a
  cap, and accounts already tried excluded before any fallback (`docs/FORK.md`).
- **The dashboard:** each window's reset countdown with its exact local time, a missing time shown
  as "not reported", and an activity list explaining every lane move (`docs/FORK.md`, `static/`).
  The page here follows the same shape.
- **Credentials on disk first,** 0700 folder and 0600 files, with an encrypted export and import for
  moving machines (`docs/FORK.md`, "Credentials and moving machines"). The pool's folders are
  agy's own; export and import are a later idea, not a stage.

## What stops

- The print runner (`agy --print`, stream-json) is deleted by the runner stage.
- The picker's hand rule (mark `gemini` down and ask for an account switch) is replaced when the
  rotation stage lands.
- The backlog item `gate-security-gemini-prompt-argv` closes with the runner stage (the prompt
  moves to stdin).
- `terminal-environment-isolation` (at review) changes the environment targets start with; the
  runner stage builds on what it landed.

## Traps

- Never start agy for a pool account without `SSH_CONNECTION`: it runs on the desktop's account
  with no error.
- `SSH_CONNECTION` reaches the agent's own shell commands; most tools ignore it, a few choose their
  remote-friendly behaviour.
- Several jobs share one account folder at once, as print-mode jobs share `~/.gemini` today.
- The conversation store grows: the desktop folder is 22 GB on this machine. Three accounts grow
  three stores. `agy conversations clean` per folder is the remedy; booked, not built.
- A command agy started can outlive the prompt; closing agy at the prompt's end stops it, as print
  mode does.
- Holds and cooldowns are instants in UTC; compare with now, never with durations stored earlier.
- If he also uses an account in T3, the quota is shared; the pool learns of it only from its own
  stops.

## For the foundation

peeragent updates its foundation documents in place as the system changes, so each stage owns its
lines: `docs/ARCHITECTURE.md` (Gemini runs through agy's ACP server; the account pool and its state),
`docs/SPEC.md` and `docs/CONTRACT.md` (`--account`, `agy-pool`, `metadata.account`,
`metadata.attempts`, `metadata.usage_scope`), `README.md`, both copies of the peer skill, and the
changelog.
