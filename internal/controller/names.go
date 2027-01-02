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

// Who keeps a name.
//
// A database or account name stays with the resource the ledger records it for
// while that resource exists, even when the database or account is gone from
// the server. Only then does another resource get it. This is asked wherever a
// name is about to be given to something: creation and renaming. The note of a
// creation not yet recorded keeps nothing.

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

// What the status says when a name is not the resource's. None says whose it
// is, or where.
const (
	messageNoPermission        = "No permission to this database."
	messageNoOwnership         = "Ownership failed. Unable to update user."
	messageInvalidUsername     = "Invalid username specified."
	messageDatabaseNameUnknown = "Database name not taken: it is recorded, and its owner cannot be looked up."
	messageUsernameUnknown     = "User name not taken: it is recorded, and its owner cannot be looked up."
)

var (
	// errNameKept means another resource keeps the name.
	errNameKept = errors.New("another resource keeps the name")
	// errNameUnknown means the name is recorded for a resource which could not
	// be looked up, so whether it still exists is not known.
	errNameUnknown = errors.New("the resource recorded for the name cannot be looked up")
)

// nameKeptError means a ledger row of another namespace keeps the name, even
// though the resource recorded by it is gone or no longer holds the name. The
// row still binds the name to that namespace; only an administrator can release
// it (see the README's "Ownership ledger administration").
type nameKeptError struct {
	namespace string
}

func (e *nameKeptError) Error() string {
	return fmt.Sprintf("%s: kept for namespace %q by a leftover ownership row; an administrator can "+
		"release it in the ownership ledger", errNameKept, e.namespace)
}

func (e *nameKeptError) Unwrap() error { return errNameKept }

// ledgerRow is a ledger row's key and the resource it was written for.
type ledgerRow struct {
	key, namespace, name string
	table                string
	clusterID            string
	trusted              bool
	reason               string
}

func untrustedError(table, uuid, clusterID, name, reason string) error {
	return &orm.UntrustedRowError{Table: table, Uuid: uuid, ClusterID: clusterID, Name: name, Reason: reason}
}

// keptByAnother returns errNameKept when a row keeps the name. A row whose
// namespace differs from the asking resource's keeps the name for its namespace
// even when its resource is gone or no longer holds the name: a leftover row
// binds the name to the namespace recorded in it until an administrator
// releases it. A row of the asking namespace keeps the name only while its
// resource exists and holds it; one whose resource is gone or replaced leaves
// the name free for the same-namespace resume. object makes an empty one of the
// kind.
func keptByAnother(ctx context.Context, reader client.Reader, ownNamespace string, rows []ledgerRow,
	object func() client.Object, holds func(row ledgerRow, uid string) (bool, error)) error {

	var unknown error
	for _, row := range rows {
		if !row.trusted {
			return untrustedError(row.table, row.key, row.clusterID, row.name, row.reason)
		}
		owner := object()
		err := reader.Get(ctx, types.NamespacedName{Namespace: row.namespace, Name: row.name}, owner)
		if apierrors.IsNotFound(err) {
			if row.namespace != ownNamespace {
				return &nameKeptError{namespace: row.namespace}
			}
			continue
		}
		if err != nil {
			unknown = fmt.Errorf("%w: %w", errNameUnknown, err)
			continue
		}
		kept, err := holds(row, string(owner.GetUID()))
		if err != nil {
			return err
		}
		if kept {
			return fmt.Errorf("%w: %s/%s", errNameKept, row.namespace, row.name)
		}
		if row.namespace != ownNamespace {
			return &nameKeptError{namespace: row.namespace}
		}
	}
	return unknown
}

