#!/usr/bin/env bash
# Exercise the provider end to end against one CAPI core version, without RKE2 or a
# real Rancher: a Kind management cluster, CAPI core installed by clusterctl, this
# provider's CRDs, the manager running from source, and hand-written CAPI objects.
# CAPI core then drives the provider exactly as in production, so this checks the
# contract for that CAPI version.
#
#   CAPI_VERSION=v1.10.6 hack/local-capi-test.sh all    # v1beta1 contract (Rancher 2.13)
#   CAPI_VERSION=v1.12.5 hack/local-capi-test.sh all    # v1beta2 contract (Rancher 2.14)
#   MODE=rancher CAPI_VERSION=v1.10.6 hack/local-capi-test.sh all
#
# Modes:
#   plain    (default) no Vault. A bare Machine with a dummy bootstrap Secret, whose
#            cloud-init goes to Waldur as-is.
#   rancher  the rancher-system-agent path. A Vault dev container stands in for the Vault
#            that Crossplane prepares: a fake registration token, a cluster AppRole that can
#            only read it, and an AppRole for the controller. The vault-config Secret has a
#            rancher_url, and a MachineDeployment points its bootstrap at a Secret that does
#            not exist, so a VM is only ordered if the provider skips the bootstrap wait.
#            The VM itself cannot reach this Vault or any Rancher: boot-time registration is
#            not tested here.
#
# Steps, each also runnable on its own:
#   up      Kind cluster, CAPI core (clusterctl), provider CRDs and RBAC aggregation;
#           in rancher mode also the Vault dev container and both Secrets
#   run     start the manager in the background (go run, or a golang container if Go is missing)
#   apply   create the test objects
#   wait    poll until the tenant and VM are provisioned and CAPI sees them as ready;
#           in rancher mode then run check
#   check   rancher mode: path chosen, SecretIDs minted, user_data has no registration token
#   status  print the current state once
#   logs    follow the manager log
#   delete  delete the test objects and wait until Waldur resources are terminated
#   down    stop the manager (and Vault) and delete the Kind cluster
#   all     up, run, apply, wait, delete, down
#
# Required environment:
#   WALDUR_API_URL, WALDUR_API_TOKEN    the Waldur the manager talks to; the URL is the
#                                       bare host (https://waldur.example.com), without /api
#   OFFERING_SLUG                       OpenStack tenant offering slug
#   CUSTOMER_NAME                       Waldur organization that will own the test project
#   FLAVOR, IMAGE                       VM flavor and image names in that offering
# Optional:
#   MODE (plain), CAPI_VERSION (v1.10.6), KIND_CLUSTER (capw-<version>), KIND_NODE_IMAGE,
#   NAMESPACE (capw-test), NAME (capw-local), DC_NAME (capw-local-test),
#   WAIT_TIMEOUT seconds (1800), GITHUB_TOKEN (avoids GitHub rate limits in clusterctl),
#   RANCHER_URL (https://rancher.example.invalid), VAULT_IMAGE (hashicorp/vault:1.18.3),
#   VAULT_MOUNT (secret): the KV v2 mount for the registration token; enabled if missing.
#   Set it to the mount your Vault uses (the Crossplane compositions use secrets).
#
# This creates REAL resources in Waldur: a project <customer-slug>_<DC_NAME>, an
# OpenStack tenant and a VM. "delete" terminates them and deletes the project. Choose a
# DC_NAME that no real project uses: an existing project with that name is reused and
# then deleted.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MODE="${MODE:-plain}"
CAPI_VERSION="${CAPI_VERSION:-v1.10.6}"
KIND_CLUSTER="${KIND_CLUSTER:-capw-${CAPI_VERSION//./-}}"
NAMESPACE="${NAMESPACE:-capw-test}"
NAME="${NAME:-capw-local}"
DC_NAME="${DC_NAME:-capw-local-test}"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-1800}"
STATE_DIR="${TMPDIR:-/tmp}/capw-local/${KIND_CLUSTER}"
MANAGER_CONTAINER="capw-manager-${KIND_CLUSTER}"
CLUSTERCTL="${REPO_ROOT}/bin/clusterctl-${CAPI_VERSION}"

