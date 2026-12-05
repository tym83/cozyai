package worker

import (
	"context"
	"crypto/x509"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DatabaseConfig accepts only explicit organization PostgreSQL URLs with verified
// TLS. No environment-based plaintext fallback or Unix-domain socket is allowed.
func DatabaseConfig(raw, ca []byte) (*pgxpool.Config, error) {
	dsn := strings.TrimSpace(string(raw))
	u, e := url.Parse(dsn)
	if e != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() == "" || u.Path == "" || u.Path == "/" || u.Fragment != "" || strings.ContainsAny(dsn, "\r\n\x00") || len(u.Query()["sslmode"]) != 1 || u.Query().Get("sslmode") != "verify-full" {
		return nil, ErrConfig
	}
	cfg, e := pgxpool.ParseConfig(dsn)
	if e != nil {
		return nil, ErrConfig
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, ErrConfig
	}
	tlsConfig := cfg.ConnConfig.TLSConfig
	if tlsConfig == nil || tlsConfig.InsecureSkipVerify || tlsConfig.ServerName == "" {
		return nil, ErrConfig
	}
	tlsConfig.RootCAs = roots
	for _, fallback := range cfg.ConnConfig.Fallbacks {
		if fallback.TLSConfig == nil || fallback.TLSConfig.InsecureSkipVerify || fallback.TLSConfig.ServerName == "" {
			return nil, ErrConfig
		}
		fallback.TLSConfig.RootCAs = roots
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnLifetime = time.Hour
	cfg.ConnConfig.ConnectTimeout = 10 * time.Second
	return cfg, nil
}

// OpenDatabase connects to the organization database with verified TLS.
func OpenDatabase(ctx context.Context, s Snapshot) (*pgxpool.Pool, error) {
	cfg, e := DatabaseConfig(s.Secrets["database-dsn"], s.Secrets["ca.crt"])
	if e != nil {
		return nil, ErrConfig
	}
	pool, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		return nil, ErrConfig
	}
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if e = pool.Ping(check); e != nil {
		pool.Close()
		return nil, ErrConfig
	}
	return pool, nil
}
