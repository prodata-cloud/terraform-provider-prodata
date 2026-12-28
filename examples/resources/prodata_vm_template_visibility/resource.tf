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
