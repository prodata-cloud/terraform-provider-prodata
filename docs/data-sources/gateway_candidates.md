---
page_title: "prodata_gateway_candidates Data Source - ProData Provider"
subcategory: "Networking"
description: |-
  The VMs or routers that can be the gateway of a local network, for a Kubernetes cluster's gateway_selection.
---

# prodata_gateway_candidates (Data Source)

The VMs or routers that can be the gateway of a local network, for a Kubernetes cluster's `gateway_selection`. Requires a panel that supports gateway selection.

## Example Usage

```terraform
data "prodata_gateway_candidates" "routers" {
  network_id = prodata_local_network.k8s.id
  type       = "ROUTER"
}

locals {
  gateway = [for c in data.prodata_gateway_candidates.routers.candidates : c if c.available][0]
}

resource "prodata_kubernetes_cluster" "main" {
  # ...
  network_id = prodata_local_network.k8s.id
  gateway_selection = {
    type             = local.gateway.type
    id               = local.gateway.id
    interface_id     = local.gateway.interface_id
    expected_address = local.gateway.address
  }
}
```

## Schema

### Required

- `network_id` (Number) The local network.
- `type` (String) `ROUTER` (routers on the network) or `VM` (the customer's VMs on it).

### Optional

- `region` (String) Region ID override. If not specified, uses the provider's default region.
- `project_tag` (String) Project Tag override. If not specified, uses the provider's default project tag.

### Attribute Reference

- `candidates` (List of Object) The candidates; one with `available` set can go into a cluster's `gateway_selection` (`type`, `id`, `interface_id`, and `address` as `expected_address`). Each entry has:
  - `type` (String) `VM` or `ROUTER`.
  - `id` (Number) ID of the VM or router.
  - `name` (String) Its name.
  - `role` (String) Its role, as the panel reports it.
  - `status` (String) Its status.
  - `interface_id` (Number) ID of its interface on the network; null when not confirmed.
  - `address` (String) The interface's address.
  - `available` (Boolean) Whether it can be selected now.
  - `unavailable_reason` (String) Why not: `NOT_RUNNING`, `INTERFACE_UNCONFIRMED` or `ADDRESS_UNAVAILABLE`; null when available.
