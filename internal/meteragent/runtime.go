package meteragent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

type HTTPSender struct {
	URL, TokenFile string
	Client         *http.Client
}

func (s *HTTPSender) Send(ctx context.Context, b Batch) ([]string, error) {
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("meter URL must use public HTTPS")
	}
	token, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("ingest returned %d", res.StatusCode)
	}
	var ack struct {
		Acked []string `json:"acked"`
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&ack)
	return ack.Acked, err
}

// Run watches API objects and kubelet Events. All spool writes are serialized
// through one loop; retries use cached objects, including deleting pods.
func (a *Agent) Run(ctx context.Context, k kubernetes.Interface, d dynamic.Interface) error {
	factory := informers.NewSharedInformerFactory(k, 0)
	pods := factory.Core().V1().Pods().Informer()
	nodes := factory.Core().V1().Nodes().Informer()
	leases := factory.Coordination().V1().Leases().Informer()
	events := factory.Core().V1().Events().Informer()
	volumes := factory.Core().V1().PersistentVolumeClaims().Informer()
	updates := make(chan any, 4096)
	enqueue := func(o any) {
		select {
		case updates <- o:
		case <-ctx.Done():
		}
	}
	for _, inf := range []cache.SharedIndexInformer{pods, nodes, events, volumes} {
		if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: enqueue, UpdateFunc: func(_, n any) { enqueue(n) }, DeleteFunc: func(o any) {
			if t, ok := o.(cache.DeletedFinalStateUnknown); ok {
				o = t.Obj
			}
			enqueue(o)
		}}); err != nil {
			return err
		}
	}
	var vm cache.SharedIndexInformer
	if groups, err := k.Discovery().ServerResourcesForGroupVersion("kubevirt.io/v1"); err == nil && groups != nil && d != nil {
		df := dynamicinformer.NewDynamicSharedInformerFactory(d, 0)
		vm = df.ForResource(schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}).Informer()
		if _, err = vm.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: enqueue, UpdateFunc: func(_, n any) { enqueue(n) }}); err != nil {
			return err
		}
		df.Start(ctx.Done())
	}
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), pods.HasSynced, nodes.HasSynced, leases.HasSynced, events.HasSynced, volumes.HasSynced) {
		return fmt.Errorf("agent informer sync failed")
	}
	seenEvents := map[string]string{}
	observe := func(o any) error {
		now := time.Now().UTC()
		switch v := o.(type) {
		case *core.Pod:
			if v.Labels[api.LabelManaged] != "true" || v.Labels[api.LabelBillable] != "true" {
				return nil
			}
			finalizers := slices.Clone(v.Finalizers)
			if !slices.Contains(finalizers, api.FinalizerMeter) && v.DeletionTimestamp == nil {
				finalizers = append(finalizers, api.FinalizerMeter)
				patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": v.ResourceVersion, "finalizers": finalizers}})
				if _, err := k.CoreV1().Pods(v.Namespace).Patch(ctx, v.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
					return err
				}
			}
			var lost *time.Time
			if v.Spec.NodeName != "" {
				if obj, exists, _ := nodes.GetStore().GetByKey(v.Spec.NodeName); exists {
					n := obj.(*core.Node)
					if n.Labels[LabelBillingMode] == "node" {
						v = v.DeepCopy()
						v.Labels[LabelBillingMode] = "node"
					}
					var last time.Time
					ready := false
					for _, c := range n.Status.Conditions {
						if c.Type == core.NodeReady {
							last = c.LastHeartbeatTime.Time
							ready = c.Status == core.ConditionTrue
						}
					}
					if obj, ok, _ := leases.GetStore().GetByKey("kube-node-lease/" + n.Name); ok {
						// Lease timestamps are obtained without depending on node status cadence.
						data, _ := json.Marshal(obj)
						var lease struct {
							Spec struct {
								RenewTime *time.Time `json:"renewTime"`
							} `json:"spec"`
						}
						if json.Unmarshal(data, &lease) == nil && lease.Spec.RenewTime != nil {
							last = *lease.Spec.RenewTime
						}
					}
					if last.After(now) {
						heartbeatSkew.Set(last.Sub(now).Seconds())
					}
					if !last.IsZero() && (!ready || now.Sub(last) > time.Minute) {
						lost = &last
					}
				}
			}
			remove, err := a.ObservePod(v, lost, now)
			if err != nil {
				return err
			}
			if remove && slices.Contains(v.Finalizers, api.FinalizerMeter) {
				finalizers = slices.DeleteFunc(slices.Clone(v.Finalizers), func(s string) bool { return s == api.FinalizerMeter })
				patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": v.ResourceVersion, "finalizers": finalizers}})
				_, err = k.CoreV1().Pods(v.Namespace).Patch(ctx, v.Name, types.MergePatchType, patch, metav1.PatchOptions{})
				return err
			}
		case *core.Event:
			if seenEvents[string(v.UID)] == v.ResourceVersion {
				return nil
			}
			if v.InvolvedObject.Kind != "Pod" || (v.Reason != "Started" && v.Reason != "Killing") {
				return nil
			}
			at := v.EventTime.Time
			if at.IsZero() {
				at = v.LastTimestamp.Time
			}
			if at.IsZero() {
				return nil
			}
			e := store.LifecycleEvent{WorkloadCluster: a.Cluster, ObjectUID: string(v.InvolvedObject.UID), Reason: v.Reason, At: at, Namespace: v.Namespace, Name: v.InvolvedObject.Name}
			// Event watches are independent of container-status intervals. Keep only
			// billable identities known to this agent; never collect another tenant.
			known := false
			for _, r := range a.Spool.State.Records {
				if r.Interval.ObjectUID == e.ObjectUID {
					known = true
					break
				}
			}
			if !known {
				return nil
			}
			seenEvents[string(v.UID)] = v.ResourceVersion
			if !slices.Contains(a.Spool.State.Lifecycle, e) {
				a.Spool.State.Lifecycle = append(a.Spool.State.Lifecycle, e)
				return a.Spool.Save()
			}
		case *core.Node:
			if v.Labels[api.LabelTenant] != a.Tenant {
				return nil
			}
			if v.Labels[LabelWarm] != "true" {
				for _, r := range a.Spool.State.Records {
					if r.Interval.ObjectUID == string(v.UID) && r.Interval.Product == usage.ProductWarmNode && r.Interval.End == nil {
						iv := r.Interval
						iv.End = &now
						iv.EndSource = usage.EndObjectDeleted
						if err := a.put(iv, now); err != nil {
							return err
						}
					}
				}
				return nil
			}
			iv := a.objectInterval(v.ObjectMeta, "Node", usage.ProductWarmNode, now)
			iv.CapacityClass = usage.CapacityReserve
			gpu := v.Status.Allocatable[core.ResourceName("nvidia.com/gpu")]
			iv.GPUCount = int32(gpu.Value())
			for _, c := range v.Status.Conditions {
				if c.Type == core.NodeReady && c.Status != core.ConditionTrue {
					t := c.LastHeartbeatTime.Time
					iv.End = &t
					iv.EndSource = usage.EndNodeLost
				}
			}
			return a.put(iv, now)
		case *core.PersistentVolumeClaim:
			if v.Labels[api.LabelBillable] != "true" || v.Labels[api.LabelTenant] != a.Tenant {
				return nil
			}
			iv := a.objectInterval(v.ObjectMeta, "PersistentVolumeClaim", usage.ProductVolume, now)
			q := v.Spec.Resources.Requests[core.ResourceStorage]
			iv.StorageBytes = q.Value()
			if v.Spec.StorageClassName != nil {
				iv.ResourceClass = *v.Spec.StorageClassName
			}
			return a.put(iv, now)
		case *unstructured.Unstructured:
			if v.GetLabels()[api.LabelBillable] != "true" || v.GetLabels()[api.LabelTenant] != a.Tenant {
				return nil
			}
			phase, _, _ := unstructured.NestedString(v.Object, "status", "phase")
			if phase != "Running" && phase != "Succeeded" && phase != "Failed" {
				return nil
			}
			meta := metav1.ObjectMeta{Name: v.GetName(), Namespace: v.GetNamespace(), UID: v.GetUID(), Labels: v.GetLabels(), CreationTimestamp: v.GetCreationTimestamp(), DeletionTimestamp: v.GetDeletionTimestamp()}
			iv := a.objectInterval(meta, "VirtualMachineInstance", usage.ProductVM, now)
			gpus, _, _ := unstructured.NestedSlice(v.Object, "spec", "domain", "devices", "gpus")
			iv.GPUCount = int32(len(gpus))
			if iv.GPUCount == 0 {
				return nil
			}
			transitions, _, _ := unstructured.NestedSlice(v.Object, "status", "phaseTransitionTimestamps")
			for _, x := range transitions {
				m, ok := x.(map[string]any)
				if !ok {
					continue
				}
				p, _ := m["phase"].(string)
				ts, _ := m["phaseTransitionTimestamp"].(string)
				t, err := time.Parse(time.RFC3339Nano, ts)
				if err != nil {
					continue
				}
				if p == "Running" {
					iv.Start = t
				}
				if p == "Succeeded" || p == "Failed" {
					iv.End = &t
					iv.EndSource = usage.EndObjectDeleted
				}
			}
			return a.put(iv, now)
		}
		return nil
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if a.Spool.Failed != nil {
			return a.Spool.Failed
		}
		select {
		case <-ctx.Done():
			return a.Spool.Save()
		case o := <-updates:
			if err := observe(o); err != nil {
				slog.Error("observe workload", "error", err)
			}
		case <-ticker.C:
			a.updateMetrics()
			if err := a.Flush(ctx); err != nil {
				slog.Warn("meter ingest unavailable", "error", err)
			}
			for _, inf := range []cache.SharedIndexInformer{pods, nodes, volumes, vm, events} {
				if inf == nil {
					continue
				}
				for _, o := range inf.GetStore().List() {
					if err := observe(o); err != nil {
						slog.Error("checkpoint workload", "error", err)
					}
				}
			}
		}
	}
}
func (a *Agent) objectInterval(m metav1.ObjectMeta, kind string, p usage.Product, now time.Time) usage.IntervalUsage {
	iv := usage.IntervalUsage{IntervalID: string(m.UID) + "/0", Product: p, Attribution: usage.Attribution{Tenant: a.Tenant}, WorkloadCluster: a.Cluster, Namespace: m.Namespace, ObjectKind: kind, ObjectName: m.Name, ObjectUID: string(m.UID), GPUClass: m.Labels[LabelGPUClass], Start: m.CreationTimestamp.Time, CheckpointAt: now, CapacityClass: usage.CapacityOnDemand, Billable: true}
	if m.DeletionTimestamp != nil {
		t := m.DeletionTimestamp.Time
		iv.End = &t
		iv.EndSource = usage.EndObjectDeleted
	}
	return iv
}
