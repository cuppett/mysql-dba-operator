/*
Copyright 2022.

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
	"fmt"
	"gorm.io/gorm"
	"slices"
	"strings"
	"time"
)

const DatabaseName = "zz_dba_operator"

type ManagedDatabase struct {
	Uuid         string `gorm:"primaryKey;size:36"`
	Namespace    string `gorm:"size:64"`
	Name         string `gorm:"size:64"`
	DatabaseName string `gorm:"size:64"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (ManagedDatabase) TableName() string {
	return DatabaseName + ".managed_databases"
}

type ManagedUser struct {
	Uuid      string `gorm:"primaryKey;size:36"`
	Namespace string `gorm:"size:64"`
	Name      string `gorm:"size:64"`
	Username  string `gorm:"size:32"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (ManagedUser) TableName() string {
	return DatabaseName + ".managed_users"
}

type DatabaseSchema struct {
	SchemaName          string `gorm:"size:64;column:SCHEMA_NAME"`
	DefaultCharacterSet string `gorm:"size:64;column:DEFAULT_CHARACTER_SET_NAME"`
	DefaultCollation    string `gorm:"size:64;column:DEFAULT_COLLATION_NAME"`
}

func (DatabaseSchema) TableName() string {
	return "INFORMATION_SCHEMA.SCHEMATA"
}

type MySqlUser struct {
	Host   string `gorm:"primaryKey;size:255;column:Host"`
	User   string `gorm:"primaryKey;size:32;column:User"`
	Plugin string `gorm:"size:64;column:plugin"`
}

func (MySqlUser) TableName() string {
	return "mysql.user"
}

type MySqlDb struct {
	Host string `gorm:"primaryKey;size:255;column:Host"`
	User string `gorm:"primaryKey;size:32;column:User"`
	Db   string `gorm:"size:64;column:Db"`
}

func (MySqlDb) TableName() string {
	return "mysql.db"
}

// GrantOptionColumn is the mysql.db column for WITH GRANT OPTION. Every other
// privilege column is set by GRANT ALL.
const GrantOptionColumn = "Grant_priv"

// DatabaseGrant is a database-level grant: one row of mysql.db.
type DatabaseGrant struct {
	Host string
	User string
	// Db is the stored pattern.
	Db string
	// Columns holds each privilege column of the row and whether it is set.
	// The columns differ between servers and versions.
	Columns map[string]bool
}

// AccountDatabaseGrants returns the database-level grants held by the account.
func AccountDatabaseGrants(gormDB *gorm.DB, user string, host string) ([]DatabaseGrant, error) {
	grants, err := databaseGrants(gormDB, "SELECT * FROM mysql.db WHERE User = ? AND Host = ?", user, host)
	if err != nil {
		return nil, fmt.Errorf("reading the database grants of %q: %w", user, err)
	}
	return grants, nil
}

// DatabaseGrantsOn returns the database-level grants, of every account, whose
// stored pattern is one of those given.
func DatabaseGrantsOn(gormDB *gorm.DB, patterns []string) ([]DatabaseGrant, error) {
	grants, err := databaseGrants(gormDB, "SELECT * FROM mysql.db WHERE Db IN ?", patterns)
	if err != nil {
		return nil, fmt.Errorf("reading the grants on %q: %w", patterns, err)
	}
	return grants, nil
}

func databaseGrants(gormDB *gorm.DB, query string, args ...interface{}) ([]DatabaseGrant, error) {
	var rows []map[string]interface{}
	if err := gormDB.Raw(query, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}

	text := func(value interface{}) string {
		if raw, ok := value.([]byte); ok {
			return string(raw)
		}
		return fmt.Sprint(value)
	}

	grants := make([]DatabaseGrant, 0, len(rows))
	for _, row := range rows {
		grant := DatabaseGrant{Columns: map[string]bool{}}
		for column, value := range row {
			switch {
			case column == "Host":
				grant.Host = text(value)
			case column == "User":
				grant.User = text(value)
			case column == "Db":
				grant.Db = text(value)
			case strings.HasSuffix(column, "_priv"):
				grant.Columns[column] = text(value) == "Y"
			}
		}
		grants = append(grants, grant)
	}
	return grants, nil
}

// GrantNaming describes how the server reads database names in grants.
type GrantNaming struct {
	// PartialRevokes is MySQL's partial_revokes: names in grants are literal.
	PartialRevokes bool
	// LowerCaseNames means the server does not keep the case of names.
	LowerCaseNames bool
}

// SameName reports whether two database names or patterns are the same one to
// the server.
func (in GrantNaming) SameName(a string, b string) bool {
	if in.LowerCaseNames {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// ReadGrantNaming asks the server how it reads database names in grants.
// Servers without a variable (MariaDB has no partial_revokes) report it unset.
func ReadGrantNaming(gormDB *gorm.DB) (GrantNaming, error) {
	var naming GrantNaming
	var variables []struct {
		Name  string `gorm:"column:Variable_name"`
		Value string `gorm:"column:Value"`
	}

	query := "SHOW GLOBAL VARIABLES WHERE Variable_name IN ('partial_revokes', 'lower_case_table_names')"
	if err := gormDB.Raw(query).Scan(&variables).Error; err != nil {
		return naming, fmt.Errorf("reading server variables: %w", err)
	}

	for _, variable := range variables {
		switch variable.Name {
		case "partial_revokes":
			naming.PartialRevokes = variable.Value == "ON"
		case "lower_case_table_names":
			naming.LowerCaseNames = variable.Value != "0"
		}
	}
	return naming, nil
}

// DatabaseRecords returns the ledger rows for a database name. The column's
// collation may ignore case, so compare DatabaseName before relying on a row.
func DatabaseRecords(gormDB *gorm.DB, name string) ([]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "database_name = ?", name).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	return records, nil
}

// UserRecords returns the ledger rows for a user name. The column's collation
// may ignore case, so compare Username before relying on a row.
func UserRecords(gormDB *gorm.DB, name string) ([]ManagedUser, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "username = ?", name).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	return records, nil
}

// A resource's ledger row, keyed by its UID, says what belongs to it. Before
// creating or renaming anything it also writes a row under one of these keys,
// naming what is about to exist, so that an interrupted step can be finished.
// No UID has this form.

// CreateKey is the key of the row noting that a resource is about to create
// what it names.
func CreateKey(uid string) string { return intentKey("cr:", uid) }

// IsCreateKey reports whether the key is one CreateKey gives.
func IsCreateKey(key string) bool { return strings.HasPrefix(key, "cr:") }

// RenameKey is the key of the row noting that a resource is about to rename its
// account to the one it names.
func RenameKey(uid string) string { return intentKey("rn:", uid) }

func intentKey(prefix string, uid string) string {
	key := prefix + strings.ReplaceAll(uid, "-", "")
	// The size of the uuid column.
	if len(key) > 36 {
		key = key[:36]
	}
	return key
}

// DatabaseRows returns the ledger rows with any of the keys, by key.
func DatabaseRows(gormDB *gorm.DB, keys ...string) (map[string]ManagedDatabase, error) {
	var records []ManagedDatabase
	if err := gormDB.Find(&records, "uuid IN ?", keys).Error; err != nil {
		return nil, fmt.Errorf("reading the database ownership ledger: %w", err)
	}
	rows := map[string]ManagedDatabase{}
	for _, record := range records {
		rows[record.Uuid] = record
	}
	return rows, nil
}

// UserRows returns the ledger rows with any of the keys, by key.
func UserRows(gormDB *gorm.DB, keys ...string) (map[string]ManagedUser, error) {
	var records []ManagedUser
	if err := gormDB.Find(&records, "uuid IN ?", keys).Error; err != nil {
		return nil, fmt.Errorf("reading the user ownership ledger: %w", err)
	}
	rows := map[string]ManagedUser{}
	for _, record := range records {
		rows[record.Uuid] = record
	}
	return rows, nil
}

// DeleteDatabaseRows removes the ledger rows with any of the keys.
func DeleteDatabaseRows(gormDB *gorm.DB, keys ...string) error {
	if err := gormDB.Delete(&ManagedDatabase{}, "uuid IN ?", keys).Error; err != nil {
		return fmt.Errorf("removing database ownership records: %w", err)
	}
	return nil
}

// DeleteUserRows removes the ledger rows with any of the keys.
func DeleteUserRows(gormDB *gorm.DB, keys ...string) error {
	if err := gormDB.Delete(&ManagedUser{}, "uuid IN ?", keys).Error; err != nil {
		return fmt.Errorf("removing user ownership records: %w", err)
	}
	return nil
}

// RecordDatabase writes record and removes every other claim on its database
// name. Call it only when that is proven: just after creating the database, or
// while it does not exist. sameName reports whether a recorded name is this
// database. own lists further keys of the same resource, whose rows are kept.
func RecordDatabase(gormDB *gorm.DB, record ManagedDatabase, sameName func(string) bool, own ...string) error {
	others, err := DatabaseRecords(gormDB, record.DatabaseName)
	if err != nil {
		return err
	}
	for _, other := range others {
		if other.Uuid != record.Uuid && !slices.Contains(own, other.Uuid) && sameName(other.DatabaseName) {
			if err := gormDB.Delete(&ManagedDatabase{}, "uuid = ?", other.Uuid).Error; err != nil {
				return fmt.Errorf("removing a stale database ownership record: %w", err)
			}
		}
	}

	// Real timestamps: Save() updates first, and MySQL 9.x strict mode rejects
	// a zero date, which also prevents the insert that would follow.
	record.CreatedAt, record.UpdatedAt = time.Now(), time.Now()
	// Save, not Create: the record is still there when an object dropped
	// outside the operator is created again.
	if err := gormDB.Save(&record).Error; err != nil {
		return fmt.Errorf("recording database ownership: %w", err)
	}
	return nil
}

// RecordUser writes record and removes every other claim on its user name. Call
// it only when that is proven: just after creating or renaming the user, or
// while it does not exist. own lists further keys of the same resource, whose
// rows are kept.
func RecordUser(gormDB *gorm.DB, record ManagedUser, own ...string) error {
	others, err := UserRecords(gormDB, record.Username)
	if err != nil {
		return err
	}
	for _, other := range others {
		if other.Uuid != record.Uuid && !slices.Contains(own, other.Uuid) && other.Username == record.Username {
			if err := gormDB.Delete(&ManagedUser{}, "uuid = ?", other.Uuid).Error; err != nil {
				return fmt.Errorf("removing a stale user ownership record: %w", err)
			}
		}
	}

	record.CreatedAt, record.UpdatedAt = time.Now(), time.Now()
	if err := gormDB.Save(&record).Error; err != nil {
		return fmt.Errorf("recording user ownership: %w", err)
	}
	return nil
}

// DatabaseExists looks up a database on the server. It returns the schema when
// found, (nil, nil) when the server confirms it is absent, and an error when
// the server could not be asked.
func DatabaseExists(gormDB *gorm.DB, name string) (*DatabaseSchema, error) {
	var schema DatabaseSchema
	if err := gormDB.Limit(1).Find(&schema, "SCHEMA_NAME = ?", name).Error; err != nil {
		return nil, fmt.Errorf("looking up database %q: %w", name, err)
	}

	if schema.SchemaName == "" {
		return nil, nil
	}
	return &schema, nil
}

// DatabaseEmpty reports whether the database holds no tables, views, routines
// or events.
func DatabaseEmpty(gormDB *gorm.DB, name string) (bool, error) {
	var objects int64
	query := "SELECT (SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?) + " +
		"(SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?) + " +
		"(SELECT COUNT(*) FROM information_schema.EVENTS WHERE EVENT_SCHEMA = ?)"
	if err := gormDB.Raw(query, name, name, name).Scan(&objects).Error; err != nil {
		return false, fmt.Errorf("looking into database %q: %w", name, err)
	}
	return objects == 0, nil
}

// UserExists looks up a user on the server. It returns the user when found,
// (nil, nil) when the server confirms it is absent, and an error when the
// server could not be asked.
func UserExists(gormDB *gorm.DB, name string) (*MySqlUser, error) {
	var user MySqlUser
	if err := gormDB.Limit(1).Find(&user, "user = ?", name).Error; err != nil {
		return nil, fmt.Errorf("looking up user %q: %w", name, err)
	}

	if user.User == "" {
		return nil, nil
	}
	return &user, nil
}
