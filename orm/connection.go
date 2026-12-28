/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package orm

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

// Statements which cannot take parameters carry their values as quoted
// literals. That quoting holds only where the server reads backslash escapes
// and in a character set, like utf8mb4, in which no character of several bytes
// contains a backslash or a quote. Every session is set up that way and checked.
const (
	sessionCharset = "utf8mb4"
	// The collation the driver asks for when it connects.
	sessionCollation = "utf8mb4_general_ci"

	noBackslashEscapes = "NO_BACKSLASH_ESCAPES"
	// The rest of the server's mode is kept.
	sessionSQLMode = "REPLACE(@@sql_mode, '" + noBackslashEscapes + "', '')"
)

// IsMariaDB asks the server the connection is to whether it is MariaDB, whose
// syntax differs from MySQL's in places.
func IsMariaDB(gormDB *gorm.DB) (bool, error) {
	var version string
	if err := gormDB.Raw("SELECT VERSION()").Scan(&version).Error; err != nil {
		return false, fmt.Errorf("reading the server version: %w", err)
	}
	return strings.Contains(version, "MariaDB"), nil
}

// SessionError means a session did not keep a setting that quoting depends on.
// Nothing is run in such a session.
type SessionError struct{ reason string }

func (e *SessionError) Error() string {
	return e.reason + ". The connection is refused and nothing is run on it."
}

// OpenDB returns a pool of connections to the server. Each connection in it,
// whenever it is opened, has backslash escapes on and uses utf8mb4, or is not
// used at all, and everything asked over it has the time the limits give.
func OpenDB(config mysql.Config, limits *Limits) (*sql.DB, error) {
	// As sql.Open would read it.
	parsed, err := mysql.ParseDSN(config.FormatDSN())
	if err != nil {
		return nil, err
	}
	// Both are applied by the driver to each new connection.
	err = parsed.Apply(
		mysql.Charset(sessionCharset, sessionCollation),
		mysql.AddParam("sql_mode", sessionSQLMode),
	)
	if err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(parsed)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(checkedConnector{Connector: connector, limits: limits}), nil
}

// checkedConnector hands out only connections whose session kept the settings,
// which something between the operator and the server might not pass on.
type checkedConnector struct {
	driver.Connector
	limits *Limits
}

func (c checkedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	// The greeting, the settings and the check are waited for too.
	s, err := c.limits.limit(ctx, "")
	if err != nil {
		return nil, err
	}
	defer s.cancel()

	conn, err := c.Connector.Connect(s.ctx)
	if err != nil {
		return nil, s.outcome(err)
	}
	if err := checkSession(s.ctx, conn); err != nil {
		_ = conn.Close()
		return nil, s.outcome(err)
	}
	own, ok := conn.(serverConn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("the driver's connection cannot be limited")
	}
	return &limitedConn{serverConn: own, limits: c.limits}, nil
}

func checkSession(ctx context.Context, conn driver.Conn) error {
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		return &SessionError{"The session's settings cannot be read"}
	}
	rows, err := queryer.QueryContext(ctx, "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client", nil)
	if err != nil {
		return fmt.Errorf("reading the session's settings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	values := make([]driver.Value, 2)
	if err := rows.Next(values); err != nil {
		return fmt.Errorf("reading the session's settings: %w", err)
	}
	mode, charset := text(values[0]), text(values[1])

	if strings.Contains(strings.ToUpper(mode), noBackslashEscapes) {
		return &SessionError{"The session has " + noBackslashEscapes + " in sql_mode although it was turned off"}
	}
	if !strings.EqualFold(charset, sessionCharset) {
		return &SessionError{fmt.Sprintf("The session's character_set_client is %q, not %s", charset, sessionCharset)}
	}
	return nil
}

func text(value driver.Value) string {
	if bytes, ok := value.([]byte); ok {
		return string(bytes)
	}
	return fmt.Sprint(value)
}
