---
id: gemini-pool-account-naming-under-a-busy-job-lock
tags: [gemini, agy-pool, locks]
---

# A Gemini Pool Job's Account Naming Fails on a Busy Job Lock

A pooled Gemini job names its chosen account in its own record (`internal/app/pool.go`, `jobAccountRecorder`) inside
the pool's `pool.lock` (`internal/agypool/port.go`, `next`). That write keeps the bounded five-second job-lock wait:
another live process holding the job's lock past it fails the account choice, and with it the attempt. The rest of the
worker waits for a busy job lock until it frees, but waiting without bound here would hold `pool.lock`, and with it
every other Gemini job's account choice, for as long as the job's lock stays held.

What becomes true: contention on a pooled job's own lock never fails its attempt. Two shapes to weigh:
- name the account after `pool.lock` is released, waiting for the job's lock then (the pool's choice stands on its
  own state; the job record and index entry follow);
- keep the naming inside `pool.lock` but treat a busy job lock as "named later", writing it with the job's next
  record.
