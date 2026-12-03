package sandboxapi

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	sb "github.com/tym83/cozyai/internal/sandbox"
	admissionv1 "k8s.io/api/admission/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// admitPod is called by the workload API server, before every sandbox pod
// CREATE. A shared Lease holds a rolling one-minute creation window, enforcing
// replenishPerMinute across replicas, claims, failures and controller restarts.
// Webhook clients cannot send custom headers; the random per-tenant URL token
// authenticates them over public HTTPS. Never log the request URL.
func (s *Server) admitPod(w http.ResponseWriter, r *http.Request) {
	tenant := r.PathValue("tenant")
	var secret corev1.Secret
	if err := s.Management.Get(r.Context(), client.ObjectKey{Namespace: tenant, Name: sb.WebhookSecret}, &secret); err != nil || subtle.ConstantTimeCompare(secret.Data["token"], []byte(r.PathValue("token"))) != 1 {
		fail(w, 401, "invalid_webhook_token", "Invalid webhook token")
		return
	}
	var review admissionv1.AdmissionReview
	if err := decode(w, r, &review); err != nil || review.Request == nil {
		fail(w, 400, "invalid_review", "AdmissionReview required")
		return
	}
	req := review.Request
	response := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: false, Result: &metav1.Status{Message: "Sandbox creation denied"}}
	reply := func() {
		writeJSON(w, 200, admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Response: response})
	}
	if req.Operation != admissionv1.Create || req.Resource.Group != "" || req.Resource.Resource != "pods" || req.Namespace != tenant {
		response.Result.Message = "Invalid admission target"
		reply()
		return
	}
	var pod corev1.Pod
	if json.Unmarshal(req.Object.Raw, &pod) != nil {
		reply()
		return
	}
	var pool api.SandboxPool
	if err := s.Management.Get(r.Context(), client.ObjectKey{Namespace: tenant, Name: pod.Labels[api.LabelSandboxPool]}, &pool); err != nil || string(pool.UID) != pod.Labels[sb.PoolUID] {
		response.Result.Message = "Pool no longer exists"
		reply()
		return
	}
	if suspended, _ := core.Suspension(&pool, pool.Spec.Suspended); suspended || pool.DeletionTimestamp != nil {
		response.Result.Message = "Pool suspended"
		reply()
		return
	}
	if req.DryRun != nil && *req.DryRun {
		response.Allowed = true
		reply()
		return
	}
	rate := pool.Spec.WarmPool.ReplenishPerMinute
	if rate <= 0 {
		rate = 10
	}
	key := client.ObjectKey{Namespace: tenant, Name: sb.Name(&pool) + "-refill"}
	for range 8 {
		var lease coordinationv1.Lease
		err := s.Management.Get(r.Context(), key, &lease)
		missing := apierrors.IsNotFound(err)
		if err != nil && !missing {
			response.Result.Message = "Refill accounting unavailable"
			reply()
			return
		}
		if missing {
			lease = coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: tenant, Name: key.Name, Labels: map[string]string{sb.PoolUID: string(pool.UID)}, OwnerReferences: []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "SandboxPool", Name: pool.Name, UID: pool.UID}}}}
		}
		var times []int64
		if raw := lease.Annotations["ai.aenix.io/refill-window"]; raw != "" {
			if json.Unmarshal([]byte(raw), &times) != nil {
				response.Result.Message = "Invalid refill accounting"
				reply()
				return
			}
		}
		now := time.Now().UnixNano()
		live := []int64{}
		for _, at := range times {
			if now-at < int64(time.Minute) {
				live = append(live, at)
			}
		}
		if len(live) >= int(rate) {
			response.Result = &metav1.Status{Code: 429, Reason: metav1.StatusReasonTooManyRequests, Message: "Sandbox replenishment limited to " + strconv.Itoa(int(rate)) + " pods/minute"}
			reply()
			return
		}
		live = append(live, now)
		data, _ := json.Marshal(live)
		if lease.Annotations == nil {
			lease.Annotations = map[string]string{}
		}
		lease.Annotations["ai.aenix.io/refill-window"] = string(data)
		if missing {
			err = s.Management.Create(r.Context(), &lease)
		} else {
			err = s.Management.Update(r.Context(), &lease)
		}
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			continue
		}
		if err != nil {
			response.Result.Message = "Refill accounting unavailable"
			reply()
			return
		}
		response.Allowed = true
		response.Result = nil
		reply()
		return
	}
	response.Result.Message = "Refill accounting contention; retry"
	reply()
}
