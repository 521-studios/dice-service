# Fairness data

Every die the service rolls is recorded. At 00:30 UTC the fairness job tests the previous day's dice and writes the results and the raw data. The bucket is `521studios-dice-service-<env>-fairness`. `GET /api/dice/fairness`, `/fairness/{die}` and `/fairness/history` serve the snapshot and the series, and `/fairness/export/<date>/<file>` redirects to a short-lived download link for an export (see [build-your-own-client.md](build-your-own-client.md)). `/dice/fairness` charts them.

| Object | What it holds |
|---|---|
| `fairness/latest.json` | The newest snapshot (written last, so its exports exist). |
| `fairness/history/<date>.json` | That day's snapshot. |
| `fairness/history.json` | One row per day, die and source: the cumulative count tests up to that day. It's rebuilt from all the counts on every run. |
| `fairness/export/<date>/counts.csv` | `date,die,source,face,count`: the day's exact face counts. Sum the days for any total. |
| `fairness/export/<date>/sequences/<die>-<source>.bin.gz` | The day's faces in roll order (format below). |

Sources are never pooled: `quantum` (the ANU pool), `csprng` (crypto/rand), `pixels-521` (a physical die read through a 521 app) and `pixels-api` (a physical die a third-party client reported). A registered Pixel is also counted on its own; those counts aren't exported, and only its owner can read them (`GET /api/dice/devices/<pixel_id>/fairness`).

## Snapshot

One entry per die size and source (`d1` is skipped: it can't be unfair):
- `day` and `cumulative`: `n`, `faces` (`faces[i]` is face i+1). Once there are 5 expected per face, `tests` holds:
  - chi-squared and Kolmogorov–Smirnov (`stat`, `p`)
  - the G-test, from 20 expected per face (below that its p runs small on a fair die)
  - `fair_within_pct`, the 5σ precision reached (±x% of 1/sides)
  - `outside_5sigma`: faces whose exact binomial p is below a 5σ deviation's (5.7e-7).
  - `band_5sigma`: `[lo, hi]`, the counts (inclusive) that test passes. A face is in `outside_5sigma` exactly when its count is outside it.
- `sequences`, for the day: `streams`, `faces`, and `short_streams` (under 100 faces, not tested). `tests` holds the runs test and autocorrelation at lags 1–20. Each p is the smallest over the streams times their number (Bonferroni), so it reads like one test's p. `autocorrelation_r` is weighted by stream length.

The order tests run per stream, never across streams. Each server instance rolls its own stream, and order is exact only within one. A recycled instance can lose up to a minute's faces before they're saved. So the counts are exact, and the sequences are a large sample of them.

`FAIRNESS_ALARM` fires when a quantum or csprng cumulative chi-squared or KS p, or a day's adjusted order p, is below 1e-6. G is reported but doesn't alarm. Physical dice are reported but never alarm: a real die is allowed to be biased.

## Sequence format

The file is gzip. Inside are the day's streams, one after another. Each stream is a `uint32` big-endian face count, then that many faces as `uint16` big-endian, in roll order.

```python
import gzip, struct
def streams(path):
    data = gzip.open(path).read()
    i = 0
    while i < len(data):
        (n,) = struct.unpack_from(">I", data, i); i += 4
        yield struct.unpack_from(f">{n}H", data, i); i += 2 * n
```
