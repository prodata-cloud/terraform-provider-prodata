---
page_title: "prodata_lb Resource - ProData Provider"
subcategory: "Load Balancer"
description: |-
  Manages a ProData L4 load balancer (TCP/UDP) backed by hidden nginx VMs.
---

# prodata_lb (Resource)

Manages a ProData layer-4 load balancer (TCP or UDP). The platform provisions two hidden nginx VMs in the target local network to back the LB; these VMs are not directly visible or manageable through this provider. Traffic is distributed across the backend VMs in round-robin order.

A balancer dispatches traffic to one of:

- a set of ProData VMs (`backend_group.vm_ids`) — referred to as `FRONTEND` source on the server,
- an auto scaling group (`backend_group.asg_id`) — also `FRONTEND` source, or
- an entire Kubernetes node pool (`backend_group.node_pool_id`) — `CCM` source.

VMs and an auto scaling group are swapped for each other in place, as is one group for another. Switching to or from a node pool forces resource replacement. Other changes (renaming, port edits, swapping VM members in/out, adjusting `description`) are applied in place.

~> **Note:** A load balancer backed by `backend_group.node_pool_id` belongs to that pool's cluster project. Its `project_tag` (or the provider default) must match that project. The provider reads the pool and checks that its cluster is listed in the selected project before creating the balancer; a missing parent or an unreadable listing stops creation.

For this node-pool mode, the API key needs Kubernetes **read** permission to verify the parent, in addition to its load-balancer permissions. VM-backed balancers do not perform this Kubernetes lookup.

~> **Note:** Creating a load balancer requires at least **three** free IPs in `network_id` (one VIP plus two for the hidden nginx VMs). The server returns error code 737 ("Insufficient free IPs in network for load balancer.") when the network does not have enough; the provider surfaces this as a clear plan/apply error.

~> **Note:** `name`, `description`, `port`, and `backend_group` content (VM members, the auto scaling group, or a switch between the two) are updated in place. Changing `region`, `project_tag`, `type`, `protocol`, `network_id`, or switching to or from a node pool forces a new resource. The hidden nginx VMs are not re-provisioned on in-place updates.

~> **Note:** `description` is **not configurable for CCM (node pool) load balancers.** The panel owns it — it sets `"CCM: <name>"` and ignores any caller-supplied value on both create and update. The provider rejects a user-supplied `description` at plan time to surface the constraint — omit `description` for CCM balancers and let the provider read the panel value back into state.

## Example Usage

### External TCP load balancer backed by VMs

```terraform
resource "prodata_lb" "web" {
  name        = "web-lb"
  description = "Production web tier"
  type        = "external"
  protocol    = "TCP"
  network_id  = prodata_local_network.web.id

  port = [
    { port = 443, target_port = 8443 },
    { port = 80, target_port = 8080 },
  ]

  backend_group = {
    vm_ids = [
      prodata_vm.web_1.guid,
      prodata_vm.web_2.guid,
    ]
  }
}
```

### Internal UDP load balancer

```terraform
resource "prodata_lb" "metrics" {
  name       = "metrics-collector"
  type       = "internal"
  protocol   = "UDP"
  network_id = prodata_local_network.metrics.id

  port = [
    { port = 8125, target_port = 8125 },
  ]

  backend_group = {
    vm_ids = [prodata_vm.collector.guid]
  }
}
```

### External load balancer fronting a Kubernetes node pool

```terraform
resource "prodata_lb" "ingress" {
  name       = "ingress-lb"
  type       = "external"
  protocol   = "TCP"
  network_id = data.prodata_local_network.k8s.id

  port = [
    { port = 443, target_port = 30443 },
  ]

  backend_group = {
    node_pool_id = 42
  }
}
```

### Load balancer of an auto scaling group

```terraform
resource "prodata_lb" "app" {
  name       = "app-lb"
  type       = "external"
  protocol   = "TCP"
  network_id = prodata_local_network.app.id

  port = [
    { port = 443, target_port = 8443 },
  ]

  backend_group = {
    asg_id = prodata_auto_scaling_group.web.id
  }
}
```

## Auto scaling group backends

`asg_id` is `prodata_auto_scaling_group.<name>.id`, or the number in the address of the group's page in the panel. The group must run on the load balancer's `network_id` and belong to its project.

The platform keeps the backends in step with the members of the group. The group growing or shrinking, down to no members at all, shows no difference in `terraform plan`.

Creating such a load balancer needs a panel that knows auto scaling groups as backends. Any change of it, to its name or ports too, needs a panel that confirms it can replace the backends; with a panel that does not, `apply` fails before changing the load balancer.

~> **Note:** While its group is deleted, or being replaced (for example by a new `image_id`), the load balancer has no backends until the new group has running members. `terraform plan` shows the difference. If the group was deleted outside Terraform and the configuration still names it, `apply` fails; name another backend.

