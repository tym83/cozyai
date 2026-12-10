package bootstrap

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/workload"
)

type Reconciler struct {
	client.Client
	Resolver  workload.ClusterResolver
	Namespace string
	Recorder  record.EventRecorder
	// Apply is injectable for tests; production always uses core.Apply (SSA).
	Apply func(context.Context, client.Client, client.Object) error
}

func Setup(mgr ctrl.Manager, opts core.Options) error {
	opts = opts.WithDefaults()
	r := &Reconciler{Client: mgr.GetClient(), Namespace: opts.ControllerNamespace, Resolver: opts.Resolver, Recorder: mgr.GetEventRecorderFor("bootstrap")}
	return ctrl.NewControllerManagedBy(mgr).Named("workload-bootstrap").For(&corev1.ConfigMap{}).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.defaultsChanged)).
		Watches(&api.GPUClass{}, handler.EnqueueRequestsFromMapFunc(r.enqueue)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.enqueue)).Complete(r)
}

func (r *Reconciler) enqueue(ctx context.Context, _ client.Object) []reconcile.Request {
	var cms corev1.ConfigMapList
	if err := r.List(ctx, &cms, client.InNamespace(r.Namespace), client.MatchingLabels{Label: "true"}); err != nil {
		return nil
	}
	out := []reconcile.Request{}
	for _, cm := range cms.Items {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&cm)})
	}
	return out
}

