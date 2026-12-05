package contentlog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tym83/cozyai/internal/store"
)

// HTTPClient bounds transit calls and refuses credential-bearing redirects.
func HTTPClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Open opens the journal and configures its nonexportable transit keys.
func Open(ctx context.Context, dsnFile, baoURL, tokenFile string) (*Store, error) {
	if !strings.HasPrefix(baoURL, "https://") {
		return nil, errors.New("transit requires HTTPS")
	}
	dsn, err := os.ReadFile(dsnFile)
	if err != nil {
		return nil, operationError("content Open", err)
	}
	pool, err := pgxpool.New(ctx, strings.TrimSpace(string(dsn)))
	if err != nil {
		return nil, operationError("content Open", err)
	}
	if _, err = store.Migrate(ctx, pool, 0); err != nil && !errors.Is(err, store.ErrDatabaseAhead) {
		pool.Close()
		return nil, operationError("content Open", err)
	}
	return &Store{Pool: pool, Crypto: &Transit{URL: baoURL, TokenFile: tokenFile, Client: HTTPClient()}}, nil
}

// operationError preserves nil and wrapped-error identity while adding context.
func operationError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}
