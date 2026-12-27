/*
Copyright 2021.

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
	goerrors "errors"
	"fmt"
	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/go-logr/logr"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strings"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

// AdminConnectionReconciler reconciles a AdminConnection object
type AdminConnectionReconciler struct {
	client.Client
	Log         logr.Logger
	Scheme      *runtime.Scheme
	Connections map[types.UID]*orm.ConnectionDefinition
}

// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=adminconnections,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=adminconnections/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=mysql.apps.cuppett.dev,resources=adminconnections/finalizers,verbs=update
// +kubebuilder:rbac:groups=*,resources=secrets,verbs=list;get;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.7.0/pkg/reconcile
func (r *AdminConnectionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	_ = r.Log.WithValues("AdminConnection", req.NamespacedName)

	// Fetch the AdminConnection instance
	instance := &mysqlv2alpha1.AdminConnection{}
	err := r.Client.Get(ctx, req.NamespacedName, instance)
	if err != nil {
		if errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			r.Log.Info("AdminConnection resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		r.Log.Error(err, "Failed to get AdminConnection")
		return ctrl.Result{}, err
	}

	// No matter what, we're saving out the timestamp and the loop.
	now := metav1.Now()
	instance.Status.SyncTime = &now
	defer r.Status().Update(ctx, instance)

	// Establish the database connection
	db, err := instance.GetDatabaseConnection(ctx, r.Client, r.Connections)
	if err != nil {
		instance.Status.Message = "Failed to connect or ping database"
		var refused *orm.SessionError
		if goerrors.As(err, &refused) {
			instance.Status.Message = refused.Error()
		}
		return ctrl.Result{}, err
	}

	instance.Status.CharacterSet, err = r.getVariable("character_set_server", db)
	if err != nil {
		instance.Status.Message = "Failed to retrieve default server character set"
		return ctrl.Result{}, err
	}

	instance.Status.Collation, err = r.getVariable("collation_server", db)
	if err != nil {
		instance.Status.Message = "Failed to retrieve default server collation"
		return ctrl.Result{}, err
	}

	instance.Status.AvailableCharsets, err = r.getCharSets(db)
	if err != nil {
		instance.Status.Message = "Failed to retrieve available character sets"
		return ctrl.Result{}, err
	}

	// Detect the server flavor and version. The auth dialect used when
	// provisioning users (e.g. mysql_native_password vs
	// caching_sha2_password) depends on this.
	version, err := r.getVariable("version", db)
	if err != nil {
		instance.Status.Message = "Failed to retrieve server version"
		return ctrl.Result{}, err
	}
	instance.Status.ServerVersion = version
	instance.Status.ServerFlavor = "MySQL"
	if strings.Contains(version, "MariaDB") {
		instance.Status.ServerFlavor = "MariaDB"
	}

	instance.Status.Message = "Successfully pinged database"
	instance.Status.ControlDatabase = orm.DatabaseName
	return ctrl.Result{}, nil
}

func (r *AdminConnectionReconciler) getVariable(name string, db *gorm.DB) (string, error) {

	var results []map[string]interface{}
	query := "SHOW VARIABLES LIKE '" + mysqlv2alpha1.Escape(name) + "'"
	tx := db.Raw(query).Scan(&results)
	if tx.Error != nil {
		return "", tx.Error
	}

	if len(results) != 1 {
		return "", fmt.Errorf("expected 1 row, got %v", len(results))
	}

	return results[0]["Value"].(string), nil
}

func (r *AdminConnectionReconciler) getCharSets(db *gorm.DB) ([]mysqlv2alpha1.Charset, error) {

	var toReturn []mysqlv2alpha1.Charset

	query := "SHOW COLLATION WHERE Charset IS NOT NULL"
	var results []map[string]interface{}
	tx := db.Raw(query).Scan(&results)
	if tx.Error != nil {
		return toReturn, tx.Error
	}

	var collation, charset string
	var sortedResults map[string][]mysqlv2alpha1.Collation
	sortedResults = make(map[string][]mysqlv2alpha1.Collation)
	for _, row := range results {
		collation, _ = row["Collation"].(string)
		charset, _ = row["Charset"].(string)

		if _, ok := sortedResults[charset]; !ok {
			sortedResults[charset] = make([]mysqlv2alpha1.Collation, 0)
		}
		sortedResults[charset] = append(sortedResults[charset], mysqlv2alpha1.Collation{
			Name: collation,
		})
	}

	defaults := r.charsetDefaultCollations(db, results)

	for charset, collations := range sortedResults {
		toReturn = append(toReturn, mysqlv2alpha1.Charset{
			Name:             charset,
			DefaultCollation: defaults[charset],
			Collations:       collations,
		})
	}

	return toReturn, nil
}

// charsetDefaultCollations determines the default collation for every
// charset. Servers disagree on where this is discoverable: MariaDB and
// MySQL <= 8.0 mark it in the Default column of SHOW COLLATION;
// MariaDB 11.4+ leaves some charsets unmarked (its own server default,
// utf8mb4_uca1400_ai_ci, is invisible to every catalog); some MySQL
// 8.0.3+ builds drop the column entirely. The "Default collation"
// column of SHOW CHARACTER SET is complete everywhere observed, so it
// fills any gaps. Row-map access must stay optional throughout: gorm
// surfaces absent columns as nil and a bare type assertion panics the
// reconcile.
func (r *AdminConnectionReconciler) charsetDefaultCollations(db *gorm.DB, results []map[string]interface{}) map[string]string {

	defaults := make(map[string]string)
	known := make(map[string]bool)

	for _, row := range results {
		charset, charsetOk := row["Charset"].(string)
		collation, collationOk := row["Collation"].(string)
		if charsetOk && collationOk {
			known[charset] = true
			if isDefault, ok := row["Default"].(string); ok && isDefault == "Yes" {
				defaults[charset] = collation
			}
		}
	}

	var charsets []map[string]interface{}
	tx := db.Raw("SHOW CHARACTER SET").Scan(&charsets)
	if tx.Error != nil {
		r.Log.Error(tx.Error, "Failed to query default collations via SHOW CHARACTER SET")
		return defaults
	}
	for _, row := range charsets {
		charset, charsetOk := row["Charset"].(string)
		collation, collationOk := row["Default collation"].(string)
		if charsetOk && collationOk && known[charset] {
			if _, marked := defaults[charset]; !marked {
				defaults[charset] = collation
			}
		}
	}

	return defaults
}

// SetupWithManager sets up the controller with the Manager.
func (r *AdminConnectionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&mysqlv2alpha1.AdminConnection{}).
		Complete(r)
}
