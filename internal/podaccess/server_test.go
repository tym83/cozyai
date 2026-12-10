package podaccess

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/security"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/websocket"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/tym83/cozyai/internal/workload"
)

type testTargets struct {
	key     ssh.PublicKey
	revoked atomic.Bool
}

func (t *testTargets) Get(_ context.Context, ns, name string) (Target, error) {
	if t.revoked.Load() || ns != "tenant-a" || name != "demo" {
		return Target{}, ErrDenied
	}
	return Target{Tenant: ns, Name: name, UID: "12345678-1234-1234-1234-123456789abc", Pod: "main", PodUID: "uid", Cluster: &workload.Cluster{Name: "test"}}, nil
}

func (t *testTargets) Key(ctx context.Context, ns, name string, key ssh.PublicKey) (Target, error) {
	if string(key.Marshal()) != string(t.key.Marshal()) {
		return Target{}, ErrDenied
	}
	return t.Get(ctx, ns, name)
}

func (t *testTargets) TCP(ctx context.Context, uid string, port int) (Target, error) {
	if uid != "12345678-1234-1234-1234-123456789abc" || port != 9000 {
		return Target{}, ErrDenied
	}
	return t.Get(ctx, "tenant-a", "demo")
}

type testIdentity struct{}

func (testIdentity) Authorize(_ context.Context, token, ns, name string) (string, error) {
	if token == "identity-token" && ns == "tenant-a" && name == "demo" {
		return "alice", nil
	}
	return "", ErrDenied
}

type testAudit struct {
	mu     sync.Mutex
	events []Event
	fail   bool
}

func (a *testAudit) Record(e Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return ErrDenied
	}
	a.events = append(a.events, e)
	return nil
}

type execFunc func(context.Context, Target, []string, bool, io.Reader, io.Writer, io.Writer, remotecommand.TerminalSizeQueue) error

func (f execFunc) Exec(c context.Context, t Target, cmd []string, tty bool, in io.Reader, out, err io.Writer, q remotecommand.TerminalSizeQueue) error {
	return f(c, t, cmd, tty, in, out, err, q)
}

type forwardEcho struct{}

func (forwardEcho) Forward(_ context.Context, _ Target, _ int) (io.ReadWriteCloser, error) {
	a, b := net.Pipe()
	go func() { defer b.Close(); _, _ = io.Copy(b, b) }()
	return a, nil
}

func testServer(t *testing.T) (*Server, ssh.Signer, *testTargets, *testAudit) {
	key := signer(t)
	targets := &testTargets{key: key.PublicKey()}
	audit := &testAudit{}
	return &Server{Targets: targets, Identity: testIdentity{}, Audit: audit, PublicOrigin: "https://pods.example", TCPDomain: "tcp.example", Slots: make(chan struct{}, 8), MaxDuration: 5 * time.Second, RecheckInterval: 10 * time.Millisecond, Forwarder: forwardEcho{}}, key, targets, audit
}

