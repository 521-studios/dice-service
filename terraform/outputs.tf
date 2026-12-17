# infra-frontend's /api/dice/* mounts read these from remote state.
output "lambda_function_name" {
  value = aws_lambda_function.api.function_name
}

output "lambda_function_url" {
  value = aws_lambda_function_url.api.function_url
}

output "origin_verify_secret_arn" {
  value = aws_secretsmanager_secret.origin_verify.arn
}

output "fairness_bucket" {
  value = aws_s3_bucket.fairness.bucket
}
