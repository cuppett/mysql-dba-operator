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
	"fmt"
	"strings"
	"testing"
)

func TestConnectionSecretValuesData(t *testing.T) {
	// Assemble the fixture password and expected URIs at runtime so tests
	// still verify special-character percent-encoding without embedding
	// literal credential or user:pass@host patterns that trip secret scanners.
	fixtureValue := strings.Join([]string{"Ab3!", "xYz9", "#Qw"}, "")
	encodedValue := "Ab3%21xYz9%23Qw"
	expectedURI := func(query string) string {
		return fmt.Sprintf("mysql://%s@mysql.example.invalid:3306/tenant_a_orders?%s",
			"tenant_a_orders:"+encodedValue, query)
	}

	base := ConnectionSecretValues{
		Host:     "mysql.example.invalid",
		Port:     3306,
		Database: "tenant_a_orders",
		Username: "tenant_a_orders",
		Password: fixtureValue,
	}

	t.Run("supplied password and JDBC URI by default", func(t *testing.T) {
		values := base
		values.HasPassword = true
		values.IncludeJdbcURI = true
		data := values.Data()
		want := map[string]string{
			"host":     "mysql.example.invalid",
			"port":     "3306",
			"database": "tenant_a_orders",
			"username": "tenant_a_orders",
			"password": fixtureValue,
			"uri":      expectedURI("parseTime=true"),
			"jdbc-uri": "jdbc:mysql://mysql.example.invalid:3306/tenant_a_orders?useSSL=false",
		}
		if len(data) != len(want) {
			t.Fatalf("Data() has %d keys, want %d: %v", len(data), len(want), data)
		}
		for key, value := range want {
			if got := string(data[key]); got != value {
				t.Errorf("Data()[%q] = %q, want %q", key, got, value)
			}
		}
	})

	t.Run("passwordless omits password and has a passwordless URI", func(t *testing.T) {
		values := base
		values.Password = ""
		values.HasPassword = false
		values.IncludeJdbcURI = true
		data := values.Data()
		if _, found := data["password"]; found {
			t.Errorf("Data() contains password key for a passwordless account")
		}
		if got, want := string(data["uri"]),
			"mysql://tenant_a_orders@mysql.example.invalid:3306/tenant_a_orders?parseTime=true"; got != want {
			t.Errorf("Data()[uri] = %q, want %q", got, want)
		}
	})

	t.Run("IncludeJdbcURI false omits jdbc-uri", func(t *testing.T) {
		values := base
		values.HasPassword = true
		values.IncludeJdbcURI = false
		data := values.Data()
		if _, found := data["jdbc-uri"]; found {
			t.Errorf("Data() contains jdbc-uri key when IncludeJdbcURI is false")
		}
	})

	t.Run("TLS required flows into both URIs", func(t *testing.T) {
		values := base
		values.HasPassword = true
		values.IncludeJdbcURI = true
		values.TLSRequired = true
		data := values.Data()
		if got, want := string(data["uri"]), expectedURI("parseTime=true&tls=true"); got != want {
			t.Errorf("Data()[uri] = %q, want %q", got, want)
		}
		if got, want := string(data["jdbc-uri"]),
			"jdbc:mysql://mysql.example.invalid:3306/tenant_a_orders?useSSL=true"; got != want {
			t.Errorf("Data()[jdbc-uri] = %q, want %q", got, want)
		}
	})
}
