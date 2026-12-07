// Package parser defines the isolated, untrusted document parsing boundary.
package parser

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

// MaxTextBytes bounds parsed document text before chunking.
const MaxTextBytes = 4 << 20

// MaxResultBytes allows six-byte JSON escaping for each control character.
const MaxResultBytes = 6*MaxTextBytes + 4096

var (
	digestPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	attemptPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// ReadResult binds parser output to a trusted source snapshot and fresh source
// ACL. Permissions are never accepted from a parser, document, or upload body.
func ReadResult(reader io.Reader, attempt, inputDigest string, acl rag.ACL, now time.Time) (rag.Document, error) {
	fail := func() (rag.Document, error) { return rag.Document{}, errors.New("invalid or stale parser result") }
	if !attemptPattern.MatchString(attempt) || !digestPattern.MatchString(inputDigest) || acl.Tenant == "" || acl.KnowledgeBase == "" || acl.Document == "" || acl.CheckedAt.After(now) || !acl.CheckedAt.After(now.Add(-rag.MaxACLAge)) {
		return fail()
	}
	data, err := io.ReadAll(io.LimitReader(reader, MaxResultBytes+1))
	if err != nil || len(data) > MaxResultBytes || !utf8.Valid(data) {
		return fail()
	}
	var result struct {
		Schema      int    `json:"schema"`
		Attempt     string `json:"attempt"`
		InputDigest string `json:"input_sha256"`
		Text        string `json:"text"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&result) != nil {
		return fail()
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fail()
	}
	if result.Schema != 1 || result.Attempt != attempt || result.InputDigest != inputDigest || len(result.Text) > MaxTextBytes || strings.TrimSpace(result.Text) == "" || strings.ContainsRune(result.Text, 0) {
		return fail()
	}
	// Copy the source grants so callers cannot mutate the document after validation.
	acl.Groups = append([]string(nil), acl.Groups...)
	return rag.Document{Text: result.Text, ACL: acl}, nil
}
