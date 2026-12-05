package ingestion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/workbench/connectors"
	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workload"
)

// ParserExecutor transfers private data over Kubernetes exec streams.
type ParserExecutor interface {
	// Exec streams parser input/output without using ordinary container logs.
	Exec(context.Context, *rest.Config, ParserExec) error
}

// ParserKubernetesExecutor implements credential-free parser container transfers.
type ParserKubernetesExecutor struct{}

// ParserExec describes one private stream transfer into an isolated parser pod.
type ParserExec struct {
	Namespace, Pod string
	Command        []string
	Stdin          io.Reader
	Stdout         io.Writer
}

// Exec streams data without using the container's ordinary stdout/stderr logs.
func (ParserKubernetesExecutor) Exec(ctx context.Context, cfg *rest.Config, transfer ParserExec) error {
	cl, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("kubernetes parser: new for config: %w", err)
	}
	req := cl.CoreV1().RESTClient().Post().Resource("pods").Namespace(transfer.Namespace).Name(transfer.Pod).SubResource("exec").VersionedParams(&corev1.PodExecOptions{Container: "parser", Command: transfer.Command, Stdin: transfer.Stdin != nil, Stdout: true, Stderr: true, TTY: false}, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(cfg, http.MethodPost, req.URL())
	if err != nil {
		return fmt.Errorf("kubernetes parser: new spdyexecutor: %w", err)
	}
	if operationErr := executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: transfer.Stdin, Stdout: transfer.Stdout, Stderr: io.Discard}); operationErr != nil {
		return fmt.Errorf("kubernetes parser: stream with context: %w", operationErr)
	}
	return nil
}

// KubernetesParser stages and reads one isolated AppCluster parser attempt.
type KubernetesParser struct {
	Access   parser.NamespaceReservations
	Resolver workload.ClusterResolver
	Config   parser.Config
	Executor ParserExecutor
}
type pinnedCluster struct{ cluster *workload.Cluster }

func (p pinnedCluster) Resolve(_ context.Context, tenant string) (*workload.Cluster, error) {
	if p.cluster == nil || p.cluster.Kind != workload.KindAppCluster || p.cluster.TenantNamespace != tenant {
		return nil, ErrProcessing
	}
	return p.cluster, nil
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.Len() {
		return 0, ErrProcessing
	}
	n, err := b.Buffer.Write(data)
	if err != nil {
		return n, fmt.Errorf("buffer parser output: %w", err)
	}
	return n, nil
}

type parserOutput struct {
	*bytes.Reader
	cleanup func() error
}

func (p *parserOutput) Close() error {
	if p.cleanup == nil {
		return nil
	}
	f := p.cleanup
	p.cleanup = nil
	return f()
}

// Parse binds one attempt to one resolved AppCluster. Credentials/config rotation
// cannot move half of a staging operation into another cluster. Bytes travel via
// Kubernetes exec streams, never Pod environment, ConfigMaps or container logs.
func (p KubernetesParser) Parse(ctx context.Context, input ParseInput) (output io.ReadCloser, err error) {
	ctx, cancel := context.WithTimeout(ctx, 240*time.Second)
	defer cancel()
	if p.Resolver == nil || len(input.Bytes) == 0 || len(input.Bytes) > connectors.MaxSourceBytes {
		return nil, ErrProcessing
	}
	digest := sha256.Sum256(input.Bytes)
	if input.SHA256 != hex.EncodeToString(digest[:]) {
		return nil, ErrProcessing
	}
	cfg := p.Config
	cfg.Attempt = input.Attempt
	cfg.Format = input.Format
	cfg.InputSHA256 = input.SHA256
	plan, e := parser.Build(cfg)
	if e != nil {
		return nil, ErrProcessing
	}
	cluster, e := p.Resolver.Resolve(ctx, cfg.Tenant)
	if e != nil || cluster == nil || cluster.Kind != workload.KindAppCluster || cluster.TenantNamespace != cfg.Tenant || cluster.Client == nil || cluster.Config == nil || !strings.HasPrefix(cluster.Config.Host, "https://") || cluster.Config.Insecure {
		return nil, ErrProcessing
	}
	executor := p.Executor
	if executor == nil {
		executor = ParserKubernetesExecutor{}
	}
	attempt := parserAttempt{config: cfg, plan: plan, cluster: cluster, executor: executor, runner: parser.Runner{Resolver: pinnedCluster{cluster: cluster}}}
	reservation, e := p.reserve(ctx, cfg, plan, cluster)
	if e != nil {
		return nil, ErrProcessing
	}
	attempt.reservation = reservation
	// Direct mode owns only an atomic Create; broker mode owns only its Lease UID.
	cleanup := func() error { return attempt.cleanup(ctx) }
	defer func() {
		if err != nil {
			_ = cleanup()
		}
	}()
	result, e := attempt.execute(ctx, input.Bytes)
	if e != nil {
		return nil, ErrProcessing
	}
	return &parserOutput{Reader: bytes.NewReader(result), cleanup: cleanup}, nil
}

