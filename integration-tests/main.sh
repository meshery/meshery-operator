#!/usr/bin/env bash

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
# make's kustomize target uses a KUSTOMIZE set outside bin/ as supplied and
# installs nothing into bin/ then, so this script must follow the same override.
# make resolves a relative one from the checkout root, while setup runs it after
# changing directory, so anchor it there too.
KUSTOMIZE="${KUSTOMIZE:-$PROJECT_ROOT/bin/kustomize}"
case "$KUSTOMIZE" in
  /*) ;;
  */*) KUSTOMIZE="$PROJECT_ROOT/$KUSTOMIZE" ;;
esac
CLUSTER_NAME="operator-integration-test-cluster"
OPERATOR_NAMESPACE="meshery"
OPERATOR_IMAGE="meshery/meshery-operator:integration-test"

check_dependencies() {
  # Check for docker
  if ! command -v docker &> /dev/null; then
    echo "❌ docker is not installed. Please install docker first."
    exit 1
  fi
  echo "✅ docker is installed;"

  # Check for kind
  if ! command -v kind &> /dev/null; then
    echo "❌ kind is not installed. Please install KinD first."
    exit 1
  fi
  echo "✅ kind is installed;"

  # Check for kubectl
  if ! command -v kubectl &> /dev/null; then
    echo "❌ kubectl is not installed. Please install kubectl first."
    exit 1
  fi
  echo "✅ kubectl is installed;"
}

build_operator_image() {
  echo "🔨 Building operator image..."
  cd "$PROJECT_ROOT"

  # Layer caching stays on: on ephemeral CI runners there is no stale cache to
  # bust, and locally it turns the build-deploy-test loop from minutes into
  # seconds. Set NO_CACHE=1 to force a cold build.
  DOCKER_BUILDKIT=1 docker build ${NO_CACHE:+--no-cache} -t "$OPERATOR_IMAGE" .

  echo "✅ Operator image built: $OPERATOR_IMAGE"
}

assert_resources_meshsync() {
  echo "🔍 Asserting meshsync deployment..."
  
  echo "Waiting for meshsync deployment to be created by operator..."
  timeout=300
  while [ $timeout -gt 0 ]; do
    if kubectl --namespace "$OPERATOR_NAMESPACE" get deployment/meshery-meshsync >/dev/null 2>&1; then
      echo "✅ meshsync deployment found"
      break
    fi
    echo "Waiting for meshsync deployment... ($timeout seconds remaining)"
    sleep 5
    timeout=$((timeout - 5))
  done
  
  if [ $timeout -le 0 ]; then
    echo "❌ meshsync deployment was not created within timeout"
    exit 1
  fi
  
  echo "Now waiting for meshsync deployment to be ready..."
  kubectl --namespace "$OPERATOR_NAMESPACE" wait --for=condition=available --timeout=600s deployment/meshery-meshsync || {
    echo "❌ meshsync deployment failed to become ready"
    kubectl --namespace "$OPERATOR_NAMESPACE" get pods -l app=meshery,component=meshsync
    kubectl --namespace "$OPERATOR_NAMESPACE" describe deployment/meshery-meshsync
    exit 1
  }
  
  echo "✅ Meshsync deployment is ready!"
}

assert_resources_broker() {
  echo "🔍 Asserting broker statefulset..."
  
  echo "Waiting for broker statefulset to be created by operator..."
  timeout=300
  while [ $timeout -gt 0 ]; do
    if kubectl --namespace "$OPERATOR_NAMESPACE" get statefulset/meshery-nats >/dev/null 2>&1; then
      echo "✅ broker statefulset found"
      break
    fi
    echo "Waiting for broker statefulset... ($timeout seconds remaining)"
    sleep 5
    timeout=$((timeout - 5))
  done
  
  if [ $timeout -le 0 ]; then
    echo "❌ broker statefulset was not created within timeout"
    exit 1
  fi
  
  echo "Now waiting for broker statefulset to be ready..."
  kubectl --namespace "$OPERATOR_NAMESPACE" wait --for=jsonpath='{.status.readyReplicas}'=1 --timeout=600s statefulset/meshery-nats || {
    echo "❌ broker statefulset failed to become ready"
    # The vendored NATS chart labels its pods with app.kubernetes.io/*, not the
    # operator's app=meshery,component=broker labels.
    kubectl --namespace "$OPERATOR_NAMESPACE" get pods -l app.kubernetes.io/instance=meshery-nats
    kubectl --namespace "$OPERATOR_NAMESPACE" describe statefulset/meshery-nats
    exit 1
  }
  
  echo "✅ Broker statefulset is ready!"
}

assert_resources_cr_broker_status() {
  echo "🔍 Asserting broker CR status property..."

  # The sample broker is ClusterIP, so the operator derives an internal endpoint
  # (clusterIP:4222) and no external address. We require the internal endpoint;
  # the external endpoint is exercised by the NodePort reconfiguration scenario.
  echo "Waiting for broker CR to have an internal endpoint in status..."
  timeout=300
  while [ $timeout -gt 0 ]; do
    internal_endpoint=$(kubectl --namespace "$OPERATOR_NAMESPACE" get broker meshery-broker -o jsonpath='{.status.endpoint.internal}' 2>/dev/null)
    if [ -n "$internal_endpoint" ]; then
      echo "✅ broker CR status has internal endpoint: $internal_endpoint"
      break
    fi
    echo "Waiting for broker CR internal endpoint... ($timeout seconds remaining)"
    sleep 5
    timeout=$((timeout - 5))
  done

  if [ $timeout -le 0 ]; then
    echo "❌ broker CR internal endpoint was not populated within timeout"
    kubectl --namespace "$OPERATOR_NAMESPACE" get broker meshery-broker -o yaml
    exit 1
  fi

  echo "✅ Broker CR endpoint validation completed!"
}

