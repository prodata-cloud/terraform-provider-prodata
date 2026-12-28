---
page_title: "Provider: ProData"
description: |-
  The ProData provider enables Terraform to manage ProData Cloud resources.
---

# ProData Provider

The ProData provider enables Terraform to manage [ProData Cloud](https://pro-data.tech) infrastructure.

## Example Usage

### Using Environment Variables (Recommended)

```bash
export PRODATA_API_BASE_URL="https://my.pro-data.tech"
export PRODATA_API_KEY_ID="your-api-key-id"
export PRODATA_API_SECRET_KEY="your-api-secret-key"
export PRODATA_REGION="UZ-5"
export PRODATA_PROJECT_TAG="your-project-tag"
```

```terraform
terraform {
  required_providers {
    prodata = {
      source  = "prodata-cloud/prodata"
      version = "~> 0.21"
    }
  }
}

provider "prodata" {}
```

### Using Provider Configuration

```terraform
terraform {
  required_providers {
    prodata = {
      source  = "prodata-cloud/prodata"
      version = "~> 0.21"
    }
  }
}

provider "prodata" {
  api_base_url   = "https://my.pro-data.tech"
  api_key_id     = "your-api-key-id"
  api_secret_key = "your-api-secret-key"
  region         = "UZ-5"
  project_tag    = "your-project-tag"
}
```

-> **Note:** Configuration values take precedence over environment variables.

## Authentication

Obtain API credentials from the ProData Cloud console:

1. Log in to your ProData Cloud console
2. Navigate to **Account** > **Access Keys**
3. Click **Generate Key**
4. Save the Access Key (the provider's `api_key_id`) and the Secret Key (shown only once)

~> **Note:** A key generated with an `S3` permission is also an S3 key, acting as the user it belongs to. See [Accessing the bucket](resources/s3_bucket.md#accessing-the-bucket) for which key sees which buckets.

## Sensitive data and Terraform state

Several attributes are marked `Sensitive`, which redacts them from `terraform plan`/`apply`
console output — but **`Sensitive` does not encrypt Terraform state**. These values are
written to the state file (and any plan file) in plaintext:

- `api_secret_key` (provider configuration)
- `prodata_vm`: `password`
- `prodata_kubernetes_cluster` (resource and data source): the entire `kube_config` block
  (client certificate, client key, bearer `token`, `raw_config`) and, when the platform
  generated the nodes' SSH key pair, `private_key_encoded` — unless you opt out, see
  [Keeping Kubernetes credentials out of state](#keeping-kubernetes-credentials-out-of-state)

Treat the state file as a secret. Use a remote backend with **encryption at rest and access
controls** (for example an encrypted object-storage backend), restrict who can read it, and
avoid committing `terraform.tfstate` to source control. Of the attributes the API never reads
back (`prodata_vm` `password`, `ssh_public_key` and `user_data`), only `user_data` is truly
write-only — it is never stored in state (Terraform 1.11 or later); `password` and
`ssh_public_key` are kept in state in plain text, as you configured them. A change of either of the
two is made on the existing VM, see
[Changing the password or SSH key](resources/vm.md#changing-the-password-or-ssh-key).

### Keeping Kubernetes credentials out of state

A cluster's `kube_config` is a cluster-admin credential, and Kubernetes cannot revoke a client
certificate, so it is worth keeping out of the state altogether:

- Set `exclude_credentials_from_state = true` on `prodata_kubernetes_cluster` (on the resource
  and on every data source that reads the cluster). `kube_config` and `private_key_encoded` are
  then always null and never stored.
- Read the kubeconfig with the
  [`prodata_kubernetes_kubeconfig`](ephemeral-resources/kubernetes_kubeconfig.md) ephemeral
  resource, which holds it in memory for the run only and never writes it to the state or to a
  saved plan. It needs Terraform 1.10 or later.
- Set `public_key` when you create the cluster. Without it the platform generates the nodes' SSH
  key pair and the private key could be returned only as `private_key_encoded`, which the opt-out
  keeps out of state — so you would never receive it. The key cannot be changed on an existing
  cluster (a `public_key` added to one that was created without it is accepted but never sent to the
  platform).

State versions written before you opt out still contain the credentials. See
[Credentials in Terraform state](resources/kubernetes_cluster.md#credentials-in-terraform-state).

## Schema

### Optional

- `api_base_url` (String) ProData API base URL (e.g., `https://my.pro-data.tech`). Can also be set via `PRODATA_API_BASE_URL` environment variable. **Required for provider to function.**
- `api_key_id` (String) API Key ID for authentication. Can also be set via `PRODATA_API_KEY_ID` environment variable. **Required for provider to function.**
- `api_secret_key` (String, Sensitive) API Secret Key for authentication. Can also be set via `PRODATA_API_SECRET_KEY` environment variable. **Required for provider to function.**
- `region` (String) Default region ID (e.g., `UZ-5`, `UZ-3`, `KZ-1`). Can also be set via `PRODATA_REGION` environment variable.
- `project_tag` (String) Default project tag. Can also be set via `PRODATA_PROJECT_TAG` environment variable. The tag is shown on the project's settings page in the ProData Console; if you need to construct it manually, the format is `lowercase(name).replace(' ', '-') + '-' + id` — for example, a project named "My Project" with numeric id `42` has tag `my-project-42`.

## Selecting a project

Set `project_tag` in the provider configuration, or set `PRODATA_PROJECT_TAG`, to choose the default project for resources and data sources. A resource's own `project_tag` overrides that default. Copy the tag from the project's information page in the console.

```terraform
provider "prodata" {
  project_tag = "production-42"
  # Set the API credentials, base URL, and region as shown above.
}
```

Use the same project for related resources. A reference such as `cluster_id = prodata_kubernetes_cluster.main.id` establishes a Terraform dependency; it does not set the node pool's `project_tag`. A node pool, or a load balancer backed by a node pool, must use the project of its parent cluster. The provider verifies that the cluster is listed in the selected project before creating either resource and stops if it cannot confirm that scope.

Kubernetes cluster creation also requires a panel API that honors `X-Project-Tag` on create. Older servers can create a cluster in the API key owner's current project despite the configured tag; the panel's project-selection fix must be deployed to correct that behavior.

Changing `project_tag` on an existing resource requires replacement. Neither a provider upgrade nor a panel upgrade moves existing resources between projects.

## Regional API URLs

| Region     | Base URL                     |
| ---------- | ---------------------------- |
| Uzbekistan | `https://my.pro-data.tech`   |
| Kazakhstan | `https://kz-1.pro-data.tech` |

## Performance tuning

The provider already retries HTTP 429 (rate-limited) responses with backoff. On very large
applies you can additionally cap the outbound request rate to pre-empt rate limiting by
setting the `PRODATA_MAX_RPS` environment variable to the maximum requests per second
(e.g. `export PRODATA_MAX_RPS=5`). Unset or `0` (the default) disables client-side pacing.

## Support

- **Help Desk**: [helpdesk.pro-data.tech](https://helpdesk.pro-data.tech)
- **Telegram**: [@PRO_DATA_Support_Bot](https://t.me/PRO_DATA_Support_Bot)
