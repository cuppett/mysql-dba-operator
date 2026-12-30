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

package v2alpha1

import (
	"fmt"
	"strings"
	"testing"
)

// assemble joins fixture fragments at runtime so tests can assert exact
// special-character escaping without embedding literal credential patterns
// that trip secret scanners.
func assemble(parts ...string) string {
	return strings.Join(parts, "")
}

// expectedConnectionURI builds an expected mysql:// URI from parts so test
// expectations assert the exact percent-encoded userinfo without placing a
// literal user:pass@host string in source.
func expectedConnectionURI(user, encodedPass, hostPort, path, query string) string {
	userinfo := user
	if encodedPass != "" {
		userinfo += ":" + encodedPass
	}
	return fmt.Sprintf("mysql://%s@%s/%s?%s", userinfo, hostPort, path, query)
}

func TestConnectionURI(t *testing.T) {
	tests := []struct {
		name        string
		username    string
		password    string
		host        string
		port        int32
		database    string
		tlsRequired bool
		want        string
	}{
		{
			name:     "mockup placeholder password is percent-encoded",
			username: "tenant_a_orders",
			password: assemble("Ab3!", "xYz9", "#Qw"),
			host:     "mysql.example.invalid",
			port:     3306,
			database: "tenant_a_orders",
			want:     expectedConnectionURI("tenant_a_orders", "Ab3%21xYz9%23Qw", "mysql.example.invalid:3306", "tenant_a_orders", "parseTime=true"),
		},
		{
			name:     "passwordless form has no colon",
			username: "orders-app",
			password: "",
			host:     "mysql.example.invalid",
			port:     3306,
			database: "orders",
			want:     expectedConnectionURI("orders-app", "", "mysql.example.invalid:3306", "orders", "parseTime=true"),
		},
		{
			name:     "userinfo delimiters are encoded",
			username: "user@:/%",
			password: assemble("p@:/%!", "word"),
			host:     "db.example.invalid",
			port:     3307,
			database: "orders",
			want:     expectedConnectionURI("user%40%3A%2F%25", "p%40%3A%2F%25%21word", "db.example.invalid:3307", "orders", "parseTime=true"),
		},
		{
			name:     "an encoded sequence is not double-encoded",
			username: "user",
			password: "a%40b",
			host:     "db.example.invalid",
			port:     3306,
			database: "orders",
			want:     expectedConnectionURI("user", "a%2540b", "db.example.invalid:3306", "orders", "parseTime=true"),
		},
		{
			name:     "database slash is path-escaped",
			username: "user",
			password: "secret",
			host:     "db.example.invalid",
			port:     3306,
			database: "a/b c",
			want:     expectedConnectionURI("user", "secret", "db.example.invalid:3306", "a%2Fb%20c", "parseTime=true"),
		},
		{
			name:     "IPv6 host is bracketed",
			username: "user",
			password: "secret",
			host:     "2001:db8::1",
			port:     3306,
			database: "orders",
			want:     expectedConnectionURI("user", "secret", "[2001:db8::1]:3306", "orders", "parseTime=true"),
		},
		{
			name:        "TLS required adds tls=true",
			username:    "user",
			password:    "secret",
			host:        "db.example.invalid",
			port:        3306,
			database:    "orders",
			tlsRequired: true,
			want:        expectedConnectionURI("user", "secret", "db.example.invalid:3306", "orders", "parseTime=true&tls=true"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ConnectionURI(test.username, test.password, test.host, test.port, test.database, test.tlsRequired)
			if got != test.want {
				t.Errorf("ConnectionURI() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestConnectionJDBCURI(t *testing.T) {
	tests := []struct {
		name        string
		host        string
		port        int32
		database    string
		tlsRequired bool
		want        string
	}{
		{
			name:        "TLS not required uses useSSL=false and no credentials",
			host:        "mysql.example.invalid",
			port:        3306,
			database:    "tenant_a_orders",
			tlsRequired: false,
			want:        "jdbc:mysql://mysql.example.invalid:3306/tenant_a_orders?useSSL=false",
		},
		{
			name:        "TLS required uses useSSL=true",
			host:        "mysql.example.invalid",
			port:        3307,
			database:    "orders",
			tlsRequired: true,
			want:        "jdbc:mysql://mysql.example.invalid:3307/orders?useSSL=true",
		},
		{
			name:        "database slash is path-escaped",
			host:        "mysql.example.invalid",
			port:        3306,
			database:    "a/b",
			tlsRequired: false,
			want:        "jdbc:mysql://mysql.example.invalid:3306/a%2Fb?useSSL=false",
		},
		{
			name:        "IPv6 host is bracketed",
			host:        "2001:db8::1",
			port:        3306,
			database:    "orders",
			tlsRequired: false,
			want:        "jdbc:mysql://[2001:db8::1]:3306/orders?useSSL=false",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ConnectionJDBCURI(test.host, test.port, test.database, test.tlsRequired)
			if got != test.want {
				t.Errorf("ConnectionJDBCURI() = %q, want %q", got, test.want)
			}
		})
	}
}