`backend_selector_drift` is `true` when the panel has backends on the load balancer that the configuration cannot describe: a second group, a node pool, or VMs next to a group. The refresh warns and names them, and the next `apply` keeps only the backend set in the configuration. This needs a panel that confirms it can replace the backends; with a panel that does not, `apply` fails: upgrade the panel, or, to keep using `vm_ids`, detach the group in the panel.

With `lifecycle { ignore_changes = [backend_group] }` the plan takes `backend_group` from the state. When the state has both `asg_id` and `vm_ids`, or none of the backends, nothing can be sent for it: the plan is empty by itself. A change of the name, description, ports or `proxy_protocol` is planned, but `apply` fails before changing the load balancer: remove the extra backends in the panel, or remove `backend_group` from `ignore_changes`. `terraform destroy` works, and so does a replacement of the load balancer, which is created with the backends set in the configuration. When the state names one kind of backend, the next `apply` keeps only that one, as above.

## Schema

### Required

- `name` (String) Load balancer name. Must be unique within the parent organization and region. Updated in place.
- `type` (String) Load balancer type: `external` (public IP) or `internal` (private VIP only). Changing this forces a new resource.
- `protocol` (String) L4 protocol: `TCP` or `UDP`. Case-sensitive — the provider rejects any other value at plan time (the panel silently downgrades unknown values to TCP, so the validator is strict here). One protocol per balancer; mixed protocols on one LB are not supported. Changing this forces a new resource.
- `network_id` (Number) Local network ID. For VM backends, every VM in `backend_group.vm_ids` must belong to this network, and the group of `backend_group.asg_id` must run on it. For Kubernetes node pool backends, this must match the cluster's network. Changing this forces a new resource.
- `port` (Set of Object, 1-10 entries) Port mappings. Re-ordering entries does not produce a diff (set semantics). Each entry has:
  - `port` (Number, required) Port exposed on the load balancer (1-65535).
  - `target_port` (Number, required) Port on each backend (1-65535).
- `backend_group` (Object) Backend selection. Exactly one of `vm_ids`, `asg_id` or `node_pool_id` must be set:
  - `vm_ids` (Set of String, optional) Set of VM guids — the `guid` attribute on `prodata_vm`. At least one entry required when this mode is used. Re-ordering produces no diff. Used by `FRONTEND`-source LBs.

