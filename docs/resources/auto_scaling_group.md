---
page_title: "prodata_auto_scaling_group Resource - ProData Provider"
subcategory: "Compute"
description: |-
  An auto scaling group: a fleet of identical VMs on one local network that the platform keeps between min_size and max_size.
---

# prodata_auto_scaling_group (Resource)

An auto scaling group: a fleet of identical VMs on one local network that the platform keeps between `min_size` and `max_size`, optionally following a CPU target. The group starts when created; its members are built, replaced and removed by the platform, not by Terraform.

The group is built in the region and project of `network_id`; `project_tag` must be that project. `max_size` members' worth of capacity is reserved against the quota when the group is created or its ceiling raised.

~> **Note:** `name`, `description`, the sizes, `member_template` and `scaling_policy` are updated in place; a changed `member_template` applies to members built from then on. Changing `image_id`, `network_id` or `project_tag` forces a new resource. A new `min_size` or `max_size` pulls an unconfigured `desired_size` into the new range, as the platform does, and the plan shows it. Destroying the group drains its members first: the delete waits until the group is gone (`timeouts.delete`, default 30 minutes).

## Example Usage

```terraform
resource "prodata_auto_scaling_group" "web" {
  name       = "web"
  image_id   = data.prodata_image.ubuntu.id
  network_id = prodata_local_network.app.id
  min_size   = 2
  max_size   = 6

  member_template = {
    cpu_cores      = 2
    ram            = 4
    disk_size      = 20
    disk_type      = "SSD"
    ssh_public_key = file("~/.ssh/id_ed25519.pub")
    user_data      = file("${path.module}/cloud-init.yaml")
  }

  scaling_policy = {
    target_percent = 60
  }
}
```

## Schema

### Required

- `name` (String) Name: 3–63 letters, digits and hyphens, with at least one letter; unique in the project and region. Updated in place.
- `image_id` (Number) Image the members are cloned from (`prodata_image`). Changing it forces a new resource.
- `network_id` (Number) Local network of the members. Changing it forces a new resource.
- `min_size` (Number) Fewest members, 0–1000. Updated in place.
- `max_size` (Number) Most members, 1–1000. Its capacity is reserved against the quota. Updated in place.
- `member_template` (Attributes) The machine every member is built as. A change applies to members built from then on. Attributes:
  - `cpu_cores` (Number, Required) CPU cores, at least 1.
  - `ram` (Number, Required) RAM in GB, at least 1.
  - `disk_size` (Number, Required) System disk in GB, at least 10 and not below the image's.
  - `disk_type` (String, Required) `HDD`, `SSD` or `NVME`.
  - `ssh_public_key` (String) SSH public key authorized on the members.
  - `user_data` (String, Sensitive) Cloud-init script. The panel never returns it, so it is kept as configured: a change made outside Terraform shows only in `has_user_data`. Removing it removes the script.
  - `dns` (String) DNS server of the members.
  - `description` (String) Description of the members.
  - `security_group_id` (Number) Security group of the members.
  - `extra_disk_size` (Number) Extra data disk in GB, at least 1.

### Optional

- `region` (String) Region ID the calls are made in, the provider's when omitted. It must be the network's region, where the group is built; it is checked when the group is created.
- `project_tag` (String) Project tag, the provider's when omitted. It must be the network's project, where the group is built; it is checked when the group is created. Changing it forces a new resource.
- `description` (String) Description, up to 1024 characters. Updated in place.
- `desired_size` (Number) Members wanted now, between `min_size` and `max_size`; `min_size` when omitted. With a `scaling_policy` the platform moves it, so leave it unset there: a configured value is set back on every apply.
- `scaling_policy` (Attributes) CPU target tracking: the platform adds members above `target_percent` average CPU and removes them below it. Removing the block removes the policy. Attributes:
  - `target_percent` (Number, Required) Target average CPU, 1–100.
  - `cooldown_seconds` (Number) Seconds between scaling actions, 0–86400; the panel's default when omitted.
  - `warmup_seconds` (Number) Seconds a new member's CPU is ignored, 0–86400; the panel's default when omitted.
  - `enabled` (Boolean) Whether the policy acts. Default `true`.
- `timeouts` (Object) `delete` (String, default `30m`): how long to wait for the members to drain.

### Attribute Reference

- `id` (Number) Group ID.
- `status` (String) `ACTIVE`, `PAUSED`, `SCALED_TO_ZERO`, `STOPPED`, `CONFIG_ERROR`, `ROLLING_UPDATE`, `DRAFT` or `DELETING`.
- `current_size` (Number) Members that exist now.
- `has_user_data` (Boolean) Whether the panel holds a cloud-init script for the members.
- `template_version` (Number) Version of the member template, raised by each change of it.
- `config_error_reason` (String) Why the group stopped converging, in `CONFIG_ERROR`.
- `date_created` (String) Creation time.

## Import

```shell
terraform import prodata_auto_scaling_group.web 61
```

The import uses the provider's project (`project_tag`); `user_data` is not imported, since the panel never returns it. Schedules, rolling updates and member operations are not managed by this resource.
