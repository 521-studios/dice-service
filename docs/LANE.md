# The dice lane

Everything a worker needs to go on with dice-service, for a reader with no history. Written 2027-01-02 by the 521-Dice session as it closed.

**Checked against** (each repo's `main`, 2027-01-02):

| Repo | Commit |
|---|---|
| dice-service | `51e0a7c6` (production: `8388799e`) |
| lets-roll | `66738695` |
| infra, infra-frontend | `df107198`, `acabd227` |
| auth-service | `df28232a` |
| 521-architect | `e2695482` |

Names like `ej33.24` are tickets in the studio's private store: `bd show bd_521Studios-ej33.24`. Facts that don't belong in a public repo are there, not here. "The PM" is the session that asks Devon, merges and runs production.

Read next, as needed: [CLAUDE.md](../CLAUDE.md) (layout, callers, notation, randomness, how to test), [build-your-own-client.md](build-your-own-client.md) (the API for its users), [fairness-data.md](fairness-data.md), [rotate-origin-verify.md](rotate-origin-verify.md), and the design, [521-architect dice-service.md](https://github.com/521-studios/521-architect/blob/main/docs/architecture/dice-service.md).

## What the lane owns

- **dice-service** (this repo, public): the rolling API, the quantum pool, fairness statistics and their page, luck, per-user history, the Pixels registry and webhook, and the `@521studios/dice-pixels` package in `clients/`.
- **play-service** (private repo) was being built by the same session: what happens at a Let's Roll table, moving out of Rails. Its own CLAUDE.md explains it. Work: `lwkro.10` to `.14`, `.16`, `.19`, `.20`, `.23` to `.26`.

It doesn't own:

| What | Where |
|---|---|
| Let's Roll's use of dice: server rolls, the browser roller, its Pixels pages and links | lets-roll (`ej33.9`, `.10`, `.13`, `.21`, `yt585`) |
| CloudFront paths, the viewer-IP function, DNS | infra-frontend |
| Deploy role, permissions boundary, the 5xx and throttle alarms, the alarm topic | infra |
| Tokens, clients, scopes, personal access tokens, acting-as | auth-service |
| The design | 521-architect |

## Who depends on it

| Caller | How | If dice-service fails |
|---|---|---|
| Let's Roll's browser code (`app/javascript/lib/roller.js`): the signed-out roller, monster and custom initiative | `POST /api/dice/roll`, no token, 1.5 s limit. Staging and production | Rolls in the browser |
| Let's Roll's server (`lib/dice_service.rb`, `app/models/roll.rb`) | Service token, `on_behalf_of`, 2 s limit. **Staging only**: `DICE_SERVICE_URL` is unset in production | Rolls with DiceBag |
| The Pixels phone app | The webhook path holds the credential | The app shows the error; nothing is kept |
| Scripts and bots | Personal access tokens | |
| The fairness page | `/dice/fairness`, served here | |

Encounter Builder, Party Treasure and Monster Lab call no dice route today (their `main`s were searched). Encounter Builder's and Party Treasure's page tokens are accepted all the same, and `/api/dice/*` and `/dice/fairness*` are mounted on both of their sites.

dice-service itself calls auth-service (signing keys; its own token), Let's Roll (the Pixels forward, its only outbound product call) and ANU.

## Environments

| | Staging | Production |
|---|---|---|
| Base URL | `https://lets-roll.staging.521studios.com/api/dice` | `https://lets-roll.org/api/dice` |
| AWS profile, region | `521-Staging-Admin`, us-east-2 | `521-Production-Admin`, us-east-2 |
| Functions, table | `dice-service-staging`, `dice-service-staging-fairness` | the same with `production` |
| Deploy | every merge to `main` | `deploy.yml` by hand, by the PM, on Devon's yes |
| ANU calls a month | 15 | 80 |
| Table protection | none | deletion protection, point-in-time recovery |

- Let's Roll's staging stops at 08:00 UTC every night. dice-service keeps answering, but sign-in and everything through Let's Roll fails until it's started again (lets-roll's `staging-schedule.yml`, `action=start`).
- Logs are kept 14 days. Alarms, all to the shared topic: `-entropy-empty`, `-fairness`, `-fairness-errors` (from here), `-5xx`, `-throttled` (from infra).
- Reserved concurrency is 10, which caps what a flood can cost.
- A production deploy always takes `main`'s tip. So **anything merged goes out with the next production deploy**: hold merges while a release waits.

## Before a merge

CI runs gofmt, vet, the full tests, the race detector and two fuzz runs, and the npm tests. On ares, the shared computer, run one package at a time under the cap in [CLAUDE.md](../CLAUDE.md#tests):

```
cd service
gofmt -l .                       # prints nothing
cat /proc/pressure/memory        # wait if "full avg10" is above 5
GOFLAGS=-p=4 GOMAXPROCS=4 systemd-run --user --scope -q -p MemoryMax=2G -p MemorySwapMax=0 nice -n 19 ionice -c3 go test -p 4 -parallel 4 ./internal/<pkg>
gh pr checks <n>                 # both jobs pass
```

- Code goes through a review loop with the reviewers in `.reviewers/`; `dice-correctness-reviewer` for anything in the roller, the sampler or the statistics.
- A change to token checks needs 521-Auth's review of the exact head, again after a rebase that touches them. A change people see needs 521-Design's.
- New or changed routes: `openapi.yaml`, `build-your-own-client.md` and CLAUDE.md in the same PR.
- New saved rows that name a person must be found by `cmd/forget`.
- Terraform: `tofu fmt -check`, `tofu validate`. Merging applies it on staging at once. A plan that destroys anything is refused.
- Only the PM merges, by squash at a named head.

## After a deploy

These read only. They were run on both environments on 2027-01-02.

```
env=staging P=521-Staging-Admin H=https://lets-roll.staging.521studios.com
# env=production P=521-Production-Admin H=https://lets-roll.org
export AWS_PROFILE=$P AWS_REGION=us-east-2
d=$(mktemp -d)
for f in dice-service-$env dice-service-$env-fairness; do
  curl -s "$(aws lambda get-function --function-name $f --query Code.Location --output text)" -o $d/$f.zip
  unzip -oq $d/$f.zip -d $d/$f
  go version -m $d/$f/bootstrap | grep -E 'go1|vcs.revision'       # the Go version and the commit you deployed
done
curl -s -o /dev/null -w 'health %{http_code}\n' $H/api/dice/healthz                                  # 200
curl -s -o /dev/null -w 'bad token %{http_code}\n' -H 'Authorization: Bearer x' $H/api/dice/rolls    # 401
curl -s -o /dev/null -w 'luck, signed out %{http_code}\n' $H/api/dice/luck                           # 401
curl -s -o /dev/null -w 'page %{http_code}\n' $H/dice/fairness                                       # 200
curl -s $H/api/dice/fairness | grep -c pixels                                                        # 0
aws cloudwatch describe-alarms --alarm-name-prefix dice-service-$env --query 'MetricAlarms[].[AlarmName,StateValue]' --output text   # five, all OK
aws logs filter-log-events --log-group-name /aws/lambda/dice-service-$env --start-time $(( ($(date +%s)-3600)*1000 )) \
  --filter-pattern '?panic ?"roll:" ?"auth:" ?"hooks:" ?"webhook:"' --query 'events[].message' --output text
```

The bad-token check itself writes one `auth:` line. On staging also make a roll (`POST /api/dice/roll`, `{"expr":"1d20"}`). In production a roll is a write: it counts in the public statistics, so don't make one without a reason.

## Going back

`gh run rerun <id of the last good production Deploy run> --repo 521-studios/dice-service` builds and applies that commit again. Then revert the PR on `main`, or the next deploy brings it back. This has never been rehearsed. GitHub only reruns a run for 30 days; after that, revert on `main` and deploy.

## Release

`main`'s code is frozen at `51e0a7c6`, which isn't in production. Only documents may merge before step 1: a merge like this page's moves `main`, so the deployed commit is then that later one, with the same code (`git diff --stat 51e0a7c6 origin/main` shows documents only). In order:

1. **`51e0a7c6` to production** (`ej33.24`). It's #37 alone: built with Go 1.27, newer x/crypto. No Terraform, data or behaviour change. Staging passed on 2027-01-01. Needs Devon's yes, nothing else. Then run the checks above and expect go1.27.5. Way back: run `52862662479` (`8388799e`).
2. **#41**, who is acting as a person (`ej33.23`), head `830174c2`, based on `main`. Ready: CI green, 521-Auth's PASS at that head. Merge it right after step 1. On staging, check one write made while acting as someone (the steps are on the ticket), then production on its own yes. No data change.
3. **#38**, the roller as an importable Go package (`lwkro.5`), head `2a6e24e7`, based on `main`. Reviewed. It conflicts with #41 in `hooks.go`, in the imports only. It moves `internal/dice` to `service/dice` and renames the module, so #41's new test files need the new import path too.
4. **#39**, a caller's own roll id (`lwkro.4`), head `0df7e737`, stacked on #38. Reviewed. `git rebase --onto origin/main 2a6e24e70825ce5d4861124e5143d53d03a44e45 dice/roll-id`. Conflicts with #41 in `roll.go`. **Give `acted_by` and `acted_sid` `omitempty`**: the request is hashed to recognise a repeat, and every field must be left out when empty. On staging try a repeat, two at once, and a 409.
5. **#40**, golang-jwt in place of jwx (`ej33.26`), head `b3bb97da`, a draft stacked on #39. #41's acting-as rules and `TestIdentifyActing` must be carried into the new code by hand, and 521-Auth reviews the result again.

Each of 3 to 5 gets a new head from its rebase: tests, CI, a look at what the rebase changed, then the PM. A merged branch under a stacked PR must stay until that PR points at `main`.

**Acting-as must stay off in production for any page that rolls or changes dice until #41 is live there.** Before Let's Roll's server uses dice-service in production, it must also send `acted_by` and `acted_sid` (`yt585`, after #41). Keeping such rolls out of the statistics is separate (`ej33.25`) and must come before admin tokens open for dice.

## Let's Roll's side

- **Server rolls** (`ej33.9`) have run through dice-service on staging since 2026-12-17. Production waits for: the public privacy policy (Devon, 2026-12-31: "Wait for the policy"), `yt585`, and the `dice:roll` scope on Let's Roll's production client. Each switch needs Devon's yes (`8kz7m`). After one game night on it, DiceBag, `quantum_rng`, `EntropyJob` and the Redis entropy list go.
- **Rolling into a game through the API** (`ej33.10`) is no longer built in Rails; play-service takes it over (521-Architect, 2027-01-01).
- **Pixels in the browser** (`ej33.13`): Let's Roll's own code gives way to `dice-pixels`, with a page for "use this die in this game", a player's own die's counts, and how lucky they've been. The API for all of it is live. Needs 521-Design.
- **The old Pixels links** (`ej33.21`): removed after the forward has run one game night, and Devon is asked first. Related: `ucr7n`.
- `reported_by` does nothing since #33. Let's Roll stops sending it first, in both environments; then it goes here (`imn6`).

## Devon's Pixels test roll

Forwarding a phone-app roll into a Let's Roll game (`ej33.22`) is deployed and configured in production, and worked on staging with a made-up app request. Nobody has tried it with the real app and a real die. It waits for Devon: his setup steps are in the ticket's notes, under "SETUP STEPS FOR DEVON", with a correction after them.

When the PM has the time and the face: look in `/aws/lambda/dice-service-production` around it. **A delivered forward logs nothing**; only failures do (`webhook: forward: …`). "lets-roll said 403" means his user has no principal id, or the game or character isn't his. Then check that the roll appeared in the game and that the public statistics still have no Pixels.

## Devon's decisions

| Date | Decision |
|---|---|
| 2026-12-16 | "I want to migrate the actual die rolling to a new service, we can expose that service to all applications" |
| 2026-12-16 | "a core fundamental design is that these apps are useful on their own. Let's Roll is a dice roller first and foremost, and all complexity is opt in." Anonymous rolls: yes. History for 90 days: yes. |
| 2026-12-16 | "we need really good unit testing around the dice" |
| 2026-12-16 | "I want the dice service to track randomness so I can publish cool charts prooving that our randomness is super fucking real random" |
| 2026-12-16 | "if we can kill redis by storing entropy some other way I would really prefer that"; then "Store it in dynamo, and use locks to pop a chunk of entropy"; and "make sure that the refill just adds entropy, doesn't wipe away unused entropy" |
| 2026-12-16 | "support up to d1000 … I know of gaming things that use d1000" |
| 2026-12-16 | "also the die roller should manage the what it can of the pixel integration". Other people's apps are first-class: a friend's Mac app rolls into games and pairs Pixels. |
| **2026-12-27** | **"pixel rolls should never be included in the dice fairness stats"**. Not even as their own source. |
| 2026-12-27 | Players may see their own die's counts and how lucky they've been. It's called luck, never fairness. |
| 2026-12-31 | Server rolls in production wait until the privacy policy is public. |
| 2026-12-31 | New server code is Go or Rust, with few dependencies: ask before adding one. |

**Physical dice.** No face from a Pixel, by any route, may reach `STATS#`, `SEQ#`, the daily job, the snapshots, the exports, the API, the page or the alarm. A registered Pixel has `DEVSTATS#`, which only its owner can read. In the code the physical source hands out its faces before `counter` sees them (`roll.go`), and the daily job skips any source but `quantum` and `csprng`. Check every new way to roll against this. A few old rows with `pixels-` sources are still in staging's table; the job skips them.

## Traps

- **Never answer 502, 503 or 504.** Let's Roll's CloudFront swaps them for its HTML maintenance page. Use 500, or 429 with `Retry-After`.
- **Never call ANU by hand.** Both environments share one key and 100 calls a month. Don't raise a cap without lowering the other.
- **The pool's low mark is in two places**: `entropy.Low` and the stream filter in Terraform. A test compares them.
- **A forward with an unknown outcome records nothing**, on purpose: Let's Roll may have rolled it. Don't add a retry.
- **A roll whose save failed is a 500 with no result**, so nobody can reroll until they like it. Don't return the roll "anyway".
- **An ID token isn't a bearer token.** It has `azp`, and is a 401.
- **A Let's Roll user id isn't a `sub`.** `on_behalf_of`, devices and history all use auth-service's principal id.
- **`/api/dice` on a raw function address is a 403.** Everything goes through CloudFront, which adds the origin secret. `X-Viewer-Ip` is trusted only because of that.
- **The EventBridge target for the refill needs a maximum event age**; without it, the apply fails (#9).
- **DynamoDB expressions stop at 4 KB**, which large dice pass in one update. `fairness.go` splits them.
- **A Lambda's clock can stop between requests.** Token expiry uses the wall clock (`Round(0)` in `forward.go`).
- **`dice-pixels` pins `pixels-web-connect` 1.3.1.** Its source repo is gone. If npm drops it, copy the published MIT build into the package.
- **A job-level `environment:` in deploy.yml breaks the AWS sign-in**: it changes the identity GitHub sends. The input named `environment` is fine.
- **Rotating the origin secret** has an order that avoids 403s. Follow the document.

## Known limits

- Anonymous rolls: 300 per 5 minutes per address, fixed windows, so up to twice that across a boundary.
- A recycled Lambda can lose up to a minute of roll order. The face counts stay exact.
- The exact binomial test loses precision near a million rolls of one die and source (`ej33.5.2`).
- 21 instances asking for a token at once could be refused one. Those rolls are kept here.
- Not tried live: the real Pixels app, an ANU outage, and the way back.

## Documents that are out of date

- 521-architect's `dice-service.md`, in seven places: `zvuws` lists them.
- CLAUDE.md here says `service/internal/dice`. That changes with #38, in that PR.
