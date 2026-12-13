---
id: inbox-check-after-own-worktree-removal
kind: story
tags: [infra]
---

# Answer an agent's last inbox check after it removed its own worktree

A Codex job that cleans up at its end removes its own worktree, then runs its final inbox check. The mailbox
lived under that worktree's Git directory, so the check fails. The result, archive and index entry survive, and the
orchestrator still receives the report. A message that arrives between the agent's last check before removal and the
removal itself is lost without a word. Seen on job `20261213T002632Z-cedff072`, a workstations fix round on
2026-12-13.

The check after removal should answer from wherever the job's record now lives: empty when nothing is pending, or
the pending messages. It must never recreate the removed directory.
