variable "env" {
  description = "Deployment environment (staging | production)"
  type        = string
}

variable "aws_region" {
  description = "AWS region"
  type        = string
  default     = "us-east-2"
}

variable "lambda_zip_path" {
  description = "Path to the built Lambda bootstrap zip"
  type        = string
  default     = "../function.zip"
}

variable "reserved_concurrency" {
  description = "Lambda reserved concurrency (flood cost cap)"
  type        = number
  default     = 10
}

variable "oidc_issuer" {
  description = "Issuer of 521 SPA sign-in tokens (empty: anonymous rolls only)"
  type        = string
  default     = ""
}

variable "svc_oidc_issuer" {
  description = "Issuer of service tokens (empty: same as oidc_issuer)"
  type        = string
  default     = ""
}

variable "user_audiences" {
  description = "521 SPA client ids whose sign-in tokens may roll"
  type        = list(string)
  default     = []
}

variable "anu_monthly_cap" {
  description = "ANU calls the refill may spend a calendar month (the free key allows 100; staging and production may share it)"
  type        = number
  default     = 15
}

variable "alarm_email" {
  description = "Emailed when the entropy-empty alarm fires or clears. Empty: the alarm has no action. From the repo variable ALARM_EMAIL."
  type        = string
  default     = ""
}

variable "lets_roll_url" {
  description = "lets-roll's base URL, where bound Pixels rolls are forwarded. Empty: bound dice's rolls stay here."
  type        = string
  default     = ""
}
