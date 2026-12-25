# Moving Claude Code sessions to peeragent

The Linux gateway is a separate user service. Installing peeragent or
restarting the [accounts page](http://127.0.0.1:4319/) leaves it off.
Only the operator starts the cutover. Keep the old application, service
unit and settings installed for rollback.

## Settings and sessions

The user-level `~/.claude/settings.json` environment points
`ANTHROPIC_BASE_URL` at `http://127.0.0.1:4317` and supplies
`ANTHROPIC_AUTH_TOKEN`. No project-level `.claude/settings*.json` routing
override was found in the development checkouts or worktrees. **No
settings change.** Keep both entries and leave `ANTHROPIC_API_KEY`
unset. The switch changes which service owns that exact address.
Peeragent compares local authorization against the existing local grant
in place. The upstream receives only the selected account's authorization.
Leave the local grant files installed. Never print settings, grants,
credentials or the contents of the accounts page in a handback.

- Finish all in-flight turns and tool calls before stopping either service.
  An open stream cannot transfer. Pause new turns and automated launches
  during the gap. Check tool side effects before resuming interrupted work.
- Idle Claude Code sessions on the shared grant can stay open. Their next
  request connects to peeragent. A stale connection may need a retry.
  Existing per-profile and distributed grants keep their original 30-day
  expiry. A session pinned to an unsupported profile must finish first.
  In-memory branch assignments and prompt caches do not migrate.
- After cutover use plain `claude` and `claude --resume` from the original
  project. They keep the usual home, transcripts, plugins and permissions.
  Avoid `cu code` and `claude-unlimited code` while peeragent owns the port.
  Those launchers expect the old control API and can try to start its daemon.
  No new legacy session grants are issued. Resume an expired grant with
  plain Claude Code for automatic routing.
- Subagents share the session's authorization. An enabled forced subagent
  account takes precedence. An explicit profile pin stays on its account,
  including on a provider error. Distributed sessions balance separate
  branches by session, agent and model family, keeping up to 512 recent
  assignments for one hour of inactivity. Ordinary sessions follow the
  model routes on the page unless split mode is enabled. A cold prompt cache can increase usage.
- Finish or redirect clients that need Codex translation, API-key profiles,
  desktop integration, usage reset claims or the old dashboard. The listener
  serves Claude subscription Messages, token counting and the model list.
  It does not replace the other proxy features or launcher-specific model
  and context overrides.

## Switch on approval

The disabled unit is installed with `peeragent claude-pool install-service`.
It uses the stable `~/.local/bin/peeragent` launcher and finds Claude Code
in `~/.local/bin`. The following steps assume the default user services and
the same pool root as the page. Run them as the signed-in desktop user.
Wait for the quiet point above. Stop on any failed command.

```sh
systemctl --user daemon-reload &&
systemctl --user disable --now claude-unlimited.service &&
peeragent claude-pool import &&
systemctl --user enable --now peeragent-claude-gateway.service
```

The last step points traffic at the new listener. Wait for the first
staggered usage reads. Repeat the following check until the gateway reports
fresh usage and a usable Opus route. It prints no labels or login data.

```sh
peeragent claude-pool check
```

Start a fresh session with `claude --model opus` and ask for a short
reply without tools. Verify streaming and the account on the page. Verify
a second turn in an idle or resumed session and a subagent before releasing
queued work. If a Fable route is available, verify **Use for Fable** moves
only that model. Roll back on an unexpected route, login prompt, persistent
missing usage, dropped output or a local authorization failure.

## Switch back

After draining in-flight work, run one command.

```sh
peeragent claude-pool rollback
```

It disables and stops the gateway, reserves the address, converts the
**current** native logins back to the original Linux store, removes those
logins and imported rows from peeragent, then enables and starts
`claude-unlimited.service`. Confirm a fresh turn. The old settings, profile
labels and thresholds remain in place. Changes made to peeragent's limits
do not transfer back. A later import reuses the marked folders.

A refusal during import preflight moves no logins. If this was the first
attempt, restore the untouched service with
`systemctl --user enable --now claude-unlimited.service`. If the move was
interrupted, keep both services stopped and repeat the interrupted command.
The pending marker blocks probes and gateway startup. A matching pair left
between writing and removing a record can be reconciled. A conflict, missing
record or changed account identity requires investigation before restarting
either service. Never restore a stale backup of a rotating refresh token.

## Login ownership and routing

Import first reserves the loopback port and checks the old daemon PID.
It validates the entire subscription batch before moving any login.
Linux disk records must contain a refreshable login. Keyring-only and
pasted access-only records are unsupported. Duplicate grants, duplicate
labels and unrelated destination folders stop the batch. Valid pool labels
stay unchanged. Email-shaped or invalid labels get a stable private alias
based on the local profile ID. The original label stays in the old config.
Only subscription profiles move. Enabled, automatic, priority, forced
subagent and five-hour check settings carry over. Fractional thresholds
round down to a whole percentage.

A private `CLAUDE_CONFIG_DIR` per account lives under
`~/.config/peeragent/claude-pool/accounts` by default.
`PEERAGENT_CLAUDE_POOL_DIR` overrides the pool root. The transfer writes
the native login with mode 0600, syncs it, replaces the source with the
old store's deletion marker and asks Secret Service to clear any mirror.
The marker prevents fallback even if that optional clear fails. No export,
backup or token enters pool state, quota history or command output.
Claude Code owns refresh. The gateway reads the current native access
token for each attempt. CLI login, usage and transfer operations share a
lock. A rejected grant gets one native check and an unchanged rejection
requires **Sign in again**. Revocation or expiry can still require user
action. Sign-in opens a new Chrome window with the same dedicated profile used for
saved resets. Imported subscriptions keep their saved email on the private
page after logout. A completed sign-in that disagrees with the saved
subscription is signed out and the row stays unavailable.

The gateway polls enabled accounts through Claude Code's `get_usage`
control while idle and busy. The page shares the five-minute probe clock.
The control sends no prompt. The CLI runs with telemetry, error reporting
and automatic updates disabled. Its broader nonessential-traffic switch
would also block usage reads. Replies can omit windows and reset times.
A missing model window falls back to shared capacity. Partial Messages
headers update only the reported windows. Each window's last reading
counts for routing and limits until its reset or a newer reading. If the
reset time is unknown, a spent window waits for a new reading. The page
shows the reading's age separately from account status. It displays the next
automatic account per family and the last completed account when different.
With the gateway off it shows a preview.

`peeragent claude-pool check` requires fresh readings for every enabled
account. A reading over ten minutes old can keep that diagnostic waiting
even while the account serves turns. Use `peeragent claude-pool status`
to see which routes work.

After a restart, a pool with readable SQLite usage data can rebuild a
zero-byte `state.json` on the next routing change. Account settings and
usage survive, but prior routing choices and temporary holds in that file
are lost. An unreadable configuration or a partially written routing file
still reports an error.

The five-hour and shared weekly limits apply to all models, including
Fable. Each model week limits only that family. A full window with a known
reset stays spent across partial reads until that reset or a newer reading
of the same window. A Fable 429 without a named shared rejection holds
only Fable. The account badge shows availability for the selected model.
Pausing routing leaves the badge visible and stops automatic usage reads.

Fable keeps its own account, even when general work moves. On a fresh
choice it prefers the earliest Fable reset (weekly reset if missing), then
account priority. Other work keeps an eligible route and on rotation favors
subscriptions that have spent their Fable week, then the earliest model
reset or weekly reset, then priority. Explicit pins bypass configured
thresholds but respect full windows and provider holds.
The gateway honors independent model holds, shared resets and Retry-After.
A 5xx, a 529 (overloaded) or an unreachable provider says nothing about the
account that met it. The gateway tries that account three times, with two- and
four-second delays extended by a Retry-After of up to 30 seconds, and then
hands the status and Retry-After to the client, which retries by itself. No
account is paused, and no other is tried for it.

A 429 that names a spent window holds the account, or only that model, until
the window's reset. A 429 that names none gets the same three tries, then
pauses the account for its Retry-After, or for 30 seconds doubling to 30
minutes with each failure that comes after a pause has ended; requests that
fail together count once. A refused permission (403) pauses it the same way.
The request then goes to the next eligible account. When none can serve, the
response reports the earliest known recovery.

A 401 that survives one renewal marks the account as needing sign-in. While it
still has a login, the gateway tries it again with a usage read every ten
minutes and clears the mark when that succeeds.

For 400, 404, 413 and 422, which concern the request, the provider's own JSON
error goes to the client unchanged: Claude Code compacts on "prompt is too
long".

Request bodies are bounded at 128 MiB. Each session can run 40 requests at once, shared by its subagents.
A full session queues its own requests while other sessions can still start.
Each subscription serves up to 80 requests across all sessions and models.
Requests waiting for a slot recheck routing before sending.
Requests with no session identifier share a separate allowance. Each holds its
place through streaming, retry waits and recording the outcome. The page
shows active and queued requests. `peeragent claude-pool status` also shows
completed turns and upstream rate limit responses since gateway start.

The gateway routes from memory, so no answer waits for the pool's disk. Usage
and the account that served apply here at once and are written together every
ten seconds, or with the next urgent write; a crash loses only those. A limit,
a pause or a sign-in stop is written before its request goes on. A change by
another process is seen on the next request. The pool keeps every written
reading for two hours, then the last of each hour for 90 days. Each attempt still
reads the current Claude Code login. The gateway only rewrites the account
identity inside message metadata and preserves the rest of the prompt.

`peeragent claude-pool compression on` lets the gateway gzip request bodies of
32 KiB and more to `api.anthropic.com`, at the fastest level. Every turn sends
its whole conversation, so this is most of what the gateway uploads. It is off
unless turned on: Claude Code compresses such requests only on a direct
connection, so through the gateway it adds a `Content-Encoding` header they do
not otherwise carry. The setting is read for each request and needs no
restart. If Anthropic answers a compressed request with 400 or 415, the
gateway sends it once more uncompressed; if that succeeds, it compresses
nothing more until it restarts, and `status` says so. A gzip body from a
client is unpacked for routing and then sent on under the same setting.
The upstream socket timeout is 15 minutes per operation. Client cancellation ends the request.
A partial stream is never replayed or promoted as a successful turn.

## Split mode

Split mode applies to ordinary automatic traffic except Fable. **All
available** (a zero top count) scans enabled automatic accounts by priority,
breaking ties in configuration order. It skips signed-out accounts, holds,
missing usage and spent limits for the requested model. It counts
each available subscription once and fills vacancies from the rest of
the pool, including newly added accounts. **Top priorities only** fixes a
range of distinct subscriptions before checking availability.

Each selected subscription gets a session before another gets a second
one. Within that preference, the next session goes where the tightest
applicable usage window has the most room per session, counting the
proposed session and concurrent starts. Existing pins stay in place while
their accounts can serve the model.
Requests without a session ID use the split without recording a pin.

The routing file keeps the session ID hash, account, model family and time
of the last successful turn or manual placement. Pins survive restarts and
expire after a week of inactivity. Only the last hour counts toward load.
The page and status show the next new session per family and recent counts.

**Force rebalance** includes recent pins and live Claude Code session IDs
from the interactive client's session metadata. It previews counts only.
**Rebalance once** recomputes with current limits and keeps assignments
that fit the new distribution. Open sessions with no recorded family use
shared capacity until the next request identifies the model. A still
streaming response cannot supersede a newer manual assignment.

## Offline rehearsal

Run `go test ./internal/claudepool -run '^TestCutoverRehearsal$' -count=1`
on Linux. It uses a throwaway home, three invented subscriptions, a fake
Claude Code command, ephemeral loopback ports and a fake upstream.
The same session received the first stream chunk before the response
finished. The next Opus turn moved at 80% five-hour use. Fable took over
on a third account and Sonnet kept the second. A pinned turn retained its
account. The reverse move removed the imported accounts. The rest of the
package tests cover returning a renewed grant, interrupted moves, live
listener refusal, invalid authorization, provider errors, holds, retries,
disconnection and truncated streams. A second rehearsal ran the installed
Claude Code executable inside a private Linux network namespace with
only loopback available. A fake HTTPS provider supplied usage, refresh
and streamed Messages responses. Both a current and an expired synthetic
login passed readiness. A fresh Claude Code process received streamed text
through the gateway using the same settings keys. The reverse move returned
the rotated grant. Service commands were simulated. Real subscriptions and
live session reconnection remain checks for the approved switch.

## Restarting

`install-service` writes `peeragent-claude-gateway.service` and
`peeragent-claude-gateway.socket`. With the socket enabled, systemd holds the
address: a stopping gateway takes no new request, lets the running answers end
for up to five minutes, and new requests wait at the socket for the next
process. Answers still running after five minutes are cut. A gateway installed
before v0.42.8 listens by itself and cuts its answers when stopped, so the
change to the socket does so once:

```sh
peeragent claude-pool install-service
systemctl --user daemon-reload
systemctl --user stop peeragent-claude-gateway.service
systemctl --user enable --now peeragent-claude-gateway.socket
systemctl --user start peeragent-claude-gateway.service
```

Afterwards `systemctl --user restart peeragent-claude-gateway.service` is
enough. To stop the gateway for good, stop the socket too, or the next request
starts it again.
