package serverless

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// QueueAPI is the controller-facing serverless HTTP contract.
type QueueAPI interface {
	Queue(context.Context, string) (Snapshot, error)
	Drain(context.Context, string, string) (bool, error)
}

// APIClient authenticates with the controller's projected ServiceAccount token.
// Token is called per request so the caller can reread the rotated token file.
type APIClient struct {
	BaseURL string
	Token   func() (string, error)
	Client  *http.Client
}

func (a *APIClient) call(ctx context.Context, method, path string, in, out any) (int, error) {
	var b bytes.Buffer
	if in != nil {
		if e := json.NewEncoder(&b).Encode(in); e != nil {
			return 0, e
		}
	}
	r, e := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(a.BaseURL, "/")+path, &b)
	if e != nil {
		return 0, e
	}
	token, e := a.Token()
	if e != nil {
		return 0, e
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	h := a.Client
	if h == nil {
		h = &http.Client{Timeout: 10 * time.Second}
	}
	res, e := h.Do(r)
	if e != nil {
		return 0, e
	}
	defer res.Body.Close()
	if res.StatusCode == 409 {
		return res.StatusCode, nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return res.StatusCode, fmt.Errorf("serverless API: HTTP %d", res.StatusCode)
	}
	if out != nil {
		e = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
	}
	return res.StatusCode, e
}
func (a *APIClient) Queue(ctx context.Context, ep string) (Snapshot, error) {
	var v struct {
		ScalingQueue int64 `json:"scalingQueue"`
		InProgress   int64 `json:"inProgress"`
		Workers      []struct {
			ID        string
			IdleSince time.Time
			Busy      bool
		}
		StopWorkers []string `json:"stopWorkers"`
		BusyWorkers []string `json:"busyWorkers"`
	}
	_, e := a.call(ctx, "GET", "/internal/v1/endpoints/"+url.PathEscape(ep)+"/queue", nil, &v)
	q := Snapshot{InQueue: v.ScalingQueue, InProgress: v.InProgress}
	busy := map[string]bool{}
	stop := map[string]bool{}
	for _, id := range v.StopWorkers {
		stop[id] = true
	}
	for _, id := range v.BusyWorkers {
		busy[id] = true
	}
	for _, w := range v.Workers {
		q.Workers = append(q.Workers, Worker{ID: w.ID, IdleSince: w.IdleSince, Busy: w.Busy || busy[w.ID], Stop: stop[w.ID]})
	}
	return q, e
}
func (a *APIClient) Drain(ctx context.Context, ep, id string) (bool, error) {
	code, e := a.call(ctx, "POST", "/internal/v1/endpoints/"+url.PathEscape(ep)+"/workers/"+url.PathEscape(id)+"/drain", nil, nil)
	return code == 200, e
}

// WorkerEnvironment supplies SDK templates without embedding token material in
// pod specs. The Secret must already exist in the workload namespace.
func WorkerEnvironment(publicBase, endpoint, secret string) ([]corev1.EnvVar, error) {
	u, e := url.Parse(publicBase)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("public worker base must be HTTPS")
	}
	base := strings.TrimSuffix(publicBase, "/") + "/v2/" + url.PathEscape(endpoint)
	return []corev1.EnvVar{
		{Name: "RUNPOD_ENDPOINT_ID", Value: endpoint},
		{Name: "RUNPOD_POD_ID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
		{Name: "RUNPOD_AI_API_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "token"}}},
		{Name: "RUNPOD_WEBHOOK_GET_JOB", Value: base + "/job-take/$ID?compat=1"},
		{Name: "RUNPOD_WEBHOOK_POST_OUTPUT", Value: base + "/job-done/$RUNPOD_POD_ID/$ID?compat=1"},
		{Name: "RUNPOD_WEBHOOK_POST_STREAM", Value: base + "/job-stream/$RUNPOD_POD_ID/$ID?compat=1"},
		{Name: "RUNPOD_WEBHOOK_PING", Value: base + "/ping/$RUNPOD_POD_ID?compat=1"},
	}, nil
}

// ReconcileWorkers is called by the leader-elected endpoint reconciler after it
// resolves the workload cluster and prepares an approved, metered pod template.
// It never takes a management client and cannot fall back to management pods.
func ReconcileWorkers(ctx context.Context, q QueueAPI, cluster *workload.Cluster, endpoint string, policy Policy, template *corev1.Pod, now time.Time) error {
	if cluster == nil || cluster.Client == nil {
		return workload.ErrNoWorkloadCluster
	}
	if template == nil || template.Namespace == "" || template.GenerateName == "" {
		return fmt.Errorf("worker template requires namespace and generateName")
	}
	if template.Labels[api.LabelEndpoint] != endpoint || template.Labels[api.LabelTenant] != cluster.TenantNamespace || template.Labels[api.LabelBillable] != "true" {
		return fmt.Errorf("worker template requires endpoint, tenant and billable labels")
	}
	snap, e := q.Queue(ctx, endpoint)
	if e != nil {
		return e
	}
	var pods corev1.PodList
	if e = cluster.Client.List(ctx, &pods, client.InNamespace(template.Namespace), client.MatchingLabels{api.LabelEndpoint: endpoint}); e != nil {
		return e
	}
	presence := map[string]Worker{}
	for _, w := range snap.Workers {
		presence[w.ID] = w
	}
	snap.Workers = nil
	existing := map[string]*corev1.Pod{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		existing[pod.Name] = pod
		w, ok := presence[pod.Name]
		if !ok {
			w = Worker{ID: pod.Name, IdleSince: pod.CreationTimestamp.Time}
		}
		// Starting workers count toward desired capacity, and get time to initialize.
		if pod.Status.Phase == corev1.PodPending || pod.Status.Phase == "" {
			w.Busy = true
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			w.Stop = true
		}
		if !pod.DeletionTimestamp.IsZero() {
			w.Busy = true
		}
		snap.Workers = append(snap.Workers, w)
	}
	a := &podActions{api: q, cluster: cluster, endpoint: endpoint, template: template, pods: existing}
	return Apply(ctx, a, Size(now, policy, snap))
}

type podActions struct {
	api      QueueAPI
	cluster  *workload.Cluster
	endpoint string
	template *corev1.Pod
	pods     map[string]*corev1.Pod
}

func (a *podActions) Drain(ctx context.Context, id string) (bool, error) {
	return a.api.Drain(ctx, a.endpoint, id)
}
func (a *podActions) DeletePod(ctx context.Context, id string) error {
	p := a.pods[id]
	if p == nil {
		return nil
	}
	uid := p.UID
	grace := int64(0)
	e := a.cluster.Client.Delete(ctx, p, &client.DeleteOptions{GracePeriodSeconds: &grace, Preconditions: &metav1.Preconditions{UID: &uid}})
	if apierrors.IsNotFound(e) {
		e = nil
	}
	if e == nil {
		delete(a.pods, id)
	}
	return e
}
func (a *podActions) Ensure(ctx context.Context, desired int) error {
	for len(a.pods) < desired {
		p := a.template.DeepCopy()
		p.ResourceVersion = ""
		p.UID = types.UID("")
		p.Name = ""
		if e := a.cluster.Client.Create(ctx, p, client.FieldOwner(api.FieldManagerController)); e != nil {
			return e
		}
		a.pods[p.Name] = p
	}
	return nil
}
