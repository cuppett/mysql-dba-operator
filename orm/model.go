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
