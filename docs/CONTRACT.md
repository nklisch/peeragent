# Contract

## Skill Interface

The `peer` skill accepts arbitrary task text from the host or user.

The plugin exposes the same skill to Claude Code, Codex, Antigravity (`agy`),
and Pi hosts:

```text
/peer <task text>
```

The task text is treated as delegated task intent, not as shell syntax. The
wrapper is responsible for preserving the text safely when invoking the target
agent.

## Delegation Lifecycle

The skill invokes the wrapper directly and reads its terminal result before
concluding. It prefers `--async` for substantive work, then runs `--wait
<job-id>` through native host monitors or completion wake-ups when available;
short tasks may remain blocking.
The plugin does not register an MCP server because detached MCP calls have no
portable completion notification of their own. CLI job ids keep status and
result retrieval explicit.

## Wrapper Interface

```text
peeragent --agent <agent> --model <model> [options] <task text>
peeragent --agent <agent> --model <model> [options] --prompt-file <path>
peeragent --status <job-id>
peeragent --result <job-id>
peeragent --wait <job-id>
peeragent --cancel <job-id>
peeragent messages <job-id> [--cwd DIR] [--json | --text]
peeragent agy-pool add [NAME] [--priority N] [--manual] [--no-browser]
peeragent agy-pool login NAME [--no-browser]
peeragent agy-pool test NAME
peeragent agy-pool [status] [--json]
peeragent agy-pool plan [--json] [--compare]
peeragent agy-pool enable|disable NAME
peeragent agy-pool priority NAME N
peeragent agy-pool remove NAME --yes
peeragent agy-pool serve [--port N] [--open] [--no-browser]
peeragent agy-pool install-service [--port N] [--dry-run]
```

Task text is resolved from positional arguments, then `--prompt-file`, then
non-interactive stdin. When the wrapper is reading actual process stdin, it
reads stdin only when no positional task text, prompt file, or job-control flag
is present; this avoids accidentally blocking on host-provided stdin when the
task is already explicit. In-memory stdin readers used by tests or embedders
are always read when present.

`tell` and `say` also accept `--prompt-file <path>`. Like launch, they trim
positional text and file content, omit empty parts, and combine positional text
first, then file content, with a blank line between them. They accept either
source alone or both together; messaging commands do not read stdin. File paths
are relative to the calling process, independently of `tell --cwd`. `inbox`
takes no message source.

Unknown option-shaped arguments are usage errors (exit `2`) naming the valid
options; `--` makes every following argument literal task text. Every valued
option requires a non-empty value and cannot consume the next option as its
value. This validation happens before reading prompts or launching work.

Task text consisting of a job ID, or starting with a lowercase command-like word
followed by a job ID, is a usage error naming the unknown command and real
commands. This prevents a mistyped job-control command from launching an editing
agent. Explicit `--` task input and `--prompt-file` disambiguate intentional text;
ordinary tasks and stdin task input keep their existing resolution order.

Codex receives the constructed prompt through stdin with `-` as its prompt
argument, for both new and resumed sessions. This also applies to file-based
tasks and avoids command-line size limits when Windows resolves `codex` to an
npm `.cmd` shim.

Options:

- `--agent <codex|gemini|claude|zai>`: Select the target agent. Required for
  a new job, together with `--model`; a launch missing either is refused with the
  list of choices, and a `--resume` keeps the earlier job's agent and model. The `zai` target is fixed to Z.AI GLM 5.2 through Pi.
- `--async`: Start the target in the background and return a job id.
- `--retry-capacity <N>`: For async Codex delegation, resume capacity, output-limit
  and authentication stops up to N additional times (non-negative integer; default zero). A captured or
  supplied session id is required; otherwise the stop is terminal.
  Requires `--async --agent codex`, including with `--resume`. Output-limit
  and login recovery each allow one immediate continuation within this shared budget.
- `--capacity-backoff <duration>`: Positive delay between capacity retries,
  default `10m`. Requires `--async --agent codex`, including with `--resume`.
- `--sandbox`: Request target isolation. For Gemini this enables terminal
  containment while tool permissions remain auto-approved for headless autonomy.
- `--full-access`: Run without sandboxing (default). Gemini still auto-approves tools in
  either mode; full access additionally removes its terminal sandbox.
  A new job without either flag runs in the default mode; a `--resume` without
  either runs in the access mode of the session's most recent peeragent job.
- `--worktree`: Reserved for future isolated worktree execution.
- `--effort <low|medium|high|xhigh>`: Set target reasoning effort. Codex
  defaults to `high` (or `xhigh` for Luna/Terra) and accepts all four levels.
  Gemini defaults to `high`; `neon` (`gemini-4-neon`) accepts
  `low|medium|high|xhigh`, while `carbon` (`gemini-4-carbon`) and `opus-5.5` (`claude-opus-5-5`)
  accept `low|medium|high`. Z.AI defaults to `high` and accepts `medium`, `high`, or
  `xhigh`; Claude defaults to `xhigh` and accepts `high` or `xhigh`. Gemini
  sets agy's thinking level to the effort; Z.AI maps it to Pi `--thinking`.
- `--model <astra|luna|terra|sol|fable|sonnet|opus|haiku|neon|carbon|glm-5.2>`:
  Select a GPT-6.3, GPT-6.2, GPT-6.1, GPT-6, or GPT-5.6 Codex tier, Claude alias, Gemini tier, or
  explicitly record the fixed Z.AI GLM 5.2 target. Codex also accepts canonical
  `gpt-6.3-astra`, `gpt-6.2-<astra|sol>`, `gpt-6.1-<sol|terra>`, `gpt-6-<astra|luna|sol>`, and
  `gpt-5.6-<luna|terra|sol>` IDs.
  Required for a new job. Gemini accepts only `neon` (`gemini-4-neon`)
  , `carbon` (`gemini-4-carbon`) and `opus-5.5` (`claude-opus-5-5`, Claude Opus 5.5
  through Antigravity); plain `opus` means the current Opus and is refused for Gemini; other Gemini model names are rejected. Z.AI
  accepts only `glm-5.2`; no other Z.AI models are surfaced.
- `--profile <name>`: Pass a Codex configuration profile.
- `--account <name>`: Gemini only. Run on this account of the Antigravity
  account pool and no other, automatic or manual. Its stops are recorded so
  unpinned jobs route round it; nothing is substituted, and when it has no room
  the job stops with `metadata.usage_scope: "account"`. An account the pool does
  not have is usage exit `2`.
- `--keep-terminal-env`: Keep inherited terminal-control variables for a deliberate
  need. The default strips them from every target process, including resumes and
  capacity retries. The override is recorded in job/result metadata. See
  [the terminal environment policy](TERMINAL_ENV.md) for the complete variable list.
- Machine `path_prepend` (`<user config dir>/peeragent/config.json`, optional,
  off when absent; `PEERAGENT_CONFIG` overrides the path and `PEERAGENT_CONFIG=off`
  disables it): when `path_prepend` names one or more absolute directories,
  peeragent prepends them to `PATH` (and sets `PEERAGENT_PATH_PREPEND`) for every
  target execution, passes `-c allow_login_shell=false` to Codex, and sets
  `CLAUDE_ENV_FILE` for Claude on Unix so login-shell profiles do not shadow the
  configured shims. Malformed config or non-absolute entries fail before launch
  with exit `2`.
- `--allow-concurrent-session`: Permit concurrent jobs in one agent session.
  Without it, a resume with a live running job is `refused` with usage exit `2`;
  the summary names that job by its folder, start and the end of its id. Terminal jobs and exited
  recorded processes do not block. The short check/start lock covers concurrent
  resumed launches; the override also bypasses an interrupted launcher's lock.
- `--if-idle`, with `--resume`: also refuse a session whose last turn is parked.
  A plain resume by hand takes a parked turn over; a launcher that hands a new
  task to an earlier session passes this, so that it never takes over a turn of
  other work, and starts a new conversation when refused.
- A launch that starts nothing answers `"status": "refused"` with a nonzero
  exit, has no `job_id`, and spells out no other job's id in its text, so that
  nobody takes that one for the job he launched.
- `--resume <job-id|agent-session>` accepts a peeragent job ID or an agent session ID
  known to peeragent. A job ID selects that job's recorded session, agent, model,
  account and directory. Conflicting `--agent` or `--model` values are refused.
  A session ID uses the latest job's model unless you supply `--model`. Use
  `--agent` to distinguish sessions shared by multiple agents. Unknown IDs and
  jobs without a usable session exit 2 before launch, even with both flags.

  Both forms inherit the latest effort unless overridden with `--effort`. Resumes use full access unless you pass `--sandbox`. Use `--cwd` to change the
  working directory, for example when the original worktree was removed.
- `--cwd <path>`: Set the repository root, overriding the indexed job or session
  directory. Paths resolve to absolute paths before target invocation. If a job
  read finds no local job there, an indexed job location is used and
  `metadata.lookup_warning` names both folders.
- `--prompt-file <path>`: Read task text from a file.
- `--json`: Emit JSON output. This is the default.
- `--text`: Emit human-readable text output; this flag takes no value.
- `--jobs [--cwd DIR] [--all]`: List jobs, with the scope and format below.
- `--version`: Print the running binary version.
- `--status <job-id>`: Inspect an async job.
- `--result <job-id>`: Fetch an async job's current or terminal result.
- `--wait <job-id>`: Stay attached until an async job has a terminal result,
  making it suitable for native host process monitors. Exits `5` when the job
  ended with messages to it unread.
- `--resume-unread <job-id> [--cwd DIR] [launch flags]`: Resume a finished
  job's session as an async job whose prompt is the messages it never read.
  For a parked turn this spends its one resume immediately and retains its
  report requirement. The jobs it waited for continue independently. A canceled
  turn or a parked turn already superseded needs a new explicit decision.
