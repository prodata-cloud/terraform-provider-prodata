---
page_title: "prodata_security_group_attachment Resource - ProData Provider"
subcategory: "Networking"
description: |-
  Binds a security group to a VM interface.
---

# prodata_security_group_attachment (Resource)

Binds a security group to one VM interface. The group must have at least one rule. Only one security group may manage an interface; a conflicting existing binding fails instead of being replaced.

~> **Note:** Once a group is attached, all incoming traffic that its rules do not allow is blocked. Before you attach it, make sure the rules allow what you need to reach the VM, such as SSH.

`project_tag` is the project of the VM, and the VM must be in the selected region. The group belongs to that project, or to another project of the same company that has shown it to that project ("show in project" in the panel, or [`prodata_security_group_visibility`](security_group_visibility.md)).

Destroying the resource detaches this binding and clears its group rules using the platform's existing firewall behavior. The interface remains on the VM. Local interfaces have their firewall flag disabled where the platform supports that operation; public interfaces retain their firewall flag and IP filter. A binding changed to another group outside Terraform is never cleared by this resource's delete operation.

Requires the platform's `/api/v2/security-groups` API and `SECURITY_GROUPS` read/write permissions. ASG member interfaces remain controlled by the ASG and cannot be manually changed through this resource.

## Example Usage

The main network interface of a VM:

```terraform
resource "prodata_security_group" "web" {
  name = "web"
  rules = [
    { direction = "in", action = "ACCEPT", protocol = "tcp", destination_port = "443" }
  ]
}

resource "prodata_security_group_attachment" "example" {
  security_group_id = prodata_security_group.web.id
  vm_id             = prodata_vm.example.id
  interface_id      = prodata_vm.example.primary_interface_id
}
```

A VM and a group of different projects. The group belongs to another project of the company, which has shown it to the project of the VM, and `project_tag` is the project of the VM:

```terraform
variable "shared_security_group_id" {
  type        = number
  description = "ID of the group that the other project shows to this one."
}

resource "prodata_security_group_attachment" "shared" {
  security_group_id = var.shared_security_group_id
  vm_id             = prodata_vm.app.id
  interface_id      = prodata_vm.app.primary_interface_id
  project_tag       = prodata_vm.app.project_tag
}
```

The ID of a shown group, for `security_group_id`, can be a reference to the `prodata_security_group` in the same configuration, an `id` from the [`prodata_security_groups`](../data-sources/security_groups.md) data source, a variable, or the number in the URL of the group's page in the panel.

## Which interface_id

`interface_id` is the ID of the interface as the platform keeps it, not the `net0`/`net1` index, which can be reused after removal. Take it from:

| Interface | Value |
|---|---|
| The main local interface | `prodata_vm.<name>.primary_interface_id` |
| An additional local interface | `prodata_local_network_attachment.<name>.interface_id` |
| The public interface | `prodata_public_ip_attachment.<name>.interface_id` or `prodata_vm.<name>.public_interface_id` |

The [`prodata_vm` documentation](vm.md) says when `public_interface_id` is null and when it is set. An address that `prodata_public_ip_attachment` attaches in the same apply is not yet on the VM when `prodata_vm` is read: use the `interface_id` of the attachment then.