assert_meshsync_broker_url() {
  echo "🔍 Asserting MeshSync BROKER_URL is injected with a nats:// scheme..."
  broker_url=$(kubectl --namespace "$OPERATOR_NAMESPACE" get deployment/meshery-meshsync \
    -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="BROKER_URL")].value}' 2>/dev/null)
  echo "MeshSync BROKER_URL = $broker_url"
  case "$broker_url" in
    nats://*) echo "✅ MeshSync BROKER_URL is nats://-schemed" ;;
    *)
      echo "❌ MeshSync BROKER_URL missing nats:// scheme: '$broker_url'"
      exit 1
      ;;
  esac

  # Any literal userinfo in BROKER_URL is a leaked credential: the token must
  # only ever appear as the $(NATS_TOKEN) reference, resolved in-pod from the
  # auth Secret.
  case "$broker_url" in
    *'$(NATS_TOKEN)'*)
      echo "🔍 Token auth in use; asserting NATS_TOKEN is sourced from the auth Secret..."
      token_secret=$(kubectl --namespace "$OPERATOR_NAMESPACE" get deployment/meshery-meshsync \
        -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="NATS_TOKEN")].valueFrom.secretKeyRef.name}' 2>/dev/null)
      if [ "$token_secret" != "meshery-nats-auth" ]; then
        echo "❌ NATS_TOKEN is not a secretKeyRef to meshery-nats-auth (got '$token_secret')"
        exit 1
      fi
      echo "✅ NATS_TOKEN comes from Secret '$token_secret'; no credential in the pod spec"
      ;;
    *@*)
      echo "❌ MeshSync BROKER_URL embeds a literal credential: '$broker_url'"
      exit 1
      ;;
  esac
}

# Validate post-deploy service networking reconfiguration (WS-4 primary objective):
# patch the live Broker from ClusterIP to NodePort and assert the operator
# reconciles the Service type in place (no recreation) and re-derives the external
# endpoint, without a manual Service edit or pod deletion.
assert_networking_reconfiguration() {
  echo "🔍 Asserting in-place service networking reconfiguration (ClusterIP -> NodePort)..."

  local svc_uid_before
  svc_uid_before=$(kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o jsonpath='{.metadata.uid}' 2>/dev/null)
  echo "Broker Service UID before: $svc_uid_before"

  echo "Patching Broker spec.service.type to NodePort..."
  kubectl --namespace "$OPERATOR_NAMESPACE" patch broker meshery-broker --type=merge \
    -p '{"spec":{"service":{"type":"NodePort"}}}'

  echo "Waiting for the Service type to reconcile to NodePort..."
  timeout=180
  while [ $timeout -gt 0 ]; do
    svc_type=$(kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o jsonpath='{.spec.type}' 2>/dev/null)
    ext=$(kubectl --namespace "$OPERATOR_NAMESPACE" get broker meshery-broker -o jsonpath='{.status.endpoint.external}' 2>/dev/null)
    if [ "$svc_type" = "NodePort" ] && [ -n "$ext" ]; then
      echo "✅ Service reconciled to NodePort; external endpoint: $ext"
      break
    fi
    echo "Waiting for NodePort reconcile (type=$svc_type external=$ext)... ($timeout seconds remaining)"
    sleep 5
    timeout=$((timeout - 5))
  done
  if [ $timeout -le 0 ]; then
    echo "❌ Service did not reconcile to NodePort with an external endpoint"
    kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o yaml
    kubectl --namespace "$OPERATOR_NAMESPACE" get broker meshery-broker -o yaml
    exit 1
  fi

  local svc_uid_after
  svc_uid_after=$(kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o jsonpath='{.metadata.uid}' 2>/dev/null)
  echo "Broker Service UID after: $svc_uid_after"
  if [ -n "$svc_uid_before" ] && [ "$svc_uid_before" != "$svc_uid_after" ]; then
    echo "❌ Service was recreated (UID changed) instead of reconciled in place"
    exit 1
  fi
  echo "✅ Service reconfigured in place (same UID) — no recreation."
}

