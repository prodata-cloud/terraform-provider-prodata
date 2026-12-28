data "prodata_images" "all" {}

output "images" {
  value = data.prodata_images.all.images
}

# A template made from a VM has an empty name: look it up by vm_template_name.
locals {
  golden_web = one([for image in data.prodata_images.all.images : image if image.vm_template_name == "golden-web"])
}

# id is the image_id of a new VM; vm_template_id manages which projects see the template.
# The output is null when the project sees no template of the name.
output "golden_web" {
  value = local.golden_web == null ? null : {
    image_id       = local.golden_web.id
    vm_template_id = local.golden_web.vm_template_id
  }
}
