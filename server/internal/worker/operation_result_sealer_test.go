package worker

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	storepostgres "morde/server/internal/store/postgres"
)

func newTestOperationResultStore(t testing.TB, pool *pgxpool.Pool) *storepostgres.Store {
	t.Helper()
	store := storepostgres.New(pool)
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatalf("initialize operation result test sealer: %v", err)
	}
	if err := store.SetOperationResultSealer(sealer); err != nil {
		t.Fatalf("configure operation result test sealer: %v", err)
	}
	if err := store.EnsureOperationResultSealerIdentity(context.Background()); err != nil {
		t.Fatalf("verify operation result test sealer: %v", err)
	}
	return store
}
