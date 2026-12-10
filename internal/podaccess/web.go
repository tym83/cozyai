package podaccess

import (
	"context"
	"crypto/fips140"
	"embed"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/websocket"
	"k8s.io/client-go/tools/remotecommand"
)

//go:embed web/*
var assets embed.FS

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /terminal/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		path := strings.TrimPrefix(r.URL.Path, "/terminal/")
		if path == "" {
			path = "index.html"
		}
		switch path {
		case "index.html", "terminal.js", "xterm.js", "xterm.css":
		default:
			http.NotFound(w, r)
			return
		}
		switch {
		case strings.HasSuffix(path, ".js"):
			w.Header().Set("Content-Type", "text/javascript")
		case strings.HasSuffix(path, ".css"):
			w.Header().Set("Content-Type", "text/css")
		default:
			w.Header().Set("Content-Type", "text/html")
		}
		data, err := assets.ReadFile("web/" + path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	mux.HandleFunc("GET /v1/gpupods/{tenant}/{name}/terminal", s.terminal)
	return mux
}

func browserToken(r *http.Request) string {
	// The credential is in a request header, never a URL, cookie, or echoed
	// subprotocol. Native browser WebSocket cannot set Authorization headers.
	for _, p := range strings.Split(r.Header.Get("Sec-WebSocket-Protocol"), ",") {
		p = strings.TrimSpace(p)
		if strings.HasPrefix(p, "bearer.") {
			b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(p, "bearer."))
			if err == nil && len(b) <= 16384 {
				return string(b)
			}
		}
	}
	return ""
}

func (s *Server) terminal(w http.ResponseWriter, r *http.Request) {
	// RFC 6455 mandates a SHA-1 handshake. Do not execute it in the approved profile.
	if fips140.Enabled() {
		http.Error(w, "browser WebSocket terminals are unavailable in FIPS mode; use SSH or TLS TCP access", http.StatusServiceUnavailable)
		return
	}

	tenant, name := r.PathValue("tenant"), r.PathValue("name")
	if r.Header.Get("Origin") != s.PublicOrigin || s.PublicOrigin == "" {
		http.Error(w, "origin denied", http.StatusForbidden)
		return
	}
	token := browserToken(r)
	user, err := s.Identity.Authorize(r.Context(), token, tenant, name)
	if err != nil {
		_ = s.event(uuid.NewString(), "web", "unauthenticated", r.RemoteAddr, "auth", "denied", Target{Tenant: tenant, Name: name})
		http.Error(w, "access denied", http.StatusForbidden)
		return
	}
	target, err := s.Targets.Get(r.Context(), tenant, name)
	if err != nil {
		http.Error(w, "pod unavailable", http.StatusConflict)
		return
	}
	if !s.acquire() {
		http.Error(w, "too many sessions", http.StatusTooManyRequests)
		return
	}
	defer s.release()
	id := uuid.NewString()
	if s.event(id, "web", user, r.RemoteAddr, "start", "allowed", target) != nil {
		http.Error(w, "audit unavailable", http.StatusServiceUnavailable)
		return
	}
	outcome := "upgrade-failed"
	defer func() { _ = s.event(id, "web", user, r.RemoteAddr, "end", outcome, target) }()
	websocket.Server{Handshake: func(cfg *websocket.Config, _ *http.Request) error {
		cfg.Protocol = []string{"cozyai-terminal.v1"}
		return nil
	}, Handler: func(ws *websocket.Conn) {
		ctx, cancel := context.WithTimeout(r.Context(), s.duration())
		defer cancel()
		defer ws.Close()
		ws.MaxPayloadBytes = 65536
		stop := context.AfterFunc(ctx, func() { ws.Close() })
		defer stop()
		s.guard(ctx, cancel, func(ctx context.Context) error {
			identity, err := s.Identity.Authorize(ctx, token, tenant, name)
			if err != nil || identity != user {
				return ErrDenied
			}
			next, err := s.Targets.Get(ctx, tenant, name)
			if err != nil {
				return err
			}
			return sameTarget(target, next)
		})
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		sizes := &Sizes{C: make(chan remotecommand.TerminalSize, 1), Done: ctx.Done()}
		sizes.Put(100, 30)
		go func() {
			defer writer.Close()
			defer cancel()
			for {
				var msg struct {
					Type          string `json:"type"`
					Data          string `json:"data"`
					Width, Height uint32
				}
				if err := websocket.JSON.Receive(ws, &msg); err != nil {
					return
				}
				switch msg.Type {
				case "input":
					if _, err := io.WriteString(writer, msg.Data); err != nil {
						return
					}
				case "resize":
					sizes.Put(msg.Width, msg.Height)
				default:
					return
				}
			}
		}()
		out := &socketOutput{ws: ws}
		// Keep idle terminals alive through ingress proxies without injecting text.
		go func() {
			ticker := time.NewTicker(20 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, err := out.Write(nil); err != nil {
						cancel()
						return
					}
				}
			}
		}()
		err := s.Executor.Exec(ctx, target, []string{"/bin/sh", "-lc", "export TERM=xterm-256color; exec /bin/sh -l"}, true, reader, out, out, sizes)
		outcome = "success"
		if err != nil {
			outcome = "error"
		}
	}}.ServeHTTP(w, r)
}

type socketOutput struct {
	ws *websocket.Conn
	mu sync.Mutex
}

func (w *socketOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	err := websocket.Message.Send(w.ws, p)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}
