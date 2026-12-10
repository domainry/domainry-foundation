package workerscope

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	ormdialect "github.com/domainry/domainry-orm/dialect"
)

type capacityExecResult struct {
	rows int64
	err  error
}

type capacityDBTX struct {
	results    []capacityExecResult
	statements []string
}

func (database *capacityDBTX) ExecContext(_ context.Context, statement string, _ ...any) (sql.Result, error) {
	database.statements = append(database.statements, statement)
	if len(database.results) == 0 {
		return nil, errors.New("unexpected capacity SQL")
	}
	result := database.results[0]
	database.results = database.results[1:]
	return driver.RowsAffected(result.rows), result.err
}

func (*capacityDBTX) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, errors.New("unexpected capacity query")
}

func (*capacityDBTX) QueryRowContext(context.Context, string, ...any) *sql.Row { return &sql.Row{} }

func (*capacityDBTX) BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) {
	return nil, errors.New("unexpected capacity transaction")
}

func capacityStoreForTest(t *testing.T, database *capacityDBTX) *Store {
	t.Helper()
	renderer, err := ormdialect.New(ormdialect.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	return NewStore(database, renderer.WithSchema(""))
}

func TestLockCapacityUsesPortableConflictInsertBeforeRetryingUpdate(t *testing.T) {
	database := &capacityDBTX{results: []capacityExecResult{{rows: 0}, {rows: 1}, {rows: 1}}}
	store := capacityStoreForTest(t, database)
	identity := NewIdentity(OwnerAgentConversationCapacity, "runtime:tenant")
	if err := store.LockCapacity(t.Context(), database, identity, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if len(database.statements) != 3 {
		t.Fatalf("capacity statements=%d want=3", len(database.statements))
	}
	if !strings.Contains(database.statements[1], `ON CONFLICT ("owner", "scope_key") DO NOTHING`) {
		t.Fatalf("capacity insert is not conflict safe: %s", database.statements[1])
	}
}

func TestLockCapacityStopsAfterInsertSerializationFailure(t *testing.T) {
	serialization := errors.New("serialization failure")
	database := &capacityDBTX{results: []capacityExecResult{{rows: 0}, {err: serialization}}}
	store := capacityStoreForTest(t, database)
	err := store.LockCapacity(t.Context(), database, NewIdentity(OwnerAgentConversationCapacity, "runtime:tenant"), time.UnixMilli(1))
	if !errors.Is(err, serialization) {
		t.Fatalf("capacity insert error=%v", err)
	}
	if len(database.statements) != 2 {
		t.Fatalf("capacity store executed SQL after transaction-aborting error: %d statements", len(database.statements))
	}
}
