package worker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tym83/cozyai/internal/workbench/connectors"
	"github.com/tym83/cozyai/internal/workbench/ingestion"
	"github.com/tym83/cozyai/internal/workbench/parser"
	"github.com/tym83/cozyai/internal/workbench/rag"
	"github.com/tym83/cozyai/internal/workload"
)

type sourceCredentials struct {
	Reader connectors.Credential            `json:"reader"`
	Groups map[string]connectors.Credential `json:"groups"`
}

type Runtime struct {
	Snapshot Snapshot
	Pool     *pgxpool.Pool
	Resolver workload.ClusterResolver
	Audit    ingestion.AuditSink
	Current  func() (Snapshot, error)
	// Diagnostic receives only a fixed stage label, never an underlying error.
	Diagnostic func(string)
}

func token(b []byte) (string, error) {
	s := strings.TrimSpace(string(b))
	if len(s) == 0 || len(s) > 8192 || strings.ContainsAny(s, "\r\n\x00") {
		return "", ErrConfig
	}
	return s, nil
}

func (s Snapshot) transports() (*http.Transport, *http.Transport, error) {
	roots, e := x509.SystemCertPool()
	if e != nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(s.Secrets["ca.crt"]) {
		return nil, nil, ErrConfig
	}
	cert, e := tls.X509KeyPair(s.Secrets["tls.crt"], s.Secrets["tls.key"])
	if e != nil {
		return nil, nil, ErrConfig
	}
	source := http.DefaultTransport.(*http.Transport).Clone()
	source.Proxy = nil
	source.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	source.ResponseHeaderTimeout = 15 * time.Second
	upstream := source.Clone()
	upstream.TLSClientConfig = source.TLSClientConfig.Clone()
	upstream.TLSClientConfig.Certificates = []tls.Certificate{cert}
	return source, upstream, nil
}

func (s Snapshot) sources(transport *http.Transport) (map[string]*connectors.S3, error) {
	out := map[string]*connectors.S3{}
	for _, source := range s.Config.Sources {
		var credentials sourceCredentials
		if decode(s.Secrets["source-"+source.Name+".json"], &credentials) != nil {
			return nil, ErrConfig
		}
		// Secret contents cannot add groups beyond the provider-approved projection.
		if len(credentials.Groups) != len(source.Groups) {
			return nil, ErrConfig
		}
		groups := map[string]connectors.Credential{}
		for _, g := range source.Groups {
			cred, ok := credentials.Groups[g]
			if !ok {
				return nil, ErrConfig
			}
			groups[g] = cred
		}
		c, e := connectors.NewS3(connectors.S3Config{Endpoint: source.Endpoint, Region: source.Region, Bucket: source.Bucket, Prefix: source.Prefix, Tenant: s.Config.Tenant, KnowledgeBase: s.Config.KnowledgeName, Reader: credentials.Reader, Groups: groups}, transport)
		if e != nil {
			return nil, ErrConfig
		}
		out[source.Name] = c
	}
	return out, nil
}

