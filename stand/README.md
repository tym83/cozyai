# cozyai test stand

The stand runs on the shared workshop cluster (`admin@workshop`, Cozystack 1.7.1, Talos) and implements section 12.1 of the design: one provider tenant, two customer tenants with their own ComputePlanes, simulated GPUs inside those ComputePlanes, and the platform database. Everything on the stand is declared in `stand/manifests` and applied by `stand/up.sh`, so the stand can be rebuilt from this directory alone.

## What exists

| Object | Where | Purpose |
|---|---|---|
| Tenant `aiprov` | `tenant-root` → namespace `tenant-aiprov` | provider tenant: platform data, public model endpoints |
| Tenants `aicust1`, `aicust2` | `tenant-root` → `tenant-aicust1`, `tenant-aicust2` | GPU-cloud customers, `computeplane: true` |
| ComputePlane `computeplane` | each customer namespace | Kamaji control plane plus pool `gpu` of two KubeVirt workers (8 vCPU, 6Gi, role `ingress-nginx`) |
| fake-gpu-operator 0.2.1 | inside each ComputePlane, namespace `gpu-operator` | 4 × `nvidia.com/gpu` per node, product `NVIDIA-H100-80GB-HBM3`, 81559 MiB, fake `nvidia-smi` and DCGM metrics |
| Postgres `cozyai` | `tenant-aiprov` | platform database: 2 instances, one quorum-synchronous replica, `replicated` storage, 10Gi |
| Valkey `cozyai` | `tenant-aiprov` | rate-limit store: 2 replicas with Sentinel, `replicated` storage |
| Ingress `computeplane-wildcard` | each customer namespace | `http://*.<tenant>.workshop.aenix.io` → the ComputePlane's own ingress-nginx |

Quotas are caps that keep the stand from crowding out other workshop tenants: `aiprov` 32 CPU / 48Gi / 200Gi, customers 48 CPU / 40Gi / 200Gi each. Cozystack turns the `cpu` quota into `requests.cpu = cpu / 10` (the KubeVirt CPU allocation ratio), so a customer needs 48 to fit the control plane pods and two 8-vCPU workers. Storage counts the temporary import scratch volumes that appear while a worker disk is created, which roughly doubles the disk footprint during a rollout.

The base bootstrap manifest uses 6Gi workers. Platform acceptance applies `stand/platform/workload-capacity.yaml` to raise them to 12Gi: a 4Gi GPUPod does not fit alongside the runtime controllers on the original workers. This rolls the worker VMs; all four replacement workers were verified Ready. The 30Gi disks remain unchanged and cannot unpack the stock RunPod CUDA notebook image. See `platform/README.md` for the deployment overlay.

## Bringing the stand up

```bash
stand/up.sh            # apply everything and wait for readiness
stand/up.sh --check    # the same, then run the GPU and public HTTP smoke checks
```

The script is idempotent. It expects `~/workshop.txt` with context `admin@workshop`; override with `MGMT_KUBECONFIG` and `MGMT_CONTEXT`. If a ComputePlane does not become Ready because the bootstrap-token Job ran out of retries during a slow API start, the script forces a reconcile of the HelmRelease and waits again.

## Access

Platform data, from the management cluster:

| What | Service | Secret |
|---|---|---|
| Postgres, read-write | `postgres-cozyai-rw.tenant-aiprov.svc:5432` | `postgres-cozyai-credentials` (key `cozyai` = password of user `cozyai`), CA in `postgres-cozyai-ca` |
| Postgres, read-only | `postgres-cozyai-ro.tenant-aiprov.svc:5432` | same |
| Valkey, master | `rfrm-valkey-cozyai.tenant-aiprov.svc:6379` | `valkey-cozyai-auth` (key `password`) |
| Valkey, Sentinel | `rfs-valkey-cozyai.tenant-aiprov.svc:26379` | same |

The database is `cozyai`, owned by user `cozyai`.

ComputePlanes: the admin kubeconfig is the Secret `computeplane-cluster-admin-kubeconfig` (key `super-admin.svc`) in the customer namespace. It points at the in-cluster address `computeplane-cluster.tenant-<customer>.svc:6443`, which is not reachable from a laptop, so `stand/cp-kubectl.sh` port-forwards the Kamaji API Service and rewrites the kubeconfig into `stand/.state/`:

```bash
stand/cp-kubectl.sh aicust1 get nodes -o custom-columns='NODE:.metadata.name,GPU:.status.allocatable.nvidia\.com/gpu'
```

## How the fake GPUs are installed

The operator is not installed on the management cluster. A Flux `HelmRelease` in the customer namespace installs it into the ComputePlane through `spec.kubeConfig`, which is how the platform controller will install its runtime set into workload clusters. Two details matter:

- The HelmRelease carries `sharding.fluxcd.io/key: tenants`. The unsharded Flux controller runs on the host network and cannot resolve the `*.svc` name in the kubeconfig; the tenant shard can. The shard operator rewrites the label to a concrete shard.
- The ComputePlane module does not forward custom node labels, so the simulated pool is selected by `kubernetes.io/os=linux`. Every ComputePlane node on the stand is therefore a GPU node.

Values are in `manifests/04-fake-gpu-operator.yaml`.

## Public addresses

`*.workshop.aenix.io` resolves at any depth to the root ingress, `95.217.172.133`, whose class is `tenant-root`. Applications on the management cluster are published there by an Ingress with `ingressClassName: tenant-root` and a per-host Let's Encrypt certificate (`cert-manager.io/cluster-issuer: letsencrypt-prod`), for example `console.cp.aepdev.workshop.aenix.io`.

A ComputePlane cannot get its own public address on this cluster. LoadBalancer Services of nested clusters are served by robotlb, which currently stays in `pending` because of the Hetzner Cloud API rate limit; every existing tenant-cluster LoadBalancer is pending as well. The stand therefore routes through the root ingress: the wildcard Ingress sends `*.<tenant>.workshop.aenix.io` to the KubeVirt mirror Service `computeplane-cluster-ingress-nginx`, and the ComputePlane's ingress-nginx (class `nginx`) routes by host. A pod port is published as `http://<pod>-<port>.<tenant>.workshop.aenix.io` with an Ingress inside the ComputePlane; `checks/ingress-smoke.yaml` does exactly that.

HTTPS on these names is not wired yet. The only ACME solver is HTTP-01, which cannot issue a wildcard certificate, and SSL passthrough on the root ingress did not route a wildcard host (the request ended in a 504 with the default certificate). The options are a DNS-01 solver for `workshop.aenix.io` with one wildcard certificate per customer on the root ingress, or one HTTP-01 certificate per published host, which runs into the Let's Encrypt limit of 50 certificates per week for `aenix.io`.

## Files

| File | Content |
|---|---|
| `manifests/01-tenants.yaml` | the three tenants with quotas |
| `manifests/02-computeplane-*.yaml` | ComputePlane shape per customer |
| `manifests/03-aiprov-data.yaml` | Postgres and Valkey `cozyai` |
| `manifests/04-fake-gpu-operator.yaml` | OCIRepository, values and HelmRelease per customer |
| `manifests/05-ingress-computeplanes.yaml` | wildcard HTTP entry per customer |
| `checks/gpu-smoke.yaml` | pod with one GPU that runs `nvidia-smi` |
| `checks/ingress-smoke.yaml` | echo server published at `ingress-smoke-8888.<tenant>.workshop.aenix.io` |
| `up.sh` | applies the manifests in order and waits; `--check` runs the checks |
| `cp-kubectl.sh` | kubectl against a ComputePlane through a port-forward |
