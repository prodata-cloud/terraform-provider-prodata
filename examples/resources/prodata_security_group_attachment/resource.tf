# The main network interface of a VM.
resource "prodata_security_group_attachment" "example" {
  security_group_id = prodata_security_group.web.id
  vm_id             = prodata_vm.example.id
  interface_id      = prodata_vm.example.primary_interface_id
}

# A VM and a group of different projects: the group belongs to another project of the company,
# which has shown it to the project of the VM. project_tag is the project of the VM.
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
