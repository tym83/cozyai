package rag

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type embeddingFunc func(context.Context, []string) ([][]float64, error)

func (f embeddingFunc) Embed(c context.Context, s []string) ([][]float64, error) { return f(c, s) }

type writer struct {
	revoked bool
	chunks  []Chunk
}

func (w *writer) Revoke(context.Context, string, string, string) error {
	w.revoked = true
	w.chunks = nil
	return nil
}

func (w *writer) Upsert(_ context.Context, c []Chunk, _ [][]float64, _ time.Time) error {
	w.chunks = append(w.chunks, c...)
	return nil
}

func TestIngestUnicodeAndACL(t *testing.T) {
	now := time.Now()
	d := Document{Text: strings.Repeat("қазақша ", 4000), ACL: ACL{Tenant: "a", KnowledgeBase: "kb", Document: "doc", Groups: []string{"risk"}, CheckedAt: now}}
	w := &writer{}
	calls := 0
	e := embeddingFunc(func(_ context.Context, s []string) ([][]float64, error) {
		calls++
		if !w.revoked {
			t.Fatal("old source content not removed")
		}
		if len(s) > 128 {
			t.Fatal("unbounded batch")
		}
		v := make([][]float64, len(s))
		for i := range s {
			if !utf8.ValidString(s[i]) {
				t.Fatal("broken Unicode")
			}
			v[i] = []float64{1}
		}
		return v, nil
	})
	if err := Ingest(t.Context(), d, 128, e, w, func() time.Time { return now }); err != nil {
		t.Fatal(err)
	}
	if len(w.chunks) < 128 || calls < 2 {
		t.Fatal("batch boundaries not exercised")
	}
	ids := map[string]bool{}
	for _, c := range w.chunks {
		if ids[c.ID] || c.ACL.Document != "doc" || c.ACL.CheckedAt != now {
			t.Fatal("lost identity or ACL")
		}
		ids[c.ID] = true
	}
	calls = 0
	d.ACL.Groups = nil
	if err := Ingest(t.Context(), d, 128, e, w, func() time.Time { return now }); err != nil || len(w.chunks) != 0 || calls != 0 {
		t.Fatal("revoked document embedded")
	}
}

func TestSlowEmbeddingCannotRenewACL(t *testing.T) {
	start := time.Now()
	now := start
	d := Document{Text: "source", ACL: ACL{Tenant: "a", KnowledgeBase: "kb", Document: "d", Groups: []string{"g"}, CheckedAt: start}}
	w := &writer{}
	e := embeddingFunc(func(context.Context, []string) ([][]float64, error) {
		now = start.Add(15 * time.Minute)
		return [][]float64{{1}}, nil
	})
	if err := Ingest(t.Context(), d, 128, e, w, func() time.Time { return now }); !errors.Is(err, ErrDenied) || len(w.chunks) != 0 {
		t.Fatal("stale permission renewed")
	}
}
