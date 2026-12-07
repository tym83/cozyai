package ingestion

import (
	"bytes"
	"context"
	"io"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/tym83/cozyai/internal/workbench/parser"
)

// executeSession never creates, updates or deletes a Pod/Job. The controller owns
// the pinned sandbox; worker authority is only private exec into this one Pod.
func (a parserAttempt) executeSession(ctx context.Context, data []byte) ([]byte, error) {
	var uid types.UID
	if err := poll(ctx, func() (bool, error) {
		pod, err := parser.CheckSession(ctx, a.cluster.Client, a.config, a.reservation.Namespace.UID)
		if err != nil {
			return false, ErrProcessing
		}
		if pod.Status.Phase != corev1.PodRunning {
			return false, nil
		}
		uid = pod.UID
		return true, nil
	}); err != nil {
		return nil, ErrProcessing
	}
	exec := func(ctx context.Context, command []string, in io.Reader, out io.Writer) error {
		pod, err := parser.CheckSession(ctx, a.cluster.Client, a.config, a.reservation.Namespace.UID)
		if err != nil || pod.UID != uid || pod.Status.Phase != corev1.PodRunning || a.runner.ValidateIsolation(ctx, a.config) != nil {
			return ErrProcessing
		}
		if err := a.executor.Exec(ctx, a.cluster.Config, ParserExec{Namespace: pod.Namespace, Pod: pod.Name, Command: command, Stdin: in, Stdout: out}); err != nil {
			return ErrProcessing
		}
		return nil
	}
	if exec(ctx, []string{parserPython, parserTransfer, "stage", "--format=" + a.config.Format, "--sha256=" + a.config.InputSHA256}, bytes.NewReader(data), io.Discard) != nil {
		return nil, ErrProcessing
	}
	parseCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	// worker.py also imposes a 120-second subprocess/process-group timeout.
	if exec(parseCtx, []string{parserPython, "/worker.py", "--attempt=" + a.config.Attempt, "--sha256=" + a.config.InputSHA256, "--format=" + a.config.Format}, nil, io.Discard) != nil {
		return nil, ErrProcessing
	}
	result := boundedBuffer{limit: parser.MaxResultBytes}
	if exec(ctx, []string{parserPython, parserTransfer, "read"}, nil, &result) != nil {
		return nil, ErrProcessing
	}
	return result.Bytes(), nil
}
