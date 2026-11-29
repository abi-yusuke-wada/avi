output "instance_id" {
  description = "Avi ホストのインスタンス ID (aws ssm start-session --target に渡します)"
  value       = aws_instance.avi_host.id
}

output "public_ip" {
  description = "Avi ホストのパブリック IP"
  value       = aws_instance.avi_host.public_ip
}