- `--cancel <job-id>`: Cancel an async job by marking terminal state. On Unix,
  it sends SIGTERM to the async process group, then sends SIGKILL after a
  5-second grace period when the group is still running. On Windows, it asks the
  worker to stop, then ends the worker's Job Object after the same grace period.

## Turns

A job is one turn of an agent session. A turn ends in one of six kinds, sealed
into `turn_end` with the result: `suspended` (it parked on jobs it waits on),
`finished` (it handed back, with the report it declared when it did),
`unfinished` (its agent exited normally but handed back no report of the kind
its launch declared with `--returns`, or left heavy jobs it submitted still
running; `turn_end.reason` says which, and a report it did hand back is kept),
`canceled`, `limited` (a usage, capacity, output or sign-in stop) or `failed`. A follower
acts on the kind alone; no report text is parsed.

```text
peeragent park <handle>... [--first | --all] [--optional <handle>]...
peeragent park --job <job-id> <handle>...
peeragent finish --report <file>
peeragent wait <job-id> [--cwd DIR] [--fresh-in DIR] [--json | --text]
peeragent wait --parked
peeragent job <job-id> [--cwd DIR] [--json | --text]
peeragent list (--session S | --checkout DIR | --parked) [--json | --text]
```

- `park`, inside a peer turn, registers the handles the turn waits on in its
  wait set (`wait-set.json`). Handles are heavy's (`heavy:JOB_ID`, a job
  number, `#N`, job id, exit file or `pid:PID`) or wait folders (`wait:FOLDER`),
  mixed freely in one set; any other `kind:` prefix is refused. Each heavy
  handle is checked with heavy before it is kept (`heavy wait --longest 1s
  --json`); a handle heavy does not know is refused, and one that has already
  ended counts at once. On Linux, `park` reads `client_scope` from heavy's
  answer and refuses any handle whose live client sits in the parking turn's own
  scope (saying to submit with `heavy --detach`, or to wait inside the turn if
  heavy runs the command directly); handles with their own scope or no reported
  `client_scope` park as usual. For `wait:FOLDER`, peeragent knows only two
  files: `wait.json` (which must exist with a valid `revision` as the turn
  parks, and unless `<revision>/result` is already settled must declare a live
  outside `writer` — `{"kind":"service","unit":"..."}`,
  `{"kind":"heavy","handle":"..."}`, or `{"kind":"process","pid":N}` outside
  the parking turn's scope and process tree) and `<revision>/result`; a settled
  result (`true`, `never`, `limit`) for the current revision counts as ended,
  while `withdrawn` resumes nobody. If a parked folder's declared writer dies,
  stops, or ends without writing a settled result, the follower wakes the turn
  at once.
  Members are required unless named with `--optional`. By default, a set of
  required handles wakes at the first failure — a heavy job whose command ended
  other than `0` or that was lost, or a `wait:FOLDER` member with `"never"` —
  and otherwise when every required member has ended. A heavy job somebody
  cancelled or replaced (`state: "cancelled"`, not lost) is not a failure: it
  counts as ended and the rest of the set goes on. When an early failure wakes
  the turn while other handles are still open, those jobs keep running without
  being cancelled, and the resume prompt names what failed with its lines, what
  is still open by handle, and the one `peeragent park ...` command that parks
  on the open handles again. `--all` waits until every required member has
  ended even after a failure; `--first` makes the whole set wake at its first
  member's end. Parking again adds to the set. The turn
  then ends; its worker seals the set into `turn_end` with the result.
- The sealed end lists in `turn_end.unwatched` the live heavy jobs the turn
  submitted that its set leaves out, in any state that has not ended.
  `turn_end.live_unknown: true` means heavy is installed and did not answer
  within ten seconds, so an empty list says nothing; it does not change the
  kind. Nothing resumes or cancels on them; the
  follower adds one with `park --job <job-id> <handle>` while the turn is
  unresumed, or leaves it.
- `finish --report <file>`, inside a peer turn, keeps the report's text (at most
  256 KiB) in `report.json`, of the kind the launch declared with `--returns`
  (`report` when it declared none), and drops any wait set: a turn either parks
  or finishes. The report stays readable after its file and folder are removed.
- A job launched asynchronously with a declared report (`--returns KIND`) is
  followed on Linux (when a systemd user manager is available and neither
  `PEERAGENT_SCOPE=off` nor `PEERAGENT_FOLLOWER_SERVICE=off` is set) by a
  transient user service named `peeragent-follow-<job-id>.service` in
  `peerworkers.slice`, from its launch to its hand-off, outliving any session
  restart (`metadata.follower_unit` and `job.follower_unit`). Once that service
  has waited 45 seconds in one place, on a running turn or on a wait set, it
  leaves a note in `<state>/followers/<job-id>.json` and exits, and the one
  service `peeragent-followers.service` waits for all such jobs, with one
  `heavy wait` for all their heavy members. It resumes nothing itself: when a
  turn ends or a wait set settles, it starts the job's own service again with
  the environment of the job's launch, and that service takes the note back and
  goes on. The shared service restarts by itself, and the notes outlive it. A
  job counts as followed while its note stands and the shared service lives.
  The unit executes
  the stable release link (such as `current/peeragent` beside `releases/`), and
  between wait slices (and while awaiting a running turn) re-executes itself in
  place whenever that link moves to a newer binary, so parked turns adopt new
  releases without restarting the unit or losing or doubling a wake. The service
  restarts after an unexpected process death. A refused launch or missing
  checkout needs intervention. Without a user manager the launch warns to run
  `peeragent wait <job-id>`. After a reboot or user manager shutdown, use
  `peeragent list --parked` and `peeragent wait --parked`.
- `wait <job-id>` follows a job to its hand-off. While a job's follower user
  service is active (and `--fresh-in` is not passed), `wait <job-id>` only
  listens for turn transitions and prints the hand-off when reached, without
  starting heavy waits, recording itself as a follower, or claiming resumes;
  starting `wait <job-id>` by hand beside it changes nothing. Without an active
  service, `wait` acts as the follower directly. When a turn ends suspended, the
  follower waits on its heavy members with `heavy wait` and on its `wait:FOLDER`
  members until their `wait.json` current revision has a non-withdrawn result
  (waking at the first required failure or when all required members end by
  default, when every required member ends with `--all`, or at the first end
  with `--first`). If
  heavy refuses the set, the follower checks each handle separately. Only a
  handle refused with `not_found` or `wait_refused` counts as lost. A scheduler
  outage leaves the wait active. Before `resumeTurn` claims the one resume
  under the turn's lock, the follower re-reads each `wait:FOLDER` member's
  `wait.json` revision and `<revision>/result`: an older or withdrawn result is
  passed over and the turn stays parked. This includes settled optional answers.
  Publishers replace whole files atomically and withdraw a settled result before
  changing the revision. On Unix they take an exclusive flock on the old result
  before replacing it. The follower holds a shared lock through claim publication.
  An incomplete result is pending. A wait whose `wait.json` says `"state":
  "withdrawn"` stops counting, before or after the turn parked, and the rest go
  on; with none left the turn is resumed once and told so. A required wait folder
  that cannot be read also resumes the turn once, which hears which one it is and
  what was still open. Where the session cannot be resumed at all, the follower
  ends with exit 4 and tells the launcher, once a turn.
  When the set settles, the follower
  resumes the session once with a prompt holding each member's lines, each
  optional member's state, a line to read its inbox first, and a line that where
  two messages disagree the later one holds, and follows the new job. The resume
  is claimed in `resume.json` with the new job's id, published atomically under the job lock before
  that job is created or spawned: any number of followers resume a turn once. A
  claim whose claimer is gone (by its recorded boot, PID and start identity) is
  taken over: a claimed job created but never started is started, and a claim
  whose job was never created is cleared and claimed again. A canceled follower
  or temporary launch failure releases the claim for the same recovery.
  A permanent refusal stays visible in `list --parked` with its reason in
  `resume.failed`. Following that turn reports the refusal without retrying.
  A Codex resume retries a
  usage or capacity stop up to the suspended job's `--retry-capacity`, or 3.
  A resume that failed before its agent ran a tool or wrote a word
  (`metadata.before_work: true`) is tried again with the same prompt and
  session, up to three times after 30 seconds, one minute and two minutes. Each
  try is a new job, claimed in the failed job's `resume.json`, so any number of
  followers try it once. This holds for Codex and Antigravity. A policy refusal
  and a resume that moved to another account are not tried again.
  Exits `0` when the last turn finished, `1` when it ended unfinished, failed, was canceled or
  was limited, and `4` when a resume could not start. Progress goes to stderr;
  the hand-off's result (with `turn_end`) to stdout.
- A suspended turn whose folder no longer exists is refused with exit `4`;
  `--fresh-in DIR` continues it as a new conversation in DIR, with the task its
  session began with, the commit and branch its work began at, each member's
  answer, and the session's unread mail as pending messages (`origin` names the
  job it continues).
- Resuming a suspended turn's session by hand (foreground or `--async`) writes
  the turn's resume claim (`resume.json`, marked `"manual": true`) under the
  session launch lock before its job folder exists, so `wait` follows the hand
  resume and `list --parked` drops the turn once the job starts. If a launch
  fails before its job folder exists, the claim is cleared and the turn stays
  parked; once the folder exists, the claim keeps naming it. A manual resume
  replaces a failed claim and refuses when another claim already names a
  different job (`--allow-concurrent-session`
  launches without modifying that claim). Older suspended turns whose session
  went on without a claim still resolve through `continued_by` until no
  pre-claim parked turn remains.
- `--cancel <job-id> ["why"]` on a parked turn nobody has resumed ends it: under
  the turn's lock, `turn_end.kind` becomes `canceled` with the reason, and a
  spent claim in `resume.json` keeps every follower from resuming it. The
  answer's `status` is `cancelled` and `pending_heavy_steps` names the heavy
  jobs it leaves running. The session can still be resumed by hand. A resume
  that failed before its turn began and would be tried again is ended the same
  way.
