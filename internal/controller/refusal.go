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
	"errors"
	"fmt"
)

// errNoAdminNamespace stops a controller from starting without being told the
// admin namespace, which would leave every AdminConnection usable only from its
// own namespace.
var errNoAdminNamespace = errors.New("the admin namespace is not set")

// refusalMessage says what a namespace may use. It is the same for every
// refusal, so it tells nothing about what exists elsewhere.
func refusalMessage(adminNamespace string) string {
	return fmt.Sprintf("Namespace not permitted to use the referenced AdminConnection. Use one in this "+
		"namespace, or one in the admin namespace %q that lists this namespace in allowedNamespaces.",
		adminNamespace)
}
