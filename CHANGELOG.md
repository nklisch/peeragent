# Changelog

## Unreleased

- The assignment repair script corrects confirmed stale origins on existing follower chains, including turns rewritten by older workers.
- Resuming with a prompt file or piped task replaces the assignment carried into fresh conversations. Account changes, retries, unread messages and followers keep the latest assignment.

## v0.43.13

- A parked turn wakes when heavy reports that newer jobs have passed a long-waiting job or picture group. The turn gets the waiting part's `heavy why` output and a command to park again. Open work continues.
- `tell --as` and `say` to a named mailbox warn on the first line when its oldest unread message has waited 15 minutes. The warning gives the local time and live session addresses when available.
- `--resume-unread JOB --async` explains in one line that the resume is already asynchronous and gives the command to use.
- Claude accepts `--effort medium`, and a launcher can have its arguments checked before it prepares a worktree.

## v0.43.12

- `peeragent park` refuses to park on a `wait:FOLDER` unless `<revision>/result` is already settled or `wait.json` declares a live writer outside the parking turn (`service`, `heavy`, or `process`), naming the ways that work (`heavy --detach`, the wait service, or declaring an outside writer). When a parked turn's wait folder writer dies, stops, or ends without writing a settled result, the follower wakes the turn at once.
- Raised `internal/version/version.go` to match the release manifests (`0.43.12`) and updated `scripts/bump.sh` to rewrite `const Version` directly regardless of prior drift.

## v0.43.11

- `peeragent list --repo PATH --snapshot` reuses the rows of jobs that have ended and not changed, and reads only the others whole. On a repository with 18,700 jobs the repeated call takes 2 seconds of processor time in place of 8. Live, unclear and changing jobs are read anew each time.

## v0.43.10

- Jobs that only wait share one process. Each `--returns` job used to keep a service of its own for as long as it waited, some 40 threads and a new `heavy wait` every 30 seconds each. A job's service now exits after waiting 45 seconds in one place, and `peeragent-followers.service` waits for all of them with one `heavy wait`. When a turn ends or its wait set settles, the job's own service starts again, with the environment it was launched with, and resumes the turn as before. Followers of an earlier release switch over by themselves.
- A turn parked with `--all`, or whose first failure has already happened, wakes at once. Its follower used to notice only when a 30-second slice was over.
- `peeragent wait JOB` beside a follower reads a file to see whether the follower lives. It used to start `systemctl` every two seconds.

## v0.43.9

- New jobs and manual resumes run with full access by default, including sessions previously sandboxed. Pass `--sandbox` on each launch that needs isolation. Automatic followers keep explicit sandbox requests.

## v0.43.6

- A window read at 0% with a stated reset date now stays spent until that reset date passes or a newer reading shows room, however old the reading is (instead of expiring after the 10-minute freshness window and counting a spent account as ready between hourly probes).
- A refusal older than 30 minutes (or whose refusal time is unknown, such as a state file rewritten by an older worker without `held_at` / `free_reads`) now lifts on a single reading showing room, so old workers stripping new fields from `state.json` can no longer trap an account in a hold.

## v0.43.5

- A quota refusal now holds an account until its named reset time or until two confirming later readings (past a 5-minute lag guard, spaced at least a minute apart) show room in every applicable window, whichever comes first — across Antigravity, Codex, and Claude. Accounts whose provider returned quota early no longer stand idle until the old refusal's deadline.
- Weekly spend ordering now counts any week with a fixed end and quota left as started, whatever its percentage used (while unstarted rolling windows whose reset sits a full week ahead stay unstarted), so the pool always uses first what would lapse first.
- Every row on the accounts page and in `peeragent *-pool status` now reads as one consistent statement: bars always appear in the same order (5-hour, then weekly) with each bar's own reset underneath, unused windows say `not started` instead of a dash, refusal holds whose bars look free state both dates in words (`Held`, `refused on …, readings say free since …, trying again`), limits below 100% show `At limit` rather than `Spent`, and spend-order wording (`next job goes here`, `then this one`, `after that`) agrees with running job counts (`N running now`).

## v0.43.4

- A parked turn whose wait is withdrawn goes on waiting for the others, and wakes once when none is left. The follower used to take a withdrawn wait for an error and leave, so whatever else the turn waited on woke nobody.
- A wait folder that cannot be read wakes the turn once with the reason. A parked turn that cannot be resumed at all is told to its launcher. Both used to end the follower with a line in its own log.

## v0.43.3

- A launch that starts nothing answers `"status": "refused"` in place of `failed`, with a nonzero exit, and its text spells out no job id: the busy session's job is named by its folder, start and the end of its id. Its whole id used to stand there, and was taken for the job just launched.
- `--resume JOB --if-idle` also refuses a session whose last turn is parked. A plain resume by hand takes that turn over, so a launcher that passed on a new task took it from the work it belonged to.

## v0.43.2

- Each async worker holds a kernel lock on `worker.lock` for its entire lifetime, proving liveness across PID namespaces so a living worker is never sealed as `worker_interrupted`. PID checks also treat PID namespace mismatches, nested PID namespaces, and unreadable probes as unknown rather than proof of death.
- Sealing a dead or abandoned worker now records who sealed it and what evidence it saw (`seal` in `job.json` and `result.json`, summarized in `stop_message`).
- If a living worker finishes after an earlier wrong `worker_interrupted` seal, `FinishJob` keeps the worker's real result instead of discarding it, preserving the prior seal record in `metadata.seal` and noting it in `record_warning`.

## v0.43.1

- `peeragent image` asks Codex or Gemini to generate or edit one picture, check it, and report the prompt. The job saves a PNG or JPEG with a JSON sidecar and retains the original when converting formats.

## v0.42.20

- `--cancel` works on Windows, for every agent: it ends the job's worker, its agent and whatever the agent started, and touches no other job. It used to mark the job cancelled and leave them all running. A job that an older peeragent started there is still marked cancelled, but the command now fails and says how to end its worker.
- Gemini jobs run on Windows without `PEERAGENT_GEMINI_ON_WINDOWS=1`, which is gone. Without it, a launch reported `running` and the job failed a moment later. Automatic priming of Antigravity pool accounts therefore works there too.

## v0.42.19

- A blocking launch under a `--key` that already names a job answers with that job, once it has ended. It used to crash with a nil pointer dereference, since it waited for a worker it had not started.

## v0.42.18

- The accounts page reads Antigravity's token spend only while somebody looks at it, only as far back as it shows, and of a conversation that grew only the rows it gained. It used to read every live conversation whole each half minute: a hundred gigabytes in six hours on a busy machine, with 570 MB held. The first look after a start shows the spend some minutes later than the rest.

## v0.42.17

- A follower (`peeragent wait`, or the service of a job launched with `--returns`) tells the job's launcher when its running turn has had no event for an hour: for how long, and in which command it sits, with that command's age (on Linux). Once a silent stretch, however many followers there are. A turn that hung in its own test used to read as "running" for hours.
- The accounts page no longer shows a sign-in as done beside an account that still needs one, for the one reading in which it finished.

## v0.42.16

- `--jobs` and `list --checkout` at a linked worktree read that worktree's jobs alone. They used to read and list the jobs of every removed worktree of the repository too, hundreds of megabytes on a busy machine. The main checkout and `--all` still list them.

## v0.42.15

- Resume claims publish atomically. Recovery respects cancellations and archived results. Status distinguishes a reserved job from a started worker.
- Followers check settled optional answers too, hold results through the claim, and report missing or canceled waits. On Linux an unexpected follower death triggers a restart. Launch warns when automatic following is unavailable.
- `tell` on a parked job shows how to wake it early with `--resume-unread`. The command retains its report requirement and checks for competing resumes and cancellation.

## v0.42.14

