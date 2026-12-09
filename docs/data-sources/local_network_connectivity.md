---
page_title: "prodata_local_network_connectivity Data Source - ProData Provider"
subcategory: "Networking"
description: |-
  Whether a local network reaches the internet through a router.
---

# prodata_local_network_connectivity (Data Source)

Whether a local network reaches the internet through a router (see `prodata_router`). Requires a panel that reports it.

## Example Usage

```terraform
data "prodata_local_network_connectivity" "k8s" {
  network_id = prodata_local_network.k8s.id
}

output "k8s_network_online" {
  value = data.prodata_local_network_connectivity.k8s.internet_enabled
}
```

## Schema

### Required

- `network_id` (Number) The local network.

### Optional

- `region` (String) Region ID override. If not specified, uses the provider's default region.
- `project_tag` (String) Project Tag override. If not specified, uses the provider's default project tag.

### Attribute Reference

- `router_connected` (Boolean) Whether a router is attached to the network.
- `router_has_public_ip` (Boolean) Whether that router has a public IP.
- `internet_enabled` (Boolean) Whether the network's machines reach the internet through it.
