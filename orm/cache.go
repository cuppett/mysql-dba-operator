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
	"time"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

// ConnectionDefinition is what is kept for one AdminConnection: an open
// connection, or why one could not be made.
type ConnectionDefinition struct {
	mysql.Config
	*gorm.DB
	// AdminConnection names it, as namespace/name.
	AdminConnection string
	// Limits are those of the pool in DB, and say whether the server has
	// stopped answering on it.
	Limits *Limits
	// Failure, when set, is why the last attempt with Config failed, at
	// FailedAt. There is then no DB.
	Failure  error
	FailedAt time.Time
}
