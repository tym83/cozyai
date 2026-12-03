//go:build e2e

package e2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
)

func podAccess(t *testing.T, r *result) { notebookFixture(t, r, "") }

func notebookFixture(t *testing.T, r *result, volume string) *crFixture {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	spec := map[string]any{"template": map[string]any{"id": "pytorch-jupyter", "version": "2.8.0"}, "gpu": map[string]any{"class": "h100-sim", "count": int64(1)}, "containerDisk": "5Gi", "sshPublicKeys": []any{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))}}
	if r.ID == "C2" {
		// C2 tests real notebook/SSH/terminal access on simulated GPUs, not CUDA.
		raw, err := os.ReadFile("fixtures/workers.lock.json")
		if err != nil {
			t.Fatal(err)
		}
		var images map[string]string
		if json.Unmarshal(raw, &images) != nil || !strings.Contains(images["notebook"], "@sha256:") {
			t.Fatal("notebook fixture image is not digest-pinned")
		}
		delete(spec, "template")
		spec["image"] = images["notebook"]
		spec["ports"] = []any{map[string]any{"port": int64(8888), "protocol": "http"}}
		r.Measured["notebookImage"] = images["notebook"]
	}
	if volume != "" {
		spec["networkVolume"] = map[string]any{"name": volume, "mountPath": "/workspace"}
	}
	f := createCR(t, "tenant-aicust1", "gpupods", "GPUPod", spec)
	obj := f.phase("Running")
	workloadTLS(t, f.tenant, "ai.aenix.io/gpupod="+f.name)
	endpoints, _, _ := unstructured.NestedSlice(obj.Object, "status", "endpoints")
	notebook := ""
	for _, e := range endpoints {
		p, _ := e.(map[string]any)
		if p["port"] == int64(8888) {
			notebook, _ = p["url"].(string)
		}
	}
	u, err := url.Parse(notebook)
	if err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".workshop.aenix.io") {
		t.Fatal("public HTTPS notebook endpoint missing")
	}
	info := f.exec("jupyter", "server", "list", "--json")
	var notebookToken string
	for _, line := range strings.Split(string(info), "\n") {
		var server struct{ Token string }
		if json.Unmarshal([]byte(line), &server) == nil && server.Token != "" {
			notebookToken = server.Token
		}
	}
	if notebookToken == "" {
		t.Fatal("Jupyter generated token unavailable")
	}
	u.Path = "/api/status"
	request, err := http.NewRequest("GET", u.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "token "+notebookToken)
	client := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal("notebook public transport failed")
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, 65536))
	_ = response.Body.Close()
	var status map[string]any
	if response.StatusCode != 200 || json.Unmarshal(body, &status) != nil || status["kernels"] == nil {
		t.Fatal("public endpoint did not return Jupyter server status")
	}
	r.Measured["notebookHTTP"] = response.StatusCode
	destination, _, _ := unstructured.NestedString(obj.Object, "status", "ssh")
	target, err := url.Parse(destination)
	if err != nil || target.Scheme != "ssh" || target.User == nil || (!strings.HasSuffix(target.Hostname(), ".workshop.aenix.io") && target.Hostname() != "157.180.61.253") {
		t.Fatal("SSH endpoint missing")
	}
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
	defer c()
	secret, err := k.CoreV1().Secrets("cozy-ai").Get(ctx, "cozyai-pod-access-ssh", metav1.GetOptions{})
	if err != nil {
		t.Fatal("SSH host trust secret unavailable")
	}
	hostSigner, err := ssh.ParsePrivateKey(secret.Data["key"])
	if err != nil {
		t.Fatal("SSH host trust invalid")
	}
	address := target.Host
	if target.Port() == "" {
		address = net.JoinHostPort(target.Hostname(), "2222")
	}
	sshConfig := &ssh.ClientConfig{User: target.User.Username(), Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(hostSigner.PublicKey()), Timeout: 20 * time.Second}
	connection, err := ssh.Dial("tcp", address, sshConfig)
	if err != nil {
		t.Fatal("SSH with configured key failed")
	}
	defer connection.Close()
	session, err := connection.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	output, err := session.Output("printf cozyai-ssh > /workspace/e2e-ssh; cat /workspace/e2e-ssh")
	_ = session.Close()
	if err != nil || string(output) != "cozyai-ssh" {
		t.Fatal("SSH main-container execution failed")
	}
	if string(f.exec("cat", "/workspace/e2e-ssh")) != "cozyai-ssh" {
		t.Fatal("SSH wrote outside main workload")
	}
	r.Measured["ssh"] = true
	_, wrong, _ := ed25519.GenerateKey(rand.Reader)
	wrongSigner, _ := ssh.NewSignerFromKey(wrong)
	sshConfig.Auth = []ssh.AuthMethod{ssh.PublicKeys(wrongSigner)}
	wrongConnection, err := ssh.Dial("tcp", address, sshConfig)
	if err == nil {
		_ = wrongConnection.Close()
		t.Fatal("wrong SSH key accepted")
	}
	if !strings.Contains(err.Error(), "unable to authenticate") {
		t.Fatal("wrong SSH key test failed before authentication")
	}
	r.Measured["wrongSSHKeyDenied"] = true
	identity := realIdentity(t, f.tenant, "tenant-admin")
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: f.name, Namespace: f.tenant}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cozyai:gpupod-terminal"}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "cozyai-e2e-tenant-admin", Namespace: f.tenant}}}
	if _, err = k.RbacV1().RoleBindings(f.tenant).Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		if err := k.RbacV1().RoleBindings(f.tenant).Delete(ctx, f.name, metav1.DeleteOptions{}); err != nil {
			t.Error("terminal binding cleanup failed")
		}
	})
	origin := "https://pods.workshop.aenix.io"
	dialer := websocket.Dialer{HandshakeTimeout: 20 * time.Second, Subprotocols: []string{"cozyai-terminal.v1", "bearer." + base64.RawURLEncoding.EncodeToString([]byte(identity.BearerToken))}}
	ws, _, err := dialer.Dial("wss://pods.workshop.aenix.io/v1/gpupods/"+f.tenant+"/"+f.name+"/terminal", http.Header{"Origin": []string{origin}})
	if err != nil {
		t.Fatal("authenticated browser terminal failed")
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(20 * time.Second))
	if err = ws.WriteJSON(map[string]string{"type": "input", "data": "printf cozyai-terminal > /workspace/e2e-terminal; cat /workspace/e2e-terminal\n"}); err != nil {
		t.Fatal(err)
	}
	var received strings.Builder
	for !strings.Contains(received.String(), "cozyai-terminal") {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			t.Fatal("terminal output missing")
		}
		received.Write(raw)
		if received.Len() > 65536 {
			t.Fatal("terminal output limit exceeded")
		}
	}
	poll(t, "terminal marker in main workload", 20*time.Second, func() bool {
		return strings.TrimSpace(string(f.exec("cat", "/workspace/e2e-terminal"))) == "cozyai-terminal"
	})
	r.Measured["browserTerminal"] = true
	r.Evidence = append(r.Evidence, fmt.Sprintf("GPUPod %s/%s", f.tenant, f.name))
	return f
}
func init() { drivers["C2"] = podAccess }
