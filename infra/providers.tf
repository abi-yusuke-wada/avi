provider "aws" {
  region = var.region

  default_tags {
    tags = {
      Project     = "avi"
      Environment = "prod"
      ManagedBy   = "opentofu"
    }
  }
}