# Verify the operator acquired its leader-election Lease in $OPERATOR_NAMESPACE
# and that holderIdentity matches a currently Running operator pod.
assert_leader_election() {
  echo "🔍 Asserting operator leader-election Lease..."
  local timeout=60 holder="" holder_pod="" running_pods=""
  while [ $timeout -gt 0 ]; do
    holder=$(kubectl --namespace "$OPERATOR_NAMESPACE" get lease meshery-operator-leader.meshery.io \
      -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
    holder_pod=${holder%%_*}
    running_pods=$(kubectl --namespace "$OPERATOR_NAMESPACE" get pods -l app=meshery,component=operator \
      --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}' 2>/dev/null || true)
    if [ -n "$holder_pod" ] && printf '%s\n' "$running_pods" | tr ' ' '\n' | grep -qx "$holder_pod"; then
      echo "✅ Operator holds leader-election Lease (holderIdentity=$holder)"
      return 0
    fi
    sleep 3
    timeout=$((timeout - 3))
  done
  echo "❌ Leader-election Lease 'meshery-operator-leader.meshery.io' not held by a Running operator pod (holderIdentity=$holder, running=$running_pods)"
  kubectl --namespace "$OPERATOR_NAMESPACE" get leases -o yaml || true
  exit 1
}

# Verify in-place reconfiguration to LoadBalancer (with pending ingress -> empty
# external endpoint on kind) and back to ClusterIP without recreating the Service.
assert_loadbalancer_reconfiguration() {
  echo "🔍 Asserting in-place service reconfiguration (NodePort -> LoadBalancer -> ClusterIP)..."

  local svc_uid_before
  svc_uid_before=$(kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o jsonpath='{.metadata.uid}' 2>/dev/null)

  kubectl --namespace "$OPERATOR_NAMESPACE" patch broker meshery-broker --type=merge \
    -p '{"spec":{"service":{"type":"LoadBalancer"}}}'

  local timeout=120 svc_type internal ext
  while [ $timeout -gt 0 ]; do
    svc_type=$(kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o jsonpath='{.spec.type}' 2>/dev/null)
    internal=$(kubectl --namespace "$OPERATOR_NAMESPACE" get broker meshery-broker -o jsonpath='{.status.endpoint.internal}' 2>/dev/null)
    ext=$(kubectl --namespace "$OPERATOR_NAMESPACE" get broker meshery-broker -o jsonpath='{.status.endpoint.external}' 2>/dev/null)
    if [ "$svc_type" = "LoadBalancer" ] && [ -n "$internal" ] && [ -z "$ext" ]; then
      echo "✅ Service reconciled to LoadBalancer in-cluster (internal=$internal, external pending='')"
      break
    fi
    sleep 5
    timeout=$((timeout - 5))
  done
  if [ $timeout -le 0 ]; then
    echo "❌ Service did not reconcile to LoadBalancer with pending external endpoint (type=$svc_type internal=$internal ext=$ext)"
    exit 1
  fi

  local svc_uid_after
  svc_uid_after=$(kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o jsonpath='{.metadata.uid}' 2>/dev/null)
  if [ -n "$svc_uid_before" ] && [ "$svc_uid_before" != "$svc_uid_after" ]; then
    echo "❌ Service was recreated (UID changed) on LoadBalancer transition"
    exit 1
  fi

  kubectl --namespace "$OPERATOR_NAMESPACE" patch broker meshery-broker --type=merge \
    -p '{"spec":{"service":{"type":"ClusterIP"}}}'
  timeout=120
  while [ $timeout -gt 0 ]; do
    svc_type=$(kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o jsonpath='{.spec.type}' 2>/dev/null)
    if [ "$svc_type" = "ClusterIP" ]; then
      local svc_uid_restored
      svc_uid_restored=$(kubectl --namespace "$OPERATOR_NAMESPACE" get service/meshery-nats -o jsonpath='{.metadata.uid}' 2>/dev/null)
      if [ -n "$svc_uid_before" ] && [ "$svc_uid_before" != "$svc_uid_restored" ]; then
        echo "❌ Service was recreated (UID changed) on ClusterIP restoration"
        exit 1
      fi
      echo "✅ Service restored to ClusterIP in place (same UID)"
      break
    fi
    sleep 5
    timeout=$((timeout - 5))
  done
  if [ $timeout -le 0 ]; then
    echo "❌ Service did not restore to ClusterIP"
    exit 1
  fi
}

# Verify deleting Broker and MeshSync CRs while the operator is running removes
# the CRs and lets Kubernetes garbage-collect their owned workloads.
assert_cr_deletion_cleanup() {
  echo "🔍 Asserting live CR deletion and Kubernetes garbage collection..."
  local ns="e2e-cr-delete"
  kubectl delete namespace "$ns" --ignore-not-found --wait=true --timeout=120s
  kubectl create namespace "$ns"

  kubectl --namespace "$ns" apply -f - <<EOF
apiVersion: meshery.io/v1alpha1
kind: Broker
metadata:
  name: e2e-del-broker
spec:
  size: 1
---
apiVersion: meshery.io/v1alpha1
kind: MeshSync
metadata:
  name: e2e-del-meshsync
spec:
  size: 1
  broker:
    native:
      name: e2e-del-broker
      namespace: $ns
EOF

  local timeout=120
  while [ $timeout -gt 0 ]; do
    if kubectl --namespace "$ns" get statefulset/meshery-nats service/meshery-nats deployment/e2e-del-meshsync >/dev/null 2>&1; then
      break
    fi
    sleep 3
    timeout=$((timeout - 3))
  done
  if [ $timeout -le 0 ]; then
    echo "❌ Owned workloads were not created in $ns before deletion test"
    kubectl --namespace "$ns" get all || true
    kubectl delete namespace "$ns" --ignore-not-found --wait=false || true
    exit 1
  fi

  kubectl --namespace "$ns" delete --wait=false meshsync/e2e-del-meshsync broker/e2e-del-broker
  kubectl --namespace "$ns" wait --for=delete --timeout=120s \
    meshsync/e2e-del-meshsync broker/e2e-del-broker \
    deployment/e2e-del-meshsync statefulset/meshery-nats service/meshery-nats

  kubectl delete namespace "$ns" --ignore-not-found --wait=true --timeout=120s
  echo "✅ Live CR deletion cleared CRs and garbage-collected owned workloads"
}

# Validate the v1alpha1 <-> v1alpha2 conversion webhook end to end: the Broker was
# created as v1alpha1, so reading it as v1alpha2 exercises the conversion webhook
# (and requires cert-manager to have injected the CRD's caBundle).
assert_conversion_webhook() {
  echo "🔍 Asserting v1alpha1 <-> v1alpha2 conversion webhook..."

  echo "Waiting for cert-manager to inject the conversion CA into the Broker CRD..."
  timeout=180
  while [ $timeout -gt 0 ]; do
    ca=$(kubectl get crd brokers.meshery.io -o jsonpath='{.spec.conversion.webhook.clientConfig.caBundle}' 2>/dev/null)
    [ -n "$ca" ] && break
    sleep 5
    timeout=$((timeout - 5))
  done
  if [ -z "$ca" ]; then
    echo "❌ conversion caBundle was not injected into brokers.meshery.io"
    exit 1
  fi

  v1size=$(kubectl --namespace "$OPERATOR_NAMESPACE" get broker.v1alpha1.meshery.io meshery-broker -o jsonpath='{.spec.size}' 2>/dev/null)
  v2size=$(kubectl --namespace "$OPERATOR_NAMESPACE" get broker.v1alpha2.meshery.io meshery-broker -o jsonpath='{.spec.size}' 2>/dev/null)
  if [ -n "$v2size" ] && [ "$v1size" = "$v2size" ]; then
    echo "✅ Broker round-trips v1alpha1<->v1alpha2 (size=$v2size read via both versions)"
  else
    echo "❌ conversion webhook failed (v1alpha1 size='$v1size', v1alpha2 size='$v2size')"
    kubectl get crd brokers.meshery.io -o jsonpath='{.spec.versions[*].name} storage={.spec.conversion.strategy}'; echo
    exit 1
  fi
}

# The one assertion that proves the whole pipeline: an actual MeshSync client
# connection registered on the NATS server. Everything else (deployments ready,
# URLs shaped right) can pass while MeshSync silently fails to connect. Reads the
# broker's monitoring endpoint via port-forward and looks for the client
# connection named "meshsync" (set by meshkit's ConnectionName).
#
# Fatal by design: the deployed MeshSync is a pinned release at or above v1.0.1
# (pkg/meshsync/resources.go defaultMeshSyncVersion), which carries the broker
# URL parsing fix from meshery/meshsync#562, so an image that never connects is
# a real regression rather than a known-broken downstream build.
assert_meshsync_broker_connectivity() {
  echo "🔍 Asserting MeshSync is CONNECTED to the broker (connz)..."

  kubectl --namespace "$OPERATOR_NAMESPACE" port-forward svc/meshery-nats 18222:8222 >/dev/null 2>&1 &
  local pf_pid=$!
  trap "kill $pf_pid 2>/dev/null || true" RETURN

  local timeout=180
  local timeout_start=$timeout
  while [ $timeout -gt 0 ]; do
    connz=$(curl -sf "http://127.0.0.1:18222/connz" 2>/dev/null || true)
    if printf '%s' "$connz" | grep -q '"name": *"meshsync"'; then
      echo "✅ MeshSync has a live NATS connection on the broker"
      kill $pf_pid 2>/dev/null || true
      return 0
    fi
    echo "Waiting for a meshsync connection on the broker... ($timeout seconds remaining)"
    sleep 5
    timeout=$((timeout - 5))
  done

  echo "❌ MeshSync never connected to the broker within ${timeout_start}s."
  echo "--- broker connz:"
  printf '%s\n' "$connz" | head -40
  echo "--- meshsync logs:"
  kubectl --namespace "$OPERATOR_NAMESPACE" logs deployment/meshery-meshsync --tail=50 || true
  kill $pf_pid 2>/dev/null || true
  exit 1
}

# MeshSync runs under its own read-only ServiceAccount (MESHSYNC_SERVICE_ACCOUNT
# on the operator; config/manager/meshsync_service_account.yaml bound to
# config/rbac/meshsync_workload_role.yaml), not the operator's least-privilege
# one, which cannot read most of what MeshSync watches. Assert the identity, the
# RBAC boundary in both directions, and that the API server is not refusing
# MeshSync - the "forbidden" flood this ServiceAccount exists to end.
assert_meshsync_rbac() {
  echo "🔍 Asserting MeshSync's ServiceAccount and RBAC boundary..."
  local ns="$OPERATOR_NAMESPACE"
  local meshsync_sa="system:serviceaccount:$ns:meshery-meshsync"
  local operator_sa="system:serviceaccount:$ns:meshery-operator"

  local sa
  sa=$(kubectl --namespace "$ns" get deployment/meshery-meshsync -o jsonpath='{.spec.template.spec.serviceAccountName}')
  if [ "$sa" != "meshery-meshsync" ]; then
    echo "❌ MeshSync runs under ServiceAccount '$sa', want meshery-meshsync"
    exit 1
  fi

  # Reads MeshSync needs, including cluster-scoped kinds and CRDs (the operator
  # role grants none of these), and pods/log for log streaming.
  local allowed=(
    "list nodes"
    "watch persistentvolumes"
    "list storageclasses.storage.k8s.io"
    "watch customresourcedefinitions.apiextensions.k8s.io"
    "list clusterroles.rbac.authorization.k8s.io"
    "get pods --subresource=log"
  )
  # Read-only: no writes anywhere, and no interactive exec unless opted in.
  local denied=(
    "create pods"
    "delete deployments.apps"
    "patch meshsyncs.meshery.io"
    "create pods --subresource=exec"
  )
  local check
  for check in "${allowed[@]}"; do
    # shellcheck disable=SC2086 # each check is a verb + resource (+ flag) word list
    if ! kubectl auth can-i $check --all-namespaces --as="$meshsync_sa" --quiet; then
      echo "❌ meshery-meshsync must be allowed to: $check"
      exit 1
    fi
  done
  for check in "${denied[@]}"; do
    # shellcheck disable=SC2086
    if kubectl auth can-i $check --all-namespaces --as="$meshsync_sa" --quiet; then
      echo "❌ meshery-meshsync must NOT be allowed to: $check"
      exit 1
    fi
  done
  # The operator keeps its least-privilege role: MeshSync's reads did not leak
  # into it.
  if kubectl auth can-i list nodes --as="$operator_sa" --quiet; then
    echo "❌ meshery-operator must stay least-privilege, but it can list nodes"
    exit 1
  fi

  # Capture the logs first and require that read to succeed: a failed
  # `kubectl logs` piped straight into grep would leave `forbidden` at 0
  # and pass the assertion without reading any logs.
  local logs
  if ! logs=$(kubectl --namespace "$ns" logs deployment/meshery-meshsync --tail=-1); then
    echo "❌ could not read MeshSync logs"
    exit 1
  fi
  local forbidden
  forbidden=$(printf '%s\n' "$logs" | grep -ci 'forbidden' || true)
  if [ "${forbidden:-0}" -gt 0 ]; then
    echo "❌ MeshSync logged $forbidden 'forbidden' lines:"
    printf '%s\n' "$logs" | grep -i 'forbidden' | head -10
    exit 1
  fi
  echo "✅ MeshSync runs as meshery-meshsync with read-only cluster access and no forbidden errors"
}

assert_resources() {
  echo "🔍 Asserting operator functionality..."

  echo "Verifying sample CRs exist (setup must have applied them)..."
  kubectl --namespace "$OPERATOR_NAMESPACE" get broker meshery-broker >/dev/null
  kubectl --namespace "$OPERATOR_NAMESPACE" get meshsync meshery-meshsync >/dev/null

  assert_resources_meshsync
  assert_resources_broker
  assert_resources_cr_broker_status
  assert_meshsync_broker_url
  assert_meshsync_broker_connectivity
  assert_meshsync_rbac
  assert_conversion_webhook
  assert_networking_reconfiguration
  assert_loadbalancer_reconfiguration
  assert_leader_election
  assert_cr_deletion_cleanup
  if [ "${BROKER_UPGRADE_FIXTURE:-0}" = "1" ]; then
    assert_legacy_broker_cleanup
  fi

  echo "✅ All components (operator, meshsync, broker) are deployed and ready!"
  echo "✅ Operator functionality assertion completed successfully!"
}

# Seed the verified pre-chart naming/ownership, including an obsolete public
# Service. The replacement must keep working while these children are pruned.
seed_legacy_broker_resources() {
  local broker_uid
  broker_uid=$(kubectl --namespace "$OPERATOR_NAMESPACE" get broker meshery-broker -o jsonpath='{.metadata.uid}')
  kubectl --namespace "$OPERATOR_NAMESPACE" apply -f - <<EOF
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: meshery-broker
  labels: {app: meshery, component: broker}
  ownerReferences:
  - {apiVersion: meshery.io/v1alpha1, kind: Broker, name: meshery-broker, uid: "$broker_uid", controller: true}
spec:
  replicas: 1
  serviceName: meshery-broker
  selector:
    matchLabels: {app: meshery, component: broker}
  template:
    metadata:
      labels: {app: meshery, component: broker}
    spec:
      containers:
      - {name: nats, image: "nats:2.8.2-alpine3.15"}
---
apiVersion: v1
kind: Service
metadata:
  name: meshery-broker
  labels: {app: meshery, component: broker}
  ownerReferences:
  - {apiVersion: meshery.io/v1alpha1, kind: Broker, name: meshery-broker, uid: "$broker_uid", controller: true}
spec:
  type: LoadBalancer
  selector: {app: meshery, component: broker}
  ports:
  - {name: client, port: 4222}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: legacy-broker-preserve
  labels: {app: meshery, component: broker}
  ownerReferences:
  - {apiVersion: meshery.io/v1alpha1, kind: Broker, name: meshery-broker, uid: "$broker_uid", controller: true}
data: {preserve: "outside the cleanup scope"}
EOF
}

assert_legacy_broker_cleanup() {
  kubectl --namespace "$OPERATOR_NAMESPACE" wait --for=delete --timeout=180s statefulset/meshery-broker service/meshery-broker
  kubectl --namespace "$OPERATOR_NAMESPACE" get statefulset/meshery-nats service/meshery-nats configmap/legacy-broker-preserve
  # Recheck connectivity after cleanup, rather than only before deletion.
  assert_meshsync_broker_connectivity
  local events
  events=$(kubectl --namespace "$OPERATOR_NAMESPACE" get events --field-selector reason=ObsoleteBrokerResourceCleanup -o name)
  if [ -z "$events" ]; then
    echo "No cleanup event was recorded"
    exit 1
  fi
  echo "Legacy broker resources removed; current broker, consumer and ConfigMap preserved"
}

setup() {
  check_dependencies
  echo "🔧 Setting up..."

  # Pin the Kubernetes version in CI by exporting KIND_NODE_IMAGE to a
  # kindest/node digest/tag (e.g. kindest/node:v1.34.0). Left empty here so the
  # script uses the kind binary's default node image for the installed kind
  # version; CI sets it explicitly so cluster versions don't drift between runs.
  # REUSE_CLUSTER=1 keeps an existing cluster for fast local iteration: images
  # are re-loaded and the operator re-deployed, but the ~1 min cluster create
  # and the cert-manager install are skipped on subsequent runs.
  if kind get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
    if [ "${REUSE_CLUSTER:-0}" = "1" ]; then
      echo "♻️  Reusing existing KinD cluster $CLUSTER_NAME"
      kubectl config use-context "kind-$CLUSTER_NAME"
    else
      echo "❌ Cluster $CLUSTER_NAME already exists. Delete it (main.sh cleanup) or set REUSE_CLUSTER=1."
      exit 1
    fi
  else
    echo "Creating KinD cluster..."
    if [ -n "${KIND_NODE_IMAGE:-}" ]; then
      echo "Using pinned node image: $KIND_NODE_IMAGE"
      kind create cluster --name "$CLUSTER_NAME" --image "$KIND_NODE_IMAGE"
    else
      kind create cluster --name "$CLUSTER_NAME"
    fi
  fi

  echo "Loading operator image into KinD cluster..."
  build_operator_image
  kind load docker-image "$OPERATOR_IMAGE" --name "$CLUSTER_NAME"

  # Pre-load the workload images the operator deploys so the readiness asserts
  # are not gated on first-time image pulls on the kind node. On a 2-vCPU CI
  # runner those pulls otherwise compete for CPU/IO with meshsync's initial
  # cluster sync, starving the (exec) readiness probe and pushing readiness
  # well past the budget. Pulling here (on the runner, warm network) and
  # side-loading into kind removes that contention and makes startup
  # deterministic.
  #
  # Both tags are READ FROM SOURCE rather than duplicated here: the MeshSync
  # default from pkg/meshsync/resources.go and the NATS images from the
  # vendored chart render. A hardcoded copy silently rots the moment either pin
  # moves - the pre-load then side-loads the wrong tag, every workload pulls at
  # runtime, and the contention this whole step exists to remove comes back
  # without any test failing to say so.
  #
  # MESHSYNC_VERSION overrides the MeshSync image tag (spec.version on the CR).
  # Point it at a locally built meshery/meshsync:<tag> to test cross-repo
  # changes end-to-end before they are published.
  MESHSYNC_DEFAULT=$(sed -n 's/.*defaultMeshSyncVersion = "\(.*\)".*/\1/p' \
    "$PROJECT_ROOT/pkg/meshsync/resources.go")
  if [ -z "$MESHSYNC_DEFAULT" ]; then
    echo "❌ could not read defaultMeshSyncVersion from pkg/meshsync/resources.go"
    exit 1
  fi
  # Preload the tag the operator will ACTUALLY request, not the raw override.
  # pkg/utils.NormalizeImageTag strips a leading "v" from an otherwise-semver
  # spec.version, so MESHSYNC_VERSION=v1.0.3 makes the Deployment request
  # meshery/meshsync:1.0.3. Preloading the raw "v1.0.3" would side-load an image
  # the cluster never asks for and leave the real one to a runtime pull - the
  # silent miss this whole preload step exists to avoid. Mirror that one rule.
  MESHSYNC_TAG="${MESHSYNC_VERSION:-$MESHSYNC_DEFAULT}"
  case "$MESHSYNC_TAG" in
    v[0-9]*) MESHSYNC_TAG="${MESHSYNC_TAG#v}" ;;
  esac
  # Both images, when they differ: the sample CR is applied before
  # spec.version is patched (the patch needs the CR to exist), so the operator
  # reconciles the DEFAULT image first and only then rolls to the override.
  # Preloading just the override would leave that first rollout pulling at
  # runtime.
  MESHSYNC_IMAGES="meshery/meshsync:$MESHSYNC_TAG"
  if [ "$MESHSYNC_TAG" != "$MESHSYNC_DEFAULT" ]; then
    MESHSYNC_IMAGES="$MESHSYNC_IMAGES
meshery/meshsync:$MESHSYNC_DEFAULT"
  fi
  # The rendered chart lists the NATS server and config-reloader images.
  NATS_IMAGES=$(sed -n 's/^ *image: \(.*\)$/\1/p' \
    "$PROJECT_ROOT/pkg/broker/manifests/nats.gen.yaml" | sort -u)
  if [ -z "$NATS_IMAGES" ]; then
    echo "❌ could not read any image from pkg/broker/manifests/nats.gen.yaml"
    exit 1
  fi
  echo "Pre-loading workload images into KinD cluster..."
  # Both lists are intentionally unquoted: they are newline-separated and must
  # word-split into one loop iteration per image.
  for img in \
    $MESHSYNC_IMAGES \
    $NATS_IMAGES; do
    # A locally built image (e.g. a cross-repo meshsync build) is used as-is;
    # only pull what is not already present.
    if docker image inspect "$img" >/dev/null 2>&1 || docker pull "$img"; then
      kind load docker-image "$img" --name "$CLUSTER_NAME" || echo "⚠️  failed to side-load $img (will pull at runtime)"
    else
      echo "⚠️  failed to pull $img (will pull at runtime)"
    fi
  done

  echo "Creating $OPERATOR_NAMESPACE namespace..."
  kubectl create namespace "$OPERATOR_NAMESPACE" || true

  # cert-manager is required: config/default deploys a self-signed Issuer +
  # Certificate for the conversion webhook's serving cert, and cert-manager's
  # ca-injector populates the caBundle in the CRDs' conversion config.
  # Pinned for deterministic CI; override via CERT_MANAGER_VERSION to test newer
  # releases.
  CERT_MANAGER_VERSION="${CERT_MANAGER_VERSION:-v1.20.3}"
  echo "Installing cert-manager ${CERT_MANAGER_VERSION} (for the v1alpha1<->v1alpha2 conversion webhook)..."
  kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/${CERT_MANAGER_VERSION}/cert-manager.yaml"
  kubectl -n cert-manager rollout status deploy/cert-manager --timeout=300s
  kubectl -n cert-manager rollout status deploy/cert-manager-webhook --timeout=300s
  kubectl -n cert-manager rollout status deploy/cert-manager-cainjector --timeout=180s

  echo "Installing operator CRDs..."
  cd "$PROJECT_ROOT"
  make install

  echo "Deploying operator to cluster..."
  cd "$PROJECT_ROOT"
  
  # Create temporary config directory
  TEMP_CONFIG_DIR=$(mktemp -d)
  cp -r config/* "$TEMP_CONFIG_DIR/"
  
  # Set the image in temporary config
  echo "Setting operator image to: $OPERATOR_IMAGE"
  cd "$TEMP_CONFIG_DIR/manager" 
  "$KUSTOMIZE" edit set image meshery/meshery-operator="$OPERATOR_IMAGE"
  
  # Set imagePullPolicy to Never for integration tests (image is loaded into
  # kind cluster). Match on the key, not on a specific value: the committed
  # policy is IfNotPresent now that the image is pinned, and a value-specific
  # substitution would silently stop firing whenever that changes.
  # Use a portable in-place edit: GNU sed accepts a bare `-i`, but BSD/macOS sed
  # requires an explicit backup suffix, so pass one and delete the backup.
  sed -i.bak 's/imagePullPolicy: .*/imagePullPolicy: Never/' manager.yaml && rm -f manager.yaml.bak
  if ! grep -q 'imagePullPolicy: Never' manager.yaml; then
    echo "❌ failed to force imagePullPolicy: Never in the temporary manager.yaml"
    exit 1
  fi
  
  cd "$PROJECT_ROOT"
  
  # Build and deploy using temporary config
  make manifests kustomize
  "$KUSTOMIZE" build "$TEMP_CONFIG_DIR/default" | kubectl apply -f -
  
  # Clean up temporary directory
  rm -rf "$TEMP_CONFIG_DIR"

  # On a reused cluster the freshly kind-loaded image has the same tag as the
  # running pod (pullPolicy: Never), so force a restart to pick it up.
  if [ "${REUSE_CLUSTER:-0}" = "1" ]; then
    kubectl --namespace "$OPERATOR_NAMESPACE" rollout restart deployment/meshery-operator 2>/dev/null || true
    kubectl --namespace "$OPERATOR_NAMESPACE" rollout restart deployment/meshery-meshsync 2>/dev/null || true
  fi

  # The operator pod serves the CRD conversion webhook, so it must be Ready
  # BEFORE any v1alpha1 CR can be applied — otherwise the apiserver's /convert
  # call is refused and the apply fails. Roll out first, then apply with
  # retries (cert-manager's caBundle injection can lag a few seconds behind
  # pod readiness).
  echo "Waiting for operator (conversion webhook backend) to be ready..."
  kubectl --namespace "$OPERATOR_NAMESPACE" rollout status deployment/meshery-operator --timeout=300s

  echo "Applying test resources using existing samples..."
  applied=0
  for attempt in $(seq 1 24); do
    if kubectl --namespace "$OPERATOR_NAMESPACE" apply -f "$PROJECT_ROOT/config/samples/meshery_v1alpha1_broker.yaml" \
      && kubectl --namespace "$OPERATOR_NAMESPACE" apply -f "$PROJECT_ROOT/config/samples/meshery_v1alpha1_meshsync.yaml"; then
      applied=1
      break
    fi
    echo "Conversion webhook not serving yet (attempt $attempt/24); retrying in 5s..."
    sleep 5
  done
  if [ "$applied" != "1" ]; then
    echo "❌ Could not apply sample CRs: the conversion webhook never became reachable"
    kubectl --namespace "$OPERATOR_NAMESPACE" get pods
    kubectl --namespace "$OPERATOR_NAMESPACE" logs deployment/meshery-operator --tail=50 || true
    exit 1
  fi

  if [ -n "${MESHSYNC_VERSION:-}" ]; then
    echo "Pinning MeshSync CR to spec.version=$MESHSYNC_VERSION..."
    kubectl --namespace "$OPERATOR_NAMESPACE" patch meshsync meshery-meshsync --type=merge \
      -p "{\"spec\":{\"version\":\"$MESHSYNC_VERSION\"}}"
  fi

  if [ "${BROKER_UPGRADE_FIXTURE:-0}" = "1" ]; then
    seed_legacy_broker_resources
  fi

  echo "Describing operator pod to verify image..."
  kubectl --namespace "$OPERATOR_NAMESPACE" describe pod -l app=meshery,component=operator
  
  echo "✅ Setup completed - operator deployed and CRs applied"

  echo "Outputting cluster resources..."
  echo "--- Operator namespace resources ---"
  kubectl --namespace "$OPERATOR_NAMESPACE" get all
  echo "--- Custom Resources ---"
  kubectl --namespace "$OPERATOR_NAMESPACE" get brokers,meshsyncs
}

