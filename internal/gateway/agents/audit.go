package agents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// AuditSpool is the temporary aep.audit/v1 adapter until the shared audit client
// lands. One persistent directory per gateway replica; never use emptyDir.
// The receiver deduplicates IDs. Directory fsync precedes successful admission.
type AuditSpool struct {
	Dir, URL, Token string
	MaxBytes        int64
	Client          *http.Client
	mu              sync.Mutex
	flush           sync.Mutex
}

func (a *AuditSpool) Record(_ context.Context, e Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if secureURL(a.URL) != nil || a.Token == "" || a.Dir == "" {
		return ErrUnavailable
	}
	if err := os.MkdirAll(a.Dir, 0700); err != nil {
		return err
	}
	id := e.ID + "/" + e.Phase + "/" + e.Resource
	event := map[string]any{"version": "aep.audit/v1", "id": id, "time": e.Time.Format(time.RFC3339Nano), "source": "cozyai.agents", "action": "agent." + e.Phase, "actor": e.KeyID, "organization": e.Tenant, "resource": e.Resource, "details": map[string]string{"requestID": e.ID, "keyID": e.KeyID, "policy": e.Agent, "result": e.Outcome, "subject": e.Subject}}
	data, err := json.Marshal([]any{event})
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(a.Dir)
	if err != nil {
		return err
	}
	size := int64(len(data))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		size += info.Size()
	}
	limit := a.MaxBytes
	if limit <= 0 {
		limit = 64 << 20
	}
	if size > limit {
		return errors.New("agent audit spool full")
	}
	hash := sha256.Sum256([]byte(id))
	name := filepath.Join(a.Dir, hex.EncodeToString(hash[:])+".json")
	if old, err := os.ReadFile(name); err == nil {
		if bytes.Equal(old, data) {
			return nil
		}
		return errors.New("audit event conflict")
	}
	file, err := os.CreateTemp(a.Dir, "pending-")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp, name); err != nil {
		return err
	}
	return syncDir(a.Dir)
}
func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func (a *AuditSpool) Flush(ctx context.Context) error {
	a.flush.Lock()
	defer a.flush.Unlock()
	entries, err := os.ReadDir(a.Dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(a.Dir, entry.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", a.URL, bytes.NewReader(b))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+a.Token)
		c := a.Client
		if c == nil {
			c = HTTPClient()
		}
		cc := *c
		cc.CheckRedirect = HTTPClient().CheckRedirect
		res, err := cc.Do(req)
		if err != nil {
			return ErrUnavailable
		}
		res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return ErrUnavailable
		}
		if err = os.Remove(path); err != nil {
			return err
		}
		if err = syncDir(a.Dir); err != nil {
			return err
		}
	}
	return nil
}
func (a *AuditSpool) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			_ = a.Flush(ctx)
		}
	}
}
