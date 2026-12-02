package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/tym83/cozyai/internal/store"
	gwtest "github.com/tym83/cozyai/internal/store/storetest"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBatchUploadQueueAndIsolation(t *testing.T) {
	s, _, _ := setup(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	st := gwtest.NewBatches()
	q := gwtest.NewJobs()
	b := &BatchAPI{Files: st, Batches: st, Jobs: q, Router: s.Router, QueueID: "batchworker"}
	k := store.APIKey{Tenant: "tenant-a", ID: "key"}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("purpose", "batch")
	f, _ := mw.CreateFormFile("file", "input.jsonl")
	_, _ = f.Write([]byte("{\"custom_id\":\"one\",\"method\":\"POST\",\"url\":\"/v1/chat/completions\",\"body\":{\"model\":\"model\"}}\n"))
	mw.Close()
	r := httptest.NewRequest("POST", "/v1/files", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	b.Serve(w, r, k)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var file map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &file)
	input, _ := json.Marshal(map[string]any{"input_file_id": file["id"], "endpoint": "/v1/chat/completions", "completion_window": "24h"})
	w = httptest.NewRecorder()
	b.Serve(w, httptest.NewRequest("POST", "/v1/batches", bytes.NewReader(input)), k)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var batch map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &batch)
	id := batch["id"].(string)
	v, err := st.GetBatch(context.Background(), k.Tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.dispatch(context.Background(), v); err != nil {
		t.Fatal("handoff not idempotent", err)
	}
	queued, _, _ := q.QueueDepth(context.Background(), v.QueueID)
	if queued != 1 {
		t.Fatal(queued)
	}
	w = httptest.NewRecorder()
	b.Serve(w, httptest.NewRequest("GET", "/v1/files/"+file["id"].(string)+"/content", nil), store.APIKey{Tenant: "tenant-b"})
	if w.Code != 404 {
		t.Fatal("cross tenant file", w.Code)
	}
	job, err := q.Lease(context.Background(), v.QueueID, "worker", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Complete(context.Background(), v.QueueID, job.ID, "worker", store.JobCompleted, []byte(`{"output":"{\"custom_id\":\"one\",\"response\":{\"status_code\":200,\"body\":{}}}\n"}`), "", ""); err != nil {
		t.Fatal(err)
	}
	if err = b.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, err = st.GetBatch(context.Background(), k.Tenant, id)
	if err != nil || v.Status != store.BatchCompleted || v.OutputFileID == "" {
		t.Fatal(v, err)
	}
}
