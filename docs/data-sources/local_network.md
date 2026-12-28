---
page_title: "prodata_local_network Data Source - ProData Provider"
subcategory: "Networking"
description: |-
  Lookup a ProData local network by ID or by name.
---

# prodata_local_network (Data Source)

Lookup a ProData local network by its unique identifier or by its name.

Looking up by `name` lists the local networks of the selected region and project, together with
the networks that other projects of the company show to it, and matches the name exactly
(case-sensitive). If one of the matching networks belongs to the project itself, it is chosen over
the shown ones. The lookup fails if no network has that name, and also if the name stays ambiguous:
the panel does not enforce unique names on every path (for example, renaming a network through the
API can produce a duplicate). When several networks of the project have the name, use `id`. When
only several shown networks have it, choose the element of the
[`prodata_local_networks`](local_networks.md) data source instead, for example by
`owner_project_tag`.

A network that another project shows to this one can be found by `name`, but not by `id`: the panel
answers a lookup by `id` only to the project the network belongs to. A panel that does not list
shown networks returns only the project's own ones.

## Example Usage

Look up by name:

```terraform
data "prodata_local_network" "by_name" {
  name = "my-network"
}
```

Look up by ID:

```terraform
data "prodata_local_network" "by_id" {
  id = 12345
}
```

## Schema

### Optional

Exactly one of `id` or `name` must be specified.

- `id` (Number) The unique identifier of the local network. Conflicts with `name`. If you look the network up by `name`, this is populated from the API.
- `name` (String) The name of the local network. Matched exactly (case-sensitive) among the networks of the selected region and project and those other projects show to it; the project's own network is preferred to a shown one. Conflicts with `id`. If you look the network up by `id`, this is populated from the API.
- `region` (String) Region ID override. If not specified, uses the provider's default region.
- `project_tag` (String) Project tag override. If not specified, uses the provider's default project tag.

### Attribute Reference

- `cidr` (String) The CIDR block of the local network.
- `gateway` (String) The gateway IP address of the local network.
- `linked` (Boolean) `true` if the local network is linked to an instance, `false` otherwise.
- `owner_project_tag` (String) The tag of the project the local network belongs to. It differs from the looked-up project for a network that another project shows to it. Null if the panel does not report it.
