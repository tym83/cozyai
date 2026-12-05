// Package workbench reconciles organization application-cluster workbenches.
package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
)

const finalizer = "ai.aenix.io/notebooks"

var releaseGVK = schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}

// NotebookReconciler reconciles organization JupyterHub releases.
type NotebookReconciler struct {
	client.Client
	Resolver workload.ClusterResolver
	Apply    func(context.Context, client.Client, client.Object) error
}

// Setup registers workbench reconcilers with the shared controller manager.
func Setup(mgr ctrl.Manager, opts core.Options) error {
	r := &NotebookReconciler{Client: mgr.GetClient(), Resolver: opts.Resolver, Apply: core.Apply}
	if err := ctrl.NewControllerManagedBy(mgr).Named("workbench-notebooks").For(&api.AINotebooks{}).Complete(r); err != nil {
		return err
	}
	return setupKnowledge(mgr, opts)
}

// Reconcile maintains the organization notebook release and its lifecycle.
func (r *NotebookReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var n api.AINotebooks
	if err := r.Get(ctx, req.NamespacedName, &n); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := n.DeepCopy()
	finish := func(ready bool, reason, message string) (ctrl.Result, error) {
		n.Status.ObservedGeneration = n.Generation
		core.SetCondition(&n.Status.Conditions, n.Generation, "Ready", ready, reason, message)
		err := r.Status().Patch(ctx, &n, client.MergeFrom(before))
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}
	cl, err := r.Resolver.Resolve(ctx, n.Namespace)
	if err != nil {
		return finish(false, "NoAppCluster", "organization application cluster is unavailable")
	}
	if cl.Kind != workload.KindAppCluster {
		return finish(false, "WrongClusterKind", "AINotebooks requires an organization application cluster")
	}
	release := core.Object(releaseGVK, n.Namespace, "notebooks-"+n.Name)
	existing := release.DeepCopy()
	if err := cl.Client.Get(ctx, client.ObjectKeyFromObject(existing), existing); err == nil {
		if existing.GetAnnotations()[finalizer] != string(n.UID) {
			return finish(false, "OwnershipConflict", "HelmRelease belongs to another resource")
		}
	} else if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	if !n.DeletionTimestamp.IsZero() {
		return r.finalizeNotebook(ctx, cl.Client, &n, before, release)
	}
	if !controllerutil.ContainsFinalizer(&n, finalizer) {
		controllerutil.AddFinalizer(&n, finalizer)
		return ctrl.Result{RequeueAfter: time.Second}, r.Patch(ctx, &n, client.MergeFrom(before))
	}
	suspended, _ := core.Suspension(&n, n.Spec.Suspended)
	if suspended {
		// Suspending Helm reconciliation would leave user servers running. Uninstall
		// the release; persistent notebook claims are retained by JupyterHub.
		if err := core.DeleteIgnoreNotFound(ctx, cl.Client, release); err != nil {
			return ctrl.Result{}, fmt.Errorf("notebooks: delete ignore not found: %w", err)
		}
		return finish(false, "Suspended", "notebook release is being removed; persistent volumes are retained")
	}
	if err := validateNotebook(&n); err != nil {
		return finish(false, "InvalidConfiguration", err.Error())
	}
	profiles, err := notebookProfiles(ctx, r.Client, &n)
	if err != nil {
		return finish(false, "InvalidGPUClass", err.Error())
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n.Namespace, Labels: map[string]string{api.LabelManaged: labelTrue, api.LabelTenant: n.Namespace, "pod-security.kubernetes.io/enforce": "baseline"}}}
	if err := r.Apply(ctx, cl.Client, namespace); err != nil {
		return ctrl.Result{}, err
	}
	values := notebookValues(&n, profiles)
	release.SetAnnotations(map[string]string{finalizer: string(n.UID)})
	release.SetLabels(core.Labels(n.Namespace, "", map[string]string{"ai.aenix.io/notebooks": n.Name}))
	release.Object["spec"] = map[string]any{
		"interval": "5m", "timeout": "10m", "releaseName": "notebooks-" + n.Name,
		"chart":   map[string]any{"spec": map[string]any{"chart": "jupyterhub", "version": n.Spec.Chart.Version, "sourceRef": map[string]any{"kind": "HelmRepository", nameField: n.Spec.Chart.RepositoryName}}},
		"install": map[string]any{"remediation": map[string]any{"retries": int64(3)}},
		"upgrade": map[string]any{"remediation": map[string]any{"retries": int64(3)}}, "values": values,
	}
	if err := r.Apply(ctx, cl.Client, release); err != nil {
		return ctrl.Result{}, err
	}
	live := core.Object(releaseGVK, n.Namespace, release.GetName())
	if err := cl.Client.Get(ctx, client.ObjectKeyFromObject(live), live); err != nil {
		return ctrl.Result{}, err
	}
	n.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: n.Namespace}
	n.Status.URL = "https://" + n.Spec.Host
	ready := releaseReady(live)
	if ready {
		return finish(true, "Ready", "JupyterHub HelmRelease is ready")
	}
	return finish(false, "Installing", "waiting for the current HelmRelease generation")
}

