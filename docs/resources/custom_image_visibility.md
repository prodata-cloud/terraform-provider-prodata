---
page_title: "prodata_custom_image_visibility Resource - ProData Provider"
subcategory: "Compute"
description: |-
  Manages which projects see a custom image.
---

# prodata_custom_image_visibility (Resource)

Manages which projects of the company see a custom image: a list of projects, or all projects. This resource is for a custom image (`is_custom = true`), not for an OS template; a template made from a VM has its own resource, [`prodata_vm_template_visibility`](vm_template_visibility.md).

~> **Note:** The resource owns the whole visibility of the image. Creating or changing it replaces what is set in the panel, and projects that the user of the API key is not a member of lose the image; neither `terraform plan` nor an import shows such projects. To keep the visibility that the panel already has, [import](#import) the resource first and check `terraform plan`. Use one visibility resource for an image.

Set either `project_tags` or `all_projects = true`:

- `project_tags` lists the projects that see the image. The owner project always sees it, listed or not, and `project_tags = []` leaves the image to its owner alone. The number at the end of a tag identifies the project, so renaming a project changes nothing. If no project of the API key user is found for a tag, the apply fails, names the tag and changes nothing.
- With `all_projects = true` the image is shown to all projects, and new projects get it without another apply. Do not set `project_tags` together with it.

`project_tag` is the owner project of the image, by default the project of the provider. Terraform changes the visibility of an image only through its owner project.

A change made in the panel, to `all_projects` or to the projects that the user of the API key is a member of, shows in `terraform plan`, and the next apply restores the configured visibility. With `all_projects = true` the list of projects is not compared: only a change of `all_projects` itself shows. The panel does not lock the visibility while it changes: do not change it in the panel during an apply, and do not manage one image with two resources. Changes made at the same time can overwrite or mix with each other, or fail; check the next `terraform plan`.

Destroying the resource leaves the image visible to its owner project only, also after `all_projects = true`. The image itself is not deleted. If the image no longer exists, the resource leaves the state at the next refresh, without an error.

## Example Usage

```terraform
# A custom image of the provider project, shown to another project of the company. The owner project
# always sees it. Look the image up by `name`, which finds custom images (`is_custom = true`). A
# lookup by `slug` answers with an OS template, and the IDs of templates are counted separately: the
# ID of a template can be the ID of another custom image.
data "prodata_image" "golden" {
  name = "golden"
}

resource "prodata_custom_image_visibility" "golden" {
  image_id     = data.prodata_image.golden.id
  project_tags = ["other-project-456"]
}

# A custom image shown to all projects, including those created later.
data "prodata_image" "base" {
  name = "base"
}

resource "prodata_custom_image_visibility" "base" {
  image_id     = data.prodata_image.base.id
  all_projects = true
}
```

## Using the image in another project

A project that the image is shown to sees it in the [`prodata_images`](../data-sources/images.md) and [`prodata_image`](../data-sources/image.md) data sources.

A resource of such a project that uses the image and is in the same configuration, such as a `prodata_vm`, needs `depends_on` on the visibility resource: the ID of the image alone does not make Terraform wait until the image is shown.

## Replacing the resource and changing its address

When one `terraform apply` sets the visibility of an image and also destroys another instance of this resource for the same image, the visibility that was set stays. This is so for a replacement, also with `create_before_destroy`, which the resource takes over from the resources that depend on it, and for a new address without `moved`.

With the usual order of a replacement, and with a new address without `moved`, the image can be left to its owner for a short time. With a `moved` block Terraform changes nothing in the panel, so change the address of the resource, or its `for_each` key, this way:

```terraform
moved {
  from = prodata_custom_image_visibility.golden
  to   = prodata_custom_image_visibility.release
}
```

The image can also be left to its owner only when a replacement broke off and a later `terraform apply` destroys the former instance, or when the former and the new instance have different provider configurations. `terraform plan` then shows the difference, and `terraform apply` shows the image to the projects again.

## Tags that are known only during the apply

A tag in `project_tags` can be known only during the apply, for example the `project_tag` of a resource that the same apply creates. The first `terraform apply` can then fail with Terraform's error `Provider produced inconsistent final plan`. The visibility is not changed by it: run `terraform apply` again, and it passes.

## Requirements

The panel needs the visibility methods of API v2, and the API key and its user need `PROJECT_MANAGEMENT` read and write permissions in the owner project. With a panel that does not have these methods `terraform apply`, and `terraform plan` of a resource that is already in the state, fail with an error that says so; the resource stays in the state.

## Schema

### Required

- `image_id` (Number) ID of a custom image (`is_custom = true`). The IDs of OS templates are counted separately, so the ID of a template can be the ID of another custom image. Changing it replaces the resource.

### Optional

- `project_tags` (Set of String) Tags of the projects that see the image. Required unless `all_projects = true`.
- `all_projects` (Boolean) Show the image to all projects. Defaults to `false`.
- `project_tag` (String) Owner project of the image. Defaults to the provider project. Changing it updates the resource in place.

## Import

The import reads the image through the project of the provider: set the provider `project_tag` to the owner project, then import by the ID of the image:

```shell
terraform import prodata_custom_image_visibility.golden 123
```

The imported list holds the projects that see the image, without the owner. Writing the owner in `project_tags` or leaving it out makes no difference to the plan.
