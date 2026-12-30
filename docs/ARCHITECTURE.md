# Architecture

## Overview

Alt Subagent is a plugin-packaged wrapper that lets one coding assistant invoke
another local coding agent or model harness for implementation, research, or
review work.

```text
Host assistant session
  -> host skill
    -> peeragent CLI adapter
      -> shared peeragent application services
        -> target CLI / async job store
          -> current repository working tree
```

Supported target CLIs:

- `codex exec` for Codex, including GPT-6.3 Astra, GPT-6.2 Sol, the GPT-6 and
  GPT-6.1 tiers, plus GPT-5.6 Luna, Terra, and Sol selection.
- `agy acp`, Antigravity's Agent Client Protocol (ACP) server, for Gemini and
  the other models Antigravity serves.
- `claude --print` for Claude Code, including the Fable alias.
- `pi --provider zai --model glm-5.2 -p` for Z.AI GLM 5.2 through Pi.

The host decides when delegation is useful. The skill constrains host behavior
around delegation. The wrapper constrains process execution, prompt
construction, result capture, logging, and return formatting. The target agent
performs the implementation, research, or review work.

## Plugin Layout

```text
.claude-plugin/
  plugin.json
.codex-plugin/
  plugin.json
skills/
  peer/
    SKILL.md
bin/
  peeragent
cmd/
  peeragent/
internal/
  agypool/   # Antigravity account pool: pure core, store, job port
  app/       # shared delegation and job-control use cases
  claude/
  codex/
  executil/
  gemini/
  input/
  jobs/
  poolpage/  # the account pool's loopback page, its JSON and the T3 feed
  prompt/
  result/
  zai/
docs/
```

The plugin-level contract is the `peer` skill and bundled `peeragent`
executable. Claude Code, Codex, and Pi discover the skill, which resolves and
invokes the plugin-relative wrapper. The wrapper calls shared application services and
returns one domain result contract for blocking delegation and explicit async
job controls.

The plugin intentionally does not register an MCP server. A generic MCP tool
call has no portable completion notification once delegation is detached:
blocking calls compete with host tool timeouts, while async MCP calls depend on
the model polling status and later fetching the result. The skill-driven CLI
path can instead use the host's native background monitors or completion
wake-ups and retrieve a durable peeragent job result. Those lifecycle signals
are host facilities rather than a protocol feature peeragent can emulate.

## Skill Role

The `peer` skill tells the host:

- When implementation, research, or review delegation is appropriate.
- Which target agent it invokes.
- How to pass arbitrary task text to the wrapper.
- Which flags are available.
- That `--async` is preferred for substantive work, with native host monitors
  or completion wake-ups used when available.
- That the terminal job result must be read before the host concludes.
- That the host remains responsible for continuing the user conversation.

The skill is deliberately thin. It does not ask the host to manually inspect
the repository before every delegation, re-plan the target's work, or operate a
large command suite.

## Wrapper Role

`bin/peeragent` is the executable entrypoint. It resolves the compiled Go
binary using the following order: an explicit `PEERAGENT_BIN` override, a local
`dist/peeragent` build, a temporary source build when Go is available in a source
checkout, and a committed platform binary at `bin/<goos>-<goarch>/peeragent`.
The source path runs the compiled binary directly so its exit codes survive,
then removes its private build directory. An already-launched Unix async child
continues from its loaded executable after cleanup.
If none of those resolve, the shim exits with code `3` and directs the user to
install from the GitHub releases page.

The wrapper's CLI adapter:

- Parses flags and arbitrary task text.
- Resolves the working directory.
- Selects the target agent backend.
- Checks that the target CLI is available.
- Builds a target-specific prompt.
- Chooses the target permission mode.
- Runs the target CLI.
- Captures final output and useful diagnostics.
- Emits a concise result for the host.
- Stores async job metadata when async mode is used.

## Prompt Construction

The wrapper sends the target agent a task prompt that preserves the requested
task text and adds stable execution instructions:

- Work in the current repository.
- Make requested code changes directly when the task calls for edits.
- Follow project instructions discovered by the target.
- Run relevant verification or inspection commands.
- Keep the final answer concise.
- Report changed files, verification or inspection status, and blockers.
- Stop and report blockers instead of guessing around missing credentials or
  unsafe operations.

The host's task text remains the primary input. The wrapper does not impose a
rigid schema on the delegated task request.

## Job Messaging

