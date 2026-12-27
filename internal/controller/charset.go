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
	"slices"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// charsetNamed returns the server's character set of the name, or nil.
func charsetNamed(server *mysqlv2alpha1.AdminConnectionStatus, name string) *mysqlv2alpha1.Charset {
	for i := range server.AvailableCharsets {
		if server.AvailableCharsets[i].Name == name {
			return &server.AvailableCharsets[i]
		}
	}
	return nil
}

// listsCollation reports whether the collation is in the character set's list,
// which does not hold every default.
func listsCollation(charset *mysqlv2alpha1.Charset, collation string) bool {
	return slices.ContainsFunc(charset.Collations, func(entry mysqlv2alpha1.Collation) bool {
		return entry.Name == collation
	})
}

// effectiveCharset is the character set and collation a database of this spec
// is to have: each as given; a missing collation is the character set's
// default; a missing character set is the one the collation belongs to; and
// with neither, they are the server's defaults. Whichever the server has
// nothing for is empty.
func effectiveCharset(spec *mysqlv2alpha1.DatabaseSpec,
	server *mysqlv2alpha1.AdminConnectionStatus) (charset string, collation string) {

	switch {
	case spec.CharacterSet != "" && spec.Collate != "":
		return spec.CharacterSet, spec.Collate
	case spec.CharacterSet != "":
		if found := charsetNamed(server, spec.CharacterSet); found != nil {
			collation = found.DefaultCollation
		}
		return spec.CharacterSet, collation
	case spec.Collate != "":
		if spec.Collate == server.Collation {
			return server.CharacterSet, spec.Collate
		}
		for i := range server.AvailableCharsets {
			found := &server.AvailableCharsets[i]
			if found.DefaultCollation == spec.Collate || listsCollation(found, spec.Collate) {
				return found.Name, spec.Collate
			}
		}
		return "", spec.Collate
	default:
		return server.CharacterSet, server.Collation
	}
}

// charsetClauses is what CREATE or ALTER DATABASE takes for the two, leaving
// out an empty one so that the server chooses it.
func charsetClauses(charset string, collation string) string {
	clauses := ""
	if charset != "" {
		clauses += " CHARACTER SET " + charset
	}
	if collation != "" {
		clauses += " COLLATE " + collation
	}
	return clauses
}
