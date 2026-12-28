---
page_title: "prodata_security_group_visibility Resource - ProData Provider"
subcategory: "Networking"
description: |-
  Manages which projects see a security group.
---

# prodata_security_group_visibility (Resource)

Manages which projects of the company see a security group: a list of projects, or all projects.

~> **Note:** The resource owns the whole visibility of the group. Creating or changing it replaces what is set in the panel, and projects that the user of the API key is not a member of lose the group; neither `terraform plan` nor an import shows such projects. To keep the visibility that the panel already has, [import](#import) the resource first and check `terraform plan`. Use one visibility resource for a group.

Set either `project_tags` or `all_projects = true`:

- `project_tags` lists the projects that see the group. The owner project always sees it, listed or not, and `project_tags = []` leaves the group to its owner alone. The number at the end of a tag identifies the project, so renaming a project changes nothing. If no project of the API key user is found for a tag, the apply fails, names the tag and changes nothing.
- With `all_projects = true` the group is shown to all projects, and new projects get it without another apply. Do not set `project_tags` together with it.

`project_tag` is the owner project of the group, by default the project of the provider. Terraform changes the group and its visibility only through its owner project.

A change made in the panel, to `all_projects` or to the projects that the user of the API key is a member of, shows in `terraform plan`, and the next apply restores the configured visibility. With `all_projects = true` the list of projects is not compared: only a change of `all_projects` itself shows. The panel does not lock the visibility while it changes: do not change it in the panel during an apply, and do not manage one group with two resources. Changes made at the same time can overwrite or mix with each other, or fail; check the next `terraform plan`.

Destroying the resource leaves the group visible to its owner project only, also after `all_projects = true`. The group itself is not deleted. If the group no longer exists, the resource leaves the state at the next refresh, without an error.

Removing a project from the list, or destroying the resource, does not detach the group from the VMs of that project: the attachments stay. See [When the group is no longer shown to the VM's project](security_group_attachment.md#when-the-group-is-no-longer-shown-to-the-vms-project).

## Example Usage

```terraform
# A group of the provider project, shown to another project of the company. The owner project
# always sees it.
resource "prodata_security_group" "web" {
  name = "web"
  rules = [
    { direction = "in", action = "ACCEPT", protocol = "tcp", destination_port = "443" }
  ]
}

resource "prodata_security_group_visibility" "web" {
  security_group_id = prodata_security_group.web.id
  project_tags      = ["other-project-456"]
}

# A group shown to all projects, including those created later.
resource "prodata_security_group" "ssh" {
  name = "ssh"
  rules = [
    { direction = "in", action = "ACCEPT", protocol = "tcp", destination_port = "22" }
  ]
}

resource "prodata_security_group_visibility" "ssh" {
  security_group_id = prodata_security_group.ssh.id
  all_projects      = true
}
```

## Using the group in another project

A project that the group is shown to sees it in the [`prodata_security_groups`](../data-sources/security_groups.md) data source and attaches it with [`prodata_security_group_attachment`](security_group_attachment.md). A panel that does not list shown groups returns only the project's own ones.

An attachment in such a project that is in the same configuration needs `depends_on` on the visibility resource: the ID of the group alone does not make Terraform wait until the group is shown.

```terraform
resource "prodata_security_group_attachment" "app" {
  security_group_id = prodata_security_group.web.id
  vm_id             = prodata_vm.app.id
  interface_id      = prodata_vm.app.primary_interface_id
  project_tag       = prodata_vm.app.project_tag

  depends_on = [prodata_security_group_visibility.web]
}
```

## Replacing the resource and changing its address

When one `terraform apply` sets the visibility of a group and also destroys another instance of this resource for the same group, the visibility that was set stays. This is so for a replacement, also with `create_before_destroy`, which the resource takes over from the resources that depend on it, and for a new address without `moved`.

With the usual order of a replacement, and with a new address without `moved`, the group can be left to its owner for a short time. With a `moved` block Terraform changes nothing in the panel, so change the address of the resource, or its `for_each` key, this way:

```terraform
moved {
  from = prodata_security_group_visibility.web
  to   = prodata_security_group_visibility.frontend
}
```

The group can also be left to its owner only when a replacement broke off and a later `terraform apply` destroys the former instance, or when the former and the new instance have different provider configurations. `terraform plan` then shows the difference, and `terraform apply` shows the group to the projects again.

## Tags that are known only during the apply

A tag in `project_tags` can be known only during the apply, for example the `project_tag` of a resource that the same apply creates. The first `terraform apply` can then fail with Terraform's error `Provider produced inconsistent final plan`. The visibility is not changed by it: run `terraform apply` again, and it passes.

## Requirements

The panel needs the visibility methods of API v2, and the API key and its user need `PROJECT_MANAGEMENT` read and write permissions in the owner project. With a panel that does not have these methods `terraform apply`, and `terraform plan` of a resource that is already in the state, fail with an error that says so; the resource stays in the state.

## Schema

### Required

- `security_group_id` (Number) ID of the security group. Changing it replaces the resource.

### Optional

- `project_tags` (Set of String) Tags of the projects that see the group. Required unless `all_projects = true`.
- `all_projects` (Boolean) Show the group to all projects. Defaults to `false`.
- `project_tag` (String) Owner project of the group. Defaults to the provider project. Changing it updates the resource in place.

## Import

The import reads the group through the project of the provider: set the provider `project_tag` to the owner project, then import by the ID of the group:

```shell
terraform import prodata_security_group_visibility.web 123
```

The imported list holds the projects that see the group, without the owner. Writing the owner in `project_tags` or leaving it out makes no difference to the plan.
