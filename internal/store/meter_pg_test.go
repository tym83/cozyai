package store_test

import (
	"testing"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/store/pgtest"
	"github.com/tym83/cozyai/internal/store/storetest"
	"github.com/tym83/cozyai/internal/usage"
)

func TestMeterStorePostgres(t *testing.T) {
	storetest.RunMeterStore(t, func(t *testing.T) (store.MeterStore, func(...usage.TokenUsage)) {
		pool := pgtest.Pool(t)
		return &store.PGMeter{Pool: pool}, pgtest.InsertTokens(t, pool)
	})
}
