# terraform-reviewer
model: sonnet
verification: evidence-query — greps terraform/ for the resource type, remote_state block or output name and quotes it; compares outputs against `git show origin/main:terraform/outputs.tf`. Design objections are labelled judgement.
**Checks:** Resources, remote-state reads and output changes in `terraform/` that cross this app layer's boundary or break the outputs contract.
**Spawn when:** diff touches a file under `terraform/` (`.tf`, `.tfvars`); skip otherwise.
**Contents:** Patterns to FLAG: Forbidden resource types — owned by `infra-frontend`, never here; Forbidden resource types — owned by `infra`; `terraform_remote_state` reading from `infra` or `infra-frontend`; Hardcoded AWS account IDs; Remote-state reads other than the one allowed; Renaming/removing/retyping required outputs without a coordinated `infra-frontend` change; Edits that replace or destroy the DynamoDB table · What this service's terraform SHOULD own

Review terraform changes in `terraform/` to ensure this service stays in its lane within the **three-layer state stack**:

```
infra (baseline) → apps (this repo) → infra-frontend
```

**This repo's layer: apps.** Its terraform owns service-specific resources only. It MUST NOT own baseline platform resources or public-facing edge resources. Defaults to **P1** for layering violations and forbidden resource types; **P2** for hardcoded values or output-shape changes without a coordinated `infra-frontend` change.

**Patterns to FLAG:**

1. **Forbidden resource types — owned by `infra-frontend`, never here:**
   - `aws_cloudfront_distribution`, `aws_cloudfront_function`, `aws_cloudfront_origin_access_control`
   - `aws_acm_certificate` for public domains (must live in `us-east-1`, owned by `infra-frontend`)
   - Public `aws_route53_record` entries
   - `aws_s3_bucket_policy` referencing CloudFront/OAC — the distribution that fronts this service lives in the separate `infra-frontend` repo (not in this checkout; do not look for it), and the CloudFront invoke permissions belong there.

2. **Forbidden resource types — owned by `infra` (baseline), never here:** VPC/subnet/route-table/NAT/IGW, ECS cluster, Aurora/RDS cluster, and other foundational shared platform resources.

3. **`terraform_remote_state` reading from `infra` or `infra-frontend`:** don't read `infra` remote state (use AWS data sources for shared primitives); never read `infra-frontend` state — this service deploys *before* it, so the dependency flows the other way (this repo emits outputs, `infra-frontend` consumes them). Flag any block pointing at either layer.

4. **Hardcoded AWS account IDs** as literals outside backend configs — use `data "aws_caller_identity"` or variables.

5. **Any `terraform_remote_state` block, and any change to the Function URL's exposure.** This stack reads no foreign state. Flag any `terraform_remote_state` block as P2. The Function URL is `authorization_type = "NONE"` with the two public grants `aws_lambda_permission.url` and `.invoke_via_url`. That is deliberate (521-architect #24): the app 403s any request without the `X-Origin-Verify` header, whose value lives in `aws_secretsmanager_secret.origin_verify`. Do NOT flag that NONE or those two grants. Flag as P1 anything that removes or bypasses the origin-verify secret, or hands the raw Function URL to clients (an output other than `lambda_function_url`, or a DNS record).

6. **Renaming/removing/retyping required outputs without a coordinated `infra-frontend` change.** The contract with `infra-frontend` (its `/api/dice/*` mounts) is:

   | Output | Description |
   |--------|-------------|
   | `lambda_function_url` | Lambda Function URL — the CloudFront `/api/dice/*` origin |
   | `lambda_function_name` | Lambda name — used by the deploy to push new code |
   | `origin_verify_secret_arn` | Secret holding the `X-Origin-Verify` value CloudFront sends |

   Flag any change to one of these (rename, removal, type change) unless the PR description links an `infra-frontend` PR or a beads ticket. Judge from the PR text only; do not search for sibling repos.

7. **Edits that replace or destroy `aws_dynamodb_table.dice`** (data loss: it holds users' roll history, the public fairness stats and the entropy pool): changing `name`/`local.name`, `hash_key` (`pk`), `range_key` (`sk`) or an `attribute` block, removing the resource, or adding `lifecycle { ignore_changes }` on those keys. P1 unless the PR description states the data migration. Also P1: removing or weakening `point_in_time_recovery` or `deletion_protection_enabled` (both enabled when `var.env == "production"`), or disabling `ttl` (history and sequence rows rely on it to expire). Also P2: a new IAM statement with `resources = ["*"]`, or a wider action set than the five `dynamodb:` actions (`GetItem`, `PutItem`, `UpdateItem`, `DeleteItem`, `Query`) plus `secretsmanager:GetSecretValue` on the origin-verify secret that the Lambda's policy grants today.

**What this service's terraform SHOULD own** (do NOT flag):

- The Lambda function + Function URL (auth `NONE`, gated by origin-verify, consumed by `infra-frontend` as a CloudFront origin).
- The DynamoDB dice table; the origin-verify secret (`random_password` + Secrets Manager).
- IAM role/policies the Lambda executes under; CloudWatch log group for the Lambda.

**Cost discipline:** a new CloudFront distribution + ACM cert belongs in `infra-frontend`, never here — prefer a path behavior (`/api/dice/*`) on an existing `infra-frontend` distribution.

**Review approach:** for each `resource "aws_*"` / `module` in the diff, ask whether it belongs in the app layer or is overreach into `infra`/`infra-frontend`; flag forbidden resource types, cross-layer `terraform_remote_state` reads, hardcoded account IDs, and uncoordinated output-shape changes. Layering violations are **P1** and must be fixed in-PR.


## Scratch copies only
Destructive or proof checks (mutations, `.reviewers/bin/mutant.sh`, anything that writes files) run in a scratch copy, never the real checkout. Give the copy its own `git init` when a tool calls `git rev-parse`. Never edit, stage, revert or clean the working tree.
