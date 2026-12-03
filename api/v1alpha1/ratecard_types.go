package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GPUPrice is the price of one GPU of a class per second.
type GPUPrice struct {
	OnDemandPerSecond Price `json:"onDemandPerSecond"`
	// +optional
	InterruptiblePerSecond *Price `json:"interruptiblePerSecond,omitempty"`
	// WarmNodePerSecond is the reserve price per GPU of a warm ComputePlane
	// node and of idle serverless workers kept by minWorkers.
	// +optional
	WarmNodePerSecond *Price `json:"warmNodePerSecond,omitempty"`
}

// TokenPrice is the price of a model's tokens per million.
type TokenPrice struct {
	InputPerMillion  Price `json:"inputPerMillion"`
	OutputPerMillion Price `json:"outputPerMillion"`
	// CachedInputPerMillion applies to prefix-cache hits; unset means the
	// input price.
	// +optional
	CachedInputPerMillion *Price `json:"cachedInputPerMillion,omitempty"`
	// CacheWriteInputPerMillion prices cache creation; unset uses input price.
	// +optional
	CacheWriteInputPerMillion *Price `json:"cacheWriteInputPerMillion,omitempty"`
}

// ExternalTokenPrices separates provider model namespaces from internal models.
type ExternalTokenPrices struct {
	// +optional
	Azure map[string]TokenPrice `json:"azure,omitempty"`
	// +optional
	Bedrock map[string]TokenPrice `json:"bedrock,omitempty"`
}

// ComputePrice prices CPU and memory of CPU-only workloads.
type ComputePrice struct {
	VCPUPerSecond   Price `json:"vcpuPerSecond"`
	MemoryGiBSecond Price `json:"memoryGiBPerSecond"`
}

// StoragePrice is the price of a storage class per GiB-hour.
type StoragePrice struct {
	PerGiBHour Price `json:"perGiBHour"`
}

// SandboxPrice prices agent sandboxes.
type SandboxPrice struct {
	ActivePerSecond Price `json:"activePerSecond"`
	WarmPerSecond   Price `json:"warmPerSecond"`
}

// RateCardSpec is a full price list. Every billable second is priced by
// the card of its series in effect at that second.
type RateCardSpec struct {
	// Series groups versions of one price list; the effective card at time t
	// is the one with the greatest effectiveFrom <= t.
	// +kubebuilder:default=default
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Series string `json:"series,omitempty"`
	// EffectiveFrom must be in the future when the card is created; this is
	// enforced by the controller, not the schema.
	EffectiveFrom metav1.Time `json:"effectiveFrom"`
	// +kubebuilder:validation:Pattern=`^[A-Z]{3}$`
	Currency string `json:"currency"`
	// GPU prices by GPUClass name.
	// +optional
	GPU map[string]GPUPrice `json:"gpu,omitempty"`
	// Tokens prices by gateway model name.
	// +optional
	Tokens map[string]TokenPrice `json:"tokens,omitempty"`
	// ExternalTokens are negotiated external model prices in this card's currency.
	// +optional
	ExternalTokens ExternalTokenPrices `json:"externalTokens,omitempty"`
	// BatchDiscountPercent applies to /v1/batches token prices.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	BatchDiscountPercent int32 `json:"batchDiscountPercent,omitempty"`
	// +optional
	CPU *ComputePrice `json:"cpu,omitempty"`
	// Storage prices by storage class.
	// +optional
	Storage map[string]StoragePrice `json:"storage,omitempty"`
	// +optional
	Sandbox *SandboxPrice `json:"sandbox,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=airatecard
// +kubebuilder:printcolumn:name="Series",type="string",JSONPath=".spec.series"
// +kubebuilder:printcolumn:name="Effective",type="date",JSONPath=".spec.effectiveFrom"
// +kubebuilder:printcolumn:name="Currency",type="string",JSONPath=".spec.currency"
// +kubebuilder:validation:XValidation:rule="self.spec == oldSelf.spec",message="RateCard is immutable; create a new version with a later effectiveFrom"

// RateCard is an immutable, versioned price list.
type RateCard struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec RateCardSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// RateCardList contains a list of RateCard.
type RateCardList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RateCard `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RateCard{}, &RateCardList{})
}