func (r *Reconciler) apply(ctx context.Context, c client.Client, o client.Object) error {
	if r.Apply != nil {
		return r.Apply(ctx, c, o)
	}
	return core.Apply(ctx, c, o)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Namespace {
		return ctrl.Result{}, nil
	}
	var cm corev1.ConfigMap
	if err := r.Get(ctx, req.NamespacedName, &cm); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if cm.Labels[Label] != "true" && !controllerutil.ContainsFinalizer(&cm, Label) {
		return ctrl.Result{}, nil
	}
	if !cm.DeletionTimestamp.IsZero() {
		done, err := r.cleanup(ctx, cm.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		before := cm.DeepCopy()
		controllerutil.RemoveFinalizer(&cm, Label)
		return ctrl.Result{}, r.Patch(ctx, &cm, client.MergeFrom(before))
	}
	var defaults corev1.ConfigMap
	defaultsErr := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: DefaultsName}, &defaults)
	var c Config
	var err error
	if defaultsErr != nil && !apierrors.IsNotFound(defaultsErr) {
		err = defaultsErr
	} else if defaultsErr == nil {
		c, err = Parse(&cm, &defaults)
	} else {
		c, err = Parse(&cm)
	}
	if err == nil && !controllerutil.ContainsFinalizer(&cm, Label) {
		before := cm.DeepCopy()
		controllerutil.AddFinalizer(&cm, Label)
		if err := r.Patch(ctx, &cm, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err == nil {
		err = r.sync(ctx, c)
	}
	before := cm.DeepCopy()
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	state := "Ready"
	if err != nil {
		state = "Pending: " + err.Error()
	}
	cm.Annotations["ai.aenix.io/bootstrap-state"] = state
	if err == nil {
		cm.Annotations[ObservedConfigAnnotation] = EnrollmentRevision(&cm, &defaults)
	}
	if before.Annotations["ai.aenix.io/bootstrap-state"] != state || before.Annotations[ObservedConfigAnnotation] != cm.Annotations[ObservedConfigAnnotation] {
		if patchErr := r.Patch(ctx, &cm, client.MergeFrom(before)); patchErr != nil {
			return ctrl.Result{}, patchErr
		}
	}

	if r.Recorder != nil {
		if err != nil {
			r.Recorder.Event(&cm, corev1.EventTypeWarning, "BootstrapPending", err.Error())
		}
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

func (r *Reconciler) sync(ctx context.Context, c Config) error {
	cl, err := r.Resolver.Resolve(ctx, c.Tenant)
	if err != nil {
		return err
	}
	// Flux must reference exactly the same credential selected by the resolver.
	var source workload.Source
	for _, s := range workload.DefaultSources() {
		if cl.Name == c.Tenant+"/"+s.SecretName {
			source = s
		}
	}
	if source.SecretName == "" {
		return fmt.Errorf("unsupported workload credential %s", cl.Name)
	}
	for _, ns := range []string{SystemNamespace, c.Tenant} {
		if err := r.apply(ctx, cl.Client, bootstrapNamespace(ns, c.Tenant)); err != nil {
			return err
		}
	}
	if err := core.PrepareWorkloadNamespace(ctx, cl.Client, SystemNamespace); err != nil {
		return fmt.Errorf("apply security policy: %w", err)
	}
	var classes api.GPUClassList
	if err := r.List(ctx, &classes); err != nil {
		return err
	}
	catalog := map[string]api.GPUClass{}
	for _, g := range classes.Items {
		catalog[g.Name] = g
	}
	objects, err := Quotas(c, catalog)
	if err != nil {
		return err
	}
	// Retired resources remain explicitly zero; deleting a hard key would remove its limit.
	quota, ok := objects[0].(*unstructured.Unstructured)
	if !ok {
		return errors.New("expected unstructured resource quota")
	}
	var previous corev1.ResourceQuota
	if err := cl.Client.Get(ctx, client.ObjectKey{Namespace: c.Tenant, Name: "cozyai-gpu"}, &previous); err == nil {
		hard, _, _ := unstructured.NestedStringMap(quota.Object, specField, "hard")
		for name := range previous.Spec.Hard {
			if _, ok := hard[string(name)]; !ok {
				hard[string(name)] = "0"
			}
		}
		_ = unstructured.SetNestedStringMap(quota.Object, hard, specField, "hard")
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	if err := r.apply(ctx, cl.Client, objects[0]); err != nil {
		return err
	}

	if err := r.credentials(ctx, c, cl); err != nil {
		return err
	}
	ready := true
	releases, err := Releases(c, source, cl.Name)
	if err != nil {
		return err
	}
	for _, u := range releases {
		if err := r.apply(ctx, r.Client, u); err != nil {
			return err
		}
		if u.GetKind() == "HelmRelease" {
			current := core.Object(u.GroupVersionKind(), u.GetNamespace(), u.GetName())
			if err := r.Get(ctx, client.ObjectKeyFromObject(u), current); err != nil {
				return err
			}
			conditions, _, _ := unstructured.NestedSlice(current.Object, "status", "conditions")
			found := false
			for _, raw := range conditions {
				v, ok := raw.(map[string]any)
				if ok && v["type"] == "Ready" && v["status"] == "True" && v["observedGeneration"] == current.GetGeneration() {
					found = true
				}
			}
			ready = ready && found
		}
	}
	if !ready {
		return errors.New("waiting for workload HelmReleases to become Ready")
	}

	for _, o := range objects[1:] {
		if err := r.apply(ctx, cl.Client, o); err != nil {
			return err
		}
	}
	// Remove obsolete tenant queues. Shared immutable flavors survive tenant removal.
	for _, kind := range []string{"LocalQueue", "ClusterQueue"} {
		keep := map[string]bool{}
		for _, o := range objects {
			if o.(*unstructured.Unstructured).GetKind() == kind {
				keep[o.GetName()] = true
			}
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: kind + "List"})
		ns := ""
		if kind == "LocalQueue" {
			ns = c.Tenant
		}
		if _, err := core.PruneList(ctx, cl.Client, list, ns, labels(c.Tenant), keep); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) credentials(ctx context.Context, c Config, cl *workload.Cluster) error {
	var key corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: c.MeterCredentialsSecret}, &key); err != nil {
		return err
	}
	if len(key.Data["hmacKey"]) < 32 {
		return errors.New("meter hmacKey must have at least 32 bytes")
	}
	var token corev1.Secret
	id := client.ObjectKey{Namespace: SystemNamespace, Name: meterAgentRelease}
	err := cl.Client.Get(ctx, id, &token)
	if apierrors.IsNotFound(err) {
		b := make([]byte, 32)
		if _, err = rand.Read(b); err != nil {
			return err
		}
		token = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: id.Name, Namespace: id.Namespace, Labels: labels(c.Tenant)}, Data: map[string][]byte{"token": []byte(hex.EncodeToString(b))}}
		// Create, not apply: a racing restart must never replace a durable token.
		if err := cl.Client.Create(ctx, &token); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if len(token.Data["token"]) < 32 {
		return errors.New("workload meter token is invalid")
	}
	mac := hmac.New(sha256.New, key.Data["hmacKey"])
	mac.Write([]byte(strings.TrimSpace(string(token.Data["token"]))))
	registration := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "meter-" + c.Tenant, Namespace: r.Namespace, Labels: labels(c.Tenant)}, Data: map[string][]byte{"cluster": []byte(cl.Name), "tenant": []byte(c.Tenant), "tokenHMAC": []byte(hex.EncodeToString(mac.Sum(nil)))}}
	registration.Labels["ai.aenix.io/meter-credential"] = "true"
	return r.apply(ctx, r.Client, registration)
}

