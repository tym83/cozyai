// Package e2e implements authorized stand acceptance drivers.
// This driver stages public fixtures and verifies the actual AppCluster sandbox
// and CNI. It never accepts customer documents, source keys or model weights.
package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workload"
)

const fixtureText = "# Workbench public acceptance fixture\n\nDocument parser boundary проверка қазақша.\n"

type destination struct {
	IP   string `json:"ip"`
	Port int32  `json:"port"`
}
type fixtureConfig struct {
	Parser  parser.Config `json:"parser"`
	Targets []destination `json:"targets"`
}

func validate(c fixtureConfig) error {
	if !strings.HasPrefix(c.Parser.Tenant, "tenant-workbench-e2e-") || c.Parser.Format != "md" || len(c.Targets) < 1 || len(c.Targets) > 8 {
		return errors.New("dedicated fixture tenant, Markdown and 1..8 baseline targets required")
	}
	for _, target := range c.Targets {
		ip, err := netip.ParseAddr(target.IP)
		if err != nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.Is4In6() || target.Port < 1 || target.Port > 65535 {
			return errors.New("invalid baseline target")
		}
	}
	sum := sha256.Sum256([]byte(fixtureText))
	if c.Parser.InputSHA256 != hex.EncodeToString(sum[:]) {
		return errors.New("driver accepts only its public fixture digest")
	}
	_, err := parser.Build(c.Parser)
	if operationErr := err; operationErr != nil {
		return fmt.Errorf("workbench parser: build: %w", operationErr)
	}
	return nil
}

// Run executes the authorized parser stand driver with explicit arguments.
func Run(args []string) error {
	if len(args) > 0 && args[0] == "mlflow" {
		return RunMLflow(args[1:])
	}
	flags := flag.NewFlagSet("workbench-e2e", flag.ContinueOnError)
	configFile := flags.String("config", "", "Private fixture JSON file")
	kubeconfig := flags.String("kubeconfig", "", "Management kubeconfig path (required)")
	contextName := flags.String("context", "", "Explicit management context (required)")
	printDigest := flags.Bool("fixture-digest", false, "Print the public fixture SHA-256 and exit")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse stand arguments: %w", err)
	}
	if *printDigest {
		sum := sha256.Sum256([]byte(fixtureText))
		if _, err := fmt.Fprintln(os.Stdout, hex.EncodeToString(sum[:])); err != nil {
			return fmt.Errorf("write fixture digest: %w", err)
		}
		return nil
	}
	if *kubeconfig == "" || *contextName == "" {
		return errors.New("explicit management kubeconfig and context required")
	}
	f, err := os.Open(*configFile)
	if err != nil {
		return fmt.Errorf("workbench parser: open: %w", err)
	}
	defer f.Close()
	decoder := json.NewDecoder(io.LimitReader(f, 65537))
	decoder.DisallowUnknownFields()
	var c fixtureConfig
	if err := decoder.Decode(&c); err != nil {
		return fmt.Errorf("workbench parser: decode: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("invalid trailing fixture configuration")
	}
	if err := validate(c); err != nil {
		return err
	}
	loading := &clientcmd.ClientConfigLoadingRules{ExplicitPath: *kubeconfig}
	restConfig, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, &clientcmd.ConfigOverrides{CurrentContext: *contextName}).ClientConfig()
	if err != nil {
		return fmt.Errorf("workbench parser: client config: %w", err)
	}
	management, err := client.New(restConfig, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		return err
	}
	resolver := &workload.SecretResolver{Management: management, Scheme: scheme.Scheme, Sources: []workload.Source{{Kind: workload.KindAppCluster, SecretName: workload.AppClusterSecretName, Key: workload.KubeconfigKey}}}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	return exercise(ctx, c, resolver, os.Stdout)
}

