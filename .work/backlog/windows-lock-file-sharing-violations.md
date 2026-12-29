---
id: windows-lock-file-sharing-violations
kind: story
tags: [infra, tests]
parent: null
depends_on: []
release_binding: null
created: 2026-12-29
updated: 2026-12-29
---

# Lock files meet sharing violations on Windows

On Windows, jobs that wait on one lock at the same time can fail. A launch or a
job ends `failed` with `open ...\pool.lock: Access is denied`, `The process
cannot access the file because it is being used by another process`, or a wait
of two minutes on a holder that let go long before.

`lockFile` in `internal/jobs/file_lock.go` reads the owner file with
`os.ReadFile` and returns any error but "not found", and it ignores a failed
`os.Remove` when it releases the lock. Windows refuses to open a file that is
being deleted, and to delete one that another process has open, so a waiter's
read can fail the waiter, or leave the holder's file behind while the holder
lives. `jobs.ReadFile` and `replaceFileWithRetry` already retry these errors
elsewhere (`contention_windows.go`).

Seen in `TestJobsStartedTogetherShareTheActiveAccount` and
`TestALaunchWaitsOutABusyPool` when several copies run at once, on v0.42.19
without other changes too. The second test's own `busyFor` ignores the same
failed delete.

A fix retries the read and the delete for the same bounded time. It is small;
it needs a test that holds the file open while a waiter reads and a holder
releases.
