package history

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/workbench/rag"
	"github.com/tym83/cozyai/internal/workbench/service"
)

var _ service.AnswerRecorder = (*Journal)(nil)

func TestGeneratedAnswerSystemBindingAndCitations(t *testing.T) {
	for _, scenario := range []string{"saved", "off", "hashed", "wrong-system", "missing-system", "missing-kb", "missing-citation", "unknown-citation", "duplicate-citation", "changed-system", "source-revoked"} {
		t.Run(scenario, func(t *testing.T) {
			j, m, p, entry := fixture()
			system, _ := j.Policy(t.Context())
			j.Policy = func(context.Context) (contentlog.System, error) { return system, nil }
			input := rag.GeneratedAnswer{AISystem: system.Name, KnowledgeBase: entry.KnowledgeBase, Question: entry.Question, Answer: rag.Answer{Text: entry.Answer, Citations: []string{entry.References[0].ID}}, References: entry.References}
			switch scenario {
			case "off", "hashed":
				system.Mode = scenario
			case "wrong-system":
				input.AISystem = "other"
			case "missing-system":
				input.AISystem = ""
			case "missing-kb":
				input.KnowledgeBase = ""
			case "missing-citation":
				input.Answer.Citations = nil
			case "unknown-citation":
				input.Answer.Citations = []string{"unknown"}
			case "duplicate-citation":
				input.Answer.Citations = append(input.Answer.Citations, input.Answer.Citations[0])
			case "changed-system":
				m.afterWrite = func() { system.Name = "other" }
			case "source-revoked":
				j.Sources = sourceFunc(func(context.Context, rag.Principal, string, []rag.Reference, func() time.Time) error {
					return rag.ErrDenied
				})
			}
			id, err := j.RecordAnswer(t.Context(), p, input)
			if scenario != "saved" && scenario != "off" && scenario != "hashed" {
				if err == nil || id != "" {
					t.Fatal("invalid generation acknowledged")
				}
				if scenario != "changed-system" && len(m.writes) != 0 {
					t.Fatal("invalid generation persisted")
				}
				return
			}
			if err != nil || len(m.writes) != 1 {
				t.Fatal("generation not persisted", err)
			}
			if scenario == "off" {
				if id != "" || len(m.writes[0].Body) != 0 {
					t.Fatal("off mode retained content")
				}
				return
			}
			if scenario == "hashed" {
				denied(t, j, p, id, ErrDenied)
				return
			}
			input.Answer.Citations[0] = "caller-mutated"
			got, err := j.Read(t.Context(), p, id, "approval")
			entry.Citations = []string{entry.References[0].ID}
			if err != nil || !reflect.DeepEqual(got, entry) {
				t.Fatal("saved citations/provenance changed", err)
			}
		})
	}
}

func TestGeneratedAnswerRequiresConfiguredJournal(t *testing.T) {
	var j *Journal
	if id, err := j.RecordAnswer(t.Context(), rag.Principal{}, rag.GeneratedAnswer{}); id != "" || !errors.Is(err, ErrInvalid) {
		t.Fatal("unconfigured journal accepted generation")
	}
}