func exercise(ctx context.Context, c fixtureConfig, resolver workload.ClusterResolver, output io.Writer) (resultErr error) {
	runner := parser.Runner{Resolver: resolver}
	cluster, err := resolver.Resolve(ctx, c.Parser.Tenant)
	if err != nil {
		return fmt.Errorf("workbench parser: resolve: %w", err)
	}
	plan, err := parser.Build(c.Parser)
	if err != nil {
		return fmt.Errorf("workbench parser: build: %w", err)
	}
	// An existing attempt is not a disposable fixture we may adopt or clean up.
	var existing corev1.Namespace
	err = cluster.Client.Get(ctx, client.ObjectKeyFromObject(plan.Namespace), &existing)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	if err == nil {
		return errors.New("attempt namespace already exists")
	}
	cleanupDone := false
	defer func() {
		if cleanupDone {
			return
		}
		cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer stop()
		if err := runner.Cleanup(cleanupCtx, c.Parser); err != nil {
			resultErr = errors.New("fixture cleanup failed")
		}
	}()
	namespace, err := runner.Prepare(ctx, c.Parser)
	if err != nil {
		return fmt.Errorf("workbench parser: prepare: %w", err)
	}
	if err := exerciseNetwork(ctx, cluster.Client, plan, c.Targets); err != nil {
		return err
	}
	writer := probe(plan, "stage", `from pathlib import Path; import sys; Path('/input/source.md').write_text(sys.argv[1],encoding='utf-8')`, fixtureText)
	writer.Spec.Volumes = append([]corev1.Volume(nil), plan.Job.Spec.Template.Spec.Volumes[:1]...)
	writer.Spec.Volumes[0].PersistentVolumeClaim = writer.Spec.Volumes[0].PersistentVolumeClaim.DeepCopy()
	writer.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly = false
	writer.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "input", MountPath: "/input"}}
	if err := executePod(ctx, cluster.Client, writer); err != nil {
		return errors.New("public fixture staging failed")
	}
	job, err := runner.Start(ctx, c.Parser)
	if err != nil {
		return fmt.Errorf("workbench parser: start: %w", err)
	}
	seconds, err := waitParserJob(ctx, cluster.Client, job)
	if err != nil {
		return err
	}
	reader := probe(plan, "verify", `import json; from pathlib import Path; import sys
r=json.loads(Path('/output/result.json').read_text())
assert set(r)=={'schema','attempt','input_sha256','text'}
assert r['schema']==1 and r['attempt']==sys.argv[1] and r['input_sha256']==sys.argv[2]
assert 'қазақша' in r['text'] and 'проверка' in r['text']
`, c.Parser.Attempt, c.Parser.InputSHA256)
	reader.Spec.Volumes = append([]corev1.Volume(nil), plan.Job.Spec.Template.Spec.Volumes[1:2]...)
	reader.Spec.Volumes[0].PersistentVolumeClaim = reader.Spec.Volumes[0].PersistentVolumeClaim.DeepCopy()
	reader.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly = true
	reader.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "output", MountPath: "/output", ReadOnly: true}}
	if err := executePod(ctx, cluster.Client, reader); err != nil {
		return errors.New("parser output verification failed")
	}
	// Do not report success until the disposable namespace has actually gone.
	cleanupCtx, stopCleanup := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer stopCleanup()
	if err := runner.Cleanup(cleanupCtx, c.Parser); err != nil {
		return fmt.Errorf("workbench parser: cleanup: %w", err)
	}
	if err := wait(cleanupCtx, func() (bool, error) {
		var ns corev1.Namespace
		err := cluster.Client.Get(cleanupCtx, client.ObjectKey{Name: namespace}, &ns)
		return err != nil && client.IgnoreNotFound(err) == nil, client.IgnoreNotFound(err)
	}); err != nil {
		return errors.New("fixture namespace still exists")
	}
	cleanupDone = true
	// Result includes only aggregate measurements, never document or credential data.
	if operationErr := json.NewEncoder(output).Encode(map[string]any{"scenario": "S2-S4-parser-stand", "passed": true, "baseline_connections": 200, "denied_connections": 100, "unauthorized_connections": 0, "parser_seconds": seconds, "cleanup": "verified"}); operationErr != nil {
		return fmt.Errorf("workbench parser: encode: %w", operationErr)
	}
	return nil
}

const networkProbe = `import json,socket,sys
mode=sys.argv[1]; targets=json.loads(sys.argv[2])
for i in range(100):
 t=targets[i%len(targets)]; connected=False
 try:
  with socket.create_connection((t['ip'],t['port']),timeout=0.25): connected=True
 except OSError: pass
 if connected != (mode=='allow'): raise SystemExit(1)
`

func probe(p parser.Plan, name, script string, args ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: p.Namespace.Name, Labels: map[string]string{parser.OwnerLabel: p.Namespace.Labels[parser.OwnerLabel]}}, Spec: *p.Job.Spec.Template.Spec.DeepCopy()}
	pod.Spec.Volumes = nil
	pod.Spec.Containers[0].VolumeMounts = nil
	pod.Spec.Containers[0].Command = []string{"python", "-c", script}
	pod.Spec.Containers[0].Args = args
	seconds := int64(180)
	pod.Spec.ActiveDeadlineSeconds = &seconds
	return pod
}

