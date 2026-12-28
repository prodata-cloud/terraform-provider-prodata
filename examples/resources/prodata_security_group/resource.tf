resource "prodata_security_group" "web" {
  name = "web"

  # The platform rejects all other incoming traffic and accepts all outgoing traffic by itself:
  # no closing rules are needed.
  rules = [
    {
      direction        = "in"
      action           = "ACCEPT"
      protocol         = "tcp"
      source           = "192.0.2.0/24"
      destination_port = "443"
    },
    {
      direction        = "in"
      action           = "ACCEPT"
      protocol         = "tcp"
      source           = "198.51.100.10"
      destination_port = "22"
    },
    {
      direction   = "out"
      action      = "REJECT"
      destination = "198.51.100.7"
    }
  ]
}
