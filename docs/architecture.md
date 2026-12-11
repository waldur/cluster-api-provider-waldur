# Architecture

This document describes how the Waldur Cluster API (CAPI) infrastructure provider works:
the parts involved, the resources it reconciles, what it orders in Waldur, and how a new VM
gets the credentials it needs to join a cluster. For installation and configuration, see
[rancher-turtles.md](rancher-turtles.md).

- [Overview](#overview)
- [Resources](#resources)
- [Controller startup](#controller-startup)
- [WaldurCluster: tenants](#waldurcluster-tenants)
- [WaldurMachine: VMs](#waldurmachine-vms)
- [Node bootstrap paths](#node-bootstrap-paths)
- [Base cloud-init template](#base-cloud-init-template)
- [Deletion](#deletion)
- [Network requirements](#network-requirements)
- [Security properties](#security-properties)
- [Current limitations](#current-limitations)

## Overview

The provider is an infrastructure provider in CAPI terms: it turns CAPI `Cluster` and
`Machine` objects into infrastructure. It does not talk to OpenStack directly. Every
resource is a **Waldur marketplace order**, and Waldur provisions it in OpenStack. One
OpenStack tenant is ordered for each datacenter of a cluster, and one VM for each machine.

The diagrams use one colour per system: blue for this provider, teal for CAPI and
Kubernetes, orange for Waldur, yellow for Vault, red for OpenStack and green for Rancher.
Decisions are violet; in flowcharts green ends are success, amber ones a wait or requeue
and red ones a failure or deletion.

The controller runs in the management cluster, usually a Rancher cluster with
[Rancher Turtles](https://turtles.docs.rancher.com/) installed. It is installed as a Turtles
`CAPIProvider`.

```mermaid
flowchart LR
    subgraph mgmt["Management cluster"]
        capi["CAPI core controllers"]:::k8s
        boot["Bootstrap provider<br/>(RKE2, optional)"]:::k8s
        ctrl["Waldur provider<br/>controller"]:::prov
        crs[("Cluster, Machine,<br/>WaldurCluster,<br/>WaldurMachine")]:::k8s
        rancher["Rancher server"]:::rancher
    end
    waldur["Waldur API<br/>(marketplace)"]:::waldur
    vault[("Vault<br/>(optional)")]:::vault
    subgraph os["OpenStack (via Waldur)"]
        tenant["Tenant<br/>network, subnet,<br/>security groups"]:::os
        vm1["VM"]:::os
        vm2["VM"]:::os
    end

    capi --> crs
    boot --> crs
    ctrl -- "watch / update" --> crs
    ctrl -- "orders: tenant, VM" --> waldur
    ctrl -- "AppRole SecretIDs,<br/>RKE2 join token" --> vault
    waldur -- "provisions" --> tenant
    tenant --- vm1
    tenant --- vm2
    vm1 -- "fetch token at boot" --> vault
    vm1 -- "register / join" --> rancher

    classDef prov fill:#1d4ed838,stroke:#1d4ed8,stroke-width:1.5px
    classDef k8s fill:#0e749038,stroke:#0e7490,stroke-width:1.5px
    classDef waldur fill:#c2410c38,stroke:#c2410c,stroke-width:1.5px
    classDef vault fill:#facc154d,stroke:#facc15,stroke-width:1.5px
    classDef os fill:#be123c33,stroke:#be123c,stroke-width:1.5px
    classDef rancher fill:#04785738,stroke:#047857,stroke-width:1.5px
    style mgmt fill:transparent,stroke:#0e7490,stroke-width:2px,stroke-dasharray:6 4
    style os fill:transparent,stroke:#be123c,stroke-width:2px,stroke-dasharray:6 4
    linkStyle default stroke-width:2px
```

Nodes can join a cluster in two ways, selected per cluster by the `vault-config-<cluster>`
Secret (see [Node bootstrap paths](#node-bootstrap-paths)):

- **Rancher agent:** a Rancher custom cluster. Rancher drives RKE2 on the node through
  `rancher-system-agent`, and no bootstrap provider is involved. The node needs only a
  registration token, which it reads from Vault.
- **RKE2 bootstrap:** the CAPI RKE2 bootstrap provider generates each node's cloud-init.
  The provider moves the RKE2 join token out of it into Vault, or passes it through as is
  when Vault isn't configured.

## Resources

```mermaid
flowchart TB
    cluster["Cluster<br/>(cluster.x-k8s.io)"]:::k8s
    wc["WaldurCluster"]:::prov
    md["MachineDeployment /<br/>control plane"]:::k8s
    machine["Machine<br/>(cluster.x-k8s.io)"]:::k8s
    wm["WaldurMachine"]:::prov
    wmt["WaldurMachineTemplate"]:::prov
    vc[/"Secret vault-config-&lt;cluster&gt;<br/>(provider namespace)"/]:::cfg
    bs[/"Bootstrap data Secret<br/>(RKE2 path only)"/]:::cfg

    cluster -- "infrastructureRef" --> wc
    md -- "creates" --> machine
    md -- "infrastructure template" --> wmt
    wmt -. "cloned into" .-> wm
    machine -- "infrastructureRef" --> wm
    machine -. "bootstrap.dataSecretName" .-> bs
    wm -. "read by name of the cluster" .-> vc

    classDef prov fill:#1d4ed838,stroke:#1d4ed8,stroke-width:1.5px
    classDef k8s fill:#0e749038,stroke:#0e7490,stroke-width:1.5px
    classDef cfg fill:#a21caf33,stroke:#a21caf,stroke-width:1.5px
    linkStyle default stroke-width:2px
```

All infrastructure kinds are in the `infrastructure.cluster.waldur.com/v1beta2` API group.

### WaldurCluster

| Field | Used for |
|---|---|
| `spec.datacenters[]` | One OpenStack tenant each |
| `spec.datacenters[].offeringSlug` | The Waldur OpenStack offering the tenant is ordered from. It also keys `status.tenants`, so it must be unique within a cluster |
| `spec.datacenters[].name` | Part of the Waldur project name |
| `spec.datacenters[].openstackInfrastructure.customerName` | The Waldur organization that owns the project |
| `spec.datacenters[].nodeGroups[]` | Only to size the tenant quota (see below). Machines are created by CAPI, not from this list |
| `spec.controlPlaneEndpoint` | Set by the controller if empty (see below) |
| `status.tenants` | Per offering slug: tenant UUID and state, Waldur project slug, the last order |

`spec.kubernetesVersion`, `spec.topology` and `spec.securityRules` are part of the API but
not read by the controller yet.

### WaldurMachine

| Field | Used for |
|---|---|
| `spec.offeringSlug` | Which of the cluster's tenants the VM goes into |
| `spec.nodeType` | `controlplane`, `worker` or `storage`. Sets the Rancher roles on the Rancher-agent path, and marks the VM whose IP becomes the control plane endpoint |
| `spec.flavor`, `spec.image` | Names resolved through the tenant's offering |
| `spec.systemDiskSize`, `spec.dataDiskSize` | Volume sizes in GB |
| `spec.providerID` | Set by the controller to `waldur://<vm-uuid>` once the VM is running |
| `status.order`, `status.state`, `status.vmUuid` | The Waldur order and the VM it produced |

`spec.vsanDiskSize` is accepted but not attached to the VM yet.

## Controller startup

```mermaid
flowchart TD
    start([Start]):::ok --> api["Read WALDUR_API_URL / WALDUR_API_TOKEN<br/>(from waldur-api-secret)"]:::waldur
    api --> ping["Log the Waldur version and API user"]:::waldur
    ping --> tmpl{"BASE_TEMPLATE_CONFIGMAP<br/>set?"}:::dec
    tmpl -- yes --> load["Load cloud-init.yaml,<br/>validate it"]:::cfg
    load -- "writes a provider-owned path" --> fail([Exit with error]):::fail
    load -- "reboot in runcmd/bootcmd" --> warn["Log a warning"]:::wait
    load --> vault
    warn --> vault
    tmpl -- no --> vault{"VAULT_ADDR<br/>set?"}:::dec
    vault -- no --> novault["Vault disabled:<br/>bootstrap data passed through"]:::step
    vault -- yes --> auth{"VAULT_K8S_ROLE<br/>set?"}:::dec
    auth -- yes --> k8s["Kubernetes auth<br/>(service account JWT)"]:::vault
    auth -- no --> approle["AppRole auth<br/>(waldur-vault-approle Secret)"]:::vault
    novault --> ver
    k8s --> ver
    approle --> ver["Detect served CAPI API version<br/>(or CAPI_API_VERSION)"]:::k8s
    ver --> run([Start WaldurCluster and<br/>WaldurMachine controllers]):::ok

    classDef waldur fill:#c2410c38,stroke:#c2410c,stroke-width:1.5px
    classDef vault fill:#facc154d,stroke:#facc15,stroke-width:1.5px
    classDef k8s fill:#0e749038,stroke:#0e7490,stroke-width:1.5px
    classDef cfg fill:#a21caf33,stroke:#a21caf,stroke-width:1.5px
    classDef dec fill:#6d28d933,stroke:#6d28d9,stroke-width:1.5px
    classDef step fill:#47556933,stroke:#475569,stroke-width:1.5px
    classDef ok fill:#15803d38,stroke:#15803d,stroke-width:1.5px
    classDef wait fill:#b4530938,stroke:#b45309,stroke-width:1.5px
    classDef fail fill:#b91c1c38,stroke:#b91c1c,stroke-width:1.5px
    linkStyle default stroke-width:2px
```

The settings come from `waldur-api-secret` and the optional `waldur-controller-config`
ConfigMap, both mounted as environment variables. Both are read at startup only: restart
the controller after changing them. The Vault client keeps its token in memory and logs in
again when Vault answers 401 or 403.

## WaldurCluster: tenants

```mermaid
flowchart TD
    r([Reconcile]):::prov --> del{"Being<br/>deleted?"}:::dec
    del -- yes --> rd([reconcileDelete]):::fail
    del -- no --> fin{"Finalizer<br/>present?"}:::dec
    fin -- no --> addfin([Add finalizer]):::wait
    fin -- yes --> owner{"Owned by a<br/>CAPI Cluster?"}:::dec
    owner -- no --> wait([Wait]):::wait
    owner -- yes --> loop["For each datacenter"]:::step
    loop --> known{"Tenant in<br/>status?"}:::dec
    known -- yes --> refresh["Refresh order and tenant state"]:::waldur
    known -- no --> create["Find organization by name<br/>→ get or create project &lt;org-slug&gt;_&lt;dc-name&gt;<br/>→ order tenant with quota"]:::waldur
    refresh --> status
    create --> status["Patch status.tenants,<br/>set Ready condition"]:::prov
    status --> cpe["Set controlPlaneEndpoint<br/>if still empty"]:::prov
    cpe --> pending{"Any tenant<br/>pending?"}:::dec
    pending -- yes --> r15([Requeue in 15 s]):::wait
    pending -- no --> r5([Requeue in 5 min]):::ok

    classDef prov fill:#1d4ed838,stroke:#1d4ed8,stroke-width:1.5px
    classDef waldur fill:#c2410c38,stroke:#c2410c,stroke-width:1.5px
    classDef dec fill:#6d28d933,stroke:#6d28d9,stroke-width:1.5px
    classDef step fill:#47556933,stroke:#475569,stroke-width:1.5px
    classDef ok fill:#15803d38,stroke:#15803d,stroke-width:1.5px
    classDef wait fill:#b4530938,stroke:#b45309,stroke-width:1.5px
    classDef fail fill:#b91c1c38,stroke:#b91c1c,stroke-width:1.5px
    linkStyle default stroke-width:2px
```

**Tenant order.** The tenant is named `<offering-slug>-<project-name>` and gets the subnet
`192.168.42.0/24` and the offering's first active plan. Its quota covers what the platform
adds to every cluster plus the node groups:

| | Cores | RAM | Storage |
|---|---|---|---|
| 3 platform controller nodes | 3 × 4 | 3 × 8 GB | 3 × 20 GB |
| 1 load balancer node | 2 | 4 GB | 20 GB |
| Each node in `nodeGroups` | the flavor's cores | the flavor's RAM | 20 GB + `dataDiskSize` + `vsanDiskSize` |

**Control plane endpoint.** CAPI requires `spec.controlPlaneEndpoint` on the infrastructure
cluster. When it is empty, the controller takes the first `controlplane` WaldurMachine that
is `OK`, looks up its VM in Waldur and sets the endpoint to `<first internal IP>:6443`. A
change to a WaldurMachine requeues its WaldurCluster for this reason.

**Ready.** The WaldurCluster is ready when every tenant is `OK`. An erred tenant sets the
condition to failed.

## WaldurMachine: VMs

```mermaid
flowchart TD
    r([Reconcile]):::prov --> del{"Being<br/>deleted?"}:::dec
    del -- yes --> rd([reconcileDelete]):::fail
    del -- no --> owners["Wait for: finalizer, owner Machine,<br/>cluster label, Cluster infrastructureRef"]:::k8s
    owners --> placed{"Order<br/>placed?"}:::dec
    placed -- yes --> refresh["Refresh order, resource<br/>and VM state"]:::waldur
    placed -- no --> tgate{"Tenant for offeringSlug<br/>OK, with UUID and project?"}:::dec
    tgate -- no --> r15t([Requeue in 15 s]):::wait
    tgate -- yes --> ud["Build user data<br/>(see bootstrap paths)"]:::vault
    ud -- "RKE2 bootstrap data<br/>not ready yet" --> r10([Requeue in 10 s]):::wait
    ud --> payload["Resolve project, VM offering,<br/>flavor, image, 'default' security group,<br/>tenant subnets, volume type"]:::waldur
    payload --> order["Submit VM order"]:::waldur
    order -- "failed, certainly not created" --> revoke["Destroy the minted SecretID"]:::fail
    order -- ok --> saved["Save order in status,<br/>state Creating"]:::prov
    refresh --> ok{"VM OK and<br/>providerID unset?"}:::dec
    saved --> ok
    ok -- yes --> pid["Set providerID waldur://&lt;vm-uuid&gt;"]:::prov
    ok -- no --> cond
    pid --> cond["Set Ready condition, patch status"]:::prov
    cond --> done([Requeue: 5 min when OK, else 15 s]):::ok

    classDef prov fill:#1d4ed838,stroke:#1d4ed8,stroke-width:1.5px
    classDef k8s fill:#0e749038,stroke:#0e7490,stroke-width:1.5px
    classDef waldur fill:#c2410c38,stroke:#c2410c,stroke-width:1.5px
    classDef vault fill:#facc154d,stroke:#facc15,stroke-width:1.5px
    classDef dec fill:#6d28d933,stroke:#6d28d9,stroke-width:1.5px
    classDef ok fill:#15803d38,stroke:#15803d,stroke-width:1.5px
    classDef wait fill:#b4530938,stroke:#b45309,stroke-width:1.5px
    classDef fail fill:#b91c1c38,stroke:#b91c1c,stroke-width:1.5px
    linkStyle default stroke-width:2px
```

The tenant is checked **before** any Vault call, so a machine waiting for its tenant does
not mint a new SecretID on every retry. The VM is named after the WaldurMachine and gets
one port on each of the tenant's subnets.

## Node bootstrap paths

```mermaid
flowchart TD
    s([createVM]):::prov --> v{"Vault configured<br/>in the controller?"}:::dec
    v -- no --> plain["<b>Plain</b><br/>Bootstrap data passed verbatim.<br/>The RKE2 join token is stored in<br/>the VM's user_data in Waldur"]:::wait
    v -- yes --> sec["Read Secret vault-config-&lt;cluster&gt;<br/>in the provider namespace"]:::cfg
    sec --> rf{"Has rancher_url?"}:::dec
    rf -- yes --> ra["<b>Rancher agent</b><br/>No bootstrap provider needed"]:::rancher
    rf -- no --> rke["<b>RKE2 bootstrap via Vault</b><br/>Waits for the bootstrap data Secret"]:::k8s

    classDef prov fill:#1d4ed838,stroke:#1d4ed8,stroke-width:1.5px
    classDef k8s fill:#0e749038,stroke:#0e7490,stroke-width:1.5px
    classDef rancher fill:#04785738,stroke:#047857,stroke-width:1.5px
    classDef cfg fill:#a21caf33,stroke:#a21caf,stroke-width:1.5px
    classDef dec fill:#6d28d933,stroke:#6d28d9,stroke-width:1.5px
    classDef wait fill:#b4530938,stroke:#b45309,stroke-width:1.5px
    linkStyle default stroke-width:2px
```

`vault-config-<cluster>` keys:

| Key | Rancher agent | RKE2 via Vault |
|---|---|---|
| `vault_addr` | Vault URL the **node** uses | same |
| `role_name` | Node AppRole the controller mints SecretIDs on | same |
| `role_id` | That role's RoleID, written to the node | same |
| `rancher_url` | Rancher server URL; its presence selects this path | — |
| `rancher_vault_secret_path` | KV path holding `clusterToken` | — |
| `vault_secret_path` | — | KV path the controller writes the join token to |

On both Vault paths the controller mints a **single-use SecretID** for each VM, and the
node's cloud-init gets the RoleID and that SecretID as files.

### Rancher agent

The registration token is written to Vault by whoever creates the Rancher cluster, for
example Crossplane or an operator, as `clusterToken` at `rancher_vault_secret_path`. The
controller only reads the address and path from the Secret: it never sees the token.

```mermaid
%%{init: {"themeCSS": ".actor-line { stroke: #64748b !important; stroke-width: 2px !important; stroke-dasharray: none !important; }"}}%%
sequenceDiagram
    autonumber
    box rgba(29,78,216,0.22) Management cluster
        participant C as Controller
    end
    box rgba(250,204,21,0.30) Vault
        participant V as Vault
    end
    box rgba(194,65,12,0.22) Waldur
        participant W as Waldur
    end
    box rgba(190,18,60,0.20) OpenStack tenant
        participant N as New VM (cloud-init)
    end
    box rgba(4,120,87,0.22) Rancher
        participant R as Rancher
    end

    C->>V: mint SecretID on role_name
    V-->>C: SecretID
    C->>W: VM order, user_data:<br/>RoleID, SecretID, scripts
    W->>N: boot VM
    Note over N: write_files:<br/>Vault credentials,<br/>fetch, install scripts
    N->>V: AppRole login (RoleID, SecretID)
    V-->>N: short-lived token
    N->>V: read the KV path
    V-->>N: clusterToken
    Note over N: write agent config,<br/>delete Vault<br/>credentials
    Note over N: base template<br/>runcmd steps
    N->>R: GET /system-agent-install.sh
    N->>R: register with token and roles<br/>(--etcd --controlplane or --worker)
    Note over N: agent installed<br/>and started,<br/>config deleted
    R-->>N: node plan:<br/>install RKE2, join
```

The scripts print why they stopped (`HTTP 403 … Forbidden`, `cannot reach Vault`,
`invalid role or secret ID`), so the VM's console log tells a network block apart from bad
credentials.

### RKE2 bootstrap via Vault

```mermaid
%%{init: {"themeCSS": ".actor-line { stroke: #64748b !important; stroke-width: 2px !important; stroke-dasharray: none !important; }"}}%%
sequenceDiagram
    autonumber
    box rgba(14,116,144,0.22) Management cluster
        participant B as RKE2 bootstrap provider
        participant C as Controller
    end
    box rgba(250,204,21,0.30) Vault
        participant V as Vault
    end
    box rgba(194,65,12,0.22) Waldur
        participant W as Waldur
    end
    box rgba(190,18,60,0.20) OpenStack tenant
        participant N as New VM (cloud-init)
    end

    B->>C: bootstrap data Secret<br/>(cloud-init with join token)
    Note over C: strip the token<br/>from the RKE2 config
    C->>V: token already stored?
    alt first node of the cluster
        C->>V: write token
    end
    C->>V: mint SecretID on role_name
    C->>W: VM order, user_data:<br/>sanitised cloud-init,<br/>RoleID, SecretID
    W->>N: boot VM
    N->>V: AppRole login,<br/>read token
    Note over N: append token<br/>to the RKE2 config,<br/>delete Vault<br/>credentials
    Note over N: base template and<br/>bootstrap runcmd,<br/>RKE2 starts<br/>and joins
```

## Base cloud-init template

On both Vault paths, an optional base template (`BASE_TEMPLATE_CONFIGMAP`) is merged into
every node's cloud-init for OS preparation: users, packages, mounts, sysctl and so on.
The merge keeps every key of the template, and the provider's steps go around it:

```mermaid
flowchart LR
    subgraph wf["write_files"]
        direction TB
        w1["provider: Vault credentials,<br/>fetch / install scripts"]:::prov --> w2["template entries"]:::cfg --> w3["bootstrap entries<br/>(RKE2 path)"]:::k8s
    end
    subgraph rc["runcmd"]
        direction TB
        r1["provider: Vault fetch"]:::prov --> r2["template steps"]:::cfg --> r3["bootstrap steps (RKE2 path)<br/>or rancher-system-agent install<br/>(Rancher-agent path)"]:::k8s
    end
    other["Every other key of the template<br/>kept as written"]:::cfg

    classDef prov fill:#1d4ed838,stroke:#1d4ed8,stroke-width:1.5px
    classDef k8s fill:#0e749038,stroke:#0e7490,stroke-width:1.5px
    classDef cfg fill:#a21caf33,stroke:#a21caf,stroke-width:1.5px
    style wf fill:transparent,stroke:#1d4ed8,stroke-width:2px,stroke-dasharray:6 4
    style rc fill:transparent,stroke:#1d4ed8,stroke-width:2px,stroke-dasharray:6 4
    linkStyle default stroke-width:2px
```

Lists set by both the template and the bootstrap data are joined. Any other key set by both
is an error, as is a template that writes one of the provider's own files: the controller
refuses to start with such a template.

## Deletion

Both kinds use finalizers, so Waldur resources are released before the objects disappear.

```mermaid
%%{init: {"themeCSS": ".actor-line { stroke: #64748b !important; stroke-width: 2px !important; stroke-dasharray: none !important; }"}}%%
sequenceDiagram
    autonumber
    box rgba(14,116,144,0.22) Management cluster
        participant K as Kubernetes
        participant C as Controller
    end
    box rgba(194,65,12,0.22) Waldur
        participant W as Waldur
    end

    Note over K,W: WaldurMachine deleted
    C->>W: stop the VM if it is running
    C->>W: termination order
    loop every 15 s
        C->>W: order state?
    end
    C->>K: remove WaldurMachine finalizer

    Note over K,W: WaldurCluster deleted (after its machines)
    C->>W: termination order per tenant
    loop every 15 s, until all done
        C->>W: order state?
    end
    C->>W: delete each tenant's project
    C->>K: remove WaldurCluster finalizer
```

A WaldurMachine whose order was never placed, and a tenant that was never provisioned,
have nothing to clean up and are released at once.

## Network requirements

```mermaid
flowchart LR
    ctrl["Controller<br/>(management cluster)"]:::prov
    waldur["Waldur API"]:::waldur
    vault["Vault"]:::vault
    rancher["Rancher server"]:::rancher
    vm["Node VMs<br/>(tenant egress IP)"]:::os
    cp["Control plane VMs"]:::os

    ctrl -- "HTTPS" --> waldur
    ctrl -- "HTTPS" --> vault
    vm -- "HTTPS 443" --> vault
    vm -- "HTTPS 443<br/>(Rancher-agent path)" --> rancher
    vm -- "9345, 6443<br/>(tenant network)" --> cp

    classDef prov fill:#1d4ed838,stroke:#1d4ed8,stroke-width:1.5px
    classDef waldur fill:#c2410c38,stroke:#c2410c,stroke-width:1.5px
    classDef vault fill:#facc154d,stroke:#facc15,stroke-width:1.5px
    classDef os fill:#be123c33,stroke:#be123c,stroke-width:1.5px
    classDef rancher fill:#04785738,stroke:#047857,stroke-width:1.5px
    linkStyle default stroke-width:2px
```

- Every connection is outbound from the nodes; nothing connects into a VM from outside
  the tenant.
- The nodes reach Vault and Rancher from the **tenant's public egress address**, not from
  the management cluster's. An allowlist in front of Vault or Rancher (for example an
  ingress IP allowlist) must include it, or the node's Vault login fails with HTTP 403.
- `vault_addr` in `vault-config-<cluster>` is the address the nodes use, so it can differ
  from the controller's `VAULT_ADDR`.

## Security properties

- **No join token in Waldur.** On the Vault paths, the VM's `user_data`, which Waldur
  stores and shows to project members, holds only the RoleID and a SecretID, never a token.
- **Single use and short lived.** Each VM gets its own SecretID. The node's policy should
  allow only reading its cluster's KV path, and the node role should limit the SecretID and
  token to the uses the node needs (one login, one read).
- **Revoked when unused.** If the VM order fails and certainly created nothing, the
  controller destroys the SecretID at once. Otherwise it expires with its TTL.
- **Removed from disk.** The node deletes `/etc/vault/role-id` and `/etc/vault/secret-id`
  after the fetch, and `/etc/rancher-agent/config.yaml` after a successful agent install.
- **Least privilege for the controller.** Its AppRole needs only to mint and destroy
  SecretIDs on the node roles and, on the RKE2 path, to write join tokens. It never reads
  the Rancher registration token.

## Current limitations

- The tenant subnet is fixed at `192.168.42.0/24`.
- The tenant is ordered with the offering's first active plan.
- VMs join only the tenant's `default` security group; `spec.securityRules` is not applied.
- `spec.topology`, `spec.kubernetesVersion` and `WaldurMachine.spec.vsanDiskSize` are not
  used yet.
- One tenant per offering per cluster: `status.tenants` is keyed by offering slug.
- The base template and the controller settings are read at startup only.