func (p KubernetesParser) reserve(ctx context.Context, cfg parser.Config, plan parser.Plan, cluster *workload.Cluster) (*parser.Reservation, error) {
	if p.Access == nil {
		plan.Namespace.Annotations = map[string]string{ingestionAttemptAnnotation: labelTrue}
		if cluster.Client.Create(ctx, plan.Namespace) != nil {
			return nil, ErrProcessing
		}
		return nil, nil
	}
	reservation, err := p.Access.Reserve(ctx, cfg)
	if err != nil {
		return nil, ErrProcessing
	}
	if reservation == nil {
		return nil, ErrProcessing
	}
	if reservation.Namespace == nil || reservation.Namespace.Name != plan.Namespace.Name || reservation.Namespace.UID == "" {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		_ = reservation.Release(cleanup)
		return nil, ErrProcessing
	}
	return reservation, nil
}

type parserAttempt struct {
	reservation *parser.Reservation
	config      parser.Config
	plan        parser.Plan
	cluster     *workload.Cluster
	executor    ParserExecutor
	runner      parser.Runner
}

func (a parserAttempt) cleanup(ctx context.Context) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancel()
	if a.reservation != nil {
		if a.reservation.Release(cleanupCtx) != nil {
			return ErrProcessing
		}
		return nil
	}
	if a.runner.Cleanup(cleanupCtx, a.config) != nil {
		return ErrProcessing
	}
	return poll(cleanupCtx, func() (bool, error) {
		e := a.cluster.Client.Get(cleanupCtx, client.ObjectKeyFromObject(a.plan.Namespace), &corev1.Namespace{})
		if apierrors.IsNotFound(e) {
			return true, nil
		}
		return false, e
	})
}

func (a parserAttempt) execute(ctx context.Context, data []byte) ([]byte, error) {
	if _, e := a.runner.Prepare(ctx, a.config); e != nil {
		return nil, ErrProcessing
	}
	if a.stage(ctx, data) != nil {
		return nil, ErrProcessing
	}
	if _, e := a.runner.Start(ctx, a.config); e != nil {
		return nil, ErrProcessing
	}
	if a.waitJob(ctx) != nil {
		return nil, ErrProcessing
	}
	return a.read(ctx)
}

func (a parserAttempt) stage(ctx context.Context, data []byte) error {
	stage := transferPod(a.plan, "stage", transferInput)
	cl := a.cluster.Client
	// Preserve the desired spec separately from admission-mutated Create responses.
	if a.runner.ValidateIsolation(ctx, a.config) != nil || cl.Create(ctx, stage.DeepCopy()) != nil || waitTransfer(ctx, cl, stage) != nil || a.runner.ValidateIsolation(ctx, a.config) != nil {
		return ErrProcessing
	}
	transfer := ParserExec{Namespace: stage.Namespace, Pod: stage.Name, Command: []string{parserPython, "/transfer.py", "stage", "--format=" + a.config.Format, "--sha256=" + a.config.InputSHA256}, Stdin: bytes.NewReader(data), Stdout: io.Discard}
	if a.executor.Exec(ctx, a.cluster.Config, transfer) != nil || cl.Delete(ctx, stage) != nil {
		return ErrProcessing
	}
	return poll(ctx, func() (bool, error) {
		e := cl.Get(ctx, client.ObjectKeyFromObject(stage), &corev1.Pod{})
		if apierrors.IsNotFound(e) {
			return true, nil
		}
		return false, e
	})
}

func (a parserAttempt) waitJob(ctx context.Context) error {
	return poll(ctx, func() (bool, error) {
		var job batchv1.Job
		if e := a.cluster.Client.Get(ctx, client.ObjectKeyFromObject(a.plan.Job), &job); e != nil {
			return false, e
		}
		if job.Labels[parser.OwnerLabel] != a.plan.Job.Labels[parser.OwnerLabel] || !job.DeletionTimestamp.IsZero() || !sameSandboxSpec(job.Spec.Template.Spec, a.plan.Job.Spec.Template.Spec) {
			return false, ErrProcessing
		}
		complete := false
		for _, condition := range job.Status.Conditions {
			if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
				return false, ErrProcessing
			}
			if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
				complete = true
			}
		}
		return complete, nil
	})
}

