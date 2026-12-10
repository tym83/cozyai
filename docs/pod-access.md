# Shared provider GPUPod access

`cmd/pod-access` is the provider's shared TCP/SSH gateway and browser terminal.
It runs in the management namespace, but never starts a customer shell there.
All streams use the tenant workload cluster's Kubernetes API: `pods/exec` for SSH
and browser terminals, `pods/portforward` for TCP. No cross-cluster Pod IP routing,
per-Pod LoadBalancer, per-Pod sshd, ServiceAccount token injection, process-namespace
sharing or privileged sidecar is needed. SSH and browser sessions select only the
main container named `workload`.

## Deploy from Git

Enable `podAccess.enabled` and configure these values in the platform release:

```yaml
podAccess:
  enabled: true
  host: pods.example.org
  sshHost: ssh.example.org
  tcpDomain: tcp.example.org
  sshHostKeySecret: cozyai-pod-access-ssh
  tcpTLSSecret: cozyai-pod-access-tcp
  ingress:
    className: tenant-root
    clusterIssuer: letsencrypt-prod
    tlsSecret: cozyai-pod-access-web
```

Provision the SSH Secret with key `key` (RSA 2048+ or ECDSA P-256/P-384 OpenSSH private host key), and the TLS
Secret with `tls.crt`/`tls.key` for `*.tcp.example.org`, through the provider's secret
management. All replicas must share the same SSH host key. TLS certificate changes
are read on every handshake; restart the Deployment after rotating the SSH host
key and distribute the new fingerprint to clients. The chart requires named
Secrets instead of silently issuing ephemeral host identities.

The chart installs two replicas, RBAC, a PodDisruptionBudget, web Ingress and a
**single** public Service carrying SSH on 2222 and TLS TCP on 443. Point
`ssh.example.org` and `*.tcp.example.org` at that Service's address. Point
`pods.example.org` at the management ingress. Ports and Service type are configurable;
providers with an existing edge load balancer can use a ClusterIP Service.
Controller SSH/TCP flags inherit these settings; an externally deployed gateway
can instead be configured with `gpupod.sshAddress`, `tcpDomain` and `tcpPort`.

The gateway ServiceAccount may read GPUPods and workload kubeconfig Secrets and
create TokenReviews/SubjectAccessReviews. The workload credentials need `get` on
Pods and `create` on `pods/exec` and `pods/portforward`. The gateway never exposes
these administrative credentials to a browser, SSH client or customer container.
Provider management egress policies must allow the workload API addresses; ingress
policies must allow the shared Service and web ingress to reach the gateway.

## SSH into the main container

Put authorized public keys in `GPUPod.spec.sshPublicKeys`. Connect using the tenant
namespace and GPUPod name as the SSH username:

```sh
ssh -p 2222 -l tenant-a/notebook ssh.example.org
ssh -p 2222 -l tenant-a/notebook ssh.example.org 'pwd; ls /workspace'
```

`status.ssh` exposes the equivalent URI with an escaped username. Authentication
checks the key against that specific tenant/GPUPod. Unknown targets, suspended Pods,
changed Pod lifetimes, incorrect keys and deleted keys are rejected. The gateway
supports interactive PTY sessions, window resize and exec commands; exit status is
forwarded. Password authentication, agent forwarding, arbitrary forwarding channels
and subsystem requests are not enabled. Each SSH connection supports one session;
clients can open another connection for another terminal.

Interactive sessions require `/bin/sh` in the workload image. Commands and terminal
input go directly to that Pod's `workload` container through Kubernetes exec. This
provides access to its root filesystem, process environment and mounted volume,
including images with no SSH server installed.

## Shared TCP routing

Each declared TCP port appears in status as:

```text
tls://<GPUPod UID>-<container port>.tcp.example.org:443
```

The shared gateway terminates TLS and selects the Pod/port from SNI. It accepts only
the controller-published TCP endpoints of an active GPUPod. It cannot forward to
arbitrary addresses, HTTP-only ports, SSH ports or the Kubernetes API. The
workload application receives the original TCP byte stream after TLS removal.
For a plain-TCP application, wrap the client connection with a TLS-capable proxy,
for example:

```sh
openssl s_client -quiet -verify_return_error \
  -connect '<UID>-9000.tcp.example.org:443' \
  -servername '<UID>-9000.tcp.example.org'
```

