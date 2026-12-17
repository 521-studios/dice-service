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
  name = "dice-service-${var.env}"
  tags = {
    Project     = "dice-service"
    Environment = var.env
    Service     = local.name
    ManagedBy   = "terraform"
  }
}

# ─── DynamoDB: single table ──────────────────────────────────────────────────
# USER#<sub>/ROLL#<ulid> (90-day ttl), STATS#…/DAY#…, SEQ#… (35-day ttl),
# DEVICE#…, ENTROPY_LEASE, THROTTLE#ip#<ip>/W#<window> (expiring). TTL
# deletion is lazy, so reads still check expiry.
resource "aws_dynamodb_table" "dice" {
  name                        = local.name
  billing_mode                = "PAY_PER_REQUEST"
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
    actions   = ["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem", "dynamodb:DeleteItem", "dynamodb:Query"]
    resources = [aws_dynamodb_table.dice.arn]
  }
  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = [aws_secretsmanager_secret.origin_verify.arn]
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
  timeout          = 10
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
