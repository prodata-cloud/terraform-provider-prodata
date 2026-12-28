---
page_title: "prodata_vm Data Source - ProData Provider"
subcategory: "Compute"
description: |-
  Lookup a ProData virtual machine by ID.
---

# prodata_vm (Data Source)

Lookup a ProData virtual machine by its unique identifier.

## Example Usage

```terraform
data "prodata_vm" "example" {
  id = 12345
}
```

## Schema

### Required

- `id` (Number) The unique identifier of the virtual machine.

### Optional

- `region` (String) Region ID override. If not specified, uses the provider's default region.
- `project_tag` (String) Project tag override. If not specified, uses the provider's default project tag.

### Attribute Reference

- `name` (String) The name of the virtual machine.
- `guid` (String) The VM's globally-unique identifier assigned by the panel. Use this to reference the VM as a load balancer backend (`prodata_lb.backend_group.vm_ids`).
- `status` (String) The current status of the virtual machine (RUNNING, STOPPED, etc.).
- `cpu_cores` (Number) The number of CPU cores.
- `ram` (Number) The amount of RAM in GB.
- `disk_size` (Number) The size of the disk in GB.
- `disk_type` (String) The type of disk (HDD, SSD, or NVME).
- `private_ip` (String) The private IP address of the virtual machine.
- `public_ip` (String) The public IP address assigned to the virtual machine (if any).
- `local_network_id` (Number) The ID of the local network the VM is attached to.
- `primary_interface_id` (Number) The ID of the VM's main network interface, the one in the network `local_network_id`: the value for `interface_id` of `prodata_security_group_attachment`. It is a new one after the VM is moved to another network (`local_network_id` changes). Null when the VM has no interface in that network, when the panel does not have the call that lists the VM's interfaces, or, with a warning, when that list cannot be read.
- `public_interface_id` (Number) The ID of the VM's public interface: the value for `interface_id` of `prodata_security_group_attachment`. It may be set while `public_ip` is empty: that is so when the address was attached to the VM in the panel. It is null when the VM has no public interface or the panel does not return the field.
- `description` (String) Description of the virtual machine.
