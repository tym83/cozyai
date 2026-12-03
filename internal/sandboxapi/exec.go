package sandboxapi

import (
	"context"
	"io"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

type Executor interface {
	Exec(context.Context, *rest.Config, string, string, []string, io.Reader, io.Writer, io.Writer) error
}
type KubernetesExecutor struct{}

func (KubernetesExecutor) Exec(ctx context.Context, cfg *rest.Config, ns, pod string, command []string, in io.Reader, out, stderr io.Writer) error {
	cl, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	req := cl.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).SubResource("exec").VersionedParams(&corev1.PodExecOptions{Container: "sandbox", Command: command, Stdin: in != nil, Stdout: true, Stderr: true, TTY: false}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(cfg, "POST", req.URL())
	if err != nil {
		return err
	}
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: in, Stdout: out, Stderr: stderr})
}
