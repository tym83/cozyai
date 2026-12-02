package gpupod

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/usage"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type Reconciler struct {
	client.Client
	Resolver         workload.ClusterResolver
	Admitter         core.Admitter
	Recorder         record.EventRecorder
	CatalogNamespace string
	Config           Config
}

// Setup registers the reconciler; remote status is polled because remote
// clusters are dynamic and are not part of the management manager's cache.
func Setup(mgr ctrl.Manager, opts core.Options) error {
	opts = opts.WithDefaults()
	resolver := opts.Resolver
	if resolver == nil {
		resolver = &workload.SecretResolver{Management: mgr.GetClient(), Scheme: mgr.GetScheme()}
	}
	r := &Reconciler{Client: mgr.GetClient(), Resolver: resolver, Admitter: opts.Admitter, Recorder: mgr.GetEventRecorderFor("gpupod"), CatalogNamespace: opts.ControllerNamespace,
		Config: Config{ProxyDomain: opts.GPUPodProxyDomain, HostTemplate: opts.GPUPodHostTemplate, IngressClass: opts.GPUPodIngressClass, TLSSecret: opts.GPUPodTLSSecret, ClusterIssuer: opts.GPUPodClusterIssuer, SSHImage: opts.GPUPodSSHImage}}
	return ctrl.NewControllerManagedBy(mgr).For(&api.GPUPod{}).Complete(r)
}

