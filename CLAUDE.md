# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with
code in this repository.

## Project Overview

**Description:** Kahi -- lightweight process supervisor for modern
infrastructure
**Tech Stack:** Go 1.26.2, cobra, BurntSushi/toml, stdlib slog
**Repository:** github.com/kahiteam/kahi

## Feature Development Workflow

All new feature work follows the `/specforge` specification workflow. Activate
it at the start of any feature development session.

**Workflow phases (in order):**

1. `/specforge constitution` -- Define or verify project principles
   (`.specify/memory/constitution.md`)
2. `/specforge spec` -- Document features and acceptance criteria
   (`.specify/specs/spec.md`)
3. `/specforge clarify` -- Resolve ambiguities, edge cases, contradictions
4. `/specforge plan` -- Make and record technical architecture decisions
   (`.specify/specs/plan.md`)
5. `/specforge features` -- Generate `feature_list.json` with testable steps
6. `/specforge analyze` -- Score spec for autonomous-readiness (target >= 80)
7. `/specforge setup` -- Generate platform setup checklist (CI, branch
   protection, etc.)

Skip phases whose artifacts already exist and are current. Run
`/specforge analyze` before implementation to confirm readiness.

**Implementation rule:** Do not begin coding a feature until its spec, plan, and
feature_list entry exist and the analyze score is >= 80.

## Subagent Policy

The main conversation orchestrates, summarizes, and interacts with the user. All
heavy lifting MUST be delegated to subagents via the Task tool. Never perform
these tasks inline:

**Mandatory delegation:**

- Schema validation, JSON validation, data integrity checks
- Dependency graph analysis (cycle detection, depth, width)
- Multi-file exploration and codebase search (3+ queries)
- Spec scoring, quality analysis, coverage analysis
- Running test suites and collecting results
- Complex multi-file changes
- Any operation that reads more than 3 files to produce a result

**Parallelization:**

- When multiple independent analyses are needed, launch them as parallel
  subagents
- Skill sub-commands that involve scoring dimensions should split each dimension
  into its own subagent where practical

**Main conversation responsibilities:**

- Orchestrate subagent launches
- Aggregate and format subagent results for the user
- Ask clarifying questions
- Make single-file edits based on clear user instructions
- Present summaries and scorecards

### Commands

```bash
# Start development
./init.sh

# Run tests
task test

# Run single test
go test -v -run TestName ./internal/package/...

# Lint
task lint

# Type check
task vet

# Build
task build
```

## Architecture

Single binary (`kahi`) with subcommand routing via cobra:

- `cmd/kahi/` -- CLI entry point and subcommands
- `internal/config/` -- TOML parsing, validation, defaults, search paths
- `internal/process/` -- State machine, start/stop, reaping
- `internal/supervisor/` -- Main run loop, signal handling, shutdown
- `internal/api/` -- REST handlers, SSE streaming, auth middleware
- `internal/events/` -- Pub/sub bus, event types
- `internal/logging/` -- slog-based structured logging
- `internal/ctl/` -- CLI control client logic
- `internal/migrate/` -- supervisord.conf parser and converter
- `internal/metrics/` -- Prometheus collectors
- `internal/web/` -- Web UI templates, embedded assets
- `internal/version/` -- Build metadata
- `internal/testutil/` -- Shared test helpers

## Quality Standards

Quality is enforced by the Claude Project Foundation `cpf` plugin (enabled in
`.claude/settings.json`), the checks runtime in `.cpf/runtime/` and the git
hooks in `.cpf/scripts/hooks/` (install with `./.cpf/scripts/install-hooks.sh`).
The policy is `.cpf/policy.json`; CI runs the same checks (`base` job in
`ci.yml`):

- **Pre-edit:** Blocks modification of sensitive files (.env, keys, credentials,
  lock files)
- **Pre-bash:** Blocks destructive commands (rm -rf /, force push, hard reset)
- **Post-edit:** Auto-formats files by language (Prettier, Ruff, rustfmt, etc.)
- **On stop:** Runs all checks, `task lint` and `task test` before allowing
  session end
- **Pre-commit:** Checks for secrets, forbidden files, runs linters (no tests)
- **Commit-msg:** Validates conventional commits, blocks AI-isms and emoji

Coverage threshold: 85% (configured in constitution)

## Pre-PR Verification

Before opening any pull request, run the full local verification suite and
confirm all checks pass:

```bash
task build && task test && task lint && task vet
```

Do not open a PR until all four pass. PR test plans must reflect tests that were
actually executed.

## Git Commit Guidelines

- Format: Conventional Commits
  (`feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert`)
- Subject line: <= 72 characters
- No emoji in commit messages or PR titles
- No AI-isms or self-referential language
- No Co-Authored-By trailers

## Communication Style

- Technical and direct
- No emoji
- No AI-isms ("I have", "Certainly", "seamless", "robust", "elegant")
- No marketing adjectives
- Terse: prefer short, factual statements
