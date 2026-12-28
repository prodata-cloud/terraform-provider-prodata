data "prodata_security_groups" "all" {}

output "security_groups" {
  value = data.prodata_security_groups.all.security_groups
}
