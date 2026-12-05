// Package routing resolves tenant-visible endpoints and coordinates activation.
package routing

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	coordination "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ai "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/keymaterial"
	"github.com/tym83/cozyai/internal/store"
)

type External struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Region    string   `json:"region"`
	Models    []string `json:"models"`
	Tenants   []string `json:"tenants"`
	TokenFile string   `json:"tokenFile"`
}
type Target struct {
	Endpoint                        ai.InferenceEndpoint
	Model, Revision, URL, TokenFile string
	Mirrors                         []Target
	External                        bool
}

func (t Target) ID() string {
	if t.External {
		return "external/" + t.Endpoint.Name
	}
	return t.Endpoint.Namespace + "/" + t.Endpoint.Name
}

type Router struct {
	Admission      func(context.Context, store.APIKey, string, Target) error
	Client         client.Client
	ProviderTenant string
	Externals      []External
	AllowedRegions []string
	Pick           func(int32) int32
}

func Allowed(k store.APIKey, model string) bool {
	return keymaterial.Allowed(k, model)
}

func (r *Router) visible(e ai.InferenceEndpoint, tenant string) bool {
	return e.Spec.Publish != nil && (e.Namespace == tenant || (e.Namespace == r.ProviderTenant && e.Spec.Publish.Visibility == ai.VisibilityPublic))
}

