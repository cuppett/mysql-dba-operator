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
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// privilegeNames maps each mysql.db privilege column to its privilege.
var privilegeNames = map[string]string{
	"Select_priv":              "SELECT",
	"Insert_priv":              "INSERT",
	"Update_priv":              "UPDATE",
	"Delete_priv":              "DELETE",
	"Create_priv":              "CREATE",
	"Drop_priv":                "DROP",
	"Grant_priv":               "GRANT OPTION",
	"References_priv":          "REFERENCES",
	"Index_priv":               "INDEX",
	"Alter_priv":               "ALTER",
	"Create_tmp_table_priv":    "CREATE TEMPORARY TABLES",
	"Lock_tables_priv":         "LOCK TABLES",
	"Create_view_priv":         "CREATE VIEW",
	"Show_view_priv":           "SHOW VIEW",
	"Create_routine_priv":      "CREATE ROUTINE",
	"Alter_routine_priv":       "ALTER ROUTINE",
	"Execute_priv":             "EXECUTE",
	"Event_priv":               "EVENT",
	"Trigger_priv":             "TRIGGER",
	"Delete_history_priv":      "DELETE HISTORY",
	"Show_create_routine_priv": "SHOW CREATE ROUTINE",
}

const allPrivileges = "ALL PRIVILEGES"

// Limits of status.grants. Older CustomResourceDefinitions enforce them too.
const (
	maxStatusGrants      = 64
	maxStatusGrantLength = 256
)

// errNoSuchGrant is the server error for revoking a grant that is not there.
const errNoSuchGrant = 1141

// wantedGrant is what the spec calls for on one database.
type wantedGrant struct {
	database *mysqlv2alpha1.Database
	pattern  string
	// entries are the spec permissions this grant satisfies.
	entries []mysqlv2alpha1.DatabasePermission
	// all means every privilege; otherwise privileges lists them.
	all        bool
	privileges sets.Set[string]
}

func (w *wantedGrant) add(permission mysqlv2alpha1.DatabasePermission) {
	w.entries = append(w.entries, permission)
	if w.privileges == nil {
		w.privileges = sets.New[string]()
	}
	for _, privilege := range permission.Grants {
		switch privilege = strings.ToUpper(privilege); privilege {
		case "ALL", allPrivileges, "ALL_PRIVILEGES":
			w.all = true
		case "USAGE":
			// Grants nothing.
		default:
			w.privileges.Insert(privilege)
		}
	}
	// A permission without a list means everything.
	if len(permission.Grants) == 0 {
		w.all = true
	}
}

// privilegeColumn is the mysql.db column of a one word privilege.
func privilegeColumn(privilege string) string {
	return privilege[:1] + strings.ToLower(privilege[1:]) + "_priv"
}

// grantChange is what has to happen to the grant on one database.
type grantChange struct {
	want  *wantedGrant
	grant []string
	// revoke lists privileges held but not wanted.
	revoke []string
	// reset means something is held that cannot be named, so the whole grant
	// is revoked before granting.
	reset bool
}

// diffGrants compares the grants held on the server with the wanted ones. It
// returns the changes needed on the wanted databases, and the held grants that
// nothing calls for.
func diffGrants(naming orm.GrantNaming, wanted []*wantedGrant,
	held []orm.DatabaseGrant) ([]grantChange, []orm.DatabaseGrant) {

	fold := foldPattern(naming)
	onServer := map[string]orm.DatabaseGrant{}
	for _, grant := range held {
		onServer[fold(grant.Db)] = grant
	}

	var changes []grantChange
	for _, want := range wanted {
		// Nothing but USAGE: the server keeps no entry.
		if !want.all && want.privileges.Len() == 0 {
			continue
		}
		key := fold(want.pattern)
		current, exists := onServer[key]
		delete(onServer, key)

		change := grantChange{want: want}
		if want.all {
			complete := exists
			for column, set := range current.Columns {
				if column != orm.GrantOptionColumn && !set {
					complete = false
				}
			}
			if !complete {
				change.grant = []string{allPrivileges}
			}
		} else {
			for _, privilege := range sets.List(want.privileges) {
				if !current.Columns[privilegeColumn(privilege)] {
					change.grant = append(change.grant, privilege)
				}
			}
		}

		wantedColumns := sets.New[string]()
		for privilege := range want.privileges {
			wantedColumns.Insert(privilegeColumn(privilege))
		}
		for column, set := range current.Columns {
			if !set || (column != orm.GrantOptionColumn && (want.all || wantedColumns.Has(column))) {
				continue
			}
			if name, known := privilegeNames[column]; known {
				change.revoke = append(change.revoke, name)
			} else {
				change.reset = true
			}
		}
		sort.Strings(change.revoke)

		if change.reset {
			change.revoke = nil
			change.grant = sets.List(want.privileges)
			if want.all {
				change.grant = []string{allPrivileges}
			}
		}
		if len(change.grant) > 0 || len(change.revoke) > 0 {
			changes = append(changes, change)
		}
	}

	var stale []orm.DatabaseGrant
	for _, grant := range held {
		if _, unwanted := onServer[fold(grant.Db)]; unwanted {
			stale = append(stale, grant)
		}
	}
	return changes, stale
}

