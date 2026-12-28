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

package controller

import (
	"strconv"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// ConnectionSecretValues are the values projected into a Connection's output
// Secret. It is pure data so the URI construction can be tested on its own.
type ConnectionSecretValues struct {
	Host           string
	Port           int32
	Database       string
	Username       string
	Password       string
	HasPassword    bool
	TLSRequired    bool
	IncludeJdbcURI bool
}

// URI returns the mysql:// URI for these values.
func (in ConnectionSecretValues) URI() string {
	password := ""
	if in.HasPassword {
		password = in.Password
	}
	return mysqlv2alpha1.ConnectionURI(in.Username, password, in.Host, in.Port, in.Database, in.TLSRequired)
}

// JDBCURI returns the jdbc:mysql:// URI for these values.
func (in ConnectionSecretValues) JDBCURI() string {
	return mysqlv2alpha1.ConnectionJDBCURI(in.Host, in.Port, in.Database, in.TLSRequired)
}

// Data returns the Secret data map for these values. The password key is
// present only when HasPassword is set, and jdbc-uri only when IncludeJdbcURI
// is set.
func (in ConnectionSecretValues) Data() map[string][]byte {
	data := map[string][]byte{
		"host":     []byte(in.Host),
		"port":     []byte(strconv.Itoa(int(in.Port))),
		"database": []byte(in.Database),
		"username": []byte(in.Username),
		"uri":      []byte(in.URI()),
	}
	if in.HasPassword {
		data["password"] = []byte(in.Password)
	}
	if in.IncludeJdbcURI {
		data["jdbc-uri"] = []byte(in.JDBCURI())
	}
	return data
}
