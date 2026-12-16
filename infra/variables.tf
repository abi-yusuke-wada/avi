variable "region" {
  description = "リソースを作成する AWS リージョン"
  type        = string
  default     = "ap-northeast-1"
}

variable "vpc_cidr" {
  description = "VPC の CIDR"
  type        = string
  default     = "10.10.0.0/16"
}

variable "public_subnet_cidr" {
  description = "EC2 を置くサブネットの CIDR"
  type        = string
  default     = "10.10.0.0/24"
}

variable "instance_type" {
  description = "Avi ホストのインスタンスタイプ。Avi の QEMU は KVM がなくても TCG で動きます。ただし TCG は KVM より大幅に遅く、VM の起動やコマンドの実行に時間がかかります"
  type        = string
  default     = "m7i.large"
}

variable "root_volume_size" {
  description = "ルートボリュームのサイズ (GiB)。Nix ストアと VM のベースイメージを置きます"
  type        = number
  default     = 100
}
