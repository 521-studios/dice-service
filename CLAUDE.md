# dice-service

The 521 dice roller as a service: anyone rolls, every app calls it, and fairness is tracked publicly. Go Lambda behind `/api/dice/*`. Design: `../521-architect/docs/architecture/dice-service.md`. Epic: `bd_521Studios-ej33`. Lane: 521-dice.

## Layout
```
service/internal/dice    parser, evaluator, Source seam, rejection sampler, structured formulas
service/internal/stats   chi-squared, KS, runs, autocorrelation (CI battery and the daily fairness job)
.reviewers/              review-loop roster (Go set from party-treasure-api, plus dice-correctness-reviewer)
.githooks/pre-commit     gofmt gate (`git config core.hooksPath .githooks`)
.github/workflows/       ci.yml (gofmt, vet, test, race, fuzz)
```

## Notation (`internal/dice/parse.go` has the grammar)
A DiceBag port with today's semantics: options `e d k r t`, left-to-right `+ - * /` with floor division (Ruby's), numbers capped at 1000 (DiceBag's 999, raised for d1000), repeated option = last wins, option value 0 = off.
Fixes over DiceBag. Each is a 400 with the character position, where DiceBag silently reset the value or looped:
- A leading constant (`5+1d4`) is allowed, and `kl`/`dh` are added.
- These are 400s:
  - DiceBag's drop/keep conflict (drops + keep ≥ count, both set); drops that remove every die; keeping more than are left; `k` with `kl`
  - `rN` with N ≥ sides; `tN` or `eN` with N > sides; an explode that every face triggers (`1d1e`, `1d6e2r1`)
  - more than 1000 explosions in a term (never a truncated total)
  - `0d6`, `d0`, division by zero, any value past ±10¹⁵.

Structured formulas (lets-roll's shape in and out):
- A section that's only a signed integer, of any length, skips the parser (lets-roll's `is_i?`; the browser sends `-5`).
- `variables` label later sections, as lets-roll's `_handle_variable_label` does.
- Advantage applies to any formula with a `1d20` term (`d20+5` and `1d20e` included; lets-roll's regex missed those).
- Crit/fumble and advantage's comparison read the natural face (the first die rolled, before explosions), not the section value or the tally's highest, so `1d20t10` and `1d20e15` aren't mis-marked. Ranges: crit 1 to 21, fumble 0 to 20; overlap is allowed (lets-roll's editor permits it) and fumble wins.
- A physical face that a reroll option would throw away is a 400. We can't reroll a real die, and swapping in an RNG face would mislabel the roll.

Results keep lets-roll's JSON shape (`structured_result`, `discarded_*`, `tally`, `sign`, `critical`/`fumble`), so its frontend renders them unchanged. A section's `formula` is `NdM` without options, as today.

## Randomness
- `Source.Roll(sides)` is the only thing that produces numbers.
- `Sampler` turns bytes into faces: 16-bit words, rejection above the largest multiple of sides. `TestSamplerExact` proves every die size from 1 to 1000 exactly uniform.
- In production, `CryptoSource` (crypto/rand) is used; the ANU buffer (.4) will sit behind the same sampler.
- Tests use `Scripted` (exact faces) and `Seeded` (PCG through the sampler).

## Tests
`cd service && go test ./...` runs everything in about 3 s, including the 10⁶-roll seeded battery; `-short` skips the battery. Fuzz with `go test ./internal/dice -run '^$' -fuzz=FuzzRoll -fuzztime=60s`. ares is shared: keep fuzz runs short.

## Conventions
- `gofmt` clean (CI + pre-commit gate); `go vet` clean; tests via `go test`.
- All work via PR; staging deploys on merge.
- IaC CLI is `tofu` (OpenTofu, same as CI); `terraform` isn't installed on ares. Run `tofu fmt`/`validate`/`plan` in `terraform/`.
