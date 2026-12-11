# Packaging and deploying to Rancher Turtles

This document describes how to package the Waldur CAPI infrastructure provider and register it with [Rancher Turtles](https://turtles.docs.rancher.com/).
For how the provider works internally, see [architecture.md](architecture.md).

---

## How provisioned clusters connect to Rancher

CAPI provisions entirely new RKE2 clusters in OpenStack — independent of the Rancher management cluster. Once the VMs are running and RKE2 is healthy, Rancher Turtles discovers the new cluster and connects it to Rancher automatically:

1. Turtles controller (running in the Rancher cluster) reads the new cluster's kubeconfig from the CAPI-generated Secret.
2. Turtles installs the **Rancher cluster agent** (`cattle-cluster-agent`) into the new cluster.
3. The `cattle-cluster-agent` connects **outbound** to the Rancher server on port 443.
4. Rancher manages the cluster through that persistent outbound connection.

The new VMs only need outbound access to the Rancher server on port 443 — no inbound connections from Rancher to the VMs are required.

Worker nodes join the RKE2 control plane on **port 9345** (the RKE2 supervisor port) using the cluster's internal network — they do not need access to the Kubernetes API server port (6443).

---

## Provider namespace

Turtles installs the provider Deployment in the **same namespace as the `CAPIProvider` CR**. If the CR is created in `cattle-turtles-system`, the controller pod runs there — not in `cluster-api-provider-waldur-system` as defined in the base manifests. Create the Secret and ConfigMap in whichever namespace the `CAPIProvider` CR is in.

---

## Compatibility matrix

Rancher pins the Turtles version, and Turtles pins the CAPI core version. The CAPI core
version decides which contract the provider must follow and which `cluster.x-k8s.io`
API versions the API server serves.

| Rancher | Turtles | CAPI core | Contract core expects | Cluster/Machine API served | Provider |
|---|---|---|---|---|---|
| 2.13 | v0.25.x | v1.10 | v1beta1 | v1beta1 | ✅ reads v1beta1 |
| — | — | v1.11 | v1beta2 (v1beta1 accepted) | v1beta1 + v1beta2 | ✅ reads v1beta2 |
| 2.14 | v0.26.x | v1.12 | v1beta2 (v1beta1 accepted) | v1beta1 + v1beta2 | ✅ reads v1beta2 |
| 2.15 | v0.27.x | v1.13 | v1beta2 (v1beta1 accepted) | v1beta1 + v1beta2 | ✅ reads v1beta2 |
| not known yet | not known yet | v1.14–v1.15 | v1beta2 (v1beta1 accepted) | v1beta1 + v1beta2 | ✅ reads v1beta2 |
| not known yet | not known yet | v1.16+ | v1beta2 only | v1beta2 only | ⚠️ reads v1beta2, needs a `contract: v1beta2` release series in `metadata.yaml` |

- **"—":** no known Rancher or Turtles release ships that CAPI version. A plain `clusterctl` install can still run it.
- The provider's own API is `infrastructure.cluster.waldur.com/v1beta2` on every row.
  `WaldurCluster`, `WaldurMachine` and `WaldurMachineTemplate` are served only in that version.
- Check a row on a real cluster with `hack/local-capi-test.sh` (see the README).

To find the versions on a management cluster:

```sh
helm list -A | grep -i turtles
kubectl get capiproviders -A
kubectl get crd clusters.cluster.x-k8s.io -o jsonpath='{.spec.versions[*].name}'
```

### Known compatibility constraints and workarounds

**1. Turtles pre-flight rejects `contract: v1beta2`**

Turtles ≤ v0.25.x refuses to install providers that declare `contract: v1beta2` in
`metadata.yaml`. The packaging therefore declares `contract: v1beta1`, and Turtles reports
`CAPIProvider.status.contract: v1beta1` because it copies that value.

The provider implements the readiness part of both contracts, so this value is accurate
for CAPI core up to v1.15. CAPI v1.16 drops the v1beta1 contract; before supporting it, add a
release series with `contract: v1beta2`, so clusterctl and Turtles pick the right release.

**2. Readiness: `status.ready` and `status.initialization.provisioned`**

CAPI core up to v1.10 decides that infrastructure is ready from `status.ready` only. From
v1.11 it reads `status.initialization.provisioned`. `WaldurCluster` and `WaldurMachine` set
both fields, always to the same value.

Without `status.ready`, CAPI v1.10 never marks the Cluster or Machine as infrastructure-ready.
The RKE2 bootstrap provider then never writes the bootstrap Secret, so no VMs are ordered.
The Rancher-agent path does not wait for that Secret, so nodes can still join through Rancher
while the CAPI objects stay in `Provisioning`.

**3. Reading `Cluster` and `Machine`: the API version is detected at startup**

CAPI core v1.10 serves only `cluster.x-k8s.io/v1beta1`. v1.11 to v1.15 serve both versions,
and v1.16 serves only `v1beta2`. At startup the manager asks the API server which versions
it serves for `clusters` and `machines`. It uses `v1beta2` when served, otherwise `v1beta1`,
and logs `Detected CAPI API version`. `internal/controller/capi.go` hides the difference
between the two versions from the reconcilers.

- Set `CAPI_API_VERSION=v1beta1` or `v1beta2` on the manager to skip detection.
- The version is detected once. After a CAPI upgrade that stops serving the version in use,
  restart the manager.
- The CAPI Go module's `util.GetOwnerCluster`, `util.GetOwnerMachine` and
  `util.GetClusterFromMetadata` always read `v1beta2`, and fail on CAPI v1.10 with
  `no matches for kind "Cluster" in version "cluster.x-k8s.io/v1beta2"`. The provider does
  not use them: it inspects owner references directly and reads through `capi.go`.

When reconciling a `v1beta1` Cluster, the CAPI core controller looks for the label
`cluster.x-k8s.io/v1beta1` on the infrastructure provider CRD to resolve the correct API
version. The provider CRDs declare **both** labels:

```yaml
labels:
  cluster.x-k8s.io/v1beta1: v1beta2   # lets CAPI core match this CRD under the v1beta1 contract
  cluster.x-k8s.io/v1beta2: v1beta2   # the same under the v1beta2 contract
```

Without the `v1beta1` label the CAPI cluster controller errors with:
> `cannot find any versions matching contract "cluster.x-k8s.io/v1beta1" … as contract version label(s) are either missing or empty`

Both labels are set through the `+kubebuilder:metadata:labels` markers. No manual action needed.

**4. CAPI core manager lacks RBAC access to provider resources**

The CAPI core controller (`capi-manager` service account) needs cluster-wide list/watch access to `WaldurCluster` and `WaldurMachine` to set OwnerRefs. CAPI uses an aggregated ClusterRole (`capi-aggregated-manager-role`) that picks up rules from any ClusterRole labelled `cluster.x-k8s.io/aggregate-to-manager: "true"`.

The provider's manager ClusterRole carries this label (added via a kustomize patch in `config/rbac/manager_role_aggregation_patch.yaml`). Without it the CAPI cluster controller errors with:
> `waldurclusters.infrastructure.cluster.waldur.com is forbidden: User "system:serviceaccount:cattle-capi-system:capi-manager" cannot list resource "waldurclusters"`

---

## Configuration resources

The controller reads all site-specific configuration from two Kubernetes resources that must exist in the provider namespace before the controller pod starts.

### `waldur-api-secret` (Secret) — required

| Key | Description |
|---|---|
| `URL` | Waldur host, without `/api` (e.g. `https://waldur.example.com`). The client's request paths already start with `/api/`, so `.../api/` makes every call 404 on `/api/api/...` |
| `TOKEN` | Waldur API token for the service account used to place VM orders |

### `waldur-controller-config` (ConfigMap) — optional keys

| Key | Required | Description |
|---|---|---|
| `VAULT_ADDR` | No | URL of the Vault server. When absent, Vault integration is disabled and bootstrap cloud-init is passed through verbatim. |
| `VAULT_APPROLE_SECRET` | No | Name of the Kubernetes Secret (in the provider namespace) holding `role_id` and `secret_id` for AppRole auth. Defaults to `waldur-vault-approle`. Used when `VAULT_K8S_ROLE` is not set. |
| `VAULT_K8S_ROLE` | No | Opt-in: Vault Kubernetes auth role name. Requires Vault to reach the Rancher cluster's Kubernetes API server on port 6443. Mutually exclusive with AppRole auth. |
| `BASE_TEMPLATE_CONFIGMAP` | No | Name of a ConfigMap (in the same namespace) containing a `cloud-init.yaml` key: a `#cloud-config` document merged into every node's user-data on the Vault paths. Every key is kept as written (users, packages, `disk_setup`, mounts, ...); the provider adds its own `write_files` entries before the template's, its Vault fetch before the template's `runcmd` steps and, on the Rancher-agent path, the `rancher-system-agent` install after them. On the RKE2 path, lists set by both the template and the bootstrap data are joined and any other key set by both is an error. The template may not write the provider's files (`/etc/vault/role-id`, `/etc/vault/secret-id`, `/etc/rancher-agent/config.yaml`, the scripts under `/var/opt/scripts/`): the controller refuses to start. A `reboot` in `runcmd` or `bootcmd` is logged as a warning at startup, as it cuts off the steps after it; use `power_state` instead. The ConfigMap is read at startup only: restart the controller after changing it. |

---

## Vault integration

The controller supports HashiCorp Vault for securely delivering RKE2 join tokens to nodes at boot. Two authentication methods are supported depending on network topology.

### AppRole auth (default — recommended)

AppRole auth does not require Vault to reach the Rancher cluster's Kubernetes API server. It works across network boundaries and is the default when `VAULT_K8S_ROLE` is not set.

**Step 1 — Create the controller policy:**

```bash
vault policy write waldur-capi-controller - <<EOF
path "secret/data/rke2/*" {
  capabilities = ["create", "update", "read"]
}
path "auth/approle/role/+/secret-id" {
  capabilities = ["update"]
}
path "auth/approle/role/+/secret-id/destroy" {
  capabilities = ["update"]
}
EOF
```

This policy grants the controller exactly what it needs: read/write RKE2 join tokens in KV, and generate/revoke per-VM `secret_id`s for the node provisioning AppRoles.

**Step 2 — Create the controller AppRole:**

```bash
vault write auth/approle/role/waldur-controller \
  token_policies="waldur-capi-controller" \
  token_ttl=1h \
  token_max_ttl=4h
```

**Step 3 — Retrieve the credentials:**

```bash
vault read auth/approle/role/waldur-controller/role-id
vault write -f auth/approle/role/waldur-controller/secret-id
```

Use the returned `role_id` and `secret_id` when creating the `waldur-vault-approle` Secret in the installation steps below.

### Kubernetes auth (opt-in — same-network only)

Vault's Kubernetes auth method validates the controller pod's service account JWT by calling the Rancher cluster's `TokenReview` API (port 6443). This requires Vault to reach the Rancher cluster's Kubernetes API server.

> **Note:** Rancher AIO and many production Rancher setups expose the API server only on localhost — port 6443 is not reachable from outside the VM. In these cases, use AppRole auth instead.

Enable Kubernetes auth by setting `VAULT_K8S_ROLE` in the ConfigMap (see installation steps below). `VAULT_K8S_ROLE` and `VAULT_APPROLE_SECRET` are mutually exclusive — the controller exits with an error if both are set. See `docs/vault-integration.md` for the full Vault setup for Kubernetes auth.

---

## Publishing a release

### What gets published

| Artifact | Source |
|---|---|
| `dist/install.yaml` | Generated by CI via `make build-installer IMG=...` |
| `metadata.yaml` | Committed to repo root, uploaded by CI |
| Container image | Built and pushed by CI to `ghcr.io/waldur/cluster-api-provider-waldur` |

### `metadata.yaml`

Already committed to the repo root. Add a `releaseSeries` entry **before** tagging the first release of a new minor version: clusterctl and Turtles reject a release whose major.minor is not listed.

```yaml
apiVersion: clusterctl.cluster.x-k8s.io/v1alpha3
releaseSeries:
  - major: 0
    minor: 1
    contract: v1beta1
  - major: 0
    minor: 2
    contract: v1beta1
```

> **Note:** The provider declares both `cluster.x-k8s.io/v1beta1: v1beta2` and `cluster.x-k8s.io/v1beta2: v1beta2` labels on its CRDs. The v1beta1 label is required for CAPI core to match the infrastructure CRD when reconciling v1beta1 Cluster objects; without it the CAPI cluster controller cannot set the OwnerRef. The `contract: v1beta1` in `metadata.yaml` is a separate Turtles pre-flight workaround. Both labels are needed regardless of CAPI core version — even Turtles v0.26.x (CAPI v1.12.x) serves only `cluster.x-k8s.io/v1beta1` at runtime.

### Creating a release

Tag a commit on `main` in GitLab — CI handles everything automatically:

```bash
git fetch origin
git tag -a v0.2.1 -m v0.2.1 origin/main
git push origin v0.2.1
```

The tag pipeline in `.gitlab-ci.yml` will:
1. `build-and-push`: build and push the image to `ghcr.io/waldur/cluster-api-provider-waldur:v0.2.1`
2. `github-release`: run `make build-installer` to generate `dist/install.yaml` with that image tag
3. `github-release`: create the GitHub release with `dist/install.yaml` and `metadata.yaml` as assets

The GitHub mirror copies branches, not tags, so the release job creates the tag on GitHub at the tagged commit. That commit must be on `main`. A tag pipeline runs the `.gitlab-ci.yml` of the tagged commit: if a release job fails because of the CI file itself, fix it on `main` and push a new tag rather than retrying.

---

## Installation guide

Create all resources **before** applying the `CAPIProvider` CR so the pod starts cleanly. Replace `<namespace>` with the namespace where the `CAPIProvider` CR will be created (e.g. `cattle-turtles-system`).

The `waldur-api-secret` is mandatory. Although its Deployment references are marked optional
so Kubernetes can create the pod, the controller exits immediately when `WALDUR_API_URL` or
`WALDUR_API_TOKEN` is missing.

### Step 1 — Create the API credentials Secret

```bash
kubectl create secret generic waldur-api-secret \
  --namespace <namespace> \
  --from-literal=URL=https://waldur.example.com \
  --from-literal=TOKEN=<waldur-api-token>
```

### Step 2 — Create the Vault AppRole Secret (if using Vault)

Skip this step if Vault integration is not needed.

```bash
kubectl create secret generic waldur-vault-approle \
  --namespace <namespace> \
  --from-literal=role_id=<role-id> \
  --from-literal=secret_id=<secret-id>
```

See the [Vault integration](#vault-integration) section above for how to obtain the `role-id` and `secret-id`.

### Step 3 — Create the controller ConfigMap

Without Vault:
```bash
kubectl create configmap waldur-controller-config \
  --namespace <namespace>
```

With Vault (AppRole auth — default):
```bash
kubectl create configmap waldur-controller-config \
  --namespace <namespace> \
  --from-literal=VAULT_ADDR=https://vault.example.com
# Controller reads role_id/secret_id from the "waldur-vault-approle" Secret by default.
# Override the Secret name with VAULT_APPROLE_SECRET if needed.
```

With Vault (Kubernetes auth — opt-in, requires port 6443 reachable from Vault):
```bash
kubectl create configmap waldur-controller-config \
  --namespace <namespace> \
  --from-literal=VAULT_ADDR=https://vault.example.com \
  --from-literal=VAULT_K8S_ROLE=waldur-capi-controller
```

With Vault and a custom cloud-init base template:
```bash
kubectl create configmap waldur-controller-config \
  --namespace <namespace> \
  --from-literal=VAULT_ADDR=https://vault.example.com \
  --from-literal=BASE_TEMPLATE_CONFIGMAP=cloud-init-base
```

To update values after the provider is already running:
```bash
kubectl patch configmap waldur-controller-config \
  --namespace <namespace> \
  --patch '{"data": {"VAULT_ADDR": "https://new-vault.example.com"}}'
# Then restart the controller to pick up the change:
kubectl rollout restart deployment/cluster-api-provider-waldur-controller-manager \
  --namespace <namespace>
```

### Step 4 — Install the provider via Turtles

Apply a `CAPIProvider` CR with `spec.fetchConfig.url` pointing to the provider manifest in the
latest GitHub release. `spec.version` selects the exact release to install:

```bash
kubectl apply -f - <<EOF
apiVersion: turtles-capi.cattle.io/v1alpha1
kind: CAPIProvider
metadata:
  name: waldur
  namespace: cattle-turtles-system
spec:
  name: waldur
  type: infrastructure
  version: v0.2.1
  fetchConfig:
    url: "https://github.com/waldur/cluster-api-provider-waldur/releases/latest/install.yaml"
EOF
```

Turtles uses the URL to identify the GitHub repository and the provider manifest asset name,
then fetches the release selected by `CAPIProvider.spec.version`. To upgrade, update only
`CAPIProvider.spec.version`.

Do not put this URL in `ClusterctlConfig`. Turtles v0.25.x parses `latest` from a
`ClusterctlConfig` provider URL as the provider version and rejects it with
`IncorrectVersionFormat`. The same URL is valid specifically under
`CAPIProvider.spec.fetchConfig.url`.

The controller pod reads the Secret and ConfigMap at startup.

### Step 5 — Image pull secrets (private registry only)

Skip this step if using the public `ghcr.io/waldur/cluster-api-provider-waldur` image.

Create the pull secret before the provider is installed:

```bash
kubectl create secret docker-registry registry-credentials \
  --namespace <namespace> \
  --docker-server=<registry> \
  --docker-username=<user> \
  --docker-password=<token>
```

Then reference it in `config/manager/manager.yaml` before building the release manifest:

```yaml
imagePullSecrets:
  - name: registry-credentials
```
