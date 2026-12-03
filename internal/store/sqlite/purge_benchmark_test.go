package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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

// BenchmarkFTSSecureDeleteWrite isolates FTS5's own incremental overwrite cost;
// SQLite B-tree secure_delete remains ON in both cases. Each transaction has
// 100 updates/nulls, 100 deletes and 100 inserts across 10,000 indexed records.
func BenchmarkFTSSecureDeleteWrite(b *testing.B) {
	for _, setting := range []int{0, 1} {
		b.Run(fmt.Sprintf("secure-delete=%d", setting), func(b *testing.B) {
			db, _ := seedFTSBenchmark(b, 10000, 128, setting, benchmarkFTSTextDocument)
			update, err := db.Prepare(`UPDATE search SET body=? WHERE rowid=?`)
			if err != nil {
				b.Fatal(err)
			}
			defer update.Close()
			remove, err := db.Prepare(`DELETE FROM search WHERE rowid=?`)
			if err != nil {
				b.Fatal(err)
			}
			defer remove.Close()
			insert, err := db.Prepare(`INSERT INTO search(rowid,body) VALUES(?,?)`)
			if err != nil {
				b.Fatal(err)
			}
			defer insert.Close()
			b.ResetTimer()
			for batch := 0; batch < b.N; batch++ {
				tx, err := db.Begin()
				if err != nil {
					b.Fatal(err)
				}
				u, d, i := tx.Stmt(update), tx.Stmt(remove), tx.Stmt(insert)
				for offset := range 100 {
					id := batch%50*100 + offset + 1
					var value any
					if batch/50%2 == 1 {
						value = benchmarkFTSTextDocument(id, 128)
					}
					if _, err := u.Exec(value, id); err != nil {
						b.Fatal(err)
					}
					if _, err := d.Exec(id + 5000); err != nil {
						b.Fatal(err)
					}
					if _, err := i.Exec(id+5000, benchmarkFTSTextDocument(id+5000, 128)); err != nil {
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

// BenchmarkPurgeLargeFTS measures finalization against hundreds of MiB of
// index segments. Run explicitly with -benchtime=1x: seed and checkpoint the
// fixture, delete 100 indexed documents, then time only Purge. No optimize runs.
func BenchmarkPurgeLargeFTS(b *testing.B) {
	db, path := seedFTSBenchmark(b, 200000, 64, 1, benchmarkFTSDocument)
	var indexBytes int64
	if err := db.QueryRow(`SELECT coalesce(sum(length(block)),0) FROM search_data`).Scan(&indexBytes); err != nil {
		b.Fatal(err)
	}
	if indexBytes < 200<<20 {
		b.Fatalf("fixture index is only %d bytes; need at least 200 MiB", indexBytes)
	}
	if err := Purge(context.Background(), db); err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for run := 0; run < b.N; run++ {
		b.StopTimer()
		if _, err := db.Exec(`DELETE FROM search WHERE rowid BETWEEN ? AND ?`, run*100+1, run*100+100); err != nil {
			b.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), MaxSQLDuration)
		b.StartTimer()
		err := Purge(ctx, db)
		b.StopTimer()
		cancel()
		if err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(b.Elapsed().Seconds()*1000/float64(b.N), "purge-ms")
	b.ReportMetric(float64(indexBytes)/(1<<20), "index-MiB")
	b.ReportMetric(float64(info.Size())/(1<<20), "database-MiB")
}

func seedFTSBenchmark(b *testing.B, rows, words, setting int, document func(int, int) string) (*sql.DB, string) {
	b.Helper()
	path := filepath.Join(b.TempDir(), "fts.db")
	db, err := sql.Open(NamespaceDriver, path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; CREATE VIRTUAL TABLE search USING fts5(body)`); err != nil {
		b.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO search(search,rank) VALUES('secure-delete',?)`, setting); err != nil {
		b.Fatal(err)
	}
	for first := 1; first <= rows; first += 1000 {
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		insert, err := tx.Prepare(`INSERT INTO search(rowid,body) VALUES(?,?)`)
		if err != nil {
			b.Fatal(err)
		}
		for id := first; id < min(first+1000, rows+1); id++ {
			if _, err := insert.Exec(id, document(id, words)); err != nil {
				b.Fatal(err)
			}
		}
		if err := insert.Close(); err != nil {
			b.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
	return db, path
}

func benchmarkFTSDocument(id, words int) string {
	data := make([]byte, 0, words*17)
	seed := uint64(id)
	for range words {
		seed = seed*6364136223846793005 + 1442695040888963407
		data = strconv.AppendUint(data, seed, 16)
		data = append(data, ' ')
	}
	return string(data)
}

// Text-like documents share a 4,096-term vocabulary, unlike the unique tokens
// used to build the large index fixture. Both inputs are deterministic.
func benchmarkFTSTextDocument(id, words int) string {
	data := make([]byte, 0, words*9)
	seed := uint64(id)
	for range words {
		seed = seed*6364136223846793005 + 1442695040888963407
		data = append(data, "word"...)
		data = strconv.AppendUint(data, (seed>>32)%4096, 16)
		data = append(data, ' ')
	}
	return string(data)
}

// BenchmarkFTSMergeLargeIndex measures the investigated merge alternative.
// Run explicitly with -benchtime=1x. It is not the purge implementation.
func BenchmarkFTSMergeLargeIndex(b *testing.B) {
	db, path := seedFTSBenchmark(b, 200000, 64, 0, benchmarkFTSDocument)
	var indexBytes int64
	if err := db.QueryRow(`SELECT sum(length(block)) FROM search_data`).Scan(&indexBytes); err != nil {
		b.Fatal(err)
	}
	if err := Purge(context.Background(), db); err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM search WHERE rowid BETWEEN 1 AND 100`); err != nil {
		b.Fatal(err)
	}
	var maxHold, timeTotal time.Duration
	var calls int
	b.ResetTimer()
	for ; calls < 10000; calls++ {
		var before, after int64
		if err := db.QueryRow(`SELECT total_changes()`).Scan(&before); err != nil {
			b.Fatal(err)
		}
		pages := 64
		if calls == 0 {
			pages = -64
		}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		start := time.Now()
		_, err := db.ExecContext(ctx, `INSERT INTO search(search,rank) VALUES('merge',?)`, pages)
		hold := time.Since(start)
		cancel()
		maxHold = max(maxHold, hold)
		timeTotal += hold
		if err != nil {
			b.Fatalf("call %d hold=%v: %v", calls, hold, err)
		}
		if err := db.QueryRow(`SELECT total_changes()`).Scan(&after); err != nil {
			b.Fatal(err)
		}
		if after-before < 2 {
			calls++
			break
		}
	}
	if err := Purge(context.Background(), db); err != nil {
		b.Fatal(err)
	}
	b.StopTimer()
	b.ReportMetric(float64(calls), "calls")
	b.ReportMetric(float64(maxHold.Microseconds())/1000, "max-hold-ms")
	b.ReportMetric(timeTotal.Seconds(), "merge-seconds")
	b.ReportMetric(float64(indexBytes)/(1<<20), "index-MiB")
	b.ReportMetric(float64(info.Size())/(1<<20), "database-MiB")
}

// BenchmarkFTSMergePageBudget reproduces output-budget overshoot on one term.
// A deadline cancels the command and rolls back its progress; retries start over.
// Run explicitly with -benchtime=1x.
func BenchmarkFTSMergePageBudget(b *testing.B) {
	db, _ := seedFTSBenchmark(b, 0, 0, 0, benchmarkFTSDocument)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;INSERT INTO search(search,rank) VALUES('automerge',0)`); err != nil {
		b.Fatal(err)
	}
	body := strings.Repeat("common ", 1000)
	for batch := 0; batch < 100; batch++ {
		tx, err := db.Begin()
		if err != nil {
			b.Fatal(err)
		}
		for i := 0; i < 1000; i++ {
			if _, err := tx.Exec(`INSERT INTO search(body) VALUES(?)`, body); err != nil {
				b.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
	}
	var structureBefore []byte
	if err := db.QueryRow(`SELECT block FROM search_data WHERE id=10`).Scan(&structureBefore); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		started := time.Now()
		_, err := db.ExecContext(ctx, `INSERT INTO search(search,rank) VALUES('merge',-1)`)
		elapsed := time.Since(started)
		cancel()
		var structureAfter []byte
		if e := db.QueryRow(`SELECT block FROM search_data WHERE id=10`).Scan(&structureAfter); e != nil {
			b.Fatal(e)
		}
		b.Logf("one-output-page budget attempt %d: elapsed=%v committed-progress=%v error=%v", attempt+1, elapsed, !bytes.Equal(structureBefore, structureAfter), err)
	}
	b.StopTimer()
	var size int64
	if e := db.QueryRow(`SELECT sum(length(block)) FROM search_data`).Scan(&size); e != nil {
		b.Fatal(e)
	}
	b.Logf("index %.1f MiB", float64(size)/(1<<20))
}
