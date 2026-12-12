# Moving Claude Code sessions to peeragent

## What works now

The local accounts page owns an independent Claude pool. Add each subscription
under a chosen label and complete Claude Code's browser login. Each gets a
private `CLAUDE_CONFIG_DIR`. While the page is open, peeragent asks that CLI
for `get_usage` over stream JSON, without a prompt, at most once every five
minutes per enabled account. It skips transcript analysis. Only numerical
windows, reset times and supported model categories enter quota history.

The **routing preview** shows what this pool would choose. It cannot tell
which account serves an existing Claude Code session. Neither signing in nor
changing the preview moves a session. There is no connection to the existing
proxy, import of its data, or new default for Claude jobs.

Claude Code's experimental usage reply can omit an entire window, return a
null percentage or omit a reset. Model rows can be absent on a cached reply
or filtered by Claude Code. A missing Fable reading means unknown, never
a measured zero. Selection falls back to shared limits when the model window
is absent. A reading older than ten minutes stops qualifying. Claude Code
does not expose reset grants through this control. The status line only
supplies a subset of windows after a response. Keep manual claims with the
provider until Claude Code exposes them. Never recover a missing field by
opening the credential store.

## Feature coverage and remaining work

| Existing capability in claude-unlimited | Peeragent path |
| --- | --- |
| Subscriptions, refresh, reauthentication, enablement, priority and manual pins | Use native login and refresh in each isolated folder. Recreate labels and limits by hand. Add explicit launch pins and report authentication failures without account identity. |
| Staggered idle and busy polls with persistent backoff, weekly-only subscriptions, optional five-hour check and manual reset grants | Extend page-driven reads to a resident scheduler with jitter and persistent provider backoff. Accept weekly-only readings. Support disabling the short check for uncapped plans. Keep unknowns visible. |
| Separate short and weekly cutoffs, model-specific weekly limits and sticky rotation | Use the page limits, including independent model overrides. Keep the general account while eligible. On rotation filter by shared and requested-model capacity first. Prefer Fable-spent subscriptions for other work, then earliest model reset, falling back to weekly reset, then priority. |
| Independent model routes, manual takeover of Fable or other models, branch and subagent pins | A Fable-only stop moves Fable alone. Keep that choice until unavailable or explicitly moved. Changing general leaves Fable where it was. Merge coincident choices, drop disabled ones, and keep explicit pins from moving automatic routes. Apply this per request only after the transport supports it. |
| Local Messages proxy, native model aliases, context checks, streamed replies and retry | A launch wrapper can select an account per process. Mid-session rotation needs a supported Claude Code transport that preserves request and tool identifiers, cancellation, streaming and model changes. Test large inputs, bounded buffers, timeouts and disconnected clients. |
| Provider errors and exhausted pools | Keep actual provider holds separate from configured limits. Expire each on its own reset. Respect Retry-After, cool down permission failures, request fresh login for invalid auth, and return the earliest recovery when all accounts are held. Never replay a partial stream or promote a failing account. |
| Dashboard, current activity, history, costs, project totals, notifications and widgets | Track account and model on jobs, then compare routing events, live activity and quota history with native readings. Add cost and project summaries only where measurements support them. |
| API keys, other gateways, Codex translation, catalog and pricing, speech, desktop integration, backups and updater | Leave these in the existing service for clients that need them. Peeragent's direct Codex pool does not replace protocol translation. Do not migrate secret bundles. |

## Cutover and rollback

1. **Enroll separately.** Leave the existing daemon, launcher, environment
   and settings alone. Add one account at a time. Confirm login isolation,
   model windows and local reset times in Claude Code. A mistaken browser
   choice can duplicate a subscription. Additional polls can hit provider
   limits. Disable that row and investigate before adding more.
2. **Compare choices without traffic.** Exercise weekly-only, missing,
   stale and recovered readings, shared exhaustion, simultaneous model
   limits, Fable-only takeover and independent reset, pins and disabled
   accounts. Compare previews against user-observed behavior. No request
   should run twice. Block rollout on unexplained mismatches.
3. **Pilot fresh launches.** Build an opt-in launcher that picks the model's
   account, sets its config directory for that child alone, removes inherited
   proxy overrides and starts native Claude Code. Check project settings
   for conflicting routing before launch. Try one disposable session. This
   changes which local history and plugins the child sees. Resume a session
   on its original account and launcher. A process-level choice cannot move
   individual turns between accounts.
4. **Require a transport decision before proxy parity.** A usage control
   cannot forward Messages requests. Only pilot a peeragent loopback gateway
   if an approved provider interface can serve authenticated requests
   without handing subscription credentials to peeragent. Otherwise keep
   claude-unlimited for seamless rotation. With that interface, use a new
   port, point only a test child's `ANTHROPIC_BASE_URL` at the peeragent
   listener and use a scoped local session grant. Verify native aliases,
   long streams, cache affinity, model changes, retries and forced pins.
   Commit route changes on successful turns only. A failed stream needs
   human review before retrying tool work.
5. **Switch new sessions gradually.** Once parity holds, change the user's
   launch shortcut for new sessions only. Keep the old proxy running until
   every old session and client has drained. Changing global settings or
   restarting that daemon can strand active streams.
6. **Switch back** on wrong-account selection, missing tools, unexpected
   spend or lost streams. Stop admitting new sessions to the pilot. Restore
   the previous launch shortcut and start fresh sessions with
   `claude-unlimited code` and their original environment. Let existing
   pilot turns finish on their original listener. Check tool side effects
   before resuming interrupted work. Keep both sets of config folders
   separate. Retire the old service only if no client needs its features.
