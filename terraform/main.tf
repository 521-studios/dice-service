terraform {
  required_version = ">= 1.6"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }
  backend "s3" {
    # bucket + key are passed via -backend-config at init (see deploy.yml)
    region = "us-east-2"
  }
}

provider "aws" {
  region = var.aws_region
}

data "aws_caller_identity" "current" {}

locals {
  name               = "dice-service-${var.env}"
  dice_client_secret = "auth-service/${var.env}/clients/dice-${var.env}"
  tags = {
    Project     = "dice-service"
    Environment = var.env
    Service     = local.name
    ManagedBy   = "terraform"
  }
}

# ─── DynamoDB: single table ──────────────────────────────────────────────────
# USER#<sub>/ROLL#<ulid> (90-day ttl), STATS#…/DAY#…, SEQ#… (35-day ttl),
# DEVICE#…, THROTTLE#ip#<ip>/W#<window> (expiring), and the quantum pool:
# ENTROPY/<ulid>, ENTROPY_LEVEL/LEVEL, ENTROPY_REFILL/- (lease),
# ENTROPY_BUDGET#<yyyy-mm>/- (ANU calls this month). TTL deletion is lazy, so
# reads still check expiry.
resource "aws_dynamodb_table" "dice" {
  name                        = local.name
  billing_mode                = "PAY_PER_REQUEST"
  stream_enabled              = true
  stream_view_type            = "NEW_IMAGE" # the refill trigger reads the new level
  hash_key                    = "pk"
  range_key                   = "sk"
  deletion_protection_enabled = var.env == "production"

  attribute {
    name = "pk"
    type = "S"
  }
  attribute {
    name = "sk"
    type = "S"
  }

  ttl {
    attribute_name = "ttl"
    enabled        = true
  }

  point_in_time_recovery {
    enabled = var.env == "production"
  }

  tags = local.tags
}

# ─── Secrets Manager: CloudFront origin-verify header value ──────────────────
# infra-frontend sends this as X-Origin-Verify on /api/dice/*; the Lambda
# 403s requests without it. Staging's value is generated here; production's
# is Devon's to set out of band.
resource "random_password" "origin_verify" {
  count   = var.env == "production" ? 0 : 1
  length  = 48
  special = false
}

resource "aws_secretsmanager_secret" "origin_verify" {
  name = "dice-service/${var.env}/origin-verify"
  tags = local.tags
}

resource "aws_secretsmanager_secret_version" "origin_verify" {
  count         = var.env == "production" ? 0 : 1
  secret_id     = aws_secretsmanager_secret.origin_verify.id
  secret_string = random_password.origin_verify[0].result
}

# Devon sets this one out of band, per env.
data "aws_secretsmanager_secret" "anu" {
  name = "dice-service/${var.env}/anu-api-key"
}

# ─── IAM ─────────────────────────────────────────────────────────────────────
data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

# The deploy role may only create this role under 521-infra's runtime boundary.
resource "aws_iam_role" "lambda" {
  name                 = local.name
  assume_role_policy   = data.aws_iam_policy_document.lambda_assume.json
  permissions_boundary = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:policy/${local.name}-runtime-boundary"
  tags                 = local.tags
}

