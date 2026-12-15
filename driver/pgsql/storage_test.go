package pgsql

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kelindar/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		selection map[string][]string
		clause    string
		args      []any
	}{
		{"nil", nil, "tenant = ?", []any{"acme"}},
		{"empty", map[string][]string{}, "tenant = ? AND 1 = 0", []any{"acme"}},
		{"empty IDs", map[string][]string{"ns": {}}, "tenant = ? AND 1 = 0", []any{"acme"}},
		{"namespace", map[string][]string{"ns": nil}, "tenant = ? AND ((namespace = ?))", []any{"acme", "ns"}},
		{"exact", map[string][]string{"ns'": {"a", "a", "b'"}}, "tenant = ? AND ((namespace = ? AND id IN (?,?,?)))", []any{"acme", "ns'", "a", "a", "b'"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			where, args := queryWhere(storage.Query{Tenant: "acme", Selection: tc.selection})
			assert.Equal(t, tc.clause, strings.Join(where, " AND "))
			assert.Equal(t, tc.args, args)
		})
	}
	where, args := queryWhere(storage.Query{
		Tenant: "acme", Selection: map[string][]string{"whole": nil, "shared": {"id"}},
		Namespaces: []string{"shared"}, IDs: []string{"id"}, Filters: map[string][]string{"name": {"A"}},
	})
	assert.Len(t, where, 5)
	assert.True(t, strings.HasPrefix(where[2], "((") && strings.HasSuffix(where[2], "))"))
	assert.Contains(t, where[2], " OR ")
	assert.Equal(t, strings.Count(strings.Join(where, " AND "), "?"), len(args))
	assert.ElementsMatch(t, []any{"acme", "id", "whole", "shared", "id", "shared", "name", "A"}, args)
}

func TestUpdateVersion(t *testing.T) {
	dsn := os.Getenv("STORAGE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set STORAGE_TEST_POSTGRES_DSN to a PostgreSQL test database")
	}
	ctx := t.Context()
	registry := storage.NewRegistry()
	storage.MustRegister[*convertRecord](registry)
	db, err := Open(dsn, registry)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	record, err := storage.Create(ctx, db, func(record *convertRecord) error {
		record.Name = "Original"
		return nil
	}, "acme", "default")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := storage.Delete[*convertRecord](context.Background(), db, record.URN())
		assert.NoError(t, err)
	})

	// Model a record written before the wall clock moved backwards.
	version := time.Now().Add(time.Hour).UnixNano()
	backend := db.(*rds)
	_, err = backend.db.ExecContext(ctx, `UPDATE convert_record SET updated_at = ? WHERE id = ?`, version, record.ID)
	require.NoError(t, err)
	first, err := storage.Fetch[*convertRecord](ctx, db, record.URN())
	require.NoError(t, err)
	stale, err := storage.Fetch[*convertRecord](ctx, db, record.URN())
	require.NoError(t, err)

	first.Name = "Winning edit"
	saved, err := storage.Update(ctx, db, first)
	require.NoError(t, err)
	assert.Equal(t, version+1, saved.UpdatedAt)
	stale.Name = "Stale edit"
	_, err = storage.Update(ctx, db, stale)
	require.ErrorIs(t, err, storage.ErrConflict)

	stored, err := storage.Fetch[*convertRecord](ctx, db, record.URN())
	require.NoError(t, err)
	assert.Equal(t, "Winning edit", stored.Name)
	assert.Equal(t, saved.UpdatedAt, stored.UpdatedAt)
	var eventTime int64
	require.NoError(t, backend.db.QueryRowContext(ctx,
		`SELECT created_at FROM change_log WHERE urn = ? ORDER BY seq DESC LIMIT 1`, record.URN().String()).Scan(&eventTime))
	assert.Less(t, eventTime, version)
}