Job mailboxes use the lifecycle lock for appends, snapshots and read cursors.
Inbox delivery holds the lock through stdout writes and acknowledgement, so a
failed write leaves replies unread. Outbound delivery reserves a pending outbox
entry under the lock, writes a native inbox outside it, then appends sent/queued/refused status
with the same message ID. Readers fold that journal into one entry per message;
completion never rescans mailbox history. Command-scoped snapshots share each
job's single history read with its unread notice, status and result output.
This enforces the per-job rate limit across concurrent senders without holding
the lifecycle lock during a socket operation. A crashed sender's pending entry
reserves its slot until the five-minute window expires.

The launcher captures its native Claude inbox address and session in a separate
mode-0600 file before starting the worker. The inbox's token stays in the
session registry, never in a job's record. Public results never include that
state. A shared execution context supplies job identity at the
target process boundary, alongside terminal environment filtering; adapters do
not own mailbox state. The inbox receives auth and user JSON lines with the
mandatory origin/reply header. Native queueing is separate from terminal input.
Delivery has a ten-second bound and no acceptance acknowledgement. Unsupported
or ambiguous launchers, legacy pane-only records and failed transports retain
messages in the existing outbox as queued, with explicit receipts and no
automatic retries. There is no pane-input fallback or additional background owner.

Session discovery is shared by the concurrent-resume check, option inheritance
and unread-inbox carryover, avoiding repeated worktree scans. Jobs are
deduplicated by recorded job ID across directory aliases. Input normalization
preserves which model, effort and access mode were omitted. Under the session
launch lock, the newest job by creation time supplies those options (job ID breaks ties);
progress on older jobs does not change precedence. The resolved options are
validated and saved in the new execution spec before the worker starts, so
retries retain it. At parse time, a job ID resolves to the recorded agent session,
agent, model and session account using the job file or its indexed snapshot.
A session ID must match a known session for the requested or inferred agent.
This keeps unknown IDs out of session locks, job records and agent commands.
The concurrency override
also bypasses the lock for this lookup. The job persists mailbox references,
and the worker reserves unread replies for each attempt. Reserved entries are excluded from
inbox output and unread counts; sparse read state lets later arrivals be read
independently. Only a target that emitted output and did not refuse for capacity
accepts its reservation. Startup failure, cancellation and capacity refusal
release it. The worker writes a terminal attempt outcome before settling its
source mailboxes. Readers recover accepted entries from that record, or release
abandoned reservations when the recorded worker process is gone. No process is
signalled during recovery.
[Messaging](MESSAGING.md) defines the user-visible commands and limits.

## Permission Model

Default execution starts in the current checkout with the strongest autonomous
mode each target can provide without removing its available sandbox.

Full-access execution is explicit. The wrapper exposes it as `--full-access` and
labels it in the result. A resume that names neither `--full-access` nor
`--sandbox` keeps the access mode of the session's most recent job, which the
per-user index also records for a job whose worktree was removed. A Gemini job has nobody to answer permission prompts, so
both Gemini paths use `--dangerously-skip-permissions` for autonomous tool use.
The default also enables agy's terminal sandbox; full access removes that
terminal containment. Antigravity's sandbox does not confine direct file tools,
so Gemini is a trusted-local-agent target in either mode. Z.AI has no separate
full-access argv and runs through Pi print mode with Pi's normal local tool
environment.

Worktree execution is recognized but not implemented yet.

The shared process runner filters inherited terminal-control addresses at the
moment each target process starts. Each adapter passes the request's deliberate
`--keep-terminal-env` override; saved execution specs preserve it through async
launches and retries. Result metadata records the override. The caller's own
environment and unrelated target settings are preserved. Windows batch argument
transport remains intact. [Terminal environment policy](TERMINAL_ENV.md) contains
the complete variable list and protection scope.

## Blocking Flow

```text
1. Host invokes the `peer` skill with task text.
2. The skill calls `peeragent --agent <target>`.
3. The wrapper starts a tracked worker, as in async mode, and waits for it.
   Blocking text output prints the job id to stderr before waiting. The caller
   retains the native worker handle and collects exit alongside result polling.
   Exit without a terminal result becomes a failed job with worker status/logs,
   preserving already-recorded terminal/cancellation results without a deadline.
4. The target edits, runs commands, and returns a final message.
5. The wrapper formats the terminal result, including metadata.job_id.
6. The host reads the result and continues the session.
```

## Async Flow

