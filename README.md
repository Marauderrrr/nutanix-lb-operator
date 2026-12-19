# nutanix-lb-operator

A Kubernetes controller that implements `Service` `type: LoadBalancer` with
**Nutanix Flow Virtual Networking load balancers** (Flow Network Load
Balancer), instead of announcing VIPs from the cluster with Cilium ARP (L2) or
BGP.

For every Service it serves, the operator creates, updates and deletes Flow
load balancer sessions through the Prism Central v4 API
(`/api/networking/v4.x/config/load-balancer-sessions`) and writes the VIP to
`status.loadBalancer.ingress`.

```
client ──► Flow LB VIP (Nutanix, per-VPC gateway / AHV host)
              │ L4, 5-tuple hash, health-checked
              ▼
        node VM NICs : NodePort ──► Cilium / kube-proxy ──► pods
```

## What it does

| Kubernetes event | Nutanix action |
| --- | --- |
| LoadBalancer Service created | One LB session per Service port (TCP/UDP), VIP written to status |
| Port added / removed / changed | Session created / deleted / updated |
| Node added, removed, NotReady, labelled `node.kubernetes.io/exclude-from-external-load-balancers` | Target list updated on every session |
| Endpoints move (`externalTrafficPolicy: Local`) | Targets narrowed to nodes with ready endpoints |
| Annotations changed (health check, VIP, subnet, target mode…) | Session updated in place (VPC change → delete and recreate) |
| Service deleted, or `type`/`loadBalancerClass` changed away | All sessions deleted, status cleared, finalizer removed |
| Someone edits or deletes a session in Prism | Repaired on the next resync (default every 10 min) |

Sessions are found by metadata in their description
(`managed-by=nutanix-lb-operator;cluster=…;service=…;uid=…;port=…`), so the
operator keeps no local state and several clusters can share one Prism
Central (give each a unique `CLUSTER_NAME`).

## Requirements

- Prism Central with Flow Virtual Networking and the Flow load balancer
  feature (NCI Pro or Ultimate), and the networking v4 API (`v4.4` client is
  used).
- Cluster node VMs attached to a **VPC overlay subnet** (Flow LB works inside
  VPCs).
- Node ports enabled (the default; `allocateLoadBalancerNodePorts` must not be
  `false`). With Cilium kube-proxy replacement, NodePort is on by default.
- A Prism Central user allowed to manage load balancer sessions and read VMs,
  categories and tasks.
- Nodes mappable to VMs: a `nutanix://<vm-uuid>` providerID (set by the
  Nutanix cloud controller manager / NKP), or a `lb.nutanix.com/vm-uuid`
  annotation on the Node, or a node name equal to the VM name.

## Living next to Cilium

The operator only serves Services with `spec.loadBalancerClass:
nutanix.com/flow-lb`. Cilium LB IPAM ignores Services with a class it does not
own, so both can run side by side and you can migrate Service by Service:

```yaml
spec:
  type: LoadBalancer
  loadBalancerClass: nutanix.com/flow-lb
```

`loadBalancerClass` is immutable, so switching an existing Service means
recreating it. To make the operator the default for all LoadBalancer
Services, disable Cilium LB IPAM / L2 announcements / BGP service
advertisement and start the operator with `--handle-default-class`.

## Install with Helm

```sh
kubectl create namespace nutanix-lb-system
kubectl -n nutanix-lb-system create secret generic nutanix-lb-credentials \
  --from-literal=username=svc-k8s-lb --from-literal=password='…'

helm install nutanix-lb charts/nutanix-lb-operator -n nutanix-lb-system \
  --set clusterName=prod-k8s \
  --set prismCentral.host=pc.example.com \
  --set credentials.existingSecret=nutanix-lb-credentials \
  --set defaults.vpc=<vpc-uuid> \
  --set defaults.vipSubnet=<vip-subnet-uuid>
```

While the GHCR image is private, add a pull secret and pass
`--set imagePullSecrets[0].name=ghcr-pull`. See
[`charts/nutanix-lb-operator/values.yaml`](charts/nutanix-lb-operator/values.yaml)
for every option (health check defaults, category mode, CA bundle,
ServiceMonitor, PDB, resources, tolerations).

## Install with kustomize

```sh
kubectl create namespace nutanix-lb-system
kubectl -n nutanix-lb-system create secret generic nutanix-lb-credentials \
  --from-literal=username=svc-k8s-lb --from-literal=password='…'
# edit config/manager/manager.yaml (ConfigMap): CLUSTER_NAME, NUTANIX_ENDPOINT,
# NUTANIX_VPC, NUTANIX_VIP_SUBNET
kubectl apply -k config/default
kubectl apply -f config/samples/service.yaml
kubectl get svc web -w
```

The image is built by GitHub Actions and pushed to
`ghcr.io/marauderrrr/nutanix-lb-operator` on every push to `main` (the repo
is private, so the cluster needs an image pull secret for GHCR, or push the
image to your own registry with `make docker-build docker-push IMG=…`).

## Internal vs external load balancers

- **External**: set the VIP subnet to the VPC's external subnet. Traffic from
  outside the VPC hits the VIP on the VPC gateway and is DNAT'd to node NICs.
