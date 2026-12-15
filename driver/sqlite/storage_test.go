package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/kelindar/storage"
	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelection(t *testing.T) {
	testStorage(func(db storage.Storage, _ storage.Registry) {
		for i, row := range []struct{ tenant, namespace, name string }{
			{"acme", "whole", "A"}, {"acme", "whole", "B"},
			{"acme", "shared", "C"}, {"acme", "shared", "D"},
			{"other", "whole", "E"}, {"other", "shared", "F"},
		} {
			app, err := storage.New[*App](row.tenant, row.namespace)
			require.NoError(t, err)
			app.ID, app.Name = fmt.Sprintf("%020d", i+1), row.name
			_, err = db.Insert(t.Context(), app)
			require.NoError(t, err)
		}
		selection := map[string][]string{
			"whole":  nil,
			"shared": {"00000000000000000003", "00000000000000000003", "00000000000000000006"},
		}
		for _, tc := range []struct {
			name string
			q    storage.Query
			want []string
		}{
			{"unrestricted", storage.Query{}, []string{"A", "B", "C", "D"}},
			{"empty", storage.Query{Selection: map[string][]string{}}, []string{}},
			{"empty IDs", storage.Query{Selection: map[string][]string{"whole": {}}}, []string{}},
			{"union and duplicates", storage.Query{Selection: selection}, []string{"A", "B", "C"}},
			{"wrong namespace", storage.Query{Selection: map[string][]string{"whole": {"00000000000000000003"}}}, []string{}},
			{"literal wildcard", storage.Query{Selection: map[string][]string{"*": nil}}, []string{}},
			{"namespaces", storage.Query{Selection: selection, Namespaces: []string{"shared"}}, []string{"C"}},
			{"IDs", storage.Query{Selection: selection, IDs: []string{"00000000000000000002", "00000000000000000004"}}, []string{"B"}},
			{"filter", storage.Query{Selection: selection, Filters: map[string][]string{"name": {"B", "D"}}}, []string{"B"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tc.q.Tenant = "acme"
				count, err := db.Count(t.Context(), "app", tc.q)
				require.NoError(t, err)
				assert.Equal(t, len(tc.want), count)
				tc.q.SortBy = []string{"name"}
				results, err := db.Search(t.Context(), "app", tc.q)
				require.NoError(t, err)
				assert.Equal(t, tc.want, appNames(storage.Collect(results, nil)))
			})
		}
		results, err := db.Search(t.Context(), "app", storage.Query{
			Tenant: "acme", Selection: selection, SortBy: []string{"-name"}, Offset: 1, Limit: 1,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"B"}, appNames(storage.Collect(results, nil)))
	})
}

func TestUpdateVersion(t *testing.T) {
	testStorage(func(db storage.Storage, _ storage.Registry) {
		ctx := t.Context()
		app, err := storage.Create(ctx, db, func(app *App) error {
			app.Name = "Original"
			return nil
		}, "acme", "default")
		require.NoError(t, err)

		// Model a record written before the wall clock moved backwards.
		version := time.Now().Add(time.Hour).UnixNano()
		backend := db.(*rds)
		_, err = backend.db.ExecContext(ctx, `UPDATE app SET updated_at = ? WHERE id = ?`, version, app.ID)
		require.NoError(t, err)
		first, err := storage.Fetch[*App](ctx, db, app.URN())
		require.NoError(t, err)
		stale, err := storage.Fetch[*App](ctx, db, app.URN())
		require.NoError(t, err)

		first.Name = "Winning edit"
		saved, err := storage.Update(ctx, db, first)
		require.NoError(t, err)
		assert.Equal(t, version+1, saved.UpdatedAt)
		stale.Name = "Stale edit"
		_, err = storage.Update(ctx, db, stale)
		require.ErrorIs(t, err, storage.ErrConflict)

		stored, err := storage.Fetch[*App](ctx, db, app.URN())
		require.NoError(t, err)
		assert.Equal(t, "Winning edit", stored.Name)
		assert.Equal(t, saved.UpdatedAt, stored.UpdatedAt)
		var eventTime int64
		require.NoError(t, backend.db.QueryRowContext(ctx,
			`SELECT created_at FROM change_log WHERE urn = ? ORDER BY seq DESC LIMIT 1`, app.URN().String()).Scan(&eventTime))
		assert.Less(t, eventTime, version)
	})
}

