// Package podaccess provides the shared provider access gateway for GPUPods.
// All customer traffic reaches workloads through their Kubernetes APIs.
package podaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
	"golang.org/x/crypto/ssh"
	authentication "k8s.io/api/authentication/v1"
	authorization "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var ErrDenied = errors.New("access denied")

// Target is a verified main container, never an arbitrary exec destination.
type Target struct {
	Tenant, Name, UID, PodUID, Namespace, Pod string
	Cluster                                   *workload.Cluster
}
type Targets interface {
	Get(context.Context, string, string) (Target, error)
	TCP(context.Context, string, int) (Target, error)
	Key(context.Context, string, string, ssh.PublicKey) (Target, error)
}
type KubernetesTargets struct {
	Management client.Client
	Resolver   workload.ClusterResolver
}

func (k *KubernetesTargets) object(ctx context.Context, tenant, name string) (*api.GPUPod, error) {
	p := &api.GPUPod{}
	if tenant == "" || name == "" {
		return nil, ErrDenied
	}
	if err := k.Management.Get(ctx, client.ObjectKey{Namespace: tenant, Name: name}, p); err != nil {
		return nil, ErrDenied
	}
	if p.DeletionTimestamp != nil || p.Spec.Suspended || p.Annotations[api.AnnotationUsageSuspended] != "" || p.Status.Phase != api.GPUPodRunning {
		return nil, ErrDenied
	}
	return p, nil
}
func (k *KubernetesTargets) resolve(ctx context.Context, p *api.GPUPod) (Target, error) {
	cl, err := k.Resolver.Resolve(ctx, p.Namespace)
	if err != nil {
		return Target{}, err
	}
	if cl.Name == "management" || cl.Name != p.Status.Workload.Cluster || cl.TenantNamespace != p.Status.Workload.Namespace {
		return Target{}, ErrDenied
	}
	name := "gpupod-" + string(p.UID)
	if p.Status.PodName != name {
		return Target{}, ErrDenied
	}
	var pod corev1.Pod
	if err := cl.Client.Get(ctx, client.ObjectKey{Namespace: cl.TenantNamespace, Name: name}, &pod); err != nil {
		return Target{}, ErrDenied
	}
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || pod.Labels[api.LabelTenant] != p.Namespace || pod.Labels["ai.aenix.io/gpupod-uid"] != string(p.UID) || pod.Labels[api.LabelManaged] != "true" {
		return Target{}, ErrDenied
	}
	found := false
	for _, c := range pod.Spec.Containers {
		if c.Name == "workload" {
			found = true
		}
	}
	if !found {
		return Target{}, ErrDenied
	}
	return Target{Tenant: p.Namespace, Name: p.Name, UID: string(p.UID), PodUID: string(pod.UID), Namespace: cl.TenantNamespace, Pod: name, Cluster: cl}, nil
}
func (k *KubernetesTargets) Get(ctx context.Context, tenant, name string) (Target, error) {
	p, err := k.object(ctx, tenant, name)
	if err != nil {
		return Target{}, err
	}
	return k.resolve(ctx, p)
}
func (k *KubernetesTargets) Key(ctx context.Context, tenant, name string, key ssh.PublicKey) (Target, error) {
	p, err := k.object(ctx, tenant, name)
	if err != nil {
		return Target{}, err
	}
	for _, entry := range p.Spec.SSHPublicKeys {
		allowed, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(entry))
		if err == nil && len(options) == 0 && len(bytes.TrimSpace(rest)) == 0 && bytes.Equal(allowed.Marshal(), key.Marshal()) {
			return k.resolve(ctx, p)
		}
	}
	return Target{}, ErrDenied
}
func (k *KubernetesTargets) TCP(ctx context.Context, uid string, port int) (Target, error) {
	var list api.GPUPodList
	if err := k.Management.List(ctx, &list); err != nil {
		return Target{}, err
	}
	for _, p := range list.Items {
		if string(p.UID) != uid {
			continue
		}
		p2, err := k.object(ctx, p.Namespace, p.Name)
		if err != nil {
			return Target{}, err
		}
		// Endpoints reflect effective template ports as well as explicit overrides.
		// Only controller-published TLS TCP endpoints are routable; HTTP ports and
		// internal ports never become an arbitrary port-forward API.
		expected := fmt.Sprintf("%s-%d.", uid, port)
		for _, ep := range p2.Status.Endpoints {
			if int(ep.Port) == port && strings.HasPrefix(ep.URL, "tls://"+expected) {
				return k.resolve(ctx, p2)
			}
		}
	}
	return Target{}, ErrDenied
}

