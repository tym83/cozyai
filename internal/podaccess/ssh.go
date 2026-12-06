package podaccess

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/security"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"k8s.io/client-go/tools/remotecommand"
)

func SSHRoute(user string) (string, string, error) {
	parts := strings.Split(user, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", ErrDenied
	}
	return parts[0], parts[1], nil
}

// ServeSSH authorizes the GPUPod's key and executes in container "workload".
// There is no shell or customer process inside the management gateway.
func (s *Server) ServeSSH(ctx context.Context, l net.Listener, host ssh.Signer) error {
	var err error
	host, err = security.SSHHostSigner(host)
	if err != nil {
		return fmt.Errorf("apply security policy: %w", err)
	}
	return s.serve(ctx, l, func(ctx context.Context, raw net.Conn) {
		handshake, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		cfg := &ssh.ServerConfig{Config: security.SSHConfig(), PublicKeyAuthAlgorithms: security.SSHSignatureAlgorithms(), MaxAuthTries: 3, PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if err := security.ValidateSSHPublicKey(key); err != nil {
				return nil, ErrDenied
			}
			tenant, name, err := SSHRoute(meta.User())
			if err != nil {
				return nil, ErrDenied
			}
			target, err := s.Targets.Key(handshake, tenant, name, key)
			if err != nil {
				_ = s.event(uuid.NewString(), "ssh", ssh.FingerprintSHA256(key), meta.RemoteAddr().String(), "auth", "denied", Target{Tenant: tenant, Name: name})
				return nil, ErrDenied
			}
			return &ssh.Permissions{Extensions: map[string]string{"tenant": tenant, "name": name, "uid": target.UID, "public-key": string(key.Marshal())}}, nil
		}}
		cfg.AddHostKey(host)
		raw.SetDeadline(time.Now().Add(10 * time.Second))
		conn, channels, requests, err := ssh.NewServerConn(raw, cfg)
		if err != nil {
			return
		}
		defer conn.Close()
		authorized, err := ssh.ParsePublicKey([]byte(conn.Permissions.Extensions["public-key"]))
		if err != nil {
			return
		}
		raw.SetDeadline(time.Time{})
		stop()
		session, cancel := context.WithTimeout(ctx, s.duration())
		defer cancel()
		closeConn := context.AfterFunc(session, func() { conn.Close() })
		defer closeConn()
		go ssh.DiscardRequests(requests)
		// One channel per authenticated transport bounds resources and makes session
		// accounting unambiguous. Clients may open additional SSH connections.
		used := false
		for incoming := range channels {
			if incoming.ChannelType() != "session" || used {
				_ = incoming.Reject(ssh.Prohibited, "only one exec session is permitted")
				continue
			}
			used = true
			ch, reqs, err := incoming.Accept()
			if err != nil {
				return
			}
			go s.sshSession(session, cancel, ch, reqs, conn, authorized)
		}
	})
}

func (s *Server) sshSession(ctx context.Context, cancel context.CancelFunc, ch ssh.Channel, requests <-chan *ssh.Request, conn *ssh.ServerConn, key ssh.PublicKey) {
	defer cancel()
	defer ch.Close()
	sizes := &Sizes{C: make(chan remotecommand.TerminalSize, 1), Done: ctx.Done()}
	tty := false
	started := false
	done := make(chan uint32, 1)
	for {
		select {
		case <-ctx.Done():
			return
		case status := <-done:
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			return
		case req, ok := <-requests:
			if !ok {
				return
			}
			accepted := false
			switch req.Type {
			case "pty-req":
				var p struct {
					Term                                   string
					Width, Height, PixelWidth, PixelHeight uint32
					Modes                                  string
				}
				if !started && ssh.Unmarshal(req.Payload, &p) == nil {
					tty = true
					sizes.Put(p.Width, p.Height)
					accepted = true
				}
			case "window-change":
				var size struct{ Width, Height, PixelWidth, PixelHeight uint32 }
				if tty && ssh.Unmarshal(req.Payload, &size) == nil {
					sizes.Put(size.Width, size.Height)
					accepted = true
				}
			case "shell", "exec":
				if !started {
					command := []string{"/bin/sh", "-lc", "export TERM=xterm-256color; exec /bin/sh -l"}
					if req.Type == "exec" {
						var p struct{ Command string }
						if ssh.Unmarshal(req.Payload, &p) != nil {
							break
						}
						command = []string{"/bin/sh", "-lc", p.Command}
					} else if len(req.Payload) != 0 {
						break
					}
					tenant, name := conn.Permissions.Extensions["tenant"], conn.Permissions.Extensions["name"]
					target, err := s.Targets.Key(ctx, tenant, name, key)
					if err != nil || target.UID != conn.Permissions.Extensions["uid"] {
						break
					}
					id := uuid.NewString()
					identity := ssh.FingerprintSHA256(key)
					if s.event(id, "ssh", identity, conn.RemoteAddr().String(), "start", "allowed", target) != nil {
						break
					}
					s.guard(ctx, cancel, func(ctx context.Context) error {
						next, err := s.Targets.Key(ctx, tenant, name, key)
						if err != nil {
							return err
						}
						return sameTarget(target, next)
					})
					started = true
					accepted = true
					go func() {
						err := s.Executor.Exec(ctx, target, command, tty, ch, ch, ch.Stderr(), sizes)
						status := uint32(0)
						outcome := "success"
						if err != nil {
							status = 1
							outcome = "error"
							if e, ok := err.(interface{ ExitStatus() int }); ok {
								status = uint32(e.ExitStatus())
							}
						}
						_ = s.event(id, "ssh", identity, conn.RemoteAddr().String(), "end", outcome, target)
						done <- status
					}()
				}
			}
			if req.WantReply {
				_ = req.Reply(accepted, nil)
			}
		}
	}
}
