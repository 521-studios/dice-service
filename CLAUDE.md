# dice-service

The 521 dice roller as a service: anyone rolls, every app calls it, and fairness is tracked publicly. Go Lambda behind `/api/dice/*`. Design: `../521-architect/docs/architecture/dice-service.md`. Epic: `bd_521Studios-ej33`. Lane: 521-dice.

## Layout
```
service/internal/dice    parser, evaluator, Source seam, rejection sampler, structured formulas
service/internal/stats   chi-squared, KS, runs, autocorrelation (CI battery and the daily fairness job)
```

## Notation (`internal/dice/parse.go` has the grammar)
A DiceBag port with today's semantics: options `e d k r t`, left-to-right `+ - * /` with floor division (Ruby's), 3-digit caps, repeated option = last wins, option value 0 = off.
Fixes over DiceBag. Each is a 400 with the character position, where DiceBag silently reset the value:
- A leading constant (`5+1d4`) is allowed, and `kl`/`dh` are added.
- These are 400s: drops that remove every die, keeping more dice than are left, `k` together with `kl`, `rN` with N ≥ sides, `tN` or `eN` with N > sides, `0d6`, `d0`, division by zero, and any value past ±10¹⁵.
- Explosions are capped at 1000 extra dice per term (`1d1e` ends instead of looping).

Results keep lets-roll's JSON shape (`structured_result`, `discarded_*`, `tally`, `sign`, `critical`/`fumble`), so its frontend renders them unchanged. A section's `formula` is `NdM`, without options, as today.

## Randomness
- `Source.Roll(sides)` is the only thing that produces numbers.
- `Sampler` turns bytes into faces: 16-bit words, rejection above the largest multiple of sides. `TestSamplerExact` proves every die size from 1 to 999 exactly uniform.
- In production, `CryptoSource` (crypto/rand) is used; the ANU buffer (.4) will sit behind the same sampler.
- Tests use `Scripted` (exact faces) and `Seeded` (PCG through the sampler).

## Tests
`cd service && go test ./...` runs everything in about 3 s, including the 10⁶-roll seeded battery; `-short` skips the battery. Fuzz with `go test ./internal/dice -run '^$' -fuzz=FuzzRoll -fuzztime=60s`. ares is shared: keep fuzz runs short.