- **Any id of a job reaches its newest turn.** `tell` and `--cancel` walk the
  resume claims from the id given. `tell` names the turn reached on stderr;
  `--cancel` answers for that turn, with `metadata.job_id` its id and
  `metadata.lookup_warning` saying so. If the newest turn has already ended,
  `--cancel` answers with its result, exit `0`, and the warning "nothing was
  canceled". A resume claimed but not created yet is waited for up to 30
  seconds; past that `--cancel` exits `1` naming both ids, and `tell` leaves
  the message where the resume picks it up. `--wait`, `--wait-any`, `--status`
  and `--result` still read exactly the turn they are given.
- A parked turn nobody has resumed carries `followers` in `job`, `list` and
  `--jobs` rows: each living follower on it as `{pid, session, unit, since}`
  (`unit` set for a per-job user service), an empty list when none is noted.
  A failed claim or a claim still awaiting a worker keeps this field. Batched
  status reports `resumed_by` once a worker registers or the child ends.
  Followers of releases before v0.42.11 leave no note, so an empty list is not
  proof that nobody follows. `waits_on` lists its wait set beside it. A second
  follower waits for as long as the first lives.
- `wait --parked` follows every suspended turn no follower has resumed yet.
- `job <job-id>` reads one job by id: its result (the final message once it
  ended) with `turn_end`, the live `wait_set` and `report` while it runs,
  `resume` (the claim) and `resume_of`.
- `list --session S` lists a session's jobs oldest first wherever each ran,
  with each row's `turn_end` kind and `resumed_by`; `--checkout DIR` one
  checkout's jobs; `--parked` the open suspended turns. The session listing
  reads `index/session-jobs/`, which holds every job of a session that began
  after it existed; an older session is completed there once from the full
  index the first time it is read.

### Scoped job queries

`peeragent list [--repo DIR] [--checkout DIR]... [--record-root DIR]...
[--session S] [--snapshot | --live] [--active] [--since DUR] [--envelope]`
answers one scoped question. It takes no job lock, acknowledges no mail,
clears no claim, promotes no archive and repairs nothing, under either index
protocol; inside a job its unread notice is read the same way. An action
(wait, cancel, resume, pool allocation, removal) rechecks its own facts when it
acts: a listed absence grants nothing.

- Scope. `--repo DIR` resolves the repository once (Git's common directory)
  and spans its main checkout, its live linked worktrees and the linked
  checkouts recorded before their removal; each `--checkout` adds that exact
  checkout, inside Git or not; each `--record-root` adds one job store folder.
  Without `--repo` nothing widens to live siblings. `--session S` filters to
  the session inside those limits, and alone searches where the session's
  recorded jobs ran. A checkout's stores are its durable records, Git-admin
  and local `.peeragent/jobs` folders.
- Source. `--snapshot` reads the published index, dated, and checks every
  running candidate's recorded worker identity now (`worker`: `alive`, `lost`,
  `unknown`, `starting`, `abandoned_start`, `terminal_unpublished`): a lost
  worker is checked against the record's own `job.json` and `result.json`, or
  the archived result when its folder is gone, before it is called lost. On a
  root still serving the file protocol the snapshot is a labeled physical scan.
  `--live --active` inspects index candidates and every directory name in the
  requested stores the index does not hold as settled, leaving settled history
  unopened. `--live` discovers every requested store physically, including
  jobs the index lacks, and reads current progress.
- Filters. `--active` keeps running, pending, unresolved and suspended turns
  with no successor, at any age. `--since DUR` (`48h`, `2d`) keeps terminal
  rows ending at or after the cutoff by finish, then last event, then start;
  active rows are kept whatever their age.
- Reply. `--repo` implies `--envelope`; several checkouts or record roots need
  it. The envelope is one object even with no rows: `schema`
  (`peeragent.jobs/1`), `source` (`index`, `active` or `physical`),
  `protocol`, `scope`, `observed_at`, `coverage` (roots examined, missing and
  inaccessible, unresolved membership, whether the index and the physical
  enumeration completed, limitations and counts), typed `errors` and `rows`.
  Rows keep the listing fields and add `checkout`, `source`, `worker`,
  `indexed_at`, `observed_at`, `busy`, `stale_lock` with `repair_command`, and
  `record_dir`: the absolute folder on physical rows, null with
  `record_dir_reason` otherwise. Without the envelope rows are JSON lines and
  the coverage line goes to stderr. Incomplete coverage exits 3 after printing.
- A job folder is read between two readings of its revision (written by every
  job critical section into `lock.guard` at offset one) and owner file. A live
  or uncertain owner or an intervening writer leaves the row `busy` with its
  mailbox, claim and turn unresolved; an owner a dead process left is
  `stale_lock`, read for its atomic facts only, and cleared only by
  `peeragent catalog repair JOB`.

### Job store and maintenance

