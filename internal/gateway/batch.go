package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"

	"github.com/tym83/cozyai/internal/gateway/apierr"
	"github.com/tym83/cozyai/internal/gateway/routing"
	"github.com/tym83/cozyai/internal/store"
)

type Objects interface {
	Put(context.Context, string, []byte) error
	Get(context.Context, string) ([]byte, error)
	Delete(context.Context, string) error
}
type S3 struct {
	Client *minio.Client
	Bucket string
}

func (s *S3) Put(ctx context.Context, key string, b []byte) error {
	_, err := s.Client.PutObject(ctx, s.Bucket, key, bytes.NewReader(b), int64(len(b)), minio.PutObjectOptions{ContentType: "application/jsonl"})
	return err
}

func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	o, err := s.Client.GetObject(ctx, s.Bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer o.Close()
	return io.ReadAll(io.LimitReader(o, 128<<20))
}

func (s *S3) Delete(ctx context.Context, key string) error {
	return s.Client.RemoveObject(ctx, s.Bucket, key, minio.RemoveObjectOptions{})
}

type BatchAPI struct {
	Files     store.Files
	Batches   store.Batches
	Jobs      store.BatchQueue
	Objects   Objects
	Router    *routing.Router
	QueueID   string
	MaxBytes  int64
	OpenLimit int
}

func (b *BatchAPI) Serve(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	if strings.HasPrefix(r.URL.Path, "/v1/files") {
		b.files(w, r, k)
		return
	}
	b.batches(w, r, k)
}

func fileView(f store.File) map[string]any {
	return map[string]any{"id": f.ID, "object": "file", "bytes": f.Bytes, "created_at": f.CreatedAt.Unix(), "filename": f.Filename, "purpose": f.Purpose}
}

func batchView(b store.Batch) map[string]any {
	return map[string]any{"id": b.ID, "object": "batch", "endpoint": b.Endpoint, "input_file_id": b.InputFileID, "completion_window": b.CompletionWindow, "status": b.Status, "created_at": b.CreatedAt.Unix(), "expires_at": b.ExpiresAt.Unix(), "output_file_id": b.OutputFileID, "error_file_id": b.ErrorFileID, "request_counts": map[string]int{"total": b.Total, "completed": b.Completed, "failed": b.Failed}, "metadata": json.RawMessage(b.Metadata)}
}

func (b *BatchAPI) content(ctx context.Context, f store.File) ([]byte, error) {
	if f.Ref == "" {
		return f.Content, nil
	}
	if b.Objects == nil {
		return nil, errors.New("object storage unavailable")
	}
	return b.Objects.Get(ctx, f.Ref)
}

func (b *BatchAPI) save(ctx context.Context, k store.APIKey, purpose, name string, data []byte) (store.File, error) {
	id := "file-" + uuid.NewString()
	sum := sha256.Sum256(data)
	f := store.File{ID: id, Tenant: k.Tenant, KeyID: k.ID, Purpose: purpose, Filename: name, Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), CreatedAt: time.Now().UTC()}
	if b.Objects != nil {
		f.Ref = k.Tenant + "/" + id
		if err := b.Objects.Put(ctx, f.Ref, data); err != nil {
			return f, err
		}
	} else {
		f.Content = data
	}
	if err := b.Files.CreateFile(ctx, f); err != nil {
		if f.Ref != "" {
			_ = b.Objects.Delete(ctx, f.Ref)
		}
		return f, err
	}
	return f, nil
}

