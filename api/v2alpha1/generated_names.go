/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use the file except in compliance with the License.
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
	"crypto/sha256"
	"encoding/base32"
	"strings"
)

// generatedSuffixLength is the length of the suffix appended to a baseName.
// Ten base32 characters carry 50 bits, so two resources are vanishingly
// unlikely to derive the same generated name.
const generatedSuffixLength = 10

// generatedSuffix derives a stable, unique suffix from a resource's UID.
// The same UID always yields the same suffix, so a generated name survives
// operator restarts, failed status writes and interrupted creation: it is
// recomputed, never remembered. The alphabet is A-Z2-7, lowercased, which
// is valid in both database names and usernames.
func generatedSuffix(uid string) string {
	if uid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(uid))
	enc := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:6]))
	if len(enc) > generatedSuffixLength {
		enc = enc[:generatedSuffixLength]
	}
	return enc
}

// GeneratedDatabaseName returns the database name for a baseName and UID:
// baseName, a dash, and the UID-derived suffix. It returns "" when the UID
// is empty, as there is then nothing to derive a suffix from.
func GeneratedDatabaseName(baseName, uid string) string {
	if uid == "" {
		return ""
	}
	return baseName + "-" + generatedSuffix(uid)
}

// GeneratedUsername returns the username for a baseName and UID, as
// GeneratedDatabaseName does for database names.
func GeneratedUsername(baseName, uid string) string {
	if uid == "" {
		return ""
	}
	return baseName + "-" + generatedSuffix(uid)
}

// EffectiveName returns the database name this resource manages: spec.name
// when set, otherwise the name generated from spec.baseName and the
// resource's UID.
func (d *Database) EffectiveName() string {
	if d.Spec.Name != "" {
		return d.Spec.Name
	}
	return GeneratedDatabaseName(d.Spec.BaseName, string(d.UID))
}

// EffectiveHost returns the host part of the account this resource
// manages: spec.host when set, otherwise '%' (any host).
func (u *DatabaseUser) EffectiveHost() string {
	if u.Spec.Host != "" {
		return u.Spec.Host
	}
	return "%"
}

// EffectiveUsername returns the username this resource manages: spec.username
// when set, otherwise the name generated from spec.baseName and the
// resource's UID.
func (u *DatabaseUser) EffectiveUsername() string {
	if u.Spec.Username != "" {
		return u.Spec.Username
	}
	return GeneratedUsername(u.Spec.BaseName, string(u.UID))
}