func (r *Router) List(ctx context.Context, k store.APIKey) ([]string, error) {
	var list ai.InferenceEndpointList
	if err := r.Client.List(ctx, &list); err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, e := range list.Items {
		if r.visible(e, k.Tenant) {
			names[e.Spec.Publish.Name] = true
			names[e.Namespace+"/"+e.Name] = true
			for _, a := range e.Spec.LoRAAdapters {
				names[a.Name] = true
			}
		}
	}
	for _, p := range r.Externals {
		if r.externalAllowed(p, k.Tenant) {
			for _, m := range p.Models {
				names[m] = true
			}
		}
	}
	out := []string{}
	for n := range names {
		if Allowed(k, n) {
			if r.Admission != nil {
				if _, err := r.Resolve(ctx, k, n); err != nil {
					continue
				}
			}
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (r *Router) externalAllowed(p External, tenant string) bool {
	u, e := url.Parse(p.URL)
	return e == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && p.Region != "" && slices.Contains(r.AllowedRegions, p.Region) && slices.Contains(p.Tenants, tenant)
}

func (r *Router) Resolve(ctx context.Context, k store.APIKey, model string) (Target, error) {
	if !Allowed(k, model) {
		return Target{}, apierr.New(403, apierr.CodeModelNotAllowed, "model is not allowed for this key")
	}
	var list ai.InferenceEndpointList
	if err := r.Client.List(ctx, &list); err != nil {
		return Target{}, err
	}
	// Local names take precedence over public names, including LoRA aliases.
	slices.SortFunc(list.Items, func(a, b ai.InferenceEndpoint) int {
		if a.Namespace == k.Tenant && b.Namespace != k.Tenant {
			return -1
		}
		if b.Namespace == k.Tenant && a.Namespace != k.Tenant {
			return 1
		}
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	for _, e := range list.Items {
		if !r.visible(e, k.Tenant) {
			continue
		}
		upstream := e.Spec.Publish.Name
		match := model == upstream || model == e.Namespace+"/"+e.Name
		for _, a := range e.Spec.LoRAAdapters {
			if model == a.Name {
				match = true
				upstream = a.Name
			}
		}
		if !match {
			continue
		}
		if err := StateError(e); err != nil {
			return Target{}, err
		}
		t := Target{Endpoint: e, Model: upstream}
		total := int32(0)
		for _, v := range e.Spec.Revisions {
			total += v.Weight
		}
		if total <= 0 {
			return Target{}, apierr.New(502, apierr.CodeModelUnavailable, "no serving revision")
		}
		pick := rand.Int32N(total)
		if r.Pick != nil {
			pick = r.Pick(total)
		}
		for _, v := range e.Spec.Revisions {
			u := revisionURL(e, v.Name)
			if v.Mirror {
				t.Mirrors = append(t.Mirrors, Target{Endpoint: e, Model: upstream, Revision: v.Name, URL: u})
			}
			if pick >= 0 && pick < v.Weight {
				t.Revision = v.Name
				t.URL = u
			}
			pick -= v.Weight
		}
		if r.Admission != nil {
			if err := r.Admission(ctx, k, model, t); err != nil {
				return Target{}, err
			}
		}
		return t, nil
	}
	for _, p := range r.Externals {
		if r.externalAllowed(p, k.Tenant) && slices.Contains(p.Models, model) {
			t := Target{Endpoint: ai.InferenceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: p.Name}}, Model: model, URL: p.URL, TokenFile: p.TokenFile, External: true}
			if r.Admission != nil {
				if err := r.Admission(ctx, k, model, t); err != nil {
					return Target{}, err
				}
			}
			return t, nil
		}
	}
	return Target{}, apierr.New(404, apierr.CodeModelNotFound, "model not found")
}

func revisionURL(e ai.InferenceEndpoint, name string) string {
	for _, v := range e.Status.Revisions {
		if v.Name == name && v.ServiceURL != "" {
			return v.ServiceURL
		}
	}
	if len(e.Spec.Revisions) == 1 {
		return e.Status.ServiceURL
	}
	return ""
}

func StateError(e ai.InferenceEndpoint) error {
	if e.Annotations["ai.aenix.io/usage-suspended"] != "" {
		return apierr.New(402, apierr.CodeInsufficientBalance, "tenant usage policy blocks admission")
	}
	if e.Spec.Suspended {
		return apierr.New(409, apierr.CodeEndpointSuspended, "endpoint is suspended")
	}
	if e.Status.State != ai.EndpointFailed {
		return nil
	}
	switch e.Status.Reason {
	case ai.ReasonNoCapacity:
		return apierr.New(503, apierr.CodeNoCapacity, "no capacity").WithRetryAfter(5 * time.Second)
	case ai.ReasonQuotaExceeded:
		return apierr.New(429, apierr.CodeQuotaExceeded, "endpoint quota exceeded")
	case ai.ReasonUnapproved:
		return apierr.New(403, apierr.CodeModelNotApproved, "model is not approved")
	default:
		return apierr.New(502, apierr.CodeModelUnavailable, "model is unavailable")
	}
}

type Activity interface {
	Draining(context.Context, string) (bool, error)
}
type Activator struct {
	Client             client.Client
	Activity           Activity
	Namespace, Replica string
	Wait               time.Duration
	QueueLimit         int
	mu                 sync.Mutex
	waiting            map[string]int
	OnQueue            func(int)
	OnWait             func(time.Duration)
}

func LeaseName(id string) string {
	return fmt.Sprintf("cozyai-activate-%x", sha256.Sum256([]byte(id)))[:32]
}

func (a *Activator) lease(ctx context.Context, id string) error {
	key := types.NamespacedName{Namespace: a.Namespace, Name: LeaseName(id)}
	var lease coordination.Lease
	err := a.Client.Get(ctx, key, &lease)
	now := metav1.NewMicroTime(time.Now().UTC())
	duration := int32(30)
	if apierrors.IsNotFound(err) {
		return client.IgnoreAlreadyExists(a.Client.Create(ctx, &coordination.Lease{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{"ai.aenix.io/activation": "true"}, Annotations: map[string]string{"ai.aenix.io/endpoint": id}}, Spec: coordination.LeaseSpec{HolderIdentity: &a.Replica, LeaseDurationSeconds: &duration, RenewTime: &now}}))
	}
	if err != nil {
		return err
	}
	own := lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity == a.Replica
	expired := lease.Spec.RenewTime == nil || lease.Spec.LeaseDurationSeconds == nil || time.Now().After(lease.Spec.RenewTime.Add(time.Duration(*lease.Spec.LeaseDurationSeconds)*time.Second))
	if own || expired {
		lease.Spec.HolderIdentity = &a.Replica
		lease.Spec.LeaseDurationSeconds = &duration
		lease.Spec.RenewTime = &now
		err = a.Client.Update(ctx, &lease)
		if apierrors.IsConflict(err) {
			return nil
		}
		return err
	}
	return nil
}

func (a *Activator) Ready(ctx context.Context, t Target) (Target, error) {
	if t.External {
		return t, nil
	}
	draining := false
	var err error
	if a.Activity != nil {
		draining, err = a.Activity.Draining(ctx, t.ID())
		if err != nil {
			return t, err
		}
	}
	if !draining && (t.Endpoint.Status.State == ai.EndpointReady || t.Endpoint.Status.State == ai.EndpointScaling) && t.URL != "" {
		return t, nil
	}
	limit := a.QueueLimit
	if limit <= 0 {
		limit = 100
	}
	a.mu.Lock()
	if a.waiting == nil {
		a.waiting = map[string]int{}
	}
	if a.waiting[t.ID()] >= limit {
		a.mu.Unlock()
		return t, activating()
	}
	a.waiting[t.ID()]++
	if a.OnQueue != nil {
		a.OnQueue(1)
	}
	a.mu.Unlock()
	start := time.Now()
	defer func() {
		a.mu.Lock()
		a.waiting[t.ID()]--
		if a.waiting[t.ID()] == 0 {
			delete(a.waiting, t.ID())
		}
		a.mu.Unlock()
		if a.OnQueue != nil {
			a.OnQueue(-1)
		}
		if a.OnWait != nil {
			a.OnWait(time.Since(start))
		}
	}()
	wait := a.Wait
	if wait <= 0 {
		wait = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	renew := time.Time{}
	for {
		if time.Since(renew) >= 10*time.Second {
			if err = a.lease(ctx, t.ID()); err != nil {
				return t, err
			}
			renew = time.Now()
		}
		var e ai.InferenceEndpoint
		if err = a.Client.Get(ctx, types.NamespacedName{Namespace: t.Endpoint.Namespace, Name: t.Endpoint.Name}, &e); err != nil {
			return t, err
		}
		if err = StateError(e); err != nil {
			return t, err
		}
		if e.Status.State == ai.EndpointReady || e.Status.State == ai.EndpointScaling {
			draining = false
			if a.Activity != nil {
				draining, err = a.Activity.Draining(ctx, t.ID())
				if err != nil {
					return t, err
				}
			}
			u := revisionURL(e, t.Revision)
			if !draining && u != "" {
				t.Endpoint = e
				t.URL = u
				return t, nil
			}
		}
		select {
		case <-ctx.Done():
			return t, activating()
		case <-tick.C:
		}
	}
}

func activating() *apierr.Error {
	return apierr.New(503, apierr.CodeModelActivating, "model is activating; retry later").WithRetryAfter(5 * time.Second)
}