- `peeragent park` now takes `wait:FOLDER` handles mixed freely with heavy handles. peeragent reads only `wait.json` (which must exist as the turn parks) and `<revision>/result`, includes the result's lines in the resume prompt, and ignores withdrawn results and results older than `wait.json`'s current revision (rechecking under the turn's lock before claiming the one resume).
- Async jobs launched with a declared report (`--returns KIND`) are followed on Linux by a transient systemd user service named `peeragent-follow-<job-id>.service` in `peerworkers.slice`, from launch to hand-off, outliving session restarts. `peeragent wait <job-id>` only listens while that service is active, and running one by hand beside it changes nothing.
- Multi-job `--status JOB...` reports `not_found` or `unreadable` with `read_error` on any job it cannot read while answering for the others, instead of aborting the whole call.
- `peeragent say --to NAME` now delivers to an existing standalone agent mailbox (one somebody has read with `inbox --as` or written with `tell`/`say --as`) when `NAME` is no live Claude session, and hints `peeragent tell --as NAME` when no session or mailbox exists yet.
- The resume prompt now states that where two messages disagree, the later one holds.

## v0.42.13

- `peeragent wait` counts a job that is added to a parked turn while it already waits. It used to resume the turn when the jobs it knew of had ended, with the added one still running.
- A resume that meets a busy lock is tried again. It used to leave the parked job asleep.
- `--cancel` holds for a job that is just starting. Its launch could write over the cancel and start the agent all the same.
- A job whose record folder was removed keeps its end: `wait` says that it had parked, or that the report its launch asked for is missing, instead of calling it finished.
- A resumed turn keeps the account its launch named with `--account`.
- Codex pool: an account whose limits can't be read is passed over, and the next one is asked. Its error used to refuse the launch.
- Claude gateway: a rate limit or a sign-in stop that arrives while the pool's file is being read is no longer forgotten until the next reading. A gateway takes this in when it is started again.

## v0.42.12

- A Codex turn may run twelve of its own sub-agents at once. Codex stops at three by default, so an agent asked to spread its work started the rest as jobs of their own, each costing some 120 MB, or did the parts one after another.

## v0.42.11

- The id a launch printed keeps working after its job parked and was resumed. `peeragent tell` and `--cancel` go to the job's newest turn and say which one that is. Messages used to stay on the first id, and `--cancel` changed nothing. `--cancel` on a job whose newest turn has ended answers with that turn's result, exit `0`, and "nothing was canceled" in `metadata.lookup_warning`. `--wait`, `--wait-any`, `--status` and `--result` still read exactly the id they are given.
- `list --parked` says who follows each parked turn and since when, or that no follower is recorded. JSON rows and `peeragent job` carry `followers` and `waits_on`.
- A second `peeragent wait` on one job waits as long as the first is resuming it. It used to give up after 30 seconds with "no job".
- `peeragent say` finds a launching session that was restarted, by its session id. A slow or canceled probe no longer drops a session from the registry. A turn resumed from outside a Claude session keeps its launcher.
- An agent whose job was canceled while it started no longer starts.
- `--cancel JOB "why"` records the reason. v0.42.10 dropped it.
- Job records, kept results and the job index go after 14 days instead of 30, looked for once a day instead of at every start and end. A parked job nobody resumed or canceled is kept. `PEERAGENT_JOB_RETENTION` still sets the age of records.
- The Claude gateway keeps hourly usage readings for 14 days instead of 90.
- A message reserved by a worker that died is no longer hidden when another process gets the same process number.
- A Codex resume counts as begun after any action, one peeragent does not know included, so it is not sent twice.
- A release is refused when its number is not the source's version. v0.42.4's programs report 0.42.3.

## v0.42.10

**What changes for a caller**

- `peeragent wait` now exits `1`, with `turn_end.kind: "unfinished"`, for a turn that exited normally but did not hand back: its launch declared `--returns KIND` and it ran no `peeragent finish --report`, or heavy jobs it submitted still run. Both used to be `finished`, exit `0`. `turn_end.reason` says which; `status` stays `success`, and a report that was handed back is still in `turn_end.report`.
- A launch without `--returns` still finishes without a report, exit `0`.
- `turn_end.live_unknown: true` means heavy did not answer within ten seconds when the turn ended, so an empty `turn_end.unwatched` says nothing. It does not change the exit code.
- `turn_end.unwatched` and `pending_heavy_steps` list jobs that are placing, preparing, collecting or awaiting their client too, not only queued and running ones.

- `peeragent --cancel JOB ["why"]` ends a parked job: its turn is never resumed, `list --parked` drops it, and its record, `--status` and `--wait` say `cancelled`, with `turn_end.kind: "canceled"` and the reason. It used to answer `success` and change nothing. The answer names the heavy jobs it leaves running. A follower waiting on it exits `1`. For a job already resumed it cancels nothing, exits `1` and names the id that runs now.

**Fixed**

- `peeragent wait` no longer ends because a job's lock is busy for more than five seconds, which on a loaded machine left its parked job asleep. It says so and tries again, from the turn it had reached, for as long as another process holds the lock.
- `tell`, `say`, `park`, `finish`, `inbox` and `--cancel` keep trying for a busy job lock for 90 seconds instead of five.
- A finished turn keeps its result when a side record cannot be written or read, as on a full disk. Settling its messages, recording progress or reading its report could each turn it into `interrupted` or `failed`. `metadata.record_warning` names a failed settling.
- Launches and turn ends no longer probe heavy for commands it never lists, which cost up to two seconds each.

## v0.42.9

Claude gateway. Needs one restart, which lets running answers finish.

- An answer no longer waits for the pool's disk. The gateway used to write and sync its database for each answer before passing on the first word, seconds on a busy disk, and requests queued behind each other's writes. Usage and routing are now kept in memory and written every ten seconds; limits, pauses and sign-in stops are still written at once.
- `claude-pool status` and other commands no longer time out on `pool.lock` behind the gateway.
- Usage readings are kept whole for two hours instead of a week, then hourly for 90 days, thinned one hour with each write.

Jobs:

- A worker that finishes before its launcher has noted it no longer turns the launch into a failure.

## v0.42.8

Claude gateway. Each change needs one restart of the gateway.

- An overloaded or failing provider (5xx, 529) no longer pauses an account. Twelve requests meeting one overload used to pause every account for up to 30 minutes, reported as a usage limit. The gateway still tries three times, then hands the status and `Retry-After` to Claude Code. A true usage limit holds its account until the reset, as before.
- Rate limits met by many requests at once count as one failure, so the pause starts at 30 seconds.
- The provider's own error text reaches Claude Code for 400, 404, 413 and 422. "prompt is too long" was replaced with "Bad Request", which Claude Code cannot act on.
- An account marked as needing sign-in is tried again every ten minutes while it still has a login.
- A stopping gateway lets running answers finish for up to five minutes, and with the new systemd socket unit new requests wait for the next process. `docs/CLAUDE_POOL.md` has the steps to change over.

## v0.42.7

- A job's record no longer holds the token of its launcher's message inbox. `launcher.json` kept a copy of `CLAUDE_CODE_MESSAGING_TOKEN` (`claude_token`), where an agent reading the record could print it. `peeragent say` now takes the token from the private session registry, which keeps one per live Claude Code session. A job that an older version launched loses the field when it ends. This token opens one session's local message inbox; it is not an account's login.

## v0.42.6

- Claude gateway: `peeragent claude-pool compression on` gzips large requests to Anthropic, as Claude Code itself does on a direct connection. Mostly-text conversations upload about half as much. It is off by default, takes effect with the next request, and stops by itself if Anthropic refuses the encoding. A gateway started by an earlier version needs one restart to know the setting.
- The gateway unpacks a gzip request from a client. It used to answer 400.
- Claude accounts keep their priority order using their last reported usage until it resets, and the page shows quota and sign-in status apart from paused routing.

## v0.42.5

- `peeragent wait` tries a suspended turn's resume again when it failed before any work began, for Codex and Antigravity: up to three times, after 30 seconds, one minute and two minutes. The chain used to end as failed.
- Results carry `metadata.before_work` when a run failed before the agent did anything, and a failed resume's summary says that nothing is lost and which command resumes which job.

## v0.42.4

- Claude gateway: at most 80 concurrent requests per subscription across sessions. This release's binaries report version 0.42.3.

## v0.42.3

- Antigravity jobs no longer die at the start on a busy machine with "Antigravity sent nothing for 2m0s while session/new waited" (or `session/resume`, or `initialize`). Antigravity's start and the backend it starts for its first session are silent, and behind a busy disk they have taken minutes. Each request before the prompt now gets ten minutes of silence, and two more when the machine is under CPU, memory or disk pressure; one that still says nothing is stopped as `local_stall`.
- Claude gateway: split mode chooses its accounts from all available subscriptions, and the page shows ready accounts first.

## v0.42.2

- A launch no longer fails with "acquire job lock … pool.lock: timed out after 5s" on a busy machine. A new or resumed Codex or Antigravity job waits up to two minutes for its account pool, both to choose an account and to record how the run ended. Other commands still wait five seconds.
- The pool's lock is held for less: status reads and the choice's first look no longer take it, the job index is read and the job's own record written before it, unchanged routing state is not rewritten, and desktop notifications start after it.
- A lock that stays busy says which process held it, what that process was doing and for how long.
- Claude gateway and accounts page: split mode spreads new sessions over a chosen number of the highest-priority accounts, with a manual **Force rebalance**. Each Claude session can have 40 requests active at once across its subagents, and the page shows gateway load. Signed-out accounts come last, canceled subscriptions can be hidden, and sign-in uses each account's own browser window.
- The Claude gateway groups concurrent pool reads and writes, and no longer re-encodes prompts.

## v0.42.1

- Opening an account's browser window no longer writes its name and email to the systemd log on Linux.

## v0.42.0

- Added `peeragent claude-pool open ACCOUNT` to open claude.ai's usage page in an ordinary Chromium-family browser window with a dedicated `--user-data-dir` profile folder kept under peeragent's state folder (mode `0700` on Unix) for that account alone, so signing in once lasts across restarts. Works on Linux (isolated in its own transient user systemd scope via `systemd-run` when available so browser tabs survive accounts-page service restarts), Windows, and macOS (with optional `PEERAGENT_BROWSER` override) and reports clearly when no Chromium-family browser is found.
- Added `peeragent claude-pool open --with-resets` to work down Claude accounts with saved resets in the accounts page's suggested order, one browser window at a time (opening the next when the window closes or when you press Enter), opening duplicate rows of the same Claude account once.
- **Use on claude.ai** (and **Open claude.ai** on each Claude card) on the accounts page now opens the account's dedicated browser profile window through `POST /api/claude/accounts/{name}/open`, naming the expected account in the window title and dialog without prefilling anything, reading browser data, or driving the page.

## v0.41.1

- The accounts page answers as soon as it starts. It waited for every Antigravity account's conversation history to be read for token spend, minutes on accounts with a long history. Token spend now fills in once it is read, and a later read never holds up a refresh.

## v0.41.0

- **peeragent no longer asks Claude for saved resets.** Claude answers that request only for its own apps, and v0.39.0 to v0.40.0 sent it with Claude Code's client name. The request is gone from the page, `claude-pool status`, Refresh and every timer. Ordinary usage still comes from Claude Code itself, as before v0.39.0.
- Saved resets are notes kept by hand instead: the last list read stays with its date, **Add one** copies one down from claude.ai, **Mark used** retires one with **Undo**, and a note goes away at its expiry. The total, the suggested order and **Use on claude.ai** work from the notes.
- Desktop reminders come a day and three hours before an unused reset expires, and when an account with one reaches its weekly limit. The page lists what expires unused within a week.
- When a week is refilled early, the page and a reminder ask whether a saved reset was used. They never decide it.

## v0.40.0

- **Use on claude.ai** on each Claude account with a saved reset names the reset, what it refills, its expiry, the limits now and the account the browser must be signed in to, then opens claude.ai's usage page. Coming back reads that account's limits again and shows what changed. peeragent never spends one itself.
- A **Saved resets** list suggests an order that wastes least, best first, with the reason for each.
- Rows signed in to the same Claude account say so, and their saved resets count once in the total.
- An account held until its weekly refill goes back to work when a reading finds the week refilled early. It stayed blocked until the usual refill date.

## v0.39.1

- The saved-reset hint on a Claude card links to claude.ai's Settings > Usage, where a saved reset is spent. It named Claude Code's `/limit-reset`, which is a different session reset that uses the weekly limit.
- A Claude account whose login Claude Code has cleared shows **needs sign-in** instead of signed in.

## v0.39.0

- The accounts page and `peeragent claude-pool status` show each Claude account's saved limit resets: how many are left, what each refills and when it expires, with a total for the pool. Claude Code's `get_usage` never names them, so they are read separately about every 30 minutes while the page is open and on **Refresh**, and kept in `saved-resets.json` beside the Claude pool. (Removed in v0.41.0: they are kept by hand.) An account whose read failed says so instead of showing none. peeragent never claims one.
- Codex rows say when an account has no saved resets, and Antigravity cards say that its usage report does not name them.

## v0.38.0

- Plain `opus` always means the current Opus, through `--agent claude`. Antigravity serves the older Opus 5.5, so `--agent gemini --model opus` is now refused with both alternatives named; use `--agent gemini --model opus-5.5` (or `claude-opus-5-5`) for that one. Resumed jobs keep their recorded model.

## v0.37.0

- `--resume` accepts a peeragent job ID as well as a known agent session ID. A job ID selects the recorded session, agent, model and account, including when `--cwd` points to a replacement worktree.
- Unknown IDs, jobs without a usable session and conflicting agent or model choices for a job ID exit 2 before launch.

## v0.36.0

- Added optional machine-level launcher configuration at `<user config dir>/peeragent/config.json` (`~/.config/peeragent/config.json` on Linux; `PEERAGENT_CONFIG` overrides the path and `PEERAGENT_CONFIG=off` disables it). Absent by default, so other users are untouched.
- Supported `"path_prepend": [...]` of absolute directories, prepended to `PATH` (and exported in `PEERAGENT_PATH_PREPEND`) for every launched target process (Codex, Claude, Gemini and Z.AI, including resumes and retries). When active, Codex receives `-c allow_login_shell=false` and Claude on Unix receives a private `CLAUDE_ENV_FILE` so login-shell profiles cannot move tool directories back ahead of configured shims.

## v0.35.0

- Added a private per-user Claude Code session registry (`<state>/sessions/`, directory mode `0700`, files mode `0600`). Whenever peeragent runs a user command inside a Claude Code session, it records the session's display name (read from `$CLAUDE_CONFIG_DIR/sessions/*.json`, default `~/.claude/sessions/*.json`, never reading `.key` files, falling back to `CLAUDE_CODE_SESSION_NAME`/`CLAUDE_SESSION_NAME` and then `CLAUDE_CODE_SESSION_ID`), socket, token and session id. Entries whose sockets no longer accept a connection are dropped when read.
- Added `peeragent sessions [--json | --text]` to list live registered Claude orchestrators by name, session id and last-seen time without ever printing tokens or socket paths.
- Extended `peeragent say` with `--to <session>` (and `--prompt-file`) so any peer job or standalone agent (Codex, Antigravity or Pi) can deliver to any live registered Claude orchestrator's inbox using the existing auth + user frame format, limits (2,000 characters, 3 messages per 5 minutes per sender, duplicate suppression), and queued-on-failure receipt (never terminal input). Peer jobs keep their job header and job inbox; agents outside peeragent pass `--as <name>` for an `⟦agent · <name> · reply: peeragent tell --as <name> "…"⟧` header and a private per-name mailbox (`peeragent tell --as <name>`, `peeragent inbox --as <name>`, `peeragent messages --as <name>`).

## v0.34.0

- The Antigravity account pool reads each account's usage through agy's supported interface: the `/usage` command in an ACP session, which makes no model call. Idle-account probes, the accounts page's Refresh and `agy-pool test` send it on the short-lived agy's own session; a running job's agy is read on a second session of its own, opened at the first read and kept, so the read answers while the job's turn runs and never enters the job's reply. Since agy 1.6.0 the old reader, a call to agy's private language-server endpoint found through `/proc`, recorded no readings; it and its port scan and loopback client are removed. Quota is now readable on every host.
- Readings are whole percents with resets to the minute, as `/usage` prints them; `/usage` names no banked resets, so none are shown. A reply that no longer reads is recorded once per agy version as a `usage_unreadable` event, and the pool learns limits from its jobs' quota stops until peeragent reads it again.

## v0.28.0

- A suspended turn whose session went on without its resume claim (a later job of the session, resumed by hand) counts as resumed by that job: `continued_by` names it, `peeragent wait` follows it instead of resuming the turn a second time, `list --session` rows name it in `resumed_by`, and `list --parked` lists only registered turns nobody has resumed.

## v0.27.0

- `peeragent park` takes heavy's handles alone (`heavy:JOB_ID`, a job number, an exit file or `pid:PID`): heavy runs every machine's jobs, a Steam Deck run included (`heavy --machine steamdeck`), so the `bench-queue:` and `screenshot:` handles and their waiters are gone and a sealed wait set is waited on with one `heavy wait`.

## v0.26.0

- A turn's end is a typed record. Inside a peer turn, `peeragent park HANDLE...` checks each handle with its runner (a heavy job number, exit file or `pid:PID`; `bench-queue:ID`; `screenshot:ID`) and registers it, with `--first` and `--optional`; `peeragent finish --report FILE` keeps the report of the kind the launch declared with `--returns`. The worker seals `turn_end` (suspended with its wait set, finished with its report, canceled, limited or failed) with the result, listing live heavy jobs the turn left outside its set.
- `peeragent wait JOB` follows a job to its hand-off, resuming each suspended turn once when its wait set ends. The resume is claimed in `resume.json`, created exclusively with the new job's id before that job exists, so any number of followers resume a turn once; an abandoned claim is reconciled by the claimer's recorded process identity. A turn whose folder was removed is refused, or continued with `--fresh-in DIR` as a new conversation carrying its task and its session's pending mail. `wait --parked` follows every suspended turn no follower holds; `park --job JOB` adds a live job to a sealed set.
- Scoped lookups: `peeragent job JOB` reads one job's record with its turn end, and `peeragent list --session S | --checkout DIR | --parked` lists a session's jobs wherever they ran, one checkout's, or the open suspended turns. A session's jobs are indexed per session, so a resume's guard, option inheritance and inbox carryover no longer walk every job.
- Every launch keeps its record in the user's store, those outside Git included, so removing a scratch folder never takes a job's record, report or inbox.
- A launch takes `--key KEY`: a relaunch under a key that already started a job returns that job. Every launch result names `metadata.wait_command`, and the text receipt prints `peeragent wait JOB`.
- The peer preamble teaches `peeragent park` and `peeragent finish --report`.

## v0.25.1

- Fable chooses its own Claude account. A spent Fable week or Fable-only rejection leaves Opus, Sonnet and Haiku available. Shared five-hour and weekly limits still cover every model.
- The accounts page distinguishes model limits from account availability. Claude gateway quota errors passed through by Claude Code name the affected group in job results.
- Codex ignores unrelated limit IDs when reading shared capacity.

## v0.25.0

- Added a private Claude subscription renewal calendar stored in `renewals.json` beside the Claude pool store, managed with `peeragent claude-pool renewal set|list|remove` (or by hand-editing the file).
- Claude account cards on the local pool page (and the embedded Command Center Agents section) now display each subscription's next renewal or end date with a local calendar-day countdown apart from quota, highlight dates due within a week, project past monthly/annual anchors forward as **Estimated** (clamping short months without losing the anchor day), show **Check billing** for passed `ends` or `unknown`-cadence dates, offer a **Soonest renewal first** sort, and surface file errors cleanly without affecting quota or routing.

## v0.24.10

- Finished Claude jobs now preserve Claude Code's token usage (`input_tokens`, `cache_creation_input_tokens`, `cache_read_input_tokens`, `output_tokens`) in `metadata.usage` and write Claude's raw JSON result to the job folder at `metadata.agent_log_path`.

## v0.24.9

- Fixed first-read Codex nil-state crash after sign-in adoption, preserved spent-account routing across canceled or rate-limited reads, and stopped rate-limit messages containing `401` from signing out valid Codex accounts.
- Shared owner-checked per-account reservations across idle probes, manual refreshes, tests, sign-ins, and job final reads in Antigravity, Codex, and Claude while keeping Claude pool transfers exclusive and preventing local lock contention from recording provider cooldowns.
- Honored rate-limit wait deadlines and backoff without cooling jobs across Codex, Antigravity, and Claude, stopped Antigravity priming when a probe receives a wait reply, kept manual `codex-pool refresh` read-only, and prevented follow-up polls from reading cooling accounts.
- Reported partial Antigravity refresh replies by group, surfaced safe specific Antigravity startup failures without leaking provider output, showed the oldest visible window age on Claude rows, and reflected in-flight refreshes across tabs and reloads.

## v0.24.8

- Every provider's account row on the Agents page shows its reading age and a Refresh button to read usage immediately without spending quota or claiming resets.

## v0.23.2

- Claude Code can read subscription usage on a fresh gateway start while telemetry and automatic updates stay disabled.

## v0.23.0

- An optional Linux Claude Code gateway streams turns across subscription accounts, honors provider resets and keeps Fable on a separate route. The accounts page shows model routes.
- The cutover commands move refreshable logins from a stopped claude-unlimited store and can return the current logins in one step. Installing the unit leaves it off.

## v0.22.1

- Waiting for a job after its worktree disappears preserves its final report when the job finishes during the lookup.

## v0.22.0

- The accounts page opens with the latest snapshot and shows model usage directly on each provider’s row. Antigravity puts Neon and Carbon first.
- Pool status and placement check the running job index. Use `peeragent claude-pool status [--json]` to inspect Claude usage and preview routing.
- Each pool imports readings and events into SQLite. History keeps seven days of full detail, then one reading per hour for each account and group.

## v0.21.0

### Added
- The accounts page can sign in isolated Claude Code accounts, read subscription windows and preview general and Fable routing independently. Existing Claude sessions keep their current routing.

### Changed
- The overview groups compact account rows by provider. Expand one for usage history, recent jobs, sign-in, reset offers and limits.
- One usage limit per window replaces Stop at and Reserve. Automatic jobs move on at 90% used over five hours or 98% weekly by default. The stricter existing setting carries over. Explicit pins can still use remaining capacity.

## v0.20.1

### Fixed
- Signing a Codex account in from the accounts page works. Codex prints its sign-in address and one-time code in
  terminal colors even into a pipe, so the page read the address with a color code stuck to its end and never found
  the code, leaving nothing clean to open or copy. Codex's sign-in output is now read as plain text: the page shows
  the address as a link and the device code as plain text with a Copy button, then says whether the sign-in finished
  or failed (with Codex's reason) and updates the account.
- Every piece of Codex output peeragent shows is plain text, without terminal color codes: `codex-pool add` and
  `login` written anywhere but a terminal (a pipe, a log, an agent's shell), a Codex job's stderr, usage-read errors
  and priming failures. In a terminal, `codex-pool add` and `login` pass Codex's own output through as it is.

### Changed
- The page's Codex sign-in is the browser sign-in by default: the link opens OpenAI's sign-in page, which hands the
  sign-in back to Codex on this machine, with no code to copy. One browser sign-in runs at a time, since Codex's
  login server takes one local port. **Use a device code** keeps the one-time code flow for a browser on another
  machine.

## v0.20.0

### Added
- A Codex account pool (`peeragent codex-pool`) with usage tracking, reset claims, and per-account threshold sliders.

## v0.19.12

### Changed
- The Codex `astra` alias (and `gpt6.3-astra`) selects `gpt-6.3-astra`, default effort `high`. `gpt-6.2-astra` and
  `gpt6.2-astra` still select GPT-6.2 Astra explicitly.

## v0.19.11

### Changed
- `peeragent tell <job-id>` on a finished job with a recorded agent session queues the message as unread for that
  session's next `--resume` instead of refusing it, printing a one-line receipt (`queued for the session's next resume`).
  Finished jobs with no recorded session are still refused with the reason.
- A plain `peeragent --resume <session>` (blocking or `--async`) appends unread messages for that session after the
  given prompt, labelled as messages from the orchestrator, in order, each once, and marks them read once the turn is
  accepted. `--resume-unread` keeps working as before.
- `peeragent messages <job-id>` reports each inbox message's state (`unread`, `reserved`, or `read`) without consuming
  or mutating inbox state.

## v0.19.10

### Changed
- The Antigravity account pool drains an account's weekly limit before handing its jobs on. An account below 10% of
  any limit handed new jobs to a roomier account, so up to a tenth of a weekly limit sat unused until its reset, when
  it is lost. Now only a short limit (the 5-hour one, which refills within hours) hands on below 10%; a weekly limit
  hands on once it is spent, and the one turn that runs dry continues on the next account from its last words, as a
  job that meets a spent account already does. A hand-on's reason names the limit that caused it.

## v0.19.9

### Fixed
- A live job is never ended, or recorded failed, because another process held its lock. A worker whose progress
  record found the job's lock held past the five-second wait (the job's own `peeragent inbox`, stalled on a loaded
  machine, was the holder) ended the target and recorded the job failed with `acquire job lock ...: timed out after
  5s`. A progress event whose lock stays busy is now kept and recorded with the next event, and the records that keep
  the job's result (its process ID, a resume's inbox, its capacity-retry state and its terminal result) wait until
  the lock frees. Commands such as `tell`, `inbox` and `--status` keep the bounded wait.
- A `--resume` that names neither `--full-access` nor `--sandbox` runs with the access mode of the session's most
  recent job, as it already did with its model and effort. A resume of a full-access job ran sandboxed. The per-user
  index records each job's access mode, so a resume in a replacement worktree keeps it too.

## v0.19.8

### Fixed
- A Codex job that removes its own worktree, with the job store inside that worktree, keeps its result. A progress
  event racing the removal could find the record's folder half removed or made again by a lock, read it as present,
  and fail the run on the missing `job.json`; a job's record now counts as removed whenever its `job.json` is gone.
- On Windows, reading a job's `job.json`, `result.json`, index entry or archived result retries briefly while another
  process replaces the file, instead of failing with "being used by another process".

## v0.19.7

### Fixed
- A job that removes its own worktree before its final message keeps its result on every runner (Codex, Gemini over
  ACP, Pi), fresh or resumed. v0.19.5 kept it only when nothing touched the job folder after the removal, but the
  worker's target-output log write made the removed job folder again, so finishing found a folder without a record
  and kept nothing; and a resumed job's message-inbox settlement failed on the removed folder and ended the worker
  before it finished. The log is no longer written once the folder is gone, finishing keeps the result whenever the
  record is missing, and a resume's inbox, like a pool job's account record, has nothing to settle in a removed folder.

## v0.19.6

### Fixed
- A job launched from a Claude Code session now carries that session in `HEAVY_PARENT_SESSIONS`, so the session can
  manage (cancel, wait on) the heavy jobs the peer submits. The current heavy client's `--help` lists no subcommands,
  so the `heavy whoami` probe never ran, and the fallback read only `HEAVY_SESSION` and `CODEX_THREAD_ID`. The
  fallback now follows the heavy client's order: `HEAVY_SESSION`, `CODEX_THREAD_ID`, `CLAUDE_CODE_SESSION_ID`,
  `CLAUDE_SESSION_ID`. An inherited lineage is extended, and the target's own session variables are unchanged.

## v0.19.5

### Fixed
- A job that finishes after its worktree was removed (a builder that removes its own worktree at the end of its task)
  keeps its final result: progress after the removal no longer ends the run, nothing recreates the removed folder, and
  the result goes to the per-user index and archive. `--wait`, `--result` and `--status` return its real result, final
  message and exit code. Before, a waiter got `running` with exit 0 and no final message.
- While a job's folder is gone, `--wait` keeps waiting as long as its recorded worker is alive. A job that ended with
  its folder and kept no result (an older build's job, or a worker killed after the removal) reads `interrupted`, stop
  reason `worktree_removed`, summary `ended: its worktree was removed; its result was not kept`, and `--wait`,
  `--wait-any` and `--result` exit `6`. `--status` still exits `0`.
- A conversation resumed with `--cwd` in another folder is told in its prompt where it now works and where it last
  worked. A resumed Antigravity session kept its tools in the earlier, often removed, worktree.

## v0.19.4

### Changed
- A `--resume` with no `--agent` takes its agent from the session's earlier jobs (the per-user index and the jobs in
  `--cwd`). One whose earlier job can't be found, and that doesn't name both `--agent` and `--model`, is refused at
  launch (exit 2, no job started), listing the agent and model choices to resume it with; with both flags it runs as
  asked. A session with earlier jobs under two agents is refused and asks for `--agent`. Before, such a resume ran
  under Codex and a Gemini session failed in two seconds with "no rollout found for thread id".

## v0.19.3

### Fixed
- Priming an Antigravity pool account works on Windows. The priming launch is held in a Windows Job Object that ends
  with its launcher, and a detached `--async` worker joined that job, so every priming job ended "interrupted; the
  Antigravity turn was cut short". On Windows priming now runs in the foreground inside that job, and a timeout ends
  the whole tree; Unix keeps the detached job.

## v0.19.2

### Fixed
- Antigravity jobs on macOS no longer all end "failed: stop target group: operation not permitted". macOS answers a
  stop of a process group whose leader has exited with "not permitted", not "no such process"; once the leader's exit
  is seen, that answer means nothing is left to stop. A stop before the exit still reports the error.
- The account pool's spend reader opens its conversation stores on Windows (`file:///C:/...`, and a network share as
  `file:////server/share/...`); a relative store path is made absolute first.
- A job whose worktree was removed while the index last saw it running lists as `interrupted` with stop reason
  `worktree_removed`, unless a record still proves its worker alive. It no longer lists as running forever.
- `--jobs` and `--jobs --all` read each job on its own: a job that can't be read is one row with `read_error` (status
  `unreadable` when nothing else is known), a folder that can't be listed is one row, and the rest of the list prints.
  A row whose `job.json` was read keeps its own fields when a later read fails. The text form prints `-` for a missing
  job id or start time.
- The test suite builds and passes on macOS and Windows again: Linux-only tests carry a build tag or a stated skip.

## v0.19.1

### Fixed
- The plugin's committed binaries are current again. Their refresh had stopped at a size cap of 8 MB per binary, which
  the stripped builds outgrew (12 MB, with the account pool and ACP), so marketplace installs since v0.18.0 ran an
  older binary. The cap is 16 MB.

## v0.19.0

### Changed
- A new job names both `--agent` and `--model`; there is no default. A launch that leaves either out is refused at
  once (exit 2, no job started) with every agent's model choices listed. A `--resume` (and `--resume-unread`) keeps
  the earlier job's agent and model, and controls (status, wait, result, cancel) need neither. A launch that relied on
  the default ran silently on Codex's default model.

### Features
- A job that ends with messages sent to it that it never read says so: its summary opens with an `UNREAD:` line
  (count, oldest age and the resume command), the result carries top-level `inbox_unread` and `oldest_unread_age`,
  and `--wait` / `--wait-any` exit `5` so a waiter cannot take the result as clean.
- `peeragent --resume-unread <job-id>` resumes a finished job's session as an async job whose prompt is its unread
  messages.

## v0.18.2

### Features
- Antigravity (`--agent gemini`) accepts `--model opus` (`claude-opus-5-5`, Claude Opus 5.5 served by the Antigravity
  subscription) at `low|medium|high` (default `high`).
- An Antigravity quota stop ("Individual quota reached ... Resets in 131h5m8s") ends the job `usage_limited` instead of
  `failed`, and `metadata.usage_resets_at` gives the reset time.

- Antigravity account pool: `peeragent agy-pool add` signs a Google account in once from the terminal (named by its
  email unless a NAME is given; adding the same account twice changes nothing), and Gemini
  jobs then rotate across the pool by themselves. Each quota group (Gemini models; non-Google models) stays on one
  active account until it is spent, then moves to the account whose quota resets soonest; a job that meets an
  account's quota continues on the next one, and stops `usage_limited` with `metadata.usage_scope: "pool"` only when
  every account is spent. `--account NAME` pins a job; `agy-pool status`, `login`, `test`, `enable`, `disable`,
  `priority` and `remove` manage the pool; results carry `metadata.account` and `metadata.attempts`.

### Fixes
- A job starts in a folder that is not a Git checkout and is outside Codex's trusted projects: Codex gets
  `--skip-git-repo-check` on every start and resume, sandboxed or `--full-access`. Claude, Antigravity and Z.AI
  jobs already start in such a folder.

### Changes
- Antigravity account pool: a hand-off to the next account tells the fresh conversation the revision the work began
  at, what to check before repeating anything and the earlier conversation's last words; a resumed session continues
  elsewhere only with its first task, else it waits for its own account. A session belongs to the account agy opened
  it on (`metadata.session_account`), through the job index and archived results. Only resets agy named are
  remembered, a cadence needs three of them, and parallel stops keep the later deadline. An account enters
  `pool.json` with its state, and reads are consistent. Sign-in takes the code or the address Google
  lands on, trimmed; a pasted code shows until Enter sends it, then is erased; a code Google refuses stops agy and
  offers a fresh link (Try again on the page), and a sign-in with no code for ten minutes stops; none of agy's own
  output is shown. `agy-pool` alone shows the status and the accounts page's address. Pool starts drop `GEMINI_API_KEY`, `GOOGLE_API_KEY` and `GOOGLE_APPLICATION_CREDENTIALS`. Pool stops
  keep the pool's words in summaries, and `usage_resets_at` is rounded up.
- Antigravity (`--agent gemini`) runs through agy's ACP server (`agy acp`, 1.5.15 or later) instead of `agy --print`.
  The prompt travels over stdin and no longer appears in the process list; mode, model and thinking level are chosen
  from what the session offers; sessions made by `agy --print` resume. An Opus quota stop ("⚠ Third-party quota
  reached ... Resets in ...") ends `usage_limited`, and every Antigravity quota stop carries `usage_resets_at` (one
  hour on when agy names none). `metadata.agent_log_path` names agy's own log of the attempt in the job folder.
- Antigravity turns are classified from what agy types first: a trailing `⚠` report is a stop only when agy's log
  records the failure or the prompt's answer reports no usage, so agy 1.5's other stops (low credits, overloaded,
  verification, sign-in) no longer read as success and replies that merely mention an error no longer stop the job.
  Every wait on agy is bounded (setup, a silent turn, cancellation, shutdown), whatever agy started ends with it,
  results carry no account data and the transcript is private, a refused `--resume` prompt keeps its unread replies,
  and Gemini stops name Antigravity and `--agent gemini`. Gemini jobs on Windows need
  `PEERAGENT_GEMINI_ON_WINDOWS=1`.

## v0.18.1

### Features
- Add GPT-6.2 Sol and Astra support for Codex. The `sol` alias now selects
  `gpt-6.2-sol` and `astra` selects `gpt-6.2-astra`; explicit `gpt-6.1-sol`,
  `gpt-6-astra`, and older Sol IDs remain supported.

## v0.18.0

### Changes
- Antigravity (`--agent gemini` / `agy`) now defaults to `gemini-4-neon` at `high` effort and accepts only `neon`
  (`gemini-4-neon`, `low|medium|high|xhigh`) and `carbon` (`gemini-4-carbon`, `low|medium|high`).
- `agy` runs with `--output-format stream-json` for live progress, early `conversation_id` capture, structured error
  classification, and completion grace-period handling matching Codex, and omits the artificial `15m` print timeout.
- Trimmed `skills/peer/SKILL.md` under Antigravity's 24,000-byte body cap (moving deep references to
  `skills/peer/references/lifecycle-and-options.md`), added Antigravity as a first-class host target/monitor, and added
  `agy plugin validate --strict` to `scripts/validate.sh`.
