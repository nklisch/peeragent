---
id: a-gemini-session-resumes-in-a-new-worktree
tags: [gemini, antigravity, resume]
---

# A Gemini Session Resumes in a New Worktree

`peeragent --resume SESSION --cwd NEW` on a Gemini (Antigravity) session whose first worktree was removed leaves the
resumed conversation's commands pinned to the deleted folder. Every `run_command` fails before its shell starts ("no
such directory"), and the tool takes no folder of its own. peeragent already sends the new folder as `cwd` in
`session/resume` and `session/load` (`internal/gemini/runner.go`, `sessionParams`); Antigravity keeps the folder it
stored for the session. A builder lost a round to it after `ledger.py task finish` removed its worktree.

What becomes true: a resumed Gemini session runs its commands in the folder `--cwd` names, or the resume says before
the round that the session's folder is gone and a fresh job is the way on. Two shapes to weigh:
- for the job's life, the recorded folder, when it no longer exists, stands as a link to the new one, removed when the
  job ends (a degraded path that keeps the conversation);
- a refusal before the prompt, naming the missing folder, with an override.
