# AGENTS.md

Personal assistant ("pa"): code and container images for the Telegram assistant that runs in the `nsc99/lab` cluster.
The design lives in the plan doc linked from `~/repos/brain/lab/facts/nanobot-assistant.md`; the work packages in
`~/repos/brain/tasks/pa-implementation.md`.

## Contents

- `assistant-tools`: Go service. MCP endpoints `/routines/mcp` and `/status/mcp` for nanobot, plus the scheduler that
  fires reminders and approved routines without the model.
- `assistant-overview`: Go service. Read-only web page (`/`, `/embed`) with reminders, todos, routines, nanobot turns
  and estimated cost; reads Postgres as a column-granted reader role and nanobot's SQLite through a read-only mount.
- Image builds (GitHub Actions → GHCR, public, pulled without credentials): `ghcr.io/nsc99/assistant-tools`, `ghcr.io/nsc99/assistant-overview`, `ghcr.io/nsc99/nanobot` (upstream
  HKUDS/nanobot at a pinned tag), `ghcr.io/nsc99/cronometer-mcp` (fork `nsc99/cronometer-api-mcp` at a pinned commit).

## Conventions

- Tooling through Nix flakes (`nix develop`), like `nsc99/anker`; no Homebrew or global Go.
- `nix develop --command go test -race ./...` and `go vet ./...` must pass; `nix build` runs them too.
- New files must be tracked by Git before `nix build` sees them.
- Tests use `httptest` fakes for Telegram, Home Assistant and GitHub, and a throwaway local Postgres; never live
  credentials.
- Work on a feature branch in a worktree under `.worktrees/<name>`, never on `master`.
- Conventional commits with a scope, e.g. `feat(tools): ...`, `ci(images): ...`.
- Do **not** add `Co-Authored-By` trailers or any other AI attribution to commits or PRs.
- PRs are short: what changes, why, post-merge steps or risks.
- Build the one solution that works for what is deployed. No fallbacks or compatibility paths for things not in use.
- No comments at all: not in Go, Nix, shell, YAML, SQL or workflow files, not even doc comments. Explanations go in
  the README, the PR description or the brain. Only machine-read lines stay: compiler directives (`//go:embed`,
  `//go:build`) and `# renovate:` annotations.
- This repo is **public**. Never put personal data (names, Telegram IDs, nutrition targets, prompts with personal
  details, domains) or real credentials in it, also not in tests or commit messages.

## Shared brain

@~/repos/brain/RULES.md
