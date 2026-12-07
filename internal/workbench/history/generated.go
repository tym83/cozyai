package history

import (
	"context"

	"github.com/tym83/cozyai/internal/contentlog"
	"github.com/tym83/cozyai/internal/workbench/rag"
)

// RecordAnswer implements the RAG service's trusted answer recorder. It binds
// every policy read to the AI system selected by provider-owned knowledge config.
// The returned ID identifies a record; it grants no permission to read it.
func (j *Journal) RecordAnswer(ctx context.Context, p rag.Principal, answer rag.GeneratedAnswer) (string, error) {
	if j == nil || j.Policy == nil || answer.AISystem == "" || answer.KnowledgeBase == "" || len(answer.Answer.Citations) == 0 {
		return "", ErrInvalid
	}
	bound := *j
	bound.Policy = func(ctx context.Context) (contentlog.System, error) {
		system, err := j.Policy(ctx)
		if err != nil || system.Name != answer.AISystem {
			return contentlog.System{}, ErrUnavailable
		}
		return system, nil
	}
	receipt, err := bound.Save(ctx, p, Entry{Question: answer.Question, Answer: answer.Answer.Text, Citations: answer.Answer.Citations, KnowledgeBase: answer.KnowledgeBase, References: answer.References})
	if err != nil {
		return "", err
	}
	return receipt.ID, nil
}