- Codex effort defaults now derive per model (`xhigh` for Luna and Terra; `high` for Sol, Astra, and native default).

### Fixes
- Workspace-write Codex jobs store their inbox and job records under the checkout's `.peeragent/jobs` directory so
  inbox reads can lock and acknowledge messages in both main checkouts and linked worktrees.
- Guarded Claude native launcher inbox detection against inherited `CLAUDECODE=1` inside Antigravity (`ANTIGRAVITY_AGENT`).
- Exhausted Codex connection and transport failures before a completed model turn use `capacity_exhausted` and the
  existing `--retry-capacity` budget and backoff. Unrelated model and tool failures remain failed.
- Usage-limit summaries preserve the provider's reset time and explain why `--retry-capacity` does not retry them.
- Async text launches start with `job <id>`; an ambiguous argument immediately after `--text` gets a prompt-format hint.

## v0.17.1

### Changes
- The Codex `terra` alias selects `gpt-6.1-terra`, and `gpt-6.1-terra` is accepted as an explicit ID. The previous
  `gpt-5.6-terra` stays available by its explicit ID.

## v0.17.0

### Fixes
- A Codex usage-limit stop ends with its own terminal status, `usage_limited`. Its summary and `failure_reason` quote
  the provider's message, including the retry time when there is one. `--retry-capacity` doesn't retry it, because
  the reset is usually hours or days away.