A state root serves the file store directly: primary records (`records/`,
`index/jobs`, `index/results`, `index/sessions`) and working indexes
(`index/running`, `index/parked`, `index/session-jobs`, `index/keys`).
`peeragent catalog repair JOB` clears a stale dead owner's lock, settles a
lost worker and republishes the job's index entry; `peeragent catalog repair
JOB --abandoned-start` and `peeragent catalog forget JOB...` handle explicit
record maintenance (`peeragent catalog --help`).

### Starting and settling a worker

A launch records a launch attempt (`attempt`) and the identity of the process
starting it (`starter`) in the job's first `job.json`. The worker is registered
by a conditional write under the job lock, both by the child itself before it
runs the agent (`--job-run ID --job-attempt A`) and by the parent once it has
the child's PID: only the job's current attempt is accepted, before any
terminal result and with no other worker registered; the same worker
registering twice is accepted. A child of a failed, abandoned or superseded
attempt exits without running. A start whose executable or spawn fails is
sealed `failed` with the cause. A running job with no registered worker whose
starter is provably gone is an abandoned start, sealed `interrupted`
(`stop_reason: launch_abandoned`) by the next reconciling writer; an unknown
starter (an older record) is never settled by age. A claimed resume's
unstarted job stays with its follower, whose short-lived starter reserves a
fresh attempt under `resume-start.lock`.

Every path that commits a terminal winner (finish, cancellation, worker
reconciliation, a result kept after its folder vanished) takes the job lock and
then the result guard `index/result-locks/<first byte of SHA-256(id)>`, the
guard alone where the folder is gone; a terminal result already archived wins.

`peeragent catalog repair JOB --abandoned-start` settles, after inspection, a
running job no worker ever registered for (no identity, no pid, no result, an
unrecorded or dead starter). `peeragent catalog forget JOB...` removes settled
jobs' folders and every index entry naming them, refusing running and parked
jobs.

A launch takes `--key <key>`, the caller's key for one intended turn: a launch
under a key that already started a job whose record still exists returns that
job (`key_reused: true`) and starts no second turn. `--returns <kind>` declares
the kind of report the turn hands back with `finish`. Every launch's result
names `metadata.wait_command`, `peeragent wait <job-id>`, and the async launch
prints it to stderr.

## Job Messages

```text
peeragent say ["<text>"] [--prompt-file <path>]
peeragent tell <job-id> [--cwd DIR] ['<text>'] [--prompt-file <path>]
peeragent inbox
peeragent messages <job-id> [--cwd DIR] [--json | --text]
```

`PEERAGENT_JOB_ID` and `PEERAGENT_JOB_DIR` identify the current job. Every target
receives them; inherited terminal addresses remain stripped by default. `say`
and `inbox` use that identity. `tell` uses the normal job index/explicit `--cwd`.
Messages use literal argv, never shell evaluation. Use `--` before literal text
beginning with a dash. Commands inside a job first announce unread entries on
stderr, preserving machine-readable stdout. `inbox` emits unread `{time, from,
text}` entries as JSONL and marks them read under the same lock as `tell`.
On a finished job with a recorded agent session, `tell` queues the message as
unread for the session's next `--resume`; finished jobs with no session reject
`tell`. `say` uses a captured Claude
Code native inbox or a parent peer job's mailbox, preserving its fixed origin
label. It never submits terminal input. Unsupported or ambiguous launchers and
failed transports retain the question as `queued` in the job's result
conversation, with an explicit receipt and no automatic retry. Native socket
submission has no acceptance/read acknowledgement.

`messages` prints both mailbox directions, timestamped and ordered oldest first,
without acknowledging or consuming inbox replies. Default output is text;
`--json` prints JSON Lines, one object per message. Outbound outcome updates are
collapsed by message ID to their latest state. A removed worktree may retain
conversation history in its full terminal archive; compact indexed metadata has
no mailbox history. `say` accepts at most 2,000 Unicode characters and three
native delivery attempts per five minutes. Rate-limit refusal names the exact
UTC time the next send is allowed; the limit itself is unchanged.

The standard prompt includes these instructions for checking and sending messages:

Use `peeragent say` only to ask a question you can't settle yourself, never for status or progress updates.
Your final handback carries the final status, so don't repeat it in a message.
After asking a question, watch your inbox for the answer: run `peeragent inbox` every few minutes, between steps,
until it arrives, and keep doing independent work meanwhile.

`--no-preamble` persists in the execution spec and suppresses the whole standard
execution/messaging preamble. Resumed prompts append unread entries from prior
jobs for that agent/session after the given prompt, marked as messages from the
orchestrator; capacity continuations include their own unread
inbox. These entries are reserved by their attempt and hidden from inbox output,
unread notices and status counts while the target runs. Target output and a
non-capacity outcome mark them read; startup failure, cancellation, interruption and capacity/login
refusal release them to unread. Later arrivals remain independently readable.
A dead worker's unresolved reservations are released on the next mailbox read;
a terminal acceptance record instead commits them read. Directory aliases are
deduplicated by job ID.

`tell` confirms persisted delivery, for example:
`delivered to job <id> (<agent>, <status>); unread 3, oldest 2h14m; the job reads its inbox between long steps`.
Delivery does not mean the job has read the reply. The count and oldest unread
age come from the delivery lock; the job may read the reply immediately afterward.
Status and job listings expose `oldest_unread_at` and `oldest_unread_age` alongside
`inbox_unread` (in metadata for single-job results). Text includes the age and
context when replies remain unread. Ages use whole seconds below a minute,
then whole minutes; future timestamps display `0s`. Missing timestamps display
`unknown`; an empty inbox has no oldest-unread fields. Entries reserved for a
running prompt are excluded until their reservation is released.

New jobs record `messaging_enabled` in `job.json`. For older jobs without that
field, a saved messaging preamble or an outbound `say` entry proves messaging
support. Controls report `messaging_enabled: true` and `messaging_source` as
`inferred from prompt` or `inferred from outbox`, and show that source in text
and delivery confirmations. Explicit recorded flags remain authoritative.
Only jobs with neither evidence source get the pre-messaging warning; delivery
still succeeds and replies are carried on `--resume`. `--no-preamble` jobs get
a specific missing-preamble warning. Saving a legacy job's lifecycle preserves
an absent marker so later controls can still infer support from evidence.

Single-job status adds `metadata.inbox_unread`, `metadata.outbox_sent`, and
optional `metadata.last_message_at`; multi-job records carry the same fields
at the top level. Times are UTC RFC3339 with fractional seconds. Results add
`conversation` after `details`: entries ordered by `time`, with `direction`
(`inbox`/`outbox`), `from`, `text`, and outbound `status`/optional `reason`.
Text results put the conversation after the agent message. See
[Messaging](MESSAGING.md) for the fixed header, limits and platform behavior.

## Result JSON

The default result is JSON:

```json
{
  "job_id": "job-id",
  "status": "success",
  "summary": "Claude implementation completed",
  "final_message": "Claude implementation completed",
  "changed_files": [],
  "verification": [],
  "details": "stdout:\n...",
  "metadata": {
    "cwd": "/repo",
    "agent": "claude",
    "access": "default",
    "profile": "",
    "effort": "xhigh",
    "model": "sonnet",
    "agent_session": "session-id",
    "exit_code": 0,
    "job_id": "job-id",
    "log_path": "/repo/.peeragent/runs/..."
  }
}
```

`final_message` is the job's complete final agent message as a plain string,
never trimmed, so scripts can read the handback without parsing `details`.
`summary` keeps its 600-character preview and `details` keeps its
`stdout:`/`stderr:` shape. `final_message` is `null` while a job runs (until
the target reports its final message), after a failed or resumable stop, and when the target produced no agent message, such as a
failure that printed only diagnostics. A failed job keeps its last agent
message in `details` and leaves `final_message` null. Its summary names the stop
cause rather than being overwritten by an interim message. `--result`, `--wait` and blocking calls fill it in; launch and
`--status` results carry `null`. Text output already shows the message under
details, so it adds no separate section.

A Gemini job on the account pool adds `metadata.account` (the account that
served its last attempt), `metadata.session_account` (the account
`metadata.agent_session` was opened on, where a `--resume` goes),
`metadata.attempts` (each attempt's `account`, `agent_session`, `outcome`,
`message`, `before_work`, `resets_at`, `started_at` and `finished_at`) and, on a
stop the pool decided, `metadata.usage_scope` (`pool` or `account`), with the
pool's own words in `summary`. A running job's `--status` shows the account it
is on. `usage_resets_at` is rounded up to the second.

When Claude Code passes through a peeragent gateway quota refusal in its
JSON error result, the job stops as `usage_limited`. `metadata.usage_scope`
identifies the `pool` or pinned `account`. `metadata.usage_group` identifies
shared Claude capacity (`claude`) or the affected model family (for example
`fable`).

A finished Claude job whose JSON result includes token usage carries it in
`metadata.usage` (`input_tokens`, `cache_creation_input_tokens`,
`cache_read_input_tokens`, and `output_tokens`), and keeps Claude's raw JSON
result in the job folder at `metadata.agent_log_path` (`claude-<n>.log`).

When available, `metadata.agent_session` contains the target-agent session id
that can be passed back with `--resume`. Every CLI launch, including blocking
and resumed calls, carries top-level `job_id` and matching `metadata.job_id`, and persists tracked job state.
Single-job status and results mirror the same ID, including older stored results.
`--wait` JSON stdout contains exactly one document: the terminal result. It never
prints intermediate status; diagnostics and unread-message notices use stderr.
Text results print `Job: <job-id>` on its own line, with a `peeragent --wait`
command while running; blocking text calls also print the ID to stderr before waiting.

A finished job with messages addressed to it that it never read carries
top-level `inbox_unread` and `oldest_unread_age`, and its summary's first line
reads `UNREAD: N messages to this job were never read (oldest AGE); its result
may ignore them.` followed by the `peeragent --resume-unread <job-id>` command.
`inbox_unread` is present on every job result (`0` when none are unread).

### Job scopes, memory containment and failure causes

On Linux with a systemd user service manager, each peer attempt runs in its own
transient scope `peeragent-<job>-<n>.scope` under the shared `peeragent.slice`
with `OOMPolicy=continue` and no per-job throttle or ceiling. Before starting
the attempt, the worker records `scope` and `memory_guard` in `job.json` under
the job lock. At every attempt end (finished, suspended, failed, limited, or
interrupted), before an account pool starts a next attempt, on `--cancel` from
another process (after signaling the worker's group), and when dead-worker
reconciliation seals a job, the recorded scope is stopped (SIGTERM, then SIGKILL
after its short grace) and awaited. Peeragent's own worker processes move into
`peeragent-worker-<job>.scope` under sibling `peerworkers.slice` before launch
returns; a failed move refuses the launch (`failure: "scope_unavailable"`) only
when the launcher itself sits inside `peeragent.slice`.

When `peeragent.slice` has no configured memory ceiling, the worker applies a
runtime-only default for the current login (`min(14 GiB, 45% of RAM)` with swap
`min(4 GiB, 15% of RAM)`); a ceiling already set on the slice is never changed.
The worker watches the attempt scope's cgroup `oom_kill` counter: each rise
writes one notice line to the turn's inbox and is counted in the final attempt's
`metadata.memory` (`{total_gib, peak_gib, oom_kills}`). Processes still inside
the scope when the attempt ended are listed in `metadata.left_running`, and the
active containment mode is recorded in `metadata.memory_guard`.

- `PEERAGENT_SCOPE`: `required` (default when Linux systemd tools and a user bus
  are present), `best-effort` (fall back unbounded if the launch probe fails),
  or `off` (run without scope containment). When no systemd user manager exists
  (non-Linux, missing tools, or no user bus), jobs run unbounded and record why
  in `metadata.memory_guard`.
- `failure: "memory_limit"` (exit `137`): the final attempt exited non-zero
  after one or more OOM kills in its own scope. A clean exit (`0`) preserves the
  agent's own outcome while keeping `metadata.memory.oom_kills`.
- `failure: "local_stall"`: an Antigravity turn's alive ping went unanswered
  while its own scope reported `>= 25%` memory or CPU "full" pressure over the
  last minute (`avg60`), and it remained unanswered after one stall extension;
  the scope is stopped to free memory. Also a request before the prompt that
  stayed unanswered after its one extension on a machine under pressure: agy may
  send nothing for 10 minutes while such a request waits, and 2 more when its
  scope's pressure, or the machine's CPU, memory or IO "some" pressure, is
  `>= 25%` over the last minute.
- `failure: "scope_unavailable"`: a user service manager was present under
  `PEERAGENT_SCOPE=required`, but either the launch probe failed for 30 seconds
  before starting the agent or moving a child worker out of `peeragent.slice`
  failed.

`status` values:

- `success`: Target completed successfully.
- `failed`: Target or wrapper failed.
- `not_found`: No job under the searched folder and no indexed location; lookup exit `4`.
- `blocked`: Reserved for explicit target-reported blockers.
- `running`: Async job started or is still running, including capacity backoff.
- `capacity_exhausted`: Codex reported “Selected model is at capacity”; terminal
  after the optional retry budget, or immediately when no retry/session is available.
  `metadata.agent_session` carries the resumable conversation when known.
  `metadata.capacity_retries` records additional attempts actually made.
- `usage_limited`: Codex hit its usage limit, or Antigravity its subscription
  quota; terminal, with no automatic retry. The summary and `failure_reason`
  preserve the exact provider message and retry time when present, including
  when the limit occurs after a capacity retry. When the provider gives a
  duration (Antigravity's "Resets in 131h5m8s"), `metadata.usage_resets_at` is
  the reset time (RFC 3339, UTC) and the summary ends with it. An Antigravity
  quota stop always carries `metadata.usage_resets_at`: its reset timestamp,
  reset delay, retry delay or "Resets in" duration, from the turn, agy's
  stderr or agy's log, and one hour after the stop when none names it. With an
  account pool a quota stop moves the job to another account instead; the job
  ends `usage_limited` with `metadata.usage_scope: "pool"` only when every
  enabled automatic account is spent for the model's quota group, and
  `metadata.usage_resets_at` is then the earliest time any of them takes it
  again (the later of its hold and its cooldown). A job pinned with `--account`
  ends with `usage_scope: "account"`. Its reset time still describes the
  provider's automatic pool for that group. A ready replacement means now,
  even if the pin prevents switching. An attempt's `resets_at` uses the
  same rule. Individual account holds remain in effect for routing.
- `output_limit`: Codex stopped at `max_output_tokens`; terminal unless the shared
  retry budget permits its one immediate continuation. Session and resume command
  are reported as described below.
- `auth_required`: Codex reported a revoked or invalidated login. Terminal
  unless the shared async retry budget permits its one immediate continuation
  using the current login. The conversation remains resumable when known. With
  an Antigravity account pool it means every account not spent for the model
  needs signing in again (or verifying with Google); the summary names them
  and the `peeragent agy-pool login NAME` to run, with `metadata.usage_scope`.
- `interrupted`: The recorded worker is gone, belongs to a prior boot, or its
  PID belongs to a different process; or Codex could not record rollout items
  because its thread was not found, with no structured terminal outcome. Preserve the session and
  resume manually; this status is never retried automatically.
- `cancelled`: Async job was cancelled.

Failed results expose `failure_reason`: the last provider error event's message,
or the wrapper failure summary when no provider message is available. A bare
`turn.failed` retains the preceding error and classification. Single-job status,
job listings, archives and the compact index retain this reason.

A structured Codex cybersecurity refusal remains `failed`, with
`failure: policy_refusal`. Its summary explicitly names OpenAI's safety filter
and warns that resuming this session is likely to fail the same way; use a fresh
session for unrelated steps. `metadata.stop_reason` is the stable value
`provider_safety_filter`, and `metadata.stop_message` preserves the exact provider
message. Worker-loss recovery uses `metadata.stop_reason: worker_interrupted`. Single-job status and job listings also expose
this classification. An explicit structured terminal outcome takes precedence
over stderr diagnostics, including rollout-recording errors.

## Text Result

Text output starts with:

```text
Alt Subagent: <status>
```

It includes summary, changed files, verification, details, and metadata sections
when available.

## Working Directory

The default working directory for new tasks is the current host directory.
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

The working
directory recorded in metadata and the index remains the target directory.

Job controls without `--cwd` first look up the job id in the per-user index.
Resume without `--cwd` first looks up the agent/session pair recorded at the
last result, including blocking and failed results. Missing entries fall back
to the current directory, preserving access to older repository-local jobs.
Index read errors explain the `--cwd` override; index write errors report
`metadata.index_warning` and allow execution to continue. An explicit `--cwd`
is searched first; if the job is absent and indexed elsewhere, the indexed folder
is used with `metadata.lookup_warning` naming both paths. Final result JSON is also archived under `index/results/` for
14 days. `--result`, `--wait`, single-job `--status`, and `--cancel` use this copy
when repository job metadata is absent, including after the worktree is removed.
Archives expire after 14 days; every archive write prunes older snapshots.
Prompt files and raw log files are not copied, and repository job folders keep
their existing lifetime. Jobs with neither a retained snapshot nor indexed metadata need their original
files. When full result archives are unavailable, `--status` and `--result`
return the compact indexed summary with `metadata.indexed_only: true` and an
explicit `metadata.index_warning`; full message/details are absent.
`metadata.started_at` and `metadata.finished_at` carry retained times.
A job that finishes after its worktree was removed (a builder that removes its
own worktree) writes its final result straight to the index and archive, never
recreating the removed folder, so `--wait`, `--result` and `--status` return
its real result, final message and exit code. While its folder is gone, an
indexed job last known running is still running only while its recorded worker
is proven alive, and `--wait` keeps waiting on it; one whose worker is gone or
was never recorded ended with its folder, and `--wait` and `--result` report
that no result was kept, with exit `6`. To resume in a replacement worktree, pass its existing
path with `--cwd`; saved model, effort and access mode still apply. A resume whose folder
differs from the session's latest job's folder opens its prompt by naming the
new working folder and the old one, since a resumed session can keep its tools
in the folder it last worked in. Indexed-only records are
excluded from live-writer checks and old-mailbox carryover, so reads and resume
do not recreate removed worktrees. Corrupt or unreadable local state is still
an error for one job's reads, and a listing's `read_error` for its row; the
archive never masks it. After index resolution, the selected
folder must match the archived result's directory, comparing
case-insensitively on Windows and default macOS filesystems, and exactly on
Linux. A successful status lookup reports exit code zero regardless of the
archived target exit code; an absent job still reports lookup exit code four.
The target operates in that same checkout. The wrapper does not create a worktree,
clone, or sandbox copy unless explicitly requested.

## Target Invocation

Sandboxed Codex:

```text
codex exec --json --cd <repo> --sandbox workspace-write \
  --model <gpt-6.3-astra|gpt-6.2-<astra|sol>|gpt-6.1-<sol|terra>|gpt-6-<astra|luna|sol>|gpt-5.6-<luna|terra|sol>> \
  -c approval_policy="on-request" -c approvals_reviewer="auto_review" ...