// Run starts discovery, one bounded processor and orphan cleanup. All loops stop
// on configuration/credential rotation; the pod must restart with fresh clients.
// Runtime never marks a knowledge base Ready based on inventory alone.
func (r Runtime) Run(ctx context.Context) error {
	if r.Pool == nil || r.Resolver == nil || r.Audit == nil || r.Current == nil || r.Snapshot.Revision == "" {
		return ErrConfig
	}
	s := r.Snapshot
	c := s.Config
	sourceTransport, upstream, e := s.transports()
	if e != nil {
		return ErrConfig
	}
	defer sourceTransport.CloseIdleConnections()
	defer upstream.CloseIdleConnections()
	sources, e := s.sources(sourceTransport)
	if e != nil {
		return ErrConfig
	}
	defer func() {
		for _, source := range sources {
			source.Close()
		}
	}()
	gatewayToken, e := token(s.Secrets["gateway-token"])
	if e != nil {
		return e
	}
	qdrantKey, e := token(s.Secrets["qdrant-key"])
	if e != nil {
		return e
	}
	index := rag.Qdrant{Client: rag.JSONClient{BaseURL: c.QdrantURL, APIKey: qdrantKey, Transport: upstream}, Collection: c.Collection}
	if e = index.CheckCollection(ctx, rag.CollectionConfig{Dimensions: c.Dimensions, Replicas: 3, WriteConsistency: 2}); e != nil {
		return errors.New("ingestion index unavailable")
	}
	queue := ingestion.Queue{Pool: r.Pool, Tenant: c.Tenant, KnowledgeUID: c.KnowledgeUID}
	current := func() error {
		next, e := r.Current()
		if e != nil || next.Revision != s.Revision {
			return ErrConfig
		}
		return nil
	}
	binding := ingestion.Binding{Revision: s.Revision, AISystem: c.AISystem, KnowledgeName: c.KnowledgeName, ChunkCharacters: c.ChunkCharacters,
		Parser:   ingestion.KubernetesParser{Resolver: r.Resolver, Config: parser.Config{Tenant: c.Tenant, KnowledgeUID: c.KnowledgeUID, Image: c.ParserImage, RuntimeClass: c.RuntimeClass, EncryptedStorageClass: c.EncryptedStorageClass}},
		Embedder: rag.Gateway{Client: rag.JSONClient{BaseURL: c.GatewayURL, Token: gatewayToken, Tenant: c.Tenant, Transport: upstream}, EmbeddingModel: c.EmbeddingModel, Dimensions: c.Dimensions}, Index: index}
	processor := ingestion.Processor{Tenant: c.Tenant, Queue: queue, Audit: r.Audit, Resolve: func(_ context.Context, j ingestion.Job) (ingestion.Binding, error) {
		if j.Tenant != c.Tenant || j.KnowledgeUID != c.KnowledgeUID || current() != nil {
			return ingestion.Binding{}, ErrConfig
		}
		source, ok := sources[j.Source]
		if !ok {
			return ingestion.Binding{}, ErrConfig
		}
		b := binding
		b.Source = source
		return b, nil
	}}
	reaper := ingestion.Reaper{Tenant: c.Tenant, KnowledgeUID: c.KnowledgeUID, Resolver: r.Resolver, Leases: queue}

	tasks := []task{
		{name: "processing", interval: time.Second, run: func(ctx context.Context) error { _, err := processor.Once(ctx); return err }},
		{name: "cleanup", interval: time.Minute, run: func(ctx context.Context) error {
			if current() != nil {
				return ErrConfig
			}
			_, err := reaper.Once(ctx, time.Now().UTC())
			return err
		}},
	}
	// Independent bounded source loops prevent a slow source from starving others.
	for _, source := range c.Sources {
		name := source.Name
		inventory := ingestion.Inventory{Audit: r.Audit, Tenant: c.Tenant, KnowledgeUID: c.KnowledgeUID, Source: name, Store: queue, Resolve: func(context.Context) (ingestion.InventoryBinding, error) {
			if e := current(); e != nil {
				return ingestion.InventoryBinding{}, e
			}
			return ingestion.InventoryBinding{AISystem: c.AISystem, Revision: s.Revision, IntervalSeconds: c.SyncSeconds, Source: sources[name]}, nil
		}}
		tasks = append(tasks, task{name: "discovery", interval: time.Second, run: func(ctx context.Context) error { _, err := inventory.Once(ctx); return err }})
	}
	return runTasks(ctx, current, r.Diagnostic, tasks)
}

type task struct {
	name     string
	interval time.Duration
	run      func(context.Context) error
}

func runTasks(ctx context.Context, current func() error, diagnostic func(string), tasks []task) error {
	if current() != nil {
		return ErrConfig
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	for _, work := range tasks {
		wg.Go(func() {
			for ctx.Err() == nil {
				if err := work.run(ctx); err != nil && diagnostic != nil {
					diagnostic(work.name)
				}
				if !pause(ctx, work.interval) {
					return
				}
			}
		})
	}
	for ctx.Err() == nil {
		if current() != nil {
			return ErrConfig
		}
		if !pause(ctx, time.Second) {
			break
		}
	}
	return ctx.Err()
}

func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
