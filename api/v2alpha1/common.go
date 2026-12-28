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
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AdminConnectionRef identifies an AdminConnection to manage a database
// server with.
type AdminConnectionRef struct {
	// namespace of the AdminConnection. When empty, the namespace of the
	// referring object is used. It may only be that namespace or the
	// operator's admin namespace.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="namespace must be a valid DNS-1123 label"
	Namespace string `json:"namespace,omitempty"`

	// name of the AdminConnection.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="name must be a valid DNS-1123 label"
	Name string `json:"name,omitempty"`
}

// Resolve returns the name of the referenced AdminConnection as seen from a
// resource in the given namespace.
func (in AdminConnectionRef) Resolve(namespace string) types.NamespacedName {
	if in.Namespace != "" {
		namespace = in.Namespace
	}
	return types.NamespacedName{Namespace: namespace, Name: in.Name}
}

// MaxGrantPatternLength is the longest database pattern, in characters, that
// the server accepts in a database-level GRANT.
const MaxGrantPatternLength = 64

var grantPatternEscaper = strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`)

// DatabaseGrantPattern returns the pattern that names exactly the given
// database in a database-level GRANT or REVOKE. The server reads `_` and `%`
// there as wildcards and `\` as the escape character, so all three are escaped.
// With partial_revokes enabled MySQL reads the name literally, and it must be
// left as it is.
//
// The result is not quoted. It is not for CREATE, ALTER or DROP DATABASE, which
// take a plain identifier.
func DatabaseGrantPattern(name string, partialRevokes bool) string {
	if partialRevokes {
		return name
	}
	return grantPatternEscaper.Replace(name)
}

// QuoteIdentifier quotes a name for use as an SQL identifier.
func QuoteIdentifier(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// SecretKeySource locates a value inside a Secret.
type SecretKeySource struct {
	// secretKeyRef is the secret reference to use for looking up the value.
	// +required
	SecretKeyRef *v1.SecretKeySelector `json:"secretKeyRef,omitempty"`
}

// GetSecretRefValue returns the value of a secret in the supplied namespace.
func GetSecretRefValue(ctx context.Context, client client.Client, namespace string, secretSelector *v1.SecretKeySelector) (string, error) {

	// Fetch the Secret instance
	secret, err := GetSecret(ctx, client, namespace, secretSelector)
	if err != nil {
		return "", err
	}
	if data, ok := secret.Data[secretSelector.Key]; ok {
		return string(data), nil
	}
	return "", fmt.Errorf("key %s not found in secret %s", secretSelector.Key, secretSelector.Name)

}

// GetSecret fetches a secret by selector in the supplied namespace.
func GetSecret(ctx context.Context, client client.Client, namespace string, secretSelector *v1.SecretKeySelector) (*v1.Secret, error) {
	var namespacedName types.NamespacedName

	namespacedName.Name = secretSelector.Name
	namespacedName.Namespace = namespace

	// Fetch the Secret instance
	secret := &v1.Secret{}
	err := client.Get(ctx, namespacedName, secret)
	if err != nil {
		return nil, err
	}
	return secret, nil
}

const (
	lowerCharSet   = "abcdedfghijklmnopqrst"
	upperCharSet   = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	specialCharSet = "!@#$%&*"
	numberSet      = "0123456789"
	allCharSet     = lowerCharSet + upperCharSet + specialCharSet + numberSet
)

// GeneratePassword generates a random password of length with at least the
// requested counts of special, numeric and uppercase characters.
func GeneratePassword(length int, specialCount int, numberCount int, upperCount int) string {
	password := strings.Builder{}
	remaining := length

	// Create special characters
	for i := 0; i < specialCount || i < 1 && specialCount > 0; i++ {
		if remaining <= 0 {
			break
		}
		password.WriteString(randomFromSet(specialCharSet))
		remaining--
	}

	// Create numeric characters
	for i := 0; i < numberCount || i < 1 && numberCount > 0; i++ {
		if remaining <= 0 {
			break
		}
		password.WriteString(randomFromSet(numberSet))
		remaining--
	}

	// Create uppercase characters
	for i := 0; i < upperCount || i < 1 && upperCount > 0; i++ {
		if remaining <= 0 {
			break
		}
		password.WriteString(randomFromSet(upperCharSet))
		remaining--
	}

	// Fill the remainder with the full character set
	for i := 0; i < remaining; i++ {
		password.WriteString(randomFromSet(allCharSet))
	}

	// Shuffle
	return shuffleString(password.String())
}

func randomFromSet(characterSet string) string {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(characterSet))))
	if err != nil {
		// rand.Reader failure is effectively fatal; fall back to a
		// deterministic position rather than panicking in the reconcile path.
		return string(characterSet[0])
	}
	return string(characterSet[n.Int64()])
}

func shuffleString(s string) string {
	runes := []rune(s)
	for i := len(runes) - 1; i > 0; i-- {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return s
		}
		j := int(n.Int64())
		runes[i], runes[j] = runes[j], runes[i]
	}
	return string(runes)
}

// QuotedAccount renders the account 'username'@'host' for a statement
// that cannot be prepared with parameters. Both parts are escaped.
func QuotedAccount(username, host string) string {
	return "'" + Escape(username) + "'@'" + Escape(host) + "'"
}

// Escape provides MySQL string escaping for statements that cannot be
// prepared with parameters (usernames/passwords). It is for connections from
// orm.OpenDB, whose sessions read backslash escapes in utf8mb4.
// See: https://stackoverflow.com/questions/31647406/mysql-real-escape-string-equivalent-for-golang
func Escape(sql string) string {
	dest := make([]byte, 0, 2*len(sql))
	var escape byte
	for i := 0; i < len(sql); i++ {
		c := sql[i]

		escape = 0

		switch c {
		case 0: /* Must be escaped for 'mysql' */
			escape = '0'
			break
		case '\n': /* Must be escaped for logs */
			escape = 'n'
			break
		case '\r':
			escape = 'r'
			break
		case '\\':
			escape = '\\'
			break
		case '\'':
			escape = '\''
			break
		case '"': /* Better safe than sorry */
			escape = '"'
			break
		/* Not strictly required by MySQL, but a safety net */
		case '\032':
			escape = 'Z'
			break
		}

		if escape != 0 {
			dest = append(dest, '\\', escape)
		} else {
			dest = append(dest, c)
		}
	}

	return string(dest)
}
