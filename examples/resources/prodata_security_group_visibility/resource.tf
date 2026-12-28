# A group of the provider project, shown to another project of the company. The owner project
# always sees it.
resource "prodata_security_group" "web" {
  name = "web"
  rules = [
    { direction = "in", action = "ACCEPT", protocol = "tcp", destination_port = "443" }
  ]
}

resource "prodata_security_group_visibility" "web" {
  security_group_id = prodata_security_group.web.id
  project_tags      = ["other-project-456"]
}

# A group shown to all projects, including those created later.
resource "prodata_security_group" "ssh" {
  name = "ssh"
  rules = [
    { direction = "in", action = "ACCEPT", protocol = "tcp", destination_port = "22" }
  ]
}

resource "prodata_security_group_visibility" "ssh" {
  security_group_id = prodata_security_group.ssh.id
  all_projects      = true
}
