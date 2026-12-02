package podaccess

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	api "github.com/tym83/cozyai/api/v1alpha1"
	"github.com/tym83/cozyai/internal/workload"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/websocket"
	authentication "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Real container exec/port-forward and TokenReview/SAR run only on the CI kind
// cluster, never on the developer Mac or workshop cluster.
func TestKubernetesAccessE2E(t *testing.T) {
	if os.Getenv("COZYAI_POD_ACCESS_E2E") != "1" {
		t.Skip("CI kind integration only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ns := "gpupod-e2e-" + uuid.NewString()[:8]
	if err := cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cl.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	})
	userKey := signer(t)
	host := signer(t)
	p := &api.GPUPod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "demo"}, Spec: api.GPUPodSpec{Image: "busybox:1.37", CPU: &api.CPURequest{}, SSHPublicKeys: []string{string(ssh.MarshalAuthorizedKey(userKey.PublicKey()))}, Ports: []api.PodPort{{Port: 9000, Protocol: "tcp"}}}}
	if err := cl.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gpupod-" + string(p.UID), Labels: map[string]string{api.LabelManaged: "true", api.LabelTenant: ns, "ai.aenix.io/gpupod-uid": string(p.UID)}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "workload", Image: "busybox:1.37", Command: []string{"/bin/sh", "-c", "echo tcp-main >/tmp/index.html; exec httpd -f -p 9000 -h /tmp"}}}}}
	if err := cl.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	for {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			t.Fatal(err)
		}
		if pod.Status.Phase == corev1.PodRunning {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("pod did not run", ctx.Err())
		case <-time.After(time.Second):
		}
	}
	p.Status = api.GPUPodStatus{Phase: api.GPUPodRunning, PodName: pod.Name, Workload: api.WorkloadRef{Cluster: ns + "/fake", Namespace: ns}, Endpoints: []api.PortEndpoint{{Port: 9000, URL: "tls://" + string(p.UID) + "-9000.tcp.example:443"}}}
	if err := cl.Status().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "user"}}); err != nil {
		t.Fatal(err)
	}
	role := &rbac.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "terminal"}, Rules: []rbac.PolicyRule{{APIGroups: []string{"ai.aenix.io"}, Resources: []string{"gpupods/exec"}, ResourceNames: []string{"demo"}, Verbs: []string{"create"}}}}
	if err := cl.Create(ctx, role); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(ctx, &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "terminal"}, Subjects: []rbac.Subject{{Kind: "ServiceAccount", Namespace: ns, Name: "user"}}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: role.Name}}); err != nil {
		t.Fatal(err)
	}
	token, err := kube.CoreV1().ServiceAccounts(ns).CreateToken(ctx, "user", &authentication.TokenRequest{}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	identity := &KubernetesIdentity{Client: kube}
	for {
		if _, err := identity.Authorize(ctx, token.Status.Token, ns, "demo"); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("RBAC unavailable")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if _, err := identity.Authorize(ctx, token.Status.Token, "other-tenant", "demo"); err == nil {
		t.Fatal("cross tenant authorization")
	}
	resolver := workload.NewFake()
	cluster := resolver.Add(ns, workload.KindComputePlane, cl)
	cluster.Config = cfg
	audit := &testAudit{}
	gateway := &Server{Targets: &KubernetesTargets{Management: cl, Resolver: resolver}, Identity: identity, Executor: KubernetesStreams{}, Forwarder: KubernetesStreams{}, Audit: audit, PublicOrigin: "https://pods.example", TCPDomain: "tcp.example", Slots: make(chan struct{}, 8), RecheckInterval: 100 * time.Millisecond}
	l := listener(t)
	go func() { _ = gateway.ServeSSH(ctx, l, host) }()
	conn, err := ssh.Dial("tcp", l.Addr().String(), &ssh.ClientConfig{User: ns + "/demo", Auth: []ssh.AuthMethod{ssh.PublicKeys(userKey)}, HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	session, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.RequestPty("xterm", 30, 100, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	output, err := session.CombinedOutput("printf ssh-main >/tmp/ssh-marker; cat /tmp/ssh-marker")
	session.Close()
	conn.Close()
	if err != nil || !strings.Contains(string(output), "ssh-main") {
		t.Fatalf("SSH: %q %v", output, err)
	}
	// The marker must exist in the actual main container filesystem.
	target, err := gateway.Targets.Get(ctx, ns, "demo")
	if err != nil {
		t.Fatal(err)
	}
	readFile := func(path string) string {
		t.Helper()
		var b, stderr bytes.Buffer
		err := gateway.Executor.Exec(ctx, target, []string{"cat", path}, false, nil, &b, &stderr, nil)
		if err != nil {
			t.Fatal(err, b.String(), stderr.String())
		}
		return b.String()
	}
	if got := readFile("/tmp/ssh-marker"); got != "ssh-main" {
		t.Fatalf("main-container SSH marker: %q", got)
	}
	web := httptest.NewServer(gateway.Handler())
	defer web.Close()
	ws, err := websocket.DialConfig(webConfig(t, web.URL, ns, token.Status.Token, gateway.PublicOrigin))
	if err != nil {
		t.Fatal(err)
	}
	ws.SetDeadline(time.Now().Add(15 * time.Second))
	_ = websocket.JSON.Send(ws, map[string]any{"type": "resize", "Width": 120, "Height": 40})
	_ = websocket.JSON.Send(ws, map[string]any{"type": "input", "data": "printf web-main >/tmp/web-marker; exit\n"})
	for {
		var data []byte
		if websocket.Message.Receive(ws, &data) != nil {
			break
		}
	}
	ws.Close()
	if got := readFile("/tmp/web-marker"); got != "web-main" {
		t.Fatalf("main-container web marker: %q", got)
	}
	tlsServer, tlsClient := tlsPair(t)
	tcp := listener(t)
	go func() { _ = gateway.ServeTCP(ctx, tcp, tlsServer) }()
	tlsClient.ServerName = string(p.UID) + "-9000.tcp.example"
	stream, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", tcp.Addr().String(), tlsClient)
	if err != nil {
		t.Fatal(err)
	}
	stream.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(stream, "GET / HTTP/1.0\r\nHost: local\r\n\r\n")
	body, err := io.ReadAll(stream)
	stream.Close()
	if err != nil || !strings.Contains(string(body), "tcp-main") {
		t.Fatalf("TCP: %q %v", body, err)
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	seen := map[string]bool{}
	for _, e := range audit.events {
		if e.Action == "start" {
			seen[e.Protocol] = true
		}
	}
	for _, protocol := range []string{"ssh", "web", "tcp"} {
		if !seen[protocol] {
			t.Fatal("missing audit", protocol)
		}
	}
}
