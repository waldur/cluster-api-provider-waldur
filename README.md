# cluster-api-provider-waldur

CAPI infrastructure Waldur Provider

## Description
A [Cluster API](https://cluster-api.sigs.k8s.io/) infrastructure provider for [Waldur](https://waldur.com/), enabling declarative provisioning of Kubernetes clusters on Waldur-managed OpenStack infrastructure. The provider implements the CAPI v1beta2 contract and integrates with [Rancher Turtles](https://turtles.docs.rancher.com/) for multi-cluster lifecycle management. Optionally integrates with HashiCorp Vault to securely deliver RKE2 join tokens to nodes at boot without exposing credentials in Waldur's user-data store. A machine can also take its cloud-init from a template in a ConfigMap, rendered with per-VM values such as its Vault SecretID (see [User data template](docs/architecture.md#user-data-template)).

See [docs/architecture.md](docs/architecture.md) for how the provider works: the resources it reconciles, what it orders in Waldur, and how nodes get their join credentials.

## Compatibility

The provider works with CAPI core v1.10 to v1.15, which covers Rancher 2.13 to 2.15 (Turtles v0.25 to v0.27). It follows both the v1beta1 and the v1beta2 contract, and detects at startup which `cluster.x-k8s.io` API version to read. See the [compatibility matrix and constraints](docs/rancher-turtles.md#compatibility-matrix).

## Getting Started

### Prerequisites
- go version v1.26.1+
- docker version 17.03+.
- kubectl version v1.11.3+.
- Access to a Kubernetes v1.11.3+ cluster.

### To Deploy on the cluster
**Build and push your image to the location specified by `IMG`:**

```sh
make docker-build docker-push IMG=<some-registry>/cluster-api-provider-waldur:tag
```

**NOTE:** This image ought to be published in the personal registry you specified.
And it is required to have access to pull the image from the working environment.
Make sure you have the proper permission to the registry if the above commands don’t work.

**Install the CRDs into the cluster:**

```sh
make install
```

**Deploy the Manager to the cluster with the image specified by `IMG`:**

```sh
make deploy IMG=<some-registry>/cluster-api-provider-waldur:tag
```

> **NOTE**: If you encounter RBAC errors, you may need to grant yourself cluster-admin
privileges or be logged in as admin.

**Create instances of your solution**
You can apply the samples (examples) from the config/sample:

```sh
kubectl apply -k config/samples/
```

>**NOTE**: Ensure that the samples has default values to test it out.

### To Uninstall
**Delete the instances (CRs) from the cluster:**

```sh
kubectl delete -k config/samples/
```

**Delete the APIs(CRDs) from the cluster:**

```sh
make uninstall
```

**UnDeploy the controller from the cluster:**

```sh
make undeploy
```

## Testing locally

- **`make test`** runs the unit tests and the envtest controller specs. There is no CAPI core and no Waldur.
- **`make test-e2e`** deploys the manager to a Kind cluster and checks that it starts and serves metrics.
- **`hack/local-capi-test.sh`** tests the provider against a real CAPI core version. It creates a Kind cluster, installs CAPI core with `clusterctl`, runs the manager from source, and creates a `Cluster` and `Machine` by hand with a dummy bootstrap Secret. No RKE2, Rancher or Vault is needed. It talks to a real Waldur and creates a real project, tenant and VM there, then deletes them.

```sh
export WALDUR_API_URL=https://waldur.example.com WALDUR_API_TOKEN=...   # bare host, no /api
export OFFERING_SLUG=... CUSTOMER_NAME=... FLAVOR=... IMAGE=...
CAPI_VERSION=v1.10.6 hack/local-capi-test.sh all   # v1beta1 contract
CAPI_VERSION=v1.12.5 hack/local-capi-test.sh all   # v1beta2 contract
```

`MODE=rancher` tests the rancher-system-agent path instead. A Vault dev container stands in for the Vault that Crossplane prepares (a fake registration token and the two AppRoles), the `vault-config` Secret gets a `rancher_url`, and a `MachineDeployment` points its bootstrap at a Secret that does not exist. The `check` step then confirms that the provider chose the Rancher path, ordered the VM without waiting for a bootstrap Secret, minted one SecretID per VM, and kept the registration token out of `user_data`. The VM can't reach this Vault or a Rancher, so registration at boot is not tested.

```sh
MODE=rancher CAPI_VERSION=v1.10.6 hack/local-capi-test.sh all
MODE=rancher VAULT_MOUNT=secrets hack/local-capi-test.sh all   # token on a secrets/ mount, as the Crossplane compositions use
```

Each step (`up`, `run`, `apply`, `wait`, `check`, `status`, `logs`, `delete`, `down`) also runs on its own, and `hack/local-capi-test.sh` with no arguments prints the full usage. The script needs `kind`, `kubectl`, `curl` and Docker, plus `jq` in rancher mode; Go is optional, as the manager runs in a `golang` container when Go is missing.

## Project Distribution

Following the options to release and provide this solution to the users.

### By providing a bundle with all YAML files

1. Build the installer for the image built and published in the registry:

```sh
make build-installer IMG=<some-registry>/cluster-api-provider-waldur:tag
```

**NOTE:** The makefile target mentioned above generates an 'install.yaml'
file in the dist directory. This file contains all the resources built
with Kustomize, which are necessary to install this project without its
dependencies.

2. Using the installer

Users can just run 'kubectl apply -f <URL for YAML BUNDLE>' to install
the project, i.e.:

```sh
kubectl apply -f https://raw.githubusercontent.com/<org>/cluster-api-provider-waldur/<tag or branch>/dist/install.yaml
```

### By providing a Helm Chart

1. Build the chart using the optional helm plugin

```sh
kubebuilder edit --plugins=helm/v2-alpha
```

2. See that a chart was generated under 'dist/chart', and users
can obtain this solution from there.

**NOTE:** If you change the project, you need to update the Helm Chart
using the same command above to sync the latest changes. Furthermore,
if you create webhooks, you need to use the above command with
the '--force' flag and manually ensure that any custom configuration
previously added to 'dist/chart/values.yaml' or 'dist/chart/manager/manager.yaml'
is manually re-applied afterwards.

## Contributing
// TODO(user): Add detailed information on how you would like others to contribute to this project

**NOTE:** Run `make help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## License

Copyright 2026 OpenNode OÜ.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