func TestStorageGuards(t *testing.T) {
	if _, err := New(nil, nil); err == nil {
		t.Fatal("nil database accepted")
	}
	store := &rds{}
	if _, err := store.Upload(context.Background(), storage.URN{}, "", nil); err == nil {
		t.Fatal("raw upload accepted")
	}
	if got := queryOrder("-updatedAt"); got != "updated_at DESC" {
		t.Fatalf("queryOrder = %q", got)
	}
	if got := queryOrder("+name"); got == "" {
		t.Fatal("ascending query order is empty")
	}
	if got := queryOrder(""); got != "" {
		t.Fatalf("empty query order = %q", got)
	}
	where, args := queryWhere(storage.Query{Tenant: "acme", IDs: []string{"one"}, States: []string{"active"}, Indexes: []string{"main"}, Filters: map[string][]string{"name": {"x"}}})
	if len(where) == 0 || len(args) == 0 {
		t.Fatal("queryWhere produced no clauses")
	}
	if got, _ := queryFilterByJSON("", []string{"x"}); got != "" {
		t.Fatal("empty filter path produced a clause")
	}
	if got, _ := queryFilterByJSON("name", nil); got != "" {
		t.Fatal("empty filter values produced a clause")
	}
	if clause, args := queryFilterByJSON("tenant", []string{"acme"}); clause == "" || len(args) != 1 {
		t.Fatalf("tenant filter = %q, %v", clause, args)
	}
	if clause, args := matchLikeClause("data::text", "a% b_"); clause == "" || len(args) != 2 {
		t.Fatalf("match clause = %q, %v", clause, args)
	}
	if clause, _ := matchLikeClause("data::text", " "); clause != "" {
		t.Fatal("blank match produced a clause")
	}
	if got := escapeLike(`a%b_c\d`); got != `a\%b\_c\\d` {
		t.Fatalf("escapeLike = %q", got)
	}
}

func TestMatchLikeClause(t *testing.T) {
	clause, args := matchLikeClause("data::text", "secret")
	assert.Equal(t, "data::text ILIKE ? ESCAPE '\\'", clause)
	assert.Equal(t, []any{"%secret%"}, args)
}

type uniqueRecord struct {
	storage.Meta `kind:"unique_record" json:",inline"`
	Key          string `json:"key"`
}

func (r *uniqueRecord) Unique() string { return r.Key }

func TestUnique(t *testing.T) {
	ctx := t.Context()
	registry := storage.NewRegistry()
	storage.MustRegister[*uniqueRecord](registry)
	dsn := os.Getenv("STORAGE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set STORAGE_TEST_POSTGRES_DSN to a PostgreSQL test database")
	}
	db, openErr := Open(dsn, registry)
	require.NoError(t, openErr)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })

	insert := func(tenant string) *uniqueRecord {
		v, err := storage.New[*uniqueRecord](tenant, "default")
		require.NoError(t, err)
		v, err = storage.Insert(ctx, db, v)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := db.Delete(context.Background(), v.URN())
			if !storage.IsNotFound(err) {
				assert.NoError(t, err)
			}
		})
		return v
	}
	a, b := insert("acme"), insert("other")
	a.Key = a.ID
	a, err := storage.Update(ctx, db, a)
	require.NoError(t, err)
	_, err = storage.Insert(ctx, db, a)
	assert.ErrorIs(t, err, storage.ErrConflict)

	duplicate, err := storage.New[*uniqueRecord]("other", "default")
	require.NoError(t, err)
	duplicate.Key = a.Key
	_, err = storage.Insert(ctx, db, duplicate)
	assert.ErrorIs(t, err, storage.ErrUnique)
	assert.NotErrorIs(t, err, storage.ErrConflict)

	attempts := 0
	_, err = storage.Patch(ctx, db, b.URN(), func(v *uniqueRecord) error {
		attempts++
		v.Key = a.Key
		return nil
	})
	assert.ErrorIs(t, err, storage.ErrUnique)
	assert.Equal(t, 1, attempts)

	stale := *a
	a.Key = b.ID
	a, err = storage.Update(ctx, db, a)
	require.NoError(t, err)
	b.Key = stale.Key
	b, err = storage.Update(ctx, db, b)
	require.NoError(t, err)
	_, err = storage.DeleteIf(ctx, db, &stale)
	assert.ErrorIs(t, err, storage.ErrConflict)

	a.Key = "unsaved"
	deleted, err := storage.DeleteIf(ctx, db, a)
	require.NoError(t, err)
	assert.Equal(t, b.ID, deleted.Key)
	_, err = storage.DeleteIf(ctx, db, a)
	assert.ErrorIs(t, err, storage.ErrNotFound)
	b.Key = deleted.Key
	_, err = storage.Update(ctx, db, b)
	assert.NoError(t, err)
}
