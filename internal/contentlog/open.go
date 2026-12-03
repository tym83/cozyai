package contentlog

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tym83/cozyai/internal/store"
)

func HTTPClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func Open(ctx context.Context, dsnFile, baoURL, tokenFile string) (*Store, error) {
	if !strings.HasPrefix(baoURL, "https://") {
		return nil, errors.New("transit requires HTTPS")
	}
	dsn, err := os.ReadFile(dsnFile)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, strings.TrimSpace(string(dsn)))
	if err != nil {
		return nil, err
	}
	if _, err = store.Migrate(ctx, pool, 0); err != nil && !errors.Is(err, store.ErrDatabaseAhead) {
		pool.Close()
		return nil, err
	}
	return &Store{Pool: pool, Crypto: &Transit{URL: baoURL, TokenFile: tokenFile, Client: HTTPClient()}}, nil
}
