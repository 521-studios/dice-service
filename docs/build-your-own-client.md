# Build your own dice client

The dice service rolls for anyone. This page covers what you need to call it from a script, a bot or an app. The full contract is `GET /api/dice/openapi.yaml` (source: `service/internal/api/openapi.yaml`).

## Roll

No account needed:

```bash
curl -s https://<521 host>/api/dice/roll -H 'Content-Type: application/json' \
  -d '{"expr":"2d6+3","label":"Damage"}'
```

```json
{"label":"Damage","total":12,"sections":[{"formula":"2d6","value":9,"tally":[5,4]},{"formula":"3","value":3,"sign":"+"}],"source":"csprng","roll_id":"01J…"}
```

A section's `tally` is every face rolled, highest first. When a keep or drop leaves some out of `value`, `dropped` lists their indexes into `tally`: `4d6d1` might give `"value":10,"tally":[4,3,3,2],"dropped":[3]`.

Notation is DiceBag's, with dice up to d1000:

| Option | Meaning | Example |
|---|---|---|
| `e` / `eN` | explode on max / on N or more | `1d6e` |
| `dN` | drop the N lowest | `4d6d1` |
| `dhN` | drop the N highest | `4d6dh1` |
| `kN` / `klN` | keep the N highest / lowest | `2d20k1`, `2d20kl1` |
| `rN` | reroll N or less | `2d6r1` |
| `tN` | count faces of N or more | `6d10t8` |

`+ - * /` work left to right; `/` rounds down. For several sections in one roll (an attack and its damage), advantage, and crit and fumble ranges, send `structured` instead of `expr`, in the same shape Let's Roll uses (see the spec).

## Errors

| Code | Meaning | What to do |
|---|---|---|
| 400 | Bad notation or request. `pos` is the character offset of the problem, and `formula` is the section index for a structured roll. | Show the `error` to the user, with the position marked. |
| 401 | You sent a credential and it was refused (expired, wrong audience). We never fall back to anonymous. | Get a fresh token, or send none. |
| 403 | The token lacks a scope the route needs, or a `physical` face names a device registered to someone else. | Mint a token with the scope; register your own die. |
| 409 | Registering a die (or a webhook roll from one) that's someone else's, or registering yours with different sides. | Its owner releases it with `DELETE`. |
| 429 | Over the anonymous limit: 300 rolls per 5 minutes per address, or the limit couldn't be checked just now. | Wait for `Retry-After`, or sign in. |
| 500 | Try again: sign-in is briefly unavailable, or a signed-in roll couldn't be saved (no result was returned and nothing was kept), or the fairness data couldn't be read. | Retry; keep your token. |

## Signed-in rolls and history

Send a 521 sign-in access token (not the ID token) as `Authorization: Bearer <token>` (or `X-Access-Token`). The roll is kept in your history for 90 days:

```bash
curl -s 'https://<521 host>/api/dice/rolls?limit=20' -H "Authorization: Bearer $TOKEN"
```

This returns `{"rolls":[{"roll_id","at","result"}…],"next":"…"}`, newest first. Pass `next` as `?before=` for the next page. A page can come back short and still have a `next`, so keep going until `next` is absent.

