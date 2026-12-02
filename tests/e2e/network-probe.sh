#!/usr/bin/env bash
# Creates only the explicitly named disposable namespace. Never changes cozy-ai.
# KUBECONFIG/context are selected by the caller. IMAGE must be available on nodes.
set -euo pipefail
if [[ -n ${KUBE_CONTEXT:-} ]]; then
  kubectl() { command kubectl --context "$KUBE_CONTEXT" "$@"; }
fi
namespace=${PROBE_NAMESPACE:-cozyai-hardening-probe}
image=${PROBE_IMAGE:?PROBE_IMAGE is required}
out=${1:?output directory required}
case "$namespace" in cozyai-hardening-probe*) ;; *) echo 'probe namespace must start with cozyai-hardening-probe' >&2; exit 2;; esac
mkdir -p "$out"
work=$(mktemp -d)
cleanup() { kubectl delete namespace "$namespace" --wait=false >/dev/null || true; rm -rf "$work"; }
# Refuse to delete an existing namespace: cleanup applies only to one we created.
kubectl create namespace "$namespace"
trap cleanup EXIT
kubectl label namespace "$namespace" pod-security.kubernetes.io/enforce=restricted
host="target.$namespace.svc"
openssl req -x509 -newkey rsa:2048 -sha256 -nodes -days 1 -keyout "$work/tls.key" -out "$work/tls.crt" -subj '/CN=cozyai-bank-probe' -addext "subjectAltName=DNS:$host" >/dev/null 2>&1
kubectl -n "$namespace" create secret tls probe-tls --cert="$work/tls.crt" --key="$work/tls.key"
kubectl -n "$namespace" create configmap corporate-roots --from-file=ca-bundle.crt="$work/tls.crt"
# Render a synthetic workload with exactly the production restricted context.
python3 - "$namespace" "$image" "$host" > "$work/objects.json" <<'PY'
import json,sys
ns,image,host=sys.argv[1:]
psc={"runAsNonRoot":True,"runAsUser":65532,"runAsGroup":65532,"fsGroup":65532,"seccompProfile":{"type":"RuntimeDefault"}}
sc={"readOnlyRootFilesystem":True,"allowPrivilegeEscalation":False,"capabilities":{"drop":["ALL"]}}
objects=[]
for name,mode,port in [("target","server",8443),("proxy","proxy",3128)]:
 c={"name":name,"image":image,"imagePullPolicy":"IfNotPresent","args":["--mode="+mode,"--target="+host+":8443"],"securityContext":sc,"resources":{"requests":{"cpu":"25m","memory":"32Mi"},"limits":{"cpu":"250m","memory":"128Mi"}},"readinessProbe":{"tcpSocket":{"port":port},"periodSeconds":1}}
 spec={"securityContext":psc,"automountServiceAccountToken":False,"containers":[c]}
 if name=="target":
  c["volumeMounts"]=[{"name":"cert","mountPath":"/cert","readOnly":True}]
  spec["volumes"]=[{"name":"cert","secret":{"secretName":"probe-tls"}}]
 objects += [{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":name},"spec":{"replicas":1,"selector":{"matchLabels":{"probe":name}},"template":{"metadata":{"labels":{"probe":name}},"spec":spec}}},
 {"apiVersion":"v1","kind":"Service","metadata":{"name":name},"spec":{"selector":{"probe":name},"ports":[{"port":port,"targetPort":port}]}}]
# Default deny and explicit client->proxy, proxy->target; all pods can resolve DNS.
objects.append({"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy","metadata":{"name":"isolate"},"spec":{"podSelector":{},"policyTypes":["Ingress","Egress"],"egress":[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]}]}})
for source,destination,port in [("client","proxy",3128),("proxy","target",8443)]:
 for direction in ["Ingress","Egress"]:
  name=destination if direction=="Ingress" else source
  peer=source if direction=="Ingress" else destination
  rule={"from" if direction=="Ingress" else "to":[{"podSelector":{"matchLabels":{"probe":peer}}}],"ports":[{"port":port}]}
  objects.append({"apiVersion":"networking.k8s.io/v1","kind":"NetworkPolicy","metadata":{"name":source+"-"+destination+"-"+direction.lower()},"spec":{"podSelector":{"matchLabels":{"probe":name}},"policyTypes":[direction],direction.lower():[rule]}})
print(json.dumps({"apiVersion":"v1","kind":"List","items":objects}))
PY
kubectl -n "$namespace" apply --validate=false -f "$work/objects.json" >/dev/null
kubectl -n "$namespace" rollout status deployment/target --timeout=120s
kubectl -n "$namespace" rollout status deployment/proxy --timeout=120s
cat > "$work/client.yaml" <<YAML
apiVersion: batch/v1
kind: Job
metadata: {name: client}
spec:
  backoffLimit: 0
  activeDeadlineSeconds: 45
  template:
    metadata:
      labels: {probe: client}
    spec:
      restartPolicy: Never
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: client
          image: $image
          imagePullPolicy: IfNotPresent
          args: [--mode=client, --target=$host:8443]
          env:
            - {name: HTTPS_PROXY, value: 'http://proxy.$namespace.svc:3128'}
            - {name: SSL_CERT_FILE, value: /etc/cozyai/corporate-ca/ca-bundle.crt}
          resources:
            requests: {cpu: 25m, memory: 32Mi}
            limits: {cpu: 250m, memory: 128Mi}
          securityContext:
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities: {drop: [ALL]}
          volumeMounts:
            - {name: roots, mountPath: /etc/cozyai/corporate-ca, readOnly: true}
      volumes:
        - name: roots
          configMap: {name: corporate-roots}
YAML
kubectl -n "$namespace" apply --validate=false -f "$work/client.yaml" >/dev/null
if ! kubectl -n "$namespace" wait --for=condition=complete job/client --timeout=90s; then
  kubectl -n "$namespace" logs job/client >&2 || true
  exit 1
fi
kubectl -n "$namespace" logs job/client > "$out/network-probe.json"
kubectl -n "$namespace" get deployment,job,service,networkpolicy -o json |
  go run ./tests/e2e/hardening --private-only --internal-ingress-class=unused > "$out/probe-cis.json"
