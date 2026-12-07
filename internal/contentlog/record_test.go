package contentlog

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRecordRejectsInvalidIdentityBeforeStorage(t *testing.T) {
	for _, field := range []string{"empty-id", "invalid-id", "nil-id", "noncanonical-id", "phase", "action", "actor", "source"} {
		t.Run(field, func(t *testing.T) {
			r := Record{ID: "abcdef01-1234-4567-89ab-123456789abc", Phase: "history", Action: "saved", Actor: "alice", Source: "cozyai.workbench"}
			switch field {
			case "empty-id":
				r.ID = ""
			case "invalid-id":
				r.ID = "bad"
			case "nil-id":
				r.ID = uuid.Nil.String()
			case "noncanonical-id":
				r.ID = strings.ToUpper(r.ID)
			case "phase":
				r.Phase = ""
			case "action":
				r.Action = ""
			case "actor":
				r.Actor = ""
			case "source":
				r.Source = ""
			}
			s := &Store{} // Invalid metadata must never reach the absent database/crypto.
			if s.WriteRecord(t.Context(), System{UID: "u", Tenant: "t", Name: "s", Mode: "off"}, r) == nil {
				t.Fatal("invalid record accepted")
			}
		})
	}
}
