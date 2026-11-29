terraform {
  required_version = ">= 1.10.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }

  # 本番の state は S3 に置き、S3 のネイティブロックで排他制御します。
  # バケット名などは `tofu init -backend-config=backend.hcl` で渡します。
  backend "s3" {}
}