When you change `interface_id` yourself, the group is detached from the old interface before it is attached to the new one, and between the two steps it is on neither interface. A move of the VM to another network, described next, has no such gap. A group that is no longer shown to the VM's project is not detached by such a change: see [When the group is no longer shown to the VM's project](#when-the-group-is-no-longer-shown-to-the-vms-project).

A change of the VM's `local_network_id` gives the VM a new main interface. The platform moves the group to it while the VM is stopped, before the VM is started again. The attachment then changes `interface_id` in place, in the same apply: the old interface no longer exists, so there is nothing to detach, and the attachment confirms the group on the new one. If the platform refuses the move or takes it back, the group stays on the old interface.

A change of `security_group_id` replaces the attachment: the old group is detached before the new one is attached, and in between the interface has no group. If attaching the new group fails, the interface stays without a group until an apply succeeds. An old group that is no longer shown to the VM's project cannot be put back: see [When the group is no longer shown to the VM's project](#when-the-group-is-no-longer-shown-to-the-vms-project).

Do not change `security_group_id` of an attachment and `local_network_id` of its VM in the same apply. The old group is detached before the move, so the platform has no group to move, and the VM starts in the new network without one until the new group is attached. Make the two changes in two applies.

For several attachments, use `for_each` with keys that do not change, such as the name of the VM or the role of the interface, rather than `count` over a list, where the removal of one element shifts the others. If one apply moves an interface from one attachment to another, run `terraform plan` once more: when the interface has lost its group, the plan shows that the attachment is to be created, and the apply puts the group back. With different groups the first apply can also fail with code 631; apply again to finish the change. If a detach fails during such a change, one repeated apply may not be enough: see [Operation failures](#operation-failures).

## Schema

### Required

- `security_group_id` (Number) Positive security group ID. Changing it replaces the attachment.
- `vm_id` (Number) Positive platform VM ID. Changing it replaces the attachment.
- `interface_id` (Number) Positive, stable VM interface ID. Changing it moves the attachment to that interface without replacing it: the group is detached from the old interface first and then attached to the new one.

### Optional

- `region` (String) VM region context. Defaults to the provider region. Changing it replaces the attachment.
- `project_tag` (String) Project of the VM. Defaults to the provider project. Changing it replaces the attachment.

### Read-Only

- `id` (String) Composite `group_id/vm_id/interface_id` identifier.

## Import

Configure the provider with the matching project and region, then import the complete binding identity:

```shell
terraform import prodata_security_group_attachment.example 42/123/456
```

## When the group is no longer shown to the VM's project

An attachment made while the group was shown stays. It can still be read and removed, so `terraform plan` and `terraform destroy` keep working, but the group cannot be attached again.

Until the group is shown again, do not change `interface_id` of the attachment, do not recreate the attachment with the same group (with `-replace`, or by changing `vm_id`, `region` or `project_tag`), and do not shift a list of attachments made with `count`. Ask the group's owner to show the group to the VM's project first.

- On a change of `interface_id` the provider checks that the group is still shown before it detaches anything. If the group is not shown, the apply fails with code 714, the provider changes nothing, and the group stays on the old interface. If the VM has already moved to another network, the old interface no longer exists: the platform moved the group to the new one with the VM, and it stays there.
- A removal or a recreation of the attachment is not checked in this way: the group is detached, and the interface is left without its filter for incoming traffic until the owner shows the group again and it is attached once more.

A change of `security_group_id` is different: the old group is detached and the new one is attached. If the new group is attached, the interface has a filter. The old group cannot be put back while it is not shown, even if the new one was not attached.

If the group is no longer shown and the binding is already gone in the panel as well (an earlier destroy removed it without saving the state, or the VM was deleted outside Terraform), `terraform plan` and `terraform destroy` fail with code 714 and the attachment stays in the state: the platform answers with the same code when permissions are missing, so the provider does not forget the attachment on it. There are two ways out:

- The group's owner shows the group to the VM's project again. The next plan then removes the attachment from the state, and destroy succeeds.
- Check in the panel that the group is not on the interface, and remove the attachment from the state with `terraform state rm`.

While the group is not shown to the VM's project, the `local_network_id` of that VM cannot be changed: the platform takes the move back, and the apply fails with "Unable to move the virtual machine to another network". A running VM is stopped and started again for it, and the group stays on the old interface. The group's owner has to show the group again, or the attachment has to be removed first.

## Operation failures

Attaching or detaching fails with code 632 when the hypervisor refuses the change. The platform keeps what it had: a failed attach makes no binding, and a failed detach leaves the binding and the state as they were. Apply again once the fault is fixed, and after an exchange or a shift of interfaces between attachments check the result as described below.

When `interface_id` changes and detaching from the old interface fails, the new one is not touched: the group stays on the old interface, as does the state. When the check made before the detach fails, for a group that is no longer shown to the VM's project (code 714, see [When the group is no longer shown to the VM's project](#when-the-group-is-no-longer-shown-to-the-vms-project)) or because the platform does not answer it, neither interface is touched. When the group has left the old interface and the new one does not take it, the group is on neither: the apply fails, and the next plan shows that the attachment is to be created. Remove the cause and apply the same configuration again: that apply attaches the group to the new interface only, and detaches nothing from the old one, where another attachment may have put the group since. If the change followed a move of the VM to another network, the group is on the new interface already, and the repeated apply records it; if you no longer want the attachment, detach the group in the panel.

A refused detach needs one more check when interfaces are exchanged or shifted between attachments of one group. Two attachments can then record the same interface, while the platform keeps one binding for both. The next apply, with the same values or with the previous ones, can detach the group from that interface for one of them, succeed, and leave an interface without the group, that is, without its filter for incoming traffic. So after the repeated apply run `terraform plan` once more, and if it shows that an attachment is to be created, apply again. This also covers a list used with `count`, when an element was removed from it and removing the last attachment was refused. With different groups nothing is lost silently: the attachment whose interface is still taken fails with code 631, and finishing the change can take two more applies.