```text
1. Host invokes `peeragent --agent <target> --model <model> --async <task>`.
2. The wrapper resolves the request, writes `job.json` and `prompt.txt`, and
   starts a detached child wrapper as `peeragent --job-run <id> --cwd <cwd>`.
3. On unix, the child starts in a new session so its PID is also the process
   group id recorded in the `pid` sidecar.
4. The child loads the execution spec and prompt from the job directory, runs
   the target CLI, writes `result.json`, updates `job.json`, and removes `pid`.
5. The wrapper returns a job id and log location.
6. The host starts `peeragent wait <id>` through native monitor/completion
   facilities when available. It follows the job through each suspended
   turn's one resume to its hand-off and prints that result; `--wait <id>` and
   `--wait-any <id>...` wait on one turn without resuming it, and `--status`
   and `--result` remain fallbacks.
```

## Turns

A job is one turn of an agent session, and its end is a typed record, never
read from its prose. Inside the turn, `peeragent park H...` checks each handle
with heavy, which runs every machine's jobs, and adds
it to the turn's wait set file, and `peeragent finish --report F` keeps the
report the launch declared with `--returns`. When the target exits, the worker
seals the turn's end into `job.json` and `result.json` with the result:
suspended with its wait set, finished with its report, canceled, limited or
failed, and the live heavy jobs the turn left outside its set. A suspended turn
is listed in the index's `parked/` folder until it is resumed.

`peeragent wait J` is the follower. It waits for J's turn to end; on a
suspended turn it waits on the set through each member's runner, then claims
the resume by creating `resume.json` exclusively, naming the new job's id
allocated before that job exists, and only then launches the resume with the
runners' answers as its prompt. Two followers cannot both claim; a follower
that finds a claim follows the claimed job, and one whose claimer died (by its
recorded process identity) starts the claimed job if it was created but never
started, or clears the claim if it was never created. A resume that failed
before any work began is claimed and launched again the same way, on the failed
job, a few times (`internal/app/resume_retry.go`). A turn whose folder was
removed is refused, or continued with `--fresh-in DIR` as a new conversation
carrying its task, its start commit and its session's unread mail.

### Job store and indexes

`internal/jobs` owns peeragent's file store under `<state>`, split into
records and working indexes (`index.go`, `index_metadata.go`,
`session_index.go`, `records.go`, `archive.go`):

- **Records** (primary; nothing rebuilds them): the job folders while they
  exist, `index/jobs`, `index/results`, and `index/sessions`. Each keeps its
  own retention span, so older index entries outlive their job folders.
- **Working indexes** (written alongside the record they follow; stale rows
  are cleaned where read and missing rows are not rebuilt, except
  `index/session-jobs` filling in when its `complete` mark is absent):
  `index/running`, `index/parked`, `index/session-jobs`, and `index/keys`
  (which deduplicates keyed launches under a file lock).

Scoped listings (`internal/app/query.go`) read job folders lock-free between
revision readings (`observe.go`, `revision.go`), use `index/running` and
`index/parked` under `--live --active` to leave settled history unopened, and
write back stale running candidates they discover. Launch attempts,
conditional worker registration, start states and the terminal-result guard
live in `attempt.go`; explicit removal of settled jobs in `forget.go`.
A test binary never reaches the user's state root: with
`PEERAGENT_STATE_DIR` unset it gets a private temporary root (`stateRoot`).

A session's jobs are found through `index/session-jobs/`, one small folder a
session, so a resume's guard, option inheritance and inbox carryover read only
that session's records wherever they ran, and the inbox follows the session to
whatever folder it resumes in. A launch's `--key` is kept in `index/keys/`
under a file lock: a second launch under the key returns the first job.

Blocking callers poll persisted completion without reconciling worker loss;
their owned process handle supplies the exit code and diagnostic log. External
observers reconcile proven process loss to `interrupted`.

Each job has one lifecycle lock: a kernel lock on `lock.guard`, which frees when
its holder exits, and an owner file naming the holder. Every critical section is
a few file reads and writes. Commands wait a bounded five seconds for it and then
fail. The worker never lets contention end its job: the records that keep its
result (the process ID, the reserved and settled inbox of a resume, the
capacity-retry state and the terminal result) wait for as long as a live process
holds the lock, and a progress event whose record finds it busy past the bounded
wait is kept and folded into the next event's record. Progress keeps the bounded
wait because the worker reads none of the target's output while it waits, and the
holder can be the target's own `peeragent inbox`.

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

