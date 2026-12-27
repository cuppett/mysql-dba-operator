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
	"errors"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Credentials are kept out of logs and errors here, for every statement run on
// a server:
//
//   - statements are never logged; and
//   - a server's error message can quote the statement, so it is kept only for
//     the operations known to carry no credentials. The error number and SQL
//     state are always kept.

// quietOperations carry no credentials.
var quietOperations = []string{
	"select", "show", "use", "insert", "update", "delete", "grant", "revoke",
	"create database", "create table", "alter database", "alter table",
	"drop database", "drop user", "rename user",
}

// Operation names what a statement does, such as "create user", without any of
// the rest of it.
func Operation(statement string) string {
	words := strings.Fields(strings.ToLower(statement))
	if len(words) == 0 {
		return "statement"
	}
	switch words[0] {
	case "select", "show", "use", "insert", "update", "delete", "grant", "revoke", "set":
		return words[0]
	case "create", "alter", "drop", "rename":
		if len(words) > 1 {
			switch words[1] {
			case "database", "table", "user", "role":
				return words[0] + " " + words[1]
			}
		}
		return words[0]
	}
	return "statement"
}

// Logger is the only logger a server connection may have: it prints nothing.
// Failures are returned, and logged by the caller.
var Logger = logger.Discard

// WithholdQuotedMessages replaces, on every statement run through the
// connection, a server error message that could quote credentials.
func WithholdQuotedMessages(gormDB *gorm.DB) error {
	withhold := func(tx *gorm.DB) {
		var serverError *mysql.MySQLError
		if !errors.As(tx.Error, &serverError) {
			return
		}
		operation := Operation(tx.Statement.SQL.String())
		if slices.Contains(quietOperations, operation) {
			return
		}
		// The same type, so the number can still be checked, and no trace of
		// the original error.
		tx.Error = &mysql.MySQLError{
			Number:   serverError.Number,
			SQLState: serverError.SQLState,
			Message:  operation + " failed; the server's message is withheld",
		}
	}

	const name = "orm:withhold"
	callbacks := gormDB.Callback()
	return errors.Join(
		callbacks.Create().After("*").Register(name, withhold),
		callbacks.Query().After("*").Register(name, withhold),
		callbacks.Update().After("*").Register(name, withhold),
		callbacks.Delete().After("*").Register(name, withhold),
		callbacks.Row().After("*").Register(name, withhold),
		callbacks.Raw().After("*").Register(name, withhold),
	)
}
