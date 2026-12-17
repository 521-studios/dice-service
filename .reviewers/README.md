# Reviewer notes (orchestrator only; reviewers don't see this file)

Go reviewers for dice-service (`service/` Go module, `terraform/` app layer). Copied from party-treasure-api's roster; `terraform-reviewer` and `complexity-reviewer` are adapted to this repo.

**Extra:** `dice-correctness-reviewer` (opus) covers sampler exactness, stats checked against scipy, and DiceBag/lets-roll fidelity. Spawn it on every change to `internal/dice`, `internal/stats` or a `Source`.

**Dropped defaults:** `silent-failure-hunter` (covered by error-handling-reviewer), `comment-analyzer` (clarity-reviewer), `code-simplifier` (complexity-reviewer + dead-code-reviewer). Kept as starters: `code-reviewer`, `pr-test-analyzer`, `type-design-analyzer`.

**Deferral:** a P2 or P3 finding may be deferred with a beads ticket linked in the PR; P1 is not deferrable.

**CI today:** gofmt, `go vet`, `go test ./...` (including the 10⁶-roll battery), `go test -race -short ./...`, and two short fuzz runs. staticcheck, gocognit and deadcode are not in CI; their absence is not a finding.

Gemini Code Assist is retired from this org, so `config.json` disables it.
