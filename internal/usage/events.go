// Package usage defines the usage-event contract: what the gateway, the
// meter agent and the meter emit, store and export. The JSON form is
// described by docs/usage-events.schema.json and wrapped in a CloudEvents 1.0
// envelope (structured mode). Field names are part of the public export
// contract consumed by WHMCS, cozyportal and the AEP cost ledger; change them
// only by adding fields.
package usage

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// CloudEvents types of the contract.
const (
	TypeTokens   = "ai.aenix.io.usage.tokens"
	TypeInterval = "ai.aenix.io.usage.interval"

	SpecVersion     = "1.0"
	DataContentType = "application/json"
	// SchemaVersion is carried in dataschema so that consumers can tell
	// contract revisions apart.
	DataSchema = "https://github.com/tym83/cozyai/blob/main/docs/usage-events.schema.json#v1"
)

// Event is a CloudEvents 1.0 envelope in structured JSON mode.
type Event[T any] struct {
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Source          string    `json:"source"`
	Type            string    `json:"type"`
	Subject         string    `json:"subject,omitempty"`
	Time            time.Time `json:"time"`
	DataContentType string    `json:"datacontenttype"`
	DataSchema      string    `json:"dataschema"`
	Data            T         `json:"data"`
}

// Attribution says whom a usage belongs to. Tenant is always set; the
// other fields are set when known. In the GPU cloud Org is the customer
// organisation (tenant); in the enterprise edition Org and Tier are the AEP
// organisation and its tier, Project and Component the AEP project and
// component.
type Attribution struct {
	Tenant    string `json:"tenant"`
	Org       string `json:"org,omitempty"`
	Tier      string `json:"tier,omitempty"`
	Project   string `json:"project,omitempty"`
	Component string `json:"component,omitempty"`
	// User is the end-user identity (Keycloak subject) when the call came
	// with a user token or the workload was started by a user.
	User string `json:"user,omitempty"`
	// AISystem is the AEP AISystem the key or workload is registered under.
	AISystem string `json:"aisystem,omitempty"`
	// KeyID is the API key id (never the key or its hash).
	KeyID string `json:"key,omitempty"`
	// Model is the gateway model name; Revision the endpoint revision.
	Model string `json:"model,omitempty"`
	// Provider is azure or bedrock for externally metered calls; empty is internal.
	Provider string `json:"provider,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// Pricing is filled in by the meter on export; producers leave it empty.
type Pricing struct {
	// RateCard is the RateCard object name the usage was priced with.
	RateCard string `json:"rateCard"`
	Currency string `json:"currency"`
	// Amount is a decimal string, never a float.
	Amount string `json:"amount"`
}

// TokenUsage is one gateway request that reached a model. Requests refused
// before the model are not usage.
type TokenUsage struct {
	// RequestID is the idempotency key: a replayed journal entry has the
	// same id and is inserted once.
	RequestID string `json:"requestId"`
	Attribution
	// Endpoint is "<namespace>/<name>" of the InferenceEndpoint, or
	// "external/<provider>" for allowed external providers.
	Endpoint string `json:"endpoint"`
	// Route is the API route: chat.completions, completions, responses,
	// embeddings, rerank, audio.transcriptions.
	Route                 string `json:"route"`
	InputTokens           int64  `json:"inputTokens"`
	OutputTokens          int64  `json:"outputTokens"`
	CachedInputTokens     int64  `json:"cachedInputTokens"`
	CacheWriteInputTokens int64  `json:"cacheWriteInputTokens,omitempty"`
	// Uncertain records an ambiguous dispatch. RatedCost is a budget hold, never an invoice.
	Uncertain      bool   `json:"uncertain,omitempty"`
	RateCardSeries string `json:"rateCardSeries,omitempty"`
	// RatedCost is the immutable trusted gateway quote, retained through journal replay.
	// Meter export Pricing remains separate. For Uncertain calls this is reserved cost.
	RatedCost *Pricing `json:"ratedCost,omitempty"`
	// Estimated is true when tokens were counted by the gateway from the
	// streamed chunks because the model returned no usage (client abort,
	// upstream error mid-stream).
	Estimated bool `json:"estimated"`
	// Batch is true for /v1/batches requests (discounted).
	Batch      bool      `json:"batch"`
	StatusCode int       `json:"statusCode"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	// Gateway is the replica that served the request.
	Gateway string   `json:"gateway,omitempty"`
	Pricing *Pricing `json:"pricing,omitempty"`
}

