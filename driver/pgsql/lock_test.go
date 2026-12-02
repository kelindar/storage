package pgsql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kelindar/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLockGuards(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l := &leaser{life: ctx, cancel: cancel}
	if _, _, err := l.lock(context.Background(), ""); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("empty lock error = %v", err)
	}
	cancel()
	if _, _, err := l.lock(context.Background(), "name"); err != context.Canceled {
		t.Fatalf("canceled lock error = %v", err)
	}
	if l.shutdown() {
		t.Fatal("shutdown should report an already canceled lease")
	}
}

func TestLockCancellation(t *testing.T) {
	dsn := os.Getenv("STORAGE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set STORAGE_TEST_POSTGRES_DSN to a PostgreSQL test database")
	}
	config, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	observer := stdlib.OpenDB(*config)
	t.Cleanup(func() { assert.NoError(t, observer.Close()) })

	t.Run("contender cancelled", func(t *testing.T) {
		first, err := New(observer, storage.NewRegistry())
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, first.Close()) })
		name := rand.Text()
		held, unlock, err := first.Lock(t.Context(), name)
		require.NoError(t, err)
		t.Cleanup(unlock)
		waiting, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, _, err = first.Lock(waiting, name)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NoError(t, held.Err())
		unlock()
		next, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, release, err := first.Lock(next, name)
		require.NoError(t, err)
		release()
	})

	t.Run("acquisition result lost", func(t *testing.T) {
		name := rand.Text()
		t.Cleanup(func() {
			_, err := observer.ExecContext(context.Background(), "DELETE FROM locks WHERE name = $1", name)
			assert.NoError(t, err)
		})
		attempt, cancel := context.WithCancel(t.Context())
		defer cancel()
		loss := &leaseResultLoss{name: name, interrupt: func(args []driver.NamedValue) error {
			// Another connection must see the lease before we discard the result.
			ctx, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			var owner string
			require.NoError(t, observer.QueryRowContext(ctx, "SELECT owner FROM locks WHERE name = $1", name).Scan(&owner))
			assert.Equal(t, args[1].Value, owner)
			cancel()
			return context.Canceled
		}}
		handle := sql.OpenDB(leaseResultConnector{Connector: stdlib.GetConnector(*config), loss: loss})
		t.Cleanup(func() { assert.NoError(t, handle.Close()) })
		db, err := New(handle, storage.NewRegistry())
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, db.Close()) })

		held, unlock, err := db.Lock(attempt, name)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, held)
		assert.Nil(t, unlock)
		next, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		_, release, err := db.Lock(next, name)
		require.NoError(t, err)
		release()
	})
}

type leaseResultConnector struct {
	driver.Connector
	loss *leaseResultLoss
}

func (c leaseResultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &leaseResultConn{Conn: conn.(*stdlib.Conn), loss: c.loss}, nil
}

type leaseResultConn struct {
	*stdlib.Conn
	loss *leaseResultLoss
}

func (c *leaseResultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.QueryContext(ctx, query, args)
	if err != nil || !c.loss.matches(query, args) {
		return rows, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return nil, c.loss.drop(args)
}

func (c *leaseResultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.Conn.ExecContext(ctx, query, args)
	if err == nil && c.loss.matches(query, args) {
		err = c.loss.drop(args)
	}
	return result, err
}

type leaseResultLoss struct {
	name      string
	interrupt func([]driver.NamedValue) error
}

func (l *leaseResultLoss) matches(query string, args []driver.NamedValue) bool {
	return strings.HasPrefix(strings.TrimSpace(query), "INSERT INTO locks(") && args[0].Value == l.name && l.interrupt != nil
}

func (l *leaseResultLoss) drop(args []driver.NamedValue) error {
	interrupt := l.interrupt
	l.interrupt = nil
	return interrupt(args)
}
