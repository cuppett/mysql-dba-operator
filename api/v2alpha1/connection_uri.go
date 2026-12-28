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
	"net"
	"strconv"
	"strings"
)

// ConnectionURI builds the mysql:// URI for an application connection.
// Username, password and database are percent-encoded as URL components so a
// character in any of them cannot change the URL's structure. An empty
// password produces the passwordless form,
// mysql://<username>@<host>:<port>/<database>, with no colon. The host and port
// are joined with net.JoinHostPort, which brackets IPv6 literals.
func ConnectionURI(username, password, host string, port int32, database string, tlsRequired bool) string {
	var b strings.Builder
	b.WriteString("mysql://")
	b.WriteString(escapeURIComponent(username))
	if password != "" {
		b.WriteString(":")
		b.WriteString(escapeURIComponent(password))
	}
	b.WriteString("@")
	b.WriteString(net.JoinHostPort(host, strconv.Itoa(int(port))))
	b.WriteString("/")
	b.WriteString(escapeURIComponent(database))
	b.WriteString("?parseTime=true")
	if tlsRequired {
		b.WriteString("&tls=true")
	}
	return b.String()
}

// ConnectionJDBCURI builds the jdbc:mysql:// URI. Per JDBC convention it
// carries no credentials: the user and password are supplied separately.
func ConnectionJDBCURI(host string, port int32, database string, tlsRequired bool) string {
	useSSL := "false"
	if tlsRequired {
		useSSL = "true"
	}
	return "jdbc:mysql://" + net.JoinHostPort(host, strconv.Itoa(int(port))) + "/" +
		escapeURIComponent(database) + "?useSSL=" + useSSL
}

const upperHex = "0123456789ABCDEF"

// escapeURIComponent percent-encodes every byte outside RFC 3986's unreserved
// set. That is stricter than net/url's userinfo escaping and keeps `@`, `:`,
// `/`, `%` and other delimiters from changing the URI's structure. It encodes
// the raw input once, so an existing `%` becomes `%25` rather than being
// interpreted.
func escapeURIComponent(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0F])
	}
	return b.String()
}
