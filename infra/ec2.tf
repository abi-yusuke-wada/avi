# SSM エージェントが入った Amazon Linux 2023 の最新 AMI を使います。
data "aws_ssm_parameter" "al2023_ami" {
  name = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"
}

resource "aws_instance" "avi_host" {
  ami                    = data.aws_ssm_parameter.al2023_ami.value
  instance_type          = var.instance_type
  subnet_id              = aws_subnet.public.id
  vpc_security_group_ids = [aws_security_group.avi_host.id]
  iam_instance_profile   = aws_iam_instance_profile.avi_host.name

  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
  }

  root_block_device {
    volume_type = "gp3"
    volume_size = var.root_volume_size
    encrypted   = true
  }

  tags = {
    Name = "avi-prod-host"
  }

  lifecycle {
    # AMI の更新でインスタンスが置き換わらないようにします。
    ignore_changes = [ami]
  }
}
