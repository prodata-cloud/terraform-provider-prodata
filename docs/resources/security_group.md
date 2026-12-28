---
page_title: "prodata_security_group Resource - ProData Provider"
subcategory: "Networking"
description: |-
  Manages a security group and its ordered firewall rules.
---

# prodata_security_group (Resource)

Manages a security group and its complete ordered ruleset. Renaming the group or changing rules updates it in place, including its attached VM interfaces. Requires the platform's `/api/v2/security-groups` API and `SECURITY_GROUPS` read/write permissions.

Rules are authoritative: changes made outside Terraform are detected and replaced on the next apply. Keep all rules for one group in this resource. Rules are evaluated in list order within each direction; an early catch-all can hide rules below it. An empty group (`rules = []`) can be created but cannot be attached to a VM. A group with active attachments cannot be deleted or emptied.

Groups belong to a project, while their names are unique within the company. These endpoints manage the owning project; a group merely shared from another project must be managed in its owning project. Region is the request context; groups themselves are project-wide. Changing `region` or `project_tag` replaces the Terraform resource.

## Rules that the platform adds

The platform closes every group itself:

- `in REJECT` is added last on the interface, so incoming traffic that no rule accepts is rejected.
- `out ACCEPT` is added last on the VM, so outgoing traffic that no rule blocks is allowed.

Do not write these rules in `rules`.

## Example Usage

```terraform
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
```

## Schema

### Required

- `name` (String) Nonblank group name, up to 100 characters, unique within the company.
- `rules` (List of Object) Complete ordered ruleset, up to 200 rules. Each rule supports the attributes below. An empty list creates an unattached group.

### Optional

- `region` (String) Region context. Defaults to the provider region. Changing it replaces the resource.
- `project_tag` (String) Owning project. Defaults to the provider project. Changing it replaces the resource.

### Read-Only

- `id` (Number) Security group ID.

### Nested Schema for `rules`

Required:

- `direction` (String) `in` or `out`.
- `action` (String) `ACCEPT`, `DROP`, or `REJECT`.

Optional (default `""`):

- `protocol` (String) `tcp`, `udp`, `icmp`, `ipv6-icmp`, or empty for any protocol.
- `source` (String) Literal IPv4/IPv6 address or CIDR; empty matches any source.
- `destination` (String) Literal IPv4/IPv6 address or CIDR; empty matches any destination.
- `source_port` (String) Source port, ascending range such as `1024:65535`, or comma-separated list. Ports must be 1–65535 and require `tcp` or `udp`; empty matches any port.
- `destination_port` (String) Destination port, range, or list, with the same rules as `source_port`.

`source` and `destination` take one address or one CIDR. An address range (`a-b`) or a list of addresses, which a group made in the panel can have, cannot be described in `rules`. Such a group can still be imported, but the configuration has to state addresses or CIDRs, and applying it replaces those rules.

## Import

Configure the provider with the group's owning project and region context, then import by ID:

```shell
terraform import prodata_security_group.web 42
```

Import reads the existing rules. Copy them into configuration before applying; an empty or different configured ruleset will replace them.

## Operation failures

**A rule change that fails part of the way.** Changed rules are pushed to every VM the group is attached to. If the push fails on one of them, apply reports an error (code 632 when the hypervisor refused) and the platform keeps the previous stored ruleset, although some VMs may already have the new one. First apply the same configuration again: it sends the whole ruleset to every interface. Only then change or revert the rules. Reverting the configuration straight away shows Terraform no change, so nothing would be sent and the VMs that took the new rules would keep them.

**A create that fails with code 614** means that the name is taken. If a group with that name is in the panel because an earlier create succeeded and its answer was lost, import that group (`terraform import`) instead of creating it again.

A missing API route on an older server is an error and preserves Terraform state. Only the scoped API's explicit not-found response is treated as deletion.
