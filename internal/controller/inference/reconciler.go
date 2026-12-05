package inference

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/redis/go-redis/v9"
	"k8s.io/client-go/tools/record"
	"strings"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/inferenceproxy"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type Reconciler struct {
	client.Client
	Recorder record.EventRecorder
	Options  core.Options
	Idle     IdleGate
}

func Setup(mgr ctrl.Manager, opts core.Options) error {
	r := &Reconciler{Client: mgr.GetClient(), Recorder: mgr.GetEventRecorderFor("cozyai-inference"), Options: opts}
	if opts.ValkeyURL != "" {
		config, err := redis.ParseURL(opts.ValkeyURL)
		if err != nil {
			return err
		}
		r.Idle = &ValkeyIdleGate{Client: redis.NewClient(config)}
	}
	return ctrl.NewControllerManagedBy(mgr).For(&api.InferenceEndpoint{}).Watches(&coordinationv1.Lease{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		if obj.GetNamespace() != opts.ControllerNamespace || obj.GetLabels()[api.LabelActivation] != "true" {
			return nil
		}
		parts := strings.Split(obj.GetAnnotations()[api.AnnotationEndpoint], "/")
		if len(parts) != 2 {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: parts[0], Name: parts[1]}}}
	})).Complete(r)
}
func LeaseName(namespace, name string) string {
	sum := sha256.Sum256([]byte(namespace + "/" + name))
	return fmt.Sprintf("cozyai-activate-%x", sum[:8])
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var e api.InferenceEndpoint
	if err := r.Get(ctx, req.NamespacedName, &e); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := e.DeepCopy()
	management := r.Options.Management
	if management == nil {
		management = r.Client
	}
	resolver := &core.Resolver{Workload: r.Options.Resolver, Management: management, ProviderNamespace: r.Options.ProviderNamespace}
	cl, err := resolver.Resolve(ctx, e.Namespace)
	if err != nil {
		e.Status.State = api.EndpointFailed
		e.Status.Reason = api.ReasonNoCapacity
		e.Status.Message = err.Error()
		core.SetCondition(&e.Status.Conditions, e.Generation, api.ConditionReady, false, string(api.ReasonNoCapacity), err.Error())
		if patchErr := r.Status().Patch(ctx, &e, client.MergeFrom(before)); patchErr != nil {
			return ctrl.Result{}, patchErr
		}
		return ctrl.Result{}, err
	}
	selector := map[string]string{api.LabelEndpoint: e.Name, api.LabelTenant: e.Namespace, api.LabelManaged: "true"}
	if e.DeletionTimestamp != nil {
		remaining := 0
		lists := revisionLists()
		lists = append(lists, &networkingv1.NetworkPolicyList{})
		for _, list := range lists {
			count, err := core.PruneList(ctx, cl.Client, list, cl.TenantNamespace, selector, nil)
			if err != nil {
				return ctrl.Result{}, err
			}
			remaining += count
		}
		if remaining > 0 {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		if cl.Name != "management" {
			meta := metav1.ObjectMeta{Name: inferenceproxy.SecretName(string(e.UID)), Namespace: r.Options.ControllerNamespace}
			for _, obj := range []client.Object{&rbacv1.Role{ObjectMeta: meta}, &rbacv1.RoleBinding{ObjectMeta: meta}} {
				if err := core.DeleteIgnoreNotFound(ctx, r.Client, obj); err != nil {
					return ctrl.Result{}, err
				}
			}
			for _, location := range []struct {
				c         client.Client
				namespace string
			}{{cl.Client, cl.TenantNamespace}, {r.Client, r.Options.ControllerNamespace}} {
				token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: inferenceproxy.SecretName(string(e.UID)), Namespace: location.namespace}}
				if err := core.DeleteIgnoreNotFound(ctx, location.c, token); err != nil {
					return ctrl.Result{}, err
				}
			}
		}
		controllerutil.RemoveFinalizer(&e, api.FinalizerWorkload)
		return ctrl.Result{}, r.Patch(ctx, &e, client.MergeFrom(before))
	}
	if !controllerutil.ContainsFinalizer(&e, api.FinalizerWorkload) {
		controllerutil.AddFinalizer(&e, api.FinalizerWorkload)
		if err := r.Patch(ctx, &e, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
		before = e.DeepCopy()
	}
	e.Status.ObservedGeneration = e.Generation
	e.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: cl.TenantNamespace}
	finish := func() (ctrl.Result, error) {
		core.SetCondition(&e.Status.Conditions, e.Generation, api.ConditionReady, e.Status.State == api.EndpointReady, string(e.Status.State), e.Status.Message)
		err := r.Status().Patch(ctx, &e, client.MergeFrom(before))
		if err == nil {
			core.RecordConditions(r.Recorder, &e, before.Status.Conditions, e.Status.Conditions)
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, err
	}
	fail := func(reason api.EndpointFailureReason, message string) (ctrl.Result, error) {
		e.Status.Replicas = 0
		e.Status.ReadyReplicas = 0
		e.Status.ServiceURL = ""
		for i := range e.Status.Revisions {
			e.Status.Revisions[i].Replicas = 0
			e.Status.Revisions[i].ReadyReplicas = 0
			e.Status.Revisions[i].ServiceURL = ""
		}
		e.Status.State = api.EndpointFailed
		e.Status.Reason = reason
		e.Status.Message = message
		result, err := finish()
		if err != nil {
			return result, err
		}
		// Revoke all running revisions when the catalog or approval is no longer valid.
		var deployments appsv1.DeploymentList
		if err := cl.Client.List(ctx, &deployments, client.InNamespace(cl.TenantNamespace), client.MatchingLabels{api.LabelEndpoint: e.Name, api.LabelTenant: e.Namespace}); err != nil {
			return ctrl.Result{}, err
		}
		for i := range deployments.Items {
			d := &deployments.Items[i]
			old := d.DeepCopy()
			d.Spec.Replicas = core.Ptr[int32](0)
			if err := cl.Client.Patch(ctx, d, client.MergeFrom(old), client.FieldOwner(api.FieldManagerController)); err != nil {
				return ctrl.Result{}, err
			}
		}
		return result, nil
	}
	if e.Spec.Publish != nil && e.Spec.Publish.Visibility == api.VisibilityPublic && e.Namespace != r.Options.ProviderNamespace {
		return fail(api.ReasonUnapproved, "Only provider endpoints may be public")
	}
	compute, err := core.ResolveCompute(ctx, r.Client, e.Spec.GPU, e.Spec.CPU)
	if err != nil {
		return fail(api.ReasonNoCapacity, err.Error())
	}
	if e.Spec.Backend == api.BackendNIM && e.Spec.NIM != nil {
		if err := validateNIMSecrets(ctx, cl.Client, cl.TenantNamespace, e.Spec.NIM); err != nil {
			return fail(api.ReasonImagePull, err.Error())
		}
	}
	artifacts := make([]Artifact, len(e.Spec.Revisions))
	for i, rev := range e.Spec.Revisions {
		pinned := rev.Digest
		if pinned == "" {
			for _, old := range before.Status.Revisions {
				if old.Name == rev.Name {
					pinned = old.Digest
				}
			}
		}
		artifacts[i], err = ResolveArtifact(ctx, r.Client, e.Namespace, r.Options.ProviderNamespace, rev.Model, pinned)
		if err != nil {
			return fail(api.ReasonUnapproved, err.Error())
		}
	}
	for _, artifact := range artifacts {
		if artifact.Type == api.ModelTypeLoRAAdapter {
			return fail(api.ReasonModelLoad, "a revision must reference a base model, not a LoRA adapter")
		}
	}
	adapters := make([]Adapter, 0, len(e.Spec.LoRAAdapters))
	for _, a := range e.Spec.LoRAAdapters {
		artifact, err := ResolveArtifact(ctx, r.Client, e.Namespace, r.Options.ProviderNamespace, a.Model, "")
		if err != nil {
			return fail(api.ReasonUnapproved, err.Error())
		}
		if err := ValidateAdapter(artifact, e.Spec.Revisions); err != nil {
			return fail(api.ReasonUnapproved, err.Error())
		}
		adapters = append(adapters, Adapter{Name: a.Name, Artifact: artifact})
	}
	var lease coordinationv1.Lease
	err = r.Get(ctx, client.ObjectKey{Namespace: r.Options.ControllerNamespace, Name: LeaseName(e.Namespace, e.Name)}, &lease)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	active := err == nil && lease.Labels[api.LabelActivation] == "true" && lease.Annotations[api.AnnotationEndpoint] == e.Namespace+"/"+e.Name && lease.Spec.RenewTime != nil && lease.Spec.LeaseDurationSeconds != nil && time.Now().Before(lease.Spec.RenewTime.Add(time.Duration(*lease.Spec.LeaseDurationSeconds)*time.Second))
	desired := e.Spec.Scaling.MinReplicas
	if before.Status.State != api.EndpointIdle && before.Status.Replicas > 0 {
		desired = max(desired, 1)
	}
	if active {
		desired = max(desired, 1)
	}
	suspended, reason := core.Suspension(&e, e.Spec.Suspended)
	if !suspended && e.Spec.Scaling.TargetInFlight > 0 {
		for _, old := range before.Status.Revisions {
			desired = max(desired, old.Replicas)
		}
		if scaler, ok := r.Idle.(interface {
			DesiredReplicas(context.Context, string, int32, int32) (int32, error)
		}); ok {
			demand, err := scaler.DesiredReplicas(ctx, e.Namespace+"/"+e.Name, e.Spec.Scaling.TargetInFlight, e.Spec.Scaling.MaxReplicas)
			if err != nil {
				return ctrl.Result{}, err
			}
			desired = max(desired, demand)
		}
	}
	desired = min(desired, e.Spec.Scaling.MaxReplicas)

	if r.Idle != nil && !suspended && e.Spec.Scaling.MinReplicas == 0 && desired > 0 {
		idle := e.Spec.Scaling.IdleTimeout.Duration
		if idle <= 0 {
			idle = 10 * time.Minute
		}
		stop, err := r.Idle.ShouldStop(ctx, e.Namespace+"/"+e.Name, idle, 5*time.Second, active)
		if err != nil {
			return ctrl.Result{}, err
		}
		if stop && !active {
			desired = 0
		}
	}
	core.SetSuspended(&e.Status.Conditions, e.Generation, suspended, reason)
	if suspended {
		desired = 0
	}
	additional := desired*int32(len(e.Spec.Revisions)) - before.Status.Replicas
	if additional > 0 {
		if r.Options.Admitter == nil {
			return fail(api.ReasonQuotaExceeded, "Meter admission is not configured")
		}
		request := core.AdmissionRequest{Tenant: e.Namespace, Product: "inference-endpoint", GPUCount: compute.GPUCount * additional, CPUMillis: compute.Resources.Requests.Cpu().MilliValue() * int64(additional), MemoryBytes: compute.Resources.Requests.Memory().Value() * int64(additional)}
		if cl.Name != "management" || r.Options.ServiceMonitors {
			request.CPUMillis += 25 * int64(additional)
			request.MemoryBytes += (32 << 20) * int64(additional)
		}
		if e.Spec.GPU != nil {
			request.GPUClass = e.Spec.GPU.Class
		}
		response, err := r.Options.Admitter.Admit(ctx, request)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !response.Allowed {
			return fail(api.ReasonQuotaExceeded, response.Reason)
		}
	}
	if _, err := core.EnsureNamespace(ctx, cl); err != nil {
		return ctrl.Result{}, err
	}
	policy := NetworkPolicy(&e, cl.TenantNamespace, r.Options)
	if cl.Name != "management" {
		AllowRemoteIngress(policy, r.Options)
	}
	if err := ConfigureEgress(policy, r.Options); err != nil {
		return fail(api.ReasonModelLoad, err.Error())
	}
	if err := core.Apply(ctx, cl.Client, policy); err != nil {
		return ctrl.Result{}, err
	}
	tokenSecret := ""
	if cl.Name != "management" {
		tokenSecret, err = r.backendToken(ctx, &e, cl.Client, cl.TenantNamespace)
		if err != nil {
			return ctrl.Result{}, err
		}
	}
	e.Status.Revisions = nil
	e.Status.Replicas = 0
	e.Status.ReadyReplicas = 0
	e.Status.Reason = ""
	e.Status.Message = ""
	for i, rev := range e.Spec.Revisions {
		d, svc, err := RenderRevision(&e, rev.Name, cl.TenantNamespace, artifacts[i], adapters, compute, desired, r.Options)
		if err != nil {
			return fail(api.ReasonModelLoad, err.Error())
		}
		url := fmt.Sprintf("http://%s.%s.svc:8000", svc.Name, svc.Namespace)
		if cl.Name != "management" {
			ingress, remoteURL, err := ConfigureRemote(&e, d, svc, tokenSecret, r.Options)
			if err != nil {
				return fail(api.ReasonModelLoad, err.Error())
			}
			if err := core.Apply(ctx, cl.Client, ingress); err != nil {
				return ctrl.Result{}, err
			}
			url = remoteURL
		}
		if err := core.Apply(ctx, cl.Client, d); err != nil {
			if apierrors.IsForbidden(err) {
				return fail(api.ReasonQuotaExceeded, err.Error())
			}
			return ctrl.Result{}, err
		}
		if err := core.Apply(ctx, cl.Client, svc); err != nil {
			return ctrl.Result{}, err
		}
		if r.Options.ServiceMonitors {
			if err := core.Apply(ctx, cl.Client, ServiceMonitor(&e, cl.TenantNamespace, rev.Name)); err != nil {
				return ctrl.Result{}, err
			}
		}
		var current appsv1.Deployment
		if err := cl.Client.Get(ctx, client.ObjectKeyFromObject(d), &current); err != nil {
			return ctrl.Result{}, err
		}
		ready := current.Status.ReadyReplicas
		if current.Status.ObservedGeneration < current.Generation || current.Status.UpdatedReplicas < desired {
			ready = 0
		}
		e.Status.Revisions = append(e.Status.Revisions, api.RevisionStatus{Name: rev.Name, Digest: artifacts[i].Digest, Weight: rev.Weight, Mirror: rev.Mirror, Replicas: desired, ReadyReplicas: ready, ServiceURL: url})
		e.Status.Replicas += desired
		e.Status.ReadyReplicas += ready
	}
	keep := map[string]bool{}
	for _, rev := range e.Spec.Revisions {
		keep[RevisionName(&e, rev.Name)] = true
	}
	for _, list := range revisionLists() {
		revisionKeep := keep
		if list.GetObjectKind().GroupVersionKind().Kind == "ServiceMonitorList" && !r.Options.ServiceMonitors {
			revisionKeep = nil
		}
		if _, err := core.PruneList(ctx, cl.Client, list, cl.TenantNamespace, selector, revisionKeep); err != nil {
			return ctrl.Result{}, err
		}
	}
	var pods corev1.PodList
	if desired > 0 {
		if err := cl.Client.List(ctx, &pods, client.InNamespace(cl.TenantNamespace), client.MatchingLabels(selector)); err != nil {
			return ctrl.Result{}, err
		}
		currentPods := make([]corev1.Pod, 0, len(pods.Items))
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp == nil && keep[pod.Labels["ai.aenix.io/revision-id"]] {
				currentPods = append(currentPods, pod)
			}
		}
		if reason, message := PodFailure(currentPods); reason != "" {
			return fail(reason, message)
		}
	}
	e.Status.State = api.EndpointLoading
	if desired == 0 {
		e.Status.State = api.EndpointIdle
	} else if e.Status.ReadyReplicas == e.Status.Replicas {
		e.Status.State = api.EndpointReady
	} else if active {
		e.Status.State = api.EndpointActivating
	} else if before.Status.State == api.EndpointReady {
		e.Status.State = api.EndpointScaling
	}
	if active && (before.Status.State == api.EndpointIdle || before.Status.Replicas == 0) {
		now := metav1.Now()
		e.Status.LastActivationTime = &now
	}
	if e.Status.State == api.EndpointReady && lease.Name != "" {
		if err := r.Delete(ctx, &lease, client.Preconditions{UID: &lease.UID, ResourceVersion: &lease.ResourceVersion}); err != nil {
			return ctrl.Result{}, err
		}
	}
	e.Status.PublishedName = ""
	if e.Spec.Publish != nil {
		e.Status.PublishedName = e.Spec.Publish.Name
	}
	return finish()
}

func revisionLists() []client.ObjectList {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("monitoring.coreos.com/v1")
	list.SetKind("ServiceMonitorList")
	return []client.ObjectList{&appsv1.DeploymentList{}, &corev1.ServiceList{}, &networkingv1.IngressList{}, list}
}