- **Internal**: set the VIP subnet to an overlay subnet in the VPC; the VIP is
  reachable only from inside the VPC.

Per Service: `lb.nutanix.com/vip-subnet: <uuid>`.

## Configuration

Operator flags (env var in brackets):

| Flag | Default | Meaning |
| --- | --- | --- |
| `--cluster-name` (`CLUSTER_NAME`) | `kubernetes` | Unique cluster name; prefixes session names |
| `--load-balancer-class` | `nutanix.com/flow-lb` | Class served |
| `--handle-default-class` | `false` | Also serve Services with no class |
| `--prism-central-host` (`NUTANIX_ENDPOINT`) | | Prism Central host |
| `--prism-central-port` (`NUTANIX_PORT`) | `9440` | |
| `--prism-central-insecure` (`NUTANIX_INSECURE`) | `false` | Skip TLS verification |
| `--prism-central-ca-file` (`NUTANIX_CA_FILE`) | | Extra CA bundle |
| `NUTANIX_USERNAME` / `NUTANIX_PASSWORD` | | Credentials (from a Secret) |
| `--default-vpc` (`NUTANIX_VPC`) | | VPC UUID |
| `--default-vip-subnet` (`NUTANIX_VIP_SUBNET`) | | VIP subnet UUID |
| `--default-target-subnet` (`NUTANIX_TARGET_SUBNET`) | | Which node NIC to target, by subnet |
| `--default-target-mode` | `nics` | `nics` or `category` |
| `--default-target-category` (`NUTANIX_TARGET_CATEGORY`) | | `key=value[,key=value]` |
| `--health-check-*` | Nutanix defaults | interval, timeout, healthy/unhealthy thresholds |
| `--resync-period` | `10m` | Drift correction interval |
| `--concurrency` | `4` | Parallel reconciles |

Service annotations (override the defaults):

| Annotation | Meaning |
| --- | --- |
| `lb.nutanix.com/vpc` | VPC UUID |
| `lb.nutanix.com/vip-subnet` | Subnet the VIP comes from (external → external LB, overlay → internal LB) |
| `lb.nutanix.com/vip` | Fixed VIP (also read from `spec.loadBalancerIP`) |
| `lb.nutanix.com/shared-vip` | `true` (default): all ports share one VIP. `false`: one VIP per port |
| `lb.nutanix.com/target-mode` | `nics` (default) or `category` |
| `lb.nutanix.com/target-category` | `key=value[,key=value]` for category mode |
| `lb.nutanix.com/target-subnet` | Pick node NICs in this subnet |
| `lb.nutanix.com/node-selector` | Label selector limiting which nodes are targets, e.g. `node-role.kubernetes.io/ingress=` |
| `lb.nutanix.com/health-check-interval` / `-timeout` / `-healthy-threshold` / `-unhealthy-threshold` | Health check tuning (seconds / counts) |

Node annotation: `lb.nutanix.com/vm-uuid: <uuid>` maps a node to its VM.

### Target modes

- **nics** (default): the operator lists each eligible node VM's NIC as a
  target on the Service's NodePort. It follows node readiness, exclusion
  labels, the node selector and, for `externalTrafficPolicy: Local`, the nodes
  that actually run ready endpoints.
- **category**: the session targets every VM with the given Nutanix
  categories (e.g. `KubernetesClusterName=prod`, which NKP/CAPX sets), and
  Nutanix adds and removes VMs itself. The operator does not filter by
  readiness or endpoints in this mode; health checks do.

## How a Service maps to sessions

A Flow LB session has one protocol and one target port, so each Service port
becomes one session named `k8s-<cluster>-<namespace>-<service>-<proto>-<port>`.
With `shared-vip: true` the first session gets a dynamic VIP and the others
are created with that same address as a static VIP, so the Service has one
external IP.

> **Verify on your Prism Central version** that several sessions may share a
> VIP. If Prism rejects it (you will see a `CreateFailed` event), set
> `lb.nutanix.com/shared-vip: "false"`: each port then gets its own VIP and
> `status.loadBalancer.ingress` lists every VIP with its ports.

## Observability

```sh
kubectl describe svc web          # events: Creating, Updating, VIPAssigned, TaskFailed, NodesSkipped…
kubectl -n nutanix-lb-system logs deploy/nutanix-lb-operator
```

Controller-runtime metrics are on `:8080/metrics`.

## Development

```sh
make test     # unit tests with a fake Nutanix API and a fake Kubernetes API
make build
```

Layout:

- `internal/nutanix` – thin wrapper over the official
  `ntnx-api-golang-clients` (networking, vmm, prism) plus an in-memory fake.
- `internal/controller` – the Service reconciler, desired-state builder and
  node → VM NIC resolution.
- `cmd/main.go` – flags and manager setup.

## Known limitations

- Tested against a fake API only so far; validate against a real Prism
  Central before production use.
- SCTP ports are ignored (Flow LB supports TCP and UDP).
- Floating IPs are not managed; use an external-subnet VIP for external
  access.
- Nutanix health checks probe the target (Node) port; with
  `externalTrafficPolicy: Local` in category mode, nodes without endpoints are
  removed only by failed health checks (TCP only).
