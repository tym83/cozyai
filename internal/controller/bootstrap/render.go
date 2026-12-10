package bootstrap

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/controller/core"
	"github.com/tym83/cozyai/internal/security"
	"github.com/tym83/cozyai/internal/workload"
)

func object(group, version, kind, ns, name string, spec map[string]any, tenant string) *unstructured.Unstructured {
	u := core.Object(schema.GroupVersionKind{Group: group, Version: version, Kind: kind}, ns, name)
	u.SetLabels(labels(tenant))
	u.Object[specField] = spec
	return u
}

// Releases live alongside the kubeconfig on management; Helm storage lives remotely.
func Releases(c Config, source workload.Source, cluster string) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, name := range []string{kueueChart, sandboxChart, meterAgentChart, spegelChart} {
		ch := c.Charts[name]
		release := "cozyai-" + name
		out = append(out, object("source.toolkit.fluxcd.io", "v1", "GitRepository", c.Tenant, release, map[string]any{"interval": "5m", "url": ch.URL, "ref": map[string]any{"commit": ch.Revision}}, c.Tenant))
		values := map[string]any{}
		if ch.Values != nil {
			values = runtime.DeepCopyJSON(ch.Values)
		}
		configureReleaseValues(name, values, c, cluster)
		spec := map[string]any{
			"interval": "5m", "timeout": "10m", "releaseName": release, "targetNamespace": SystemNamespace, "storageNamespace": SystemNamespace,
			"kubeConfig": map[string]any{"secretRef": map[string]any{nameField: source.SecretName, "key": source.Key}},
			"chart":      map[string]any{specField: map[string]any{"chart": ch.Path, "version": ch.Version, "reconcileStrategy": "Revision", "sourceRef": map[string]any{kindField: "GitRepository", nameField: release}}},
			"install":    map[string]any{"createNamespace": true, "crds": "CreateReplace", "remediation": map[string]any{"retries": int64(-1)}},
			"upgrade":    map[string]any{"crds": "CreateReplace", "remediation": map[string]any{"retries": int64(-1)}}, "values": values,
		}
		patches, err := corporatePatches(name, values, security.WorkloadPolicyFromEnv())
		if err != nil {
			return nil, err
		}
		if len(patches) > 0 {
			spec["postRenderers"] = []any{map[string]any{"kustomize": map[string]any{"patches": patches}}}
		}
		if name == sandboxChart {
			// This upstream chart uses Chart.Version verbatim as a label. Flux
			// Revision reconciliation adds +<sha>, which is illegal in labels.
			// Preserve revision reconciliation and normalize the descriptive label.
			spec["commonMetadata"] = map[string]any{"labels": map[string]any{"helm.sh/chart": release}}
		}
		hr := object("helm.toolkit.fluxcd.io", "v2", "HelmRelease", c.Tenant, release, spec, c.Tenant)
		// Cozystack's tenant Flux shard can resolve and reach ComputePlane
		// Service addresses from the workload kubeconfig (as in AEP delivery).
		metadata := hr.GetLabels()
		metadata["sharding.fluxcd.io/key"] = "tenants"
		hr.SetLabels(metadata)
		out = append(out, hr)
	}
	return out, nil
}

