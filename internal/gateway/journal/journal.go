// Package journal provides an fsynced append-only usage spool. Database inserts
// are idempotent; checkpoints are advanced only after a successful insert.
package journal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/usage"
)

type Journal struct {
	mu       sync.Mutex
	flush    sync.Mutex
	file     *os.File
	path     string
	offset   int64
	maxBytes int64
	store    store.UsageEvents
}

func Open(path string, maxBytes int64, st store.UsageEvents) (*Journal, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*Journal, error) { f.Close(); return nil, e }
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(err)
	}
	// A torn final append cannot have been acknowledged. Truncate only that tail.
	info, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	size := info.Size()
	if size > 0 {
		var last [1]byte
		if _, err = f.ReadAt(last[:], size-1); err != nil {
			return fail(err)
		}
		if last[0] != '\n' {
			pos := size
			b := make([]byte, 4096)
			found := false
			for pos > 0 && !found {
				start := max(int64(0), pos-int64(len(b)))
				n, e := f.ReadAt(b[:pos-start], start)
				if e != nil && e != io.EOF {
					return fail(e)
				}
				for i := n - 1; i >= 0; i-- {
					if b[i] == '\n' {
						size = start + int64(i) + 1
						found = true
						break
					}
				}
				pos = start
			}
			if !found {
				size = 0
			}
			if err = f.Truncate(size); err != nil {
				return fail(err)
			}
			if err = f.Sync(); err != nil {
				return fail(err)
			}
		}
	}
	j := &Journal{file: f, path: path, maxBytes: maxBytes, store: st}
	b, err := os.ReadFile(path + ".offset")
	if err == nil {
		j.offset, err = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	}
	if err != nil && !os.IsNotExist(err) {
		return fail(err)
	}
	if j.offset < 0 || j.offset > size {
		return fail(fmt.Errorf("invalid journal checkpoint"))
	}
	return j, nil
}
func (j *Journal) Append(e usage.TokenUsage) error {
	if err := e.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	j.mu.Lock()
	defer j.mu.Unlock()
	info, err := j.file.Stat()
	if err != nil {
		return err
	}
	if j.maxBytes > 0 && info.Size()+int64(len(b)) > j.maxBytes {
		return fmt.Errorf("usage journal full")
	}
	if _, err = j.file.Write(b); err != nil {
		return err
	}
	return j.file.Sync()
}
func (j *Journal) Flush(ctx context.Context) error {
	j.flush.Lock()
	defer j.flush.Unlock()
	j.mu.Lock()
	info, err := j.file.Stat()
	start := j.offset
	j.mu.Unlock()
	if err != nil {
		return err
	}
	rd := bufio.NewReader(io.NewSectionReader(j.file, start, info.Size()-start))
	var events []usage.TokenUsage
	offset := start
	for len(events) < 256 {
		b, e := rd.ReadBytes('\n')
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
		var u usage.TokenUsage
		if e = json.Unmarshal(b, &u); e != nil {
			return fmt.Errorf("journal at %d: %w", offset, e)
		}
		events = append(events, u)
		offset += int64(len(b))
	}
	if len(events) == 0 {
		return nil
	}
	if _, err = j.store.InsertBatch(ctx, events); err != nil {
		return err
	}
	if err = checkpoint(j.path+".offset", []byte(strconv.FormatInt(offset, 10))); err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.offset = offset
	info, err = j.file.Stat()
	if err != nil {
		return err
	}
	// Reset the checkpoint before truncation. A crash between these operations
	// replays acknowledged records (idempotently) instead of skipping new data.
	if offset == info.Size() && offset >= 16<<20 {
		if err = checkpoint(j.path+".offset", []byte("0")); err != nil {
			return err
		}
		j.offset = 0
		if err = j.file.Truncate(0); err != nil {
			return err
		}
		return j.file.Sync()
	}
	return nil
}
func checkpoint(path string, b []byte) error {
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(path+".tmp", path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func (j *Journal) Run(ctx context.Context, onError func(error)) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		if err := j.Flush(ctx); err != nil && onError != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
func (j *Journal) Close() error {
	j.flush.Lock()
	defer j.flush.Unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.file.Close()
}

// Replay discovers journals left by replaced pods on a shared persistent volume.
// Active journals are skipped because Open takes an exclusive process lock.
func Replay(ctx context.Context, root string, st store.UsageEvents) error {
	dirs, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		p := filepath.Join(root, d.Name(), "usage.jsonl")
		if _, err = os.Stat(p); os.IsNotExist(err) {
			continue
		}
		j, e := Open(p, 0, st)
		if e != nil {
			if errors.Is(e, syscall.EWOULDBLOCK) {
				continue
			}
			return e
		}
		for {
			j.mu.Lock()
			info, e := j.file.Stat()
			done := e == nil && info.Size() == j.offset
			j.mu.Unlock()
			if e != nil {
				j.Close()
				return e
			}
			if done {
				break
			}
			if e = j.Flush(ctx); e != nil {
				j.Close()
				return e
			}
		}
		if e = j.Close(); e != nil {
			return e
		}
	}
	return nil
}
