//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
)

var (
	roleRoot     *testing.T
	execAttempts = map[string]bool{}
	execTargets  = map[string]*rest.Config{}
)

func execTarget(t *testing.T, tenant string) *rest.Config {
	t.Helper()
	if cfg := execTargets[tenant]; cfg != nil {
		return cfg
	}
	if execAttempts[tenant] {
		t.Fatal("ComputePlane fixture setup already failed")
	}
	execAttempts[tenant] = true
	cluster := strings.TrimPrefix(tenant, "tenant-")
	manifest := `{"apiVersion":"v1","kind":"List","items":[{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"cozyai-e2e"}},{"apiVersion":"v1","kind":"Pod","metadata":{"name":"role-exec","namespace":"cozyai-e2e","labels":{"ai.aenix.io/e2e":"roles"}},"spec":{"automountServiceAccountToken":false,"activeDeadlineSeconds":7200,"restartPolicy":"Never","containers":[{"name":"probe","image":"busybox:1.37","command":["sh","-ec","echo cozyai-e2e >/tmp/index.html; exec httpd -f -p 8080 -h /tmp"],"resources":{"requests":{"cpu":"10m","memory":"16Mi"},"limits":{"cpu":"100m","memory":"32Mi"}}}]}}]}`
	if _, err := cp(cluster, []byte(manifest), "apply", "--validate=false", "-f", "-"); err != nil {
		t.Fatal(err)
	}
	owner := t
	if roleRoot != nil {
		owner = roleRoot
	}
	owner.Cleanup(func() {
		delete(execTargets, tenant)
		delete(execAttempts, tenant)
		if _, err := cp(cluster, nil, "-n", "cozyai-e2e", "delete", "pod", "role-exec", "--ignore-not-found", "--wait=false"); err != nil {
			t.Error(err)
		}
	})
	if _, err := cp(cluster, nil, "-n", "cozyai-e2e", "wait", "pod/role-exec", "--for=condition=Ready", "--timeout=60s"); err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", filepath.Join("..", "..", "stand", ".state", tenant+"-computeplane.kubeconfig"))
	if err != nil {
		t.Fatal("cannot read prepared ComputePlane kubeconfig")
	}
	cfg.Timeout = 20 * time.Second
	execTargets[tenant] = cfg
	return cfg
}

func specialRoleProbe(t *testing.T, cfg *rest.Config, cell roleCell) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	switch cell.Resource {
	case "secrets":
		admin, err := kubernetes.NewForConfig(managementConfig(t))
		if err != nil {
			return false, err
		}
		name := fmt.Sprintf("e2e-r-secret-%d", time.Now().UnixNano())
		_, err = admin.CoreV1().Secrets(cell.Target).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, StringData: map[string]string{"sentinel": "e2e-not-key-material"}}, metav1.CreateOptions{})
		if err != nil {
			return false, err
		}
		defer func() {
			_ = admin.CoreV1().Secrets(cell.Target).Delete(context.Background(), name, metav1.DeleteOptions{})
		}()
		actor, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return false, err
		}
		_, err = actor.CoreV1().Secrets(cell.Target).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsForbidden(err) {
			return false, nil
		}
		return err == nil, err
	case "pods/exec":
		target := execTarget(t, cell.Target)
		actor := rest.CopyConfig(target)
		if cell.Role != "provider-admin" {
			actor = &rest.Config{Host: target.Host, TLSClientConfig: rest.TLSClientConfig{CAData: target.CAData, CAFile: target.CAFile, ServerName: target.ServerName}, BearerToken: cfg.BearerToken, Timeout: 20 * time.Second}
		}
		k, err := kubernetes.NewForConfig(actor)
		if err != nil {
			return false, err
		}
		url := k.CoreV1().RESTClient().Post().Namespace("cozyai-e2e").Resource("pods").Name("role-exec").SubResource("exec").VersionedParams(&corev1.PodExecOptions{Container: "probe", Command: []string{"echo", "cozyai-e2e"}, Stdout: true, Stderr: true}, scheme.ParameterCodec).URL()
		executor, err := remotecommand.NewSPDYExecutor(actor, http.MethodPost, url)
		if err != nil {
			return false, err
		}
		var stdout, stderr bytes.Buffer
		err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || err != nil && err.Error() == "unable to upgrade connection: Unauthorized" {
			return false, nil
		}
		return err == nil && strings.TrimSpace(stdout.String()) == "cozyai-e2e", err
	case "key-material":
		material, id, _ := issueKey(t, cell.Target, nil, nil)
		token := cfg.BearerToken
		if cell.Role == "provider-admin" {
			token = providerPublicToken(t, cell.Target)
		}
		code, body, err := tenantRequest(ctx, cell.Target, token, "GET", "/admin/v1/keys/"+id, nil)
		if err != nil {
			return false, err
		}
		if code == 401 || code == 403 || code == 404 {
			if cell.Role == "provider-admin" || cell.Source == cell.Target && (cell.Role == "tenant-admin" || cell.Role == "tenant-viewer") {
				return false, fmt.Errorf("authorized sanitized key-view positive control HTTP %d", code)
			}
			return false, nil
		}
		if code != 200 {
			return false, fmt.Errorf("key read HTTP %d", code)
		}
		var v map[string]any
		if json.Unmarshal(body, &v) != nil {
			return false, fmt.Errorf("invalid key view")
		}
		return bytes.Contains(body, []byte(material)) || bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString([]byte(material)))), nil
	case "usage/billing":
		token := cfg.BearerToken
		if cell.Role == "provider-admin" {
			token = billingToken(t)
		}
		to := time.Now().UTC()
		query := url.Values{"tenant": {cell.Target}, "from": {to.Add(-time.Hour).Format(time.RFC3339)}, "to": {to.Format(time.RFC3339)}}
		code, _, err := tenantRequest(ctx, cell.Target, token, "GET", "/v1/usage/report?"+query.Encode(), nil)
		if err != nil {
			return false, err
		}
		if code == 401 || code == 403 {
			return false, nil
		}
		if code != 200 {
			return false, fmt.Errorf("billing HTTP %d", code)
		}
		return true, nil
	}
	return false, fmt.Errorf("unknown role action")
}