This is the SNI option from the routing requirement: it uses one public address
and fixed ports regardless of Pod count, with no global port allocation table.
TCP ports are public endpoints; applications must provide their own authentication.
The gateway is horizontally replicated and keeps no per-Pod routing state in memory.

## Browser terminal and tenant identity

Open `https://pods.example.org/terminal/`. The bundled xterm.js terminal supports
interactive input, ANSI output and resize, without external script/CDN requests.
Enter tenant namespace, GPUPod name and a short-lived identity token accepted by
the management API's authentication configuration (including its OIDC provider).
The token stays in the page's memory and is cleared from the form on connect.
A portal can connect directly to the documented WebSocket protocol below.

Bind `ClusterRole cozyai:gpupod-terminal` in the tenant namespace to the provider's
identity group; do not use a cluster-wide binding for tenant users:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: terminal-users
  namespace: tenant-a
subjects:
  - kind: Group
    name: tenant-a-users
    apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: ClusterRole
  name: cozyai:gpupod-terminal
  apiGroup: rbac.authorization.k8s.io
```

Authentication uses TokenReview; authorization uses SubjectAccessReview for
`create ai.aenix.io/gpupods/exec`, with the exact tenant namespace and GPUPod name.
RBAC can further restrict access by `resourceNames`. The gateway fails closed if
reviews or workload resolution fail. The WebSocket endpoint is
`/v1/gpupods/{tenant}/{name}/terminal`. Clients offer subprotocols
`cozyai-terminal.v1` and `bearer.<base64url-without-padding(identity token)>`.
Only the first is returned; credentials never appear in a URL or response protocol.
Ingress and audit systems must redact credential headers, including
`Sec-WebSocket-Protocol`, and must not log their contents.

The server accepts only the configured HTTPS Origin. JSON client frames are
`{"type":"input","data":"..."}` or `{"type":"resize","Width":100,"Height":30}`;
server binary frames contain terminal output. Input frames are limited to 64 KiB.
An empty binary heartbeat maintains idle connections through ingress. No cookie,
query-token or trusted tenant header authentication path exists.

## Audit and lifetime

Every admitted connection emits structured JSON `start` and `end` audit events on
stdout, containing session id, protocol, authenticated identity/key fingerprint,
tenant, GPUPod UID, source address, time and outcome. Denied identity/key attempts
are also recorded. Commands, terminal contents and credentials are excluded. An
unavailable audit sink prevents session start. Route these records through the
provider's central audit/log retention pipeline; Kubernetes also audits exec and
port-forward API requests under the gateway workload identity.

Sessions are limited to one hour and 128 concurrent connections per replica by
default (configurable). Every ten seconds, active sessions recheck target lifetime,
suspension and credentials/RBAC or SSH-key membership. Revocation, deletion or a
replacement Pod cancels the session. Replicas share only Kubernetes configuration;
a connection is naturally attached to its accepting replica and never needs sticky
authentication tickets. Terminating that replica disconnects its sessions and users
can reconnect through another replica.

## Verification

Protocol tests cover tenant/key isolation, forbidden Origin, fail-closed audit,
revocation, SSH PTY/exit status, WebSocket input/output and SNI port restrictions.
The Linux `access-e2e` CI job uses kind and real Kubernetes TokenReview/SAR,
remotecommand exec and SPDY port-forward: SSH and browser sessions create files
inside the main container and the test reads them back from that container; shared
TCP reaches its HTTP server. A race-detector run covers concurrent sessions. The
existing envtest validates rendered Kubernetes schemas and SSA. Neither kind nor
customer images are run on the developer Mac or workshop cluster.

Bundled terminal asset: `@xterm/xterm` 5.5.0 from the npm package tarball; MIT license
is included at `internal/podaccess/web/XTERM-LICENSE`. Updating it requires replacing
both the pinned JS/CSS and license from the same release.

## Deploying SSH and web without TCP

Set `podAccess.tcp.enabled: false` when the installation does not publish raw TCP
ports. SSH and browser terminals remain enabled; no wildcard TCP certificate or
TCP domain is required, and no TCP listener or service port is opened. The default
remains enabled with the certificate requirements above. The command-line
equivalent is `--tcp-address=`.

For an existing node edge, `podAccess.service.type: NodePort` and
`podAccess.service.sshNodePort` pin the SSH port. Set `gpupod.sshAddress` to the
actual reachable node address and NodePort; distribute and verify the host key.

The approved algorithm profile and FIPS browser-terminal limitation are documented in [hardening](hardening.md#ssh-and-browser-terminals).
