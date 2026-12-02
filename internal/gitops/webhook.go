package gitops

import (
	"context"
	"encoding/json"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Validator exempts only explicitly configured reconcilers and GitOps identities.
// Public APIs must still use CheckWrite, including when running as a trusted user.
type Validator struct{ TrustedUsers map[string]bool }

func (v *Validator) Handle(_ context.Context, req admission.Request) admission.Response {
	if req.Resource.Group != "ai.aenix.io" || (req.Operation != admissionv1.Update && req.Operation != admissionv1.Delete) {
		return admission.Allowed("")
	}
	if v.TrustedUsers[req.UserInfo.Username] {
		return admission.Allowed("")
	}
	if len(req.OldObject.Raw) == 0 {
		return admission.Errored(http.StatusBadRequest, fmtError("stored object is required"))
	}
	old := &unstructured.Unstructured{}
	if err := json.Unmarshal(req.OldObject.Raw, &old.Object); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if err := CheckWrite(old, req.Kind.Kind); err != nil {
		return admission.Response{AdmissionResponse: admissionv1.AdmissionResponse{Allowed: false, Result: &metav1.Status{Status: metav1.StatusFailure, Code: http.StatusConflict, Reason: metav1.StatusReasonConflict, Message: Code + ": " + err.Error()}}}
	}
	return admission.Allowed("")
}

type fmtError string

func (e fmtError) Error() string { return string(e) }
