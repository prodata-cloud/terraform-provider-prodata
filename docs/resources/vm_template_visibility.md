---
page_title: "prodata_vm_template_visibility Resource - ProData Provider"
subcategory: "Compute"
description: |-
  Manages which projects see a template made from a VM.
---

# prodata_vm_template_visibility (Resource)

Manages which projects of the company see a template made from a VM: a list of projects, or all projects. Only a template made from a VM has a visibility to manage, not a public OS template.

The resource takes the `vm_template_id` of the template's element in [`prodata_images`](../data-sources/images.md). The `id` of the same element is the `image_id` of a `prodata_vm`. These are two different numbers: do not use one in place of the other, as the wrong number can be that of another template of the company.

~> **Note:** The resource owns the whole visibility of the template. Creating or changing it replaces what is set in the panel, and projects that the user of the API key is not a member of lose the template; neither `terraform plan` nor an import shows such projects. A template created in the panel is by default shown to all projects. To keep the visibility that the panel already has, [import](#import) the resource first and check `terraform plan`. Use one visibility resource for a template.

Set either `project_tags` or `all_projects = true`:

- `project_tags` lists the projects that see the template. The owner project always sees it, listed or not, and `project_tags = []` leaves the template to its owner alone. The number at the end of a tag identifies the project, so renaming a project changes nothing. If no project of the API key user is found for a tag, the apply fails, names the tag and changes nothing.
- With `all_projects = true` the template is shown to all projects, and new projects get it without another apply. Do not set `project_tags` together with it.

`project_tag` is the owner project of the template, by default the project of the provider. Terraform changes the visibility of a template only through its owner project.

A change made in the panel, to `all_projects` or to the projects that the user of the API key is a member of, shows in `terraform plan`, and the next apply restores the configured visibility. With `all_projects = true` the list of projects is not compared: only a change of `all_projects` itself shows. The panel does not lock the visibility while it changes: do not change it in the panel during an apply, and do not manage one template with two resources. Changes made at the same time can overwrite or mix with each other, or fail; check the next `terraform plan`.

Destroying the resource leaves the template visible to its owner project only, also after `all_projects = true`. The template itself is not deleted. If the template no longer exists, the resource leaves the state at the next refresh, without an error.

A project that the template is no longer shown to keeps the VMs it has already made from it, unchanged. It cannot make new VMs from the template any more, and its auto scaling groups cannot make new machines from it.

## Example Usage

```terraform
# A template made from a VM, shown to another project of the company. The owner project always sees
# it. The template is looked up by name among the images of the provider project, which owns it.
data "prodata_images" "all" {}

locals {
  golden_web = one([for image in data.prodata_images.all.images : image if image.vm_template_name == "golden-web"])
  base_web   = one([for image in data.prodata_images.all.images : image if image.vm_template_name == "base-web"])
}

resource "prodata_vm_template_visibility" "golden_web" {
  # Not local.golden_web.id, which is for the image_id of a VM.
  vm_template_id = local.golden_web.vm_template_id
  project_tags   = ["other-project-456"]
}

# A template shown to all projects, including those created later.
resource "prodata_vm_template_visibility" "base_web" {
  vm_template_id = local.base_web.vm_template_id
  all_projects   = true
}
```

## Using the template in another project

A project that the template is shown to sees it in the [`prodata_images`](../data-sources/images.md) data source, with `vm_template_name` and `owner_project_tag`, and makes a VM from it with the `id` of the element as `image_id`. The [`prodata_image`](../data-sources/image.md) data source does not find it.

The `id` of a template is the same in the list of the owner project and in the list of the other project. So when the visibility resource and a `prodata_vm` or `prodata_auto_scaling_group` of the other project are in one configuration, take the `image_id` from the list of the owner project, as in the example above, with no `depends_on` on that data source. Set `depends_on` on the visibility resource in the `prodata_vm` or `prodata_auto_scaling_group` itself: nothing else makes Terraform wait until the template is shown.

Do not set that `depends_on` on a `prodata_images` data source instead. Whenever the visibility resource has a change to apply, Terraform then reads the data source only during the apply, so the `image_id` taken from it is unknown in the plan, and a `prodata_vm` or a `prodata_auto_scaling_group` with a new `image_id` is replaced: adding one project to `project_tags` would plan to destroy the VM with its disk and create it again.

## Replacing the resource and changing its address

When one `terraform apply` sets the visibility of a template and also destroys another instance of this resource for the same template, the visibility that was set stays. This is so for a replacement, also with `create_before_destroy`, which the resource takes over from the resources that depend on it, and for a new address without `moved`.

With the usual order of a replacement, and with a new address without `moved`, the template can be left to its owner for a short time. With a `moved` block Terraform changes nothing in the panel, so change the address of the resource, or its `for_each` key, this way:

```terraform
moved {
  from = prodata_vm_template_visibility.golden_web
  to   = prodata_vm_template_visibility.release
}
```

The template can also be left to its owner only when a replacement broke off and a later `terraform apply` destroys the former instance, or when the former and the new instance have different provider configurations. `terraform plan` then shows the difference, and `terraform apply` shows the template to the projects again.

## Tags that are known only during the apply

A tag in `project_tags` can be known only during the apply, for example the `project_tag` of a resource that the same apply creates. The first `terraform apply` can then fail with Terraform's error `Provider produced inconsistent final plan`. The visibility is not changed by it: run `terraform apply` again, and it passes.

## Requirements

The panel needs the visibility methods of API v2 for templates made from a VM, and the API key and its user need `PROJECT_MANAGEMENT` read and write permissions in the owner project. A panel can manage the visibility of local networks, security groups and custom images and not yet that of templates. With a panel that does not have these methods `terraform apply`, and `terraform plan` of a resource that is already in the state, fail with an error that says so; the resource stays in the state.

## Schema

### Required

- `vm_template_id` (Number) ID of a template made from a VM: the `vm_template_id` of its element in `prodata_images`, not the `id`. Changing it replaces the resource.

### Optional

- `project_tags` (Set of String) Tags of the projects that see the template. Required unless `all_projects = true`.
- `all_projects` (Boolean) Show the template to all projects. Defaults to `false`.
- `project_tag` (String) Owner project of the template. Defaults to the provider project. Changing it updates the resource in place.

## Import

The import reads the template through the project of the provider: set the provider `project_tag` to the owner project, then import by the `vm_template_id` of the template:

```shell
terraform import prodata_vm_template_visibility.golden_web 123
```

The imported list holds the projects that see the template, without the owner. Writing the owner in `project_tags` or leaving it out makes no difference to the plan.
