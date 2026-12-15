package unique_test

import (
	"path/filepath"
	"testing"

	"github.com/kelindar/storage"
	"github.com/kelindar/storage/driver/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type uniqueRecord struct {
	storage.Meta `kind:"unique_record" json:",inline"`
	Key          string `json:"key"`
}

func (r *uniqueRecord) Unique() string { return r.Key }

type legacyUniqueRecord uniqueRecord

func TestUniqueMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unique.db")
	registry := storage.NewRegistry()
	storage.MustRegister[*legacyUniqueRecord](registry)
	legacy, err := sqlite.Open(path, registry)
	require.NoError(t, err)
	_, err = storage.Create(t.Context(), legacy, func(v *legacyUniqueRecord) error {
		v.Key = "reserved"
		return nil
	}, "acme", "default")
	require.NoError(t, err)
	require.NoError(t, legacy.Close())

	registry = storage.NewRegistry()
	storage.MustRegister[*uniqueRecord](registry)
	db, err := sqlite.Open(path, registry)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	_, err = storage.Create(t.Context(), db, func(v *uniqueRecord) error {
		v.Key = "reserved"
		return nil
	}, "other", "default")
	assert.ErrorIs(t, err, storage.ErrUnique)
}

func TestDuplicateMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "duplicates.db")
	registry := storage.NewRegistry()
	storage.MustRegister[*legacyUniqueRecord](registry)
	db, err := sqlite.Open(path, registry)
	require.NoError(t, err)
	for range 2 {
		_, err = storage.Create(t.Context(), db, func(v *legacyUniqueRecord) error { v.Key = "duplicate"; return nil }, "acme", "default")
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())
	registry = storage.NewRegistry()
	storage.MustRegister[*uniqueRecord](registry)
	// A failed migration must not leave the column behind and bypass the next attempt.
	for range 2 {
		_, err = sqlite.Open(path, registry)
		require.ErrorIs(t, err, storage.ErrUnique)
	}
}