func bootstrapNamespace(name, tenant string) *corev1.Namespace {
	n := namespace(name, tenant)
	if name == SystemNamespace {
		delete(n.Labels, api.LabelManaged)
	}
	return n
}

// Cleanup revokes authentication first, then lets Flux finish remote uninstalls.
func (r *Reconciler) cleanup(ctx context.Context, tenant string) (bool, error) {
	if err := core.DeleteIgnoreNotFound(ctx, r.Client, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "meter-" + tenant, Namespace: r.Namespace}}); err != nil {
		return false, err
	}
	cl, err := r.Resolver.Resolve(ctx, tenant)
	if err != nil && !core.IsNoCluster(err) {
		return false, err
	}
	if err == nil {
		// Kueue must still be running to release queue/workload finalizers.
		pending := 0
		for _, kind := range []string{"LocalQueue", "ClusterQueue"} {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(schema.GroupVersionKind{Group: "kueue.x-k8s.io", Version: "v1beta2", Kind: kind + "List"})
			ns := ""
			if kind == "LocalQueue" {
				ns = tenant
			}
			n, e := core.PruneList(ctx, cl.Client, list, ns, labels(tenant), map[string]bool{})
			if e != nil {
				return false, e
			}
			pending += n
		}
		if pending > 0 {
			return false, nil
		}
	}
	remaining := false
	for _, name := range []string{kueueChart, sandboxChart, meterAgentChart, spegelChart} {
		u := core.Object(schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}, tenant, "cozyai-"+name)
		if err := r.Get(ctx, client.ObjectKeyFromObject(u), u); err == nil {
			remaining = true
			if err := core.DeleteIgnoreNotFound(ctx, r.Client, u); err != nil {
				return false, err
			}
		} else if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	if remaining {
		return false, nil
	}
	for _, name := range []string{kueueChart, sandboxChart, meterAgentChart, spegelChart} {
		if err := core.DeleteIgnoreNotFound(ctx, r.Client, core.Object(schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "GitRepository"}, tenant, "cozyai-"+name)); err != nil {
			return false, err
		}
	}
	if core.IsNoCluster(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	for _, o := range []client.Object{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: meterAgentRelease, Namespace: SystemNamespace}}, &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "cozyai-gpu", Namespace: tenant}}} {
		if err := core.DeleteIgnoreNotFound(ctx, cl.Client, o); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (r *Reconciler) defaultsChanged(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != r.Namespace || obj.GetName() != DefaultsName {
		return nil
	}
	return r.enqueue(ctx, obj)
}