- A failed job's `failure_reason` keeps the last provider error even when the closing `turn.failed` marker omits it.
  A resumed attempt's capacity or usage-limit stop keeps its classification instead of reading as a bare `failed`.
- A blocking call whose worker exits without a result reports that exit code and its log, instead of `interrupted`.

### Changes
- New job records live inside the checkout's Git directory (`<git-dir>/peeragent/jobs`, per worktree), so a job
  never leaves untracked files in a working tree, including another owner's worktree or an integration checkout.
  Outside Git, records stay in `.peeragent/jobs`. Every lookup (`--status`, `--result`, `--wait`, `--resume`, `tell`,
  `messages`, `--jobs` and the index) still finds jobs recorded in the old location.

## v0.16.0

### Fixes
- A job whose worker process is gone is no longer reported as `running`. Jobs record the worker's boot id, PID and
  process start time; `--status`, `--result`, `--wait`, `--wait-any` and `--resume` report a job whose boot or worker
  no longer matches as `interrupted`, a terminal state that keeps `agent_session` and the last message and that
  `--resume` accepts. Unknown identity is never treated as death, and PID reuse is guarded by the start time.
- A wrong `--cwd` reports `not_found` (exit 4) naming the folder searched, or uses the indexed folder when the
  cross-directory index knows the job, instead of reading as a failed job.