func releaseReady(u *unstructured.Unstructured) bool {
	generation, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	if generation != u.GetGeneration() {
		return false
	}
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, v := range conditions {
		c, ok := v.(map[string]any)
		if ok && c["type"] == "Ready" && c["status"] == "True" {
			return true
		}
	}
	return false
}

func notebookValues(n *api.AINotebooks, profiles []any) map[string]any {
	s := n.Spec
	image := func(v api.PinnedImage) map[string]any {
		parts := strings.SplitN(string(v), "@sha256:", 2)
		return map[string]any{nameField: parts[0] + "@sha256", "tag": parts[1]}
	}
	secret := func(key string) any {
		return map[string]any{"valueFrom": map[string]any{"secretKeyRef": map[string]any{nameField: s.OIDC.SecretName, "key": key}}}
	}
	issuer := strings.TrimRight(s.OIDC.IssuerURL, "/")
	idle := s.IdleSeconds
	if idle == 0 {
		idle = 900
	}
	size := s.StorageSize
	if size == "" {
		size = "10Gi"
	}
	// No refresh token is placed in the user pod. Expired access tokens fail closed
	// at the gateway; refresh_pre_spawn refreshes on a subsequent server start.
	hook := fmt.Sprintf(`async def gateway_credentials(spawner):
    state = await spawner.user.get_auth_state()
    if not state or not state.get("access_token"):
        raise RuntimeError("Fresh Keycloak authentication is required")
    spawner.environment["OPENAI_API_KEY"] = state["access_token"]
    spawner.environment["OPENAI_BASE_URL"] = %q
    spawner.environment["COZYAI_TENANT"] = %q
c.Spawner.pre_spawn_hook = gateway_credentials
`, s.GatewayURL, n.Namespace)
	return map[string]any{
		"hub": map[string]any{
			"networkPolicy": notebookNetwork(s.HubEgress), imageField: image(s.HubImage), "extraEnv": map[string]any{"OAUTH_CLIENT_SECRET": secret("client-secret"), "JUPYTERHUB_CRYPT_KEY": secret("crypt-key")},
			"db": map[string]any{"pvc": map[string]any{"storageClassName": s.EncryptedStorageClass}},
			configName: map[string]any{
				"JupyterHub":            map[string]any{"authenticator_class": "generic-oauth"},
				"Authenticator":         map[string]any{"enable_auth_state": true, "refresh_pre_spawn": true, "auth_refresh_age": int64(300)},
				"GenericOAuthenticator": map[string]any{"client_id": s.OIDC.ClientID, "oauth_callback_url": "https://" + s.Host + "/hub/oauth_callback", "authorize_url": issuer + "/protocol/openid-connect/auth", "token_url": issuer + "/protocol/openid-connect/token", "userdata_url": issuer + "/protocol/openid-connect/userinfo", "username_claim": "sub", "scope": []any{"openid", "profile", "groups"}, "manage_groups": true, "auth_state_groups_key": "oauth_user.groups", "allowed_groups": stringValues(s.OIDC.AllowedGroups), "allow_all": false, "enable_pkce": true},
			},
			"extraConfig": map[string]any{"gateway": hook},
		},
		"proxy":      map[string]any{"chp": map[string]any{imageField: image(s.ProxyImage)}, "service": map[string]any{"type": "ClusterIP"}},
		"singleuser": map[string]any{"networkPolicy": notebookNetwork(s.UserEgress), "cloudMetadata": map[string]any{"blockWithIptables": false}, "profileList": profiles, "extraLabels": map[string]any{"ai.aenix.io/managed": labelTrue, "ai.aenix.io/tenant": n.Namespace, "ai.aenix.io/product": "gpupod", "ai.aenix.io/billable": labelTrue}, "storage": map[string]any{"capacity": size, "dynamic": map[string]any{"storageClass": s.EncryptedStorageClass}}, "extraPodConfig": map[string]any{"automountServiceAccountToken": false}, "cpu": map[string]any{"guarantee": int64(1), "limit": int64(4)}, "memory": map[string]any{"guarantee": "4G", "limit": "8G"}},
		"cull":       map[string]any{enabledField: true, "timeout": int64(idle), "every": int64(60), "concurrency": int64(10)},
		"prePuller":  map[string]any{"hook": map[string]any{enabledField: false}, "continuous": map[string]any{enabledField: false}},
		"scheduling": map[string]any{"userScheduler": map[string]any{enabledField: false}, "userPlaceholder": map[string]any{enabledField: false}},
		"ingress":    map[string]any{enabledField: true, "hosts": []any{s.Host}, "tls": []any{map[string]any{"secretName": s.TLSSecretName, "hosts": []any{s.Host}}}},
	}
}