func (b *BatchAPI) files(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/files")
	id = strings.TrimPrefix(id, "/")
	content := strings.HasSuffix(id, "/content")
	id = strings.TrimSuffix(id, "/content")
	if id == "" && r.Method == "POST" {
		maxBytes := b.MaxBytes
		if maxBytes <= 0 {
			maxBytes = 64 << 20
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			writeError(w, apierr.New(413, apierr.CodeRequestTooLarge, "invalid or oversized upload"))
			return
		}
		defer r.MultipartForm.RemoveAll()
		if r.FormValue("purpose") != "batch" {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "purpose must be batch"))
			return
		}
		f, h, err := r.FormFile("file")
		if err != nil {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "file is required"))
			return
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		if err != nil {
			writeError(w, err)
			return
		}
		out, err := b.save(r.Context(), k, "batch", path.Base(h.Filename), data)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, fileView(out))
		return
	}
	if id == "" && r.Method == "GET" {
		fs, err := b.Files.ListFiles(r.Context(), k.Tenant, r.URL.Query().Get("purpose"), 100)
		if err != nil {
			writeError(w, err)
			return
		}
		out := []any{}
		for _, f := range fs {
			out = append(out, fileView(f))
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": out})
		return
	}
	f, err := b.Files.GetFile(r.Context(), k.Tenant, id)
	if err != nil {
		writeError(w, apierr.New(404, apierr.CodeNotFound, "file not found"))
		return
	}
	switch r.Method {
	case "GET":
		if content {
			data, err := b.content(r.Context(), f)
			if err != nil {
				writeError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/jsonl")
			_, _ = w.Write(data)
		} else {
			writeJSON(w, 200, fileView(f))
		}
	case "DELETE":
		if err = b.Files.DeleteFile(r.Context(), k.Tenant, id); err != nil {
			writeError(w, err)
			return
		}
		if f.Ref != "" {
			_ = b.Objects.Delete(r.Context(), f.Ref)
		}
		writeJSON(w, 200, map[string]any{"id": id, "object": "file", "deleted": true})
	default:
		w.WriteHeader(405)
	}
}

func (b *BatchAPI) batches(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1/batches"), "/")
	cancel := strings.HasSuffix(id, "/cancel")
	id = strings.TrimSuffix(id, "/cancel")
	if id == "" && r.Method == "POST" {
		if b.Jobs == nil || b.QueueID == "" {
			writeError(w, apierr.New(503, apierr.CodeUnavailable, "batch queue is not configured"))
			return
		}
		var req struct {
			Input    string          `json:"input_file_id"`
			Endpoint string          `json:"endpoint"`
			Window   string          `json:"completion_window"`
			Metadata json.RawMessage `json:"metadata"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.Window != "24h" || (req.Endpoint != "/v1/chat/completions" && req.Endpoint != "/v1/completions" && req.Endpoint != "/v1/embeddings" && req.Endpoint != "/v1/responses") {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid batch request"))
			return
		}
		f, err := b.Files.GetFile(r.Context(), k.Tenant, req.Input)
		if err != nil || f.Purpose != "batch" {
			writeError(w, apierr.New(404, apierr.CodeNotFound, "batch input not found"))
			return
		}
		data, err := b.content(r.Context(), f)
		if err != nil {
			writeError(w, err)
			return
		}
		if f.Ref == "" && len(data) > store.InlineLimit/2 {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "large batch inputs require S3 storage"))
			return
		}
		scan := bufio.NewScanner(bytes.NewReader(data))
		scan.Buffer(make([]byte, 4096), 8<<20)
		ids := map[string]bool{}
		total := 0
		for scan.Scan() {
			var line struct {
				ID     string `json:"custom_id"`
				Method string `json:"method"`
				URL    string `json:"url"`
				Body   struct {
					Model  string `json:"model"`
					Stream bool   `json:"stream"`
				} `json:"body"`
			}
			if json.Unmarshal(scan.Bytes(), &line) != nil || line.ID == "" || ids[line.ID] || line.Method != "POST" || line.URL != req.Endpoint || line.Body.Stream {
				writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid or duplicate batch line"))
				return
			}
			if _, err = b.Router.Resolve(r.Context(), k, line.Body.Model); err != nil {
				writeError(w, err)
				return
			}
			ids[line.ID] = true
			total++
			if total > 50000 {
				writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "too many batch lines"))
				return
			}
		}
		if scan.Err() != nil || total == 0 {
			writeError(w, apierr.New(400, apierr.CodeInvalidRequest, "invalid batch input"))
			return
		}
		if len(req.Metadata) == 0 {
			req.Metadata = json.RawMessage("{}")
		}
		attribution, _ := json.Marshal(view(k))
		now := time.Now().UTC()
		batch := store.Batch{ID: "batch-" + uuid.NewString(), Tenant: k.Tenant, KeyID: k.ID, Attribution: attribution, Endpoint: req.Endpoint, InputFileID: f.ID, CompletionWindow: req.Window, QueueID: b.QueueID, Status: store.BatchInProgress, Total: total, Metadata: req.Metadata, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)}
		if err = b.Batches.CreateBatch(r.Context(), batch); err != nil {
			writeError(w, err)
			return
		}
		if err = b.dispatch(r.Context(), batch); err != nil {
			writeError(w, apierr.New(503, apierr.CodeUnavailable, "batch persisted; queue handoff will retry"))
			return
		}
		writeJSON(w, 200, batchView(batch))
		return
	}
	if id == "" && r.Method == "GET" {
		list, err := b.Batches.ListBatches(r.Context(), k.Tenant, r.URL.Query().Get("after"), 100)
		if err != nil {
			writeError(w, err)
			return
		}
		out := []any{}
		for _, x := range list {
			out = append(out, batchView(x))
		}
		writeJSON(w, 200, map[string]any{"object": "list", "data": out})
		return
	}
	batch, err := b.Batches.GetBatch(r.Context(), k.Tenant, id)
	if err != nil {
		writeError(w, apierr.New(404, apierr.CodeNotFound, "batch not found"))
		return
	}
	if cancel && r.Method == "POST" {
		if !batch.Status.Terminal() {
			err = b.Batches.SetStatus(r.Context(), id, store.BatchCancelling, time.Now())
			if err == nil {
				err = b.Jobs.Cancel(r.Context(), batch.QueueID, batchJobID(id))
			}
			if err != nil {
				writeError(w, err)
				return
			}
			batch.Status = store.BatchCancelling
		}
	} else if r.Method != "GET" {
		w.WriteHeader(405)
		return
	}
	writeJSON(w, 200, batchView(batch))
}
func batchJobID(id string) string { return strings.TrimPrefix(id, "batch-") }
func (b *BatchAPI) dispatch(ctx context.Context, v store.Batch) error {
	if err := b.Jobs.EnsureEndpoint(ctx, v.QueueID); err != nil {
		return err
	}
	f, err := b.Files.GetFile(ctx, v.Tenant, v.InputFileID)
	if err != nil {
		return err
	}
	var payload any
	if f.Ref != "" {
		payload = map[string]any{"ref": f.Ref, "sha256": f.SHA256}
	} else {
		if len(f.Content) > store.InlineLimit/2 {
			return fmt.Errorf("batch input exceeds inline queue limit; configure S3")
		}
		payload = map[string]any{"jsonl": string(f.Content), "sha256": f.SHA256}
	}
	input, _ := json.Marshal(map[string]any{"kind": "cozyai.batch/v1", "batch_id": v.ID, "tenant": v.Tenant, "input_file_id": v.InputFileID, "input": payload, "endpoint": v.Endpoint, "attribution": v.Attribution})
	err = b.Jobs.Enqueue(ctx, store.Job{EndpointID: v.QueueID, ID: batchJobID(v.ID), Tenant: v.Tenant, Input: input, MaxAttempts: 3, ExecutionTimeout: 24 * time.Hour, TTL: 24 * time.Hour, ExpiresAt: &v.ExpiresAt}, b.OpenLimit)
	if errors.Is(err, store.ErrConflict) {
		return nil
	}
	return err
}

// Sync retries interrupted queue handoffs. A serverless worker completes the
// envelope with {"output": <JSONL string>, "errors": <JSONL string>}.
func (b *BatchAPI) Sync(ctx context.Context) error {
	list, err := b.Batches.ListOpen(ctx)
	if err != nil {
		return err
	}
	for _, v := range list {
		if time.Now().After(v.ExpiresAt) {
			_ = b.Jobs.Cancel(ctx, v.QueueID, batchJobID(v.ID))
			_ = b.Batches.SetStatus(ctx, v.ID, store.BatchExpired, time.Now())
			continue
		}
		j, e := b.Jobs.Get(ctx, v.QueueID, batchJobID(v.ID))
		if errors.Is(e, store.ErrNotFound) {
			if v.Status == store.BatchCancelling {
				_ = b.Batches.SetStatus(ctx, v.ID, store.BatchCancelled, time.Now())
			} else if e = b.dispatch(ctx, v); e != nil {
				return e
			}
			continue
		}
		if e != nil {
			return e
		}
		if v.Status == store.BatchCancelling {
			if e = b.Jobs.Cancel(ctx, v.QueueID, j.ID); e != nil {
				return e
			}
		}
		if !j.State.Terminal() {
			continue
		}
		if j.State != store.JobCompleted {
			status := store.BatchFailed
			if j.State == store.JobCancelled {
				status = store.BatchCancelled
			}
			if e = b.Batches.SetStatus(ctx, v.ID, status, time.Now()); e != nil {
				return e
			}
			continue
		}
		var result struct {
			Output string `json:"output"`
			Errors string `json:"errors"`
		}
		if json.Unmarshal(j.Output, &result) != nil {
			return fmt.Errorf("invalid batch worker result")
		}
		if e = b.recordResults(ctx, v, result.Output, result.Errors); e != nil {
			return e
		}
		k := store.APIKey{Tenant: v.Tenant, ID: v.KeyID}
		output, errorID := "", ""
		if result.Output != "" {
			f, e := b.save(ctx, k, "batch_output", v.ID+".jsonl", []byte(result.Output))
			if e != nil {
				return e
			}
			output = f.ID
		}
		if result.Errors != "" {
			f, e := b.save(ctx, k, "batch_errors", v.ID+"-errors.jsonl", []byte(result.Errors))
			if e != nil {
				return e
			}
			errorID = f.ID
		}
		if e = b.Batches.Finish(ctx, v.ID, store.BatchCompleted, output, errorID, time.Now()); e != nil {
			return e
		}
	}
	return nil
}

func (b *BatchAPI) recordResults(ctx context.Context, v store.Batch, output, failures string) error {
	f, err := b.Files.GetFile(ctx, v.Tenant, v.InputFileID)
	if err != nil {
		return err
	}
	data, err := b.content(ctx, f)
	if err != nil {
		return err
	}
	positions := map[string]int{}
	scan := bufio.NewScanner(bytes.NewReader(data))
	scan.Buffer(make([]byte, 4096), 8<<20)
	for scan.Scan() {
		var x struct {
			ID string `json:"custom_id"`
		}
		if err = json.Unmarshal(scan.Bytes(), &x); err != nil {
			return err
		}
		positions[x.ID] = len(positions)
	}
	if err = scan.Err(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, content := range []string{output, failures} {
		scan = bufio.NewScanner(strings.NewReader(content))
		scan.Buffer(make([]byte, 4096), 8<<20)
		for scan.Scan() {
			var result struct {
				ID       string `json:"custom_id"`
				Response *struct {
					Status int             `json:"status_code"`
					ID     string          `json:"request_id"`
					Body   json.RawMessage `json:"body"`
				} `json:"response"`
				Error json.RawMessage `json:"error"`
			}
			if err = json.Unmarshal(scan.Bytes(), &result); err != nil {
				return err
			}
			line, ok := positions[result.ID]
			if !ok || seen[result.ID] {
				return fmt.Errorf("invalid batch result custom_id")
			}
			seen[result.ID] = true
			r := store.BatchResult{BatchID: v.ID, Line: line, CustomID: result.ID, StatusCode: 500, Error: result.Error, RequestID: uuid.NewHash(sha256.New(), uuid.NameSpaceOID, []byte(v.ID+"/"+result.ID), 8).String()}
			if result.Response != nil {
				r.StatusCode = result.Response.Status
				r.Body = result.Response.Body
				if result.Response.ID != "" {
					r.RequestID = result.Response.ID
				}
			}
			if _, err = b.Batches.RecordResult(ctx, r); err != nil {
				return err
			}
		}
		if err = scan.Err(); err != nil {
			return err
		}
	}
	if len(seen) != v.Total {
		return fmt.Errorf("batch worker returned %d results, expected %d", len(seen), v.Total)
	}
	return nil
}
