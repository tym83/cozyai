package rag

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// CollectionConfig is immutable provisioning input. Changes to vector shape or
// replication require an explicitly migrated new collection, not silent edits.
type CollectionConfig struct {
	Dimensions       int
	Replicas         int
	WriteConsistency int
}

var (
	// ErrCollectionPending indicates that the required collection schema is not ready.
	ErrCollectionPending = errors.New("collection or ACL indexes are not ready")
	requiredIndexes      = []struct{ name, kind string }{
		{"tenant", keywordIndex}, {"knowledge_base", keywordIndex}, {"document", keywordIndex}, {"groups", keywordIndex}, {"acl_checked_at", "integer"},
	}
)

type collectionInfo struct {
	Result struct {
		Status string `json:"status"`
		Config struct {
			Params struct {
				Vectors struct {
					Size     int    `json:"size"`
					Distance string `json:"distance"`
				} `json:"vectors"`
				Replicas         int `json:"replication_factor"`
				WriteConsistency int `json:"write_consistency_factor"`
			} `json:"params"`
		} `json:"config"`
		Schema map[string]struct {
			Type string `json:"data_type"`
		} `json:"payload_schema"`
	} `json:"result"`
}

func (q Qdrant) collection(ctx context.Context) (collectionInfo, error) {
	var info collectionInfo
	path, err := q.path("")
	if err != nil {
		return info, err
	}
	err = q.Client.call(ctx, http.MethodGet, path, nil, &info)
	return info, err
}

func isStatus(err error, code int) bool {
	var status *HTTPStatusError
	return errors.As(err, &status) && status.Code == code
}

func validateCollection(info collectionInfo, want CollectionConfig) error {
	p := info.Result.Config.Params
	if p.Vectors.Size != want.Dimensions || p.Vectors.Distance != "Cosine" || p.Replicas != want.Replicas || p.WriteConsistency != want.WriteConsistency {
		return errors.New("existing collection configuration differs; migrate explicitly")
	}
	for _, index := range requiredIndexes {
		if field, ok := info.Result.Schema[index.name]; ok && field.Type != index.kind {
			return fmt.Errorf("incompatible payload index %s", index.name)
		}
	}
	return nil
}

// EnsureCollection provisions only missing resources, and never deletes data,
// drops an index or modifies an existing vector/replication configuration.
// Run with a writer credential in a separate Job, not the retrieval service.
func (q Qdrant) EnsureCollection(ctx context.Context, want CollectionConfig) error {
	if want.Dimensions < 1 || want.Dimensions > 65536 || want.Replicas < 3 || want.Replicas > 16 || want.WriteConsistency < 2 || want.WriteConsistency > want.Replicas {
		return errors.New("invalid collection dimensions or replication policy")
	}
	path, err := q.path("")
	if err != nil {
		return err
	}
	info, err := q.collection(ctx)
	if isStatus(err, 404) {
		body := map[string]any{"vectors": map[string]any{"size": want.Dimensions, "distance": "Cosine"}, "replication_factor": want.Replicas, "write_consistency_factor": want.WriteConsistency, "on_disk_payload": true}
		var created struct {
			Result bool `json:"result"`
		}
		err = q.Client.call(ctx, http.MethodPut, path, body, &created)
		// Concurrent initialization may create the same collection. Verify the
		// actual shape; do not mistake any other error for successful convergence.
		if err != nil && !isStatus(err, 409) {
			return err
		}
		if err == nil && !created.Result {
			return errors.New("collection creation was not acknowledged")
		}
		info, err = q.collection(ctx)
	}
	if err != nil {
		return err
	}
	if err = validateCollection(info, want); err != nil {
		return err
	}
	for _, index := range requiredIndexes {
		if _, exists := info.Result.Schema[index.name]; exists {
			continue
		}
		var result struct {
			Result struct {
				Status string `json:"status"`
			} `json:"result"`
		}
		err = q.Client.call(ctx, http.MethodPut, path+"/index?wait=true&ordering=strong", map[string]string{"field_name": index.name, "field_schema": index.kind}, &result)
		if err != nil {
			return err
		}
		if result.Result.Status != "completed" {
			return ErrCollectionPending
		}
	}
	// A successful PUT alone does not acknowledge observed schema/readiness.
	return q.CheckCollection(ctx, want)
}

// CheckCollection is safe with a read-only key and validates provisioning state.
func (q Qdrant) CheckCollection(ctx context.Context, want CollectionConfig) error {
	info, err := q.collection(ctx)
	if err != nil {
		return err
	}
	if err = validateCollection(info, want); err != nil {
		return err
	}
	if info.Result.Status != "green" {
		return ErrCollectionPending
	}
	for _, index := range requiredIndexes {
		if field, ok := info.Result.Schema[index.name]; !ok || field.Type != index.kind {
			return ErrCollectionPending
		}
	}
	return nil
}
