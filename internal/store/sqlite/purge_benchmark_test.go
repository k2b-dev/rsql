package sqlite

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// BenchmarkSecureDeleteWrite models a hot namespace with 10,000 indexed 1 KiB
// records. Each committed batch nulls/replaces 100 values, deletes 100 records,
// and inserts 100 replacements. WAL checkpoints and FULL durability stay on.
// OFF is an experimental control, never a supported namespace setting.
func BenchmarkSecureDeleteWrite(b *testing.B) {
	for _, setting := range []string{"OFF", "ON"} {
		b.Run(setting, func(b *testing.B) {
			db, err := sql.Open(NamespaceDriver, filepath.Join(b.TempDir(), "writes.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA secure_delete=` + setting + `;
				CREATE TABLE records(id INTEGER PRIMARY KEY, label TEXT, payload TEXT);
				CREATE INDEX records_label ON records(label)`); err != nil {
				b.Fatal(err)
			}
			payload := strings.Repeat("content-", 128)
			tx, err := db.Begin()
			if err != nil {
				b.Fatal(err)
			}
			insert, err := tx.Prepare(`INSERT INTO records VALUES(?, ?, ?)`)
			if err != nil {
				b.Fatal(err)
			}
			for id := range 10000 {
				if _, err := insert.Exec(id, fmt.Sprintf("record-%05d", id), payload); err != nil {
					b.Fatal(err)
				}
			}
			if err := insert.Close(); err != nil {
				b.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			update, err := db.Prepare(`UPDATE records SET payload=? WHERE id=?`)
			if err != nil {
				b.Fatal(err)
			}
			defer update.Close()
			remove, err := db.Prepare(`DELETE FROM records WHERE id=?`)
			if err != nil {
				b.Fatal(err)
			}
			defer remove.Close()
			add, err := db.Prepare(`INSERT INTO records VALUES(?, ?, ?)`)
			if err != nil {
				b.Fatal(err)
			}
			defer add.Close()
			b.ResetTimer()
			for batch := 0; batch < b.N; batch++ {
				tx, err := db.Begin()
				if err != nil {
					b.Fatal(err)
				}
				u, d, a := tx.Stmt(update), tx.Stmt(remove), tx.Stmt(add)
				var value any
				if batch/50%2 == 1 {
					value = payload
				}
				for offset := range 100 {
					id := batch%50*100 + offset
					if _, err := u.Exec(value, id); err != nil {
						b.Fatal(err)
					}
					if _, err := d.Exec(id + 5000); err != nil {
						b.Fatal(err)
					}
					if _, err := a.Exec(id+5000, fmt.Sprintf("record-%05d", id+5000), payload); err != nil {
						b.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(b.N*300)/b.Elapsed().Seconds(), "mutations/s")
		})
	}
}