resource "aws_iam_role_policy_attachment" "basic" {
  role       = aws_iam_role.lambda.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

data "aws_iam_policy_document" "lambda" {
  statement {
    actions   = ["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem", "dynamodb:DeleteItem", "dynamodb:Query", "dynamodb:BatchWriteItem", "dynamodb:Scan"]
    resources = [aws_dynamodb_table.dice.arn]
  }
  statement {
    actions   = ["s3:PutObject", "s3:GetObject"] # GetObject: the API and the job's history.json
    resources = ["${aws_s3_bucket.fairness.arn}/fairness/*"]
  }
  statement {
    actions   = ["dynamodb:DescribeStream", "dynamodb:GetRecords", "dynamodb:GetShardIterator", "dynamodb:ListStreams"]
    resources = [aws_dynamodb_table.dice.stream_arn]
  }
  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = [aws_secretsmanager_secret.origin_verify.arn, data.aws_secretsmanager_secret.anu.arn]
  }
  statement {
    # The dice service's auth-service client, for lr:pixel-roll tokens (the
    # Pixels forward). auth-service's bin/register-client fixes the path.
    actions   = ["secretsmanager:GetSecretValue"]
    resources = ["arn:aws:secretsmanager:${var.aws_region}:${data.aws_caller_identity.current.account_id}:secret:${local.dice_client_secret}-??????"]
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = local.name
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

# ─── Lambda ──────────────────────────────────────────────────────────────────
resource "aws_cloudwatch_log_group" "api" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = 14
  tags              = local.tags
}

resource "aws_lambda_function" "api" {
  function_name    = local.name
  role             = aws_iam_role.lambda.arn
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  memory_size      = 512
  timeout          = 20 # a Pixels forward: token (5 s) + lets-roll (12 s)
  # Anonymous rolling is public: this caps what a flood can cost.
  reserved_concurrent_executions = var.reserved_concurrency

  environment {
    variables = {
      ENV                     = var.env
      TABLE                   = aws_dynamodb_table.dice.name
      ORIGIN_VERIFY_SECRET_ID = aws_secretsmanager_secret.origin_verify.arn
      OIDC_ISSUER             = var.oidc_issuer
      SVC_OIDC_ISSUER         = var.svc_oidc_issuer
      USER_AUDIENCES          = join(",", var.user_audiences)
      ANU_SECRET_ID           = data.aws_secretsmanager_secret.anu.arn
      ANU_MONTHLY_CAP         = var.anu_monthly_cap
      FAIRNESS_BUCKET         = aws_s3_bucket.fairness.bucket
      LETS_ROLL_URL           = var.lets_roll_url
      DICE_CLIENT_SECRET_ID   = local.dice_client_secret
    }
  }

  depends_on = [aws_cloudwatch_log_group.api]
  tags       = local.tags
}

# Public Function URL behind CloudFront (521-architect #24): auth NONE, gated
# by X-Origin-Verify in the app. Not OAC, because OAC would make every POST
# body carry x-amz-content-sha256, which anonymous and third-party clients
# can't be asked to compute. The raw URL is never handed to clients.
resource "aws_lambda_function_url" "api" {
  function_name      = aws_lambda_function.api.function_name
  authorization_type = "NONE"
}

# An auth-NONE Function URL still needs both public grants in the resource policy.
resource "aws_lambda_permission" "url" {
  statement_id           = "AllowPublicFunctionUrl"
  action                 = "lambda:InvokeFunctionUrl"
  function_name          = aws_lambda_function.api.function_name
  principal              = "*"
  function_url_auth_type = "NONE"
}

resource "aws_lambda_permission" "invoke_via_url" {
  statement_id             = "AllowPublicInvokeViaUrl"
  action                   = "lambda:InvokeFunction"
  function_name            = aws_lambda_function.api.function_name
  principal                = "*"
  invoked_via_function_url = true
}

# ─── Quantum pool refill (ej33.4) ────────────────────────────────────────────
# The same function refills the pool: when a pop leaves ENTROPY_LEVEL below
# entropy.Low, and once a day. Lambda can't filter DynamoDB numbers with < (N
# is a string in the record), so the filter lists the low levels; keep it in
# step with entropy.Low (8). -1 is a pop before the level item exists.
resource "aws_lambda_event_source_mapping" "entropy_low" {
  event_source_arn       = aws_dynamodb_table.dice.stream_arn
  function_name          = aws_lambda_function.api.arn
  starting_position      = "LATEST"
  batch_size             = 100
  maximum_retry_attempts = 0                            # a retry could spend another ANU call
  depends_on             = [aws_iam_role_policy.lambda] # creation checks the role can read the stream

  filter_criteria {
    filter {
      pattern = jsonencode({
        eventName = ["MODIFY", "INSERT"]
        dynamodb = {
          Keys     = { pk = { S = ["ENTROPY_LEVEL"] } }
          NewImage = { level = { N = [for i in range(-1, 8) : tostring(i)] } }
        }
      })
    }
  }
  tags = local.tags
}

resource "aws_cloudwatch_event_rule" "entropy_daily" {
  name                = "${local.name}-entropy-daily"
  description         = "Recount the quantum pool, refill it if low, report"
  schedule_expression = "cron(0 9 * * ? *)"
  tags                = local.tags
}

resource "aws_cloudwatch_event_target" "entropy_daily" {
  rule = aws_cloudwatch_event_rule.entropy_daily.name
  arn  = aws_lambda_function.api.arn
  retry_policy {
    maximum_retry_attempts       = 0
    maximum_event_age_in_seconds = 60 # the API's minimum; the provider sends 0 if unset
  }
}

resource "aws_lambda_permission" "entropy_daily" {
  statement_id  = "AllowEntropyDaily"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.api.function_name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.entropy_daily.arn
}

# The daily run logs ENTROPY_EMPTY when the pool is still empty after its
# refill attempt; with alarm_email set, that emails it (auth-service's
# pattern). The subscription needs its confirmation link clicked once.
resource "aws_sns_topic" "alarms" {
  count = var.alarm_email == "" ? 0 : 1
  name  = "${local.name}-alarms"
  tags  = local.tags
}

resource "aws_sns_topic_subscription" "alarms" {
  count     = var.alarm_email == "" ? 0 : 1
  topic_arn = aws_sns_topic.alarms[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

resource "aws_cloudwatch_log_metric_filter" "entropy_empty" {
  name           = "${local.name}-entropy-empty"
  log_group_name = aws_cloudwatch_log_group.api.name
  pattern        = "\"ENTROPY_EMPTY\""
  metric_transformation {
    name      = "EntropyEmpty"
    namespace = "dice-service/${var.env}"
    value     = "1"
  }
}

resource "aws_cloudwatch_metric_alarm" "entropy_empty" {
  alarm_name          = "${local.name}-entropy-empty"
  alarm_description   = "The daily check found the quantum pool empty after trying to refill it: rolls are all csprng. Search the Lambda log for 'entropy:' (ANU errors, budget used up)."
  namespace           = "dice-service/${var.env}"
  metric_name         = "EntropyEmpty"
  statistic           = "Sum"
  period              = 86400 # stays in alarm until the next daily check
  evaluation_periods  = 1
  threshold           = 1
  comparison_operator = "GreaterThanOrEqualToThreshold"
  treat_missing_data  = "notBreaching"
  alarm_actions       = aws_sns_topic.alarms[*].arn
  ok_actions          = aws_sns_topic.alarms[*].arn
  tags                = local.tags
}

# ─── Daily fairness job (ej33.5) ─────────────────────────────────────────────
# Its own function from the same zip (JOB=fairness), for a timeout the API
# shouldn't have. At 00:30 UTC it tests yesterday's dice and writes
# fairness/latest.json, fairness/history/<date>.json and fairness/export/<date>/… here.
# 521-infra's boundary allows exactly this bucket and function name.
resource "aws_s3_bucket" "fairness" {
  bucket        = "521studios-${local.name}-fairness"
  force_destroy = var.env != "production"
  tags          = local.tags
}

resource "aws_s3_bucket_public_access_block" "fairness" {
  bucket                  = aws_s3_bucket.fairness.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_cloudwatch_log_group" "fairness" {
  name              = "/aws/lambda/${local.name}-fairness"
  retention_in_days = 14
  tags              = local.tags
}

resource "aws_lambda_function" "fairness" {
  function_name    = "${local.name}-fairness"
  role             = aws_iam_role.lambda.arn
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  memory_size      = 1024
  timeout          = 300

  environment {
    variables = {
      JOB             = "fairness"
      TABLE           = aws_dynamodb_table.dice.name
      FAIRNESS_BUCKET = aws_s3_bucket.fairness.bucket
    }
  }

  depends_on = [aws_cloudwatch_log_group.fairness]
  tags       = local.tags
}

resource "aws_cloudwatch_event_rule" "fairness_daily" {
  name                = "${local.name}-fairness-daily"
  description         = "Test yesterday's dice for fairness; write the snapshot and exports"
  schedule_expression = "cron(30 0 * * ? *)"
  tags                = local.tags
}

resource "aws_cloudwatch_event_target" "fairness_daily" {
  rule = aws_cloudwatch_event_rule.fairness_daily.name
  arn  = aws_lambda_function.fairness.arn
}

resource "aws_lambda_permission" "fairness_daily" {
  statement_id  = "AllowFairnessDaily"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.fairness.function_name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.fairness_daily.arn
}

# The job logs FAIRNESS_ALARM when a cumulative chi-squared/KS (or the day's
# adjusted order) p-value for quantum or csprng drops below 1e-6.
resource "aws_cloudwatch_log_metric_filter" "fairness_alarm" {
  name           = "${local.name}-fairness-alarm"
  log_group_name = aws_cloudwatch_log_group.fairness.name
  pattern        = "\"FAIRNESS_ALARM\""
  metric_transformation {
    name      = "FairnessAlarm"
    namespace = "dice-service/${var.env}"
    value     = "1"
  }
}

resource "aws_cloudwatch_metric_alarm" "fairness" {
  alarm_name          = "${local.name}-fairness"
  alarm_description   = "The daily fairness job found an RNG test below p=1e-6. Search the ${local.name}-fairness log for FAIRNESS_ALARM; fairness/latest.json has the numbers."
  namespace           = "dice-service/${var.env}"
  metric_name         = "FairnessAlarm"
  statistic           = "Sum"
  period              = 86400
  evaluation_periods  = 1
  threshold           = 1
  comparison_operator = "GreaterThanOrEqualToThreshold"
  treat_missing_data  = "notBreaching"
  alarm_actions       = aws_sns_topic.alarms[*].arn
  ok_actions          = aws_sns_topic.alarms[*].arn
  tags                = local.tags
}

# A failed run (scan, corrupt count, S3 put) returns an error; this makes it
# visible instead of leaving latest.json silently stale.
resource "aws_cloudwatch_metric_alarm" "fairness_errors" {
  alarm_name          = "${local.name}-fairness-errors"
  alarm_description   = "The daily fairness job failed. Its log, /aws/lambda/${local.name}-fairness, has the error."
  namespace           = "AWS/Lambda"
  metric_name         = "Errors"
  dimensions          = { FunctionName = aws_lambda_function.fairness.function_name }
  statistic           = "Sum"
  period              = 86400
  evaluation_periods  = 1
  threshold           = 1
  comparison_operator = "GreaterThanOrEqualToThreshold"
  treat_missing_data  = "notBreaching"
  alarm_actions       = aws_sns_topic.alarms[*].arn
  ok_actions          = aws_sns_topic.alarms[*].arn
  tags                = local.tags
}