- A mistyped control word followed by a job id (for example `peeragent outbox <job-id>`), or a job id alone, is refused
  as an unknown command before any job starts. Put `--` before task text that looks like one, or use `--prompt-file`.
- An async launch in text mode prints its job id and the matching `--wait` command; a failed job's summary keeps its
  stop cause; `--jobs --json` is documented as JSON Lines.

### Features
- `peeragent messages <job-id>` prints a job's inbox and outbox messages, oldest first, with `--json` for JSON Lines.
- `say` documents its 2,000-character cap, and a refusal by the outbound rate limit names when the next send is allowed.
- Retained job metadata also records worker identity, so status and resume work after the worktree is removed.

## v0.15.1

### Fixes
- Keep compact job metadata in the cross-directory index after worktree removal,
  including the session, model/effort, final summary and finish time. `--jobs --all`
  discovers retained jobs; status/result reads fall back to an explicitly marked
  indexed summary, and resume still inherits settings in a replacement worktree.
  Retain at most 10,000 metadata entries updated within 30 days and cap summaries
  at 600 Unicode characters. Promote older retained result archives when needed.
- Use single quotes or `--prompt-file` in the peer skill's reply example so
  shell backticks do not execute before `tell` receives the message.
- Name OpenAI safety-filter stops in the result summary, preserve the provider's
  diagnostic in `metadata.stop_message` with `stop_reason: provider_safety_filter`,
  and warn that resuming the same session is likely to repeat the stop. Existing
  `failed` / `failure: policy_refusal` classification is preserved.