`GET /api/dice/luck`, with the same token, says how lucky you've been: for each die size, how often each face came up, your average against the expected one, and, once you've rolled that die 5 times as often as it has sides, roughly what share of players would have a lower average. It counts digital dice only, from when we started counting. It's luck, not a fairness test: everyone's dice come from the same generator, and some players will look very lucky or unlucky by chance. Whether the dice are fair is in the [fairness stats](#fairness-stats).

## Personal access tokens

For a script or bot that rolls as you, create a personal access token (PAT) on your 521 account with `dice.write` to roll and `dice.read` to read your history and luck. The PAT (`521_pat_<id>_<secret>`) isn't sent to the dice service itself. Exchange it for a 5-minute access token and send that:

```bash
TOKEN=$(curl -s https://auth.<521 domain>/oauth/token \
  -d grant_type=client_credentials -d client_id=<id> \
  --data-urlencode client_secret="$PAT" -d scope='dice.read dice.write' | jq -r .access_token)
curl -s https://<521 host>/api/dice/roll -H "Authorization: Bearer $TOKEN" -d '{"expr":"1d20"}'
```

`<id>` is the ULID inside the PAT. Mint again when the token expires. Rolls made with it go to your history, as signed-in rolls do. A token without the scope a route needs gets a 401.

## Backends rolling for users

A 521 backend sends a client-credentials token with scope `dice:roll` in `X-Service-Token`, plus `"on_behalf_of": "<user sub>"`. The roll goes to that user's history, marked with `via: <client>`. Only service tokens may set `on_behalf_of`. If someone at your end is acting as that user, add `"acted_by": "<their sub>"` and `"acted_sid": "<your app>:<session id>"`, always both (if the acting-as came to you in a 521 token, send its `act.sub` and `sid` unchanged, with no prefix); they're logged and never shown. Ask the 521 auth team to register a client. `"reported_by": "pixels-app"` is still accepted from service tokens, but it changes nothing.

`source` says where the dice came from: `quantum` (ANU's quantum random numbers, while the pool has any), `csprng` (the server's cryptographic generator), `pixels` (physical dice), or `mixed`.

## Physical dice (Pixels)

A face read off a real die goes in `physical`, and it's used in place of the first die of that size in the roll:

```bash
curl -s https://<521 host>/api/dice/roll -H "Authorization: Bearer $TOKEN" \
  -d '{"expr":"1d20+5","physical":[{"die":20,"face":17,"device_id":"<pixel id>"}]}'
```

`device_id` is optional, but with it the face is checked and counted against that die. To use one, register the die to yourself first (a sign-in token, or a PAT with `dice.write`):
- `POST /api/dice/devices` with `{"pixel_id","sides","name"}` registers it. Doing it again with the same sides returns it unchanged, so it's safe on every start. A die someone else has registered is a 409 until they release it.
- `GET /api/dice/devices` lists yours, `PATCH /api/dice/devices/<pixel_id>` with `{"name"}` renames one, and `DELETE /api/dice/devices/<pixel_id>` releases it.
- `GET /api/dice/devices/<pixel_id>/fairness` says whether it rolls fair so far: its face counts and, once it has 5 times as many rolls as sides, the same tests as the [public stats](#fairness-stats). Only you can see it.

A roll that names a device must come from its owner (or a backend's `on_behalf_of` the owner), with `die` equal to its sides. Otherwise it's a 400, or a 403 if the die is someone else's. Physical dice are never in the public fairness stats: we can't verify their faces, and they say nothing about our dice.

### The Pixels phone app

The Pixels app can post every roll to a webhook. To point it at the dice service:
1. `POST /api/dice/hook` (signed in) returns `{"hook_token","webhook_path"}`. The token is shown only once. Making a new one stops the old one working. It's a 403 while someone is acting as you.
2. In the Pixels app, set the webhook URL to `https://<521 host><webhook_path>`.

Each roll then lands in your history (`via: pixels-app`) and in that die's own counts. A die you haven't registered is registered to you on its first roll. One that's registered to someone else is refused with a 409, as `POST /api/dice/devices` would. `GET /api/dice/hook` says when your token was made, and `DELETE /api/dice/hook` revokes it.

To send a die's phone-app rolls to a Let's Roll game, bind it: `PUT /api/dice/devices/<pixel_id>/binding` with `{"app":"lets-roll","game_id":"7","character_id":"42"}` (`character_id` is optional). `DELETE` on the same path unbinds it. The binding shows on the device in `GET /api/dice/devices`. A bound die's rolls go to that game, which rolls them for the character (or your only character there) and keeps them, and the webhook answers `{"forwarded":"lets-roll"}`. If Let's Roll is unreachable or refuses the roll (a 4xx), it's kept here as an unbound die's is. If it may have taken it (a timeout or any 5xx), the webhook answers 202 `{"forwarded":"unknown"}` and keeps nothing, so a face is never counted twice.

## Fairness stats

Every die the service rolls is counted and tested daily. Physical dice are never included. These routes need no sign-in and are cached for 5 minutes:
- `GET /api/dice/fairness`: the newest snapshot, every die size and source
- `GET /api/dice/fairness/d20?source=quantum`: one die size; `source` is optional
- `GET /api/dice/fairness/history?die=d20&source=quantum&from=2026-12-01`: the cumulative results day by day; every filter is optional
- `GET /api/dice/fairness/export/2026-12-17/counts.csv` (or `sequences/d20-quantum.bin.gz`): a redirect to that day's raw export, with a link that works for 5 minutes

The same data is charted at `/dice/fairness` on the same host.

[fairness-data.md](fairness-data.md) explains the fields, and how to download and re-check the raw data.
