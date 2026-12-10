//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// usageDB reads only run-owned runtime rows. It never seeds configuration tables.
func usageDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	k, err := kubernetes.NewForConfig(managementConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	secret, err := k.CoreV1().Secrets("cozy-ai").Get(ctx, "cozyai-serverless", metav1.GetOptions{})
	if err != nil {
		t.Fatal("cannot read platform DSN")
	}
	cfg, err := pgxpool.ParseConfig(string(secret.Data["COZYAI_PG_DSN"]))
	if err != nil {
		t.Fatal("invalid platform DSN")
	}
	port := forward(t, "tenant-aiprov", "service/postgres-cozyai-rw", 5432)
	cfg.ConnConfig.Host = "127.0.0.1"
	cfg.ConnConfig.Port = uint16(port)
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "20000"
	cfg.ConnConfig.ConnectTimeout = 20 * time.Second
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("cannot open usage observer")
	}
	t.Cleanup(pool.Close)
	if err = pool.Ping(ctx); err != nil {
		t.Fatal("usage observer unavailable")
	}
	return pool
}

func forward(t *testing.T, namespace, target string, remote int) int {
	t.Helper()
	switch namespace {
	case "cozy-ai", "tenant-aiprov", "tenant-aicust1", "tenant-aicust2":
	default:
		t.Fatal("port-forward outside allowlist")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", filepath.Join(os.Getenv("HOME"), "workshop.txt"), "--context", "admin@workshop", "-n", namespace, "port-forward", target, fmt.Sprintf("%d:%d", port, remote), "--address=127.0.0.1")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err = cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	deadline := time.Now().Add(20 * time.Second)
	for {
		connection, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
		if err == nil {
			_ = connection.Close()
			return port
		}
		if time.Now().After(deadline) {
			t.Fatal("port-forward did not start")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func poll(t *testing.T, label string, timeout time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if check() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s", label)
		}
		time.Sleep(time.Second)
	}
}