A private
per-user index maps job ids and agent/session pairs to absolute working
directories. Separate atomic files avoid contention between launches. The
CLI consults it before applying the current-directory default; application job
controls use the same lookup when no directory is supplied. Explicit `--cwd`
bypasses lookup. Index write failures warn without preventing delegation.

Codex normalizes explicit capacity error events into a distinct terminal result
while preserving the session id. The known remote-compaction error prefix is
unwrapped before matching the diagnostic; structured terminal outcomes remain
authoritative over diagnostic history. The async child optionally retries that result
with the same session and execution settings, a continuation prompt, and a
bounded retry count and configurable backoff. Each attempt retains its raw log.
The job stays running until the final attempt, and terminal cancellation wins
against later completion. The Codex adapter observes stdout as it arrives,
persisting the session id and latest completed message under the same lock as
cancellation. Explicit terminal events and messages marked with a final phase
start a five-second grace period. A `turn.completed` candidate is revoked by
subsequent turn, item, agent or tool activity; later completion restarts grace.
Status exposes the current candidate while the child is still alive.

Gemini runs as a conversation rather than a one-shot command: one `agy acp`
process an attempt, spoken to over its standard streams in JSON-RPC, one message
a line, with requests from the agent arriving between updates. It is started
in its own process group (a Job Object on Windows) like the observed runner's
targets. One goroutine reads its stdout in order, so every update a response
follows has been handled first, and one writes its stdin from a queue, so no
request, reply or cancellation ever waits on agy reading. The adapter opens or
resumes the session, chooses mode, model and thinking level from the options the
session offers, and sends the prompt; the prompt's answer ends the turn, because
agy keeps a prompt open until the turn's background work ends. Every wait on agy
is bounded: a request before the prompt fails when agy sends nothing for two
minutes; a turn has no time limit, since a long command keeps agy quiet for as
long as it runs, but after five quiet minutes the adapter asks agy for an
answer (an unknown method's "Method not found" counts), and an agy that gives
none within a minute is stopped; an agy that exits while a descendant holds its
output ends the conversation after a short drain. Closing stdin then ends agy;
it gets a grace period to save the conversation, and its group is stopped
before it is reaped in every case, so nothing it started outlives it.
Cancellation sends `session/cancel`, waits briefly for the prompt to answer and
for agy to exit, then stops the group, inside the worker's own termination
window.

A turn's end is classified from typed answers first: a JSON-RPC error, then the
prompt's stop reason (`refusal` is agy's quota stop, `max_tokens` the output
limit, `cancelled`). agy 1.5 reports any other failed turn as one agent message,
`⚠ <message>`, and answers `end_turn` with no usage; its log for the attempt,
kept in the job folder, records the failure as an `agent executor error` line.
Such a trailing report is a stop only when the log records the failure or the
answer reports no usage, so an agent's reply that merely reads like an error
stays a success; the report's words and the executor error decide the kind of
stop. Reports and results carry no account data: provider text is shown with
addresses, credentials and link queries taken out, the verification link stays
in the private logs, and the raw transcript is written private. The verdict says
what an account pool acts on: the kind of stop, a quota stop's reset (and
whether the stop's own words named it) and the quota group it holds (Gemini
models share one, non-Google models another), a busy stop's retry delay, a
verification link, whether the attempt ended before any work, so the same
prompt could start again elsewhere, and whether agy took the prompt at all, so
replies it carried stay unread when it did not. Without an account pool agy
uses its own defaults, the desktop sign-in and the conversations `agy --print`
made, which resume the same way.