// nameFree returns nil when the database name is this resource's to take,
// errNameKept or errNameUnknown when it is not, and any other error when the
// ledger could not be read. A tombstone has no Kubernetes object, so it is
// decided here, before keptByAnother: one of this namespace frees the name (the
// same-namespace resume), one of any other namespace keeps it for good.
func (r *DatabaseReconciler) nameFree(ctx context.Context, loop *DatabaseLoopContext) error {

	naming, err := orm.ReadGrantNaming(loop.db)
	if err != nil {
		return err
	}
	records, err := orm.DatabaseRecords(loop.db, loop.clusterID, loop.name)
	if err != nil {
		return err
	}

	uid := string(loop.instance.UID)
	own := false
	var others []ledgerRow
	for _, record := range records {
		if !naming.SameName(record.DatabaseName, loop.name) || orm.IsCreateKey(record.Uuid) {
			continue
		}
		if !record.Trusted {
			return untrustedError(orm.TableDatabases, record.Uuid, record.ClusterId, record.DatabaseName, record.UntrustedReason)
		}
		if orm.IsTombstoneKey(record.Uuid) {
			if record.Namespace != loop.instance.Namespace {
				return fmt.Errorf("%w: %q", errNameKept, record.Namespace)
			}
			// This namespace's tombstone: the name is this resource's to take.
			continue
		}
		// The recorded owner makes its own database again.
		if record.Uuid == uid {
			own = true
			continue
		}
		others = append(others, ledgerRow{key: record.Uuid, namespace: record.Namespace, name: record.Name,
			table: orm.TableDatabases, clusterID: record.ClusterId, trusted: record.Trusted, reason: record.UntrustedReason})
	}
	// A tombstone of another cluster keeps the name, whatever
	// namespace it names: only this cluster's tombstone for this
	// namespace is claimable. The own-cluster loop above already
	// refused a tombstone of another namespace here.
	foreign, err := orm.DatabaseTombstoneClaims(loop.db, loop.clusterID, loop.name)
	if err != nil {
		return err
	}
	for _, claim := range foreign {
		if naming.SameName(claim.DatabaseName, loop.name) && claim.ClusterId != loop.clusterID {
			return fmt.Errorf("%w: %q", errNameKept, claim.Namespace)
		}
	}
	if own {
		return nil
	}
	return keptByAnother(ctx, r.Client, loop.instance.Namespace, others,
		func() client.Object { return &mysqlv2alpha1.Database{} },
		func(row ledgerRow, uid string) (bool, error) { return row.key == uid, nil })
}

