---
page_title: "prodata_router Resource - ProData Provider"
subcategory: "Networking"
description: |-
  Manages a ProData router: a managed VM that routes between local networks and, with a public IP, gives them outbound internet. A Kubernetes cluster needs a router on its network.
---

# prodata_router (Resource)

Manages a ProData router: a managed VM that routes between local networks and, with a public IP, gives them outbound internet. A Kubernetes cluster needs a router on its network.

The platform builds the router's VM after the create; `terraform apply` waits until the router runs (`status = "STATUS_RUNNING"`, up to the create timeout) and then switches outbound internet on where configured. A router that fails to start stays in state so that it can be destroyed.

On a network, the router takes the network's gateway address unless `ip` names another free address. Only on the gateway address do the network's machines route through the router without configuration, and only there can `outbound_internet` be switched on.

~> **Note:** `name`, `public_ip_id` and the `network` blocks can be changed in place. Changing an `ip` re-addresses the router on that network; removing it puts the router back on the gateway address (the network is detached and attached again). Changing or removing `public_ip_id` detaches the old IP first, with outbound internet switched off on every network for the moment, and attaches the new one after. A router is deleted at once, but its machine goes about a minute later: until then the panel refuses to delete its networks and public IP (708), so in the same destroy their deletes are retried for up to four minutes. A router cannot be deleted while a Kubernetes cluster runs on one of its networks.

## Example Usage

```terraform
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
```

## Schema

### Required

- `name` (String) The router name, unique among your routers. Can be changed in place.

### Optional

- `region` (String) Region ID override. If not specified, uses the provider's default region. Changing this forces a new resource.
- `project_tag` (String) Project tag override. If not specified, uses the provider's default project_tag. Changing this forces a new resource.
- `public_ip_id` (Number) ID of a free public IP (`prodata_public_ip`) for the router. Its networks with `outbound_internet` reach the internet through it. Can be changed or removed in place.
- `delete_public_ip_on_destroy` (Boolean) Delete the router's public IP together with the router. Default `false`: the IP returns to your free public IPs.
- `network` (Attributes Set) Local networks attached to the router. (see [below for nested schema](#nestedatt--network))
- `timeouts` (Attributes) (see [below for nested schema](#nestedatt--timeouts))

### Read-Only

- `id` (Number) The router ID.
- `status` (String) Router status: `STATUS_NEW`, `STATUS_RUNNING`, `STATUS_ERROR`.
- `public_ip` (String) The router's public IP address, if it has one.
- `service_ip_state` (String) State of the router's service address that Kubernetes clusters on its networks need: `NONE`, `PENDING` or `READY`. Empty on panels that do not report it.
- `attached_networks` (Attributes List) The networks the router holds, as the panel reports them, ordered by network ID. (see [below for nested schema](#nestedatt--attached_networks))

<a id="nestedatt--network"></a>
### Nested Schema for `network`

Required:

- `network_id` (Number) ID of the local network.

Optional:

- `ip` (String) Address the router takes on the network. Omitted, the router takes the network's gateway address, so the network's machines route through it without any configuration. Another address must be free; machines then reach other networks only through routes you add to them.
- `outbound_internet` (Boolean) Let the network's machines reach the internet through the router's public IP (outbound only). Requires `public_ip_id` and the router on the network's gateway address. Default `false`.

<a id="nestedatt--timeouts"></a>
### Nested Schema for `timeouts`

Optional:

- `create` (String) Default `20m`.
- `update` (String) Default `20m`.
- `delete` (String) Default `5m`.

<a id="nestedatt--attached_networks"></a>
### Nested Schema for `attached_networks`

Read-Only:

- `network_id` (Number) ID of the local network.
- `name` (String) Network name.
- `cidr` (String) Network CIDR.
- `router_ip` (String) The router's address on the network.
- `is_subnet_gateway` (Boolean) Whether that address is the network's gateway.
- `outbound_internet` (Boolean) Whether outbound internet is on.

## Import

Routers can be imported by ID (the router must be in the provider's `project_tag`):

```shell
terraform import prodata_router.edge 41
```
