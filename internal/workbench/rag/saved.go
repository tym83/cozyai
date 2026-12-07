package rag

// GeneratedAnswer is assembled by the trusted generation pipeline, never decoded
// from a browser request. References include every input, including uncited ones.
type GeneratedAnswer struct {
	AISystem      string
	KnowledgeBase string
	Question      string
	Answer        Answer
	References    []Reference
}
