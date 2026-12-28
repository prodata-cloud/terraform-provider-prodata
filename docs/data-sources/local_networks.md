---
page_title: "prodata_local_networks Data Source - ProData Provider"
subcategory: "Networking"
description: |-
  List all available ProData local networks.
---

# prodata_local_networks (Data Source)

List all available ProData local networks in a project.

The list holds the networks of the project and the networks that other projects of the company show
to it; `owner_project_tag` tells which project each one belongs to. Terraform reads a shown network
by `id`, renames and deletes it only through its owner project, and
[`prodata_auto_scaling_group`](../resources/auto_scaling_group.md) does not accept it for a group of
the project: a group is built in its network's project. A panel that does not list shown networks
returns only the project's own ones.

## Example Usage

```terraform
data "prodata_local_networks" "all" {}
```

Only the networks of the project itself. The number at the end of a tag identifies the project, so
the comparison holds after a project is renamed. A network without an owner tag is one of the
project's own:

```terraform
data "prodata_local_networks" "all" {
  project_tag = "my-project-123"
}

locals {
  own_networks = [
    for n in data.prodata_local_networks.all.local_networks : n
    if endswith(coalesce(n.owner_project_tag, "-123"), "-123")
  ]
}
```

## Schema

### Optional

- `region` (String) Region ID override. If not specified, uses the provider's default region.
- `project_tag` (String) Project tag override. If not specified, uses the provider's default project tag.

### Attribute Reference

- `local_networks` (List of Object) List of available local networks. Each local network has the following attributes:
  - `id` (Number) The unique identifier of the local network.
  - `name` (String) The name of the local network.
  - `cidr` (String) The CIDR block of the local network.
  - `gateway` (String) The gateway IP address of the local network.
  - `linked` (Boolean) `true` if the local network is linked to an instance, `false` otherwise.
  - `owner_project_tag` (String) The tag of the project the local network belongs to. It differs from the listed project for a network that another project shows to it. Null if the panel does not report it.