func TestSQLite(t *testing.T) {
	t.Run("cancels reads and scans", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			urn := storage.URN{Tenant: "acme", Namespace: "system", Kind: "app", ID: "d92il9hhq4uhlo6a5ucg"}

			_, err := db.Fetch(ctx, urn)
			assert.ErrorIs(t, err, context.Canceled)
			_, err = db.Search(ctx, "app", storage.Query{})
			assert.ErrorIs(t, err, context.Canceled)
			_, err = db.Count(ctx, "app", storage.Query{})
			assert.ErrorIs(t, err, context.Canceled)
			_, err = db.Links(ctx, urn)
			assert.ErrorIs(t, err, context.Canceled)
			_, err = db.Next(ctx, "app")
			assert.ErrorIs(t, err, context.Canceled)
			assert.ErrorIs(t, db.Link(ctx, urn), context.Canceled)
		})
	})

	t.Run("insert", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			app, err := storage.New[*App]("acme", "my_project")
			assert.NoError(t, err)

			out, err := db.Insert(t.Context(), app)
			assert.NoError(t, err)
			assert.Equal(t, app.URN(), out.URN())

			createdBy, createdAt := out.Created()
			assert.NotEmpty(t, createdAt)
			assert.Equal(t, storage.UnknownActor, createdBy)
		})
	})

	t.Run("update", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			app, err := storage.New[*App]("acme", "my_project")
			assert.NoError(t, err)

			created, err := db.Insert(t.Context(), app)
			assert.NoError(t, err)

			updated, err := db.Update(t.Context(), created)
			assert.NoError(t, err)
			assert.Equal(t, app.URN(), updated.URN())
		})
	})

	t.Run("updateConflict", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			app, err := storage.New[*App]("acme", "my_project")
			assert.NoError(t, err)

			_, err = db.Insert(t.Context(), app)
			assert.NoError(t, err)
			app.UpdatedAt = 0

			_, err = db.Update(t.Context(), app)
			assert.True(t, storage.IsConflict(err))
		})
	})

	t.Run("delete", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			app, err := storage.New[*App]("acme", "my_project")
			assert.NoError(t, err)

			created, err := db.Insert(t.Context(), app)
			assert.NoError(t, err)

			deleted, err := db.Delete(t.Context(), created.URN())
			assert.NoError(t, err)
			assert.Equal(t, app.URN(), deleted.URN())
		})
	})

	t.Run("same ID is globally unique", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			acme, err := storage.New[*App]("acme", "system")
			require.NoError(t, err)
			acme.ID = "d92il9hhq4uhlo6a5ucg"
			acme.Name = "Acme"
			other, err := storage.New[*App]("other", "system")
			require.NoError(t, err)
			other.ID = acme.ID
			other.Name = "Other"

			_, err = db.Insert(t.Context(), acme)
			require.NoError(t, err)
			_, err = db.Insert(t.Context(), other)
			require.ErrorIs(t, err, storage.ErrConflict)
		})
	})

	t.Run("search", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			firstID := insertApps(t, db, 10)

			results, err := db.Search(t.Context(), "App", storage.Query{
				Namespaces: []string{"my_project"},
				Offset:     1,
				Limit:      5,
			})
			assert.NoError(t, err)

			assert.Len(t, storage.Collect(results, nil), 5)

			results, err = db.Search(t.Context(), "App", storage.Query{Tenant: "acme", IDs: []string{firstID}})
			assert.NoError(t, err)
			assert.Len(t, storage.Collect(results, nil), 1)
		})
	})

	t.Run("empty namespace filter matches nothing", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			app, err := storage.New[*App]("acme", "my_project")
			require.NoError(t, err)
			_, err = db.Insert(t.Context(), app)
			require.NoError(t, err)

			results, err := db.Search(t.Context(), "App", storage.Query{Namespaces: []string{}})
			require.NoError(t, err)
			assert.Empty(t, storage.Collect(results, nil))

			count, err := db.Count(t.Context(), "App", storage.Query{Namespaces: []string{}})
			require.NoError(t, err)
			assert.Zero(t, count)
		})
	})

	t.Run("search parameterizes filters", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			insertNamedApps(t, db, []string{"Public", "Private"})

			results, err := storage.Search[*App](t.Context(), db, storage.Query{Filters: map[string][]string{
				"tenant": {"acme"},
				"name":   {"x')) OR 1=1 -- "},
			}})
			require.NoError(t, err)
			assert.Empty(t, storage.Collect(results, nil))

			results, err = storage.Search[*App](t.Context(), db, storage.Query{Filters: map[string][]string{
				"tenant": {"acme"},
				"name":   {"Public"},
			}})
			require.NoError(t, err)
			require.Len(t, storage.Collect(results, nil), 1)
		})
	})

	t.Run("searchCreatedBefore", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			old, err := storage.New[*App]("acme", "my_project")
			assert.NoError(t, err)
			old.Name = "old"
			created, err := db.Insert(t.Context(), old)
			assert.NoError(t, err)

			recent, err := storage.New[*App]("acme", "my_project")
			assert.NoError(t, err)
			recent.Name = "recent"
			_, err = db.Insert(t.Context(), recent)
			assert.NoError(t, err)

			cutoff := time.Now().Add(-time.Hour)
			_, err = db.(*rds).db.Exec(`UPDATE "app" SET created_at = ? WHERE id = ?`, cutoff.Add(-time.Hour).UnixNano(), created.URN().ID)
			assert.NoError(t, err)

			results, err := db.Search(t.Context(), "App", storage.Query{CreatedBefore: cutoff})
			assert.NoError(t, err)

			assert.Equal(t, []string{"old"}, appNames(storage.Collect(results, nil)))
		})
	})

	t.Run("searchUpdatedAfter", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			old, err := storage.New[*App]("acme", "my_project")
			assert.NoError(t, err)
			old.Name = "old"
			_, err = db.Insert(t.Context(), old)
			assert.NoError(t, err)

			recent, err := storage.New[*App]("acme", "my_project")
			assert.NoError(t, err)
			recent.Name = "recent"
			_, err = db.Insert(t.Context(), recent)
			assert.NoError(t, err)

			cutoff := time.Now().Add(-time.Hour)
			_, err = db.(*rds).db.Exec(`UPDATE "app" SET updated_at = ? WHERE id = ?`, cutoff.Add(-time.Hour).UnixNano(), old.ID)
			assert.NoError(t, err)

			results, err := db.Search(t.Context(), "App", storage.Query{UpdatedAfter: cutoff})
			assert.NoError(t, err)

			assert.Equal(t, []string{recent.Name}, appNames(storage.Collect(results, nil)))
		})
	})

	t.Run("searchTableID", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			sqliteDB := db.(*rds)
			_, err := sqliteDB.db.Exec(
				`INSERT INTO "app" (tenant, id, namespace, state, indexed_by, data, created_by, updated_by, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				"acme", "legacy-id", "my_project", "", "Legacy", `{"kind":"app","tenant":"acme","namespace":"my_project","name":"Legacy"}`, "test", "test", int64(1), int64(1),
			)
			assert.NoError(t, err)

			results, err := db.Search(t.Context(), "app", storage.Query{Namespaces: []string{"my_project"}})
			assert.NoError(t, err)

			objects := storage.Collect(results, nil)
			require.Len(t, objects, 1)
			assert.Equal(t, "legacy-id", objects[0].URN().ID)
		})
	})

	t.Run("searchReadError", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			sqliteDB := db.(*rds)
			_, err := sqliteDB.db.Exec(
				`INSERT INTO "app" (tenant, id, namespace, state, indexed_by, data, created_by, updated_by, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				"acme", "bad-id", "my_project", "", "", `{"kind":"missing","tenant":"acme","namespace":"my_project"}`, "test", "test", int64(1), int64(1),
			)
			assert.NoError(t, err)

			results, err := db.Search(t.Context(), "app", storage.Query{Namespaces: []string{"my_project"}})

			assert.Nil(t, results)
			assert.ErrorContains(t, err, "storage: unable to read")
		})
	})

	t.Run("searchWithoutFTS", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			s, ok := db.(*rds)
			if !ok || s.fts5 {
				t.Skip("requires sqlite without fts5")
			}

			for _, name := range []string{"Simple", "Simulator", "Other"} {
				app, err := storage.New[*App]("acme", "my_project")
				assert.NoError(t, err)
				app.Name = name
				_, err = db.Insert(t.Context(), app)
				assert.NoError(t, err)
			}

			results, err := db.Search(t.Context(), "App", storage.Query{
				Namespaces: []string{"my_project"},
				Match:      "Sim",
			})
			assert.NoError(t, err)

			assert.ElementsMatch(t, []string{"Simple", "Simulator"}, appNames(storage.Collect(results, nil)))
		})
	})

	t.Run("searchFullText", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			for i := range 100 {
				v, _ := storage.New[*App]("acme", "my_project")
				v.Name = fmt.Sprintf("Application number %d", i)
				if i == 47 {
					v.Name = "Application special target"
				}
				_, err := db.Insert(t.Context(), v)
				assert.NoError(t, err)
			}

			results, err := db.Search(t.Context(), "App", storage.Query{
				Namespaces: []string{"my_project"},
				Match:      "appli special",
				Limit:      1,
			})
			assert.NoError(t, err)

			objects := storage.Collect(results, nil)
			require.Len(t, objects, 1)
			assert.Equal(t, "Application special target", objects[0].(*App).Name)
		})
	})

	t.Run("count", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			insertApps(t, db, 10)

			ct, err := db.Count(t.Context(), "App", storage.Query{
				Namespaces: []string{"my_project"},
			})
			assert.NoError(t, err)
			assert.Equal(t, 10, ct)
		})
	})

	t.Run("updateReturnsInput", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			app, err := storage.New[*App]("acme", "my_project")
			require.NoError(t, err)
			_, err = db.Insert(t.Context(), app)
			require.NoError(t, err)

			app.Name = "updated"
			updated, err := db.Update(t.Context(), app)
			require.NoError(t, err)
			assert.Same(t, app, updated)

			stored, err := db.Fetch(t.Context(), app.URN())
			require.NoError(t, err)
			assert.Equal(t, "updated", stored.(*App).Name)
		})
	})
}

