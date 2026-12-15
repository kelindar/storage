// Package unique installs per-kind keys for the SQL drivers.
package unique

import (
	"database/sql"
	"fmt"

	"github.com/kelindar/storage"
)

// Migrate adds the column, index and existing keys in a single transaction.
// The column doubles as the migration marker. Both drivers accept $N parameters.
func Migrate(db *sql.DB, table, index, columns string, read func(func(...any) error) (storage.Object, error)) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("ALTER TABLE " + table + " ADD COLUMN unique_key TEXT"); err != nil {
		return err
	}
	if _, err := tx.Exec("CREATE UNIQUE INDEX " + index + " ON " + table + "(unique_key) WHERE unique_key IS NOT NULL"); err != nil {
		return err
	}

	// Close each page before issuing writes on the transaction's connection.
	var after string
	for {
		rows, err := tx.Query("SELECT "+columns+" FROM "+table+" WHERE id > $1 ORDER BY id LIMIT 256", after)
		if err != nil {
			return err
		}
		var keys []struct{ id, key string }
		count := 0
		for rows.Next() {
			v, err := read(rows.Scan)
			if err != nil {
				rows.Close()
				return err
			}
			after = v.URN().ID
			count++
			if key := v.(storage.Unique).Unique(); key != "" {
				keys = append(keys, struct{ id, key string }{after, key})
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, item := range keys {
			if _, err := tx.Exec("UPDATE "+table+" SET unique_key = $1 WHERE id = $2", item.key, item.id); err != nil {
				return fmt.Errorf("backfill %s: %w", item.id, err)
			}
		}
		if count < 256 {
			return tx.Commit()
		}
	}
}
