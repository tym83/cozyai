package podaccess

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
)

type KubernetesStreams struct{}

func (KubernetesStreams) Exec(ctx context.Context, t Target, command []string, tty bool, in io.Reader, out, stderr io.Writer, sizes remotecommand.TerminalSizeQueue) error {
	c, err := kubernetes.NewForConfig(t.Cluster.Config)
	if err != nil {
		return err
	}
	req := c.CoreV1().RESTClient().Post().Resource("pods").Namespace(t.Namespace).Name(t.Pod).SubResource("exec").VersionedParams(&corev1.PodExecOptions{Container: "workload", Command: command, Stdin: in != nil, Stdout: true, Stderr: !tty, TTY: tty}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(t.Cluster.Config, http.MethodPost, req.URL())
	if err != nil {
		return err
	}
	if tty && in != nil {
		// Closing a PTY's stdin can close its output before a short command is
		// drained (e.g. SSH exec with a requested PTY and no input). Ctrl-D is
		// still delivered as terminal data; disconnect cancels the session.
		in = ttyInput{ctx: ctx, Reader: in}
	}
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: in, Stdout: out, Stderr: stderr, Tty: tty, TerminalSizeQueue: sizes})
}

type forwarded struct {
	httpstream.Stream
	conn httpstream.Connection
	once sync.Once
	stop func() bool
}

func (f *forwarded) Close() error {
	var err error
	f.once.Do(func() {
		if f.stop != nil {
			f.stop()
		}
		err = f.conn.Close()
	})
	return err
}
func (KubernetesStreams) Forward(ctx context.Context, t Target, port int) (io.ReadWriteCloser, error) {
	c, err := kubernetes.NewForConfig(t.Cluster.Config)
	if err != nil {
		return nil, err
	}
	req := c.CoreV1().RESTClient().Post().Resource("pods").Namespace(t.Namespace).Name(t.Pod).SubResource("portforward")
	rt, up, err := spdy.RoundTripperFor(t.Cluster.Config)
	if err != nil {
		return nil, err
	}
	// Dial's API has no context parameter; bind cancellation to the HTTP request.
	dial := spdy.NewDialer(up, &http.Client{Transport: contextTransport{ctx, rt}}, http.MethodPost, req.URL())
	conn, _, err := dial.Dial(portforward.PortForwardProtocolV1Name)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	headers.Set(corev1.StreamType, corev1.StreamTypeError)
	headers.Set(corev1.PortHeader, strconv.Itoa(port))
	headers.Set(corev1.PortForwardRequestIDHeader, "0")
	errors, err := conn.CreateStream(headers)
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = errors.Close()
	headers.Set(corev1.StreamType, corev1.StreamTypeData)
	data, err := conn.CreateStream(headers)
	if err != nil {
		conn.Close()
		return nil, err
	}
	f := &forwarded{Stream: data, conn: conn}
	f.stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	go func() {
		b, e := io.ReadAll(io.LimitReader(errors, 4096))
		if e != nil || len(b) > 0 {
			_ = f.Close()
		}
	}()
	return f, nil
}

type contextTransport struct {
	ctx context.Context
	rt  http.RoundTripper
}

func (t contextTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.rt.RoundTrip(r.WithContext(t.ctx))
}

func sameTarget(a, b Target) error {
	if a.UID != b.UID || a.PodUID != b.PodUID || a.Cluster.Name != b.Cluster.Name {
		return fmt.Errorf("target lifetime changed: %w", ErrDenied)
	}
	return nil
}

type ttyInput struct {
	ctx context.Context
	io.Reader
}

func (r ttyInput) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		if n > 0 {
			return n, nil
		}
		<-r.ctx.Done()
		return 0, io.EOF
	}
	return n, err
}
