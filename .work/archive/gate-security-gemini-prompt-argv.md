---
id: gate-security-gemini-prompt-argv
kind: story
stage: done
tags: [security]
parent: null
depends_on: []
release_binding: null
gate_origin: security
created: 2026-07-12
updated: 2026-12-01
---

# Avoid exposing Gemini prompts through process argv

## Severity
Low

## Domain
Data protection

## Location
`internal/gemini/exec.go:98`

## Evidence
```go
return append(args, opts.Prompt)
```

The delegated prompt is visible through local process inspection on multi-user systems.

## Remediation direction
Use stdin if Antigravity supports it; otherwise document the local argv exposure and its trust assumptions.

Resolved: Gemini jobs run through `agy acp`, which takes the prompt in `session/prompt` over stdin; the prompt no
longer appears in agy's argv.