func listener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func TestSSHMainExecPTYAndKeyIsolation(t *testing.T) {
	s, key, _, audit := testServer(t)
	host := signer(t)
	l := listener(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Executor = execFunc(func(ctx context.Context, target Target, cmd []string, tty bool, in io.Reader, out, stderr io.Writer, q remotecommand.TerminalSizeQueue) error {
		if target.Pod != "main" || !tty || len(cmd) != 3 || cmd[2] != "echo main" {
			t.Errorf("wrong exec: %+v %v tty=%v", target, cmd, tty)
		}
		size := q.Next()
		if size == nil || size.Width != 100 || size.Height != 30 {
			t.Errorf("wrong PTY size: %+v", size)
		}
		_, err := io.WriteString(out, "main-container\n")
		return err
	})
	done := make(chan error, 1)
	go func() { done <- s.ServeSSH(ctx, l, host) }()
	// Offer an unrelated key first; session authorization and audit must use the authenticated key.
	config := &ssh.ClientConfig{User: "tenant-a/demo", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer(t), key)}, HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: time.Second}
	for _, user := range []string{"tenant-b/demo", "tenant-a/other"} {
		c := *config
		c.User = user
		if conn, err := ssh.Dial("tcp", l.Addr().String(), &c); err == nil {
			_ = conn.Close()
			t.Fatal("cross-tenant or unknown pod allowed")
		}
	}
	wrong := *config
	wrong.Auth = []ssh.AuthMethod{ssh.PublicKeys(signer(t))}
	if conn, err := ssh.Dial("tcp", l.Addr().String(), &wrong); err == nil {
		_ = conn.Close()
		t.Fatal("wrong key accepted")
	}
	conn, err := ssh.Dial("tcp", l.Addr().String(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	session, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.RequestPty("xterm", 30, 100, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	output, err := session.CombinedOutput("echo main")
	if err != nil || string(output) != "main-container\n" {
		t.Fatalf("%q %v", output, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	found := false
	for _, e := range audit.events {
		if e.Action == "end" && e.Protocol == "ssh" && e.Outcome == "success" && e.Identity == ssh.FingerprintSHA256(key.PublicKey()) {
			found = true
		}
	}
	if !found {
		t.Fatal(audit.events)
	}
}

func webConfig(t *testing.T, base, tenant, token, origin string) *websocket.Config {
	t.Helper()
	cfg, err := websocket.NewConfig("ws"+strings.TrimPrefix(base, "http")+"/v1/gpupods/"+tenant+"/demo/terminal", origin)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Protocol = []string{"cozyai-terminal.v1", "bearer." + base64.RawURLEncoding.EncodeToString([]byte(token))}
	return cfg
}

func TestWebTerminalAndRevocation(t *testing.T) {
	s, _, targets, audit := testServer(t)
	s.Executor = execFunc(func(ctx context.Context, target Target, cmd []string, tty bool, in io.Reader, out, stderr io.Writer, q remotecommand.TerminalSizeQueue) error {
		if !tty || target.Pod != "main" {
			t.Error("not main TTY")
		}
		_, err := io.Copy(out, in)
		return err
	})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	if fips140.Enabled() {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/v1/gpupods/tenant-a/demo/terminal", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusServiceUnavailable {
			t.Fatal("FIPS accepted WebSocket path", response.StatusCode)
		}
		return
	}

	for _, tc := range []struct{ tenant, token, origin string }{{"tenant-b", "identity-token", s.PublicOrigin}, {"tenant-a", "wrong", s.PublicOrigin}, {"tenant-a", "identity-token", "https://attacker.example"}} {
		conn, err := websocket.DialConfig(webConfig(t, server.URL, tc.tenant, tc.token, tc.origin))
		if err == nil {
			_ = conn.Close()
			t.Fatal("unauthorized websocket accepted", tc)
		}
	}
	ws, err := websocket.DialConfig(webConfig(t, server.URL, "tenant-a", "identity-token", s.PublicOrigin))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetDeadline(time.Now().Add(3 * time.Second))
	if len(ws.Config().Protocol) != 1 || ws.Config().Protocol[0] != "cozyai-terminal.v1" {
		t.Fatal("credential echoed in handshake")
	}
	if err := websocket.JSON.Send(ws, map[string]any{"type": "input", "data": "hello terminal"}); err != nil {
		t.Fatal(err)
	}
	var msg []byte
	if err := websocket.Message.Receive(ws, &msg); err != nil || string(msg) != "hello terminal" {
		t.Fatal(string(msg), err)
	}
	targets.revoked.Store(true)
	if err := websocket.Message.Receive(ws, &msg); err == nil {
		t.Fatal("session survived revocation")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		audit.mu.Lock()
		ended := false
		for _, e := range audit.events {
			if e.Action == "end" && e.Protocol == "web" {
				ended = true
			}
		}
		audit.mu.Unlock()
		if ended {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("missing audit end")
}

func TestAuditFailureDeniesExec(t *testing.T) {
	s, _, _, audit := testServer(t)
	audit.fail = true
	s.Executor = execFunc(func(context.Context, Target, []string, bool, io.Reader, io.Writer, io.Writer, remotecommand.TerminalSizeQueue) error {
		t.Fatal("exec without audit")
		return nil
	})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	if c, err := websocket.DialConfig(webConfig(t, server.URL, "tenant-a", "identity-token", s.PublicOrigin)); err == nil {
		c.Close()
		t.Fatal("audit failure ignored")
	}
	resp, err := http.Get(server.URL + "/terminal/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatal(resp.StatusCode)
	}
}

func tlsPair(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"*.tcp.example"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	server, client := security.TLSConfig(), security.TLSConfig()
	server.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}
	client.RootCAs = roots
	return server, client
}

func TestSharedTCPSNI(t *testing.T) {
	s, _, _, _ := testServer(t)
	serverTLS, clientTLS := tlsPair(t)
	l := listener(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.ServeTCP(ctx, l, serverTLS) }()
	for _, tc := range []struct {
		port string
		ok   bool
	}{{"9000", true}, {"22", false}} {
		clientTLS := clientTLS.Clone()
		clientTLS.ServerName = "12345678-1234-1234-1234-123456789abc-" + tc.port + ".tcp.example"
		c, err := tls.Dial("tcp", l.Addr().String(), clientTLS)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(time.Second))
		_, _ = c.Write([]byte("echo"))
		buf := make([]byte, 4)
		_, err = io.ReadFull(c, buf)
		c.Close()
		if tc.ok && (err != nil || string(buf) != "echo") {
			t.Fatal(string(buf), err)
		}
		if !tc.ok && err == nil {
			t.Fatal("undeclared port allowed")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSSHRevocationClosesActiveExec(t *testing.T) {
	s, key, targets, _ := testServer(t)
	host := signer(t)
	l := listener(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	s.Executor = execFunc(func(ctx context.Context, _ Target, _ []string, _ bool, _ io.Reader, _ io.Writer, _ io.Writer, _ remotecommand.TerminalSizeQueue) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	go func() { _ = s.ServeSSH(ctx, l, host) }()
	conn, err := ssh.Dial("tcp", l.Addr().String(), &ssh.ClientConfig{User: "tenant-a/demo", Auth: []ssh.AuthMethod{ssh.PublicKeys(key)}, HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	session, err := conn.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	done := make(chan error, 1)
	go func() { done <- session.Run("sleep 60") }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("exec did not start")
	}
	targets.revoked.Store(true)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSH session survived revoked key/target")
	}
}

func TestTTYInputKeepsOutputOpenUntilSessionEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input := ttyInput{ctx: ctx, Reader: strings.NewReader("")}
	done := make(chan error, 1)
	go func() { _, err := input.Read(make([]byte, 1)); done <- err }()
	select {
	case <-done:
		t.Fatal("PTY received EOF before command finished")
	case <-time.After(10 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err != io.EOF {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("stdin did not unblock on disconnect")
	}
}

func TestSSHStandardBuildKeepsModernDefaults(t *testing.T) {
	t.Cleanup(security.OverrideFIPSMode(false))
	s, key, _, _ := testServer(t)
	host := signer(t)
	l := listener(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = s.ServeSSH(ctx, l, host) }()
	for _, config := range []ssh.Config{
		{KeyExchanges: []string{"curve25519-sha256"}},
		{Ciphers: []string{"chacha20-poly1305@openssh.com"}},
	} {
		client := &ssh.ClientConfig{Config: config, User: "tenant-a/demo", Auth: []ssh.AuthMethod{ssh.PublicKeys(key)}, HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: time.Second}
		conn, err := ssh.Dial("tcp", l.Addr().String(), client)
		if err != nil {
			t.Fatalf("standard build rejected %v: %v", config, err)
		}
		_ = conn.Close()
	}
}

func TestSSHRejectsUnapprovedNegotiation(t *testing.T) {
	t.Cleanup(security.OverrideFIPSMode(true))
	s, key, _, _ := testServer(t)
	host := signer(t)
	l := listener(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = s.ServeSSH(ctx, l, host) }()
	for _, config := range []ssh.Config{
		{KeyExchanges: []string{"curve25519-sha256"}},
		{Ciphers: []string{"chacha20-poly1305@openssh.com"}},
		{MACs: []string{"hmac-sha1"}},
	} {
		client := &ssh.ClientConfig{Config: config, User: "tenant-a/demo", Auth: []ssh.AuthMethod{ssh.PublicKeys(key)}, HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Timeout: time.Second}
		if conn, err := ssh.Dial("tcp", l.Addr().String(), client); err == nil {
			_ = conn.Close()
			t.Fatal("unapproved algorithm negotiated", config)
		}
	}
}