- Accept `--prompt-file <path>` for `tell` and `say`, combining positional text
  and file content in the same order and with the same blank-line separator as launch.
- Claude Code cache wrappers forward once to the active installed wrapper named
  by its installed-plugins record, so older PATH entries can pick up updates.
  Explicit binary and developer source paths retain precedence; missing records
  or JSON readers fall back to the current install. Codex has no equivalent record.

## v0.12.2

### Features
- Add a top-level `final_message` to result JSON: the job's complete final agent message as a plain,
  untrimmed string, so scripts no longer parse it out of `details`. It is `null` while a job runs (until
  the target reports its final message), after capacity or output-limit stops, and when the target
  produced no agent message. Failed jobs keep their last agent message. `summary` and `details` are
  unchanged, and text output already shows the message under details.

## v0.12.1

### Fixes
- Confirm replies to jobs without messaging as `queued for the next --resume (N pending)`.
  If no agent session is known, fail clearly without storing an undeliverable message.
- Use `capacity_exhausted` consistently in peeragent's capacity-stop summaries and text output,
  with a `--retry-capacity` hint. Preserve agent log text and document JSON `status` as the
  stable signal for scripts.

## v0.12.0

### Features
- Export `HEAVY_PARENT_SESSIONS` to delegated workers, preserving inherited lineage and appending the launcher
  owner from `heavy whoami`, `HEAVY_SESSION`, or `CODEX_THREAD_ID`.
