package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

const LabelAISystem = "ai.aenix.io/aisystem"

// AISystemSpec records the human-owned regulatory inventory.
type AISystemSpec struct {
	Purpose string `json:"purpose"`
	Owner   string `json:"owner"`
	// +kubebuilder:validation:Enum=provider;deployer
	Role string `json:"role"`
	// +optional
	AnnexIII string `json:"annexIII,omitempty"`
	// +kubebuilder:validation:Enum=minimal;limited;high;unacceptable
	RiskClass string `json:"riskClass"`
	// +optional
	FRIA string `json:"fria,omitempty"`
	// +kubebuilder:default=hashed
	// +kubebuilder:validation:Enum=off;hashed;encrypted-full
	ContentLogging string `json:"contentLogging,omitempty"`
	// Registration contains Annex VIII information supplied by the responsible owner.
	// +optional
	Registration AIRegistration `json:"registration,omitempty"`
}

// AIRegistration holds the EU database registration fields, not a compliance certification.
type AIRegistration struct {
	SubmitterName            string `json:"submitterName,omitempty"`
	SubmitterAddress         string `json:"submitterAddress,omitempty"`
	SubmitterContact         string `json:"submitterContact,omitempty"`
	RepresentativeName       string `json:"representativeName,omitempty"`
	RepresentativeAddress    string `json:"representativeAddress,omitempty"`
	RepresentativeContact    string `json:"representativeContact,omitempty"`
	DeployerAddress          string `json:"deployerAddress,omitempty"`
	DeployerContact          string `json:"deployerContact,omitempty"`
	ProviderRegistryURL      string `json:"providerRegistryURL,omitempty"`
	FRIASummary              string `json:"friaSummary,omitempty"`
	DPIASummary              string `json:"dpiaSummary,omitempty"`
	NonHighRiskConditions    string `json:"nonHighRiskConditions,omitempty"`
	NonHighRiskJustification string `json:"nonHighRiskJustification,omitempty"`
	CertificateType          string `json:"certificateType,omitempty"`
	CertificateNumber        string `json:"certificateNumber,omitempty"`
	CertificateExpiry        string `json:"certificateExpiry,omitempty"`
	NotifiedBody             string `json:"notifiedBody,omitempty"`
	AdditionalInformationURL string `json:"additionalInformationURL,omitempty"`

	ProviderName            string   `json:"providerName,omitempty"`
	ProviderAddress         string   `json:"providerAddress,omitempty"`
	Contact                 string   `json:"contact,omitempty"`
	TradeName               string   `json:"tradeName,omitempty"`
	Description             string   `json:"description,omitempty"`
	Status                  string   `json:"status,omitempty"`
	MemberStates            []string `json:"memberStates,omitempty"`
	Certificate             string   `json:"certificate,omitempty"`
	DeclarationOfConformity string   `json:"declarationOfConformity,omitempty"`
	InstructionsForUse      string   `json:"instructionsForUse,omitempty"`
}

// AIRelationship is discovered from objects in the same tenant namespace.
type AIRelationship struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Relation string `json:"relation"`
	Target   string `json:"target"`
}

type EvaluationSummary struct {
	Name     string             `json:"name"`
	Revision string             `json:"revision"`
	Phase    string             `json:"phase"`
	Scores   map[string]float64 `json:"scores,omitempty"`
}

