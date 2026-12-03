// Package gitops implements the shared read-only and manifest export contracts.
package gitops

import (
	"encoding/json"
	"fmt"
	"net/http"

	api "github.com/tym83/cozyai/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const Code = "managed_by_gitops"

type Conflict struct{ Message string }

func (e *Conflict) Error() string { return e.Message }

// CheckWrite must receive the stored object, never the caller's replacement.
// Callers must retain its resourceVersion when updating to close the read/write race.
func CheckWrite(old metav1.Object, kind string) error {
	if old.GetAnnotations()[api.AnnotationManagedBy] == api.ManagedByGitOps {
		return &Conflict{Message: fmt.Sprintf("%s %s/%s is managed from Git; change it in the repository", kind, old.GetNamespace(), old.GetName())}
	}
	return nil
}
func WriteConflict(w http.ResponseWriter, err *Conflict) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": Code, "message": err.Message}})
}

// Manifest preserves declarative metadata and spec, never runtime state or credentials.
func Manifest(obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if obj.GroupVersionKind().Group != "ai.aenix.io" {
		return nil, fmt.Errorf("only ai.aenix.io objects can be exported")
	}
	out := obj.DeepCopy()
	delete(out.Object, "status")
	for _, k := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "deletionTimestamp", "deletionGracePeriodSeconds", "managedFields", "ownerReferences", "finalizers", "selfLink"} {
		unstructured.RemoveNestedField(out.Object, "metadata", k)
	}
	a := out.GetAnnotations()
	delete(a, "kubectl.kubernetes.io/last-applied-configuration")
	delete(a, api.AnnotationUsageSuspended)
	delete(a, "ai.aenix.io/issued-at")
	out.SetAnnotations(a)
	return out, nil
}
