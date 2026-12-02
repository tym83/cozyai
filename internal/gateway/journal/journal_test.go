package journal

import (
	"context"
	"github.com/tym83/cozyai/internal/store"
	gwtest "github.com/tym83/cozyai/internal/store/storetest"
	"github.com/tym83/cozyai/internal/usage"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReplayAndTornTail(t *testing.T) {
	st := gwtest.NewUsageEvents()
	p := filepath.Join(t.TempDir(), "usage")
	j, e := Open(p, 1<<20, st)
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now()
	u := usage.TokenUsage{RequestID: "id", Attribution: usage.Attribution{Tenant: "t", Model: "m"}, StartedAt: now, FinishedAt: now}
	if e = j.Append(u); e != nil {
		t.Fatal(e)
	}
	if _, e = Open(p, 1<<20, st); e == nil {
		t.Fatal("concurrent writer accepted")
	}
	j.Close()
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0600)
	_, _ = f.WriteString(`{"torn":`)
	f.Close()
	j, e = Open(p, 1<<20, st)
	if e != nil {
		t.Fatal(e)
	}
	if e = j.Flush(context.Background()); e != nil {
		t.Fatal(e)
	}
	j.Close()
	if e = os.Remove(p + ".offset"); e != nil {
		t.Fatal(e)
	}
	j, e = Open(p, 1<<20, st)
	if e != nil {
		t.Fatal(e)
	}
	defer j.Close()
	if e = j.Flush(context.Background()); e != nil {
		t.Fatal(e)
	}
	events, _, e := st.ListAfter(context.Background(), store.Watermark{}, 10)
	if e != nil || len(events) != 1 {
		t.Fatalf("replay duplicated usage: %d %v", len(events), e)
	}
}
