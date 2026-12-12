---
id: claude-usage-reads
kind: story
tags: [infra, tests]
---

# Allow the native Claude usage read while suppressing telemetry

With an isolated home and fake TLS upstream, the installed CLI returned a
null usage snapshot when all nonessential traffic was disabled. The gateway
could never finish cold startup. Verify both a current and an expired grant
with a fresh home and no external network access.
