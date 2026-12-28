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
