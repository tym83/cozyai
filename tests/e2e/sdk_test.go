//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

func cp(tenant string, input []byte, args ...string) ([]byte, error) {
	if tenant != "aicust1" && tenant != "aicust2" {
		return nil, fmt.Errorf("ComputePlane outside allowlist")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join("..", "..", "stand", "cp-kubectl.sh"), append([]string{tenant}, args...)...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Env = append(os.Environ(), "MGMT_KUBECONFIG="+filepath.Join(os.Getenv("HOME"), "workshop.txt"), "MGMT_CONTEXT=admin@workshop")
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ComputePlane operation failed (output redacted)")
	}
	return b, nil
}