- Add `pending_heavy_steps` and text warnings when a job finishes with owned heavy work still queued or running.
  Ownership follows process ancestry or the target session; missing or older heavy clients and unavailable
  dashboards are optional and never fail the job. Older clients are checked through help before subcommands
  so observation cannot accidentally submit a workload.

### Fixes
- Launch JSON reports the messaging state already recorded in the job instead of a default false value.
- `tell` to a job without messaging confirms that the reply is queued for its next resume. Resume prompts
  prepend all unread replies, labelled as messages sent while the job ran, with existing acknowledgement recovery.
- Result and wait summaries show the final handback, capped at 600 Unicode characters with an ellipsis. Full
  details and text output retain the complete message; capacity and output-limit recovery summaries stay explicit.

## v0.11.3

### Fixes
- Make the standard messaging preamble questions-only: never send status/progress updates or repeat the final
  handback's status. After asking, check the inbox every few minutes between steps until answered, while continuing
  independent work. Keep original saved preambles recognizable for messaging-support inference.
- Infer messaging support for jobs without a recorded flag from a saved messaging preamble or an outbound `say`;
  report the source instead of incorrectly calling v0.11.0/v0.11.1 jobs pre-messaging. Preserve missing legacy flags
  during lifecycle saves, and keep explicit recorded flags authoritative.
- Avoid a Windows test deadlock by discarding captured stdout to the platform null device. The old helper wrote a
  command's output before draining its pipe; v0.11.2's 4,105-byte help text could fill the Windows pipe. A bounded
  large-output regression covers this independent of host pipe capacity.

### Features
- Status, job listings and delivery confirmations show the oldest unread reply's age, with context that jobs read
  their inbox between long steps. JSON includes `oldest_unread_at` and `oldest_unread_age`; read entries and prompt
  reservations are excluded. Delivery remains distinct from acknowledgement.

## v0.11.2

### Features
- `tell` confirms delivery with the target job, agent, status, and locked unread count.
- New jobs record messaging support. `tell` and status warn when an older job has no recorded messaging preamble;
  replies still deliver and are carried on `--resume`.
- `--jobs [--cwd DIR] [--all]` lists jobs newest first, including agent/model, lifecycle, creation time, last message
  time and live session. The default scope is the selected directory; `--all` also includes indexed directories.
- Persist `agent_session` directly in `job.json` as soon as a target reports it.
- `--version` prints the running binary version; single and multiple status JSON carry it too.

### Fixes
- Classify Codex `max_output_tokens` stops as `output_limit`, retaining the session and resume command. Opt-in
  `--retry-capacity N` shares its additional-attempt budget with one immediate output-limit continuation per job;
  capacity stops retain their configured backoff. Repeated limits, missing sessions and spent budgets remain terminal.

## v0.11.1

### Fixes
- Windows: wait for the job lock instead of failing with "Access is denied" when another command has just released
  it. The released lock file can stay pending deletion for a moment, which made a `tell` that arrived while the job
  read its inbox fail. A lock that times out now reports the last error it saw.
- Windows: retry every atomic file replace (job state, inbox read state, the job index) for up to 450 ms while another
  process briefly holds the destination open, as the job index already did.

## v0.11.0

### Features
- Add `peeragent say "<text>"` for labelled messages to the recorded launching Herdr pane. The fixed origin/reply
  header cannot be omitted through this command; body header brackets are neutralized. Messages are limited to
  2,000 characters and three per five minutes per job, with timestamped sent/refused outbox entries.
- Add `peeragent tell <job-id> [--cwd DIR] "<text>"` and `peeragent inbox` for replies to running jobs. Commands
  inside jobs announce unread messages on stderr; inbox delivery and acknowledgement share a lock with writers.
- Give every target its job identity without terminal-control variables. All target prompts explain messaging;
  `--no-preamble` sends just the task. Resumes and capacity continuations carry unread replies into their prompts.
- Single/multiple status show unread/sent counts and last message time. Results include the ordered conversation
  after the agent message. Launcher addresses live in a separate user-readable-only file.
- Windows supports inbox/tell and reports `no launcher channel on this platform` for say.

