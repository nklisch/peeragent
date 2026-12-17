---
id: durable-turns-and-registered-waits
kind: feature
stage: implementing
tags: [infra, tests, docs]
parent: null
depends_on: []
release_binding: null
created: 2026-12-17
updated: 2026-12-17
---

# Durable turns and registered waits

A peer turn that ends waiting on jobs is resumed exactly once, from a typed record of the jobs it registered, never
from its final message read as prose. Its record and inbox outlive the deletion of its worktree, and its launcher finds
it by session or checkout without a slow unscoped listing.

From voxlar-dngjen's Agent Tooling Rebuild epic, settled [approved]: a runner registers its wait set explicitly with
`peeragent park`, and waiting and resuming move from `model-pick wait` to `peeragent wait`. Read voxlar-dngjen's
`.work/attachments/agent-tooling-review/design.md`, "The other repositories" (peeragent), "The records"
(continuation) and the settled points on waits and peer turns. This is peeragent's part of voxlar-dngjen's stage 9,
agent sessions with durable turns and registered waits (`.work/active/agent-sessions-durable-turns-registered-waits.md`
there). model-pick retires `wait` after this, in the workstations repository's
`.work/active/retire-model-pick-wait-for-peeragent-wait.md`.

## What becomes true

- **A scoped lookup:** `job J --json`, and `list --session S | --checkout C`, so a launcher, heavy's ownership checks
  and voxlar-dngjen's `tools/studio_ledger` read one job or one scope without scanning storage paths.
- **Durable storage for every launch,** those outside Git included. The inbox follows the session across a rebind.
  Git launches already keep their records in age-limited user storage across worktree removal (v0.25.2).
- **`park H... [--first] [--optional H]`,** checking each handle with its runner (heavy's handles through heavy's
  `--json`), with already-ended members counted at once.
- **A sealed wait set at turn end,** with the turn-end kind (suspended, finished with its declared report kind,
  canceled or limited). The end receipt lists any live job carrying this turn's peer id outside the set, for the
  follower to add or leave; nothing resumes or cancels on it.
- **`finish --report`,** with the return kind declared at launch.
- **`wait J`,** resuming once by a unique resume claim `(session, sealed turn)` recorded with the spawned job's id in
  one transaction before the spawn. An uncertain spawn is reconciled by recorded process identity.
- **A launch accepts a caller key,** so a judge part relaunched by its close never starts a second turn.
- **A resume whose workspace was deleted** is refused, or continued fresh with its origin and pending mail.
- **The launch receipt prints `peeragent wait J`.**

## Out of scope

- Choosing who runs a turn: model-pick keeps it.
- heavy's receipt printing the `park` line inside a peer turn, and `heavy --mine --unwatched`: heavy's own items in the
  workstations repository.

## Closes when

Two followers racing to resume one sealed turn start one job; a turn parked on two heavy jobs resumes once when both
end, and once on the first with `--first`; a launch outside Git keeps its record and inbox after its folder is deleted;
a relaunch with the same caller key returns the first job; `list --session` answers without scanning every job.

## Related backlog

- "Answer an agent's last inbox check after it removed its own worktree" (`inbox-check-after-own-worktree-removal`):
  the inbox following the session covers it; close it with this feature if its case passes.
- "Notify a launcher when a detached job completes" (`completion-notification-or-detached-wait-exit-file`): `wait J`
  and the sealed wait set answer a parked turn's resume; a launcher's own completion signal stays that item's.
