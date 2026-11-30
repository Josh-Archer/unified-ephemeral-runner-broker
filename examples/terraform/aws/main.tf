terraform {
  required_version = ">= 1.6.0"
}

variable "lambda_image" {
  type        = string
  description = "OCI image for the Lambda lite launcher."
}

variable "status_table_name" {
  type        = string
  description = "DynamoDB table the Lambda launcher writes execution status to (STATUS_TABLE)."
}

locals {
  # Pass this map as the Lambda function's environment.variables block. The
  # runner takes no GitHub credential: set registration: jit on the backend.
  lambda_environment = {
    STATUS_TABLE = var.status_table_name
  }
}

output "lambda_environment" {
  value = local.lambda_environment
}

output "next_step" {
  value = "Create Lambda launcher resources using lambda_environment with an execution role limited to its log group and the status table, wire a backend secret ref, set registration: jit, and point the broker config at the published launcher image."
}