The Antigravity account pool (`internal/agypool`) lets Gemini jobs run on
several Google accounts, each signed in once into its own folder, which is
passed to agy as `--gemini-dir` with `SSH_CONNECTION` set: only then does agy
keep the sign-in in the folder rather than the desktop's keyring entry. Its
core is pure, with the clock passed in: the choosing formula, the state changes
an attempt's verdict makes, and the status view. A thin store keeps
`pool.json` (the accounts), `state.json` (holds, cooldowns, sign-in flags, each
quota group's active account and the resets each account was told),
`prime.json` (priming records) and `pool.sqlite` (current quota, probe
timestamps, history and events) under one file lock. SQLite commits readings
and events together. The loopback page serves an in-memory snapshot refreshed
every two seconds and after page actions. The running job index points to
candidate job snapshots so placement can check worker liveness without reading
completed job history. Each quota group (all Gemini models; all non-Google models)
has one active account that every job of the group takes, so the provider's
prompt cache stays warm: the first candidate in a stable order, the account
whose weekly limit resets soonest (from agy's reading), then priority, then
least recently used; a 5-hour limit empty or low only steps around an account.
Each group's weekly windows stagger evenly across its N enabled automatic
accounts, 7/N days apart: the slot plan (`stagger.go`) is a pure formula over
each account's latest weekly start and N with no planner state. Under
`pool.lock`, `Choose` holds an unstarted account out of unpinned choices until
7/N days have passed since the latest weekly start among the group's other
enabled automatic accounts, while pinned `--account` jobs and resumed sessions
still take their own account if it has room; pool refusals count slots in
`usage_resets_at`. `agy-pool plan` reads the store strictly read-only without
opening `pool.lock`. `pool.json` is the
commit point of every update: `state.json` is written first, so an account the
config names has its state. Readers compare the lock's revision before and after
reading, and take the lock only when a writer was at work. Nothing slow runs under
the lock: the job index is read before it, the job's record is written before it,
and desktop notifications start after it. A job choosing its account or recording
its outcome waits up to two minutes for a busy pool; every other caller waits the
usual five seconds.
Stops of parallel jobs merge by keeping the later live deadline. Nothing runs between
jobs: the worker asks the pool for an account before each attempt, names it in
the job record and index entry, then takes it under the lock; a different choice
under the lock is named and made again. A job index read before the lock therefore
misses only a job that took the account since, which its last-used time shows. Running
jobs per account are read back from the job index, so there is no lease table.
A session's account is the one agy opened it on, recorded with the session in
the job record, the index and the result, apart from the account an attempt
runs on. The Gemini runner owns the failover loop through a
small accounts port the pool implements: a quota, sign-in or capacity stop
records its state change and moves the job to the next account, with the same
prompt when the stop came before any work and otherwise in a fresh conversation
whose prompt opens with what to check before repeating anything (the revision
the work began at, steps outside the tree, the job's messages, the earlier
conversation's last words). A resumed session whose first task is not on disk
is never continued blind: it waits for its own account. The pool learns about
quota from its own jobs' stops and from agy itself, through agy's supported
interface: the `/usage` slash command sent as a prompt's only text in an ACP
session (`internal/gemini/usage.go`). It answers in well under a second with
one Markdown message and makes no model call: each quota group's weekly and
5-hour limits as a whole percent left (or a count left) with the reset to the
minute in agy's zone. `agypool.ParseUsage` reads only those lines, maps groups
by display name, logs once a group that fits neither, and leaves out a
disabled or unavailable limit; text that no longer reads is recorded once per
agy version (`usage_unreadable`) and the pool falls back to learning limits
from its jobs' stops. A refusal for a while keeps the usage-wait handling.
An ACP session runs one prompt at a time, and a command sent to a job's
session waits for its turn to end, so a job's usage is read on a second
session the runner opens on the same agy at the first read and keeps; its
updates are routed by session id, so the read's text never enters the job's
reply. A probe reads on its own session, where no turn runs.
A running job's agy is asked through the runner's watch hook at most once a
minute per account and again as each attempt ends; ending the watch abandons
a read in flight, so a cancel reaches agy's group at once. Readings are
ordered by when they were taken, and an older one never replaces a newer. An
idle account is read,
when the page is open or a choice turns on it, by a short-lived agy started in
its folder the way a job starts one, which opens a session, sends `/usage` on
it once and is stopped with its process group, at most once every ten
minutes. Its claim is one decision under `pool.lock` on a job index read just before, and
reserves the account from the moment it is made; the probe and its agy's stop
end inside the reservation by construction. A job whose choice falls there
waits for it, then probes again before choosing. A group remembers its newest
reading's time after the reading lapses, so a late older reading is refused. A reading counts for ten minutes: while it counts, an empty group
holds the account until its reset and a group below a tenth left passes the
active account over while another has room; a used window's reset is kept as
a reset agy named; a reading never lifts a stop's hold. Other platforms read
no quota and keep the stops alone. The pool calls no Google API itself and
never opens agy's credential. The account commands (add, sign in, test, enable, priority,
remove) live in the store, so the terminal and the page run the same code; a
sign-in reads the code once Google's link is out, from the terminal or a pipe
the page writes to, and passes it to agy through a pipe of its own; agy's own
output is never shown, but watched for the link and for Google refusing the
code, which stops agy's group at once, as does a code that never comes. Whichever process records a notable event (every
account spent for a group, an account needing sign-in) tells the desktop once,
reading the recent events to skip one already told.

The page (`internal/poolpage`, `agy-pool serve`) is a loopback HTTP server with
one embedded page that polls the pool's status and ticks its countdowns in the
browser. It answers only a loopback Host, needs a per-run CSRF value on every
write, and serves T3 Code's HTTP quota shape beside its own JSON. Each
account's token spend comes from agy's own conversation stores in the
account's folder, opened read-only through a pure-Go SQLite (no cgo, so every
platform builds the same way): the generation and step blobs are decoded with
a small protobuf reader, copies of one generation merged, and each store's
records kept until its size or modification time changes, so a poll decodes
only stores that changed. It is spend history, never quota left: the page
shows it only for a group agy has not reported. While the page is polled, the
server probes idle accounts that are due a reading, one at a time each, in the
background. Independently of page polls, `agy-pool serve` runs a background priming loop
(`internal/poolpage/prime.go`) that checks each quota group's slot plan, probes
any previously failed or unread due account first to confirm its week has not
started and capture the pre-prime reading, and launches one tiny pinned
`peeragent` job (`--async --account NAME --model neon|opus --effort low
--no-preamble`, then `--wait JOB`, cancelling the detached worker via
`--cancel JOB` on timeout or shutdown) at each slot — at most once a week per
account and group, checking the job index just before `pool.lock` so it does not
overlap an existing job on an unstarted account in that group, backing off
across 1 minute, 10 minutes and 1 hour before giving up until the next slot,
and logging loop errors to serve's journal.

