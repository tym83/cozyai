package ingestion

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/tym83/cozyai/internal/audit"
)

type ingestionAudit struct {
	sink     AuditSink
	job      Job
	aiSystem string
	sequence int
}

func (a *ingestionAudit) append(phase string) error {
	if a == nil || a.sink == nil {
		return ErrProcessing
	}
	// Names/paths/revisions may reveal sensitive source information. Persist only
	// an opaque identity and the attempt correlation, never source response data.
	resource := indexedDocument(a.job)
	result := "authorized"
	if phase == "failed" {
		result = "failed"
	}
	a.sequence++
	if operationErr := a.sink.Append(audit.Event{
		ID:   "ingestion/" + a.job.Attempt + "/" + strconv.Itoa(a.sequence),
		Time: time.Now().UTC().Format(time.RFC3339Nano), Source: "cozyai.workbench", Action: "ingestion." + phase,
		Actor: "service:workbench-ingest", Organization: a.job.Tenant, Resource: resource,
		Details: audit.Details{RequestID: a.job.Attempt, AISystem: a.aiSystem, Policy: a.job.KnowledgeUID, Result: result},
	}); operationErr != nil {
		return fmt.Errorf("audit: append: %w", operationErr)
	}
	return nil
}

// indexedDocument separates equal source-local paths in different connectors or
// recreated knowledge bases. Raw source paths never become index document IDs.
func indexedDocument(j Job) string {
	identity, _ := json.Marshal([]string{j.Tenant, j.KnowledgeUID, j.Source, j.Document})
	digest := sha256.Sum256(identity)
	return hex.EncodeToString(digest[:])
}
