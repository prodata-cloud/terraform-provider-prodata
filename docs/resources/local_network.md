---
page_title: "prodata_local_network Resource - ProData Provider"
subcategory: "Networking"
description: |-
  Manages a ProData local network.
---

# prodata_local_network (Resource)

Manages a ProData local network.

~> **Note:** Only the `name` attribute can be updated in-place. Changing `cidr`, `gateway`, `region`, or `project_tag` will force the creation of a new local network (destroy and recreate). The platform refuses to delete a network that has VMs in it, so move the VMs to another network first: see [Moving a VM to another network](vm.md#moving-a-vm-to-another-network).

~> **Name already taken:** Local network names are unique within the company and region. If a network of the resource's project already has this name, with the same `cidr` and `gateway`, it is taken into the state instead of being created; with another `cidr` or `gateway`, the apply fails. If the name belongs to a network of another project, the apply fails and nothing is taken into the state. When that project shows the network to the resource's project, the error names that project: choose a different name, or read the network with the [`prodata_local_network`](../data-sources/local_network.md) data source. When it does not show the network, the error says that it `already exists but failed to look it up`: choose a different name.

## Example Usage

```terraform
resource "prodata_local_network" "example" {
  name    = "my-network"
  cidr    = "10.0.0.0/24"
  gateway = "10.0.0.1"
}
```

## Schema

### Required

- `name` (String) The name of the local network. **This is the only attribute that can be updated in-place.**
- `cidr` (String) The CIDR block for the local network (e.g., 10.0.0.0/24). Changing this forces a new resource.
- `gateway` (String) The gateway IP address for the local network (e.g., 10.0.0.1). Changing this forces a new resource.

### Optional

- `region` (String) Region where the local network will be created. If not specified, uses the provider's default region. Changing this forces a new resource.
- `project_tag` (String) Project tag where the local network will be created. If not specified, uses the provider's default project_tag. Changing this forces a new resource.

### Attribute Reference

- `id` (Number) The unique identifier of the local network.

## Import

Local networks can be imported using their ID:

```shell
terraform import prodata_local_network.example <network_id>
```

Example:

```shell
terraform import prodata_local_network.example 123
```
