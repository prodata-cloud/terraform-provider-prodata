resource "prodata_auto_scaling_group" "web" {
  name       = "web"
  image_id   = data.prodata_image.ubuntu.id
  network_id = prodata_local_network.app.id
  min_size   = 2
  max_size   = 6

  member_template = {
    cpu_cores      = 2
    ram            = 4
    disk_size      = 20
    disk_type      = "SSD"
    ssh_public_key = file("~/.ssh/id_ed25519.pub")
    user_data      = file("${path.module}/cloud-init.yaml")
  }

  scaling_policy = {
    target_percent = 60
  }
}
