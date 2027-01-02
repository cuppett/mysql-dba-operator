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

// Which account and which database on a server belong to a resource.
//
// The ledger row keyed by a resource's UID says so. Creating and renaming
// cannot be done in one step with writing that row, so a second row is written
// first, naming what is about to exist. However far a step gets, the two rows
// and what the server holds say how to finish or discard it.

package controller

import (
	"context"
	goerrors "errors"
	"fmt"
	"strings"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/go-sql-driver/mysql"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

// serverRefused reports whether the server answered a statement with an error,
// so it did not take effect. After any other failure the outcome is unknown.
func serverRefused(err error) bool {
	var serverError *mysql.MySQLError
	return goerrors.As(err, &serverError)
}

// unclearAccount means it cannot be told which account is the resource's own.
// Nothing is changed while that is so.
type unclearAccount struct{ message string }

func (e *unclearAccount) Error() string { return e.message }

// userLedger is what the ledger holds about one DatabaseUser.
type userLedger struct {
	// recorded is the account that is the resource's own.
	recorded string
	// creating and renaming name the account a step in hand is to produce.
	creating string
	renaming string
}

func readUserLedger(loop *UserLoopContext) (userLedger, error) {
	var ledger userLedger
	uid := string(loop.instance.UID)
	rows, err := orm.UserRows(loop.db, loop.clusterID, uid, orm.CreateKey(uid), orm.RenameKey(uid))
	if err != nil {
		return ledger, err
	}
	name := func(key string) string {
		row, ok := rows[key]
		if !ok || row.Name != loop.instance.Name || row.Namespace != loop.instance.Namespace ||
			!strings.EqualFold(row.Host, loop.host) {
			return ""
		}
		if !row.Trusted {
			// Handled by the caller through the recorded error below.
			return ""
		}
		return row.Username
	}
	for _, row := range rows {
		if !row.Trusted {
			return ledger, untrustedError(orm.TableUsers, row.Uuid, row.ClusterId, row.Username, row.UntrustedReason)
		}
	}
	ledger.recorded = name(uid)
	ledger.creating = name(orm.CreateKey(uid))
	ledger.renaming = name(orm.RenameKey(uid))
	return ledger, nil
}

func userRow(loop *UserLoopContext, key string, username string) orm.ManagedUser {
	return orm.ManagedUser{
		Uuid:      key,
		Namespace: loop.instance.Namespace,
		Name:      loop.instance.Name,
		Username:  username,
		Host:      loop.host,
	}
}

// recordUser notes in the ledger that the named user belongs to this resource.
// Call it only once the user has just been created or renamed to that name, or
// is proven to be its own.
func recordUser(loop *UserLoopContext, username string) error {
	timeout, err := leaseTimeoutFor(loop.adminConnection)
	if err != nil {
		return err
	}
	uid := string(loop.instance.UID)
	return orm.RecordUser(loop.db, loop.clusterID, userRow(loop, uid, username), timeout,
		orm.CreateKey(uid), orm.RenameKey(uid))
}

// noteStep writes, under key, the name a step is about to give an account.
// Call it only while no account has that name.
func noteStep(loop *UserLoopContext, key string, username string) error {
	timeout, err := leaseTimeoutFor(loop.adminConnection)
	if err != nil {
		return err
	}
	return orm.RecordUser(loop.db, loop.clusterID, userRow(loop, key, username), timeout,
		string(loop.instance.UID))
}

// otherUserClaim reports whether another resource's row names the account.
func otherUserClaim(loop *UserLoopContext, username string) (bool, error) {
	records, err := orm.UserRecords(loop.db, loop.clusterID, username, loop.host)
	if err != nil {
		return false, err
	}
	uid := string(loop.instance.UID)
	for _, record := range records {
		if record.Username == username && strings.EqualFold(record.Host, loop.host) {
			if !record.Trusted {
				return false, untrustedError(orm.TableUsers, record.Uuid, record.ClusterId, record.Username, record.UntrustedReason)
			}
			if record.Uuid != uid && record.Uuid != orm.CreateKey(uid) && record.Uuid != orm.RenameKey(uid) {
				return true, nil
			}
		}
	}
	return false, nil
}

// couldBeOwn reports whether the account exists and no other resource has a
// claim on it.
func couldBeOwn(loop *UserLoopContext, username string) (bool, error) {
	if username == "" {
		return false, nil
	}
	user, err := orm.UserExists(loop.db, username, loop.host)
	if err != nil || user == nil {
		return false, err
	}
	// A tombstone of another cluster keeps the account, as in
	// nameFree: an interrupted step here does not claim it.
	foreign, err := orm.UserTombstoneClaims(loop.db, loop.clusterID, username, loop.host)
	if err != nil {
		return false, err
	}
	for _, claim := range foreign {
		if claim.Username == username && strings.EqualFold(claim.Host, loop.host) &&
			claim.ClusterId != loop.clusterID {
			return false, nil
		}
	}
	claimed, err := otherUserClaim(loop, username)
	return !claimed && err == nil, err
}

// mayHaveBeenMade reports whether an account the server refused to create or
// rename to, under a note already there, is one an earlier attempt which got no
// answer has made since. The note then stays for a later pass to settle. A
// failed lookup keeps it too.
func mayHaveBeenMade(loop *UserLoopContext, name string) bool {
	user, err := orm.UserExists(loop.db, name, loop.host)
	return err != nil || user != nil
}

// followLedger makes status.username name the account the ledger shows to be
// the resource's own, as it may not after an interrupted step or a failed status
// write. err means which account that is remains unknown. saveErr is a failure
// to save the status, after which the pass can still use the name.
func (r *DatabaseUserReconciler) followLedger(ctx context.Context, loop *UserLoopContext) (saveErr error, err error) {
	loop.recorded, err = r.ownAccount(loop)
	if err != nil || loop.recorded == "" || loop.recorded == loop.instance.Status.Username {
		return nil, err
	}
	loop.instance.Status.Username = loop.recorded
	return r.saveStatus(ctx, loop), nil
}

// reportOwnershipError records why nothing was done to any account.
func (r *DatabaseUserReconciler) reportOwnershipError(ctx context.Context, loop *UserLoopContext,
	ownErr error) (ctrl.Result, error) {

	var unclear *unclearAccount
	if !goerrors.As(ownErr, &unclear) {
		return ctrl.Result{}, ownErr
	}
	loop.instance.Status.Message = unclear.message
	if len(loop.instance.Spec.DatabasePermissions) > 0 {
		meta.SetStatusCondition(&loop.instance.Status.Conditions, metav1.Condition{
			Type:               mysqlv2alpha1.DatabaseUserPermissionsGranted,
			Status:             metav1.ConditionFalse,
			Reason:             mysqlv2alpha1.DatabaseUserReasonAccountUnclear,
			Message:            unclear.message,
			ObservedGeneration: loop.instance.Generation,
		})
	}
	return ctrl.Result{}, goerrors.Join(ownErr, r.saveStatus(ctx, loop))
}

// ownAccount returns the account the ledger shows to be this resource's, or ""
// when it records none, first finishing or discarding an interrupted creation
// or rename.
func (r *DatabaseUserReconciler) ownAccount(loop *UserLoopContext) (string, error) {

	ledger, err := readUserLedger(loop)
	if err != nil {
		return "", err
	}
	if ledger.renaming != "" {
		if ledger.recorded, err = r.settleRename(loop, ledger); err != nil {
			return "", err
		}
	}
	if ledger.creating != "" {
		if ledger.recorded, err = r.settleCreate(loop, ledger); err != nil {
			return "", err
		}
	}
	return ledger.recorded, r.checkRecorded(loop, ledger.recorded)
}

// endRename sees that a rename no longer wanted is not still to happen, the
// account being on the old name. It asks for the reverse, which the server takes
// after any statement still running, and which so either undoes that rename or
// finds no account to move.
func endRename(loop *UserLoopContext, from string, to string) error {
	user, err := orm.UserExists(loop.db, to, loop.host)
	// Where the new name has an account, nothing can be renamed to it.
	if err != nil || user != nil {
		return err
	}
	err = loop.db.Exec("RENAME USER " + mysqlv2alpha1.QuotedAccount(to, loop.host) + " TO " + mysqlv2alpha1.QuotedAccount(from, loop.host)).Error
	if serverRefused(err) {
		return nil
	}
	return err
}

// settleRename decides which side of an interrupted rename the account is on.
// A rename moves the account, so only one of the two names should exist. While
// it is still on the old side and the new name is wanted, the note stays: a
// statement which got no answer may yet move it.
func (r *DatabaseUserReconciler) settleRename(loop *UserLoopContext, ledger userLedger) (string, error) {

	from, to := ledger.recorded, ledger.renaming
	key := orm.RenameKey(string(loop.instance.UID))
	if from != to {
		atFrom, err := couldBeOwn(loop, from)
		if err != nil {
			return "", err
		}
		atTo, err := couldBeOwn(loop, to)
		if err != nil {
			return "", err
		}
		if atFrom && atTo {
			return "", &unclearAccount{fmt.Sprintf("Both %q and %q exist and either may be this user's "+
				"account. Nothing is changed until the one that is not has been dropped.", from, to)}
		}
		if atTo {
			r.Log.Info("Recording an interrupted rename.", "Old", from, "New", to)
			if err := recordUser(loop, to); err != nil {
				return "", err
			}
			from = to
		} else if atFrom {
			if loop.username == to || loop.instance.GetDeletionTimestamp() != nil {
				return from, nil
			}
			if err := endRename(loop, from, to); err != nil {
				return "", err
			}
		}
	}
	return from, orm.DeleteUserRows(loop.db, loop.clusterID, key)
}

// settleCreate records an account whose creation was interrupted. It is taken
// only while it has no privileges, as a new account has none. While there is no
// account the note stays: a statement which got no answer may yet make it.
func (r *DatabaseUserReconciler) settleCreate(loop *UserLoopContext, ledger userLedger) (string, error) {

	recorded, created := ledger.recorded, ledger.creating
	if recorded == "" {
		user, err := orm.UserExists(loop.db, created, loop.host)
		if err != nil || user == nil {
			return "", err
		}
		own, err := couldBeOwn(loop, created)
		if err != nil {
			return "", err
		}
		if own {
			if own, err = userUnprivileged(loop, created); err != nil {
				return "", err
			}
		}
		if own {
			r.Log.Info("Recording an interrupted creation.", "Name", created)
			if err := recordUser(loop, created); err != nil {
				return "", err
			}
			recorded = created
		}
	}
	return recorded, orm.DeleteUserRows(loop.db, loop.clusterID, orm.CreateKey(string(loop.instance.UID)))
}

// checkRecorded covers a rename that no note was written for, as one begun by
// an earlier version: the recorded account is gone, and the wanted name is an
// account nothing claims. Creating the recorded one again could leave two.
func (r *DatabaseUserReconciler) checkRecorded(loop *UserLoopContext, recorded string) error {

	wanted := loop.username
	if recorded == "" || wanted == recorded || loop.instance.GetDeletionTimestamp() != nil {
		return nil
	}
	user, err := orm.UserExists(loop.db, recorded, loop.host)
	if err != nil || user != nil {
		return err
	}
	unclaimed, err := couldBeOwn(loop, wanted)
	if err != nil || !unclaimed {
		return err
	}
	return &unclearAccount{fmt.Sprintf("%q is missing and %q exists. If %q is this user's account, drop "+
		"it to have it made again. If not, change spec.username.", recorded, wanted, wanted)}
}

// userUnprivileged reports whether the account name@host exists and has
// been granted nothing, as is so just after CREATE USER.
func userUnprivileged(loop *UserLoopContext, name string) (bool, error) {
	var statements []string
	err := loop.db.Raw("SHOW GRANTS FOR " + mysqlv2alpha1.QuotedAccount(name, loop.host)).Scan(&statements).Error
	// The error for no such grant is also the one for no such account.
	if err = ignoreNoSuchGrant(err); err != nil {
		return false, fmt.Errorf("reading the grants of %q: %w", name, err)
	}

	for _, statement := range statements {
		// MariaDB lists what everyone has been granted as well.
		if !strings.HasPrefix(statement, "GRANT USAGE ON *.*") && !strings.Contains(statement, " TO PUBLIC") {
			return false, nil
		}
	}
	return len(statements) > 0, nil
}

// ownDatabase reports whether the database, which exists, is recorded as this
// resource's, first recording it if its creation was interrupted. It is taken
// only while it is empty, as a new database is.
func (r *DatabaseReconciler) ownDatabase(loop *DatabaseLoopContext) (bool, error) {

	recorded, err := loop.adminConnection.DatabaseRecorded(loop.db, loop.clusterID, loop.instance)
	if err != nil || recorded {
		return recorded, err
	}

	uid := string(loop.instance.UID)
	rows, err := orm.DatabaseRows(loop.db, loop.clusterID, orm.CreateKey(uid))
	if err != nil {
		return false, err
	}
	note, ok := rows[orm.CreateKey(uid)]
	if !ok || note.DatabaseName != loop.name ||
		note.Name != loop.instance.Name || note.Namespace != loop.instance.Namespace {
		return false, nil
	}
	if !note.Trusted {
		return false, untrustedError(orm.TableDatabases, note.Uuid, note.ClusterId, note.DatabaseName, note.UntrustedReason)
	}
	schema, err := orm.DatabaseExists(loop.db, loop.name)
	if err != nil || schema == nil {
		return false, err
	}

	naming, err := orm.ReadGrantNaming(loop.db)
	if err != nil {
		return false, err
	}
	// A tombstone of another cluster keeps the name: an interrupted
	// creation here does not claim a database another cluster
	// released.
	foreign, err := orm.DatabaseTombstoneClaims(loop.db, loop.clusterID, loop.name)
	if err != nil {
		return false, err
	}
	for _, claim := range foreign {
		if naming.SameName(claim.DatabaseName, loop.name) && claim.ClusterId != loop.clusterID {
			return false, orm.DeleteDatabaseRows(loop.db, loop.clusterID, orm.CreateKey(uid))
		}
	}
	claims, err := orm.DatabaseRecords(loop.db, loop.clusterID, loop.name)
	if err != nil {
		return false, err
	}
	own, err := orm.DatabaseEmpty(loop.db, loop.name)
	if err != nil {
		return false, err
	}
	for _, claim := range claims {
		if naming.SameName(claim.DatabaseName, loop.name) && !claim.Trusted {
			return false, untrustedError(orm.TableDatabases, claim.Uuid, claim.ClusterId, claim.DatabaseName, claim.UntrustedReason)
		}
		if claim.Uuid != orm.CreateKey(uid) && naming.SameName(claim.DatabaseName, loop.name) {
			own = false
		}
	}
	if own {
		r.Log.Info("Recording an interrupted creation.", "Name", loop.name)
		if err := r.recordDatabase(loop); err != nil {
			return false, err
		}
	}
	return own, orm.DeleteDatabaseRows(loop.db, loop.clusterID, orm.CreateKey(uid))
}
