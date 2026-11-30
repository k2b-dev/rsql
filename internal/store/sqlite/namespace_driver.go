package sqlite

import (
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
		registerer, ok := conn.(driver.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("SQLite authorizer unavailable")
		}
		return registerer.RegisterAuthorizer(authorizeStoredBody)
	})
	sql.Register(NamespaceDriver, d)
}