func stringValues(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

var pinnedImage = regexp.MustCompile(`^.+@sha256:[0-9a-f]{64}$`)

func validateNotebook(n *api.AINotebooks) error {
	for _, rule := range append(append([]api.WorkbenchEgress{}, n.Spec.HubEgress...), n.Spec.UserEgress...) {
		p, err := netip.ParsePrefix(rule.CIDR)
		if err != nil || p.Bits() == 0 || rule.Port < 1 || rule.Port > 65535 {
			return errors.New("egress requires a specific CIDR and TCP port")
		}
	}
	if len(n.Spec.Profiles) == 0 || len(n.Name) > 43 {
		return errors.New("at least one profile and an object name of at most 43 characters are required")
	}
	for _, image := range []api.PinnedImage{n.Spec.HubImage, n.Spec.ProxyImage} {
		if !pinnedImage.MatchString(string(image)) {
			return errors.New("hub and proxy images must be digest pinned")
		}
	}
	for _, p := range n.Spec.Profiles {
		if !pinnedImage.MatchString(string(p.Image)) {
			return errors.New("profile image must be digest pinned")
		}
	}
	return nil
}

func notebookNetwork(rules []api.WorkbenchEgress) map[string]any {
	egress := []any{}
	for _, r := range rules {
		egress = append(egress, map[string]any{"to": []any{map[string]any{"ipBlock": map[string]any{"cidr": r.CIDR}}}, "ports": []any{map[string]any{"protocol": "TCP", "port": int64(r.Port)}}})
	}
	return map[string]any{enabledField: true, "egress": egress, "egressAllowRules": map[string]any{"nonPrivateIPs": false, "privateIPs": false, "cloudMetadataServer": false, "dnsPortsCloudMetadataServer": false, "dnsPortsKubeSystemNamespace": true, "dnsPortsPrivateIPs": false}}
}

func notebookProfiles(ctx context.Context, reader client.Reader, n *api.AINotebooks) ([]any, error) {
	profiles := []any{}
	for _, p := range n.Spec.Profiles {
		compute, err := core.ResolveCompute(ctx, reader, &p.GPU, nil)
		if err != nil {
			return nil, fmt.Errorf("resolve notebook GPU class: %w", err)
		}
		tolerations := []any{}
		for _, tol := range compute.Tolerations {
			b, _ := json.Marshal(tol)
			var v any
			_ = json.Unmarshal(b, &v)
			tolerations = append(tolerations, v)
		}
		profiles = append(profiles, map[string]any{"display_name": p.Name, "slug": p.Name, "kubespawner_override": map[string]any{
			imageField: string(p.Image), "extra_resource_limits": map[string]any{string(compute.ResourceName): int64(compute.GPUCount)},
			"extra_resource_guarantees": map[string]any{string(compute.ResourceName): int64(compute.GPUCount)}, "tolerations": tolerations,
		}})
	}
	return profiles, nil
}

func (r *NotebookReconciler) finalizeNotebook(ctx context.Context, cl client.Client, n, before *api.AINotebooks, release *unstructured.Unstructured) (ctrl.Result, error) {
	if err := core.DeleteIgnoreNotFound(ctx, cl, release); err != nil {
		return ctrl.Result{}, fmt.Errorf("notebooks: delete ignore not found: %w", err)
	}
	err := cl.Get(ctx, client.ObjectKeyFromObject(release), release)
	if err == nil {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(n, finalizer)
	return ctrl.Result{}, r.Patch(ctx, n, client.MergeFrom(before))
}
