# kube-agents on Agent Executor (AX) and Agent Substrate (ATE)

This quickstart runs `kube-agents` on stock [Agent Executor (AX)](https://github.com/google/ax) and [Agent Substrate (ATE)](https://github.com/agent-substrate/substrate) from branch `feat/ax-ate-prototype`.

## Overview

This prototype runs each agent inside a single-container `core-agent` AX `Task` (`ax-kube-agent`) with zero patches to stock `google/ax` or `agent-substrate/substrate`.

Key capabilities on this branch:

- **Out-of-sandbox control plane**: Orchestration, conversation history, and turn-scoped grants stay in `kubeagents-system` outside the sandbox.
- **Zero-secret sandboxes**: ATE injects OIDC `Actor` JWTs for `kube-proxy` and `credential-proxy`, and injects inference keys via `ate-secret://`.
- **Declarative backend selection**: `PlatformAgent` supports `spec.executionBackend: ax` and `spec.ax` overrides.
- **Session and profile AX runners**: The operator wires `/session` turns (`A2A_SESSION_EXECUTOR=ax`) and `AgentProfile` tasks (`A2A_DISPATCHER_EXECUTOR=ax`) to AX.
- **Gateway drift reconciliation**: The operator detects `Gateway` hash drift (`AXGatewayDrifted`), recreates idle tasks, and drains active tasks safely.

### Responsibility Split

| Layer | Provided By | Role |
| --- | --- | --- |
| Sandbox runtime & snapshots | Stock ATE (`agent-substrate/substrate`) | Runs gVisor `Actors`, suspends/resumes rootfs snapshots, and enforces egress allowlists. |
| Task & Gateway API | Stock AX (`google/ax`) | Manages `Task` lifecycle, `Gateway` rules, and `ActorTemplate` definitions. |
| Control plane & security proxies | `kube-agents` (`kubeagents-system`) | Runs `k8s-operator`, `a2a-gateway`, `a2a-dispatcher`, `hermes-bridge`, `kube-proxy`, and `credential-proxy`. |
| Agent execution image | `kube-agents` (`ax-kube-agent`) | Runs `core-agent-harness` and proxy-routed `kubectl`, `gcloud`, and VCS CLIs. |

## Prerequisites

Prepare the following components before you start:

- A GKE cluster (1.37+ for `PodCertificate` and `ClusterTrustBundle`) with a gVisor node pool tainted `sandbox.gke.io/runtime=gvisor:NoSchedule`.
- Stock `agent-substrate/substrate` (`v1.1.0-rc.1+`), which provides `--egress-upstream-ca-bundle-configmap` and worker egress `NetworkPolicy` (`agent-substrate/substrate#4364`).
- Stock `google/ax` (`v0.4.0+`) and the `ax` CLI.
- An Artifact Registry repository (`<ARTIFACT_REGISTRY>`) readable by both GKE nodes and `atelet`.

## Step 1 — Configure ATE for `kube-agents` Proxies

1. Build a combined CA bundle that appends the `servicedns.podcert.ate.dev/identity` trust bundle to standard public roots, and store it in `ate-system`:

   ```bash
   kubectl --context="<KUBE_CONTEXT>" get clustertrustbundle \
     -l podcert.ate.dev/canarying=live \
     -o jsonpath='{.items[?(@.spec.signerName=="servicedns.podcert.ate.dev/identity")].spec.trustBundle}' \
     > servicedns-ca.pem

   cat /etc/ssl/certs/ca-certificates.crt servicedns-ca.pem > ca-bundle.pem

   kubectl --context="<KUBE_CONTEXT>" -n ate-system create configmap egress-upstream-ca-bundle \
     --from-file=ca-bundle.pem=ca-bundle.pem \
     --dry-run=client -o yaml | kubectl --context="<KUBE_CONTEXT>" apply -f -
   ```

2. Pass `--egress-upstream-ca-bundle-configmap=egress-upstream-ca-bundle` when you run `ate-setup` so `atenet-egress` trusts `kube-proxy` and `credential-proxy` TLS certificates.

3. Allow the `a2a-gateway` and `a2a-dispatcher` SPIFFE identities on `ate-system/deploy/atenet-router`, and raise `--route-timeout` to `30m` for long agent turns:

   ```bash
   # Add these flags to ate-system/deploy/atenet-router:
   #   --allowed-client-spiffe-id=spiffe://cluster.local/ns/kubeagents-system/sa/platform-agent-a2a-gateway
   #   --allowed-client-spiffe-id=spiffe://cluster.local/ns/kubeagents-system/sa/platform-agent-a2a-dispatcher
   #   --route-timeout=30m
   ```

4. Grant `k8s-credential-provider` access to labeled inference Secrets in `kubeagents-system` via `ate-system/ConfigMap/k8s-credential-provider-namespace-policy`:

   ```yaml
   apiVersion: v1
   kind: ConfigMap
   metadata:
     name: k8s-credential-provider-namespace-policy
     namespace: ate-system
   data:
     policy.yaml: |
       namespaces:
         kubeagents-system:
           atespaces:
             - default
           labelSelector:
             matchLabels:
               ax.io/credential: "true"
   ```

5. Add the gVisor taint toleration to `ate-system/ds/atelet` if your `gvisor-pool` nodes carry `sandbox.gke.io/runtime=gvisor:NoSchedule` (re-apply this patch after `ate-setup` upgrades):

   ```bash
   kubectl --context="<KUBE_CONTEXT>" -n ate-system patch ds atelet --type=json \
     -p='[{"op":"add","path":"/spec/template/spec/tolerations/-","value":{"key":"sandbox.gke.io/runtime","operator":"Equal","value":"gvisor","effect":"NoSchedule"}}]'
   ```

6. If you run an ATE release older than `agent-substrate/substrate#4364`, apply [`worker-egress-netpol.yaml`](./worker-egress-netpol.yaml) to restrict `gvisor-pool` worker egress.

## Step 2 — Build and Push `kube-agents` Images

Set your registry and tag, then build and push `ax-kube-agent` and the control-plane images from the repository root:

```bash
export REGISTRY="<ARTIFACT_REGISTRY>"
export TAG="ax-proto-$(git rev-parse --short HEAD)"

# 1. Single-container AX agent image (set SANDBOX_IMAGE to your agent-sandbox base image)
docker build -f deploy/ax/Dockerfile.kube-agent --target agent \
  --build-arg SANDBOX_IMAGE="${REGISTRY}/agent-sandbox:${TAG}" \
  -t "${REGISTRY}/ax-kube-agent:${TAG}" .

# 2. Control-plane and proxy images
docker build -f k8s-operator/Dockerfile -t "${REGISTRY}/k8s-operator:${TAG}" k8s-operator
docker build -f a2a/Dockerfile.gateway -t "${REGISTRY}/a2a-gateway:${TAG}" a2a
docker build -f a2a/Dockerfile.dispatcher -t "${REGISTRY}/a2a-dispatcher:${TAG}" a2a
docker build -f a2a/Dockerfile.hermes-bridge -t "${REGISTRY}/hermes-bridge:${TAG}" a2a
docker build -f a2a/Dockerfile.authcallout -t "${REGISTRY}/a2a-authcallout:${TAG}" a2a
docker build -f deploy/kube-proxy/Dockerfile -t "${REGISTRY}/kube-proxy:${TAG}" .
docker build -f deploy/docker/Dockerfile --target credential-proxy \
  -t "${REGISTRY}/credential-proxy:${TAG}" .

for img in ax-kube-agent k8s-operator a2a-gateway a2a-dispatcher hermes-bridge a2a-authcallout kube-proxy credential-proxy; do
  docker push "${REGISTRY}/${img}:${TAG}"
done
```

## Step 3 — Enable AX Mode on `PlatformAgent`

1. Apply the updated `PlatformAgent` CRD:

   ```bash
   kubectl --context="<KUBE_CONTEXT>" apply -f \
     k8s-operator/config/crd/bases/kubeagents.x-k8s.io_platformagents.yaml
   ```

2. Set the AX environment variables on the `k8s-operator` Deployment:

   ```bash
   kubectl --context="<KUBE_CONTEXT>" -n kubeagents-system set env deploy/kubeagents-controller-manager \
     AX_ENABLED=true \
     AX_SERVER_ADDR=ax-server.ax-system.svc.cluster.local:8080 \
     ATENET_ROUTER_ADDR=atenet-router.ate-system.svc.cluster.local:443 \
     AX_AGENT_IMAGE="${REGISTRY}/ax-kube-agent:${TAG}"
   ```

   When `AX_ENABLED=true` and `spec.executionBackend` is `ax` (or omitted), the operator automatically configures `A2A_SESSION_EXECUTOR=ax` on `a2a-gateway` and `A2A_DISPATCHER_EXECUTOR=ax` on `a2a-dispatcher`.

3. Enable AX mode on your `PlatformAgent` resource:

   ```yaml
   apiVersion: kubeagents.x-k8s.io/v1alpha1
   kind: PlatformAgent
   metadata:
     name: platform-agent
     namespace: kubeagents-system
   spec:
     executionBackend: ax
     ax:
       atespace: default
       agentGatewayName: kube-agents-agent-gw
       taskMode: session
       sessionTTL: 24h
       inferenceCredentialURI: ate-secret://k8s.io/default/kubeagents-system/platform-agent-inference-key-agent/api-key
       taskCPU: 500m
       taskMemory: 1Gi
     harness:
       projectId: <PROJECT_ID>
       clusterName: <CLUSTER_NAME>
       location: <REGION>
   ```

## Step 4 — Verify and Try It Out

1. List AX tasks in the `default` atespace:

   ```bash
   ax get tasks --context="<KUBE_CONTEXT>"
   ```

2. Send a standard turn and a `/session` turn through your configured chat or A2A client. Confirm that the task runs and returns to `Suspended` after the turn finishes.

3. Verify fail-closed proxy enforcement when no turn is active (requires `spec.debug: true` on the task):

   ```bash
   ax ssh platform-agent --context="<KUBE_CONTEXT>" -- \
     kubectl get namespaces
   # Expected: HTTP 403 Forbidden (no active turn grant)
   ```

4. Trigger an `AgentProfile` task to verify ephemeral AX task creation and teardown through `a2a-dispatcher`.

### Additional Tools in This Directory

- [`dogfood-250-clusters/`](./dogfood-250-clusters/): Scale scripts that register and verify 250 Cluster Agent AX tasks on a shared gVisor worker pool.
- [`demo-status-board/`](./demo-status-board/): Read-only local web dashboard that streams live AX fleet, worker pool, and proxy status.

## Known Caveats and Upstream Dependencies

- **Multi-turn steering and auto-suspend**: Native AX multi-turn ingress steering and idle/completion auto-suspend are tracked in [google/ax#692](https://github.com/google/ax/issues/692) and [google/ax#420](https://github.com/google/ax/issues/420); this prototype manages turn execution and suspend/resume from `kubeagents-system`.
- **Worker saturation queueing**: `ResumeActor` returns `ResourceExhausted` when all gVisor workers are full; upstream queueing is tracked in [google/ax#568](https://github.com/google/ax/issues/568) and [agent-substrate/substrate#2059](https://github.com/agent-substrate/substrate/issues/2059).
- **Per-Task telemetry and per-origin private CA trust**: Substrate egress currently uses a cluster-wide upstream CA bundle rather than per-origin trust ([agent-substrate/substrate#3648](https://github.com/agent-substrate/substrate/issues/3648)), and per-actor Prometheus labels are not yet exported.
