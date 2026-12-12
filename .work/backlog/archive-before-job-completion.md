---
id: archive-before-job-completion
kind: story
tags: [infra]
---

# Preserve the full report when a job finishes without its worktree

The removed-worktree wait test saw completed metadata before the archived report was available. Publish the report before completion and handle a reader crossing that boundary.