# Rancher mode
VAULT_CONTAINER="capw-vault-${KIND_CLUSTER}"
VAULT_IMAGE="${VAULT_IMAGE:-hashicorp/vault:1.18.3}"
RANCHER_URL="${RANCHER_URL:-https://rancher.example.invalid}"
CLUSTER_ROLE="${NAME}-role"
CONTROLLER_ROLE="waldur-capi-controller"
VAULT_MOUNT="${VAULT_MOUNT:-secret}"
TOKEN_SUBPATH="capw-local/rancher/${NAME}"                # as written with "vault kv put -mount"
TOKEN_API_PATH="${VAULT_MOUNT}/data/${TOKEN_SUBPATH}"     # as read over the HTTP API
FAKE_TOKEN="capw-local-fake-registration-token"

case "${MODE}" in plain | rancher) ;; *) echo "error: MODE must be plain or rancher" >&2; exit 2 ;; esac

# The Waldur client's paths already start with /api/, so ".../api/" would request /api/api/...
if [[ -n "${WALDUR_API_URL:-}" && "${WALDUR_API_URL%/}" == */api ]]; then
  WALDUR_API_URL="${WALDUR_API_URL%/}"
  WALDUR_API_URL="${WALDUR_API_URL%/api}"
  echo "note: using WALDUR_API_URL=${WALDUR_API_URL} (the /api suffix is added by the client)" >&2
fi

mkdir -p "${STATE_DIR}"
export KUBECONFIG="${STATE_DIR}/kubeconfig"

