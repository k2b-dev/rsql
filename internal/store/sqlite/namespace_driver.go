package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	driver "modernc.org/sqlite"
)

// NamespaceDriver opens pooled namespace connections. Every physical
// connection carries authorizeStoredBody before its first statement, so
// trigger and view bodies obey the bound-SQL rules on the row API too.
const NamespaceDriver = "rsql-namespace"

func init() {
	d := &driver.Driver{}
	d.RegisterConnectionHook(func(conn driver.ExecQuerierContext, _ string) error {
		// This is connection-local: configuring only the pool's first connection
		// would leave replacement and concurrent reader connections unconfigured.
		if _, err := conn.ExecContext(context.Background(), "PRAGMA secure_delete = ON; PRAGMA journal_size_limit=0", nil); err != nil {
			return fmt.Errorf("enable deleted-content overwrites: %w", err)
		}
		registerer, ok := conn.(driver.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("SQLite authorizer unavailable")
		}
		return registerer.RegisterAuthorizer(authorizeStoredBody)
	})
	sql.Register(NamespaceDriver, d)
}