func (r *Reconciler) save(ctx context.Context, p, before *api.GPUPod, phase api.GPUPodPhase, reason, message string) (ctrl.Result, error) {
	p.Status.Phase = phase
	p.Status.ObservedGeneration = p.Generation
	p.Status.Message = message
	p.Status.Reason = ""
	switch api.EndpointFailureReason(reason) {
	case api.ReasonNoCapacity, api.ReasonQuotaExceeded, api.ReasonImagePull, api.ReasonModelLoad, api.ReasonUnapproved:
		p.Status.Reason = api.EndpointFailureReason(reason)
	}
	core.SetCondition(&p.Status.Conditions, p.Generation, api.ConditionReady, phase == api.GPUPodRunning, reason, message)
	if r.Recorder != nil && (before.Status.Phase != phase || before.Status.Message != message) {
		typ := corev1.EventTypeNormal
		if phase == api.GPUPodFailed {
			typ = corev1.EventTypeWarning
		}
		r.Recorder.Event(p, typ, reason, fmt.Sprintf("%s: %s", phase, message))
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, r.Status().Patch(ctx, p, client.MergeFrom(before))
}

func prune(ctx context.Context, c client.Client, p *api.GPUPod, ns string, keep map[string]bool) (int, error) {
	total := 0
	for _, list := range []client.ObjectList{&corev1.PodList{}, &netv1.IngressList{}, &corev1.ServiceList{}, &corev1.ConfigMapList{}, &netv1.NetworkPolicyList{}} {
		kind := fmt.Sprintf("%T", list)
		kind = strings.TrimSuffix(kind, "List")
		names := map[string]bool{}
		for key := range keep {
			if strings.HasPrefix(key, kind+"/") {
				names[strings.TrimPrefix(key, kind+"/")] = true
			}
		}
		n, err := core.PruneList(ctx, c, list, ns, selector(p), names)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var p api.GPUPod
	if err := r.Get(ctx, req.NamespacedName, &p); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if p.DeletionTimestamp != nil && !controllerutil.ContainsFinalizer(&p, api.FinalizerWorkload) {
		return ctrl.Result{}, nil
	}
	before := p.DeepCopy()
	suspended, suspendReason := core.Suspension(&p, p.Spec.Suspended)
	core.SetSuspended(&p.Status.Conditions, p.Generation, suspended, suspendReason)
	cl, err := r.Resolver.Resolve(ctx, p.Namespace)
	if err != nil {
		if core.IsNoCluster(err) {
			return r.save(ctx, &p, before, api.GPUPodPending, "NoWorkloadCluster", err.Error())
		}
		return ctrl.Result{}, err
	}
	if cl.Name == "management" {
		return r.save(ctx, &p, before, api.GPUPodFailed, "InvalidPlacement", "GPUPods require a workload cluster")
	}
	if p.Status.Workload.Cluster != "" && (p.Status.Workload.Cluster != cl.Name || p.Status.Workload.Namespace != cl.TenantNamespace) {
		return r.save(ctx, &p, before, api.GPUPodFailed, "PlacementChanged", "restore the original workload cluster before cleanup or migration")
	}
	if p.DeletionTimestamp != nil || suspended {
		remaining, err := prune(ctx, cl.Client, &p, cl.TenantNamespace, nil)
		if err != nil {
			return ctrl.Result{}, err
		}
		p.Status.Endpoints = nil
		p.Status.SSH = ""
		p.Status.StartedAt = nil
		if remaining > 0 {
			return r.save(ctx, &p, before, api.GPUPodStopping, "Stopping", "waiting for workload deletion and meter acknowledgement")
		}
		if p.DeletionTimestamp != nil {
			original := p.DeepCopy()
			controllerutil.RemoveFinalizer(&p, api.FinalizerWorkload)
			return ctrl.Result{}, r.Patch(ctx, &p, client.MergeFrom(original))
		}
		return r.save(ctx, &p, before, api.GPUPodStopped, "Stopped", "network volume retained; ephemeral disk discarded")
	}
	if !controllerutil.ContainsFinalizer(&p, api.FinalizerWorkload) {
		original := p.DeepCopy()
		controllerutil.AddFinalizer(&p, api.FinalizerWorkload)
		if err := r.Patch(ctx, &p, client.MergeFrom(original)); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Persist placement before creating remote objects so finalization cannot
	// silently switch clusters after a resolver reconfiguration.
	if p.Status.Workload.Cluster == "" {
		p.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: cl.TenantNamespace}
		return r.save(ctx, &p, before, api.GPUPodPending, "Pending", "workload placement recorded")
	}
	var template *api.GPUPodTemplateSpec
	if p.Spec.Template != nil {
		ref := *p.Spec.Template
		pinned := p.Status.Template != nil && p.Status.Template.ID == ref.ID && (ref.Version == "" || ref.Version == p.Status.Template.Version)
		if pinned {
			ref = *p.Status.Template
		}
		ns := r.CatalogNamespace
		if ns == "" {
			ns = core.DefaultControllerNamespace
		}
		template, err = ResolveTemplate(ctx, r.Client, ns, ref, pinned)
		if err != nil {
			return r.save(ctx, &p, before, api.GPUPodFailed, "TemplateUnavailable", err.Error())
		}
		if !pinned {
			p.Status.Template = &api.TemplateRef{ID: template.ID, Version: template.Version}
			return r.save(ctx, &p, before, api.GPUPodPending, "TemplateResolved", "template version pinned")
		}
	}
	if p.Spec.Template == nil && p.Status.Template != nil {
		p.Status.Template = nil
		return r.save(ctx, &p, before, api.GPUPodPending, "CustomImage", "template attribution cleared for custom image")
	}
	s := effectiveSpec(&p, template)
	if s.Image == "" {
		return r.save(ctx, &p, before, api.GPUPodFailed, "InvalidSpec", "image is required")
	}
	claim := ""
	if s.NetworkVolume != nil {
		var v api.NetworkVolume
		if err := r.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: s.NetworkVolume.Name}, &v); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
			return r.save(ctx, &p, before, api.GPUPodPending, "VolumePending", "NetworkVolume not found in this tenant")
		}
		if v.DeletionTimestamp != nil || v.Status.ClaimName == "" || v.Status.Workload != p.Status.Workload {
			return r.save(ctx, &p, before, api.GPUPodPending, "VolumePending", "NetworkVolume is not provisioned in this workload cluster")
		}
		var pvc corev1.PersistentVolumeClaim
		if err := cl.Client.Get(ctx, client.ObjectKey{Namespace: cl.TenantNamespace, Name: v.Status.ClaimName}, &pvc); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
			return r.save(ctx, &p, before, api.GPUPodPending, "VolumePending", "waiting for the network volume PVC")
		}
		if pvc.DeletionTimestamp != nil {
			return r.save(ctx, &p, before, api.GPUPodPending, "VolumePending", "PVC is terminating")
		}
		claim = v.Status.ClaimName // Pending PVCs are allowed: WaitForFirstConsumer needs a pod.
	}
	compute, err := core.ResolveCompute(ctx, r.Client, s.GPU, s.CPU)
	if err != nil {
		return r.save(ctx, &p, before, api.GPUPodFailed, string(api.ReasonNoCapacity), err.Error())
	}
	pod, objects, err := Render(&p, s, compute, claim, cl.TenantNamespace, r.Config)
	if err != nil {
		return r.save(ctx, &p, before, api.GPUPodFailed, "InvalidSpec", err.Error())
	}
	var current corev1.Pod
	err = cl.Client.Get(ctx, client.ObjectKeyFromObject(pod), &current)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if exists && (current.DeletionTimestamp != nil || current.Annotations[specHash] != pod.Annotations[specHash] || podDrift(&current, pod)) {
		if current.DeletionTimestamp == nil {
			if err := core.DeleteIgnoreNotFound(ctx, cl.Client, &current); err != nil {
				return ctrl.Result{}, err
			}
		}
		p.Status.Endpoints = nil
		p.Status.SSH = ""
		p.Status.StartedAt = nil
		return r.save(ctx, &p, before, api.GPUPodStopping, "Replacing", "waiting for previous pod and its meter finalizer")
	}
	if !exists {
		if r.Admitter == nil {
			return r.save(ctx, &p, before, api.GPUPodPending, "AdmissionUnavailable", "configure the meter admission service before starting workloads")
		}
		ar := core.AdmissionRequest{Tenant: p.Namespace, Product: string(usage.ProductGPUPod), CapacityClass: string(s.CapacityClass), GPUCount: compute.GPUCount}
		if ar.CapacityClass == "" {
			ar.CapacityClass = string(api.CapacityOnDemand)
		}
		if s.GPU != nil {
			ar.GPUClass = s.GPU.Class
		}
		for _, container := range pod.Spec.Containers {
			cpu := container.Resources.Requests[corev1.ResourceCPU]
			mem := container.Resources.Requests[corev1.ResourceMemory]
			ar.CPUMillis += cpu.MilliValue()
			ar.MemoryBytes += mem.Value()
		}
		admission, err := r.Admitter.Admit(ctx, ar)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !admission.Allowed {
			return r.save(ctx, &p, before, api.GPUPodPending, "AdmissionDenied", admission.Reason)
		}
	}
	if _, err := core.EnsureNamespace(ctx, cl); err != nil {
		return ctrl.Result{}, err
	}
	keep := map[string]bool{fmt.Sprintf("%T/%s", pod, pod.Name): true}
	for _, obj := range objects {
		keep[fmt.Sprintf("%T/%s", obj, obj.GetName())] = true
		if err := core.Apply(ctx, cl.Client, obj); err != nil {
			return ctrl.Result{}, err
		}
	}
	if _, err := prune(ctx, cl.Client, &p, cl.TenantNamespace, keep); err != nil {
		return ctrl.Result{}, err
	}
	// Preserve Kueue's admission mutations. An immutable spec change replaces
	// the pod; the original apply owns its fields until that lifetime ends.
	if !exists {
		if err := core.Apply(ctx, cl.Client, pod); err != nil {
			reason := "CreateFailed"
			if apierrors.IsForbidden(err) {
				reason = string(api.ReasonQuotaExceeded)
			}
			result, patchErr := r.save(ctx, &p, before, api.GPUPodFailed, reason, err.Error())
			if patchErr != nil {
				return result, patchErr
			}
			return result, err
		}
		current = *pod
	}
	p.Status.PodName = pod.Name
	p.Status.Endpoints = nil
	p.Status.SSH = ""
	for _, obj := range objects {
		switch o := obj.(type) {
		case *netv1.Ingress:
			p.Status.Endpoints = append(p.Status.Endpoints, api.PortEndpoint{Port: o.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Port.Number, URL: "https://" + o.Spec.Rules[0].Host})
		case *corev1.Service:
			if o.Spec.Type != corev1.ServiceTypeLoadBalancer {
				continue
			}
			var svc corev1.Service
			if err := cl.Client.Get(ctx, client.ObjectKeyFromObject(o), &svc); err != nil {
				return ctrl.Result{}, err
			}
			if len(svc.Status.LoadBalancer.Ingress) == 0 {
				continue
			}
			lb := svc.Status.LoadBalancer.Ingress[0]
			host := lb.Hostname
			if host == "" {
				host = lb.IP
			}
			if host == "" {
				continue
			}
			port := o.Spec.Ports[0].Port
			url := net.JoinHostPort(host, strconv.Itoa(int(port)))
			p.Status.Endpoints = append(p.Status.Endpoints, api.PortEndpoint{Port: port, URL: url})
			if port == 2222 && len(s.SSHPublicKeys) > 0 {
				p.Status.SSH = "ssh://cozy@" + url
			}
		}
	}
	phase, reason, message := podState(&current)
	p.Status.StartedAt = current.Status.StartTime
	return r.save(ctx, &p, before, phase, reason, message)
}

