---
page_title: "prodata_volume Resource - ProData Provider"
subcategory: "Storage"
description: |-
  Manages a ProData volume.
---

# prodata_volume (Resource)

Manages a ProData volume.

-> **Note:** On newer panels a create can answer that the volume is reserved but still being created. The provider then waits (up to 15 minutes) for that volume to appear instead of sending the create again. If a volume with the configured name already exists, the create fails and tells you to import it (`terraform import prodata_volume.<name> <id>`); the provider does not take over an existing volume on its own.

~> **Note:** Only the `name` attribute can be updated in-place. Changing `type`, `size`, `region`, or `project_tag` will force the creation of a new volume (destroy and recreate).

## Example Usage

```terraform
resource "prodata_volume" "example" {
  name = "my-volume"
  type = "HDD"
  size = 10
}
```

## Schema

### Required

- `name` (String) The name of the volume. **This is the only attribute that can be updated in-place.**
- `type` (String) The type of the volume (HDD or SSD). Changing this forces a new resource.
- `size` (Number) The size of the volume in GB. Changing this forces a new resource.

### Optional

- `region` (String) Region where the volume will be created. If not specified, uses the provider's default region. Changing this forces a new resource.
- `project_tag` (String) Project tag where the volume will be created. If not specified, uses the provider's default project_tag. Changing this forces a new resource.

### Attribute Reference

- `id` (Number) The unique identifier of the volume.

## Import

Volumes can be imported using their ID:

```shell
terraform import prodata_volume.example <volume_id>
```

Example:

```shell
terraform import prodata_volume.example 123
```