type AISystemStatus struct {
	ObservedGeneration int64               `json:"observedGeneration,omitempty"`
	Relationships      []AIRelationship    `json:"relationships,omitempty"`
	Evaluations        []string            `json:"evaluations,omitempty"`
	EvaluationResults  []EvaluationSummary `json:"evaluationResults,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type AISystem struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AISystemSpec   `json:"spec"`
	Status            AISystemStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type AISystemList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AISystem `json:"items"`
}

// EvaluationSuite pins an immutable object version in the model bucket.
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || self.kind == 'safety'",message="red-team engines require a safety suite"
// +kubebuilder:validation:XValidation:rule="!(self.kind in ['golden','rag']) || (has(self.judge) && has(self.judgeDigest))",message="golden and rag suites require a pinned judge"
type EvaluationSuite struct {
	// Engine selects a dedicated safety runner. Empty keeps the standard evaluator.
	// +optional
	// +kubebuilder:validation:Enum=garak;pyrit
	Engine string `json:"engine,omitempty"`

	// +kubebuilder:validation:Enum=general;golden;rag;safety
	Kind      string `json:"kind"`
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	VersionID string `json:"versionID"`
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	SHA256 string `json:"sha256"`
	// Judge is a gateway model name pinned by digest, required for golden and RAG suites.
	Judge string `json:"judge,omitempty"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	JudgeDigest string `json:"judgeDigest,omitempty"`
}

// EvaluationSpec is immutable so a completed score always identifies its inputs.
type EvaluationSpec struct {
	AISystem string `json:"aisystem"`
	Endpoint string `json:"endpoint"`
	Revision string `json:"revision"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string          `json:"digest"`
	Suite  EvaluationSuite `json:"suite"`
	// GatewayURL must be reachable from the workload cluster.
	// +kubebuilder:validation:Pattern=`^https://`
	GatewayURL string `json:"gatewayURL"`
	// Credentials names a workload-local Secret with OPENAI_API_KEY and AWS credentials.
	Credentials string `json:"credentials"`
	// BucketEndpoint is an HTTPS S3-compatible endpoint.
	// +kubebuilder:validation:Pattern=`^https://`
	BucketEndpoint string `json:"bucketEndpoint"`
}

type EvaluationStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	JobName            string      `json:"jobName,omitempty"`
	Workload           WorkloadRef `json:"workload,omitempty"`
	// Scores contains finite numeric metrics; higher is better except safety failure_rate.
	Scores      map[string]float64 `json:"scores,omitempty"`
	CompletedAt *metav1.Time       `json:"completedAt,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type Evaluation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="evaluation inputs are immutable"
	Spec   EvaluationSpec   `json:"spec"`
	Status EvaluationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type EvaluationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Evaluation `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="(has(self.mode) && self.mode == 'monitor') ? (self.template.suite.kind == 'safety' && has(self.template.suite.engine)) : (has(self.baseline) && size(self.baseline) > 0)",message="monitor requires a red-team safety suite; canary requires a baseline"
type EvaluationScheduleSpec struct {
	// Mode separates periodic safety monitoring from production canary rollback.
	// +optional
	// +kubebuilder:default=canary
	// +kubebuilder:validation:Enum=canary;monitor
	Mode string `json:"mode,omitempty"`
	// MaxFailurePercent is the absolute failure-rate ceiling for monitor mode.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	MaxFailurePercent *int32 `json:"maxFailurePercent,omitempty"`

	Organization string         `json:"organization"`
	Template     EvaluationSpec `json:"template"`
	// Baseline names a completed production Evaluation with the same suite.
	// +optional
	Baseline string          `json:"baseline,omitempty"`
	Interval metav1.Duration `json:"interval"`
	Metric   string          `json:"metric"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	MaxRegressionPercent int32 `json:"maxRegressionPercent"`
	LowerIsBetter        bool  `json:"lowerIsBetter,omitempty"`
	Suspended            bool  `json:"suspended,omitempty"`
}
type EvaluationScheduleStatus struct {
	ObservedGeneration int64        `json:"observedGeneration,omitempty"`
	LastEvaluation     string       `json:"lastEvaluation,omitempty"`
	LastScheduledAt    *metav1.Time `json:"lastScheduledAt,omitempty"`
	RollbackRequest    string       `json:"rollbackRequest,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type EvaluationSchedule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              EvaluationScheduleSpec   `json:"spec"`
	Status            EvaluationScheduleStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type EvaluationScheduleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EvaluationSchedule `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AISystem{}, &AISystemList{}, &Evaluation{}, &EvaluationList{}, &EvaluationSchedule{}, &EvaluationScheduleList{})
}
