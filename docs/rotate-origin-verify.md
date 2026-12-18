# Rotating the origin-verify secret

CloudFront (infra-frontend (the lets-roll, EB and PT distributions, which mount `/api/dice/*`)) sends `X-Origin-Verify` on every origin
request, and the Lambda answers 403 without it. The value lives in Secrets
Manager at `dice-service/<env>/origin-verify`. CloudFront reads `AWSCURRENT`
when infra-frontend is applied. The Lambda reads `AWSCURRENT` and `AWSPREVIOUS`
at cold start and accepts either, so CloudFront can switch over with no 403s.

Production is Devon's to run, as is the prod infra-frontend apply. Use
`AWS_PROFILE=521-Production-Admin` and `env=production`, `fn=dice-service-production`.

## Rotate

1. **Put a new value.** It becomes `AWSCURRENT`, and the old one becomes `AWSPREVIOUS`.
   The value goes over stdin, never argv:
   ```
   openssl rand -base64 48 | tr -dc A-Za-z0-9 | head -c 48 |
     aws secretsmanager put-secret-value --secret-id dice-service/$env/origin-verify --secret-string file:///dev/stdin
   ```
   Running instances still accept only the old value, and CloudFront still sends it, so nothing breaks yet.

2. **Reload the Lambda** so every instance loads both values. Any config change forces new instances:
   ```
   aws lambda update-function-configuration --function-name $fn --description "origin-verify rotated $(date -u +%F)"
   aws lambda wait function-updated --function-name $fn
   ```
   Terraform doesn't set a description, so the next dice-service deploy clears it. That's harmless: just another reload.

3. **Apply infra-frontend** for the env. Staging applies on any merge to infra-frontend `main` (or dispatch it).
   Production: dispatch infra-frontend's Terraform Apply with `environment=production`.
   The plan shows only the dice origins' custom header (sensitive) changing on those distributions.
   Edges pick up the new value over a few minutes, and both values pass meanwhile.

4. **Wait for every distribution, then check.** A 200 alone proves nothing here: the Lambda accepts both values, so it
   passes whichever one an edge sends. Wait until each distribution that mounts `/api/dice/*` reports Deployed:
   ```
   for host in <lets-roll domain> <EB domain> <PT domain>; do  # substitute the real hosts
     id=$(aws cloudfront list-distributions --output text \
       --query "DistributionList.Items[?Aliases.Items && contains(Aliases.Items, '$host')].Id")
     aws cloudfront wait distribution-deployed --id "$id"
     curl -s -o /dev/null -w "$host %{http_code}\n" "https://$host/api/dice/healthz"
   done
   ```
   Every host should print 200. Once a distribution is Deployed, its edges send the new value.

The old value stays accepted until the next rotation pushes it out of `AWSPREVIOUS`.

## If the old value leaked

Do this only after step 4 has seen every distribution Deployed.

1. **Drop the old value's label:**
   ```
   old=$(aws secretsmanager list-secret-version-ids --secret-id dice-service/$env/origin-verify \
     --query "Versions[?contains(VersionStages,'AWSPREVIOUS')].VersionId" --output text)
   aws secretsmanager update-secret-version-stage --secret-id dice-service/$env/origin-verify \
     --version-stage AWSPREVIOUS --remove-from-version-id "$old"
   ```
2. **Reload the Lambda** (step 2). Until it reloads, instances still accept the old value.
3. **Run step 4's loop again.** Now a 200 proves the edge sends the new value.
4. **If any host gives 403**, an edge still sends the old value. Put the label back, reload (step 2) again, then find
   out why that distribution didn't switch:
   ```
   aws secretsmanager update-secret-version-stage --secret-id dice-service/$env/origin-verify \
     --version-stage AWSPREVIOUS --move-to-version-id "$old"
   ```

## Staging

dice-service terraform generates staging's value (`random_password.origin_verify`).
A `put-secret-value` outside terraform would fight it. Rotate staging by replacing that resource in a dice-service
terraform apply (`-replace='random_password.origin_verify[0]'`), then do steps 2 to 4.
The provider may drop the old version's label when it replaces the version, so staging can get 403s until step 3 lands.
That's accepted for staging.
