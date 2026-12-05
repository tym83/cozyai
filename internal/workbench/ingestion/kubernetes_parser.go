package ingestion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/workbench/connectors"
	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workload"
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
)

type ParserExecutor interface {
	Exec(context.Context, *rest.Config, string, string, []string, io.Reader, io.Writer) error
}
type ParserKubernetesExecutor struct{}

func (ParserKubernetesExecutor) Exec(ctx context.Context, cfg *rest.Config, ns, pod string, command []string, in io.Reader, out io.Writer) error {
	cl, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	req := cl.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).SubResource("exec").VersionedParams(&corev1.PodExecOptions{Container: "parser", Command: command, Stdin: in != nil, Stdout: true, Stderr: true, TTY: false}, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(cfg, http.MethodPost, req.URL())
	if err != nil {
		return err
	}
	return executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: in, Stdout: out, Stderr: io.Discard})
}

type KubernetesParser struct {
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
	return b.Buffer.Write(data)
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
	runner := parser.Runner{Resolver: pinnedCluster{cluster: cluster}}
	cl := cluster.Client
	plan.Namespace.Annotations = map[string]string{ingestionAttemptAnnotation: "true"}
	if e = cl.Create(ctx, plan.Namespace); e != nil {
		return nil, ErrProcessing
	}
	// Atomic namespace creation owns the attempt; never adopt a concurrent or
	// preexisting namespace. Cleanup also covers partially prepared resources.
	cleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		if e := runner.Cleanup(cleanupCtx, cfg); e != nil {
			return ErrProcessing
		}
		return poll(cleanupCtx, func() (bool, error) {
			e := cl.Get(cleanupCtx, client.ObjectKeyFromObject(plan.Namespace), &corev1.Namespace{})
			if apierrors.IsNotFound(e) {
				return true, nil
			}
			return false, e
		})
	}
	defer func() {
		if err != nil {
			_ = cleanup()
		}
	}()
	if _, e = runner.Prepare(ctx, cfg); e != nil {
		return nil, ErrProcessing
	}
	stage := transferPod(plan, "stage", true)
	if e = cl.Create(ctx, stage.DeepCopy()); e != nil {
		return nil, ErrProcessing
	}
	if e = waitTransfer(ctx, cl, stage); e != nil {
		return nil, ErrProcessing
	}
	if e = executor.Exec(ctx, cluster.Config, stage.Namespace, stage.Name, []string{"python", "/transfer.py", "stage", "--format=" + cfg.Format, "--sha256=" + cfg.InputSHA256}, bytes.NewReader(input.Bytes), io.Discard); e != nil {
		return nil, ErrProcessing
	}
	if e = cl.Delete(ctx, stage); e != nil {
		return nil, ErrProcessing
	}
	if e = poll(ctx, func() (bool, error) {
		e := cl.Get(ctx, client.ObjectKeyFromObject(stage), &corev1.Pod{})
		if apierrors.IsNotFound(e) {
			return true, nil
		}
		return false, e
	}); e != nil {
		return nil, ErrProcessing
	}
	if _, e = runner.Start(ctx, cfg); e != nil {
		return nil, ErrProcessing
	}
	if e = poll(ctx, func() (bool, error) {
		var job batchv1.Job
		if e := cl.Get(ctx, client.ObjectKeyFromObject(plan.Job), &job); e != nil {
			return false, e
		}
		if job.Labels[parser.OwnerLabel] != plan.Job.Labels[parser.OwnerLabel] || !job.DeletionTimestamp.IsZero() || !sameSandboxSpec(job.Spec.Template.Spec, plan.Job.Spec.Template.Spec) {
			return false, ErrProcessing
		}
		for _, c := range job.Status.Conditions {
			if c.Status == corev1.ConditionTrue && c.Type == batchv1.JobFailed {
				return false, ErrProcessing
			}
		}
		for _, c := range job.Status.Conditions {
			if c.Status == corev1.ConditionTrue && c.Type == batchv1.JobComplete {
				return true, nil
			}
		}
		return false, nil
	}); e != nil {
		return nil, ErrProcessing
	}
	reader := transferPod(plan, "result", false)
	if e = cl.Create(ctx, reader.DeepCopy()); e != nil {
		return nil, ErrProcessing
	}
	if e = waitTransfer(ctx, cl, reader); e != nil {
		return nil, ErrProcessing
	}
	var result boundedBuffer
	result.limit = parser.MaxResultBytes
	if e = executor.Exec(ctx, cluster.Config, reader.Namespace, reader.Name, []string{"python", "/transfer.py", "read"}, nil, &result); e != nil {
		return nil, ErrProcessing
	}
	return &parserOutput{Reader: bytes.NewReader(result.Bytes()), cleanup: cleanup}, nil
}

func transferPod(plan parser.Plan, name string, stage bool) *corev1.Pod {
	spec := plan.Job.Spec.Template.Spec.DeepCopy()
	deadline := int64(240)
	spec.ActiveDeadlineSeconds = &deadline
	spec.Containers[0].Command = []string{"python", "-c", "import time; time.sleep(240)"}
	spec.Containers[0].Args = nil
	// The main process has no document stdout. Transfer occurs only in exec.
	volume := "output"
	if stage {
		volume = "input"
	}
	for _, v := range spec.Volumes {
		if v.Name == volume {
			copy := *v.DeepCopy()
			copy.PersistentVolumeClaim.ReadOnly = !stage
			spec.Volumes = []corev1.Volume{copy}
			break
		}
	}
	spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: volume, MountPath: "/" + volume, ReadOnly: !stage}}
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
			return ctx.Err()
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
			return ctx.Err()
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
