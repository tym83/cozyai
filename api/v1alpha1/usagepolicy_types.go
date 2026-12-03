package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// UsageAction is what happens when a threshold is crossed. Actions are
// ordered: alert < block-new < suspend. Suspension first stops admission
// (gateway, APIs, creation), then stops workloads (DESIGN §9.5).
// +kubebuilder:validation:Enum=alert;block-new;suspend
type UsageAction string

const (
	ActionAlert    UsageAction = "alert"
	ActionBlockNew UsageAction = "block-new"
	ActionSuspend  UsageAction = "suspend"
)

// BudgetPeriod is the window a budget applies to.
// +kubebuilder:validation:Enum=day;month;total
type BudgetPeriod string

// Budget caps spending per period regardless of balance.
type Budget struct {
	Amount Amount `json:"amount"`
	// +kubebuilder:default=month
	Period BudgetPeriod `json:"period,omitempty"`
}

// MinStartBalance is the balance required to start a new workload: a fixed
// amount, or the price of the requested configuration for a number of hours.
// +kubebuilder:validation:XValidation:rule="has(self.amount) != has(self.hours)",message="exactly one of amount or hours must be set"
type MinStartBalance struct {
	// +optional
	Amount *Amount `json:"amount,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=720
	Hours *int32 `json:"hours,omitempty"`
}

// Threshold triggers an action when the available balance (balance plus
// credit limit) falls below BalanceBelow, or when spending in the budget
// period reaches BudgetPercent of the budget.
// +kubebuilder:validation:XValidation:rule="has(self.balanceBelow) != has(self.budgetPercent)",message="exactly one of balanceBelow or budgetPercent must be set"
type Threshold struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`
	Name string `json:"name"`
	// +optional
	BalanceBelow *Amount `json:"balanceBelow,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	BudgetPercent *int32      `json:"budgetPercent,omitempty"`
	Action        UsageAction `json:"action"`
}

// ExternalProviderBudgets cap external-provider spending independently.
type ExternalProviderBudgets struct {
	// +optional
	Azure *Budget `json:"azure,omitempty"`
	// +optional
	Bedrock *Budget `json:"bedrock,omitempty"`
}

// UsagePolicySpec is written by the provider, billing or the AEP operator,
// never by the tenant. One policy per tenant namespace, named "default".
type UsagePolicySpec struct {
	// Organization is an operator-owned AEP organization. When set, this policy
	// must belong to tenant-<org>, tenant-<org>-prod or tenant-<org>-nonprod.
	// The root namespace's provider budgets apply across all three namespaces.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,45}[a-z0-9])?$`
	Organization string `json:"organization,omitempty"`
	// +optional
	ExternalProviderBudgets ExternalProviderBudgets `json:"externalProviderBudgets,omitempty"`

	// Currency is an ISO 4217 code and must match the rate card.
	// +kubebuilder:validation:Pattern=`^[A-Z]{3}$`
	Currency string `json:"currency"`
	// Prepaid enables balance accounting; without it only the budget and
	// budgetPercent thresholds apply (enterprise edition).
	// +optional
	Prepaid bool `json:"prepaid,omitempty"`
	// +optional
	Budget *Budget `json:"budget,omitempty"`
	// CreditLimit is how far the balance may go below zero.
	// +optional
	CreditLimit Amount `json:"creditLimit,omitempty"`
	// +optional
	MinStartBalance *MinStartBalance `json:"minStartBalance,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	Thresholds []Threshold `json:"thresholds,omitempty"`
	// Hysteresis is the margin above a threshold the available balance must
	// reach before its action is lifted, so that state does not flap.
	// +optional
	Hysteresis Amount `json:"hysteresis,omitempty"`
	// DataRetentionAfterSuspend deletes stored data (volumes) this long after
	// suspension; unset keeps data until the provider acts.
	// +optional
	DataRetentionAfterSuspend *metav1.Duration `json:"dataRetentionAfterSuspend,omitempty"`
}

// UsageState is the evaluated state of a tenant.
// +kubebuilder:validation:Enum=OK;Warning;Blocked;Suspended
type UsageState string

const (
	UsageOK        UsageState = "OK"
	UsageWarning   UsageState = "Warning"
	UsageBlocked   UsageState = "Blocked"
	UsageSuspended UsageState = "Suspended"
)

// UsagePolicyStatus is written by the meter only. Money values are strings
// because they may be negative.
type UsagePolicyStatus struct {
	// +optional
	State UsageState `json:"state,omitempty"`
	// ActiveThreshold is the threshold that produced State.
	// +optional
	ActiveThreshold string `json:"activeThreshold,omitempty"`
	// Spent in the current budget period.
	// +optional
	// +kubebuilder:validation:Pattern=`^-?[0-9]{1,15}(\.[0-9]{1,9})?$`
	Spent string `json:"spent,omitempty"`
	// Balance is the prepaid balance including charges up to EvaluatedAt.
	// +optional
	// +kubebuilder:validation:Pattern=`^-?[0-9]{1,15}(\.[0-9]{1,9})?$`
	Balance string `json:"balance,omitempty"`
	// ProjectedBurnPerHour is the price of running workloads per hour.
	// +optional
	// +kubebuilder:validation:Pattern=`^-?[0-9]{1,15}(\.[0-9]{1,9})?$`
	ProjectedBurnPerHour string `json:"projectedBurnPerHour,omitempty"`
	// +optional
	PeriodStart *metav1.Time `json:"periodStart,omitempty"`
	// +optional
	EvaluatedAt *metav1.Time `json:"evaluatedAt,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="Balance",type="string",JSONPath=".status.balance"
// +kubebuilder:printcolumn:name="Spent",type="string",JSONPath=".status.spent"
// +kubebuilder:printcolumn:name="Burn/h",type="string",JSONPath=".status.projectedBurnPerHour"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// UsagePolicy sets budget, prepaid limits and actions for a tenant.
type UsagePolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   UsagePolicySpec   `json:"spec"`
	Status UsagePolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// UsagePolicyList contains a list of UsagePolicy.
type UsagePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []UsagePolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&UsagePolicy{}, &UsagePolicyList{})
}
