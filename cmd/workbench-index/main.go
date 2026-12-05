// Command workbench-index provisions a knowledge collection in a trusted Job.
// Its writer key is never required by the retrieval service.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tym83/cozyai/internal/workbench/rag"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	endpoint := flag.String("qdrant", "", "Organization Qdrant HTTPS endpoint")
	collection := flag.String("collection", "", "Immutable knowledge collection name")
	dimensions := flag.Int("dimensions", 0, "Embedding dimension")
	replicas := flag.Int("replicas", 3, "Shard replication factor")
	consistency := flag.Int("write-consistency", 2, "Required acknowledgements per write")
	keyPath := flag.String("api-key-file", "/etc/workbench/qdrant/api-key", "Mounted writer API key")
	certPath := flag.String("client-cert", "/etc/workbench/mtls/tls.crt", "mTLS client certificate")
	certKeyPath := flag.String("client-key", "/etc/workbench/mtls/tls.key", "mTLS client private key")
	flag.Parse()
	material, err := os.ReadFile(*keyPath)
	if err != nil {
		return errors.New("qdrant writer key unavailable")
	}
	key := strings.TrimSpace(string(material))
	if key == "" {
		return errors.New("qdrant writer key is empty")
	}
	certificate, err := tls.LoadX509KeyPair(*certPath, *certKeyPath)
	if err != nil {
		return errors.New("mTLS credentials unavailable")
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return errors.New("default HTTP transport unavailable")
	}
	transport := base.Clone()
	defer transport.CloseIdleConnections()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}
	q := rag.Qdrant{Collection: *collection, Client: rag.JSONClient{BaseURL: *endpoint, APIKey: key, Transport: transport}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if operationErr := q.EnsureCollection(ctx, rag.CollectionConfig{Dimensions: *dimensions, Replicas: *replicas, WriteConsistency: *consistency}); operationErr != nil {
		return fmt.Errorf("workbench-index: ensure collection: %w", operationErr)
	}
	return nil
}
