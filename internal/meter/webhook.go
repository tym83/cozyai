package meter

import (
	"encoding/json"
	"net/http"
	"reflect"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/usage"
	admission "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Webhook checks workload creation and spec changes. Metadata/status updates,
// deletion and suspension remain possible while admission is blocked.
type Webhook struct{ Service *Service }

func (h Webhook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var review admission.AdmissionReview
	if err := decode(w, r, &review); err != nil || review.Request == nil {
		http.Error(w, "invalid AdmissionReview", 400)
		return
	}
	req := review.Request
	response := &admission.AdmissionResponse{UID: req.UID, Allowed: true}
	defer func() {
		reply(w, 200, admission.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Response: response})
	}()
	if req.Operation == admission.Delete || req.SubResource != "" {
		return
	}
	var body struct {
		Spec struct {
			Task          api.TrainingTask    `json:"task"`
			GPU           *api.GPURequest     `json:"gpu"`
			CPU           *api.CPURequest     `json:"cpu"`
			Resources     api.CPURequest      `json:"resources"`
			CapacityClass usage.CapacityClass `json:"capacityClass"`
			Suspended     bool                `json:"suspended"`
		} `json:"spec"`
	}
	deny := func(reason string) {
		response.Allowed = false
		response.Result = &metav1.Status{Code: 402, Reason: metav1.StatusReasonForbidden, Message: reason}
	}
	if err := json.Unmarshal(req.Object.Raw, &body); err != nil {
		deny("InvalidWorkload")
		return
	}
	if body.Spec.Suspended {
		return
	}
	if req.Operation == admission.Update {
		var previous, current map[string]any
		if json.Unmarshal(req.OldObject.Raw, &previous) != nil || json.Unmarshal(req.Object.Raw, &current) != nil {
			deny("InvalidWorkload")
			return
		}
		if reflect.DeepEqual(previous["spec"], current["spec"]) {
			return
		}
	}
	input := AdmissionRequest{Tenant: req.Namespace, CapacityClass: body.Spec.CapacityClass}
	if input.CapacityClass == "" {
		input.CapacityClass = usage.CapacityOnDemand
	}
	switch req.Kind.Kind {
	case "AITrainingJob":
		input.Product = usage.ProductGPUPod
		input.CapacityClass = usage.CapacityInterruptible
		input.GPUClass = body.Spec.Task.GPU.Class
		input.GPUCount = max(1, body.Spec.Task.GPU.Count) * body.Spec.Task.Nodes
		input.CPUMillis = 1000 * int64(body.Spec.Task.Nodes)
		input.MemoryBytes = 4 * 1024 * 1024 * 1024 * int64(body.Spec.Task.Nodes)
		if body.Spec.Task.NodeResources != nil {
			input.CPUMillis = body.Spec.Task.NodeResources.CPU.MilliValue() * int64(body.Spec.Task.Nodes)
			input.MemoryBytes = body.Spec.Task.NodeResources.Memory.Value() * int64(body.Spec.Task.Nodes)
		}
	case "GPUPod":
		input.Product = usage.ProductGPUPod
	case "ServerlessEndpoint":
		input.Product = usage.ProductServerlessWorker
	case "InferenceEndpoint":
		input.Product = usage.ProductInferenceEndpoint
	case "SandboxPool":
		input.Product = usage.ProductSandboxWarm
	default:
		deny("UnsupportedWorkload")
		return
	}
	if body.Spec.GPU != nil {
		input.GPUClass = body.Spec.GPU.Class
		input.GPUCount = body.Spec.GPU.Count
	}
	if body.Spec.CPU != nil {
		input.CPUMillis = body.Spec.CPU.CPU.MilliValue()
		input.MemoryBytes = body.Spec.CPU.Memory.Value()
	}
	if input.Product == usage.ProductSandboxWarm {
		input.CPUMillis = body.Spec.Resources.CPU.MilliValue()
		input.MemoryBytes = body.Spec.Resources.Memory.Value()
	}
	result, err := h.Service.Admit(r.Context(), input, time.Now())
	if err != nil {
		deny("AdmissionUnavailable")
		response.Result.Code = 503
		return
	}
	if !result.Allowed {
		deny(result.Reason)
	}
}