log() { printf '==> %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

require_env() {
  local missing=()
  for v in "$@"; do [[ -n "${!v:-}" ]] || missing+=("$v"); done
  [[ ${#missing[@]} -eq 0 ]] || die "missing environment: ${missing[*]}"
}

require_tools() {
  for t in "$@"; do command -v "$t" >/dev/null || die "$t is not installed"; done
}

kind_node_image() {
  if [[ -n "${KIND_NODE_IMAGE:-}" ]]; then
    echo "${KIND_NODE_IMAGE}"
  elif [[ "${CAPI_VERSION}" == v1.10.* ]]; then
    # CAPI v1.10 predates the Kubernetes versions of current Kind defaults.
    echo "kindest/node:v1.32.2"
  fi
}

ensure_clusterctl() {
  [[ -x "${CLUSTERCTL}" ]] && return
  local os arch
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  arch="$(uname -m)"
  case "${arch}" in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; esac
  log "Downloading clusterctl ${CAPI_VERSION} (${os}/${arch})"
  mkdir -p "$(dirname "${CLUSTERCTL}")"
  curl -fsSL -o "${CLUSTERCTL}" \
    "https://github.com/kubernetes-sigs/cluster-api/releases/download/${CAPI_VERSION}/clusterctl-${os}-${arch}"
  chmod +x "${CLUSTERCTL}"
}

apply_secret() { # name key=value...
  local name="$1" args=()
  shift
  for kv in "$@"; do args+=(--from-literal="${kv}"); done
  kubectl create secret generic "${name}" -n "${NAMESPACE}" "${args[@]}" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
}

# ---- Vault (rancher mode) ---------------------------------------------------------------

vault_cli() {
  docker exec -i -e VAULT_ADDR=http://127.0.0.1:8200 -e VAULT_TOKEN=root "${VAULT_CONTAINER}" vault "$@"
}

# Address the manager uses to reach Vault: the container name on the kind network, or the
# published port when the manager runs on the host.
vault_addr_for_manager() {
  if command -v go >/dev/null; then
    echo "http://$(docker port "${VAULT_CONTAINER}" 8200/tcp | head -1)"
  else
    echo "http://${VAULT_CONTAINER}:8200"
  fi
}

setup_vault() {
  require_tools docker
  if ! docker ps -q -f "name=^${VAULT_CONTAINER}$" | grep -q .; then
    log "Starting Vault dev server ${VAULT_CONTAINER} (${VAULT_IMAGE})"
    docker rm -f "${VAULT_CONTAINER}" >/dev/null 2>&1 || true
    docker run -d --name "${VAULT_CONTAINER}" --network kind --cap-add=IPC_LOCK \
      -p 127.0.0.1::8200 \
      -e VAULT_DEV_ROOT_TOKEN_ID=root -e VAULT_DEV_LISTEN_ADDRESS=0.0.0.0:8200 \
      "${VAULT_IMAGE}" >/dev/null
  fi
  local _
  for _ in $(seq 1 30); do vault_cli status >/dev/null 2>&1 && break; sleep 1; done
  vault_cli status >/dev/null || die "Vault did not start"

  log "Configuring Vault like the Crossplane compositions would"
  vault_cli auth list | grep -q '^approle/' || vault_cli auth enable approle >/dev/null
  # ManagedKubernetesClusterOffering: the registration token, on a KV v2 mount. Dev mode
  # only has secret/, so another mount (the compositions use secrets/) is enabled here.
  vault_cli secrets list | grep -q "^${VAULT_MOUNT}/ " ||
    vault_cli secrets enable -path="${VAULT_MOUNT}" kv-v2 >/dev/null
  vault_cli kv put -mount="${VAULT_MOUNT}" "${TOKEN_SUBPATH}" clusterToken="${FAKE_TOKEN}" >/dev/null
  # ManagedKubernetesVaultOffering: a cluster role that can only read that token.
  vault_cli policy write "${NAME}-bootstrap" - >/dev/null <<EOF
path "${TOKEN_API_PATH}" {
  capabilities = ["read"]
}
EOF
  vault_cli write "auth/approle/role/${CLUSTER_ROLE}" token_policies="default,${NAME}-bootstrap" \
    secret_id_num_uses=1 secret_id_ttl=1h token_ttl=10m token_max_ttl=10m token_num_uses=2 >/dev/null
  # The controller identity: may only mint and revoke SecretIDs.
  vault_cli policy write "${CONTROLLER_ROLE}" - >/dev/null <<'EOF'
path "auth/approle/role/+/secret-id" {
  capabilities = ["update"]
}
path "auth/approle/role/+/secret-id/destroy" {
  capabilities = ["update"]
}
EOF
  vault_cli write "auth/approle/role/${CONTROLLER_ROLE}" token_policies="${CONTROLLER_ROLE}" \
    token_ttl=1h >/dev/null

  local ctrl_role_id ctrl_secret_id node_role_id
  ctrl_role_id="$(vault_cli read -field=role_id "auth/approle/role/${CONTROLLER_ROLE}/role-id")"
  ctrl_secret_id="$(vault_cli write -f -field=secret_id "auth/approle/role/${CONTROLLER_ROLE}/secret-id")"
  node_role_id="$(vault_cli read -field=role_id "auth/approle/role/${CLUSTER_ROLE}/role-id")"

  # The provider reads these from its own namespace (POD_NAMESPACE).
  apply_secret waldur-vault-approle "role_id=${ctrl_role_id}" "secret_id=${ctrl_secret_id}"
  apply_secret "vault-config-${NAMESPACE}.${NAME}" \
    "vault_addr=http://${VAULT_CONTAINER}:8200" \
    "role_name=${CLUSTER_ROLE}" \
    "role_id=${node_role_id}" \
    "rancher_url=${RANCHER_URL}" \
    "rancher_vault_secret_path=${TOKEN_API_PATH}"
  log "Created Secrets waldur-vault-approle and vault-config-${NAMESPACE}.${NAME} in ${NAMESPACE}"
}

# ---- steps ------------------------------------------------------------------------------

cmd_up() {
  require_tools kind kubectl curl
  ensure_clusterctl

  if kind get clusters 2>/dev/null | grep -qx "${KIND_CLUSTER}"; then
    log "Kind cluster ${KIND_CLUSTER} exists"
    kind get kubeconfig --name "${KIND_CLUSTER}" >"${KUBECONFIG}"
  else
    local node_image args=(--name "${KIND_CLUSTER}" --kubeconfig "${KUBECONFIG}")
    node_image="$(kind_node_image)"
    [[ -n "${node_image}" ]] && args+=(--image "${node_image}")
    log "Creating Kind cluster ${KIND_CLUSTER} ${node_image:+(${node_image})}"
    kind create cluster "${args[@]}"
  fi

  if kubectl get deploy -n capi-system capi-controller-manager >/dev/null 2>&1; then
    log "CAPI core already installed"
  else
    # Pin bootstrap and control-plane to the same release: clusterctl would otherwise add the
    # newest kubeadm providers, whose contract may not match an older core.
    log "Installing CAPI core ${CAPI_VERSION}"
    "${CLUSTERCTL}" init --wait-providers \
      --core "cluster-api:${CAPI_VERSION}" \
      --bootstrap "kubeadm:${CAPI_VERSION}" \
      --control-plane "kubeadm:${CAPI_VERSION}"
  fi

  log "Installing provider CRDs"
  kubectl apply --server-side -f "${REPO_ROOT}/config/crd/bases"

  # make deploy adds this label to manager-role; without it CAPI core cannot read or own
  # WaldurCluster/WaldurMachine and every object waits for an owner forever.
  kubectl apply -f - <<'EOF'
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: capw-local-capi-aggregation
  labels:
    cluster.x-k8s.io/aggregate-to-manager: "true"
rules:
  - apiGroups: [infrastructure.cluster.waldur.com]
    resources: ["*"]
    verbs: ["*"]
EOF

  kubectl create namespace "${NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
  log "Served cluster.x-k8s.io versions: $(kubectl get crd clusters.cluster.x-k8s.io \
    -o jsonpath='{.spec.versions[?(@.served==true)].name}')"

  [[ "${MODE}" == rancher ]] && setup_vault
  return 0
}

manager_running() {
  if [[ -f "${STATE_DIR}/manager.pid" ]] && kill -0 "$(cat "${STATE_DIR}/manager.pid")" 2>/dev/null; then
    return 0
  fi
  docker ps -q -f "name=^${MANAGER_CONTAINER}$" 2>/dev/null | grep -q .
}

cmd_run() {
  require_env WALDUR_API_URL WALDUR_API_TOKEN
  [[ -f "${KUBECONFIG}" ]] || die "no Kind cluster yet, run: $0 up"
  if manager_running; then
    log "Manager already running, log: ${STATE_DIR}/manager.log"
    return
  fi

  # Plain mode leaves Vault out on purpose: the dummy bootstrap data goes to Waldur as-is.
  local vault_addr=""
  [[ "${MODE}" == rancher ]] && vault_addr="$(vault_addr_for_manager)"
  local flags=(--metrics-bind-address=0 --health-probe-bind-address=0)
  if command -v go >/dev/null; then
    log "Starting manager with go run ${vault_addr:+(VAULT_ADDR=${vault_addr})}"
    (
      cd "${REPO_ROOT}"
      if [[ -n "${vault_addr}" ]]; then export VAULT_ADDR="${vault_addr}"; else unset VAULT_ADDR; fi
      unset VAULT_K8S_ROLE VAULT_APPROLE_SECRET
      POD_NAMESPACE="${NAMESPACE}" nohup go run ./cmd "${flags[@]}" >"${STATE_DIR}/manager.log" 2>&1 &
      echo $! >"${STATE_DIR}/manager.pid"
    )
  else
    require_tools docker
    log "Go not found, starting manager in a golang:1.26 container on the kind network"
    # Kept under the repo (mounted as /src): Docker Desktop does not share macOS $TMPDIR,
    # and a bind mount of an unshared file turns into an empty directory.
    local internal_kubeconfig="bin/kubeconfig-${KIND_CLUSTER}-internal"
    kind get kubeconfig --internal --name "${KIND_CLUSTER}" >"${REPO_ROOT}/${internal_kubeconfig}"
    # localhost inside the container is the container itself.
    local url="${WALDUR_API_URL/localhost/host.docker.internal}"
    url="${url/127.0.0.1/host.docker.internal}"
    local vault_env=()
    [[ -n "${vault_addr}" ]] && vault_env=(-e VAULT_ADDR="${vault_addr}")
    docker run -d --rm --name "${MANAGER_CONTAINER}" --network kind \
      -v "${REPO_ROOT}:/src" -w /src \
      -v capw-gomod:/go/pkg/mod -v capw-gocache:/root/.cache/go-build \
      -e KUBECONFIG="/src/${internal_kubeconfig}" -e GOFLAGS=-buildvcs=false \
      -e POD_NAMESPACE="${NAMESPACE}" -e WALDUR_API_URL="${url}" -e WALDUR_API_TOKEN \
      ${vault_env[@]+"${vault_env[@]}"} \
      golang:1.26 go run ./cmd "${flags[@]}" >/dev/null
    (docker logs -f "${MANAGER_CONTAINER}" >"${STATE_DIR}/manager.log" 2>&1 &)
  fi

  log "Waiting for the manager to start (the first build can take several minutes)"
  local deadline=$((SECONDS + 1200))
  until grep -q "Starting manager" "${STATE_DIR}/manager.log" 2>/dev/null; do
    manager_running || { grep -v "^\s" "${STATE_DIR}/manager.log" | tail -20 >&2; die "manager exited"; }
    ((SECONDS < deadline)) || die "manager did not start, see ${STATE_DIR}/manager.log"
    sleep 5
  done
  grep -hE "CAPI API version|Vault client initialized" "${STATE_DIR}/manager.log" >&2 || true
}

cmd_apply() {
  require_env OFFERING_SLUG CUSTOMER_NAME FLAVOR IMAGE
  log "Creating ${NAMESPACE}/${NAME} test objects (${MODE} mode)"
  # CAPI objects are written in v1beta1, which CAPI v1.10 to v1.15 all serve.
  kubectl apply -n "${NAMESPACE}" -f - <<EOF
apiVersion: infrastructure.cluster.waldur.com/v1beta2
kind: WaldurCluster
metadata:
  name: ${NAME}
spec:
  kubernetesVersion: v1.33.0
  topology: single
  datacenters:
    - name: ${DC_NAME}
      offeringSlug: ${OFFERING_SLUG}
      openstackInfrastructure:
        name: ${DC_NAME}
        customerName: ${CUSTOMER_NAME}
      nodeGroups:
        - type: controlplane
          flavor: ${FLAVOR}
          count: 1
---
apiVersion: cluster.x-k8s.io/v1beta1
kind: Cluster
metadata:
  name: ${NAME}
spec:
  infrastructureRef:
    apiVersion: infrastructure.cluster.waldur.com/v1beta2
    kind: WaldurCluster
    name: ${NAME}
EOF

  if [[ "${MODE}" == plain ]]; then
    kubectl apply -n "${NAMESPACE}" -f - <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: ${NAME}-cp-0-bootstrap
type: cluster.x-k8s.io/secret
stringData:
  format: cloud-config
  value: |
    #cloud-config
    runcmd:
      - echo "capw local test" > /tmp/capw-local-test
---
apiVersion: infrastructure.cluster.waldur.com/v1beta2
kind: WaldurMachine
metadata:
  name: ${NAME}-cp-0
spec:
  offeringSlug: ${OFFERING_SLUG}
  nodeType: controlplane
  flavor: ${FLAVOR}
  image: ${IMAGE}
---
apiVersion: cluster.x-k8s.io/v1beta1
kind: Machine
metadata:
  name: ${NAME}-cp-0
  labels:
    cluster.x-k8s.io/cluster-name: ${NAME}
    cluster.x-k8s.io/control-plane: ""
spec:
  clusterName: ${NAME}
  bootstrap:
    dataSecretName: ${NAME}-cp-0-bootstrap
  infrastructureRef:
    apiVersion: infrastructure.cluster.waldur.com/v1beta2
    kind: WaldurMachine
    name: ${NAME}-cp-0
EOF
  else
    # As Crossplane does: a MachineDeployment per node type, here one control-plane node.
    # CAPI requires a bootstrap reference, so it names a Secret that does not exist: the
    # plain and RKE2 paths would fail to fetch it, the Rancher path must not read it at all.
    kubectl apply -n "${NAMESPACE}" -f - <<EOF
apiVersion: infrastructure.cluster.waldur.com/v1beta2
kind: WaldurMachineTemplate
metadata:
  name: ${NAME}-controlplane
spec:
  template:
    spec:
      offeringSlug: ${OFFERING_SLUG}
      nodeType: controlplane
      flavor: ${FLAVOR}
      image: ${IMAGE}
---
apiVersion: cluster.x-k8s.io/v1beta1
kind: MachineDeployment
metadata:
  name: ${NAME}-controlplane
spec:
  clusterName: ${NAME}
  replicas: 1
  selector:
    matchLabels:
      cluster.x-k8s.io/cluster-name: ${NAME}
      cluster.x-k8s.io/deployment-name: ${NAME}-controlplane
  template:
    metadata:
      labels:
        cluster.x-k8s.io/cluster-name: ${NAME}
        cluster.x-k8s.io/deployment-name: ${NAME}-controlplane
    spec:
      clusterName: ${NAME}
      bootstrap:
        dataSecretName: ${NAME}-no-such-bootstrap-secret
      infrastructureRef:
        apiVersion: infrastructure.cluster.waldur.com/v1beta2
        kind: WaldurMachineTemplate
        name: ${NAME}-controlplane
EOF
  fi
}

jp() { kubectl get -n "${NAMESPACE}" "$1" "$2" -o "jsonpath=$3" 2>/dev/null || true; }

# The test Machine: fixed in plain mode, generated by the MachineDeployment in rancher mode.
machine_name() {
  kubectl get -n "${NAMESPACE}" machines.v1beta1.cluster.x-k8s.io \
    -l "cluster.x-k8s.io/cluster-name=${NAME}" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true
}

waldur_machine_name() {
  local m
  m="$(machine_name)"
  [[ -n "${m}" ]] && jp machines.v1beta1.cluster.x-k8s.io "${m}" '{.spec.infrastructureRef.name}'
}

cmd_status() {
  local m wm
  m="$(machine_name)"
  wm="$(waldur_machine_name)"
  printf '%-34s %s\n' \
    "WaldurCluster ready/provisioned" "$(jp waldurcluster "${NAME}" '{.status.ready}/{.status.initialization.provisioned}')" \
    "WaldurCluster Ready condition" "$(jp waldurcluster "${NAME}" '{.status.conditions[?(@.type=="Ready")].message}')" \
    "WaldurMachine" "${wm:-none yet}" \
    "WaldurMachine ready/provisioned" "$([[ -n "${wm}" ]] && jp waldurmachine "${wm}" '{.status.ready}/{.status.initialization.provisioned}')" \
    "WaldurMachine VM state" "$([[ -n "${wm}" ]] && jp waldurmachine "${wm}" '{.status.state}')" \
    "WaldurMachine providerID" "$([[ -n "${wm}" ]] && jp waldurmachine "${wm}" '{.spec.providerID}')" \
    "Cluster phase / infraReady" "$(jp clusters.v1beta1.cluster.x-k8s.io "${NAME}" '{.status.phase}/{.status.infrastructureReady}')" \
    "Machine phase / infraReady" "$([[ -n "${m}" ]] && jp machines.v1beta1.cluster.x-k8s.io "${m}" '{.status.phase}/{.status.infrastructureReady}')"
}

# Rancher-mode checks. Prints one line per check and fails if any check fails.
cmd_check() {
  [[ "${MODE}" == rancher ]] || die "check only applies to MODE=rancher"
  local failed=0 wm order_uuid count ordered user_data
  wm="$(waldur_machine_name)"

  if grep -q "Using rancher-system-agent cloud-init path" "${STATE_DIR}/manager.log" 2>/dev/null; then
    echo "PASS  provider chose the rancher-system-agent path"
  else
    echo "FAIL  no 'Using rancher-system-agent cloud-init path' in the manager log"; failed=1
  fi

  count="$(vault_cli list -format=json "auth/approle/role/${CLUSTER_ROLE}/secret-id" 2>/dev/null |
    grep -c '"' || true)"
  ordered="$(kubectl get -n "${NAMESPACE}" waldurmachines -l "cluster.x-k8s.io/cluster-name=${NAME}" \
    -o jsonpath='{range .items[?(@.status.order.uuid)]}x{end}' 2>/dev/null | wc -c | tr -d ' ')"
  if ((count == 0)); then
    echo "FAIL  no SecretID was minted for ${CLUSTER_ROLE}"; failed=1
  elif ((count > ordered)); then
    echo "WARN  ${count} live SecretIDs for ${CLUSTER_ROLE} but ${ordered} VM order(s): SecretIDs minted on failed attempts are not revoked"
  else
    echo "PASS  ${count} SecretID(s) for ${CLUSTER_ROLE}, one per VM order"
  fi

  order_uuid="$([[ -n "${wm}" ]] && jp waldurmachine "${wm}" '{.status.order.uuid}')"
  if [[ -z "${order_uuid}" ]]; then
    echo "FAIL  no VM order yet, so the bootstrap wait was not skipped or the order failed"; failed=1
  else
    echo "PASS  VM ordered although the bootstrap Secret does not exist"
    user_data="$(curl -fsS -H "Authorization: Token ${WALDUR_API_TOKEN}" \
      "${WALDUR_API_URL%/}/api/marketplace-orders/${order_uuid}/" 2>/dev/null |
      jq -r '.attributes.user_data // empty' 2>/dev/null || true)"
    if [[ -z "${user_data}" ]]; then
      echo "SKIP  could not read user_data of order ${order_uuid} from Waldur"
    else
      if [[ "${user_data}" == *vault-fetch-rancher-registration* && "${user_data}" == *"${RANCHER_URL}"* ]]; then
        echo "PASS  user_data has the Vault fetch script and rancher_url"
      else
        echo "FAIL  user_data lacks the fetch script or rancher_url"; failed=1
      fi
      if [[ "${user_data}" != *"${FAKE_TOKEN}"* ]]; then
        echo "PASS  user_data does not contain the registration token"
      else
        echo "FAIL  user_data contains the registration token"; failed=1
      fi
    fi
  fi
  return "${failed}"
}

cmd_wait() {
  local deadline=$((SECONDS + WAIT_TIMEOUT)) next=0 m
  log "Waiting up to ${WAIT_TIMEOUT}s for CAPI to see the cluster and machine as provisioned"
  while :; do
    m="$(machine_name)"
    if [[ -n "${m}" &&
      "$(jp clusters.v1beta1.cluster.x-k8s.io "${NAME}" '{.status.infrastructureReady}')" == true &&
      "$(jp machines.v1beta1.cluster.x-k8s.io "${m}" '{.status.infrastructureReady}')" == true &&
      -n "$(jp machines.v1beta1.cluster.x-k8s.io "${m}" '{.spec.providerID}')" ]]; then
      cmd_status
      log "PASS: CAPI ${CAPI_VERSION} sees the Waldur cluster and machine as provisioned"
      if [[ "${MODE}" == rancher ]]; then
        cmd_check || { printf 'FAIL: rancher path checks\n' >&2; return 1; }
      fi
      return 0
    fi
    if ((SECONDS >= next)); then cmd_status; echo; next=$((SECONDS + 60)); fi
    if ((SECONDS >= deadline)); then
      tail -30 "${STATE_DIR}/manager.log" >&2 || true
      [[ "${MODE}" == rancher ]] && { cmd_check || true; }
      printf 'FAIL: not provisioned after %ss\n' "${WAIT_TIMEOUT}" >&2
      return 1
    fi
    sleep 10
  done
}

cmd_delete() {
  manager_running || die "the manager must run to terminate Waldur resources, run: $0 run"
  local sel="cluster.x-k8s.io/cluster-name=${NAME}"
  log "Deleting the machines, then the Cluster; the provider terminates the VM, tenant and project"
  kubectl delete -n "${NAMESPACE}" machinedeployments.v1beta1.cluster.x-k8s.io -l "${sel}" \
    --ignore-not-found --timeout="${WAIT_TIMEOUT}s"
  kubectl delete -n "${NAMESPACE}" machines.v1beta1.cluster.x-k8s.io -l "${sel}" \
    --ignore-not-found --timeout="${WAIT_TIMEOUT}s"
  kubectl delete -n "${NAMESPACE}" clusters.v1beta1.cluster.x-k8s.io "${NAME}" \
    --ignore-not-found --timeout="${WAIT_TIMEOUT}s"
  kubectl wait -n "${NAMESPACE}" --for=delete --timeout="${WAIT_TIMEOUT}s" \
    waldurmachines -l "${sel}" 2>/dev/null || true
  kubectl wait -n "${NAMESPACE}" --for=delete --timeout="${WAIT_TIMEOUT}s" \
    "waldurcluster/${NAME}" 2>/dev/null || true
  local left
  left="$(kubectl get -n "${NAMESPACE}" waldurclusters,waldurmachines -o name 2>/dev/null)"
  [[ -z "${left}" ]] || die "still present, check Waldur before running down: ${left}"
  log "Waldur resources terminated"
}

stop_manager() {
  if [[ -f "${STATE_DIR}/manager.pid" ]]; then
    # go run's child is the manager binary; stop the whole process group.
    pkill -P "$(cat "${STATE_DIR}/manager.pid")" 2>/dev/null || true
    kill "$(cat "${STATE_DIR}/manager.pid")" 2>/dev/null || true
    rm -f "${STATE_DIR}/manager.pid"
  fi
  docker rm -f "${MANAGER_CONTAINER}" >/dev/null 2>&1 || true
  rm -f "${REPO_ROOT}/bin/kubeconfig-${KIND_CLUSTER}-internal"
}

cmd_down() {
  if [[ "${FORCE:-}" != 1 ]] && kubectl get -n "${NAMESPACE}" waldurclusters,waldurmachines -o name 2>/dev/null | grep -q .; then
    die "Waldur test objects still exist and would leak resources in Waldur; run: $0 delete (or FORCE=1)"
  fi
  log "Stopping the manager and Vault, deleting Kind cluster ${KIND_CLUSTER}"
  stop_manager
  docker rm -f "${VAULT_CONTAINER}" >/dev/null 2>&1 || true
  kind delete cluster --name "${KIND_CLUSTER}"
  rm -rf "${STATE_DIR}"
}

cmd_logs() { tail -f "${STATE_DIR}/manager.log"; }

cmd_all() {
  require_env WALDUR_API_URL WALDUR_API_TOKEN OFFERING_SLUG CUSTOMER_NAME FLAVOR IMAGE
  [[ "${MODE}" == plain ]] || require_tools jq
  cmd_up
  cmd_run
  cmd_apply
  if ! cmd_wait; then
    log "Left everything running for inspection; clean up with: $0 delete && $0 down"
    exit 1
  fi
  cmd_delete
  cmd_down
}

case "${1:-}" in
  up | run | apply | wait | check | status | logs | delete | down | all) "cmd_$1" ;;
  *) sed -n '2,/^$/s/^# \{0,1\}//p' "$0"; exit 2 ;;
esac