The runner keeps stdin copying and stdout/stderr draining inside its cancellable
lifecycle, independently of leader exit. It passes a file-backed stdin to
`Cmd`, so `Cmd.Wait` has no hidden input-copy goroutine to block on. All copying
finishes before the explicit reap. Linux uses
`waitid` with `WNOWAIT`; macOS uses a process-exit kqueue notification. Both
leave the leader unreaped, reserving the group number through its last possible
signal. Group signalling is revoked before the explicit reap. After completion
grace or cancellation, owned-tree cleanup closes the runner's stdin writer and output readers so
retained descriptors cannot stall cleanup. Windows retains its Job Object
and process handle. Ordinary draining has no pipe timeout. Unphased progress
messages never initiate shutdown. Async workers forward cancellation (SIGTERM
on Unix, the worker's stop event on Windows) through their context to the
separately owned target group.

Cancellation writes cancelled `job.json` and `result.json` state before
signalling. On unix, it sends SIGTERM to the recorded process group, waits up
to 5 seconds, then sends SIGKILL if the group is still present. On Windows, the
worker holds itself in a Job Object and listens on a named event; cancellation
sets the event, waits as long, then ends the Job Object. Child finish
reloads current state before writing and leaves cancelled terminal state
untouched.

Multi-job wait validates and resolves all references before waiting, then polls
resolved locations without rereading the index. Multi-job status reads each job
once and HEAD once per distinct directory; single-job output retains its result
contract. Explicit `job-id@directory` references override a shared `--cwd`.
Completed messages live in `message.txt`, keeping status reads small even when
an agent returns a long report. Results either include the message or expose its
path, including when a later capacity attempt fails without another message.
Live compact progress records append to `agent.log`; status reads its bounded
8 KiB tail for the latest event timestamp and short message preview. Raw target
logs are written after each attempt, keeping full output separate.

Resumed launches hold a short per-session filesystem lock across the live-job
check and worker launch/PID persistence. The check scans the requested worktree
and directories known to the per-user index, ignoring terminal jobs and exited
recorded processes. It refuses with usage exit 2, saying where the other job runs, to
prevent interleaved session work; `--allow-concurrent-session` bypasses the check
and lock. Blocking and async CLI calls share this boundary.

## Extension Points

The architecture supports these extensions without changing the user-facing
skill or CLI result semantics:

- Native host-agent adapters when a host exposes reliable completion events.
- Structured output parsing when target CLIs provide reliable schemas.
- Optional worktree mode.
- Richer async status and cancellation.
- Target-specific config profiles.

### Optional command center

The accounts service reads `peeragent/command-center.json` under the user configuration directory at startup.
Set `origin` to the shell's exact HTTP or HTTPS origin, `model_pick` to the absolute path of the model-pick executable
and `tokens` to the shared design tokens CSS file. Each field is optional. Only a matching embedded entry can be
framed. The standalone page and APIs deny framing. The page reads the public assignment record through a fixed
`model-pick record` invocation with the same page authorization as account identities. Only theme, visibility,
focus, routing and document dimensions cross the frame boundary.
