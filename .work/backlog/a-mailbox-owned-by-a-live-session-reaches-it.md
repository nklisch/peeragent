---
id: a-mailbox-owned-by-a-live-session-reaches-it
kind: story
tags: [messaging]
created: 2026-12-21
updated: 2026-12-21
---

# A message to a mailbox a live session owns reaches that session

A message sent with `peeragent tell --as NAME` sits in NAME's mailbox until its owner runs `peeragent inbox --as
NAME`. When the owner is a live Claude session, nothing tells it a message arrived. On 2026-12-21 the voxlar-dngjen
world session's mailbox `native-port-owner` held two messages for over an hour and a half, one of them a heavy fix
the session was waiting on, until the sender repeated it through `peeragent say --to` that session.

Outcome: when a mailbox's owner is a session `peeragent sessions` lists, a message to the mailbox also reaches that
session the way `say --to` does (or the sender is told the mailbox's owner is reachable by `say --to` and the message
is delivered both ways), so a reply to a builder's question is never left unread while its asker is live.
Acceptance: a behaviour test where a message to a mailbox owned by a listed session is delivered to that session, and
one owned by nobody live stays in the mailbox as today.
