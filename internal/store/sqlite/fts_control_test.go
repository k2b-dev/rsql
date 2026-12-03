package sqlite

import "testing"

func TestFTSControlInsertBoundary(t *testing.T) {
	tables := map[string]bool{"search": true}
	for _, query := range []string{
		`INSERT INTO search(search,rank) VALUES('secure-delete',0)`,
		"INSERT\vINTO\ufeffsearch(search,rank) VALUES('secure-delete',0)",
		`WITH x AS (SELECT 1) INSERT OR REPLACE INTO main . "SEARCH" AS s ([search],rank) VALUES(?,?)`,
		"REPLACE INTO `search` ('search',rank) SELECT ?,?",
		`CREATE TRIGGER t AFTER INSERT ON note BEGIN INSERT INTO search(search,rank) VALUES('secure-delete',0); END`,
		`INSERT INTO search(search,rowid,body) VALUES('delete',1,'a'),('secure-delete',0,NULL)`,
		`INSERT INTO search(search,rowid,body) VALUES('delete'||?,1,'a')`,
		`INSERT INTO search(search,search,rank) VALUES('secure-delete','delete',0)`,
		`INSERT INTO search(body,search,rowid) VALUES(")",'delete',1),('a','secure-delete',0)`,
		`INSERT INTO search(search,rank) VALUES('delete',0) UNION ALL SELECT 'secure-delete',0 LIMIT 1 OFFSET 1`,
		`INSERT INTO search(search,rank) VALUES('delete',0) ORDER BY 1`,
		`INSERT INTO search(search,rank) VALUES('delete',0) LIMIT 1`,
		`CREATE TRIGGER t AFTER INSERT ON note BEGIN INSERT INTO search(search,rank) VALUES('delete',0) UNION ALL SELECT 'secure-delete',0 LIMIT 1 OFFSET 1; END`,
	} {
		if err := rejectFTSControlInserts(query, tables); err == nil {
			t.Errorf("accepted control command: %s", query)
		}
	}
	for _, query := range []string{
		`INSERT INTO search(rowid,body) VALUES(1,?)`,
		`INSERT INTO search VALUES('content')`,
		`INSERT INTO search(search,rowid,body) VALUES('delete',1,?)`,
		`INSERT INTO search(body,search,rowid) VALUES(upper(?),'delete',1)`,
		`INSERT INTO search(search,rowid,body) VALUES('delete',1,?) RETURNING rowid`,
		`INSERT INTO search(search,rowid,body) VALUES('delete',1,?);`,
		`CREATE TRIGGER t AFTER DELETE ON note BEGIN INSERT INTO search(search,rowid,body) VALUES('delete',OLD.id,OLD.body) END`,
		`CREATE TRIGGER t AFTER DELETE ON note BEGIN INSERT INTO search(search,rowid,body) VALUES('delete',OLD.id,OLD.body); END`,
		`SELECT 'INSERT INTO search(search,rank) VALUES(''secure-delete'',0)'`,
		`INSERT INTO settings(name,value) VALUES('secure-delete',0)`,
	} {
		if err := rejectFTSControlInserts(query, tables); err != nil {
			t.Errorf("refused ordinary SQL: %s: %v", query, err)
		}
	}
}
