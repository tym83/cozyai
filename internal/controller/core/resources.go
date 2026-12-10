package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"text/template"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/tym83/cozyai/api/v1alpha1"
)

// LocalQueueName is the Kueue LocalQueue the controller creates in every
// managed namespace of a workload cluster. Interruptible workloads carry
// it in label kueue.x-k8s.io/queue-name.
const LocalQueueName = "cozyai"

// LabelKueueQueue is the Kueue queue label.
const LabelKueueQueue = "kueue.x-k8s.io/queue-name"

// Billable returns the label that hands a pod to the meter agent.
func Billable() map[string]string { return map[string]string{api.LabelBillable: "true"} }

// ErrUnknownGPUClass means a request names a GPUClass that does not exist.
type ErrUnknownGPUClass struct{ Class string }

func (e ErrUnknownGPUClass) Error() string { return fmt.Sprintf("GPUClass %q not found", e.Class) }

// Compute is what a GPU or CPU request turns into on a pod.
type Compute struct {
	Resources   corev1.ResourceRequirements
	Tolerations []corev1.Toleration
	// ResourceName is the extended resource of the GPU class, empty for CPU.
	ResourceName corev1.ResourceName
	GPUCount     int32
}

// ResolveCompute turns a GPU request into the extended resource and
// tolerations of its GPUClass (read from the management cluster), or a CPU
// request into cpu and memory. GPU containers also get a modest CPU and
// memory request so that they schedule predictably. CPU-only workloads use
// explicit limits so LimitRanges cannot inject a limit below their CPU request.
func ResolveCompute(ctx context.Context, mgmt client.Reader, gpu *api.GPURequest, cpu *api.CPURequest) (Compute, error) {
	if gpu != nil {
		var gc api.GPUClass
		if err := mgmt.Get(ctx, client.ObjectKey{Name: gpu.Class}, &gc); err != nil {
			if apierrors.IsNotFound(err) {
				return Compute{}, ErrUnknownGPUClass{Class: gpu.Class}
			}
			return Compute{}, err
		}
		if gc.Spec.Source.DevicePlugin == nil {
			return Compute{}, fmt.Errorf("GPUClass %q has no device plugin source", gpu.Class)
		}
		if gc.Spec.Mode == api.GPUModeTimeSlicing && gpu.Count > 1 {
			return Compute{}, fmt.Errorf("time-slicing permits only one share per pod; multiple shares do not guarantee more compute")
		}
		n := gpu.Count
		if n == 0 {
			n = 1
		}
		rn := corev1.ResourceName(gc.Spec.Source.DevicePlugin.ResourceName)
		q := *resource.NewQuantity(int64(n), resource.DecimalSI)
		c := Compute{ResourceName: rn, GPUCount: n, Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{rn: q, corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("4Gi")},
			Limits:   corev1.ResourceList{rn: q},
		}}
		for _, t := range gc.Spec.Tolerations {
			c.Tolerations = append(c.Tolerations, t.Toleration())
		}
		return c, nil
	}
	cr := api.CPURequest{CPU: resource.MustParse("2"), Memory: resource.MustParse("8Gi")}
	if cpu != nil {
		if !cpu.CPU.IsZero() {
			cr.CPU = cpu.CPU
		}
		if !cpu.Memory.IsZero() {
			cr.Memory = cpu.Memory
		}
	}
	return Compute{Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: cr.CPU, corev1.ResourceMemory: cr.Memory},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: cr.CPU, corev1.ResourceMemory: cr.Memory},
	}}, nil
}

// HostData is passed to host name templates.
type HostData struct {
	// Name is the object-specific part, e.g. "<pod>-<port>".
	Name string
	// Tenant is the tenant namespace without the "tenant-" prefix.
	Tenant string
	// Domain is the platform domain.
	Domain string
}

// TenantShort strips the Cozystack "tenant-" prefix.
func TenantShort(ns string) string { return strings.TrimPrefix(ns, "tenant-") }

// DefaultHostTemplate publishes "<name>.<tenant>.<domain>", which matches
// the per-tenant wildcard entry of the stand.
const DefaultHostTemplate = "{{.Name}}.{{.Tenant}}.{{.Domain}}"

// RenderHost renders a host name template.
func RenderHost(tmpl string, d HostData) (string, error) {
	if tmpl == "" {
		tmpl = DefaultHostTemplate
	}
	t, err := template.New("host").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, d); err != nil {
		return "", err
	}
	return strings.ToLower(b.String()), nil
}

// AdmissionRequest is the meter admission request (docs/contracts.md 6.3).
type AdmissionRequest struct {
	Tenant        string `json:"tenant"`
	Product       string `json:"product"`
	GPUClass      string `json:"gpuClass,omitempty"`
	GPUCount      int32  `json:"gpuCount,omitempty"`
	CapacityClass string `json:"capacityClass,omitempty"`
	CPUMillis     int64  `json:"cpuMillis,omitempty"`
	MemoryBytes   int64  `json:"memoryBytes,omitempty"`
}

// AdmissionResponse is the meter's answer.
type AdmissionResponse struct {
	Allowed      bool   `json:"allowed"`
	Reason       string `json:"reason,omitempty"`
	PricePerHour string `json:"pricePerHour,omitempty"`
	Available    string `json:"available,omitempty"`
}

// Admitter asks whether a tenant may start a billable workload.
type Admitter interface {
	Admit(ctx context.Context, req AdmissionRequest) (AdmissionResponse, error)
}

// AllowAll admits everything; used when no meter is configured.
type AllowAll struct{}

// Admit implements Admitter.
func (AllowAll) Admit(context.Context, AdmissionRequest) (AdmissionResponse, error) {
	return AdmissionResponse{Allowed: true}, nil
}

// HTTPAdmitter calls the meter's internal admission API with the
// controller's ServiceAccount token.
type HTTPAdmitter struct {
	URL string
	// TokenFile is the projected ServiceAccount token.
	TokenFile string
	Client    *http.Client
	readFile  func(string) ([]byte, error)
}

// Admit implements Admitter.
func (a *HTTPAdmitter) Admit(ctx context.Context, req AdmissionRequest) (AdmissionResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return AdmissionResponse{}, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.URL, "/")+"/internal/v1/admission", bytes.NewReader(body))
	if err != nil {
		return AdmissionResponse{}, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if a.TokenFile != "" {
		rf := a.readFile
		if rf == nil {
			rf = readFile
		}
		tok, err := rf(a.TokenFile)
		if err != nil {
			return AdmissionResponse{}, fmt.Errorf("read token: %w", err)
		}
		hr.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	hc := a.Client
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return AdmissionResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return AdmissionResponse{}, fmt.Errorf("admission: HTTP %d", resp.StatusCode)
	}
	var out AdmissionResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return AdmissionResponse{}, fmt.Errorf("admission: %w", err)
	}
	return out, nil
}