func podState(p *corev1.Pod) (api.GPUPodPhase, string, string) {
	if p.Status.Phase == corev1.PodFailed {
		return api.GPUPodFailed, "WorkloadFailed", p.Status.Message
	}
	for _, s := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
		if s.State.Waiting != nil {
			switch s.State.Waiting.Reason {
			case "ImagePullBackOff", "ErrImagePull", "InvalidImageName":
				return api.GPUPodFailed, string(api.ReasonImagePull), s.State.Waiting.Message
			case "CrashLoopBackOff":
				return api.GPUPodFailed, "WorkloadFailed", s.State.Waiting.Message
			}
		}
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == "Unschedulable" {
			return api.GPUPodPending, string(api.ReasonNoCapacity), c.Message
		}
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue && p.Status.Phase == corev1.PodRunning {
			return api.GPUPodRunning, "Running", "workload is ready"
		}
	}
	return api.GPUPodStarting, "Starting", "waiting for pod readiness"
}

// Images and metering labels are mutable outside the controller.
// Replace a drifted pod through the same metering-safe path as a spec update.
func podDrift(current, desired *corev1.Pod) bool {
	for key, value := range desired.Labels {
		if current.Labels[key] != value {
			return true
		}
	}
	if len(current.Spec.Containers) != len(desired.Spec.Containers) {
		return true
	}
	for i, c := range desired.Spec.Containers {
		if current.Spec.Containers[i].Name != c.Name || current.Spec.Containers[i].Image != c.Image {
			return true
		}
	}
	return false
}
