package rag

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Document is the output of a trusted source connector and isolated parser.
// ACL must include inherited source restrictions, not just direct grants.
type Document struct {
	Text string
	ACL  ACL
}

// Embedder converts bounded text batches into vectors.
type Embedder interface {
	Embed(context.Context, []string) ([][]float64, error)
}

// Writer replaces derived document chunks while preserving source permissions.
type Writer interface {
	Revoke(context.Context, string, string, string) error
	Upsert(context.Context, []Chunk, [][]float64, time.Time) error
}

// Ingest replaces a document's derived chunks. Removing the previous generation
// first favors temporary unavailability over retaining removed source content.
// Empty ACLs delete the document and never spend embedding tokens.
func Ingest(ctx context.Context, d Document, chunkCharacters int, embed Embedder, index Writer, now func() time.Time) error {
	if d.ACL.Tenant == "" || d.ACL.KnowledgeBase == "" || d.ACL.Document == "" || chunkCharacters < 128 || chunkCharacters > 8192 || len(d.Text) > 4<<20 || !utf8.ValidString(d.Text) {
		return errors.New("invalid source document")
	}
	checked := now()
	if d.ACL.CheckedAt.After(checked) || !d.ACL.CheckedAt.After(checked.Add(-MaxACLAge)) {
		return ErrDenied
	}
	if err := index.Revoke(ctx, d.ACL.Tenant, d.ACL.KnowledgeBase, d.ACL.Document); err != nil {
		return fmt.Errorf("ingest: revoke: %w", err)
	}
	groups := []string{}
	for _, g := range d.ACL.Groups {
		if g != "" {
			groups = append(groups, g)
		}
	}
	if len(groups) == 0 {
		return nil
	}
	d.ACL.Groups = groups
	return ingestChunks(ctx, d, chunkCharacters, embed, index, now)
}

func ingestChunks(ctx context.Context, d Document, chunkCharacters int, embed Embedder, index Writer, now func() time.Time) error {
	text := []rune(d.Text)
	chunks := make([]Chunk, 0, 128)
	texts := make([]string, 0, 128)
	flush := func() error {
		if len(chunks) == 0 {
			return nil
		}
		vectors, err := embed.Embed(ctx, texts)
		if err != nil {
			return fmt.Errorf("ingest: embed: %w", err)
		}
		// Slow parsing/embedding cannot renew a stale source grant.
		if !d.ACL.CheckedAt.After(now().Add(-MaxACLAge)) {
			return ErrDenied
		}
		if err = index.Upsert(ctx, chunks, vectors, now()); err != nil {
			return fmt.Errorf("ingest: upsert: %w", err)
		}
		chunks = chunks[:0]
		texts = texts[:0]
		return nil
	}
	for offset := 0; offset < len(text); offset += chunkCharacters {
		end := min(offset+chunkCharacters, len(text))
		body := string(text[offset:end])
		if strings.TrimSpace(body) == "" {
			continue
		}
		id := chunkID(d.ACL, offset, body)
		chunks = append(chunks, Chunk{ID: id, Text: body, ACL: d.ACL})
		texts = append(texts, body)
		if len(chunks) == 128 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func chunkID(a ACL, offset int, body string) string {
	// UUIDv8 is a custom SHA-256 identifier; tenant/KB/document separation keeps
	// repeated text from overwriting another organization's point.
	h := sha256.New()
	for _, s := range []string{a.Tenant, a.KnowledgeBase, a.Document, body} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(s)))
		h.Write(size[:])
		h.Write([]byte(s))
	}
	// Include position even for identical repeated blocks.
	for n := offset; n > 0; n >>= 8 {
		h.Write([]byte{byte(n)})
	}
	sum := h.Sum(nil)
	sum[6] = (sum[6] & 0x0f) | 0x80
	sum[8] = (sum[8] & 0x3f) | 0x80
	b := hex.EncodeToString(sum[:16])
	return b[:8] + "-" + b[8:12] + "-" + b[12:16] + "-" + b[16:20] + "-" + b[20:]
}
