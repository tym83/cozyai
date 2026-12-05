package rag

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCollectionProvisioning(t *testing.T) {
	for _, scenario := range []string{"new", "existing", "conflict", "wrong-dimension", "wrong-index", "unavailable", "unacknowledged", "pending-index", "red"} {
		t.Run(scenario, func(t *testing.T) {
			exists := scenario != "new" && scenario != "conflict" && scenario != "unacknowledged"
			schema := map[string]any{}
			puts := 0
			if scenario == "existing" {
				for _, index := range requiredIndexes {
					schema[index.name] = map[string]string{"data_type": index.kind}
				}
			}
			if scenario == "wrong-index" {
				schema["groups"] = map[string]string{"data_type": "text"}
			}
			dimensions := 2
			if scenario == "wrong-dimension" {
				dimensions = 3
			}
			status := "green"
			if scenario == "red" {
				status = "red"
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("api-key") != "writer" {
					t.Error("writer credential missing")
				}
				if r.Method == http.MethodGet {
					if scenario == "unavailable" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if !exists {
						w.WriteHeader(http.StatusNotFound)
						return
					}

					_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"status": status, "config": map[string]any{"params": map[string]any{"vectors": map[string]any{"size": dimensions, "distance": "Cosine"}, "replication_factor": 3, "write_consistency_factor": 2}}, "payload_schema": schema}})
					return
				}
				if r.Method != http.MethodPut {
					t.Fatal("destructive method", r.Method)
				}
				puts++
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if r.URL.Path == "/collections/kb" {
					exists = true
					if body["replication_factor"] != float64(3) || body["write_consistency_factor"] != float64(2) {
						t.Error("weak replication")
					}
					if scenario == "conflict" {
						w.WriteHeader(http.StatusConflict)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"result": scenario != "unacknowledged"})
					return
				}
				if r.URL.Path != "/collections/kb/index" || r.URL.Query().Get("wait") != "true" {
					t.Error(r.URL.String())
				}
				if scenario == "pending-index" {
					_, _ = w.Write([]byte(`{"result":{"status":"acknowledged"}}`))
					return
				}
				schema[body["field_name"].(string)] = map[string]any{"data_type": body["field_schema"]}
				_, _ = w.Write([]byte(`{"result":{"status":"completed"}}`))
			}))
			defer server.Close()
			q := Qdrant{Collection: "kb", Client: JSONClient{BaseURL: server.URL, APIKey: "writer", Transport: server.Client().Transport}}
			want := CollectionConfig{Dimensions: 2, Replicas: 3, WriteConsistency: 2}
			err := q.EnsureCollection(t.Context(), want)
			success := scenario == "new" || scenario == "existing" || scenario == "conflict"
			if (err == nil) != success {
				t.Fatalf("err=%v", err)
			}
			if scenario == "wrong-index" || scenario == "wrong-dimension" || scenario == "unavailable" {
				if puts != 0 {
					t.Fatal("wrote after validation/read failure")
				}
			}
			if success {
				previous := puts
				if err = q.EnsureCollection(t.Context(), want); err != nil {
					t.Fatal(err)
				}
				if puts != previous {
					t.Fatal("repeat provisioning mutated collection")
				}
			}
		})
	}
}

func TestInvalidCollectionPolicyMakesNoCalls(t *testing.T) {
	q := Qdrant{Collection: "kb", Client: JSONClient{BaseURL: "https://never.invalid"}}
	for _, c := range []CollectionConfig{{0, 3, 2}, {2, 1, 1}, {2, 3, 4}, {65537, 3, 2}, {2, 3, 1}} {
		if err := q.EnsureCollection(t.Context(), c); err == nil || err.Error() != "invalid collection dimensions or replication policy" {
			t.Fatal(err)
		}
	}
}