// databaseGone reports whether the Kubernetes resource recorded by a database
// row is gone, so a resource of the row's namespace may resume the name. A
// claimed row whose UID still exists anywhere is not gone, even when an
// administrator re-pointed its namespace away from the live owner.
func (r *DatabaseReconciler) databaseGone(ctx context.Context) orm.DatabaseRowGone {
	return func(record orm.ManagedDatabase) (bool, error) {
		owner := &mysqlv2alpha1.Database{}
		err := r.Get(ctx, types.NamespacedName{Namespace: record.Namespace, Name: record.Name}, owner)
		if err == nil && string(owner.UID) == record.Uuid {
			return false, nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		// The recorded place is empty or holds another object: the row's UID
		// may still exist elsewhere (a re-pointed claimed row). Only a UID that
		// no longer exists anywhere is a leftover row.
		list := &mysqlv2alpha1.DatabaseList{}
		if err := r.List(ctx, list); err != nil {
			return false, err
		}
		for i := range list.Items {
			if string(list.Items[i].UID) == record.Uuid {
				return false, nil
			}
		}
		return true, nil
	}
}

// nameFree is, for the user name, as DatabaseReconciler.nameFree.
func (r *DatabaseUserReconciler) nameFree(ctx context.Context, loop *UserLoopContext, username string) error {

	records, err := orm.UserRecords(loop.db, loop.clusterID, username, loop.host)
	if err != nil {
		return err
	}

	uid := string(loop.instance.UID)
	own := false
	var others []ledgerRow
	for _, record := range records {
		if record.Username != username || !strings.EqualFold(record.Host, loop.host) || orm.IsCreateKey(record.Uuid) || record.Uuid == orm.RenameKey(uid) {
			continue
		}
		if !record.Trusted {
			return untrustedError(orm.TableUsers, record.Uuid, record.ClusterId, record.Username, record.UntrustedReason)
		}
		if orm.IsTombstoneKey(record.Uuid) {
			if record.Namespace != loop.instance.Namespace {
				return fmt.Errorf("%w: %q", errNameKept, record.Namespace)
			}
			// This namespace's tombstone: the name is this resource's to take.
			continue
		}
		// The recorded owner makes its own account again.
		if record.Uuid == uid {
			own = true
			continue
		}
		others = append(others, ledgerRow{key: record.Uuid, namespace: record.Namespace, name: record.Name,
			table: orm.TableUsers, clusterID: record.ClusterId, trusted: record.Trusted, reason: record.UntrustedReason})
	}
	// As for databases, a tombstone of another cluster keeps the
	// account, whatever namespace it names.
	foreign, err := orm.UserTombstoneClaims(loop.db, loop.clusterID, username, loop.host)
	if err != nil {
		return err
	}
	for _, claim := range foreign {
		if claim.Username == username && strings.EqualFold(claim.Host, loop.host) &&
			claim.ClusterId != loop.clusterID {
			return fmt.Errorf("%w: %q", errNameKept, claim.Namespace)
		}
	}
	if own {
		return nil
	}
	return keptByAnother(ctx, r.Client, loop.instance.Namespace, others,
		func() client.Object { return &mysqlv2alpha1.DatabaseUser{} },
		func(row ledgerRow, uid string) (bool, error) { return accountMayBe(loop, row, uid, username) })
}

// userGone reports whether the Kubernetes resource recorded by a user row is
// gone, so a resource of the row's namespace may resume the name. As
// databaseGone, a claimed row whose UID still exists anywhere is not gone.
func (r *DatabaseUserReconciler) userGone(ctx context.Context) orm.UserRowGone {
	return func(record orm.ManagedUser) (bool, error) {
		owner := &mysqlv2alpha1.DatabaseUser{}
		err := r.Get(ctx, types.NamespacedName{Namespace: record.Namespace, Name: record.Name}, owner)
		if err == nil && string(owner.UID) == record.Uuid {
			return false, nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		list := &mysqlv2alpha1.DatabaseUserList{}
		if err := r.List(ctx, list); err != nil {
			return false, err
		}
		for i := range list.Items {
			if string(list.Items[i].UID) == record.Uuid {
				return false, nil
			}
		}
		return true, nil
	}
}

// accountMayBe reports whether the other user's row still keeps the name. A
// rename in hand has two names, the recorded one and the one being given: each
// is kept unless the server shows the account to be under the other.
func accountMayBe(loop *UserLoopContext, row ledgerRow, uid string, username string) (bool, error) {

	rows, err := orm.UserRows(loop.db, loop.clusterID, uid, orm.RenameKey(uid))
	if err != nil {
		return false, err
	}
	// An untrusted row of the other user never authorizes: a forged rn: row
	// naming an existing account must not free the name for another user.
	for _, other := range rows {
		if !other.Trusted {
			return false, untrustedError(orm.TableUsers, other.Uuid, other.ClusterId, other.Username, other.UntrustedReason)
		}
	}
	var other string
	switch row.key {
	case uid:
		other = rows[orm.RenameKey(uid)].Username
	case orm.RenameKey(uid):
		other = rows[uid].Username
	default:
		return false, nil
	}
	if other == "" || other == username {
		return true, nil
	}

	there, err := orm.UserExists(loop.db, other, loop.host)
	if err != nil || there == nil {
		return true, err
	}
	// The other name has an account. For the name being given, that means the
	// rename has not happened; for the recorded one, that it has, unless the
	// account is still under this name as well.
	if row.key != uid {
		return false, nil
	}
	here, err := orm.UserExists(loop.db, username, loop.host)
	return here != nil, err
}