assert_namespace_deletion() {
  local ctx="kind-$CLUSTER_NAME"
  # Stop the controller with both resources present to reproduce the teardown race.
  kubectl --context "$ctx" -n "$OPERATOR_NAMESPACE" get broker meshery-broker
  kubectl --context "$ctx" -n "$OPERATOR_NAMESPACE" get meshsync meshery-meshsync
  kubectl --context "$ctx" -n "$OPERATOR_NAMESPACE" scale deploy/meshery-operator --replicas=0
  # A pod may already be gone by the first poll. An empty list means success.
  local pods deadline=$((SECONDS + 90))
  while true; do
    pods=$(kubectl --context "$ctx" -n "$OPERATOR_NAMESPACE" --request-timeout=10s \
      get pods -l app=meshery,component=operator -o name) || return 1
    [[ -z "$pods" ]] && break
    if (( SECONDS >= deadline )); then
      echo "Timed out waiting for operator pods to terminate: $pods" >&2
      return 1
    fi
    sleep 1
  done
  kubectl --context "$ctx" delete namespace "$OPERATOR_NAMESPACE" --timeout=120s
}

cleanup() {
  echo "🧹 Cleaning up..."

  echo "Deleting KinD cluster..."
  kind delete cluster --name "$CLUSTER_NAME"

  echo "Removing operator image..."
  docker rmi "$OPERATOR_IMAGE" || true
}