### Fixes
- Keep carried replies unread through target startup failure, cancellation and capacity refusal; acknowledge only
  accepted turns. Reserve carried replies by attempt so the running inbox cannot deliver them again, while later
  replies remain readable. Recover abandoned reservations on the next read after a worker crash. Deduplicate alias-discovered jobs by recorded job ID so resumes include each reply once.
- Flatten Unicode separators, explicit direction formatting and common header-bracket look-alikes. Share one
  mailbox snapshot per job per command, and append outbound outcomes without rescanning history.
- Clarify that labelled messaging guides well-meaning same-user agents; it is not an adversarial boundary.

## v0.10.1

### Security
- Remove inherited terminal-control variables from every target agent by default, preventing use of the launching
  terminal's inherited control addresses to inject input that appears to be from the user. Applies to blocking,
  async, resumed and capacity-retried calls across Codex, Claude, Gemini and GLM.
- Add the deliberate `--keep-terminal-env` override and record it in job/result metadata. Authentication and ordinary
  shell settings remain available. The complete variable list is in [the terminal environment policy](docs/TERMINAL_ENV.md).

### Fixes
- Async CLI tests cancel and wait for their own workers to exit before removing temporary job files, preventing
  Windows cleanup failures caused by workers still holding `agent.log` open.

## v0.10.0

### Features
- `--wait-any <job-id>...` blocks until the first of several jobs finishes and prints that job's terminal result,
  with `--wait`'s exit semantics. `job-id@directory` names an unindexed job. An unknown id is a usage error before
  any wait.
- `--status` accepts several job ids and prints one compact record per job: status, model, effort, session,
  start time, capacity backoff, and head commit. JSON by default, `--text` for a table. Single-job output is
  unchanged.
- A Codex job's session id is recorded as soon as Codex reports it, so `--status`, `--result` and a later `--resume`
  have it while the job runs and after a cancel.
- Terminal results always carry the agent's final message untruncated, or a pointer to the file holding it, across
  running, failed, cancelled and capacity-retried jobs.
- `--retry-capacity` is described beside `--async` in help, the README and the skills.
- Single and multi-job status show the last Codex event time and a short agent-message preview from a bounded log tail.
  `agent.log` fills while the job runs; full reports remain in `message.txt`.
- Every CLI launch, including blocking and resumed calls, carries its job id in JSON and text.
- Resumes refuse with exit 2 when the same agent session has a live running job, naming the job and wait/cancel commands.
  `--allow-concurrent-session` permits intentional overlap; terminal jobs and exited processes do not block.

### Fixes
- An async Codex job that logged its final message and `task_complete`, but never exited, stays `running` no longer.
  A terminal event starts a short completion grace, after which only the job's own process tree is stopped. Any new
  agent activity during the grace cancels it, so a session that continues after `turn.completed` isn't cut off.
- Cleanup keeps ownership of the job's process group until its last signal, so it can never signal a process-group
  number the system has reused.
- Pipe draining has no timeout before completion, so a launcher that starts the agent in the background and exits
  no longer cuts the agent off.
- Cancellation reaches the whole job even when a large prompt is still being written to a descendant that holds stdin.
- Blocking launches retain and collect their worker's exit. A worker that exits without a terminal result now fails
  with its exit status and log path instead of hanging the caller. Exited, uncollected Unix workers no longer block resumes.
- Recognize model-capacity failures during remote context compaction, retaining terminal-event precedence and opt-in retries.
- Capacity results and status explain the stop and show the resume command before the last agent message.
- Retry-option errors and help explicitly require `--async --agent codex`, including with `--resume`.

## v0.9.1

### Fixes
- Windows: concurrent writes to the same job or session index entry retry
  briefly when Windows denies the replacement, instead of warning and leaving
  the entry missing.
- Windows: path-handling tests expect the absolute working directory each
  platform produces, so the Windows test suite passes again.

## v0.9.0

### Features
- `--retry-capacity N` (async Codex jobs) resumes the same session after a
  "model is at capacity" stop, under one job id, waiting `--capacity-backoff`
  (ten minutes by default) between attempts. A capacity stop now ends with its
  own terminal status, `capacity_exhausted`, carrying the session to resume.
- `--wait`, `--status`, `--result`, `--cancel` and `--resume` find a job or
  session from any directory through a private per-user index; `--cwd` still
  wins when given.

### Fixes
- Unknown options and empty option values are usage errors (exit 2) before any
  job starts; previously `--list` or `--background` started a real job. Task
  text that begins with a dash still works after `--`.
- Only a capacity stop is retried: the job's terminal event decides, so an
  ordinary failure after an earlier capacity warning is never retried.
- Codex's "Orphan custom tool call" diagnostics are filtered from the visible
  error output and kept in the raw log.
- The source shim keeps the program's exit code from any working directory.
- Windows: v0.8.2 and v0.8.3's shim launch fixes are included.

## v0.8.1

### Features
- Add GPT-6.1 Sol support for Codex. The `sol` alias now selects
  `gpt-6.1-sol`; explicit GPT-6 and GPT-5.6 Sol IDs remain supported.

## v0.8.0

### Features
- Add GPT-6 Sol and Luna model IDs for Codex. The `sol` and `luna` aliases
  now select GPT-6; explicit GPT-5.6 model IDs remain supported.

## v0.7.0

### Features
- Add GPT-6 Astra support for Codex: `astra` alias and `gpt-6-astra` canonical
  model id, positioned as the flagship tier above GPT-5.6 Sol.

### Fixes
- Version the Antigravity plugin manifest (`plugin/plugin.json`) with releases:
  `scripts/bump.sh` now bumps it alongside the other manifests and
  `scripts/validate.sh` fails when its version drifts from the release
  version.

## v0.6.0

### Features
- Default Gemini delegation to Gemini 3.7 Flash at high effort, with selectable Flash/Pro families and native Antigravity model and effort flags.
- Capture Antigravity structured output and conversation IDs for reliable results and resume support.
- Run Gemini autonomously with edit auto-approval, tool auto-approval, and terminal sandboxing; `--full-access` additionally removes terminal isolation.
- Add `--wait <job-id>` so native host background monitors can stay attached to an async peeragent job and receive its terminal result.

### Removed
- Remove the bundled MCP adapter and plugin registration. Detached MCP work has no portable completion wake-up, while blocking MCP calls compete with host timeouts; the plugin now uses the bundled CLI completion boundary.
- Remove the opinionated `peer-review` orchestration skill. The general `peer` skill remains the single way to give hosts access to other local agents.

## v0.5.1

### Fixes
- Repair Codex plugin MCP packaging so the bundled server uses the standard `.mcp.json` contract and starts from the plugin root.
- Validate the packaged Codex MCP configuration with the real plugin-relative working directory.

## v0.5.0

### Features
- Add a stdio MCP server with typed `delegate`, `job_status`, `job_result`, and `job_cancel` tools backed by shared application services.
- Bundle MCP server configuration and guidance for Claude Code and Codex plugins.
- Add GPT-5.6 Luna, Terra, and Sol model aliases for Codex and Fable model support for Claude.
- Ship the first-class Pi package alongside Claude Code and Codex marketplace packaging.
- Harden asynchronous jobs with durable prompt/PID state, guarded terminal transitions, process-group cancellation, and robust child cleanup.

### Security
- Reject malformed and path-traversing async job IDs at input and storage boundaries.

### Fixes
- Prevent inherited Go test-helper state from launching peeragent recursively.
- Avoid Gemini sandbox false-positive authentication and timeout failures.
- Preserve cleanup when detached-process PID persistence or process release fails.

### Refactor
- Centralize agent identities, aliases, prompt names, and display names in one typed registry.
- Centralize persisted lifecycle statuses and terminal-state membership.
- Share target-adapter runner test support without weakening target-specific assertions.

### Documentation
- Document MCP setup, Pi packaging, supported models, async job controls, and the current repository layout.