type Identity interface {
	Authorize(context.Context, string, string, string) (string, error)
}

// KubernetesIdentity accepts the management API's configured identities (OIDC
// users or ServiceAccounts), then checks tenant-scoped gpupods/exec RBAC.
type KubernetesIdentity struct {
	Client    kubernetes.Interface
	Audiences []string
}

func (k *KubernetesIdentity) Authorize(ctx context.Context, token, tenant, name string) (string, error) {
	if token == "" {
		return "", ErrDenied
	}
	tr, err := k.Client.AuthenticationV1().TokenReviews().Create(ctx, &authentication.TokenReview{Spec: authentication.TokenReviewSpec{Token: token, Audiences: k.Audiences}}, metav1.CreateOptions{})
	if err != nil || !tr.Status.Authenticated || tr.Status.User.Username == "" || tr.Status.Error != "" {
		return "", ErrDenied
	}
	extra := map[string]authorization.ExtraValue{}
	for key, v := range tr.Status.User.Extra {
		extra[key] = authorization.ExtraValue(v)
	}
	sar, err := k.Client.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorization.SubjectAccessReview{Spec: authorization.SubjectAccessReviewSpec{User: tr.Status.User.Username, UID: tr.Status.User.UID, Groups: tr.Status.User.Groups, Extra: extra, ResourceAttributes: &authorization.ResourceAttributes{Namespace: tenant, Verb: "create", Group: api.GroupVersion.Group, Resource: "gpupods", Subresource: "exec", Name: name}}}, metav1.CreateOptions{})
	if err != nil || !sar.Status.Allowed || sar.Status.Denied {
		return "", ErrDenied
	}
	return tr.Status.User.Username, nil
}

type Executor interface {
	Exec(context.Context, Target, []string, bool, io.Reader, io.Writer, io.Writer, remotecommand.TerminalSizeQueue) error
}
type Forwarder interface {
	Forward(context.Context, Target, int) (io.ReadWriteCloser, error)
}
type Event struct {
	Time     time.Time `json:"time"`
	Session  string    `json:"session"`
	Action   string    `json:"action"`
	Protocol string    `json:"protocol"`
	Identity string    `json:"identity"`
	Tenant   string    `json:"tenant"`
	GPUPod   string    `json:"gpupod"`
	UID      string    `json:"uid"`
	Source   string    `json:"source"`
	Outcome  string    `json:"outcome"`
}
type Auditor interface{ Record(Event) error }

// JSONAudit emits one structured event per line. No credentials, input or
// terminal output enter the audit stream. Failure to record start denies exec.
type JSONAudit struct {
	Writer io.Writer
	mu     sync.Mutex
}

func (a *JSONAudit) Record(e Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return json.NewEncoder(a.Writer).Encode(e)
}

type Sizes struct {
	C    chan remotecommand.TerminalSize
	Done <-chan struct{}
}

func (s *Sizes) Next() *remotecommand.TerminalSize {
	select {
	case <-s.Done:
		return nil
	case v := <-s.C:
		return &v
	}
}
func (s *Sizes) Put(w, h uint32) {
	if w == 0 || h == 0 || w > 65535 || h > 65535 {
		return
	}
	v := remotecommand.TerminalSize{Width: uint16(w), Height: uint16(h)}
	select {
	case s.C <- v:
	default:
		select {
		case <-s.C:
		default:
		}
		select {
		case s.C <- v:
		default:
		}
	}
}
