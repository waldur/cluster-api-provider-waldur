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

Nodes can join a cluster in two ways, selected per cluster by the `vault-config-<namespace>.<cluster>`
Secret (see [Node bootstrap paths](#node-bootstrap-paths)), unless the machine brings its
own cloud-init (see [User data template](#user-data-template)):

- **Rancher agent:** a Rancher custom cluster. Rancher drives RKE2 on the node through
  `rancher-system-agent`, and no bootstrap provider is involved. The node needs only a
  registration token, which it reads from Vault.
- **RKE2 bootstrap:** the CAPI RKE2 bootstrap provider generates each node's cloud-init.
  The provider moves the RKE2 join token out of it into Vault, or passes it through as is
  when Vault isn't configured.

A machine with `spec.userDataTemplateRef` instead gets its cloud-init from a template in a
ConfigMap, prepared by another tool; the provider fills in only per-VM values such as the
Vault SecretID.

## Resources

```mermaid
flowchart TB
    cluster["Cluster<br/>(cluster.x-k8s.io)"]:::k8s
    wc["WaldurCluster"]:::prov
    md["MachineDeployment /<br/>control plane"]:::k8s
    machine["Machine<br/>(cluster.x-k8s.io)"]:::k8s
    wm["WaldurMachine"]:::prov
    wmt["WaldurMachineTemplate"]:::prov
    vc[/"Secret vault-config-&lt;namespace&gt;.&lt;cluster&gt;<br/>(provider namespace)"/]:::cfg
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
| `spec.datacenters[].nodeGroups[]` | Only to size the tenant limits (see below). Machines are created by CAPI, not from this list |
| `spec.controlPlaneEndpoint` | Set by the controller if empty (see below) |
| `status.tenants` | Per offering slug: tenant UUID and state, Waldur project slug, the last order, the current and desired limits, and the machines the limits cover |
| owner `Cluster` | Its name finds the cluster's WaldurMachines (their `cluster.x-k8s.io/cluster-name` label), so the WaldurCluster may be named differently |

`spec.kubernetesVersion`, `spec.topology` and `spec.securityRules` are part of the API but
not read by the controller yet.

### WaldurMachine

| Field | Used for |
|---|---|
| `spec.offeringSlug` | Which of the cluster's tenants the VM goes into |
| `spec.nodeType` | `controlplane`, `worker` or `storage`. Sets the Rancher roles on the Rancher-agent path, and marks the VM whose IP becomes the control plane endpoint |
| `spec.flavor`, `spec.image` | Names resolved through the tenant's offering |
| `spec.systemDiskSize`, `spec.dataDiskSize` | Volume sizes in GB |
| `spec.userDataTemplateRef` | Optional ConfigMap entry the VM's cloud-init is rendered from; see [User data template](#user-data-template) |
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
    refresh --> limits["Size each OK tenant:<br/>update its limits if needed,<br/>record the machines they cover"]:::waldur
    create --> status
    limits --> status["Patch status.tenants,<br/>set Ready and TenantLimitsReady"]:::prov
    status --> cpe["Set controlPlaneEndpoint<br/>if still empty"]:::prov
    cpe --> pending{"Any tenant pending<br/>or limits update<br/>in progress?"}:::dec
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
`192.168.42.0/24` and the offering's first active plan. Its limits cover what the platform
adds to every cluster plus the node groups:

| | Cores | RAM | Storage |
|---|---|---|---|
| 3 platform controller nodes | 3 × 4 | 3 × 8 GB | 3 × 20 GB |
| 1 load balancer node | 2 | 4 GB | 20 GB |
| Each node in `nodeGroups` | the flavor's cores | the flavor's RAM | 20 GB + `dataDiskSize` + `vsanDiskSize` |

**Tenant limits.** The limits follow the cluster after the tenant is created. On each
reconcile, for each tenant that is `OK`, the controller computes what the tenant needs: the
platform reservation above, plus the node groups in the spec or the WaldurMachines going
into that tenant, whichever is larger in each of cores, RAM and storage. A machine counts
with its flavor, its system disk (`systemDiskSize`, default 10 GB) and its `dataDiskSize`,
and keeps counting while it is being deleted, until its VM's termination order is done.

- When the tenant's `cores`, `ram` or `storage` limit differs, the controller asks Waldur
  for the new limits (`update_limits`), which places an `Update` order on the tenant. The
  tenant's other limits, such as per-volume-type ones, are sent back unchanged.
- Adding a machine therefore grows the tenant before its VM is ordered. Removing machines
  shrinks it only once their VMs are gone, so the limits never drop below what exists.
- The controller owns the tenant's `cores`, `ram` and `storage` limits: if someone raises
  them in Waldur by hand, they are shrunk back to what the cluster needs once that has
  been stable for 10 minutes.
- A shrink waits until what the tenant needs has not changed for 10 minutes and every
  machine has its VM ordered. Waldur puts a tenant in `Updating` as soon as an `Update`
  order exists, and keeps it there until the order is approved and done; no VM is ordered
  into it meanwhile, so an early shrink waiting for approval would hold back the next
  machine. A grow is requested at once.
- A WaldurMachine's VM is ordered only once the machine is listed in
  `status.tenants[].limitsCover`: the machines the current limits fit. Until then the
  machine waits with "the limits of the tenant ... do not cover this machine yet".
- A machine whose flavor cannot be resolved (a typo, or a flavor not offered) is left out
  while it has no VM: it is not sized for and not listed in `limitsCover`, and the other
  machines go ahead. Once a machine has a VM, its flavor must be known, or the tenant
  could be shrunk below it: the limits of that tenant are then left as they are.
- An update that fails, or is rejected or canceled, is not requested again with the same
  limits until 30 minutes after the controller first saw it fail
  (`status.tenants[].limitsUpdateFailedAt`). A change in what the cluster needs is
  requested at once.
- The `TenantLimitsReady` condition is `True` when every tenant has its limits, and
  `False` with reason `Updating`, `UpdateFailed`, `LimitsUnknown` (the flavor of a node
  group or of a machine with a VM could not be resolved, say), `FlavorUnknown` (machines
  left out as above, named in the message) or `WaitingForTenants` otherwise.

The `Update` order goes through Waldur's usual approval. While it is pending, no new VM is
ordered into the tenant, including machines that would fit; a shrink that is waiting for
approval when the cluster grows again holds the new machines back until it is decided.
Waldur offers no way to withdraw an OpenStack tenant's order.

### Scaling up and down

The two controllers meet in `status.tenants[].limitsCover`: the cluster controller sizes
the tenant and lists the machines its limits fit, and the machine controller orders a VM
only for a machine on that list. Every WaldurMachine event reconciles its WaldurCluster, so
a new machine is sized for at once.

```mermaid
%%{init: {"themeCSS": ".actor-line { stroke: #64748b !important; stroke-width: 2px !important; stroke-dasharray: none !important; } .loopLine { stroke: #334155 !important; stroke-width: 2px !important; stroke-dasharray: 6 3 !important; } .labelBox { stroke: #334155 !important; stroke-width: 2px !important; }"}}%%
sequenceDiagram
    autonumber
    box rgba(14,116,144,0.22) Management cluster
        participant K as Kubernetes (CAPI)
        participant M as Machine controller
        participant C as Cluster controller
    end
    box rgba(194,65,12,0.22) Waldur
        participant W as Waldur
    end

    Note over K,W: Scale up: a MachineDeployment's replicas go from n to n+1
    K->>K: create Machine and WaldurMachine
    M->>K: is the machine in limitsCover?
    Note right of M: no: wait,<br/>check again<br/>every 15 s
    K-->>C: WaldurMachine event
    C->>C: desired = reservation + max(node groups, machines)
    alt current limits already cover desired
        C->>K: add the machine to limitsCover
    else they do not
        C->>W: update_limits (Update order on the tenant)
        Note over W: tenant Updating,<br/>the order goes<br/>through approval
        loop every 15 s
            C->>W: order state, tenant limits?
        end
        C->>K: limits cover desired: add the machine to limitsCover
    end
    M->>K: is the machine in limitsCover?
    Note right of M: yes
    M->>W: VM creation order
```

```mermaid
%%{init: {"themeCSS": ".actor-line { stroke: #64748b !important; stroke-width: 2px !important; stroke-dasharray: none !important; } .loopLine { stroke: #334155 !important; stroke-width: 2px !important; stroke-dasharray: 6 3 !important; } .labelBox { stroke: #334155 !important; stroke-width: 2px !important; }"}}%%
sequenceDiagram
    autonumber
    box rgba(14,116,144,0.22) Management cluster
        participant K as Kubernetes (CAPI)
        participant M as Machine controller
        participant C as Cluster controller
    end
    box rgba(194,65,12,0.22) Waldur
        participant W as Waldur
    end

    Note over K,W: Scale down: a MachineDeployment's replicas go from n+1 to n
    K->>K: delete Machine and WaldurMachine
    M->>W: stop the VM if it is running, then termination order
    Note over C: the machine<br/>still counts:<br/>its VM holds quota
    loop every 15 s
        M->>W: order state?
    end
    M->>K: termination done: remove the WaldurMachine finalizer
    K-->>C: WaldurMachine event
    C->>C: desired drops below the current limits
    Note over C: shrink deferred until<br/>desired has not changed<br/>for 10 minutes and every<br/>machine has its VM ordered<br/>(TenantLimitsReady says so)
    C->>W: update_limits with the lower limits (Update order)
    loop every 15 s
        C->>W: order state, tenant limits?
    end
    Note over C: TenantLimitsReady: Applied
```

The node is not drained before its VM is stopped: CAPI drains only through a
`<cluster>-kubeconfig` Secret, which the provider does not create yet.

**Control plane endpoint.** CAPI requires `spec.controlPlaneEndpoint` on the infrastructure
cluster. When it is empty, the controller takes the first `controlplane` WaldurMachine that
is `OK`, looks up its VM in Waldur and sets the endpoint to `<first internal IP>:6443`. A
change to a WaldurMachine requeues its WaldurCluster for this reason.

**Ready.** The WaldurCluster is ready when every tenant is `OK`. A tenant that is `ERRED`,
or whose creation order erred, was canceled or was rejected, sets the condition to
`ProvisioningFailed`, naming the tenant and the order. Such a tenant no longer counts as
pending, so the cluster is reconciled every 5 minutes instead of every 15 seconds. A
WaldurMachine whose creation order failed the same way reports `ProvisioningFailed` with
the order on its own `Ready` condition. Neither is ordered again automatically: to retry a
machine, delete it and let CAPI create another. A tenant that is `OK` counts as provisioned
whatever its order says. An erred creation order can be retried by a Waldur admin, so it
is read again every minute: once retried, the machine or tenant is provisioning again.
Rejected and canceled orders are final, and are looked at every 5 minutes.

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
    s([createVM]):::prov --> t{"spec.userDataTemplateRef<br/>set?"}:::dec
    t -- yes --> tp["<b>User data template</b><br/>Rendered from a ConfigMap entry.<br/>Needs Vault, no bootstrap data"]:::cfg
    t -- no --> v{"Vault configured<br/>in the controller?"}:::dec
    v -- no --> plain["<b>Plain</b><br/>Bootstrap data passed verbatim.<br/>The RKE2 join token is stored in<br/>the VM's user_data in Waldur"]:::wait
    v -- yes --> sec["Read Secret vault-config-&lt;namespace&gt;.&lt;cluster&gt;<br/>in the provider namespace"]:::cfg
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

**Naming.** The Secret lives in the provider's namespace and is named after the CAPI
cluster's namespace and name: `vault-config-<namespace>.<cluster>`, e.g.
`vault-config-team-a.prod` for cluster `prod` in namespace `team-a`. A cluster's name is
unique only within its namespace, so a Secret keyed by the name alone would hand a cluster's
node AppRole to a cluster of the same name in another namespace. The dot keeps the key
unambiguous, since a namespace name cannot contain one.

A machine whose cluster has no such Secret is refused before any SecretID is minted: its
`VaultConfigReady` condition is false with reason `NotFound`, naming the Secret it needs,
and so is `Ready`, with reason `VaultConfigNotFound` and the same message.
It is `True` with reason `Found`, naming the Secret, once that exists; the machine is
looked at again every 15 seconds.

`vault-config-<namespace>.<cluster>` keys:

| Key | Rancher agent | RKE2 via Vault |
|---|---|---|
| `vault_addr` | Vault URL the **node** uses | same |
| `role_name` | Node AppRole the controller mints SecretIDs on | same |
| `role_id` | That role's RoleID, written to the node | same |
| `rancher_url` | Rancher server URL; its presence selects this path | — |
| `rancher_vault_secret_path` | KV path holding `clusterToken` | — |
| `vault_secret_path` | — | KV path the controller writes the join token to |

On both Vault paths the controller mints a **single-use SecretID** for each VM, and the
node's cloud-init gets the RoleID and that SecretID as files. The template path reads
`role_name` and `role_id` from the same Secret and ignores the other keys.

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

## User data template

A WaldurMachine (usually through its `WaldurMachineTemplate`) can point to a cloud-init
template in a ConfigMap in its own namespace:

```yaml
apiVersion: infrastructure.cluster.waldur.com/v1beta2
kind: WaldurMachineTemplate
metadata:
  name: my-cluster-controlplane
spec:
  template:
    spec:
      nodeType: controlplane
      # offeringSlug, flavor, image, …
      userDataTemplateRef:
        name: my-cluster-user-data   # ConfigMap
        key: server                  # entry in its data
```

When the field is set, it **takes priority over every other path**: the Rancher fields in
`vault-config-<namespace>.<cluster>`, the base template and the bootstrap data are not used, and the
machine does not wait for a bootstrap data Secret. Machines without it keep using the paths
above, so both can be mixed in one cluster. The ConfigMap is read each time a VM is
ordered, so an edited template applies to the next VM without a restart.

The entry is a Go [`text/template`](https://pkg.go.dev/text/template) with the delimiters
`<%` and `%>`. Everything outside them reaches the VM byte for byte: the provider does not
parse or merge the YAML. A template rendered beforehand by Jinja2 (Ansible) or Helm keeps
`<% %>` untouched, and a literal `{{ … }}` or shell `[[ … ]]` in the cloud-init is left
alone. The template can read:

| Value | Content |
|---|---|
| `.VaultRoleID` | `role_id` from `vault-config-<namespace>.<cluster>` |
| `.VaultSecretID` | The single-use SecretID minted for this VM. **Required** |
| `.MachineName` | The WaldurMachine's name, which is also the VM's name |
| `.ClusterName` | The CAPI cluster's name |
| `.Namespace` | The WaldurMachine's namespace |
| `.NodeType` | `controlplane`, `worker` or `storage` |

```yaml
write_files:
- path: /etc/vault/role-id
  content: <% .VaultRoleID %>
- path: /etc/vault/secret-id
  content: <% .VaultSecretID %>
runcmd:
- /var/opt/scripts/rke-install.sh --<% if eq .NodeType "controlplane" %>etcd --controlplane<% else %>worker<% end %>
```

Only Go's built-in template functions are available, so a template cannot run commands or
read files, and a reference to an unknown value is an error. Loops and sub-templates
(`range`, `template`, `block`, `define`) are refused: they can do unbounded work without
writing anything, which the size limit cannot stop. Values, `if`/`else`, `with` and
comparisons cover what cloud-init needs, and keep the work in proportion to the template's
length.

```mermaid
flowchart TD
    s([createVM]):::prov --> vc{"Vault configured?"}:::dec
    vc -- no --> f1([VaultNotConfigured]):::fail
    vc -- yes --> cfg{"vault-config-&lt;namespace&gt;.&lt;cluster&gt;<br/>has role_name?"}:::dec
    cfg -- no --> f0([VaultConfigIncomplete]):::fail
    cfg -- yes --> cm{"ConfigMap entry<br/>exists?"}:::dec
    cm -- no --> f2([TemplateNotFound]):::fail
    cm -- yes --> chk{"Render with a placeholder SecretID:<br/>parses, uses .VaultSecretID,<br/>fits 64 KB base64,<br/>no empty role_id in use?"}:::dec
    chk -- no --> f3([TemplateInvalid /<br/>UserDataTooLarge /<br/>VaultConfigIncomplete]):::fail
    chk -- yes --> mint["Mint a single-use SecretID"]:::vault
    mint --> render["Render with the SecretID"]:::prov
    render --> order(["Order the VM<br/>(as on the other paths)"]):::ok

    classDef prov fill:#1d4ed838,stroke:#1d4ed8,stroke-width:1.5px
    classDef vault fill:#facc154d,stroke:#facc15,stroke-width:1.5px
    classDef dec fill:#6d28d933,stroke:#6d28d9,stroke-width:1.5px
    classDef ok fill:#15803d38,stroke:#15803d,stroke-width:1.5px
    classDef fail fill:#b91c1c38,stroke:#b91c1c,stroke-width:1.5px
    linkStyle default stroke-width:2px
```

Every check runs **before** the SecretID is minted, so a template that cannot be used
leaves no SecretID behind, however often the machine is retried. The placeholder has the
length of a real SecretID, so the size check is exact. Rendering stops as soon as the
output passes the limit, so a loop in a template (`range` over a number) cannot make the
controller run out of memory. `role_id` may be missing from `vault-config-<namespace>.<cluster>` only
if the template does not use `.VaultRoleID`, for example because it has the RoleID baked in. The outcome is the condition
`UserDataTemplateReady` on the WaldurMachine: true with reason `Rendered`, or false with
one of the reasons above and a message naming the ConfigMap or Secret and the problem.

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
    C->>W: stop the VM if it is OK and ACTIVE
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
have nothing to clean up and are released at once. So is one whose resource Waldur
already reports as `Terminated`, as a rejected or canceled creation order leaves it: Waldur
terminates only `OK` or `ERRED` resources, and would refuse a termination order forever.

Waldur terminates a VM only in state `OK` or `ERRED`, and stops one only in state `OK`
with runtime state `ACTIVE`. So the controller:

- stops a VM that is `OK` and `ACTIVE`, and waits while the stop runs (the VM is
  `UPDATE_SCHEDULED`, then `UPDATING`, until it is `SHUTOFF`);
- terminates at once a VM that is `ERRED`, such as one whose creation failed, or `OK` in
  any other runtime state;
- waits, without stopping, while the VM is in any other state;
- terminates the VM as it is when Waldur refuses to stop it.

A termination order that errs, is canceled or is rejected is not repeated at once, for a
VM or a tenant: the next one is submitted 1 minute after the failure is first seen, then
5 minutes after the second failure and 30 minutes after each later one. The failures are
counted in `terminationFailures` and timed by `terminationFailedAt` (on the WaldurMachine's
status, or on the tenant in `status.tenants`), and a `Deleting` condition with reason
`TerminationFailed` names the order, its state and when the next one goes out.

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
- `vault_addr` in `vault-config-<namespace>.<cluster>` is the address the nodes use, so it can differ
  from the controller's `VAULT_ADDR`.

## Security properties

- **No join token in Waldur.** On the Vault paths, the VM's `user_data`, which Waldur
  stores and shows to project members, holds only the RoleID and a SecretID, never a token.
- **Single use and short lived.** Each VM gets its own SecretID. The node's policy should
  allow only reading its cluster's KV path, and the node role should limit the SecretID and
  token to the uses the node needs (one login, one read).
- **Revoked when unused.** If the VM order fails and certainly created nothing, the
  controller destroys the SecretID at once. Otherwise it expires with its TTL.
- **No user data in the logs.** The controller never logs a VM's `user_data`, which holds
  the SecretID.
- **Template path: the template's job.** On the user data template path the provider
  only fills in the RoleID and SecretID. Removing them from disk after use, and the
  node's Vault login itself, are up to the template; the next point describes the
  provider's own scripts on the other paths.
- **Removed from disk.** The node deletes `/etc/vault/role-id` and `/etc/vault/secret-id`
  after the fetch, and `/etc/rancher-agent/config.yaml` after a successful agent install.
- **Clusters are told apart by namespace.** A machine gets a SecretID only on the node role
  in the Secret named after its own cluster's namespace and name. A cluster created in another
  namespace under the same name has no Secret until an operator writes one in the provider's
  namespace, which tenants of the management cluster cannot.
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
- Tenant limits are sent as `cores`, `ram` and `storage`. On an offering in Waldur's dynamic
  storage mode, storage is derived from per-volume-type limits instead, which the
  controller does not set.
- The base template and the controller settings are read at startup only. A user data
  template is read for each VM.
- A user data template must come from a ConfigMap; Secrets and `binaryData` are not read.
