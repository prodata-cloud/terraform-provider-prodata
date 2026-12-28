---
page_title: "prodata_images Data Source - ProData Provider"
subcategory: "Compute"
description: |-
  List all available ProData images (OS templates, custom images and templates made from a VM).
---

# prodata_images (Data Source)

List all available ProData images including OS templates, custom images and the templates made from a VM that the project sees.

## Example Usage

```terraform
data "prodata_images" "all" {}
```

## Templates made from a VM

A template made from a VM has an empty `name` and `is_custom = false`: look it up by `vm_template_name`.

```terraform
data "prodata_images" "all" {}

locals {
  golden_web = one([for image in data.prodata_images.all.images : image if image.vm_template_name == "golden-web"])
}
```

The element has two different numbers, and one cannot be used in place of the other:

- `local.golden_web.id` is the `image_id` of a `prodata_vm`;
- `local.golden_web.vm_template_id` manages which projects see the template, with [`prodata_vm_template_visibility`](../resources/vm_template_visibility.md).

`local.golden_web` is null when the project sees no template of the name. `one` fails when several templates have the name: add a condition on `owner_project_tag` then.

- `vm_template_id`, `vm_template_name` and `owner_project_tag` are set only on the templates made from a VM that are shown to the project. They are null on custom images and on public OS templates.
- A panel that does not report these fields yet leaves the three attributes null on every image.
- The `prodata_image` data source does not find a template made from a VM.

## Schema

### Optional

- `region` (String) Region ID override. If not specified, uses the provider's default region.
- `project_tag` (String) Project tag override. If not specified, uses the provider's default project tag.

### Attribute Reference

- `images` (List of Object) List of available images. Each image has the following attributes:
  - `id` (Number) The unique identifier of the image.
  - `name` (String) The name of the image. Empty for a template made from a VM.
  - `slug` (String) The slug of the image.
  - `is_custom` (Boolean) `true` if this is a custom image, `false` if it's a template: an OS template or a template made from a VM.
  - `vm_template_id` (Number) ID of a template made from a VM, by which its visibility to projects is managed. It is not the `id` of the image. Null for every other image.
  - `vm_template_name` (String) Name of a template made from a VM. Null for every other image.
  - `owner_project_tag` (String) Tag of the project that owns a template made from a VM. Null for every other image.