func insertApps(t *testing.T, db storage.Storage, count int) string {
	t.Helper()
	var firstID string
	for i := range count {
		app, err := storage.New[*App]("acme", "my_project")
		require.NoError(t, err)
		if i == 0 {
			firstID = app.ID
		}
		_, err = db.Insert(t.Context(), app)
		require.NoError(t, err)
	}
	return firstID
}

func insertNamedApps(t *testing.T, db storage.Storage, names []string) {
	t.Helper()
	for i, name := range names {
		app, err := storage.New[*App]([]string{"acme", "other"}[i], "system")
		require.NoError(t, err)
		app.ID = fmt.Sprintf("%020d", i+1)
		app.Name = name
		_, err = db.Insert(t.Context(), app)
		require.NoError(t, err)
	}
}

func appNames(objects []storage.Object) []string {
	names := make([]string, 0, len(objects))
	for _, object := range objects {
		names = append(names, object.(*App).Name)
	}
	return names
}

func TestExpirationPersistence(t *testing.T) {
	testStorage(func(db storage.Storage, _ storage.Registry) {
		app, err := storage.New[*App]("acme", "system")
		require.NoError(t, err)
		app.ExpiresAt = 10
		created, err := storage.Insert(t.Context(), db, app)
		require.NoError(t, err)
		assert.Equal(t, int64(10), created.ExpiresAt)

		created.ExpiresAt = 20
		updated, err := storage.Update(t.Context(), db, created)
		require.NoError(t, err)
		assert.Equal(t, int64(20), updated.ExpiresAt)

		fetched, err := storage.Fetch[*App](t.Context(), db, app.URN())
		require.NoError(t, err)
		assert.Equal(t, int64(20), fetched.ExpiresAt)

		results, err := storage.Search[*App](t.Context(), db, storage.Query{})
		require.NoError(t, err)
		for result := range results {
			if result.URN() == app.URN() {
				assert.Equal(t, int64(20), result.ExpiresAt)
				return
			}
		}
		require.Fail(t, "expected stored app")
	})
}

