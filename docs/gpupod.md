# GPUPod controller

`internal/controller/gpupod.Setup` registers with the leader-elected platform
manager. It resolves the tenant through `workload.ClusterResolver`; there is no
management-cluster fallback, including for the provider tenant. Remote resources
use server-side apply with `cozyai-controller`. Remote status is polled every ten
seconds. Ready/Suspended conditions, observed generation and transition events
are recorded on the management GPUPod.

## Catalog and configuration

The Helm chart installs ConfigMap `cozyai-gpupod-templates` in the controller
namespace. Its `templates.yaml` key is a list of GPUPodTemplate **specs**, requiring
no additional catalog CRD. It contains PyTorch/Jupyter, ComfyUI, vLLM, Ollama and
base CUDA, with real OCI manifest digests (resolved without downloading layers).
Provider-owned, cluster-scoped `GPUPodTemplate` objects override matching id/version
entries. Duplicate CR identities are rejected. Versions are compared numerically
when parseable, otherwise lexically; publish numeric release versions for a
predictable latest selection. Deprecated versions are hidden from new selections.

An omitted version is resolved once and recorded in `status.template` **before**
creating a workload. Stop/start retains that version, even when deprecated. Keep
old catalog versions available and never modify their contents. Selecting an
explicit new version or another template rolls the Pod through the same stop/start
path. Selecting a custom image clears template attribution. Template command,
args, ports and environment provide defaults; pod values override them. Kubernetes
CRD defaults take precedence over optional template disk/mount defaults. Template
id/version labels are copied onto workload resources for metering; `+` in versions
is encoded as `_` and label versions are limited to 63 characters.

Configure the `gpupod` chart values (the manager has matching `--gpupod-*` flags):

| Value | Default | Meaning |
| --- | --- | --- |
| `catalogEnabled` | `true` | Install the built-in ConfigMap catalog |
| `proxyDomain` | empty | Required for HTTP exposure |
| `hostTemplate` | `{{.Name}}.{{.Domain}}` | Supports Name, Tenant and Domain |
| `ingressClass` | empty | Workload ingress controller class |
| `tlsSecret` | empty | Existing wildcard Secret in each workload namespace |
| `clusterIssuer` | empty | Alternatively, workload cert-manager ClusterIssuer |
| `sshImage` | pinned LinuxServer openssh-server | Optional SSH sidecar |

Name is `gpupod-<GPUPod UID>-<port>` to avoid collisions between tenants and object
lifetimes. Every HTTP port receives its own Service and TLS Ingress. HTTP exposure
fails clearly unless a TLS Secret or issuer is configured. Wildcard DNS must point
to the workload ingress. With cert-manager, enable certificate Secret owner
references for automatic cleanup of issued Secrets. Shared wildcard Secrets are
provider-owned and never deleted by this controller.

TCP ports receive individual `LoadBalancer` Services. Addresses appear in
`status.endpoints` after the workload load-balancer controller assigns them.
The workload must provide ingress, a load-balancer implementation and (when
selected) cert-manager. The controller's kubeconfig must permit namespaces, Pods,
Services, Ingresses, NetworkPolicies and ConfigMaps; PVCs are read for attachment.
Management access needs GPUPods/status/finalizers, GPUPodTemplates, GPUClasses,
NetworkVolumes, catalog ConfigMaps, kubeconfig Secrets and event creation.

## Compute, storage and access

GPUClass supplies the device-plugin resource and tolerations. A multi-GPU request
is one Pod, so all devices are placed on one node. CPU requests use no GPUs.
Interruptible Pods carry Kueue's managed/queue labels and admission scheduling
gate; the bootstrap task supplies Kueue and LocalQueue `cozyai`. Existing Pods are
not reapplied over Kueue's admission mutations. Spec changes or image drift cause
a replacement after the old Pod has disappeared, including its meter finalizer.

The container disk is an ephemeral-storage request/limit, not a PVC. A referenced
NetworkVolume must belong to the same tenant and resolved workload cluster. Its
PVC is mounted directly; a Pending claim is allowed for WaitForFirstConsumer.
Stop, replacement and deletion never delete the NetworkVolume or its PVC.
The meter admission service is consulted before every new billable Pod, including
restarts. An unavailable/unconfigured admission service cannot start a Pod.
Storage accounting belongs to the NetworkVolume/meter components.

User suspension and the meter's usage-suspended annotation both delete the Pod
and its exposure. Status remains Stopping while deletion or metering is pending,
then becomes Stopped. Resume recreates the Pod against the same PVC after admission.
Deletion of the management object waits for remote cleanup before releasing its
workload finalizer. A changed resolver placement fails closed until the original
cluster mapping is restored, avoiding orphaning an old workload.

Pods receive no ServiceAccount token or service-link environment. Secret env and
image-pull references name Secrets **already in the workload namespace**; management
Secrets are never copied. NetworkPolicy denies all egress and all ingress except
the explicitly exposed TCP ports. Providers add narrowly scoped policies for DNS,
model mirrors or other required destinations. Network isolation needs an enforcing
CNI. ComfyUI bootstrap needs explicitly permitted network destinations or a prepared
mirror/image; vLLM expects model files provisioned on the mounted volume. Jupyter
keeps token authentication enabled; retrieve its generated token from pod logs.
Applications such as Ollama need their own authentication before public exposure.

With `sshPublicKeys`, a LinuxServer openssh-server sidecar reads an authorized-key
ConfigMap. Password and sudo access are disabled; port 2222 is reserved and exposed
by LoadBalancer. `status.ssh` is `ssh://cozy@host:2222`; use
`ssh -p 2222 cozy@host`. Key changes recreate the Pod so removed keys cannot linger.
The shell sees the sidecar and shared network volume, not the main container's root
filesystem or processes ([upstream behavior](https://docs.linuxserver.io/images/docker-openssh-server/)).
This is the sidecar/LoadBalancer alternative permitted by task 12b, rather than
the shared routing SSH gateway described in DESIGN §4.6. A platform web-terminal
API is outside task 12b and is not implemented here.

## Verification

Fake-client tests cover CPU/GPU rendering, Kueue gates, template pinning and
selection, catalog contents, overrides, SSA manager labels, workload placement,
TLS/TCP/SSH, stale exposure cleanup, admission rejection, failure states, stop/start,
meter finalizer delays and volume retention. The `gpupod` GitHub Actions workflow
runs envtest on Linux with a real API server to validate resource schemas and
repeat SSA without changing Service allocation. No image layers, model weights,
containers or Kubernetes control-plane processes are started locally. Real GPU,
CNI, ingress, SSH connectivity and billing intervals require the separate cluster
end-to-end task; fake/envtest checks do not establish those properties.
