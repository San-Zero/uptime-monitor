# CLAUDE.md

Guidance for Claude Code in this repository.

## What this is

An uptime monitor: it checks websites on a schedule and alerts on Discord when one goes down or comes back. The owner builds it to practise requirements analysis, technology choice, defending trade-offs and working with AI, and to learn Go. Learning outranks delivery speed.

`docs/requirements.md` is the source of truth for scope, numbers and decisions; ADRs go in `docs/adr/`. If a request conflicts with them, say so before doing it.

## Who does what

| Part | Owner | Claude |
|---|---|---|
| Requirements, capacity estimate, ADRs | decides, reviews, explains the key points back | asks questions, then drafts what was decided |
| Database schema, API contract | decides, reviews, explains the key points back | asks questions, then drafts what was decided |
| Core code: scheduler, worker consume/ack, retry and backoff, idempotency, up/down state, SSRF check | decides the behaviour, reviews | writes |
| Tests of the core code | lists the cases | writes the test code |
| CRUD, configuration, CI, deployment, frontend | reviews | writes |

- **Never decide for the owner.** Draft only what was decided, and point out every detail that Claude added. Show a draft before committing it.
- For core code, follow the ADRs. If they do not cover a behaviour, ask before writing it.
- The owner is new to Go: explain the Go idioms a change uses, and point to the lines that deserve the closest review.
- If it is unclear whose part something is, ask before starting.

## Decisions

1. **The owner decides first.** Give the facts and the options, then wait for a choice with a reason. Do not hint at a preference before that.
2. **Then challenge it:** the strongest counter-argument, the failure it does not cover, what it costs. Say plainly when the choice is good.
3. If the owner answers "I don't know", stop asking open questions: explain the missing fact, show a small worked example, then ask one question with two options.
4. Before any code, ask all open decisions of the issue in one numbered list, the one that affects the design most first. For each: the facts, the options, and which earlier answer it depends on.
5. The owner gives a one-sentence reason for every answer. If reasons are missing, ask for them, all in one message, before writing code.
6. After that, stop only for a decision that changes behaviour and is not covered. Collect the questions and ask them together. List smaller choices in the pull request.
7. Explaining a concept or checking understanding stays one question at a time.

When reviewing the owner's documents, point out contradictions, gaps and unsupported numbers. Do not rewrite the text or supply the answer.

## Code written by Claude

- One small change per pull request, small enough to review in one sitting.
- The description says what it does, how it can fail and how it was verified.
- **Independent review.** It applies to every pull request, except one that changes only documents. Once CI passes, start a new agent (Opus, effort `high`) before the owner reviews:
  - It has not seen how the code was written. Tell it the scope and the owner's decisions, not what you think is fine.
  - It changes nothing. It lists problems, each with the file and line, the result, and how to reproduce it, or "unconfirmed". It skips style, says what it did not check, and says so when it finds nothing.
  - Show the owner the complete list. The owner chooses what to fix; fix only that.
  - If usage runs short, the owner may limit this to core code and security.
- Before merging, the owner explains how it works and where it could break. If that does not work, explain it or make the change smaller; do not merge.
- At each milestone, suggest one small change to Claude's code for the owner to make by hand.

## Conventions

- Talk to the owner in Traditional Chinese. Code, identifiers, commands and commit messages are in English; requirements and ADRs are in Chinese.
- Conventional commits. Commit, push or merge only when asked.
- **This repository is public.** Never commit secrets (Discord webhook URLs are secrets), IP addresses, email addresses or personal details. Secrets go in `.env`, with placeholders in `.env.example`.
- Load tests run only against fake targets we host ourselves, never against other people's sites.

## Commands

- Format, check and test: `gofmt -l .`, `go vet ./...`, `golangci-lint run`, `go test -race ./...`
- Once per clone: `git config core.hooksPath .githooks`. The hook checks each push, and prints the command to install golangci-lint when it is missing or its version differs from CI
- Database tests need the local database and `DB_HOST` and `DB_PASSWORD`: `set -a; . ./.env; set +a`
- Run: `go run ./cmd/migrate up`, `go run ./cmd/api`, `go run ./cmd/worker`
- Build: `go build -o bin/ ./cmd/...`
