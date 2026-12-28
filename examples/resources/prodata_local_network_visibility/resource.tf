# A network of the provider project, shown to another project of the company. The owner project
# always sees it.
resource "prodata_local_network" "app" {
  name    = "app-network"
  cidr    = "10.0.0.0/24"
  gateway = "10.0.0.1"
}

resource "prodata_local_network_visibility" "app" {
  local_network_id = prodata_local_network.app.id
  project_tags     = ["other-project-456"]
}

# A network shown to all projects, including those created later.
resource "prodata_local_network" "office" {
  name    = "office-network"
  cidr    = "10.0.1.0/24"
  gateway = "10.0.1.1"
}

resource "prodata_local_network_visibility" "office" {
  local_network_id = prodata_local_network.office.id
  all_projects     = true
}