~> **Note:** `vm_ids` expects VM **guids** — the computed `guid` attribute of `prodata_vm` (e.g. `prodata_vm.web[*].guid`), **not** the numeric `prodata_vm.id`. Passing the id (or any non-guid value) fails the create with a backend-not-found error.
  - `asg_id` (Number, optional) Auto scaling group ID, at least 1 — see [Auto scaling group backends](#auto-scaling-group-backends). Used by `FRONTEND`-source LBs.
  - `node_pool_id` (Number, optional) Kubernetes node pool ID. Whole-pool only (no partial backends). Changing the pool itself forces a new resource — see "Known Limitations" for the reason.

### Optional

- `region` (String) Region ID. If omitted, uses the provider's default region. Changing this forces a new resource.
- `project_tag` (String) Project tag the load balancer belongs to. If omitted, uses the provider default. Changing this forces a new resource.
- `description` (String) Free-form description. Updated in place. **Not configurable for CCM load balancers** — see note above.
- `proxy_protocol` (Boolean) Send the PROXY protocol (v1) header to the backends, so they see the client's address. TCP load balancers with `backend_group.vm_ids` or `backend_group.asg_id` only; requires a panel that supports it (against an older panel the create warns and a later update fails, instead of the setting being silently ignored). Omitted, the load balancer keeps what it has (off for a new one), so a header switched on in the panel stays on. Updated in place.
- `reserved_ip_pool_id` (Number) ID of a public IP kept from a deleted load balancer (`keep_public_ip_on_destroy`) to give this external load balancer instead of a new one. Load balancers with `backend_group.vm_ids` or `backend_group.asg_id` only. The panel does not report it, so setting it on an imported load balancer, or removing it, only records that; changing it to another IP forces a new resource.
- `keep_public_ip_on_destroy` (Boolean) Keep the public IP when the load balancer is destroyed, reserved for a later load balancer (`reserved_ip_pool_id`). Load balancers with `backend_group.vm_ids` or `backend_group.asg_id` only. Default `false`: the platform's default, which releases the IP unless it is reserved (an IP taken through `reserved_ip_pool_id` stays reserved, so a replacement can take it again). Changing it alone sends nothing to the panel.
- `timeouts` (Object) See [Timeouts](#timeouts) below.

### Attribute Reference

- `id` (Number) Load balancer ID assigned by the panel.
- `source` (String) Backend source reported by the panel: `FRONTEND` (VM or auto scaling group backends) or `CCM` (Kubernetes node pool).
- `status` (String) Lifecycle status: `NEW`, `PROCESSING`, `SUCCESS`, `DELETED`, or `FAIL`. After a successful `apply`, this will read `SUCCESS`.
- `public_ip` (String) Public IP assigned to external load balancers. Null for internal balancers and transiently null while status is `NEW`.
- `private_ip` (String) Private VIP allocated inside `network_id`. May be transiently null while status is `NEW`.
- `date_created` (String) Server-reported creation timestamp.
- `backend_selector_drift` (Boolean) Whether the panel has backends on this load balancer that the configuration cannot describe: a second group, a node pool, or VMs next to a group. The next apply removes them — see [Auto scaling group backends](#auto-scaling-group-backends) for when it cannot.

### Timeouts

Configure operation timeouts via the optional `timeouts` attribute. Defaults are tuned to typical nginx VM provisioning latency:

```terraform
resource "prodata_lb" "example" {
  # ...

  timeouts = {
    create = "30m"
    update = "30m"
    delete = "15m"
  }
}
```

- `create` (String) Default `30m`.
- `update` (String) Default `30m`.
- `delete` (String) Default `15m`.

The provider polls the LB status every 30s during `create`, `update`, and `delete`; the timeout bounds the total wait.

## Import

Load balancers are imported using their numeric ID, scoped to the provider's default region and project:

```shell
terraform import prodata_lb.example 42
```

To import an LB that lives in a different region or project, use the composite form `{region}/{id}@{project_tag}`:

```shell
terraform import prodata_lb.example UZ-5/42@my-project
```

With the bare-ID form, `region` and `project_tag` are seeded from the provider defaults; if the LB lives elsewhere, either use the composite form or set them explicitly in your configuration before the next `terraform plan` so the read scopes correctly.

A load balancer of an auto scaling group is imported with the group in `backend_group.asg_id`, not with its members in `vm_ids`; of several attached groups the first is taken, and `backend_selector_drift` is `true`.

~> **Note:** A `CCM`-source LB imported with this resource cannot have its `node_pool_id` populated from state — the panel does not surface `node_pool_id` on the GET endpoint. You must set `backend_group.node_pool_id` in your HCL after import to match the actual pool, otherwise the next plan will not be able to manage backend membership and update operations will fail. See "Known Limitations".

## Known Limitations

- **IP auto-allocation is API-key only.** Creates that omit explicit IPs allocate a VIP and the two nginx backend IPs from the network's free pool — this is enabled for API-key callers (i.e. Terraform) but not for JWT/UI callers. If the network has fewer than three free IPs the create fails with server error 737.
- **`getFreeNetIps` is a snapshot.** Two near-simultaneous LB creates against the same near-full network can both be told the same free IPs, racing for the same VIP. The platform's resolution path is being hardened; for now, serialize LB creates against tight networks (`depends_on` between resources, or `terraform apply -parallelism=1`) when free IP capacity is close to the minimum.
- **Switching `node_pool_id` requires destroy+recreate.** The panel's configure endpoint has no `nodePoolId` parameter, so the provider gates pool swaps via `RequiresReplace`. Same-pool configures (rename, port edits) are applied in place as expected.
- **A `backend_group` that is unknown as a whole at plan time.** When the whole block depends on a value known only after apply (for example a conditional on another resource's attribute), the plan cannot tell whether the backend mode or `node_pool_id` of an existing balancer will change. If one of them does, `terraform apply` stops with `Provider produced inconsistent final plan` before touching the balancer; run `terraform apply` again and the new plan shows the replacement. A block that is known but has an unknown member (`node_pool_id = prodata_kubernetes_node_pool.pool.id`) is not affected.
- **`node_pool_id` is not surfaced on GET.** The panel does not return `nodePoolId` in the load-balancer read shape, so the resource preserves it from prior state. After `terraform import`, you must restate it in HCL — see the Import note. Track node-pool membership separately through your Kubernetes tooling.
- **`description` is panel-controlled for CCM balancers.** The provider rejects a user-supplied `description` at plan time for CCM (node pool) balancers, on both create and update; the panel sets it to `"CCM: <name>"` and that value reads back into state. Frontend (VM-backed) LBs accept user-supplied descriptions normally.
- **`date_created` is preserved across updates.** The panel's configure endpoint resets `dateCreated` to the current time, which would fail Terraform's "computed output must be consistent" check. The provider re-injects the prior `date_created` into state on update so plans stay stable.
- **Legacy LBs may report empty `source`.** Load balancers created before source tracking landed will read `source = ""`. The provider treats empty source as `FRONTEND` for compatibility on `delete` and surfaces a clear error if you try to `update` such an LB — destroy and recreate to migrate it onto the new schema.
- **Hidden nginx VMs.** Each LB creates two nginx VMs in `network_id`. They are managed by the platform and do not appear in `prodata_vms`, but they do consume VM quota — plan capacity accordingly. They are cleaned up on `terraform destroy`.
- **No TLS termination.** This LB is L4 only. There is no HTTPS / SSL termination, no per-listener protocol override, no session stickiness, no health-check tuning, no tags, and no equivalent of `force_destroy`. These are not on the v0 roadmap.