debug_output() {
  echo "=== Nodes (runtime & kernel versions) ==="
  kubectl get nodes -o wide 2>&1 || true
  echo "=== Pods in $OPERATOR_NAMESPACE namespace ==="
  kubectl get pods -n "$OPERATOR_NAMESPACE" || true
  echo "=== Deployment status ==="
  kubectl get deployment meshery-operator -n "$OPERATOR_NAMESPACE" || true
  echo "=== ReplicaSet status ==="
  kubectl get replicaset -n "$OPERATOR_NAMESPACE" || true
  echo "=== Pod describe ==="
  kubectl describe pods -n "$OPERATOR_NAMESPACE" || true
  echo "=== Broker effective seccomp & container termination state ==="
  kubectl get pod meshery-nats-0 -n "$OPERATOR_NAMESPACE" \
    -o jsonpath='{range .spec}{"podSecurityContext="}{.securityContext}{"\n"}{end}{range .spec.containers[*]}{"container="}{.name}{" securityContext="}{.securityContext}{"\n"}{end}{range .status.containerStatuses[*]}{"status="}{.name}{" restarts="}{.restartCount}{" state="}{.state}{" lastState="}{.lastState}{"\n"}{end}' 2>&1 || true
  echo "=== Operator logs ==="
  kubectl logs deployment/meshery-operator -n "$OPERATOR_NAMESPACE" --tail=100 || true

  # Workload container logs, including the previous instance for anything
  # crash-looping: a CrashLoopBackOff without its container's stderr is
  # undebuggable from CI artifacts alone.
  for c in nats reloader; do
    echo "=== Broker container '$c' logs (current) ==="
    kubectl logs meshery-nats-0 -c "$c" -n "$OPERATOR_NAMESPACE" --tail=50 2>&1 || true
    echo "=== Broker container '$c' logs (previous instance) ==="
    kubectl logs meshery-nats-0 -c "$c" -n "$OPERATOR_NAMESPACE" --previous --tail=50 2>&1 || true
  done
  echo "=== MeshSync logs (current) ==="
  kubectl logs deployment/meshery-meshsync -n "$OPERATOR_NAMESPACE" --tail=50 2>&1 || true
  echo "=== MeshSync logs (previous instance) ==="
  kubectl logs deployment/meshery-meshsync -n "$OPERATOR_NAMESPACE" --previous --tail=50 2>&1 || true
  echo "=== Warning events (most recent last) ==="
  kubectl get events -n "$OPERATOR_NAMESPACE" --field-selector type=Warning --sort-by=.lastTimestamp 2>&1 | tail -20 || true
}

print_help() {
  echo "Usage: $0 {check_dependencies|setup|assert|assert-namespace-deletion|cleanup|debug|help}"
}

# Main dispatcher
case "$1" in
  check_dependencies)
    check_dependencies
    ;;
  setup)
    setup
    ;;
  assert)
    assert_resources
    ;;
  assert-namespace-deletion)
    assert_namespace_deletion
    ;;
  cleanup)
    cleanup
    ;;
  debug)
    debug_output
    ;;
  help)
    print_help
    ;;
  *)
    echo "❌ Unknown command: $1"
    print_help
    exit 1
    ;;
esac