```

Sandboxed Gemini:

```text
agy acp --log-file <job>/agy-acp-<n>.log --sandbox \
  --dangerously-skip-permissions --add-dir <repo>
```

`agy acp` is Antigravity's Agent Client Protocol (ACP) server, spoken to over
its standard streams, one JSON-RPC 2.0 message a line. Peeragent introduces
itself as `peeragent` in `initialize` and refuses an agy older than 1.5.15, whose
ACP server could end a turn while a command the agent awaited still ran. It
opens the session with `session/new` (or resumes it, below), sets mode
`accept-edits`, sets the model and the thinking level from the session's
`model` and `thought_level` options (a value the session does not offer fails
the job before any prompt), and sends the task as one text block in
`session/prompt`, so the prompt never appears in the process list. Message text
and `tool:<title>` events reach `--status` as they stream, the session id is
recorded as soon as the session exists, and the final message is the agent text
after the last tool call. A permission request is allowed once; a question to
the user is cancelled. The prompt's answer ends the turn; closing agy's stdin
then ends agy, and any command it left running. `--sandbox` precedes
`--dangerously-skip-permissions` because agy applies them left to right and
`--sandbox` resets the approval mode. Each attempt's agy log is kept in the job
folder and named by `metadata.agent_log_path`.

How a turn ended is read from the prompt's stop reason, JSON-RPC errors, the
report agy appends to a failed turn as its last message (`⚠ Third-party quota
reached. ... Resets in ...`), agy's log of the attempt (its `agent executor
error` line), and stderr: a quota stop is `usage_limited`; `Authentication
required` (JSON-RPC `-32000`), a 401 or Google's account verification is
`auth_required`; a 429 without a quota reason, a 5xx, a 403 or an overloaded
model is `capacity_exhausted`; `max_tokens` is `output_limit`; anything else is
`failed`. A turn that answered `end_turn` is a stop only when agy's log records
the failure or the answer reports no usage, as agy's failed turns do: an agent
reply that quotes or resembles such an error stays a success. Summaries,
`failure_reason` and `details` never carry an account address, a credential or
a link's query; a verification stop names where the link is (agy's log or the
transcript), and the transcript at `metadata.log_path` is private to the user.
A `--resume` prompt agy refused or never took leaves the replies it carried
unread. Gemini stops resume with `peeragent --agent gemini --resume <session>`.
A request before the prompt that agy leaves unanswered with no output for two
minutes, or a turn in which agy stays silent for five minutes and then gives no
answer when asked, ends `failed` and agy is stopped; a turn itself has no time
limit.

A Gemini job on the Antigravity account pool starts agy on the account's folder:

```text
SSH_CONNECTION="127.0.0.1 0 127.0.0.1 0" \
agy acp --gemini-dir <pool>/accounts/<name> --app-data-dir antigravity-acp \
  --log-file <job>/agy-acp-<n>.log [--sandbox] --dangerously-skip-permissions --add-dir <repo>
