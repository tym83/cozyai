// Package audit delivers metadata-only aep.audit/v1 events with a durable spool.
package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const Version = "aep.audit/v1"

// Event deliberately has no arbitrary content field. Request bodies, prompts,
// responses and credentials must never enter the audit stream. The forwarder
// assigns sequence, recordedAt and hash-chain fields.
type Event struct {
	Version      string  `json:"version"`
	ID           string  `json:"id"`
	Time         string  `json:"time"`
	Source       string  `json:"source"`
	Action       string  `json:"action"`
	Actor        string  `json:"actor"`
	Organization string  `json:"organization"`
	Resource     string  `json:"resource"`
	Details      Details `json:"details"`
}
type Details struct {
	KeyID         string `json:"keyID,omitempty"`
	Endpoint      string `json:"endpoint,omitempty"`
	Rule          string `json:"rule,omitempty"`
	Digest        string `json:"digest,omitempty"`
	ChangeRequest string `json:"changeRequest,omitempty"`
	ReasonCode    string `json:"reasonCode,omitempty"`

	RequestID string `json:"requestID,omitempty"`
	AISystem  string `json:"aisystem,omitempty"`
	Model     string `json:"model,omitempty"`
	Result    string `json:"result,omitempty"`
	Policy    string `json:"policy,omitempty"`
}

// Client is single-process per spool directory. Use a persistent volume per
// replica. Delivery is at least once; consumers deduplicate using stable IDs.
type Client struct {
	dir, endpoint, token string
	http                 *http.Client
	mu                   sync.Mutex
	flush                sync.Mutex
	MaxBytes             int64
}

func New(dir, endpoint, token string) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || token == "" {
		return nil, fmt.Errorf("invalid audit endpoint or token")
	}
	if !strings.HasSuffix(u.Path, "/cozyai") {
		u.Path = strings.TrimRight(u.Path, "/") + "/cozyai"
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &Client{dir: dir, endpoint: u.String(), token: token, MaxBytes: 64 << 20, http: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Append returns only after the record and directory entry are durable. Full
// disks and spool limits are surfaced to the caller, never silently dropped.
func (c *Client) Append(e Event) error {
	if e.ID == "" || e.Action == "" || e.Actor == "" || e.Resource == "" || e.Source == "" || e.Organization == "" {
		return fmt.Errorf("missing audit identity")
	}
	if _, err := time.Parse(time.RFC3339Nano, e.Time); err != nil {
		return fmt.Errorf("invalid event time: %w", err)
	}
	e.Version = Version
	b, err := json.Marshal([]Event{e})
	if err != nil {
		return err
	}
	if len(b) > 64<<10 {
		return fmt.Errorf("event too large")
	}
	hash := sha256.Sum256([]byte(e.ID))
	name := filepath.Join(c.dir, hex.EncodeToString(hash[:])+".json")
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, err := os.ReadFile(name); err == nil {
		if bytes.Equal(old, b) {
			return nil
		}
		return fmt.Errorf("event ID conflict")
	} else if !os.IsNotExist(err) {
		return err
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	size := int64(len(b))
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			size += info.Size()
		}
	}
	if size > c.MaxBytes {
		return fmt.Errorf("audit spool full")
	}
	f, err := os.CreateTemp(c.dir, ".pending-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp, name); err != nil {
		return err
	}
	return syncDir(c.dir)
}
func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Flush keeps each batch until a successful response, including on timeout.
func (c *Client) Flush(ctx context.Context) error {
	c.flush.Lock()
	defer c.flush.Unlock()
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		name := filepath.Join(c.dir, entry.Name())
		b, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		var events []Event
		if err = json.Unmarshal(b, &events); err != nil {
			return fmt.Errorf("corrupt spool %s: %w", entry.Name(), err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("audit receiver status %d", resp.StatusCode)
		}
		c.mu.Lock()
		err = os.Remove(name)
		if err == nil {
			err = syncDir(c.dir)
		}
		c.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// Run retries with bounded exponential backoff; cancellation preserves records.
func (c *Client) Run(ctx context.Context) error {
	delay := time.Second
	for {
		err := c.Flush(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			delay = time.Second
		} else {
			delay = min(delay*2, time.Minute)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
