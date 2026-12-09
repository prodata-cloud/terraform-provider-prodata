resource "prodata_local_network" "app" {
  name    = "app-network"
  cidr    = "10.0.0.0/24"
  gateway = "10.0.0.1"
}

resource "prodata_public_ip" "egress" {
  name = "router-egress"
}

resource "prodata_router" "edge" {
  name         = "edge"
  public_ip_id = prodata_public_ip.egress.id

  network = [
    {
      network_id        = prodata_local_network.app.id
      outbound_internet = true
    },
  ]
}