// foldPattern makes patterns comparable the way the server stores them.
func foldPattern(naming orm.GrantNaming) func(string) string {
	return func(pattern string) string {
		if naming.LowerCaseNames {
			return strings.ToLower(pattern)
		}
		return pattern
	}
}

// revokeDatabaseGrant removes the grant an account holds on one stored pattern.
// A grant that is already gone is not an error.
func revokeDatabaseGrant(db *gorm.DB, grantee string, grant orm.DatabaseGrant) error {
	target := " ON " + mysqlv2alpha1.QuoteIdentifier(grant.Db) + ".* FROM " + grantee
	err := ignoreNoSuchGrant(db.Exec("REVOKE " + allPrivileges + target).Error)
	if err == nil && grant.Columns[orm.GrantOptionColumn] {
		err = ignoreNoSuchGrant(db.Exec("REVOKE GRANT OPTION" + target).Error)
	}
	if err != nil {
		return fmt.Errorf("revoking the grant on %q: %w", grant.Db, err)
	}
	return nil
}

func ignoreNoSuchGrant(err error) error {
	var serverError *mysql.MySQLError
	if errors.As(err, &serverError) && serverError.Number == errNoSuchGrant {
		return nil
	}
	return err
}

// removeDatabaseGrants removes every database-level grant on the database, from
// every account. The server keeps them after DROP DATABASE, where they would
// apply to the next database of the same name.
func removeDatabaseGrants(db *gorm.DB, name string) error {
	naming, err := orm.ReadGrantNaming(db)
	if err != nil {
		return err
	}

	patterns := []string{mysqlv2alpha1.DatabaseGrantPattern(name, false)}
	// The literal name is how earlier versions, and partial_revokes servers,
	// store it. Read as a pattern, a name with a backslash is a different one.
	if patterns[0] != name && !strings.Contains(name, `\`) {
		patterns = append(patterns, name)
	}
	if naming.LowerCaseNames {
		for i := range patterns {
			patterns[i] = strings.ToLower(patterns[i])
		}
	}

	grants, err := orm.DatabaseGrantsOn(db, patterns)
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if err := revokeDatabaseGrant(db, grantee(grant), grant); err != nil {
			return err
		}
	}
	return nil
}

// grantee names the account or role holding a grant.
func grantee(grant orm.DatabaseGrant) string {
	user := "'" + mysqlv2alpha1.Escape(grant.User) + "'"
	switch {
	case grant.Host != "":
		return user + "@'" + mysqlv2alpha1.Escape(grant.Host) + "'"
	case grant.User == "PUBLIC":
		// MariaDB's PUBLIC has no host, and neither do its roles.
		return "PUBLIC"
	default:
		return user
	}
}

// abandonable reports whether a resource being deleted gives up its finalizer
// without touching the server: its AdminConnection is gone, or it may not use
// it. adminConnection and err are the results of GetAdminConnection.
func abandonable(adminConnection *mysqlv2alpha1.AdminConnection, err error) bool {
	if err != nil {
		return mysqlv2alpha1.IsNamespaceNotPermitted(err)
	}
	return adminConnection == nil
}

const messageFinalizeFailed = "Unable to finalize; will retry."

// withheldGrant is a spec permission that cannot be granted now, and why.
type withheldGrant struct {
	database string
	reason   string
	message  string
}

// planGrants sorts the spec permissions into those that can be granted and
// those that cannot. A grant requires a Database resource on the same
// AdminConnection, whose database exists on the server and is recorded as its
// own. An error means that could not be determined.
func (r *DatabaseUserReconciler) planGrants(ctx context.Context, loop *UserLoopContext,
	naming orm.GrantNaming) ([]*wantedGrant, []withheldGrant, error) {

	var wanted []*wantedGrant
	var withheld []withheldGrant
	byPattern := map[string]*wantedGrant{}
	fold := foldPattern(naming)
	adminConnection := client.ObjectKeyFromObject(loop.adminConnection)

	for _, permission := range loop.instance.Spec.DatabasePermissions {
		withhold := func(reason string, message string) {
			withheld = append(withheld, withheldGrant{database: permission.Name, reason: reason, message: message})
		}

		database := &mysqlv2alpha1.Database{}
		key := types.NamespacedName{Namespace: loop.instance.Namespace, Name: permission.Name}
		if err := r.Client.Get(ctx, key, database); err != nil {
			if apierrors.IsNotFound(err) {
				withhold(mysqlv2alpha1.DatabaseUserReasonDatabaseNotFound, "there is no Database resource of this name")
				continue
			}
			return nil, nil, fmt.Errorf("fetching Database %s: %w", key, err)
		}

		if database.DeletionTimestamp != nil {
			withhold(mysqlv2alpha1.DatabaseUserReasonDatabaseDeleting, "the Database is being deleted")
			continue
		}
		if database.Spec.AdminConnection.Resolve(database.Namespace) != adminConnection {
			withhold(mysqlv2alpha1.DatabaseUserReasonAdminConnectionMismatch,
				"the Database uses a different AdminConnection")
			continue
		}

		schema, err := orm.DatabaseExists(loop.db, database.EffectiveName())
		if err != nil {
			return nil, nil, err
		}
		if schema == nil {
			withhold(mysqlv2alpha1.DatabaseUserReasonDatabaseNotCreated, "the database does not exist on the server")
			continue
		}

		recorded, err := loop.adminConnection.DatabaseRecorded(loop.db, loop.clusterID, database)
		if err != nil {
			return nil, nil, err
		}
		if !recorded {
			withhold(mysqlv2alpha1.DatabaseUserReasonDatabaseNotOwned,
				"the database on the server does not belong to this Database")
			continue
		}

		pattern := mysqlv2alpha1.DatabaseGrantPattern(database.EffectiveName(), naming.PartialRevokes)
		if utf8.RuneCountInString(pattern) > mysqlv2alpha1.MaxGrantPatternLength {
			withhold(mysqlv2alpha1.DatabaseUserReasonDatabaseNameTooLong, fmt.Sprintf(
				"a grant for only this database needs more than %d characters once `_` and `\\` are escaped",
				mysqlv2alpha1.MaxGrantPatternLength))
			continue
		}

		want := byPattern[fold(pattern)]
		if want == nil {
			want = &wantedGrant{database: database, pattern: pattern}
			byPattern[fold(pattern)] = want
			wanted = append(wanted, want)
		}
		want.add(permission)
	}

	return wanted, withheld, nil
}

// syncGrants makes the user's database grants on the server match the spec, and
// reports whether it changed any. Nothing is changed unless everything that
// decides the outcome could be read.
func (r *DatabaseUserReconciler) syncGrants(ctx context.Context, loop *UserLoopContext) (bool, error) {

	naming, err := orm.ReadGrantNaming(loop.db)
	if err != nil {
		return false, err
	}
	wanted, withheld, err := r.planGrants(ctx, loop, naming)
	if err != nil {
		return false, err
	}
	held, err := orm.AccountDatabaseGrants(loop.db, loop.instance.Status.Username, loop.host)
	if err != nil {
		return false, err
	}

	changes, stale := diffGrants(naming, wanted, held)
	account := mysqlv2alpha1.QuotedAccount(loop.instance.Status.Username, loop.host)
	changed := len(changes) > 0 || len(stale) > 0
	if changed {
		r.Log.Info("Permissions difference.", "Host", loop.adminConnection.Spec.Host,
			"Name", loop.instance.Status.Username)
	}

	// Grant what is missing first, so that access that should stay is never
	// interrupted, then take away what should not be there.
	var failures []error
	failed := sets.New[*wantedGrant]()
	for _, change := range changes {
		on := " ON " + mysqlv2alpha1.QuoteIdentifier(change.want.pattern) + ".* "

		if change.reset {
			for _, grant := range held {
				if foldPattern(naming)(grant.Db) == foldPattern(naming)(change.want.pattern) {
					if err := revokeDatabaseGrant(loop.db, account, grant); err != nil {
						return true, err
					}
				}
			}
		}

		if len(change.grant) > 0 {
			query := "GRANT " + strings.Join(change.grant, ", ") + on + "TO " + account
			if err := r.runStmt(loop, query); err != nil {
				failures = append(failures, err)
				failed.Insert(change.want)
				for _, entry := range change.want.entries {
					withheld = append(withheld, withheldGrant{
						database: entry.Name,
						reason:   mysqlv2alpha1.DatabaseUserReasonGrantFailed,
						message:  "the server rejected the grant",
					})
				}
			} else if err := r.confirmGrant(loop, account, change.want); err != nil {
				return true, err
			}
		}

		if len(change.revoke) > 0 {
			query := "REVOKE " + strings.Join(change.revoke, ", ") + on + "FROM " + account
			if err := ignoreNoSuchGrant(r.runStmt(loop, query)); err != nil {
				return true, err
			}
		}
	}
	for _, grant := range stale {
		if err := revokeDatabaseGrant(loop.db, account, grant); err != nil {
			return true, err
		}
	}

	statements, err := r.showGrants(loop)
	if err != nil {
		return changed, errors.Join(append(failures, err)...)
	}
	loop.instance.Status.Grants = statements
	var applied []mysqlv2alpha1.DatabasePermission
	for _, want := range wanted {
		if !failed.Has(want) {
			applied = append(applied, want.entries...)
		}
	}
	loop.instance.Status.DatabasePermissions = applied
	setPermissionsCondition(loop.instance, withheld)

	return changed, errors.Join(failures...)
}

// confirmGrant checks, after a grant, that the database is still there and
// still belongs to its Database resource, and takes the grant back if not.
func (r *DatabaseUserReconciler) confirmGrant(loop *UserLoopContext, account string, want *wantedGrant) error {

	schema, err := orm.DatabaseExists(loop.db, want.database.EffectiveName())
	if err != nil {
		return err
	}
	recorded := false
	if schema != nil {
		recorded, err = loop.adminConnection.DatabaseRecorded(loop.db, loop.clusterID, want.database)
		if err != nil {
			return err
		}
	}
	if recorded {
		return nil
	}

	if err := revokeDatabaseGrant(loop.db, account, orm.DatabaseGrant{Db: want.pattern}); err != nil {
		return err
	}
	return fmt.Errorf("database %q changed while it was being granted", want.database.EffectiveName())
}

// showGrants returns what SHOW GRANTS reports for the user, sorted and within
// the limits of status.grants.
func (r *DatabaseUserReconciler) showGrants(loop *UserLoopContext) ([]string, error) {

	var results []map[string]interface{}
	showQuery := "SHOW GRANTS FOR " + mysqlv2alpha1.QuotedAccount(loop.instance.Status.Username, loop.host)

	tx := loop.db.Raw(showQuery).Scan(&results)
	if tx.Error != nil {
		r.Log.Error(tx.Error, "Failed to get user grants", "Host",
			loop.adminConnection.Spec.Host, "DatabaseUser", client.ObjectKeyFromObject(loop.instance),
			"Name", loop.instance.Status.Username)
		return nil, tx.Error
	}

	var statements []string
	for i, row := range results {
		// Drop the first one in the results.
		// It's usually a useless GRANT USAGE statement.
		if i == 0 {
			continue
		}
		for _, value := range row {
			statements = append(statements, withoutAuthentication(fmt.Sprintf("%v", value)))
		}
	}

	return boundStatements(statements), nil
}

// withoutAuthentication cuts a line of SHOW GRANTS before the account's
// authentication. MariaDB prints the password hash there, on a line that is not
// always the first one.
func withoutAuthentication(statement string) string {
	statement, _, _ = strings.Cut(statement, " IDENTIFIED ")
	return statement
}

func boundStatements(statements []string) []string {
	sort.Strings(statements)
	if len(statements) > maxStatusGrants {
		statements = statements[:maxStatusGrants]
	}
	for i, statement := range statements {
		if runes := []rune(statement); len(runes) > maxStatusGrantLength {
			statements[i] = string(runes[:maxStatusGrantLength])
		}
	}
	return statements
}

// setPermissionsCondition records whether every spec permission is granted.
func setPermissionsCondition(instance *mysqlv2alpha1.DatabaseUser, withheld []withheldGrant) {

	if len(instance.Spec.DatabasePermissions) == 0 {
		meta.RemoveStatusCondition(&instance.Status.Conditions, mysqlv2alpha1.DatabaseUserPermissionsGranted)
		return
	}

	condition := metav1.Condition{
		Type:               mysqlv2alpha1.DatabaseUserPermissionsGranted,
		Status:             metav1.ConditionTrue,
		Reason:             mysqlv2alpha1.DatabaseUserReasonPermissionsApplied,
		Message:            "All database permissions are granted.",
		ObservedGeneration: instance.Generation,
	}
	if len(withheld) > 0 {
		details := make([]string, 0, len(withheld))
		for _, grant := range withheld {
			details = append(details, grant.database+": "+grant.message)
		}
		condition.Status = metav1.ConditionFalse
		condition.Reason = withheld[0].reason
		condition.Message = "Not granted: " + strings.Join(details, "; ")
	}
	meta.SetStatusCondition(&instance.Status.Conditions, condition)
}