func (a parserAttempt) read(ctx context.Context) ([]byte, error) {
	reader := transferPod(a.plan, "result", transferOutput)
	cl := a.cluster.Client
	if a.runner.ValidateIsolation(ctx, a.config) != nil || cl.Create(ctx, reader.DeepCopy()) != nil || waitTransfer(ctx, cl, reader) != nil || a.runner.ValidateIsolation(ctx, a.config) != nil {
		return nil, ErrProcessing
	}
	var result boundedBuffer
	result.limit = parser.MaxResultBytes
	transfer := ParserExec{Namespace: reader.Namespace, Pod: reader.Name, Command: []string{parserPython, "/transfer.py", "read"}, Stdout: &result}
	if a.executor.Exec(ctx, a.cluster.Config, transfer) != nil {
		return nil, ErrProcessing
	}
	return result.Bytes(), nil
}

type transferMode string

const (
	transferInput  transferMode = "input"
	transferOutput transferMode = "output"
)

func transferPod(plan parser.Plan, name string, mode transferMode) *corev1.Pod {
	spec := plan.Job.Spec.Template.Spec.DeepCopy()
	deadline := int64(240)
	spec.ActiveDeadlineSeconds = &deadline
	spec.Containers[0].Command = []string{parserPython, "-c", "import time; time.sleep(240)"}
	spec.Containers[0].Args = nil
	// The main process has no document stdout. Transfer occurs only in exec.
	volume := string(mode)
	for _, v := range spec.Volumes {
		if v.Name == volume {
			mountedVolume := *v.DeepCopy()
			mountedVolume.PersistentVolumeClaim.ReadOnly = mode == transferOutput
			spec.Volumes = []corev1.Volume{mountedVolume}
			break
		}
	}
	spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: volume, MountPath: "/" + volume, ReadOnly: mode == transferOutput}}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: plan.Namespace.Name, Labels: plan.Job.Spec.Template.Labels}, Spec: *spec}
}

func waitTransfer(ctx context.Context, cl client.Client, pod *corev1.Pod) error {
	return poll(ctx, func() (bool, error) {
		var live corev1.Pod
		if e := cl.Get(ctx, client.ObjectKeyFromObject(pod), &live); e != nil {
			return false, e
		}
		if live.Labels[parser.OwnerLabel] != pod.Labels[parser.OwnerLabel] || !live.DeletionTimestamp.IsZero() || !sameSandboxSpec(live.Spec, pod.Spec) {
			return false, ErrProcessing
		}
		if live.Status.Phase == corev1.PodFailed || live.Status.Phase == corev1.PodSucceeded {
			return false, ErrProcessing
		}
		return live.Status.Phase == corev1.PodRunning, nil
	})
}

func poll(ctx context.Context, check func() (bool, error)) error {
	for {
		if ctx.Err() != nil {
			if operationErr := ctx.Err(); operationErr != nil {
				return fmt.Errorf("kubernetes parser: err: %w", operationErr)
			}
			return nil
		}
		done, err := check()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			if operationErr := ctx.Err(); operationErr != nil {
				return fmt.Errorf("kubernetes parser: err: %w", operationErr)
			}
			return nil
		case <-timer.C:
		}
	}
}

var _ IsolatedParser = KubernetesParser{}

// Ignore API bookkeeping/default pull/termination paths, but reject injected
// containers, credentials, mounts, network access and changed execution code.
func sameSandboxSpec(got, want corev1.PodSpec) bool {
	if got.HostNetwork || got.HostPID || got.HostIPC || len(got.InitContainers) != 0 || len(got.EphemeralContainers) != 0 || len(got.ImagePullSecrets) != 0 || len(got.Containers) != 1 {
		return false
	}
	if got.ServiceAccountName != want.ServiceAccountName || got.DNSPolicy != want.DNSPolicy || got.RestartPolicy != want.RestartPolicy {
		return false
	}
	for _, pair := range [][2]any{{got.RuntimeClassName, want.RuntimeClassName}, {got.AutomountServiceAccountToken, want.AutomountServiceAccountToken}, {got.EnableServiceLinks, want.EnableServiceLinks}, {got.SecurityContext, want.SecurityContext}, {got.Volumes, want.Volumes}, {got.DNSConfig, want.DNSConfig}} {
		if !apiequality.Semantic.DeepEqual(pair[0], pair[1]) {
			return false
		}
	}
	actual := got.Containers[0].DeepCopy()
	expected := want.Containers[0].DeepCopy()
	actual.ImagePullPolicy = ""
	expected.ImagePullPolicy = ""
	actual.TerminationMessagePath = ""
	expected.TerminationMessagePath = ""
	return apiequality.Semantic.DeepEqual(actual, expected)
}