func TestExpired(t *testing.T) {
	testStorage(func(db storage.Storage, _ storage.Registry) {
		s := db.(*rds)
		now := time.Now().UnixNano()
		for i := range 103 {
			app, err := storage.New[*App]("acme", "system")
			require.NoError(t, err)
			app.ID = fmt.Sprintf("%020d", i)
			switch i {
			case 100:
				app.ExpiresAt = now - 1
			case 101:
				app.ExpiresAt = 0
			case 102:
				app.ExpiresAt = now + 1
			default:
				app.ExpiresAt = now
			}
			_, err = storage.Insert(t.Context(), db, app)
			require.NoError(t, err)
		}

		var expired []storage.URN
		for urn, err := range s.Expired(t.Context(), "app", now, 100) {
			require.NoError(t, err)
			expired = append(expired, urn)
		}
		require.Len(t, expired, 101)
		assert.Equal(t, "00000000000000000100", expired[0].ID)
		assert.Equal(t, "00000000000000000000", expired[1].ID)
		assert.Equal(t, "00000000000000000098", expired[99].ID)
		assert.Equal(t, "00000000000000000099", expired[100].ID)
	})
}

func TestExpirationMigration(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.Exec(`CREATE TABLE app (
		tenant TEXT NOT NULL, id TEXT PRIMARY KEY, namespace TEXT NOT NULL, state TEXT,
		data JSON, indexed_by TEXT, created_by TEXT, updated_by TEXT, created_at INTEGER, updated_at INTEGER
	)`)
	require.NoError(t, err)

	registry := storage.NewRegistry()
	storage.MustRegister[*App](registry)
	require.NoError(t, autoMigrate(db, registry, searchConfigs(registry)))

	var columnCount int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('app') WHERE name = 'expires_at' AND "notnull" = 1 AND dflt_value = '0'`).Scan(&columnCount))
	assert.Equal(t, 1, columnCount)
	var indexCount int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'app_idx_expiration'`).Scan(&indexCount))
	assert.Equal(t, 1, indexCount)
}

