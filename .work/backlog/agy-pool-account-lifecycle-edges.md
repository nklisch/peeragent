---
id: agy-pool-account-lifecycle-edges
kind: story
tags: [infra]
created: 2026-12-01
updated: 2026-12-01
---

# The account pool's remove, reuse and file writes hold under concurrency

What is left of the account pool's stage-2 reviews after their fix round, each rare in single-designer use:

- **Remove, then add the same name.** `Remove` drops the account under `pool.lock` and deletes its folder after the
  lock is released; an `add` of the same name in between can prepare or adopt a folder the old remove then deletes.
  Rename the retired folder to a unique path while holding the lock, then delete that path, and make prepare and
  adoption coordinate with that transition (`internal/agypool/accounts.go` `Remove`, `Store.Adopt`).
- **Remove scans the job index under `pool.lock`.** A large index or a slow disk can hold the lock past its five
  seconds and make concurrent jobs fail to choose or record. Check running jobs outside the lock, then remove under
  it.
- **An add that fails after adopting its folder** leaves the folder under the account's name with no entry in
  `pool.json`; the next add of that name refuses ("a folder for NAME is already there").
- **Durable pool writes.** `jobs.AtomicWriteFile` writes a fixed `PATH.tmp` with no `Sync` before the rename, so a
  power loss can leave an empty `pool.json` or `state.json`; Windows `Load` does not retry a sharing violation
  while another process replaces a file.

## From the staggered weekly windows

- The one-time move of priming records from `quota.json` into `prime.json` drops them without writing `prime.json`.
  No live records existed at the deploy, so it moved nothing. Delete the move, or write `prime.json` when it moves
  records.
- A retry may prime again a week that the failed attempt did start: one tiny prompt, with no lockstep.
- If serve stops between launching a priming job and reading its id, that worker has no handle. Systemd stops it with
  the service.
