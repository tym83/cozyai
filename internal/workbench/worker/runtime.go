package worker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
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

var errSynchronizationPending = errors.New("source synchronization pending")

type sourceCredentials struct {
	Reader connectors.Credential            `json:"reader"`
	Groups map[string]connectors.Credential `json:"groups"`
}

type sourceClient interface {
	ingestion.Source
	ingestion.Discoverer
	Close()
}

// Runtime runs discovery, processing and cleanup for one knowledge base.
type Runtime struct {
	Health   *Progress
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
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, nil, ErrConfig
	}
	source := base.Clone()
	source.Proxy = nil
	source.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	source.ResponseHeaderTimeout = 15 * time.Second
	upstream := source.Clone()
	upstream.TLSClientConfig = source.TLSClientConfig.Clone()
	upstream.TLSClientConfig.Certificates = []tls.Certificate{cert}
	return source, upstream, nil
}

func (s Snapshot) sources(transport *http.Transport) (map[string]sourceClient, error) {
	out := map[string]sourceClient{}
	for _, source := range s.Config.Sources {
		var credentials sourceCredentials
		if decodeStrict(s.Secrets["source-"+source.Name+".json"], &credentials) != nil {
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
		var c sourceClient
		var e error
		switch source.Kind {
		case "s3", "upload":
			c, e = connectors.NewS3(connectors.S3Config{Endpoint: source.Endpoint, Region: source.Region, Bucket: source.Bucket, Prefix: source.Prefix, Tenant: s.Config.Tenant, KnowledgeBase: s.Config.KnowledgeName, Reader: credentials.Reader, Groups: groups}, transport)
		case "confluence":
			c, e = connectors.NewConfluence(connectors.ConfluenceConfig{Endpoint: source.Endpoint, SpaceID: source.SpaceID, Tenant: s.Config.Tenant, KnowledgeBase: s.Config.KnowledgeName, Reader: credentials.Reader, Groups: groups}, transport)
		case "sharepoint":
			c, e = connectors.NewSharePoint(connectors.SharePointConfig{Endpoint: source.Endpoint, ListID: source.ListID, Tenant: s.Config.Tenant, KnowledgeBase: s.Config.KnowledgeName, Reader: credentials.Reader, Groups: groups}, transport)
		default:
			return nil, ErrConfig
		}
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
	defer closeSources(sources)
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
	current := r.currentRevision
	sandbox, err := r.parserRuntime(ctx)
	if err != nil {
		return err
	}
	binding := ingestion.Binding{
		Revision: s.Revision, AISystem: c.AISystem, KnowledgeName: c.KnowledgeName, ChunkCharacters: c.ChunkCharacters,
		Parser:   sandbox,
		Embedder: rag.Gateway{Client: rag.JSONClient{BaseURL: c.GatewayURL, Token: gatewayToken, Tenant: c.Tenant, Transport: upstream}, EmbeddingModel: c.EmbeddingModel, Dimensions: c.Dimensions}, Index: index,
	}
	processor := ingestion.Processor{Tenant: c.Tenant, Queue: queue, Audit: r.Audit, Resolve: r.resolveBinding(sources, binding)}
	reaper := ingestion.Reaper{Tenant: c.Tenant, KnowledgeUID: c.KnowledgeUID, Resolver: r.Resolver, Leases: queue}

	tasks := []task{
		{name: "processing", interval: time.Second, run: func(ctx context.Context) error {
			_, err := processor.Once(ctx)
			if operationErr := err; operationErr != nil {
				return fmt.Errorf("runtime: once: %w", operationErr)
			}
			return nil
		}},
		{name: "cleanup", interval: time.Minute, run: func(ctx context.Context) error {
			if current() != nil {
				return ErrConfig
			}
			_, err := reaper.Once(ctx, time.Now().UTC())
			if operationErr := err; operationErr != nil {
				return fmt.Errorf("runtime: once: %w", operationErr)
			}
			return nil
		}},
	}
	if c.ParserBroker {
		tasks = tasks[:1]
	}
	tasks = append(tasks, r.inventoryTasks(sources, queue, current)...)
	tasks = append(tasks, synchronizationTask(queue, s))
	return runTasks(ctx, current, r.Diagnostic, r.Health, tasks)
}

type task struct {
	name     string
	interval time.Duration
	run      func(context.Context) error
}

func runTasks(ctx context.Context, current func() error, diagnostic func(string), health *Progress, tasks []task) error {
	if current() != nil {
		return ErrConfig
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	health.start(tasks, time.Now())
	defer func() { health.stop(); cancel(); wg.Wait() }()
	for index, work := range tasks {
		wg.Go(func() {
			for ctx.Err() == nil {
				health.begin(index, time.Now())
				taskCtx, stopTask := context.WithTimeout(ctx, taskDeadline)
				err := work.run(taskCtx)
				stopTask()
				health.finish(index, time.Now(), err)
				if err != nil && !errors.Is(err, errSynchronizationPending) && diagnostic != nil {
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
		health.beat(time.Now())
		if !pause(ctx, time.Second) {
			break
		}
	}
	if operationErr := ctx.Err(); operationErr != nil {
		return fmt.Errorf("runtime: err: %w", operationErr)
	}
	return nil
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

func (r Runtime) currentRevision() error {
	next, e := r.Current()
	if e != nil || next.Revision != r.Snapshot.Revision {
		return ErrConfig
	}
	return nil
}

func (r Runtime) resolveBinding(sources map[string]sourceClient, binding ingestion.Binding) func(context.Context, ingestion.Job) (ingestion.Binding, error) {
	return func(_ context.Context, j ingestion.Job) (ingestion.Binding, error) {
		if j.Tenant != r.Snapshot.Config.Tenant || j.KnowledgeUID != r.Snapshot.Config.KnowledgeUID || r.currentRevision() != nil {
			return ingestion.Binding{}, ErrConfig
		}
		source, ok := sources[j.Source]
		if !ok {
			return ingestion.Binding{}, ErrConfig
		}
		b := binding
		b.Source = source
		return b, nil
	}
}

func closeSources(sources map[string]sourceClient) {
	for _, source := range sources {
		source.Close()
	}
}

func (r Runtime) parserRuntime(ctx context.Context) (ingestion.KubernetesParser, error) {
	c := r.Snapshot.Config
	sandbox := ingestion.KubernetesParser{Resolver: r.Resolver, Config: parser.Config{Tenant: c.Tenant, KnowledgeUID: c.KnowledgeUID, Image: c.ParserImage, RuntimeClass: c.RuntimeClass, EncryptedStorageClass: c.EncryptedStorageClass}}
	if !c.ParserBroker {
		return sandbox, nil
	}
	cluster, err := r.Resolver.Resolve(ctx, c.Tenant)
	if err != nil || cluster == nil || cluster.Client == nil || cluster.Kind != workload.KindAppCluster || cluster.TenantNamespace != c.Tenant {
		return sandbox, ErrConfig
	}
	sandbox.Access = parser.LeaseAccess{Client: cluster.Client}
	return sandbox, nil
}

func (r Runtime) inventoryTasks(sources map[string]sourceClient, queue ingestion.Queue, current func() error) []task {
	c := r.Snapshot.Config
	s := r.Snapshot
	var tasks []task
	// Independent bounded source loops prevent a slow source from starving others.
	for _, source := range c.Sources {
		name := source.Name
		inventory := ingestion.Inventory{Audit: r.Audit, Tenant: c.Tenant, KnowledgeUID: c.KnowledgeUID, Source: name, Store: queue, Resolve: func(context.Context) (ingestion.InventoryBinding, error) {
			if e := current(); e != nil {
				return ingestion.InventoryBinding{}, e
			}
			return ingestion.InventoryBinding{AISystem: c.AISystem, Revision: s.Revision, IntervalSeconds: c.SyncSeconds, Source: sources[name]}, nil
		}}
		tasks = append(tasks, task{name: "discovery", interval: time.Second, run: func(ctx context.Context) error {
			_, err := inventory.Once(ctx)
			if operationErr := err; operationErr != nil {
				return fmt.Errorf("runtime: once: %w", operationErr)
			}
			return nil
		}})
	}
	return tasks
}

// Inventory completion alone cannot assert indexing completion. This independent
// bounded database check also fails closed on configuration or credential changes.
func synchronizationTask(queue ingestion.Queue, snapshot Snapshot) task {
	sources := make([]string, 0, len(snapshot.Config.Sources))
	for _, source := range snapshot.Config.Sources {
		sources = append(sources, source.Name)
	}
	return task{name: "synchronization", interval: time.Second, run: func(ctx context.Context) error {
		ready, err := queue.Synchronized(ctx, snapshot.Revision, sources)
		if err != nil {
			return fmt.Errorf("worker: synchronization progress: %w", err)
		}
		if !ready {
			return errSynchronizationPending
		}
		return nil
	}}
}