func TestSearchTagStorage(t *testing.T) {
	registry := storage.NewRegistry()
	storage.MustRegister[*SearchApp](registry, storage.Options{Search: true})

	path := filepath.Join(t.TempDir(), "text.db")
	db, err := Open(path, registry)
	require.NoError(t, err)
	first := db.(*rds)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	var searchTextCount int
	require.NoError(t, first.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('search_app') WHERE name = 'search_text'`).Scan(&searchTextCount))
	assert.Zero(t, searchTextCount)

	app, err := storage.New[*SearchApp]("acme", "default")
	require.NoError(t, err)
	app.Indexed = "visible phrase"
	app.Hidden = "private phrase"
	created, err := storage.Insert[*SearchApp](t.Context(), db, app)
	require.NoError(t, err)

	if first.fts5 {
		var indexed string
		require.NoError(t, first.db.QueryRow(`SELECT data FROM "search_app_fts" WHERE id = ?`, created.ID).Scan(&indexed))
		assert.Contains(t, indexed, "visible phrase")
		assert.NotContains(t, indexed, "private phrase")
	}
	assert.Len(t, searchApps(t, db, "visible"), 1)
	assert.Empty(t, searchApps(t, db, "private"))

	created.Indexed = "updated phrase"
	updated, err := storage.Update[*SearchApp](t.Context(), db, created)
	require.NoError(t, err)
	assert.Empty(t, searchApps(t, db, "visible"))
	assert.Len(t, searchApps(t, db, "updated"), 1)

	require.NoError(t, db.Close())
	db, err = Open(path, registry)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	assert.Len(t, searchApps(t, db, "updated"), 1)

	reloaded, err := storage.Fetch[*SearchApp](t.Context(), db, updated.URN())
	require.NoError(t, err)
	reloaded.Indexed = ""
	reloaded.Hidden = "empty text must not be searchable"
	_, err = storage.Update[*SearchApp](t.Context(), db, reloaded)
	require.NoError(t, err)
	assert.Empty(t, searchApps(t, db, "updated phrase"))
	assert.Empty(t, searchApps(t, db, "empty"))

	reloaded, err = storage.Fetch[*SearchApp](t.Context(), db, updated.URN())
	require.NoError(t, err)
	reloaded.Indexed = "delete phrase"
	_, err = storage.Update[*SearchApp](t.Context(), db, reloaded)
	require.NoError(t, err)
	assert.Len(t, searchApps(t, db, "delete"), 1)
	_, err = storage.Delete[*SearchApp](t.Context(), db, reloaded.URN())
	require.NoError(t, err)
	assert.Empty(t, searchApps(t, db, "delete"))
}

func TestFTSOption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "options.db")

	enabledRegistry := storage.NewRegistry()
	storage.MustRegister[*SearchApp](enabledRegistry, storage.Options{Search: true})
	enabled, err := Open(path, enabledRegistry)
	require.NoError(t, err)
	first := enabled.(*rds)
	assert.True(t, first.search["search_app"].fts)

	var tableCount int
	require.NoError(t, first.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'search_app_fts'`).Scan(&tableCount))
	if first.fts5 {
		assert.Equal(t, 1, tableCount)
	} else {
		assert.Zero(t, tableCount)
	}

	app, err := storage.New[*SearchApp]("acme", "default")
	require.NoError(t, err)
	app.Indexed = "enabled phrase"
	app.Hidden = "disabled phrase"
	_, err = storage.Insert[*SearchApp](t.Context(), enabled, app)
	require.NoError(t, err)
	assert.Len(t, searchApps(t, enabled, "enabled"), 1)
	assert.Empty(t, searchApps(t, enabled, "disabled"))
	require.NoError(t, enabled.Close())

	disabledRegistry := storage.NewRegistry()
	storage.MustRegister[*SearchApp](disabledRegistry)
	disabled, err := Open(path, disabledRegistry)
	require.NoError(t, err)
	second := disabled.(*rds)
	assert.False(t, second.search["search_app"].fts)
	require.NoError(t, second.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'search_app_fts'`).Scan(&tableCount))
	assert.Zero(t, tableCount)
	assert.Len(t, searchApps(t, disabled, "enabled"), 1)
	assert.Empty(t, searchApps(t, disabled, "disabled"))
	require.NoError(t, disabled.Close())
}

func TestSearchTagMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "migration.db")

	legacyRegistry := storage.NewRegistry()
	storage.MustRegister[*LegacySearchApp](legacyRegistry, storage.Options{Search: true})
	legacy, err := Open(path, legacyRegistry)
	require.NoError(t, err)
	legacyApp, err := storage.New[*LegacySearchApp]("acme", "default")
	require.NoError(t, err)
	legacyApp.Indexed = "visible phrase"
	legacyApp.Hidden = "private phrase"
	_, err = storage.Insert[*LegacySearchApp](t.Context(), legacy, legacyApp)
	require.NoError(t, err)
	require.NoError(t, legacy.Close())

	registry := storage.NewRegistry()
	storage.MustRegister[*SearchApp](registry, storage.Options{Search: true})
	db, err := Open(path, registry)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	assert.Len(t, searchApps(t, db, "visible"), 1)
	assert.Empty(t, searchApps(t, db, "private"))
}

func searchApps(t *testing.T, db storage.Storage, match string) []*SearchApp {
	t.Helper()
	results, err := storage.Search[*SearchApp](t.Context(), db, storage.Query{Tenant: "acme", Match: match})
	require.NoError(t, err)
	return storage.Collect(results, nil)
}

func TestSanitizeTerm(t *testing.T) {
	assert.Equal(t, "Sim*", sanitizeTerm("Sim"))
	assert.Equal(t, "NEAR(appli* 47*, 30)", sanitizeTerm("appli 47"))
	assert.Equal(t, "", sanitizeTerm("   "))
}

func TestLinkIndex(t *testing.T) {
	t.Run("tracks document mutations", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			first := testURN(t, "artifact", "00000000000000000000")
			second := testURN(t, "artifact", "00000000000000000001")
			app, err := storage.New[*App]("acme", "system")
			require.NoError(t, err)
			app.Artifact = first

			created, err := db.Insert(t.Context(), app)
			require.NoError(t, err)
			assert.Equal(t, []storage.Link{storage.Use(created.URN(), first, "artifact")}, linksFor(t, db, first))
			stale, err := db.Fetch(t.Context(), created.URN())
			require.NoError(t, err)

			created.(*App).Artifact = second
			updated, err := db.Update(t.Context(), created)
			require.NoError(t, err)
			assert.Empty(t, linksFor(t, db, first))
			assert.Equal(t, []storage.Link{storage.Use(updated.URN(), second, "artifact")}, linksFor(t, db, second))

			stale.(*App).Artifact = first
			_, err = db.Update(t.Context(), stale)
			require.True(t, storage.IsConflict(err))
			assert.Equal(t, []storage.Link{storage.Use(updated.URN(), second, "artifact")}, linksFor(t, db, second))

			_, err = db.Delete(t.Context(), updated.URN())
			require.NoError(t, err)
			assert.Empty(t, linksFor(t, db, second))
		})
	})

	t.Run("rolls back document when link indexing fails", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			target := testURN(t, "blob", "00000000000000000000")
			first := newOwner(t, target)
			_, err := db.Insert(t.Context(), first)
			require.NoError(t, err)

			second := newOwner(t, target)
			_, err = db.Insert(t.Context(), second)
			require.Error(t, err)
			_, err = db.Fetch(t.Context(), second.URN())
			require.True(t, storage.IsNotFound(err))
			assert.Equal(t, []storage.Link{storage.Own(first.URN(), target, "target")}, linksFor(t, db, target))
		})
	})

	t.Run("rejects tenant crossing", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			otherTenant := targetURN(t, "other", "artifact", "00000000000000000000")
			app, err := storage.New[*App]("system", "system")
			require.NoError(t, err)
			app.Extra = otherTenant
			_, err = db.Insert(t.Context(), app)
			require.ErrorContains(t, err, "crosses tenants")
		})
	})

	t.Run("merges typed and declared links and clears a deleted source", func(t *testing.T) {
		testStorage(func(db storage.Storage, _ storage.Registry) {
			target := testURN(t, "artifact", "00000000000000000000")
			app, err := storage.New[*App]("acme", "system")
			require.NoError(t, err)
			app.Artifact = target
			app.ArtifactText = target.String()
			app.Artifacts = []storage.URN{target}
			app.References = map[string]storage.URN{"primary": target}
			app.Reverse = target
			app.Extra = target
			created, err := db.Insert(t.Context(), app)
			require.NoError(t, err)
			source := created.URN()
			require.NoError(t, db.Link(t.Context(), source))
			got, err := db.Links(t.Context(), target)
			require.NoError(t, err)
			assert.Equal(t, []storage.Link{
				{Source: source, Target: target, Path: "artifact", Kind: storage.LinkDependency},
				{Source: source, Target: target, Path: "artifactText", Kind: storage.LinkDependency},
				{Source: source, Target: target, Path: "artifacts.0", Kind: storage.LinkDependency},
				{Source: source, Target: target, Path: "extra", Kind: storage.LinkDependency},
				{Source: source, Target: target, Path: "references.primary", Kind: storage.LinkDependency},
			}, got)

			_, err = db.Delete(t.Context(), source)
			require.NoError(t, err)
			require.NoError(t, db.Link(t.Context(), source))
			got, err = db.Links(t.Context(), target)
			require.NoError(t, err)
			assert.Empty(t, got)
		})
	})
}

func linksFor(t *testing.T, db storage.Storage, target storage.URN) []storage.Link {
	t.Helper()
	links, err := db.Links(t.Context(), target)
	require.NoError(t, err)
	return links
}

func testURN(t *testing.T, kind storage.Kind, id string) storage.URN {
	t.Helper()
	return targetURN(t, "acme", kind, id)
}

func targetURN(t *testing.T, tenant string, kind storage.Kind, id string) storage.URN {
	t.Helper()
	urn, err := storage.MakeURN(tenant, "system", kind, id)
	require.NoError(t, err)
	return urn
}

func TestMatchLikeClause(t *testing.T) {
	clause, args := matchLikeClause("data", "Sim")
	assert.Equal(t, "CAST(data AS TEXT) LIKE ? ESCAPE '\\'", clause)
	assert.Equal(t, []any{"%Sim%"}, args)

	clause, args = matchLikeClause("data", "appli 47")
	assert.Equal(t, "CAST(data AS TEXT) LIKE ? ESCAPE '\\' AND CAST(data AS TEXT) LIKE ? ESCAPE '\\'", clause)
	assert.Equal(t, []any{"%appli%", "%47%"}, args)
}

// ---------------------------------- Storage Test ----------------------------------

func testStorage(fn func(db storage.Storage, registry storage.Registry)) {
	r := newRegistry()
	s := OpenEphemeral(r)
	defer s.Close()
	fn(s, r)
}

// ---------------------------------- Test Types ----------------------------------

type Artifact struct {
	storage.Meta `kind:"artifact" json:",inline"`
	Deployment   storage.URN `json:"deployment"`
}

type Deployment struct {
	storage.Meta `kind:"deployment" json:",inline"`
	Env          string      `json:"env"`
	App          storage.URN `json:"app"`
}

type App struct {
	storage.Meta `kind:"app" json:",inline"`
	Name         string                 `json:"name"`
	Artifact     storage.URN            `json:"artifact" link:"artifact"`
	ArtifactText string                 `json:"artifactText,omitempty" link:"artifact"`
	Artifacts    []storage.URN          `json:"artifacts,omitempty" link:"artifact"`
	References   map[string]storage.URN `json:"references,omitempty" link:"artifact"`
	Reverse      storage.URN            `json:"reverse"`
	Extra        storage.URN            `json:"extra"`
}

type SearchApp struct {
	storage.Meta `kind:"search_app" json:",inline"`
	Indexed      string `json:"indexed"`
	Hidden       string `json:"hidden" search:"-"`
}

type LegacySearchApp struct {
	storage.Meta `kind:"search_app" json:",inline"`
	Indexed      string `json:"indexed"`
	Hidden       string `json:"hidden"`
}

type Owner struct {
	storage.Meta `kind:"owner" json:",inline"`
	Target       storage.URN `json:"target"`
}

func (o *Owner) Links() ([]storage.Link, error) {
	return []storage.Link{storage.Own(o.URN(), o.Target, "target")}, nil
}

func newOwner(t *testing.T, target storage.URN) *Owner {
	t.Helper()
	owner, err := storage.New[*Owner]("acme", "system")
	require.NoError(t, err)
	owner.Target = target
	return owner
}

func (a *App) Links() ([]storage.Link, error) {
	if !a.Extra.IsValid() {
		return nil, nil
	}
	return []storage.Link{storage.Use(a.URN(), a.Extra, "extra")}, nil
}

func newRegistry() storage.Registry {
	registry := storage.NewRegistry()
	storage.MustRegister[*Artifact](registry)
	storage.MustRegister[*Deployment](registry)
	storage.MustRegister[*App](registry)
	storage.MustRegister[*Owner](registry)
	return registry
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
	db := OpenEphemeral(registry)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })

	insert := func(tenant string) *uniqueRecord {
		v, err := storage.New[*uniqueRecord](tenant, "default")
		require.NoError(t, err)
		v, err = storage.Insert(ctx, db, v)
		require.NoError(t, err)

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
