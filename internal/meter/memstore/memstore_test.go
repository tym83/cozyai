package memstore

import (
	"testing"

	"github.com/tym83/cozyai/internal/store"
	"github.com/tym83/cozyai/internal/store/storetest"
	"github.com/tym83/cozyai/internal/usage"
)

func TestMeterStoreContract(t *testing.T) {
	storetest.RunMeterStore(t, func(t *testing.T) (store.MeterStore, func(...usage.TokenUsage)) {
		s := New(nil)
		return s, s.InsertTokens
	})
}