// Quotas projects distinct GPUClass resources into Kueue and the hard quota.
// ResourceQuota cannot enforce per-class limits on aliases of one resource.
func Quotas(c Config, classes map[string]api.GPUClass) ([]client.Object, error) {
	var out []client.Object
	hard := map[string]any{}
	for _, g := range classes {
		if g.Spec.Source.DevicePlugin != nil {
			hard["requests."+g.Spec.Source.DevicePlugin.ResourceName] = "0"
		}
	}
	groups := map[string][]any{}
	budgets := append([]Budget(nil), c.Budgets...)
	sort.Slice(budgets, func(i, j int) bool { return budgets[i].Class < budgets[j].Class })
	totals := map[string]int64{}
	for _, b := range budgets {
		cl, ok := classes[b.Class]
		if !ok || cl.Spec.Source.DevicePlugin == nil {
			return nil, fmt.Errorf("GPUClass %s has no device plugin", b.Class)
		}
		res := cl.Spec.Source.DevicePlugin.ResourceName
		if _, exists := totals[res]; exists {
			return nil, fmt.Errorf("GPU classes sharing %s cannot have independent hard quotas; use distinct device-plugin resources", res)
		}
		totals[res] = b.Hard
		nodeLabels := map[string]any{}
		for k, v := range b.NodeLabels {
			nodeLabels[k] = v
		}
		tolerations := []any{}
		for _, t := range cl.Spec.Tolerations {
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(core.Ptr(t.Toleration()))
			if err != nil {
				return nil, err
			}
			tolerations = append(tolerations, m)
		}
		// Cohort borrowing requires the SAME flavor identity in every member queue.
		// Hash placement constraints, not tenant/budget, so incompatible placements never alias.
		flavorSpec := map[string]any{"nodeLabels": nodeLabels, "tolerations": tolerations}
		data, _ := json.Marshal(flavorSpec)
		digest := sha256.Sum256(data)
		flavor := fmt.Sprintf("cozyai-%s-%x", b.Class, digest[:8])
		rf := object("kueue.x-k8s.io", "v1beta2", "ResourceFlavor", "", flavor, flavorSpec, c.Tenant)
		rf.SetLabels(map[string]string{api.LabelManaged: "true", Label: "true", "ai.aenix.io/gpu-class": b.Class})
		out = append(out, rf)
		resourceQuota := map[string]any{nameField: res, "nominalQuota": b.Nominal}
		if c.Cohort != "" {
			resourceQuota["borrowingLimit"] = b.Hard - b.Nominal
		}
		groups[res] = append(groups[res], map[string]any{nameField: flavor, "resources": []any{resourceQuota}})
	}
	keys := []string{}
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	resourceGroups := []any{}
	for _, res := range keys {
		hard["requests."+res] = fmt.Sprint(totals[res])
		resourceGroups = append(resourceGroups, map[string]any{"coveredResources": []any{res}, "flavors": groups[res]})
	}
	qname := "cozyai-" + c.Tenant
	quota := object("", "v1", "ResourceQuota", c.Tenant, "cozyai-gpu", map[string]any{"hard": hard}, c.Tenant)
	// Apply the hard ceiling before allowing queue admissions.
	out = append([]client.Object{quota}, out...)
	if len(resourceGroups) > 0 {
		cq := map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{api.LabelManaged: "true", api.LabelTenant: c.Tenant}}, "resourceGroups": resourceGroups, "queueingStrategy": "BestEffortFIFO", "preemption": map[string]any{"withinClusterQueue": "LowerPriority", "reclaimWithinCohort": "LowerPriority"}}
		if c.Cohort != "" {
			cq["cohortName"] = c.Cohort
			cq["fairSharing"] = map[string]any{"weight": "1"}
		}
		out = append(out, object("kueue.x-k8s.io", "v1beta2", "ClusterQueue", "", qname, cq, c.Tenant), object("kueue.x-k8s.io", "v1beta2", "LocalQueue", c.Tenant, "cozyai", map[string]any{"clusterQueue": qname}, c.Tenant))
	}
	return out, nil
}

func namespace(name string, tenant string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels(tenant)}}
}

func configureReleaseValues(name string, values map[string]any, c Config, cluster string) {
	if name == kueueChart {
		// The upstream chart expects this setting to be a YAML string.
		cfg, _ := values["managerConfig"].(map[string]any)
		if cfg == nil {
			cfg = map[string]any{}
		}
		values["managerConfig"] = cfg
		controller := map[string]any{
			apiVersionField: "config.kueue.x-k8s.io/v1beta2", kindField: "Configuration",
			"health":         map[string]any{"healthProbeBindAddress": ":8081"},
			"metrics":        map[string]any{"bindAddress": ":8443"},
			"webhook":        map[string]any{"port": int64(9443)},
			"leaderElection": map[string]any{"leaderElect": true, "resourceName": "c1f6bfd2.kueue.x-k8s.io"},
			"integrations":   map[string]any{"frameworks": []any{"batch/job", "pod"}},
		}
		if raw, ok := cfg["controllerManagerConfigYaml"].(string); ok {
			_ = yaml.Unmarshal([]byte(raw), &controller)
		}
		controller["managedJobsNamespaceSelector"] = map[string]any{"matchLabels": map[string]any{api.LabelManaged: "true"}}
		controller["manageJobsWithoutQueueName"] = false
		controller["fairSharing"] = map[string]any{"preemptionStrategies": []any{"LessThanOrEqualToFinalShare", "LessThanInitialShare"}}
		data, _ := yaml.Marshal(controller)
		cfg["controllerManagerConfigYaml"] = string(data)
	}
	if name == sandboxChart {
		values["namespace"] = map[string]any{"create": false, nameField: SystemNamespace}
		cfg, _ := values["controller"].(map[string]any)
		if cfg == nil {
			cfg = map[string]any{}
		}
		values["controller"] = cfg
		cfg["extensions"] = true
		cfg["leaderElect"] = true
	}
	if name == meterAgentChart {
		policy := security.WorkloadPolicyFromEnv()
		cidrs := make([]any, len(policy.PrivateEgressCIDRs))
		for i, cidr := range policy.PrivateEgressCIDRs {
			cidrs[i] = cidr
		}
		ca := ""
		if policy.BundleFile != "" {
			ca = "cozyai-corporate-ca"
		}
		values["hardening"] = map[string]any{"caBundleConfigMap": ca, "httpProxy": policy.HTTPProxy, "httpsProxy": policy.HTTPSProxy, "noProxy": policy.NoProxy, "privateOnly": policy.PrivateOnly, "internalIngressClass": policy.IngressClass, "privateEgressCIDRs": cidrs}
		values["cluster"] = cluster
		values["tenant"] = c.Tenant
		values["meterURL"] = c.MeterURL
		values["tokenSecret"] = meterAgentRelease
	}
}