```

`SSH_CONNECTION` is what makes agy 1.5.21 keep a Google sign-in in the folder;
without it agy uses the desktop's keyring account whatever `--gemini-dir` says.
Every start on a pool account also sets `AGY_CLI_DISABLE_AUTO_UPDATE=true` and
drops `GEMINI_API_KEY`, `GOOGLE_API_KEY` and `GOOGLE_APPLICATION_CREDENTIALS`,
which would take precedence over the account's sign-in.

## Antigravity Account Pool

The pool lives in `<user config dir>/peeragent/agy-pool/`
(`PEERAGENT_AGY_POOL_DIR` overrides it): `pool.json` (accounts: name,
priority, enabled, automatic, and the Google account's email agy reported),
`state.json`, `prime.json` (priming records), `pool.sqlite` (current quota,
seven days of detailed history, then hourly samples per account and group,
and the last 500 events), `pool.lock` and `accounts/<name>/`. Folders are 0700 and files 0600.
With no account in it, every Gemini job runs on agy's default sign-in, and so
does a resumed session with no pool account in its job history.

- `add [NAME]` makes a folder, writes `antigravity-acp/settings.json`
  (`{"auth":{"type":"oauth-personal"}}`), links `config` to the user's
  `~/.gemini/config` (a junction on Windows) and signs it in, then registers
  the account (priority after the others unless `--priority`; automatic
  unless `--manual`). Without NAME the account is named by the email agy says
  it signed in as (in its output or its logs under `antigravity-acp/log`): the
  part before the `@` while no other account has that name or that part, else
  the whole address; when agy names none, `account1`, `account2` and so on.
  Adding a Google account the pool already has changes nothing, and a failed
  sign-in adds nothing. The email stays in the pool's files; job results name
  only the account. `login NAME` signs an account in again. Sign-in runs
  `agy acp --gemini-dir DIR --app-data-dir antigravity-acp --login` with
  `SSH_CONNECTION` set and no display: peeragent prints Google's link, opens
  it in the browser unless `--no-browser` or there is no display, reads the
  code that page shows, or the whole address of the page Google lands on,
  trimmed, and passes it to agy through a pipe. A code typed on a terminal shows
  while it is pasted and is erased once Enter sends it, where the terminal can.
  agy's own output is never shown: it can carry the code or a credential. agy
  runs in a group of its own: when Google refuses the code it is stopped and the
  command offers a fresh link, up to three in one run; with no code within ten
  minutes it is stopped and the sign-in fails. A finished sign-in clears the account's sign-in and verification
  flags and runs `test`. An account enters `pool.json` together with its
  state, and `status` reads both from one update.
- `test NAME` starts agy on the account and opens a session with no model
  prompt, proving the sign-in without spending quota, and reads the account's
  quota with `/usage` on that session before it stops (as does the test that ends a sign-in
  or an add, and the page's Test button), whatever the probe bound says, and
  stamps it as a probe would. It prints `Tested NAME: signed in and working.`
  with the limits it read ("Gemini: weekly 85%, 5-hour 83%. Claude/GPT:
  weekly 30%, 5-hour 0% (back 15:52).": a held group says when it is back,
  and a full limit says "not started: begins at first use" in place of its
  reset, as the page and `status` do, since agy's reset for an unused limit
  is only the read time plus its length);
  exit `1` when it is not signed in.
- `status [--json]` shows each quota group's active account, next scheduled
  priming, and how many accounts are ready, spent, waiting for their slot,
  cooling or waiting for sign-in, and per account its sign-in state, priority,
  each group's state with its time ("waiting for its slot until T" while held),
  its next weekly slot, any priming status or failure, the next reset the pool
  knows, agy's latest quota reading (`quota`: `fraction` left, `reset_at`,
  `read_at`, `source` `job` or `probe`, `stale`, `low`), and the jobs running
  on it. `quota_readable` is false, with `quota_note` saying why, on a host
  that reads no quota.
- `plan [--json] [--compare]` reads `pool.json`, `state.json`, `pool.sqlite` and
  `prime.json` strictly read-only (without opening `pool.lock` or priming
  anything) and prints each quota group's staggered weekly slots and holds
  (`--compare` also prints the hold-minimising grid beside the simulated rule).
- `enable|disable NAME` and `priority NAME N` (lower first among equals).
  `remove NAME --yes` refuses while jobs run on the account, then deletes its
  folder with its sign-in and every conversation in it.
- `serve` runs the pool's page at `http://127.0.0.1:4319/` (`--port`; `--open`
  opens it) and runs the background weekly priming loop whether or not the page
  is open. It listens on 127.0.0.1 only and answers only Host `127.0.0.1`
  or `localhost` at its port; every write needs the CSRF value the page was
  served with in `X-Peeragent-Csrf`, and a foreign `Origin` is refused; it
  sends no CORS headers and a strict content security policy. No response
  carries a credential or a credential's path. `GET /api/pool` is `status
  --json` with the last 40 events (newest first), the sign-ins in flight and
  each account's token spend per quota group (`spend`); the page polls it
  every two seconds while visible, and each poll starts a quota probe of every
  enabled, signed-in account with no job running that is due one. The page
  shows each group's share left with a bar, its reset and the reading's age,
  and the token spend only for a group with no reading. Spend is read offline from the account's own
  conversation stores (`accounts/NAME/antigravity-acp/conversations/*.db`,
  opened read-only; nothing else in the folder is read): input, output and
  cached tokens since the group's last known reset, else over the last day,
  and, when an earlier quota stop and the reset before it are known, the
  tokens used in that window as an estimate of where the account ran out.
  Tokens are a guide only: Google does not say what its quota counts. Each button runs the code
  its command runs: `POST /api/accounts/NAME/{enable,disable,priority,test,remove}`
  (`priority` takes `{"priority": N}`, `remove` `{"confirm": "NAME"}`), and
  sign-in is `POST /api/sign-in` (`{"account": NAME}` to sign in again, `{}`
  to add), `POST /api/sign-in/ID/code` and `POST /api/sign-in/ID/cancel`: the
  server runs the same sign-in as `add` and `login` with a pipe for agy's
  input, opens Google's link in the browser unless `--no-browser`, writes the
  code the page sends and runs `test`; one sign-in at a time per account and
  one add at a time. Neither the code nor the link is logged.
- `GET /t3/quota.json` is T3 Code's HTTP quota source (`version: 1`): one
  account per pool account (`id` its name, `label` `Antigravity · NAME`,
  `providerInstanceId` from the account's `t3_instance` in `pool.json` when
  set) and, per quota group, each of its limits while agy's reading of it
  counts (fresh, the limit not yet refilled): the weekly one as
  `kind: "weekly"` and the 5-hour one as `kind: "session"`, at the share used,
  with `resetsAt` while it is in use; a group held by a stop its reading does
  not explain, or cooling, adds a `kind: "other"` window at
  `usedPercent: 100` with `resetsAt` its return. A group
  agy has not reported has no window.
- `install-service` writes the systemd user unit
  `peeragent-agy-pool.service` (running `serve --no-browser` with this
  shell's `PATH`, and `PEERAGENT_AGY_POOL_DIR` when set), then enables and
  starts it; `--dry-run` prints the unit instead. On Windows and other systems
  without systemd it prints how to start the page.

Desktop notifications (`notify-send`, `osascript` or a Windows toast) tell when
every account is spent for a quota group and when an account needs sign-in or
verification. The process that records the event sends it, once: an event the
recent history already holds, with nothing since that settled it (a job taking
an account in the group; the account signed in), is not told again.
`"notifications_off": true` in `pool.json` stops them.

A job's attempt takes an account that is enabled, automatic (or pinned), not
waiting for sign-in or verification, not cooling, not holding the model's quota
group, and not yet tried by this job. Every Gemini model shares one quota
group, every non-Google model (Opus) the other.

The pool reads each account's quota through agy's own `/usage` command in an
ACP session of an agy it started (never a Google endpoint, never a
credential, never a model call): each quota group's limits, a weekly and a
5-hour one, with the whole percent (or count) left and when each refills, to
the minute. Groups are matched by agy's display name ("Gemini Models";
"Claude and GPT models" is the non-Google group); another group is logged
once and left out, as is a disabled limit or one whose information is
unavailable. An answer that no longer reads is recorded once per agy version
as a `usage_unreadable` event, and the pool then learns limits from its jobs'
stops.
Each reading is kept with when it was read and whether from a job's agy or a
probe; a reading taken before the newest a group has seen is dropped,
whatever order they arrive in, and a reading from before a reset never holds
after it. A job's agy is read on a session of its own beside the job's, at
most once a minute per account while it runs and as each attempt ends; a cancel never waits on a
read. An idle account is probed, at most once every ten minutes, when the
page or the T3 feed is polled or before a choice that keeps or moves to it,
again after a probe changes that choice, for the group the job needs: agy
starts in the account's folder as for a job, opens a session, sends `/usage`
on it once (no model call), and is stopped with its process group. A probe claims
its account under `pool.lock` only while the job index shows no job on it
(an index read slower than five seconds claims nothing), and reserves it for
a minute from that moment; the probe, its agy's stop included, ends inside
the reservation. Until then a job whose choice falls on that account waits,
then probes what its new choice turns on, so a probe's agy and a job's never
run at once on one account. A reading
counts for ten minutes. While it counts, a group whose weekly or 5-hour limit
is empty holds the account until that limit refills (the later of the two
when both are), as a quota stop does, and an account whose lower limit is
below a tenth left is passed over while another candidate is above it; with
none above it the low accounts still take jobs. A limit past its reset counts
as refilled. A window read at zero with a stated reset date stays spent until
that reset date passes or a newer reading shows room, however old the reading
is; undated empties and soft stop limits apply only while fresh. A stale reading
still orders. A refusal holds an account until its named time or until later
readings show room in every applicable window, whichever comes first: within
five minutes of a refusal, lagging readings do not lift it; between five and
thirty minutes, two confirming readings spaced at least a minute apart lift it;
once a refusal is at least thirty minutes old (or its time is unknown), a single
reading showing room lifts it. Hosts other than Linux read no quota, and readings carried in a
state file from another host steer nothing.

The order is a ruling: the account whose weekly limit resets soonest goes
first, so a week's quota is used before it is lost, and a 5-hour limit only
steps around an account, never orders it. Within a group, candidates are
ordered by their weekly limit's fixed reset from the latest reading (known
whenever the week has a fixed end, whatever its percentage used, excluding only
unstarted rolling windows whose reset sits a full week ahead; resets within
five minutes count as one); an account whose weekly reset is unknown comes
after every known one; then lower
priority, then least recently used, then name. The first in that order takes
every job of the group and is its active account, parallel jobs included, so
jobs stay on one account for the prompt cache until a limit (5-hour or weekly)
steps around it, and return to it when an account with a sooner weekly reset
is eligible again.

Weekly windows stagger evenly across each quota group's N enabled automatic
accounts, 7/N days apart, computed directly from each account's latest weekly
start and N (recomputed immediately when an account is added, removed, enabled
or disabled). An unstarted account whose week ended before its slot (within
7/N days of the latest weekly start among the group's other enabled automatic
accounts) is held out of unpinned choices until its slot arrives; a pool stop's
`usage_resets_at` counts slots. At each slot (or immediately if a slot has
already passed), `agy-pool serve` starts the account's week with one tiny
pinned priming job for that group (`neon` for Gemini, `opus` for non-Google,
`--effort low --no-preamble`), whether or not work is waiting. Priming runs at
most once per slot per week, checks the job index under `pool.lock` before
claiming so it does not start while a job is already running on that account
(or another unstarted account) in that group, cancels its detached worker via
`peeragent --cancel JOB` on timeout or shutdown, and retries failures with
bounded backoff (1 minute, 10 minutes, 1 hour) before giving up until the next
slot and showing the short failure line on the page and in `status` (never
copying verification URLs). Five-hour windows are never primed or staggered,
and use is not paced. A pinned `--account NAME` job still takes a held account (shifting its slot), and a resumed session keeps its own account
while it has any room, low or held: moving it would lose its saved
conversation. The hold, the choice and the write that names the job's account
happen under `pool.lock`.

How an attempt ended changes the pool: a quota stop holds the account's group
until its reset; `Authentication required` or a 401 marks it for sign-in, and
Google's verification for verifying, until `login`; a busy stop cools it for
its retry delay up to 30 minutes, or 30 seconds doubling with each busy stop in
a row up to 30 minutes, and a success clears the streak. Stops of jobs running
together arrive in any order: a hold or cooldown that ends later stands, with
its own reason. After a quota, sign-in or busy stop the job continues on the
next account under the same job id: with the same prompt when the stop came
before any tool call or agent text, otherwise in a fresh conversation whose
prompt opens with what to check first: the revision the work began at (`git
log --oneline REV..HEAD`, then `git status`, `git diff --staged`, `git diff`),
any step outside the working tree that may already have happened, the job's
messages (`peeragent messages JOB`) and the earlier conversation's last words,
then the task. A resumed session continues elsewhere only when its first job's
task is still on disk, which the fresh conversation is given before the new
instruction; otherwise the job waits for the session's own account and stops
`usage_limited` with `usage_scope: "account"`, resumable once it has room. A
session belongs to the account agy opened it on, kept through the job index and
archived results, so a resume from a replacement worktree finds it; a job agy
never opened the session in changes nothing. A saved conversation agy can no
longer send gets one fresh conversation on the same account. Each account is
tried at most once a job; with none left the job stops as `usage_limited`,
`auth_required` or `capacity_exhausted` above.

Default Claude:

```text
claude --print --output-format json --add-dir <repo> --permission-mode auto ...
```

Default Z.AI GLM 5.2 through Pi:

```text
pi --provider zai --model glm-5.2 --thinking <effort> --no-session -p ...
```

For Codex, the short aliases `astra`, `luna`, `terra`, and `sol` normalize to
and pass through as `gpt-6.3-astra`, `gpt-6-luna`, `gpt-6.1-terra`, and
`gpt-6.2-sol`. Explicit `gpt-6.2-astra`, `gpt-6.1-sol`, `gpt-6-astra`, `gpt-6-sol`, and GPT-5.6
Luna, Terra, and Sol IDs are also accepted.
For Claude, the wrapper passes `--model <alias>` to
Claude Code; accepted aliases are `fable`, `sonnet`, `opus`, and `haiku`.
For Gemini, `neon` normalizes to `gemini-4-neon` (the default), `carbon`
to `gemini-4-carbon` and `opus-5.5` to `claude-opus-5-5`; no other Gemini models are accepted, and the
wrapper selects the normalized model and effort in agy's ACP session. When
`--model glm-5.2` is provided for Z.AI, the wrapper records the fixed target and
passes that model to Pi; other Z.AI model names are rejected.

Full access maps to each target's explicit bypass flag where one exists. Gemini
already auto-approves tools in its default invocation because no interactive
approver exists; full access removes the terminal sandbox. That
sandbox does not contain direct file tools, so Gemini requires trusted local
context in both modes. Pi has no separate peeragent sandbox/full-access toggle;
its target uses Pi print mode with the normal local Pi tool environment.

Resume maps to each target's native resume surface:

```text
codex exec resume <session-id> ...
agy acp ...   then session/resume <session-id>, or session/load when resume fails
claude --print --resume <session-id> ...
pi --provider zai --model glm-5.2 --session <session-id> -p ...
```

Codex, Claude, and Gemini sessions are captured from machine-readable target
output. Gemini resumes the captured ACP session id with `session/resume`,
falling back to `session/load`, whose replayed history is not part of the new
turn; conversations started by `agy --print` resume the same way.
Pi can resume a caller-supplied session id, but the wrapper does not scrape logs
to infer new Pi session ids. Fresh Z.AI calls use `--no-session` by default.

Default result output is compact. For Codex JSONL output, peeragent records the
latest completed `agent_message` as the visible stdout detail instead of joining
intermediate assistant messages. Hosts that need more context can resume with
`metadata.agent_session` or inspect the raw target stdout/stderr stored at
`metadata.log_path` when that field is present (for Gemini, the ACP transcript
agy wrote), and the target's own attempt log at `metadata.agent_log_path`
(Antigravity's ACP server log for Gemini; Claude's raw JSON result for Claude). Lines beginning with the Codex
diagnostic prefix “Orphan custom tool call:” are filtered from the visible stderr
summary, while raw logs retain them. Other diagnostics mentioning that phrase
remain visible.

## Multiple Jobs

`--wait-any <job-id>...` validates every reference before waiting. Unknown ids
are usage exit `2`; storage/decoding errors remain infrastructure failures.
Already terminal jobs return immediately, with ties in argument order. The
selected job's ordinary result includes `metadata.job_id` and retains `--wait`
exit behavior: terminal target outcomes exit `0`, with the target's outcome in
`status` and `metadata.exit_code`, `5` when the job ended with messages to it
unread, or `6` when it ended with its worktree and kept no result.

`peeragent --jobs [--cwd DIR] [--all] [--json | --text]` lists every job in
that directory, including finished jobs and unindexed local jobs, newest first.
At a repository's main checkout it also lists the kept jobs of its removed
worktrees; at a linked worktree it reads that worktree's jobs alone. `peeragent list
--checkout DIR` lists the same.
`--all` includes retained metadata from removed worktrees as well as live
indexed directories. Removed-worktree rows carry `indexed_only: true` and an
`index_warning` explaining that local files/logs are unavailable. They retain
id, agent, model, effort, cwd, last known status, `agent_session`, final summary,
creation time and `finished_at` when finished. A removed-worktree row last
known running whose worker is not proven alive lists as `interrupted`, with a
summary saying its worktree was removed and its result was not kept: removing a
worktree removes its job folder, and a worker that finished afterwards would
have kept its result in the index. A job whose record cannot be
read (a lock it cannot take, a corrupt `job.json`, a folder it may not list) is
one row carrying `read_error`, with its indexed state when the index has one
and status `unreadable` otherwise; the rest of the list still prints. It does
not search arbitrary directories. JSON output is one object
per line, using the multi-job status fields: job id, agent, model, status,
`started_at` (creation time), `last_message_at` when available, and
`agent_session`. An empty JSON list produces no lines; `--text` prints a table.
`peeragent --version` prints the running binary's version. Status JSON carries
that version in `metadata.version` for one job and `version` in each multi-job
or listing row, even when the job was started by an older binary.

Codex `max_output_tokens` stops return the terminal status `output_limit`,
with the captured `agent_session` and a resume command in the summary. Under
`--async --agent codex --retry-capacity N`, an output-limit stop consumes one
of the same N additional attempts as capacity recovery. It resumes the same
session immediately with a short continuation asking for a concise handback;
`--capacity-backoff` applies only to capacity stops. Each job gets at most one
automatic output-limit continuation, even if budget remains. Without a session,
with N=0, after that continuation, or after the shared budget is spent, the stop
is terminal. `metadata.capacity_retries` retains its existing name and counts
all additional attempts, including output-limit and login continuations. Other failures
are never retried.

`--status <job-id>...` with multiple ids emits one compact JSON object per line,
with `version`, `agent`, `messaging_enabled`, `job_id`, `status`, `model`, `effort`, `agent_session`, `started_at` (launch
time), `capacity_backoff`, `final_received`, `cwd`, and optional `head_commit`,
`last_event_at`, `last_message` and `summary`. Live timestamps use UTC RFC3339
with fractional seconds; message previews are one short line. Single-id status
adds `metadata.last_event_at` and `metadata.last_message`. Capacity status/results
put “stopped: model at capacity; resumable with --resume <session>” in the summary,
ahead of the last agent message (omitting the resume hint if no session is known).
`--text` renders a table. HEAD is read once per worktree, without walking changed
files; missing git/HEAD omits the commit. Single-id output remains a Result.
Missing or unreadable jobs in a multi-id `--status` emit their own row with
`status: "not_found"` or `"unreadable"` and `read_error` while the remaining
jobs answer normally.

Both controls accept `job-id@directory` references. A per-job directory wins
over `--cwd`; without one, explicit `--cwd` is searched before indexed lookup.
A missing job at that location can use its indexed folder with a lookup warning. An
unindexed id falls back to the current directory. Quote references containing
spaces. Relative directories resolve against the caller's directory.

## Exit Codes

- `0`: Completed successfully. For async launch, this means the job started.
- `1`: Target failed or exited non-zero.
- `2`: Wrapper usage error or unsupported mode.
- `3`: Wrapper binary unavailable for this platform.
- `4`: Async job lookup failed.
- `5`: `--wait` or `--wait-any` returned a job that ended with messages to it
  unread. The result is printed as usual; only the exit code differs.
- `peeragent wait` exits `0` when the last turn finished, `1` when it ended
  unfinished, failed,
  was canceled or was limited, and `4` when a resume could not start.
- `6`: `--wait`, `--wait-any` or `--result` returned a job that ended with its
  record folder gone (most often its worktree removed) and no final result
  kept. The result reads `interrupted` with stop reason `worktree_removed`
  (`job_record_removed` when the worktree itself remains), and its summary opens
  `ended: its worktree was removed; its result was not kept`. `--status` reports
  the same job with exit `0`.

## Job State

Blocking and async CLI launches use the same tracked worker. Their state is
stored under:

Blocking callers retain the native worker handle and collect its exit while
watching the result file. A worker exit without a terminal result records
`failed`, the worker's exit status in `metadata.exit_code`, and its `agent.log`
path in `metadata.log_path`. Even an exit status of zero without a terminal
result is a failed job; the blocking CLI returns exit `1`. No wall-clock
failure deadline is used. A terminal result or cancellation already recorded
keeps precedence. Normal terminal results are read without being rewritten.
Blocking callers read persisted completion without reconciling worker loss;
their owned handle supplies the definitive exit code and log. External
observers retain stale-worker recovery. Collected worker exits remove the PID
sidecar. Unix liveness checks also ignore
exited, uncollected workers (Linux process state; macOS native exit events).
Windows retains the worker's native handle until its wait completes.

```text
<job-store>/<job-id>/
  job.json       lifecycle + ExecSpec + worker boot/PID/start identity + mailbox references + live observations
  prompt.txt     resolved task text, parent-written, child-read
  launcher.json  optional private native launcher channel (legacy Herdr fields readable), mode 0600
  inbox.jsonl    launcher replies {time, from, text}, mode 0600
  inbox-state.json  read prefix + independently read/reserved entries, mode 0600
  inbox-attempts/   per-attempt worker PID and running/accepted/released outcome, private
  outbox.jsonl   timestamped outbound messages/outcomes, mode 0600
  pid            child PID/PGID for cancel, present while running
  agent.log      live compact Codex progress JSONL + background wrapper diagnostics
  target.log     raw target stdout+stderr written after the attempt exits
  message.txt    latest completed agent message, written as received (untruncated)
  result.json    final result, written by child, cancellation, or lost-worker recovery
  wait-set.json  what the turn parked on, mode 0600
  report.json    the report the turn finished with, mode 0600
  resume.json    a suspended turn's one resume claim, created exclusively, mode 0600
  lock.guard     persistent kernel-lock inode; lock contains the transient owner identity
```

The private per-user index store lives under
`<os.UserCacheDir()>/peeragent/index/{jobs,results,sessions,running,parked,session-jobs,keys}/`, or
`$PEERAGENT_STATE_DIR/index/...` when overridden. `index/jobs`, `index/results`,
and `index/sessions` are primary records alongside the job folders (nothing
rebuilds them from folders). `index/running`, `index/parked`,
`index/session-jobs`, and `index/keys` are working indexes written alongside
the records they follow: `session-jobs/<hash>/` holds one
file a job of the session (its folder) and `complete` once it holds them all;
`keys/` maps a caller key to its job; `parked/` lists suspended turns until
their resume starts; `running/` tracks running job candidates. Keys are hashed;
session values are absolute working directories. Job values are compact JSON
metadata; legacy path-only job entries are still accepted. Index directories use `0700` and
files `0600` on Unix. Independent atomic entries support concurrent launches
without one shared read/modify/write file. The index can be deleted; explicit
`--cwd` remains usable. Job entries are written before launch and session
entries when a target session is observed. Short per-session launch locks live
in `index/session-launch-locks/` and hold a launcher boot/PID/start identity for diagnostics. The
job index preserves metadata independently of the original worktree. Snapshots
are updated at launch, when worker identity or a session is learned, and on completion. Summaries
are capped at 600 Unicode characters. Launch/completion prune entries older
than 14 days and retain at most 10,000, newest updates first; live progress does
not scan the index to prune it. Full terminal snapshots in `index/results/`
keep their separate 14-day lifetime and existing contents. Listing or resuming
promotes older terminal archives into metadata, skipping complete snapshots
already represented there. Older snapshots without explicit times use the job
ID timestamp for creation and the archive file modification time for completion.
Archive failures warn through `metadata.index_warning` and leave the
repository completion intact.
On Windows, transient sharing or access-denied errors during index replacement
are retried up to ten attempts with at most 450ms of delay. Other errors return
immediately; persistent write failures still warn without blocking delegation.

`job.json` persists the capacity retry limit and backoff in `spec`, and updates
`spec.resume` before retrying. During backoff the job stays running. A retry
uses a continuation prompt and the same session, model, access, effort and job
id. Every attempt gets a separate raw log; the final result points to its own
attempt's log. Only explicit Codex capacity, output-limit, and revoked-login diagnostics
trigger the corresponding retries, never ordinary failures or a final agent
message discussing them. Login stops consume at most one immediate continuation
within the same N-attempt budget, using the current login without changing
credentials. A repeated auth stop is terminal even if budget remains. The last structured
`turn.failed` or `turn.completed` event determines the outcome, overriding earlier
diagnostic history. Stderr recovery diagnostics are considered only when no structured
terminal event exists; historical or quoted mentions do not qualify. The known
“Error running remote compact task:” diagnostic prefix is unwrapped before
checking for capacity, including on `turn.failed`. The existing
cancel/finish lock protects terminal state from later retry completion.

`--cancel` writes `job.json` and `result.json` as cancelled before signalling.
On Unix, it signals the process group recorded by `pid` only after verifying
its saved process start time and boot identity. Missing, mismatched, or legacy
identities without a start time skip signalling while retaining cancelled state.
Verification repeats before escalation; a narrow exit/reuse race remains between
the verification and signal kernel operations.
On Windows, a worker puts itself in a Job Object, which holds everything it
starts, and makes a stop event; both are named by its PID and start time.
`--cancel` holds the worker's process handle, so its PID cannot be reused, and
compares the start time. It then sets the event, waits for the worker and its
Job Object to empty, and ends the Job Object after the grace period. A worker
without a stop event, as an older peeragent starts them, is left running:
`--cancel` exits `1`, naming its PID and the command that ends its process tree,
while the job keeps its cancelled state.

Worker records use `/proc/sys/kernel/random/boot_id` where available and a PID
plus process start time on other supported platforms. Status, result, wait,
wait-any and resume reconcile a provably lost running worker to terminal
`interrupted` under the same writer lock as completion. A stored terminal result
wins. The session, full last message and progress preview survive; unavailable
probes alone never prove death, and the launch's pre-PID window remains running.
Compact indexed metadata retains worker identity for reads after worktree removal.
Job and session locks use kernel locks released at process death. Owner files
left by provably dead holders are recovered under that lock; unknown/live owners
retain the bounded lock wait and manual removal or concurrent-session override.
Commands (`tell`, `inbox`, status reads, cancellation) wait the bounded time for
a job's lock and then fail. A job's own worker never fails for a lock another
live process holds: the records that keep its result (its process ID at launch,
the inbox a resume carries, its capacity-retry state and its terminal result)
wait until the lock frees, and a progress event whose lock stays busy past the
bounded wait is kept and recorded with the next event, so the target keeps
running and the job keeps its real result.

## Guarantees

The wrapper:

- Preserves arbitrary task text as data.
- Does not run full access unless explicitly requested, by the launch itself or
  by the earlier job of the session a `--resume` continues.
- Does not silently switch target agents.
- Does not retry failures except the documented capacity, output-limit and login
  continuations when async Codex retries are explicitly enabled.
- Reports the target exit status when available.
- Stores raw target stdout/stderr at `metadata.log_path` when output exists.
- Reports compact stdout/stderr details, preferring the final peer message when
  the target exposes one.

The wrapper does not guarantee that target-agent output is complete,
well-structured, or free of partial edits before failure.

## Live Codex Completion

Codex JSONL is observed as it arrives, without a line-size cap. Session ids are
persisted in `spec.resume` immediately and remain visible to status/result after
failure or cancellation. Completed agent messages are saved without truncation
in `message.txt`; results include them or provide `metadata.message_path`, even
when a subsequent capacity attempt has no message. This file holds the latest
completed message, which may be a progress update if interrupted before a final
reply. Raw per-attempt logs remain separate.

`agent.log` appends a compact JSON record for each structured Codex event as it
arrives: `at` (UTC timestamp), `event`, and `last_message` (the latest short
preview). Tool activity retains the previous message preview. Status reads a
bounded 8 KiB tail, skipping partial writes, instead of loading entire logs or
reports. This keeps live progress visible without duplicating full reports.
Retries retain the preceding attempt's last message until a new message arrives.

Before a resume starts, peeragent scans jobs in the requested worktree and
worktrees located by the job/session index, checking nonterminal jobs for the
same agent/session and a matching live worker identity. A per-session launch lock makes the
check and worker launch atomic relative to other resumed launches. This prevents
lost or interleaved work in one session. It is not an authority over unknown
worktrees: after clearing the index, use the original worktree with `--cwd`.
It never signals processes during the check. Native liveness checks are separate
on Unix and Windows; the intentional override is `--allow-concurrent-session`.

Terminal `turn.failed`, `task_complete` (including `event_msg` envelopes),
and messages marked `final`/`final_answer` start a five-second grace period.
`turn.completed` starts a provisional grace: a following `turn.started`,
`item.started`, or other agent/tool activity cancels it and clears
`metadata.final_received`. A later completion starts fresh grace. Explicit
session completion is not downgraded by a later turn marker. Unphased
`item.completed` agent messages may be progress and do not start shutdown.
During grace status says “final message received, process still alive” and sets
`metadata.final_received`.

After confirmed completion grace, peeragent stops only its owned process group
(Job Object on Windows), closes its own stdin writer and output readers, joins all input/output copies,
reaps the child and derives
its outcome from the last terminal event. Linux and macOS observe leader exit
without reaping, keeping the group number reserved until its last possible
signal. Group signalling is revoked before reap, so cleanup cannot target a
reused group number. Before completion or cancellation, input/output copying has no
timeout, including when a launcher exits ahead of its worker. Pending stdin
copying remains cancellable and cannot move the runner into a blocking reap. Explicit
cancellation still wins through the existing terminal lock. A JSONL line without
a trailing newline is observed when its stdout stream reaches EOF.

`job.json` also records `capacity_backoff_until` and the count of retries started.
The job remains `running` during backoff; compact multi-job status exposes it.


## Active installed wrapper

The POSIX wrapper keeps `PEERAGENT_BIN`, a local `dist/peeragent`, and a Go source
checkout ahead of installed binaries. A Claude Code cache wrapper reads
`${CLAUDE_CONFIG_DIR:-$HOME/.claude}/plugins/installed_plugins.json` for its
marketplace's active peeragent install and execs that install's wrapper when it
differs. An internal `PEERAGENT_ACTIVE_INSTALL` marker allows only one forwarding
step and is removed before running a binary, so child commands can resolve
updates independently. Existing sessions with an older cache directory on PATH
pick up active updates after that older wrapper contains this forwarding logic.

The wrapper parses the record with Python 3, or jq when Python 3 is unavailable.
Absent or unreadable records, unavailable JSON readers, and missing active
wrappers leave the current install usable. Codex has no equivalent install-path
record; its wrappers keep their existing selection. Separate harness caches
never redirect through each other's records.
