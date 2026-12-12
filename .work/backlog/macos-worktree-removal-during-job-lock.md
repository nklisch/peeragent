---
id: macos-worktree-removal-during-job-lock
kind: story
tags: [infra, tests]
---

# Preserve the report when macOS rejects a job lock during worktree removal

The macOS job in [the test run](https://github.com/nklisch/peeragent/actions/runs/48937691437/job/150514881544)
failed intermittently in
`TestEveryRunnerKeepsItsResultWhenItsWorktreeIsRemoved/codex/resumed/removed`.
The wait returned a failed result with an empty final message. Opening
`lock.guard` under the disappearing job directory returned `invalid argument`.
The following macOS run passed with the same runner and locking code.

Reproduce the race between the directory check and opening the lock in
`internal/jobs/store.go`. Check whether the job record has actually disappeared
before treating a failed lock acquisition as removal. Preserve unrelated
filesystem errors. The final report should reach the caller once, without
recreating a removed directory.
