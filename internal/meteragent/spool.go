// Package meteragent records workload lifetimes independently of meter availability.
package meteragent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

type Record struct {
	Interval     usage.IntervalUsage `json:"interval"`
	Acked        int64               `json:"acked"`
	PendingSince time.Time           `json:"pendingSince"`
}
type State struct {
	Records        map[string]Record      `json:"records"`
	Lifecycle      []store.LifecycleEvent `json:"lifecycle"`
	SafetyReleases uint64                 `json:"safetyReleases"`
}

// Spool is a single-writer durable snapshot. A rename and directory fsync make
// every state transition crash safe; the StatefulSet must mount persistent storage.
type Spool struct {
	Path   string
	State  State
	Failed error
}

func Open(path string) (*Spool, error) {
	s := &Spool{Path: path, State: State{Records: map[string]Record{}}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(b, &s.State); err != nil {
		return nil, fmt.Errorf("decode spool: %w", err)
	}
	if s.State.Records == nil {
		s.State.Records = map[string]Record{}
	}
	return s, nil
}
func (s *Spool) Save() (err error) {
	defer func() {
		if err != nil {
			s.Failed = err
		}
	}()
	if err := os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
		return err
	}
	b, err := json.Marshal(s.State)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.Path), ".meter-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), s.Path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(s.Path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
