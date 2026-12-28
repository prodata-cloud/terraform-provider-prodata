---
page_title: "prodata_security_groups Data Source - ProData Provider"
subcategory: "Networking"
description: |-
  List the ProData security groups of a project and those shown to it.
---

# prodata_security_groups (Data Source)

List the security groups of a project and those shown to it.

The list holds the groups of the project and the groups that other projects of the company show to
it ("show in project" in the panel); `owner_project_tag` tells which project each one belongs to.
The `id` of any of them is accepted as `security_group_id` of
[`prodata_security_group_attachment`](../resources/security_group_attachment.md) for a VM of the
listed project. Terraform changes and deletes a group only through its owner project. A panel that
does not list shown groups returns only the project's own ones.

The list does not include the rules of the groups.

Requires the platform's `/api/v2/security-groups` API and `SECURITY_GROUPS` read permission. With a
panel that does not have this API the data source fails.

## Example Usage

```terraform
data "prodata_security_groups" "all" {}
```

A group picked by its name and attached to a VM. If several listed groups have that name, `one()`
fails: add a condition on `owner_project_tag` to choose among them. The number at the end of a tag
identifies the project and stays when the project is renamed.

```terraform
data "prodata_security_groups" "all" {}

resource "prodata_security_group_attachment" "web" {
  security_group_id = one([for g in data.prodata_security_groups.all.security_groups : g.id if g.name == "web"])
  vm_id             = prodata_vm.example.id
  interface_id      = prodata_vm.example.primary_interface_id
}
```

A group that is no longer shown to the project drops out of the list. The expression above then
finds nothing, and `terraform plan` fails until the group is shown again. What
[When the group is no longer shown to the VM's project](../resources/security_group_attachment.md#when-the-group-is-no-longer-shown-to-the-vms-project)
says about `terraform plan` continuing to work does not apply to an attachment that takes the ID
this way.

## Schema

### Optional

- `region` (String) Region ID override. If not specified, uses the provider's default region.
- `project_tag` (String) Project tag override. If not specified, uses the provider's default project tag.

### Attribute Reference

- `security_groups` (List of Object) List of available security groups. Each security group has the following attributes:
  - `id` (Number) The unique identifier of the security group.
  - `name` (String) The name of the security group.
  - `owner_project_tag` (String) The tag of the project the security group belongs to. It differs from the listed project for a group that another project shows to it. Null if the panel does not report it.