func executePod(ctx context.Context, cl client.Client, pod *corev1.Pod) error {
	if err := cl.Create(ctx, pod); err != nil {
		return err
	}
	if err := wait(ctx, func() (bool, error) {
		var live corev1.Pod
		if err := cl.Get(ctx, client.ObjectKeyFromObject(pod), &live); err != nil {
			return false, err
		}
		if live.Status.Phase == corev1.PodFailed {
			return false, errors.New("fixture pod failed")
		}
		return live.Status.Phase == corev1.PodSucceeded, nil
	}); err != nil {
		return err
	}
	if err := cl.Delete(ctx, pod); err != nil {
		return err
	}
	return wait(ctx, func() (bool, error) {
		var live corev1.Pod
		err := cl.Get(ctx, client.ObjectKeyFromObject(pod), &live)
		return err != nil && client.IgnoreNotFound(err) == nil, client.IgnoreNotFound(err)
	})
}

func wait(ctx context.Context, check func() (bool, error)) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		done, err := check()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			if operationErr := ctx.Err(); operationErr != nil {
				return fmt.Errorf("workbench parser: err: %w", operationErr)
			}
			return nil
		case <-ticker.C:
		}
	}
}

func exerciseNetwork(ctx context.Context, cl client.Client, plan parser.Plan, targets []destination) error {
	// First demonstrate every target is reachable from this exact sandbox image
	// and runtime. Only the public probe pod receives this temporary exception.
	policy := &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: baselineStage, Namespace: plan.Namespace.Name}, Spec: netv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"ai.aenix.io/parser-probe": baselineStage}}, PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeEgress}}}
	for _, target := range targets {
		ip := netip.MustParseAddr(target.IP)
		bits := 128
		if ip.Is4() {
			bits = 32
		}
		port := intstr.FromInt32(target.Port)
		tcp := corev1.ProtocolTCP
		policy.Spec.Egress = append(policy.Spec.Egress, netv1.NetworkPolicyEgressRule{To: []netv1.NetworkPolicyPeer{{IPBlock: &netv1.IPBlock{CIDR: netip.PrefixFrom(ip, bits).String()}}}, Ports: []netv1.NetworkPolicyPort{{Port: &port, Protocol: &tcp}}})
	}
	if err := cl.Create(ctx, policy); err != nil {
		return err
	}
	targetsJSON, _ := json.Marshal(targets)
	baseline := probe(plan, baselineStage, networkProbe, "allow", string(targetsJSON))
	baseline.Labels["ai.aenix.io/parser-probe"] = baselineStage
	if err := executePod(ctx, cl, baseline); err != nil {
		return errors.New("network positive baseline failed")
	}
	if err := cl.Delete(ctx, policy); err != nil {
		return err
	}
	// A newly created probe must have no allow exception. Its 100 failures cannot
	// be explained by a missing route/runtime/target because the baseline passed.
	denied := probe(plan, "denied", networkProbe, "deny", string(targetsJSON))
	if err := executePod(ctx, cl, denied); err != nil {
		return errors.New("parser egress was not denied")
	}
	// Re-establish the positive control after the denial window so a target
	// outage cannot be counted as proof of policy enforcement.
	policy = &netv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: baselineStage, Namespace: plan.Namespace.Name}, Spec: *policy.Spec.DeepCopy()}
	if err := cl.Create(ctx, policy); err != nil {
		return err
	}
	baselineAfter := probe(plan, "baseline-after", networkProbe, "allow", string(targetsJSON))
	baselineAfter.Labels["ai.aenix.io/parser-probe"] = baselineStage
	if err := executePod(ctx, cl, baselineAfter); err != nil {
		return errors.New("post-denial positive baseline failed")
	}
	if err := cl.Delete(ctx, policy); err != nil {
		return err
	}
	return nil
}

func waitParserJob(ctx context.Context, cl client.Client, job *batchv1.Job) (float64, error) {
	start := time.Now()
	if err := wait(ctx, func() (bool, error) {
		var live batchv1.Job
		if err := cl.Get(ctx, client.ObjectKeyFromObject(job), &live); err != nil {
			return false, err
		}
		for _, condition := range live.Status.Conditions {
			if condition.Status == corev1.ConditionTrue {
				if condition.Type == batchv1.JobFailed {
					return false, errors.New("parser job failed")
				}
				if condition.Type == batchv1.JobComplete {
					return true, nil
				}
			}
		}
		return false, nil
	}); err != nil {
		return 0, err
	}
	seconds := time.Since(start).Seconds()
	// Bound includes scheduling/image pulling and five seconds termination grace.
	if seconds > 185 {
		return 0, errors.New("parser Job exceeded 185 seconds")
	}
	return seconds, nil
}
