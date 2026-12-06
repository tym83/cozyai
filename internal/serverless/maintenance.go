package serverless

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

func validWebhook(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

// NewWebhookClient prevents webhooks from reaching internal services, including
// through redirects or DNS rebinding. HTTPS remains end-to-end verified.
func NewWebhookClient() *http.Client {
	allowedHosts := map[string]bool{}
	for host := range strings.SplitSeq(os.Getenv("COZYAI_WEBHOOK_ALLOWED_HOSTS"), ",") {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			allowedHosts[host] = true
		}
	}
	addressAllowed := func(host string, ip netip.Addr) bool {
		ip = ip.Unmap()
		return publicIP(ip) || (allowedHosts[strings.ToLower(host)] && ip.IsPrivate())
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, e := net.SplitHostPort(address)
		if e != nil {
			return nil, e
		}
		ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if e != nil {
			return nil, e
		}
		for _, ip := range ips {
			ip = ip.Unmap()
			if !addressAllowed(host, ip) {
				return nil, errors.New("webhook target is not public")
			}
		}
		var last error
		for _, ip := range ips {
			c, e := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if e == nil {
				return c, nil
			}
			last = e
		}
		if last == nil {
			last = errors.New("webhook target has no addresses")
		}
		return nil, last
	}
	var transport http.RoundTripper = tr
	// A configured corporate proxy is the trusted egress enforcement point.
	// Validate the requested destination before CONNECT and never silently fall
	// back to a direct connection when the proxy is unavailable.
	proxyAddress := os.Getenv("HTTPS_PROXY")
	if proxyAddress == "" {
		proxyAddress = os.Getenv("https_proxy")
	}
	if proxyAddress != "" {
		transport = webhookProxyTransport(tr, proxyAddress, addressAllowed)
	}
	return &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func publicIP(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, cidr := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "64:ff9b::/96"} {
		if netip.MustParsePrefix(cidr).Contains(ip) {
			return false
		}
	}
	return true
}

// Maintain runs bounded, database-claimed maintenance passes on every replica.
// There is no leader-local queue to lose on restart.
func (s *Server) Maintain(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if _, err := s.Jobs.ExpireLeases(ctx); err != nil {
				slog.Error("expire leases", "error", err)
			}
			if _, refs, err := s.Jobs.DeleteExpired(ctx, 100, 10*time.Minute); err != nil {
				slog.Error("expire results", "error", err)
			} else {
				s.cleanup(ctx, refs)
			}
			if err := s.DeliverWebhooks(ctx); err != nil {
				slog.Error("deliver webhooks", "error", err)
			}
		}
	}
}

func (s *Server) DeliverWebhooks(ctx context.Context) error {
	if len(s.WebhookSecret) < 32 {
		return nil
	}
	deliveries, err := s.Jobs.ClaimWebhooks(ctx, 1, 2*time.Minute)
	if err != nil {
		return err
	}
	client := s.WebhookClient
	if client == nil {
		client = NewWebhookClient()
	}
	for _, d := range deliveries {
		delivered := false
		v, e := s.response(ctx, d.Job)
		if e == nil {
			body, e := json.Marshal(v)
			if e == nil {
				r, e := http.NewRequestWithContext(ctx, http.MethodPost, d.Job.WebhookURL, bytes.NewReader(body))
				if e == nil {
					stamp := strconv.FormatInt(time.Now().Unix(), 10)
					// Derive a tenant-specific key; knowledge of one tenant's signing key
					// cannot forge deliveries to another tenant.
					secret := Digest(s.WebhookSecret, d.Job.Tenant)
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("X-CozyAI-Timestamp", stamp)
					r.Header.Set("X-CozyAI-Signature", "sha256="+hex.EncodeToString(Digest(secret, stamp+"."+string(body))))
					r.Header.Set("X-CozyAI-Delivery", d.Job.ID)
					res, e := client.Do(r)
					if e == nil {
						delivered = res.StatusCode >= 200 && res.StatusCode < 300
						_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
						_ = res.Body.Close()
					}
				}
			}
		}
		delay := time.Duration(10*(1<<min(d.Attempts-1, 5))) * time.Second
		if d.Attempts >= 6 {
			delay = 0
		}
		if e := s.Jobs.FinishWebhook(ctx, d.Job.EndpointID, d.Job.ID, d.ClaimToken, delivered, delay); e != nil {
			return e
		}
	}
	return nil
}

// roundTripFunc keeps proxy destination validation outside transport dialing.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func webhookProxyTransport(tr *http.Transport, proxyAddress string, addressAllowed func(string, netip.Addr) bool) http.RoundTripper {
	proxyURL, err := url.Parse(proxyAddress)
	if err != nil || proxyURL.Hostname() == "" || (proxyURL.Scheme != "http" && proxyURL.Scheme != "https") {
		return roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("invalid corporate webhook proxy") })
	}

	tr.Proxy = http.ProxyURL(proxyURL)
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !validWebhook(r.URL.String()) {
			return nil, errors.New("invalid webhook URL")
		}
		ips, err := net.DefaultResolver.LookupNetIP(r.Context(), "ip", r.URL.Hostname())
		if err != nil {
			return nil, fmt.Errorf("apply security policy: %w", err)
		}
		if len(ips) == 0 {
			return nil, errors.New("webhook target has no addresses")
		}
		for _, ip := range ips {
			if !addressAllowed(r.URL.Hostname(), ip) {
				return nil, errors.New("webhook target is not public")
			}
		}
		return tr.RoundTrip(r)
	})
}
