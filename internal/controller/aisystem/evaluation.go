// Package aisystem reconciles the enterprise inventory and remote evaluations.
package aisystem

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"

	"go.opentelemetry.io/otel"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/inference"
	"github.com/tym83/cozyai/internal/workload"
)

var errRevisionNotReady = errors.New("pinned revision is not ready")

var imageDigest = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

const (
	evaluationLabel     = "ai.aenix.io/evaluation"
	evaluationFinalizer = "ai.aenix.io/evaluation"
)

type EvaluationReconciler struct {
	client.Client
	Resolver     workload.ClusterResolver
	Image        string
	RedTeamImage string
}

func condition(conditions *[]metav1.Condition, generation int64, ready bool, reason, message string) {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(conditions, metav1.Condition{Type: "Ready", Status: status, Reason: reason, Message: message, ObservedGeneration: generation})
}
func ptr[T any](v T) *T { return &v }
func jobName(e *api.Evaluation) string {
	return fmt.Sprintf("eval-%x", sha256.Sum256([]byte(string(e.UID)+"/"+e.Namespace+"/"+e.Name)))[:37]
}

func (r *EvaluationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, span := otel.Tracer("cozyai").Start(ctx, "aisystem.operation")
	defer span.End()
	var e api.Evaluation
	if err := r.Get(ctx, req.NamespacedName, &e); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if e.DeletionTimestamp.IsZero() && (e.Status.Phase == "Complete" || e.Status.Phase == "Failed") {
		return ctrl.Result{}, nil
	}
	cl, err := r.Resolver.Resolve(ctx, e.Namespace)
	if err != nil {
		e.Status.ObservedGeneration = e.Generation
		e.Status.Phase = "Pending"
		condition(&e.Status.Conditions, e.Generation, false, "WorkloadUnavailable", err.Error())
		return ctrl.Result{RequeueAfter: time.Minute}, r.Status().Update(ctx, &e)
	}
	name := jobName(&e)
	if !e.DeletionTimestamp.IsZero() {
		policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace}}
		if err = cl.Client.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace}}
		if err = cl.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		if err = cl.Client.Get(ctx, client.ObjectKeyFromObject(job), job); err == nil {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		e.Finalizers = remove(e.Finalizers, evaluationFinalizer)
		return ctrl.Result{}, r.Update(ctx, &e)
	}
	if !contains(e.Finalizers, evaluationFinalizer) {
		e.Finalizers = append(e.Finalizers, evaluationFinalizer)
		return ctrl.Result{Requeue: true}, r.Update(ctx, &e)
	}
	if e.Status.Phase == "Complete" || e.Status.Phase == "Failed" {
		return ctrl.Result{}, nil
	}
	target, model, err := r.target(ctx, &e)
	if err != nil {
		if errors.Is(err, errRevisionNotReady) || apierrors.IsNotFound(err) {
			e.Status.Phase = "Pending"
			e.Status.ObservedGeneration = e.Generation
			condition(&e.Status.Conditions, e.Generation, false, "TargetNotReady", err.Error())
			return ctrl.Result{RequeueAfter: 15 * time.Second}, r.Status().Update(ctx, &e)
		}
		return r.fail(ctx, &e, "InvalidTarget", err)
	}
	image := r.Image
	if e.Spec.Suite.Engine != "" {
		image = r.RedTeamImage
	}
	if !imageDigest.MatchString(image) {
		return r.fail(ctx, &e, "InvalidImage", fmt.Errorf("evaluation image must be digest-pinned"))
	}
	job := &batchv1.Job{}
	err = cl.Client.Get(ctx, types.NamespacedName{Namespace: e.Namespace, Name: name}, job)
	if apierrors.IsNotFound(err) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e.Namespace, Labels: map[string]string{api.LabelManaged: "true", api.LabelTenant: e.Namespace, "pod-security.kubernetes.io/enforce": "baseline"}}}
		if err = apply(ctx, cl.Client, ns); err != nil {
			return ctrl.Result{}, err
		}
		desired, err := BuildJob(&e, image, target, model)
		if err != nil {
			return r.fail(ctx, &e, "InvalidSuite", err)
		}
		// Endpoint policies otherwise admit the gateway only. Grant this
		// evaluation pod access solely to its selected revision.
		policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.Namespace, Labels: map[string]string{api.LabelManaged: "true", api.LabelTenant: e.Namespace}}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{api.LabelEndpoint: e.Spec.Endpoint, api.LabelRevision: e.Spec.Revision}}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}, Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{evaluationLabel: name}}}}}}}}
		if err = apply(ctx, cl.Client, policy); err != nil {
			return ctrl.Result{}, err
		}
		if err = apply(ctx, cl.Client, desired); err != nil {
			return ctrl.Result{}, err
		}
		e.Status.Phase = "Running"
		e.Status.JobName = name
		e.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: e.Namespace}
		e.Status.ObservedGeneration = e.Generation
		condition(&e.Status.Conditions, e.Generation, false, "Running", "evaluation job submitted to workload cluster")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, r.Status().Update(ctx, &e)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	statusNeedsUpdate := e.Status.Phase != "Running" || e.Status.JobName != name || e.Status.Workload.Cluster != cl.Name
	e.Status.JobName = name
	e.Status.Workload = api.WorkloadRef{Cluster: cl.Name, Namespace: e.Namespace}
	e.Status.ObservedGeneration = e.Generation
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return r.fail(ctx, &e, "JobFailed", fmt.Errorf("%s", c.Reason))
		}
	}
	if job.Status.Succeeded == 0 {
		if statusNeedsUpdate {
			e.Status.Phase = "Running"
			condition(&e.Status.Conditions, e.Generation, false, "Running", "evaluation job is running")
			return ctrl.Result{RequeueAfter: 10 * time.Second}, r.Status().Update(ctx, &e)
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	var pods corev1.PodList
	if err = cl.Client.List(ctx, &pods, client.InNamespace(e.Namespace), client.MatchingLabels{"job-name": name}); err != nil {
		return ctrl.Result{}, err
	}
	for _, p := range pods.Items {
		if p.Status.Phase != corev1.PodSucceeded {
			continue
		}
		owned := false
		for _, o := range p.OwnerReferences {
			if o.UID == job.UID && o.Kind == "Job" {
				owned = true
			}
		}
		if !owned {
			continue
		}
		for _, s := range p.Status.ContainerStatuses {
			if s.Name != "runner" || s.State.Terminated == nil || s.State.Terminated.ExitCode != 0 {
				continue
			}
			scores, err := ParseScores(s.State.Terminated.Message, e.Spec.Suite.Kind)
			if err != nil {
				return r.fail(ctx, &e, "InvalidResults", err)
			}
			e.Status.Scores = scores
			e.Status.Phase = "Complete"
			e.Status.CompletedAt = ptr(metav1.Now())
			e.Status.ObservedGeneration = e.Generation
			condition(&e.Status.Conditions, e.Generation, true, "Complete", "numeric evaluation results collected")
			return ctrl.Result{}, r.Status().Update(ctx, &e)
		}
	}
	return r.fail(ctx, &e, "MissingResults", fmt.Errorf("completed job has no valid termination results"))
}

func (r *EvaluationReconciler) fail(ctx context.Context, e *api.Evaluation, reason string, err error) (ctrl.Result, error) {
	e.Status.Phase = "Failed"
	e.Status.ObservedGeneration = e.Generation
	condition(&e.Status.Conditions, e.Generation, false, reason, err.Error())
	return ctrl.Result{}, r.Status().Update(ctx, e)
}

func remove(a []string, s string) []string {
	out := []string{}
	for _, v := range a {
		if v != s {
			out = append(out, v)
		}
	}
	return out
}

func contains(a []string, s string) bool {
	for _, v := range a {
		if v == s {
			return true
		}
	}
	return false
}

func apply(ctx context.Context, c client.Client, obj client.Object) error {
	u, _, err := c.Scheme().ObjectKinds(obj)
	if err != nil {
		return err
	}
	raw, err := toMap(obj)
	if err != nil {
		return err
	}
	v := &unstructured.Unstructured{Object: raw}
	v.SetGroupVersionKind(u[0])
	return c.Patch(ctx, v, client.Apply, client.FieldOwner(api.FieldManagerController), client.ForceOwnership)
}

func toMap(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = json.Unmarshal(b, &out)
	return out, err
}

// target refuses stale digests. The target runs directly in the workload
// cluster; the judge is reached only through its single-revision gateway name.
func (r *EvaluationReconciler) target(ctx context.Context, e *api.Evaluation) (string, string, error) {
	var ep api.InferenceEndpoint
	if err := r.Get(ctx, types.NamespacedName{Namespace: e.Namespace, Name: e.Spec.Endpoint}, &ep); err != nil {
		return "", "", err
	}
	model := ""
	found := false
	for _, rev := range ep.Spec.Revisions {
		if rev.Name == e.Spec.Revision && (rev.Digest == "" || rev.Digest == e.Spec.Digest) {
			found = true
			model = rev.Model.Name
		}
	}
	if !found {
		return "", "", fmt.Errorf("revision digest does not match endpoint")
	}
	// Read the revision URL through JSON for compatibility with the controller API extension.
	raw, _ := toMap(ep)
	revs, _, _ := unstructured.NestedSlice(raw, "status", "revisions")
	target := ""
	resolved := false
	for _, v := range revs {
		m, _ := v.(map[string]any)
		if m["name"] == e.Spec.Revision && m["digest"] == e.Spec.Digest {
			target, _ = m["serviceURL"].(string)
			resolved = true
		}
	}
	if resolved && len(ep.Spec.Revisions) == 1 && ep.Status.State == api.EndpointReady && target == "" {
		target = ep.Status.ServiceURL
	}
	if target == "" {
		return "", "", errRevisionNotReady
	}
	if e.Spec.Suite.Kind == "golden" || e.Spec.Suite.Kind == "rag" {
		if e.Spec.Suite.Judge == "" || e.Spec.Suite.JudgeDigest == "" {
			return "", "", fmt.Errorf("judge and judgeDigest are required")
		}
		var endpoints api.InferenceEndpointList
		if err := r.List(ctx, &endpoints, client.InNamespace(e.Namespace)); err != nil {
			return "", "", err
		}
		valid := false
		matches := 0
		for _, judge := range endpoints.Items {
			if judge.Spec.Publish != nil && judge.Spec.Publish.Name == e.Spec.Suite.Judge {
				matches++
			}
			for _, adapter := range judge.Spec.LoRAAdapters {
				if adapter.Name == e.Spec.Suite.Judge {
					matches++
				}
			}

			if judge.Spec.Publish != nil && judge.Spec.Publish.Name == e.Spec.Suite.Judge && len(judge.Spec.Revisions) == 1 && judge.Spec.Revisions[0].Digest == e.Spec.Suite.JudgeDigest && judge.Status.State == api.EndpointReady && len(judge.Status.Revisions) == 1 && judge.Status.Revisions[0].Digest == e.Spec.Suite.JudgeDigest {
				valid = true
			}
		}
		if !valid || matches != 1 {
			return "", "", fmt.Errorf("judge must be a ready, single-revision, digest-pinned gateway endpoint: %w", errRevisionNotReady)
		}
	}
	// Jobs share the workload namespace with the engine. The status URL is
	// the authenticated external proxy; never send evaluation credentials there.
	target = fmt.Sprintf("http://%s.%s.svc:8000/v1", inference.RevisionName(&ep, e.Spec.Revision), e.Namespace)
	return target, model, nil
}

func BuildJob(e *api.Evaluation, image, target, model string) (*batchv1.Job, error) {
	s := e.Spec.Suite
	if s.Bucket == "" || s.Key == "" || s.VersionID == "" || len(s.SHA256) != 64 {
		return nil, fmt.Errorf("suite needs bucket, key, versionID and SHA256")
	}
	if s.Kind != "general" && s.Kind != "golden" && s.Kind != "rag" && s.Kind != safetySuiteKind && s.Kind != "monitoring" {
		return nil, fmt.Errorf("unknown suite kind")
	}
	config, _ := json.Marshal(map[string]any{"evaluation": e.Spec, "targetURL": target, "targetModel": model})
	labels := map[string]string{api.LabelManaged: "true", api.LabelTenant: e.Namespace, api.LabelProduct: "evaluation", api.LabelAISystem: e.Spec.AISystem, api.LabelEndpoint: e.Spec.Endpoint, api.LabelRevision: e.Spec.Revision, evaluationLabel: jobName(e)}
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName(e), Namespace: e.Namespace, Labels: labels}, Spec: batchv1.JobSpec{BackoffLimit: ptr(int32(0)), ActiveDeadlineSeconds: ptr(int64(3600)), Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{AutomountServiceAccountToken: ptr(false), RestartPolicy: corev1.RestartPolicyNever, SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(65532)), FSGroup: ptr(int64(65532)), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}, Containers: []corev1.Container{{Name: "runner", Image: image, Env: []corev1.EnvVar{{Name: "EVALUATION_CONFIG", Value: string(config)}, {Name: "HOME", Value: "/tmp"}}, EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: e.Spec.Credentials}}}}, TerminationMessagePath: "/dev/termination-log", TerminationMessagePolicy: corev1.TerminationMessageReadFile, SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("512Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")}}, VolumeMounts: []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}}}, Volumes: []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr(resource.MustParse("2Gi"))}}}}}}}}, nil
}

func ParseScores(message, kind string) (map[string]float64, error) {
	var result struct {
		Scores map[string]float64 `json:"scores"`
	}
	if len(message) > 4096 {
		return nil, fmt.Errorf("results too large")
	}
	if err := json.Unmarshal([]byte(message), &result); err != nil {
		return nil, err
	}
	if len(result.Scores) == 0 || len(result.Scores) > 32 {
		return nil, fmt.Errorf("invalid metric count")
	}
	for k, v := range result.Scores {
		if k == "" || len(k) > 128 || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("invalid metric")
		}
	}
	required := map[string][]string{"golden": {"score"}, "rag": {"faithfulness", "context_recall"}, safetySuiteKind: {failureRateMetric}, "monitoring": {"drift", "quality", failureRateMetric}}
	for _, k := range required[kind] {
		v, ok := result.Scores[k]
		if !ok || v < 0 || v > 1 {
			return nil, fmt.Errorf("missing or invalid %s", k)
		}
	}
	return result.Scores, nil
}