// Product is the metered product of an interval (DESIGN §9.1).
type Product string

const (
	ProductGPUPod            Product = "gpu-pod"
	ProductServerlessWorker  Product = "serverless-worker"
	ProductInferenceEndpoint Product = "inference-endpoint"
	ProductSandbox           Product = "sandbox"
	ProductSandboxWarm       Product = "sandbox-warm"
	ProductVM                Product = "vm"
	ProductWarmNode          Product = "warm-node"
	ProductVolume            Product = "volume"
)

// Products lists every product; the SQL CHECK constraint and the JSON
// schema enumerate the same values.
var Products = []Product{ProductGPUPod, ProductServerlessWorker, ProductInferenceEndpoint, ProductSandbox, ProductSandboxWarm, ProductVM, ProductWarmNode, ProductVolume}

// CapacityClass of an interval. Reserve is warm nodes, warm sandbox pools
// and idle serverless workers kept by minWorkers.
type CapacityClass string

const (
	CapacityOnDemand      CapacityClass = "on-demand"
	CapacityInterruptible CapacityClass = "interruptible"
	CapacityReserve       CapacityClass = "reserve"
)

// EndSource is how the end of an interval was established (DESIGN §9.2).
type EndSource string

const (
	// EndContainerTerminated: the agent saw the terminated state of the
	// container (finishedAt) while holding the finalizer.
	EndContainerTerminated EndSource = "container-terminated"
	// EndPodDeleted: the pod was deleted; end is the deletion timestamp
	// capped by the container finishedAt when known.
	EndPodDeleted EndSource = "pod-deleted"
	// EndFinalizerTimeout: the meter was unreachable for longer than the
	// grace period, the agent removed the finalizer and raised an alert;
	// the end is reconciled later.
	EndFinalizerTimeout EndSource = "finalizer-timeout"
	// EndNodeLost: the node stopped heartbeating; end is the last heartbeat.
	EndNodeLost EndSource = "node-lost"
	// EndReconciled: set by the daily reconciliation against the Kubernetes
	// audit log.
	EndReconciled      EndSource = "reconciled"
	EndReconciledLater EndSource = "reconciled-later"
	// EndObjectDeleted: volumes and other non-pod objects.
	EndObjectDeleted EndSource = "object-deleted"
)

// IntervalUsage is a billable interval of a pod, node, VM or volume. The
// agent emits it on start, every checkpoint and at the end; consumers keep
// the event with the highest Sequence per IntervalID.
type IntervalUsage struct {
	// IntervalID is "<podUID>/<restartCount>" for pods, "<uid>/0" for
	// nodes, VMs and volumes. Inserts are idempotent on it.
	IntervalID string `json:"intervalId"`
	// Sequence increases with each emitted state of the interval.
	Sequence int64   `json:"sequence"`
	Product  Product `json:"product"`
	Attribution
	WorkloadCluster string `json:"workloadCluster"`
	Namespace       string `json:"namespace"`
	// ObjectKind/ObjectName/ObjectUID identify the ai.aenix.io object
	// (GPUPod, ServerlessEndpoint, ...) on the management cluster.
	ObjectKind    string        `json:"objectKind"`
	ObjectName    string        `json:"objectName"`
	ObjectUID     string        `json:"objectUid,omitempty"`
	ResourceClass string        `json:"resourceClass,omitempty"`
	GPUClass      string        `json:"gpuClass,omitempty"`
	GPUCount      int32         `json:"gpuCount"`
	CPUMillis     int64         `json:"cpuMillis"`
	MemoryBytes   int64         `json:"memoryBytes"`
	StorageBytes  int64         `json:"storageBytes"`
	CapacityClass CapacityClass `json:"capacityClass"`
	// TemplateID and TemplateVersion are set for pods created from a
	// template (future revenue share with template authors).
	TemplateID      string     `json:"templateId,omitempty"`
	TemplateVersion string     `json:"templateVersion,omitempty"`
	Start           time.Time  `json:"start"`
	End             *time.Time `json:"end,omitempty"`
	EndSource       EndSource  `json:"endSource,omitempty"`
	// CheckpointAt is the last time the interval was confirmed running.
	CheckpointAt time.Time `json:"checkpointAt"`
	Billable     bool      `json:"billable"`
	Pricing      *Pricing  `json:"pricing,omitempty"`
}

