// Command cozyai exports Kubernetes configuration as clean Git-ready manifests.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/tym83/cozyai/internal/security"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"github.com/tym83/cozyai/internal/gitops"
	"github.com/tym83/cozyai/internal/telemetry"
)

func main() {
	security.Startup()
	shutdown, telemetryErr := telemetry.Start("cli")
	if telemetryErr != nil {
		fmt.Fprintln(os.Stderr, telemetryErr)
		os.Exit(1)
	}
	err := run(context.Background(), os.Args[1:], os.Stdout)
	shutdown()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(out, "Usage: cozyai export [--kubeconfig FILE] [--context NAME] [-n NAMESPACE] RESOURCE [NAME]\nExports ai.aenix.io objects without runtime metadata or status.")
		return nil
	}
	if args[0] != "export" {
		return fmt.Errorf("unknown command %q", args[0])
	}
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(out)
	path := fs.String("kubeconfig", "", "Kubeconfig path (defaults to KUBECONFIG)")
	contextName := fs.String("context", "", "Kubeconfig context")
	ns := fs.String("n", "", "Namespace (defaults to current context)")
	if err := fs.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return fmt.Errorf("export requires RESOURCE [NAME]")
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = *path
	config := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: *contextName})
	cfg, err := config.ClientConfig()
	if err == nil {
		cfg, err = security.HardenKubernetesConfig(cfg)
	}
	if err != nil {
		return err
	}
	if *ns == "" {
		*ns, _, err = config.Namespace()
		if err != nil {
			return err
		}
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return err
	}
	resources, err := dc.ServerResourcesForGroupVersion("ai.aenix.io/v1alpha1")
	if err != nil {
		return err
	}
	var selected *metav1.APIResource
	for _, r := range resources.APIResources {
		if strings.Contains(r.Name, "/") {
			continue
		}
		if r.Name == fs.Arg(0) || strings.EqualFold(r.Kind, fs.Arg(0)) || r.SingularName == fs.Arg(0) {
			selected = &r
			break
		}
	}
	if selected == nil {
		return fmt.Errorf("unknown ai.aenix.io resource %q", fs.Arg(0))
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	scoped := dyn.Resource(schema.GroupVersionResource{Group: "ai.aenix.io", Version: "v1alpha1", Resource: selected.Name})
	var resource dynamic.ResourceInterface = scoped
	if selected.Namespaced {
		resource = scoped.Namespace(*ns)
	}
	if fs.NArg() == 2 {
		o, err := resource.Get(ctx, fs.Arg(1), metav1.GetOptions{})
		if err != nil {
			return err
		}
		clean, err := gitops.Manifest(o)
		if err != nil {
			return err
		}
		b, err := yaml.Marshal(clean.Object)
		if err != nil {
			return err
		}
		_, err = out.Write(b)
		return err
	}
	list, err := resource.List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].GetName() < list.Items[j].GetName() })
	for i := range list.Items {
		clean, err := gitops.Manifest(&list.Items[i])
		if err != nil {
			return err
		}
		b, err := yaml.Marshal(clean.Object)
		if err != nil {
			return err
		}
		if i > 0 {
			if _, err = fmt.Fprintln(out, "---"); err != nil {
				return err
			}
		}
		if _, err = out.Write(b); err != nil {
			return err
		}
	}
	return nil
}
