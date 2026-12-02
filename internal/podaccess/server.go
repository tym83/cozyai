package podaccess

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type Server struct {
	Targets         Targets
	Identity        Identity
	Executor        Executor
	Forwarder       Forwarder
	Audit           Auditor
	PublicOrigin    string
	TCPDomain       string
	MaxDuration     time.Duration
	RecheckInterval time.Duration
	// Slots bounds concurrent sessions per replica. It holds no routing/auth state.
	Slots chan struct{}
}

func (s *Server) duration() time.Duration {
	if s.MaxDuration > 0 {
		return s.MaxDuration
	}
	return time.Hour
}
func (s *Server) acquire() bool {
	select {
	case s.Slots <- struct{}{}:
		return true
	default:
		return false
	}
}
func (s *Server) release() { <-s.Slots }
func (s *Server) event(id, protocol, user, source, action, outcome string, t Target) error {
	if s.Audit == nil {
		return errors.New("audit sink unavailable")
	}
	return s.Audit.Record(Event{Time: time.Now().UTC(), Session: id, Protocol: protocol, Identity: user, Source: source, Action: action, Outcome: outcome, Tenant: t.Tenant, GPUPod: t.Name, UID: t.UID})
}

// guard stops active connections when access is revoked, the pod is replaced or
// the tenant suspends it. It also bounds credentials' useful session lifetime.
func (s *Server) guard(ctx context.Context, cancel context.CancelFunc, check func(context.Context) error) {
	interval := s.RecheckInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	go func() {
		timer := time.NewTicker(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				probe, stop := context.WithTimeout(ctx, 5*time.Second)
				err := check(probe)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
}
func TCPRoute(host, domain string) (string, int, error) {
	suffix := "." + strings.ToLower(domain)
	if domain == "" || !strings.HasSuffix(strings.ToLower(host), suffix) {
		return "", 0, ErrDenied
	}
	name := strings.TrimSuffix(strings.ToLower(host), suffix)
	i := strings.LastIndexByte(name, '-')
	if i < 1 {
		return "", 0, ErrDenied
	}
	uid := name[:i]
	if _, err := uuid.Parse(uid); err != nil {
		return "", 0, ErrDenied
	}
	port, err := strconv.Atoi(name[i+1:])
	if err != nil || port < 1 || port > 65535 {
		return "", 0, ErrDenied
	}
	return uid, port, nil
}

// ServeTCP terminates TLS on one provider listener. SNI identifies the declared
// pod/port; the stream is then forwarded via that workload cluster's API.
func (s *Server) ServeTCP(ctx context.Context, l net.Listener, cfg *tls.Config) error {
	return s.serve(ctx, l, func(ctx context.Context, conn net.Conn) {
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		secure := tls.Server(conn, cfg)
		if err := secure.HandshakeContext(ctx); err != nil {
			return
		}
		conn.SetDeadline(time.Time{})
		uid, port, err := TCPRoute(secure.ConnectionState().ServerName, s.TCPDomain)
		if err != nil {
			return
		}
		target, err := s.Targets.TCP(ctx, uid, port)
		if err != nil {
			return
		}
		id := uuid.NewString()
		if s.event(id, "tcp", "public", conn.RemoteAddr().String(), "start", "allowed", target) != nil {
			return
		}
		outcome := "error"
		defer func() { _ = s.event(id, "tcp", "public", conn.RemoteAddr().String(), "end", outcome, target) }()
		session, cancel := context.WithTimeout(ctx, s.duration())
		defer cancel()
		s.guard(session, cancel, func(ctx context.Context) error {
			next, err := s.Targets.TCP(ctx, uid, port)
			if err != nil {
				return err
			}
			return sameTarget(target, next)
		})
		backend, err := s.Forwarder.Forward(session, target, port)
		if err != nil {
			return
		}
		defer backend.Close()
		stop := context.AfterFunc(session, func() { secure.Close(); backend.Close() })
		defer stop()
		done := make(chan struct{})
		go func() { _, _ = io.Copy(backend, secure); backend.Close(); close(done) }()
		_, _ = io.Copy(secure, backend)
		secure.Close()
		<-done
		outcome = "closed"
	})
}
func (s *Server) serve(ctx context.Context, l net.Listener, handle func(context.Context, net.Conn)) error {
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if !s.acquire() {
			conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.release()
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			handle(ctx, conn)
		}()
	}
}
