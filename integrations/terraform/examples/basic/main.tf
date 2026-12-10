terraform {
  required_providers {
    wrongendpoint = {
      source  = "apet97/wrongendpoint"
      version = "0.1.0"
    }
  }
}

variable "environment_id" {
  type = string
}

resource "wrongendpoint_configuration" "integration" {
  environment_id  = var.environment_id
  document_sha256 = filesha256("${path.module}/${var.environment_id}.yaml")
}