// PodIntervalID returns the interval id of a pod's run.
func PodIntervalID(podUID string, restartCount int32) string {
	return podUID + "/" + strconv.FormatInt(int64(restartCount), 10)
}

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
var moneyPattern = regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,9})?$`)

// Validate checks the invariants producers must keep.
func (u TokenUsage) Validate() error {
	var errs []error
	if u.RequestID == "" {
		errs = append(errs, errors.New("requestId is required"))
	}
	if u.Tenant == "" {
		errs = append(errs, errors.New("tenant is required"))
	}
	if u.Model == "" {
		errs = append(errs, errors.New("model is required"))
	}
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CachedInputTokens < 0 || u.CacheWriteInputTokens < 0 {
		errs = append(errs, errors.New("token counts must not be negative"))
	}
	if u.CachedInputTokens > u.InputTokens || u.CacheWriteInputTokens > u.InputTokens-u.CachedInputTokens {
		errs = append(errs, errors.New("cachedInputTokens must not exceed inputTokens"))
	}
	if u.Provider != "" && u.Provider != "azure" && u.Provider != "bedrock" {
		errs = append(errs, errors.New("unknown external provider"))
	}
	if u.Provider != "" {
		if u.RateCardSeries == "" || u.RatedCost == nil || u.RatedCost.RateCard == "" || !currencyPattern.MatchString(u.RatedCost.Currency) || !moneyPattern.MatchString(u.RatedCost.Amount) {
			errs = append(errs, errors.New("external usage requires a trusted rated cost and series"))
		}
		if u.Endpoint != "external/"+u.Provider {
			errs = append(errs, errors.New("external endpoint/provider mismatch"))
		}
	}
	if u.Uncertain && (u.Provider == "" || !u.Estimated) {
		errs = append(errs, errors.New("uncertain usage requires an estimated external call"))
	}
	if u.FinishedAt.Before(u.StartedAt) {
		errs = append(errs, errors.New("finishedAt is before startedAt"))
	}
	return errors.Join(errs...)
}

// Validate checks the invariants producers must keep.
func (u IntervalUsage) Validate() error {
	var errs []error
	if u.IntervalID == "" || u.Tenant == "" || u.WorkloadCluster == "" {
		errs = append(errs, errors.New("intervalId, tenant and workloadCluster are required"))
	}
	known := false
	for _, p := range Products {
		known = known || p == u.Product
	}
	if !known {
		errs = append(errs, fmt.Errorf("unknown product %q", u.Product))
	}
	if u.GPUCount > 0 && u.GPUClass == "" {
		errs = append(errs, errors.New("gpuClass is required when gpuCount > 0"))
	}
	if u.End != nil {
		if u.End.Before(u.Start) {
			errs = append(errs, errors.New("end is before start"))
		}
		if u.EndSource == "" {
			errs = append(errs, errors.New("endSource is required when end is set"))
		}
	} else if u.EndSource != "" {
		errs = append(errs, errors.New("endSource is set without end"))
	}
	if u.CheckpointAt.Before(u.Start) {
		errs = append(errs, errors.New("checkpointAt is before start"))
	}
	return errors.Join(errs...)
}

// NewTokensEvent wraps a token usage in its CloudEvent; the event id is
// the request id.
func NewTokensEvent(source string, u TokenUsage) Event[TokenUsage] {
	return Event[TokenUsage]{SpecVersion: SpecVersion, ID: u.RequestID, Source: source, Type: TypeTokens,
		Subject: u.Tenant, Time: u.FinishedAt.UTC(), DataContentType: DataContentType, DataSchema: DataSchema, Data: u}
}

// NewIntervalEvent wraps an interval state in its CloudEvent; the event id
// is "<intervalId>#<sequence>".
func NewIntervalEvent(source string, u IntervalUsage, at time.Time) Event[IntervalUsage] {
	return Event[IntervalUsage]{SpecVersion: SpecVersion, ID: u.IntervalID + "#" + strconv.FormatInt(u.Sequence, 10), Source: source, Type: TypeInterval,
		Subject: u.Tenant, Time: at.UTC(), DataContentType: DataContentType, DataSchema: DataSchema, Data: u}
}
