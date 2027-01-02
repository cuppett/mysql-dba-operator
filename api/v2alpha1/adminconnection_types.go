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
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"errors"

	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/go-sql-driver/mysql"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// EndpointConfigMapRef locates the endpoint of the database server in a
// ConfigMap in the same namespace as the AdminConnection.
type EndpointConfigMapRef struct {
	// name of the ConfigMap holding the endpoint.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="name must be a valid DNS-1123 label"
	Name string `json:"name,omitempty"`

	// hostKey is the ConfigMap key holding the hostname or address of the
	// database server. The key must exist and hold a non-empty value.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	HostKey string `json:"hostKey,omitempty"`

	// portKey is the ConfigMap key holding the TCP port of the database server.
	// When unset, or the key is absent from the ConfigMap, 3306 is used. A value
	// that is present must be an integer between 1 and 65535.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	PortKey string `json:"portKey,omitempty"`
}

// AdminConnectionSpec defines the desired state of AdminConnection.
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:XValidation:rule="(has(self.endpointConfigMap) && (!has(self.host) || self.host == \"\")) || (!has(self.endpointConfigMap) && has(self.host) && self.host != \"\")",message="exactly one of host or endpointConfigMap must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.endpointConfigMap) || !has(self.port) || self.port == 0",message="port must not be set when endpointConfigMap is used"
type AdminConnectionSpec struct {
	// host is the hostname or address of the database server. It is used when
	// endpointConfigMap is not set; exactly one of the two must be given.
	// +optional
	// +kubebuilder:validation:Format=hostname
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host,omitempty"`

	// port is the TCP port of the database server. When unset, 3306 is used.
	// It is only meaningful with host; with endpointConfigMap the port comes
	// from the ConfigMap.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// endpointConfigMap reads host (and optionally port) from a ConfigMap in
	// this AdminConnection's namespace, instead of spec.host/spec.port.
	// Exactly one of endpointConfigMap and host must be set.
	// +optional
	EndpointConfigMap EndpointConfigMapRef `json:"endpointConfigMap,omitzero"`

	// adminUser is a reference to the secret key holding the admin username.
	// When unset, root is used.
	// +optional
	AdminUser SecretKeySource `json:"adminUser,omitzero"`

	// adminPassword is a reference to the secret key holding the admin
	// password. When unset, an empty password is used.
	// +optional
	AdminPassword SecretKeySource `json:"adminPassword,omitzero"`

	// allowedNamespaces lists other namespaces that may reference this
	// AdminConnection from Database or DatabaseUser resources. It counts only
	// on an AdminConnection in the operator's admin namespace; on any other
	// AdminConnection it grants nothing. The namespace of the AdminConnection
	// itself is always allowed. Each entry is either an exact namespace name
	// or a prefix pattern ending in `*`.
	// +optional
	// +kubebuilder:validation:MaxItems=63
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=64
	// +kubebuilder:validation:items:XValidation:rule="self.matches('^[a-z0-9](([-a-z0-9]*[a-z0-9])?|[-a-z0-9]*\\\\*)$')",message="must be a namespace name or a prefix pattern ending in *"
	AllowedNamespaces []string `json:"allowedNamespaces,omitempty"`

	// leaseTimeout is how long an ownership row keeps its claim without a
	// renewal from its owner. Default 24h, minimum 10s. Owner rows are
	// stamped server UTC_TIMESTAMP(3) + leaseTimeout and renewed at half-life.
	// +optional
	// +default="24h"
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.matches('^([0-9]+(h|m|s))+$')",message="leaseTimeout must be a duration such as 24h, 60m or 60s"
	LeaseTimeout string `json:"leaseTimeout,omitempty"`

	// defaultReclaimPolicy is the default reclaim policy for Databases and
	// DatabaseUsers that reference this AdminConnection and do not set their
	// own reclaimPolicy, resolved axis by axis: data (Retain leaves the
	// database or account on the server, Delete drops it) and binding
	// (Retain leaves a tombstone that keeps the name for this namespace,
	// Delete frees the name for any cluster and namespace). Each axis
	// defaults to Delete when unset here.
	// +optional
	DefaultReclaimPolicy ReclaimPolicy `json:"defaultReclaimPolicy,omitzero"`
}

// Charset is a character set offered by the database server.
type Charset struct {
	// name of the character set.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name,omitempty"`

	// defaultCollation is the collation the server uses by default for this
	// character set.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	DefaultCollation string `json:"defaultCollation,omitempty"`

	// collations available for this character set on the server.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +listType=atomic
	Collations []Collation `json:"collations,omitempty"`
}

// Collation is a collation offered for a character set.
type Collation struct {
	// name of the collation.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name,omitempty"`
}

// AdminConnectionStatus defines the observed state of AdminConnection.
type AdminConnectionStatus struct {
	// conditions represent the latest available observations of the
	// AdminConnection's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// syncTime identifies when this status was last written. It is written only
	// when something else in it changes, so it does not show when the server was
	// last contacted.
	// +optional
	SyncTime *metav1.Time `json:"syncTime,omitempty"`

	// message conveys the current state, phase or issue.
	// Deprecated: prefer reading conditions.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`

	// controlDatabase identifies the control database set and ready for
	// operator bookkeeping.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	ControlDatabase string `json:"controlDatabase,omitempty"`

	// characterSet is the server default used for new databases where a
	// character set is not specified.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	CharacterSet string `json:"characterSet,omitempty"`

	// collation is the server default used for new databases where a
	// collation is not specified.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Collation string `json:"collation,omitempty"`

	// availableCharsets is the list of character sets and collations
	// available on the server.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	AvailableCharsets []Charset `json:"availableCharsets,omitempty"`

	// serverFlavor reports the detected server flavor (e.g. MySQL, MariaDB).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	ServerFlavor string `json:"serverFlavor,omitempty"`

	// serverVersion reports the detected server version string.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	ServerVersion string `json:"serverVersion,omitempty"`
}

// Condition types for AdminConnection.
const (
	// AdminConnectionReady indicates whether the AdminConnection can be used:
	// its endpoint resolves and the server answers.
	AdminConnectionReady = "Ready"
	// AdminConnectionLedgerVerifiable indicates whether every own-cluster
	// ledger row seen during reconciliation verified. False names the
	// untrusted row(s) and blocks the name.
	AdminConnectionLedgerVerifiable = "LedgerVerifiable"
)

// Condition reasons for AdminConnection.
const (
	// AdminConnectionReasonReady the endpoint resolves and the server answered.
	AdminConnectionReasonReady = "Ready"
	// AdminConnectionReasonLedgerVerifiable every own-cluster row verified.
	AdminConnectionReasonLedgerVerifiable = "LedgerVerifiable"
	// AdminConnectionReasonUntrustedRow an own-cluster row did not verify.
	AdminConnectionReasonUntrustedRow = "UntrustedLedgerRow"
	// AdminConnectionReasonLeaseTimeoutInvalid spec.leaseTimeout is below
	// the 10s minimum or not a duration.
	AdminConnectionReasonLeaseTimeoutInvalid = "LeaseTimeoutInvalid"
	// AdminConnectionReasonLedgerNotChecked the whole-ledger check could not
	// run because the server could not be asked: neither verified nor a
	// finding. The previous condition is kept.
	AdminConnectionReasonLedgerNotChecked = "LedgerNotChecked"
	// AdminConnectionReasonEndpointInvalid the endpoint could not be resolved
	// from spec.endpointConfigMap: the ConfigMap is missing, the host key is
	// missing or empty, or the port is not an integer between 1 and 65535.
	AdminConnectionReasonEndpointInvalid = "EndpointInvalid"
	// AdminConnectionReasonConnectionFailed the endpoint resolved but the server
	// could not be reached or did not answer.
	AdminConnectionReasonConnectionFailed = "ConnectionFailed"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion

// AdminConnection is the Schema for the adminconnections API.
type AdminConnection struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec of the AdminConnection.
	// +required
	Spec AdminConnectionSpec `json:"spec,omitzero"`
	// status of the AdminConnection.
	// +optional
	Status AdminConnectionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AdminConnectionList contains a list of AdminConnection.
type AdminConnectionList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is the list of AdminConnections.
	Items []AdminConnection `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AdminConnection{}, &AdminConnectionList{})
}

// ErrUntrustedRow is the sentinel wrapped by errors for an own-cluster
// ledger row that does not verify. Callers block the name.
var ErrUntrustedRow = orm.ErrUntrustedRow

// MinimumLeaseTimeout is the smallest leaseTimeout the reconciler accepts.
const MinimumLeaseTimeout = 10 * time.Second

// DefaultLeaseTimeout applies when spec.leaseTimeout is unset.
const DefaultLeaseTimeout = 24 * time.Hour

// LeaseTimeout parses spec.leaseTimeout, applying the 24h default when
// unset and refusing anything under 10s.
func (in *AdminConnection) LeaseTimeout() (time.Duration, error) {
	if in.Spec.LeaseTimeout == "" {
		return DefaultLeaseTimeout, nil
	}
	parsed, err := time.ParseDuration(in.Spec.LeaseTimeout)
	if err != nil {
		return 0, fmt.Errorf("leaseTimeout %q is not a duration: %w", in.Spec.LeaseTimeout, err)
	}
	if parsed < MinimumLeaseTimeout {
		return 0, fmt.Errorf("leaseTimeout %q is below the %s minimum", in.Spec.LeaseTimeout, MinimumLeaseTimeout)
	}
	return parsed, nil
}

// errNamespaceNotPermitted is the sentinel wrapped by errors returned when
// a namespace is not permitted to use an AdminConnection.
var errNamespaceNotPermitted = errors.New("namespace not permitted by AdminConnection")

// IsNamespaceNotPermitted reports whether the error indicates the referring
// namespace is not permitted to use the AdminConnection.
func IsNamespaceNotPermitted(err error) bool {
	return errors.Is(err, errNamespaceNotPermitted)
}

// GetAdminConnection fetches the AdminConnection referenced from the given
// namespace, returning nil (and no error) when it does not exist, and an
// error when the referring namespace is not permitted to use it. Only an
// AdminConnection in the referring namespace or in adminNamespace can be used;
// an empty adminNamespace leaves only the former.
func GetAdminConnection(ctx context.Context, kubeClient client.Client, adminNamespace, namespace string,
	adminConnectionRef AdminConnectionRef) (*AdminConnection, error) {

	// Fetching the admin connection, by default from the referring object's
	// namespace.
	name := adminConnectionRef.Resolve(namespace)

	// Refused without reading, so the answer is the same whether or not there
	// is such an object.
	if name.Namespace != namespace && name.Namespace != adminNamespace {
		return nil, fmt.Errorf("%w: %s", errNamespaceNotPermitted, namespace)
	}

	adminConnection := &AdminConnection{}
	err := kubeClient.Get(ctx, name, adminConnection)
	if err != nil {
		adminConnection = nil
		if apierrors.IsNotFound(err) {
			// Could have been deleted, or it just never was there.
			err = nil
		}
		return adminConnection, err
	}

	// Check this is an allowed admin connection. If not, clean that up.
	if !adminConnection.AllowedNamespace(adminNamespace, namespace) {
		return nil, fmt.Errorf("%w: %s", errNamespaceNotPermitted, namespace)
	}

	return adminConnection, nil
}

// defaultMySQLPort is the port used when none is given.
const defaultMySQLPort int32 = 3306

// ResolveEndpoint turns the spec into a dialable endpoint. With
// spec.endpointConfigMap the host (and optionally port) are read from that
// ConfigMap in this AdminConnection's own namespace; otherwise spec.host and
// spec.port are used. An unset port means 3306. Resolution errors are returned,
// never defaulted around, so a caller never dials a fallback endpoint.
func (in *AdminConnection) ResolveEndpoint(ctx context.Context, kubeClient client.Client) (string, int32, error) {
	if in.Spec.EndpointConfigMap.Name == "" {
		if in.Spec.Host == "" {
			return "", 0, fmt.Errorf("AdminConnection %s sets neither host nor endpointConfigMap", in.Name)
		}
		port := in.Spec.Port
		if port == 0 {
			port = defaultMySQLPort
		}
		return in.Spec.Host, port, nil
	}

	ref := in.Spec.EndpointConfigMap
	configMap := &v1.ConfigMap{}
	err := kubeClient.Get(ctx, types.NamespacedName{Namespace: in.Namespace, Name: ref.Name}, configMap)
	if err != nil {
		return "", 0, err
	}

	host, ok := configMap.Data[ref.HostKey]
	if !ok || host == "" {
		return "", 0, fmt.Errorf("key %s is missing or empty in ConfigMap %s", ref.HostKey, ref.Name)
	}

	port := defaultMySQLPort
	if ref.PortKey != "" {
		if value, present := configMap.Data[ref.PortKey]; present {
			parsed, err := strconv.ParseInt(value, 10, 32)
			if err != nil || parsed < 1 || parsed > 65535 {
				return "", 0, fmt.Errorf("key %s in ConfigMap %s is not a port between 1 and 65535: %q",
					ref.PortKey, ref.Name, value)
			}
			port = int32(parsed)
		}
	}
	return host, port, nil
}

func (in *AdminConnection) getDbConfig(ctx context.Context, kubeClient client.Client) (mysql.Config, error) {
	var err error
	var dbConfig mysql.Config

	// Reading the admin connection details
	dbConfig.Net = "tcp"
	dbConfig.DBName = "mysql"
	dbConfig.ParseTime = true
	dbConfig.AllowNativePasswords = true
	dbConfig.TLSConfig = "preferred"
	// Only dialing is bounded here. A read timeout would cut off long
	// statements such as DROP DATABASE.
	dbConfig.Timeout = connectTimeout
	host, port, err := in.ResolveEndpoint(ctx, kubeClient)
	if err != nil {
		return dbConfig, err
	}
	dbConfig.Addr = net.JoinHostPort(host, strconv.Itoa(int(port)))
	// Default the admin user to root if it was not specified by the definition
	dbConfig.User = "root"
	if in.Spec.AdminUser.SecretKeyRef != nil {
		dbConfig.User, err = GetSecretRefValue(ctx, kubeClient, in.Namespace, in.Spec.AdminUser.SecretKeyRef)
	}

	if err == nil {
		// Default the admin password to empty if it was not specified by the definition
		dbConfig.Passwd = ""
		if in.Spec.AdminPassword.SecretKeyRef != nil {
			dbConfig.Passwd, err = GetSecretRefValue(ctx, kubeClient, in.Namespace, in.Spec.AdminPassword.SecretKeyRef)
		}
	}
	return dbConfig, err
}

// connectionCacheMu serializes GetDatabaseConnection. The cache map is
// caller-owned but shared: cmd/main.go passes a single map to all three
// reconcilers, each running in its own controller goroutine. Unsynchronized
// map access fatals the process ("concurrent map writes"), and concurrent
// createFreshConnection calls race inside gorm AutoMigrate (MySQL Error
// 1050: table already exists). Holding the lock for the whole call
// serializes cache mutation and connection creation. See #228.
var connectionCacheMu sync.Mutex

// How long the operator waits on a server. Connections are made under
// connectionCacheMu and each controller has one worker, so these also bound
// how long one server can keep the others waiting.
const (
	// connectTimeout bounds how long a server may take to accept a connection
	// and answer a ping.
	connectTimeout = 5 * time.Second
	// ConnectLimit bounds all of making a connection: dialing, the session's
	// settings, and the control database and its migration. That is a handful
	// of small statements, and every other server waits meanwhile.
	ConnectLimit = 15 * time.Second
	// StatementLimit bounds every other statement. Reading the catalogs and
	// changing accounts and grants take milliseconds, so this leaves a loaded
	// server ample room.
	StatementLimit = 30 * time.Second
	// LongStatementLimit bounds DROP DATABASE and ALTER DATABASE, which wait
	// for the open transactions on the database's tables, and dropping one
	// removes all its files.
	LongStatementLimit = 5 * time.Minute
)

// withDefaults fills the zero fields with the constant of the same name, or
// ConnectionFailureHold for FailureHold.
func withDefaults(l orm.ConnectionLimits) orm.ConnectionLimits {
	l.FailureHold = cmp.Or(l.FailureHold, ConnectionFailureHold)
	l.Connect = cmp.Or(l.Connect, ConnectLimit)
	l.Statement = cmp.Or(l.Statement, StatementLimit)
	l.LongStatement = cmp.Or(l.LongStatement, LongStatementLimit)
	return l
}

// ping checks the server is answering, within connectTimeout.
func ping(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	return db.PingContext(ctx)
}

// ConnectionFailureHold is how long a failed attempt to connect, or a
// statement the server did not answer in time, is remembered. An attempt can
// take as long as ConnectLimit with connectionCacheMu held, and every resource
// using the server asks, so a server that does not answer would otherwise hold
// up those on every other one.
const ConnectionFailureHold = 30 * time.Second

// GetDatabaseConnection handles setting up the database connection so the
// caller is ready to talk to the server, under ctx. After a failed attempt, or
// a statement the server did not answer in time, the same error is returned at
// once for ConnectionFailureHold, unless the endpoint or the credentials have
// changed. clusterID identifies the operator's cluster in the ownership ledger.
func (in *AdminConnection) GetDatabaseConnection(ctx context.Context, kubeClient client.Client, clusterID string,
	cache map[types.UID]*orm.ConnectionDefinition) (*gorm.DB, error) {
	return in.GetDatabaseConnectionWithin(ctx, kubeClient, clusterID, cache, orm.ConnectionLimits{})
}

// GetDatabaseConnectionWithin is GetDatabaseConnection with other limits.
func (in *AdminConnection) GetDatabaseConnectionWithin(ctx context.Context, kubeClient client.Client, clusterID string,
	cache map[types.UID]*orm.ConnectionDefinition, limits orm.ConnectionLimits) (*gorm.DB, error) {

	// Every connection is to the server this AdminConnection names. Its UID is
	// the server identity carried on each session and covered by every ledger
	// row's signature: a row copied from another server's ledger fails
	// verification here.
	ctx = orm.WithServerIdentity(ctx, string(in.UID))

	limits = withDefaults(limits)
	// Deferred first, so it runs after the lock is released: closing a pool
	// waits for the statements in progress on it.
	var replaced []*gorm.DB
	defer func() { closeConnections(replaced) }()

	connectionCacheMu.Lock()
	defer connectionCacheMu.Unlock()

	// Generate the current config we'd use for fresh connections.
	// This includes protocols, usernames, passwords, etc.
	dbConfig, err := in.getDbConfig(ctx, kubeClient)
	if err != nil {
		return nil, err
	}

	conn, ok := cache[in.UID]
	// A server that stopped answering on the pool counts as a failed
	// connection, from when it did.
	if ok && conn.DB != nil {
		if since, unanswered := conn.Limits.Unanswered(); unanswered != nil {
			replaced = append(replaced, conn.DB)
			conn = &orm.ConnectionDefinition{
				Config: conn.Config, AdminConnection: conn.AdminConnection, Failure: unanswered, FailedAt: since,
			}
			cache[in.UID] = conn
		}
	}
	if ok && conn.Failure != nil {
		if reflect.DeepEqual(conn.Config, dbConfig) && time.Since(conn.FailedAt) < limits.FailureHold {
			return nil, conn.Failure
		}
		delete(cache, in.UID)
		ok = false
	}

	var rawDatabase *sql.DB
	newConnection := true

	// Need to DeepEquals the dbConfig against the existing connection.
	// Do a ping/close depending on if there's a match or a difference and an existing entry
	if ok && reflect.DeepEqual(conn.Config, dbConfig) {
		// Do a ping if there is a match
		rawDatabase, err = conn.DB.DB()
		if err == nil {
			err = ping(ctx, rawDatabase)
			if err == nil {
				newConnection = false
			} else {
				// Replaced below; the old pool is finished with.
				_ = rawDatabase.Close()
			}
		}
	} else if ok {
		// Exists, but the configuration is no longer equal.
		// Do a close to get out of that pool.
		if rawDatabase, dbErr := conn.DB.DB(); dbErr == nil {
			_ = rawDatabase.Close()
		}
	}

	if newConnection {
		delete(cache, in.UID)
		name := types.NamespacedName{Namespace: in.Namespace, Name: in.Name}.String()
		// One entry for a name: any other is of an object since deleted.
		replaced = append(replaced, dropLocked(cache, name)...)

		statements := orm.NewLimits(limits.Statement, limits.LongStatement)
		gormDB, err := in.createFreshConnection(ctx, dbConfig, statements, limits.Connect, clusterID)
		if err != nil {
			// A pass that was stopped says nothing about the server.
			if ctx.Err() == nil {
				cache[in.UID] = &orm.ConnectionDefinition{
					Config: dbConfig, AdminConnection: name, Failure: err, FailedAt: time.Now(),
				}
			}
			return nil, err
		}
		cache[in.UID] = &orm.ConnectionDefinition{
			DB: gormDB, Config: dbConfig, AdminConnection: name, Limits: statements,
		}

		return gormDB.WithContext(ctx), nil
	} else {
		// So that stopping the caller stops its statements.
		return conn.WithContext(ctx), nil
	}
}

// DropDatabaseConnections closes and forgets what is kept for the
// AdminConnection of the name. Call it once there is no such object.
func DropDatabaseConnections(cache map[types.UID]*orm.ConnectionDefinition, name types.NamespacedName) {
	connectionCacheMu.Lock()
	dropped := dropLocked(cache, name.String())
	connectionCacheMu.Unlock()
	closeConnections(dropped)
}

// dropLocked removes the entries of the name, and returns what they had open.
func dropLocked(cache map[types.UID]*orm.ConnectionDefinition, name string) []*gorm.DB {
	var open []*gorm.DB
	for uid, entry := range cache {
		if entry.AdminConnection != name {
			continue
		}
		if entry.DB != nil {
			open = append(open, entry.DB)
		}
		delete(cache, uid)
	}
	return open
}

func closeConnections(connections []*gorm.DB) {
	for _, connection := range connections {
		if pool, err := connection.DB(); err == nil {
			_ = pool.Close()
		}
	}
}

func (in *AdminConnection) createFreshConnection(ctx context.Context, dbConfig mysql.Config,
	limits *orm.Limits, within time.Duration, clusterID string) (*gorm.DB, error) {

	// Everything up to the return has one limit together.
	limits.SettingUp(within)
	defer limits.SetUp()

	db, err := orm.OpenDB(dbConfig, limits)
	if err != nil {
		return nil, err
	}

	// Open doesn't open a connection. Validate DSN data and our connection
	err = ping(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	gormDB, err := gorm.Open(gormmysql.New(gormmysql.Config{Conn: db}), &gorm.Config{
		Logger: orm.Logger,
	})
	if err == nil {
		err = orm.WithholdQuotedMessages(gormDB)
	}
	if err != nil {
		defer func(db *sql.DB) {
			// The connection is being abandoned after a failure; a close
			// error has nowhere to be reported.
			_ = db.Close()
		}(db)
		return nil, err
	}

	// Creating and switching to the control database.
	in.switchDatabase(gormDB.WithContext(ctx))
	err = orm.MigrateLedger(gormDB.WithContext(ctx), clusterID)
	// Some of the statements' errors are not looked at.
	if _, unanswered := limits.Unanswered(); unanswered != nil {
		err = unanswered
	}
	if err != nil {
		err = fmt.Errorf("migrating the control database: %w", err)
		defer func(db *sql.DB) {
			// The connection is being abandoned after a failure; a close
			// error has nowhere to be reported.
			_ = db.Close()
		}(db)
		return nil, err
	}

	return gormDB, nil
}

// switchDatabase ensures the control database exists and that the connection
// is using it going forward.
func (in *AdminConnection) switchDatabase(gormDB *gorm.DB) {

	// No specific rules about the collation or character sets here yet, just
	// taking the server defaults.
	// TODO: Could allow setting these (and the name) in a generic Config class.
	createQuery := "CREATE DATABASE IF NOT EXISTS " + orm.DatabaseName
	gormDB.Exec(createQuery)

	createQuery = "USE " + orm.DatabaseName
	gormDB.Exec(createQuery)
}

// AllowedNamespace reports whether resources in the given namespace may use
// this AdminConnection. The AdminConnection's own namespace is always
// allowed. Other namespaces are allowed only by an AdminConnection in
// adminNamespace, and must match an allowedNamespaces entry, either exactly or
// by prefix pattern ending in `*`.
func (in *AdminConnection) AllowedNamespace(adminNamespace, namespace string) bool {
	if namespace == in.Namespace {
		return true
	}
	if adminNamespace == "" || in.Namespace != adminNamespace {
		return false
	}

	for _, allowedNamespace := range in.Spec.AllowedNamespaces {
		if allowedNamespace == namespace {
			return true
		}
		if before, ok := strings.CutSuffix(allowedNamespace, "*"); ok {
			if strings.HasPrefix(namespace, before) {
				return true
			}
		}
	}

	return false
}

// databaseNameKeptByTombstone reports whether a tombstone keeps the database
// name for someone other than this cluster's resource in its namespace.
// A tombstone is a reservation of the name itself, so tombstones of every
// cluster count: only a tombstone of this cluster for this namespace is
// claimable. Owner and intent rows are not consulted here.
func databaseNameKeptByTombstone(gormDB *gorm.DB, clusterID string, namespace string, name string,
	sameName func(a string, b string) bool) (bool, error) {
	claims, err := orm.DatabaseTombstoneClaims(gormDB, clusterID, name)
	if err != nil {
		return false, err
	}
	for _, claim := range claims {
		if sameName(claim.DatabaseName, name) && claim.ClusterId == clusterID && !claim.Trusted {
			return false, &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: claim.Uuid,
				ClusterID: claim.ClusterId, Name: claim.DatabaseName, Reason: claim.UntrustedReason}
		}
		if sameName(claim.DatabaseName, name) && (claim.ClusterId != clusterID || claim.Namespace != namespace) {
			return true, nil
		}
	}
	return false, nil
}

// userNameKeptByTombstone is databaseNameKeptByTombstone for one account.
func userNameKeptByTombstone(gormDB *gorm.DB, clusterID string, namespace string, name string, host string) (bool, error) {
	claims, err := orm.UserTombstoneClaims(gormDB, clusterID, name, host)
	if err != nil {
		return false, err
	}
	for _, claim := range claims {
		if claim.Username == name && strings.EqualFold(claim.Host, host) && claim.ClusterId == clusterID && !claim.Trusted {
			return false, &orm.UntrustedRowError{Table: orm.TableUsers, Uuid: claim.Uuid,
				ClusterID: claim.ClusterId, Name: claim.Username, Reason: claim.UntrustedReason}
		}
		if claim.Username == name && strings.EqualFold(claim.Host, host) &&
			(claim.ClusterId != clusterID || claim.Namespace != namespace) {
			return true, nil
		}
	}
	return false, nil
}

// DatabaseMine reports whether the database referenced by the Database
// resource is unowned, owned by this resource, or an existing database this
// resource may adopt under a tombstone/reservation of its namespace. rowGone,
// when given, tells whether a row of the resource's own namespace belongs to a
// resource that is gone or was replaced. An error means the answer is unknown.
func (in *AdminConnection) DatabaseMine(gormDB *gorm.DB, clusterID string, database *Database,
	rowGone ...orm.DatabaseRowGone) (bool, error) {

	// If it doesn't exist, go ahead and take it — unless a tombstone of
	// another cluster or namespace keeps the name. nameFree is asked
	// before every create and rename and carries that rule; this is
	// belt and braces.
	schema, err := orm.DatabaseExists(gormDB, database.EffectiveName())
	if err != nil {
		return false, err
	}
	if schema == nil {
		naming, err := orm.ReadGrantNaming(gormDB)
		if err != nil {
			return false, err
		}
		kept, err := databaseNameKeptByTombstone(gormDB, clusterID, database.Namespace,
			database.EffectiveName(), naming.SameName)
		if err != nil || kept {
			return !kept, err
		}
		return true, nil
	}

	// If it does exist, the ownership ledger has to agree — either recording
	// this resource, or authorizing it to adopt by a same-namespace tombstone.
	recorded, err := in.DatabaseRecorded(gormDB, clusterID, database)
	if err != nil || recorded {
		return recorded, err
	}
	return in.DatabaseAdoptable(gormDB, clusterID, database, rowGone...)
}

// DatabaseAdoptable reports whether the database exists on the server, is not
// already recorded as this resource's own, and is named by a tombstone or
// reservation row of this resource's own namespace — or by a row of that
// namespace whose resource is gone or replaced (rowGone) — with no other
// resource's row claiming it. Such an object is observed and recorded as the
// resource's own, never created or altered on adoption.
func (in *AdminConnection) DatabaseAdoptable(gormDB *gorm.DB, clusterID string, database *Database,
	rowGone ...orm.DatabaseRowGone) (bool, error) {

	if database.UID == "" {
		return false, nil
	}
	schema, err := orm.DatabaseExists(gormDB, database.EffectiveName())
	if err != nil || schema == nil {
		return false, err
	}
	recorded, err := in.DatabaseRecorded(gormDB, clusterID, database)
	if err != nil || recorded {
		return false, err
	}
	naming, err := orm.ReadGrantNaming(gormDB)
	if err != nil {
		return false, err
	}
	// A tombstone of another cluster keeps the name even when this
	// cluster's own tombstone authorizes adoption.
	kept, err := databaseNameKeptByTombstone(gormDB, clusterID, database.Namespace,
		database.EffectiveName(), naming.SameName)
	if err != nil || kept {
		return false, err
	}
	records, err := orm.DatabaseRecords(gormDB, clusterID, database.EffectiveName())
	if err != nil {
		return false, err
	}

	var gone orm.DatabaseRowGone
	if len(rowGone) > 0 {
		gone = rowGone[0]
	}
	uid := string(database.UID)
	authorized := false
	for _, record := range records {
		if !naming.SameName(record.DatabaseName, database.EffectiveName()) {
			continue
		}
		if !record.Trusted {
			return false, &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: record.Uuid,
				ClusterID: record.ClusterId, Name: record.DatabaseName, Reason: record.UntrustedReason}
		}
		if orm.IsTombstoneKey(record.Uuid) {
			if record.Namespace == database.Namespace {
				authorized = true
			}
			continue
		}
		if record.Uuid == uid || record.Uuid == orm.CreateKey(uid) {
			continue
		}
		if record.Namespace == database.Namespace && gone != nil {
			left, err := gone(record)
			if err != nil {
				return false, err
			}
			if left {
				// A leftover row of this namespace: the same-namespace resume.
				authorized = true
				continue
			}
		}
		// Another resource's row claims the name.
		return false, nil
	}
	return authorized, nil
}

// DatabaseRecorded reports whether the ownership ledger positively matches
// this Database resource, and no other resource claims the same database. It
// does not consider whether the database exists. A tombstone is not a record
// of any resource: it authorizes adoption (see DatabaseAdoptable), which
// replaces it with a row of this resource's UID.
func (in *AdminConnection) DatabaseRecorded(gormDB *gorm.DB, clusterID string, database *Database) (bool, error) {

	naming, err := orm.ReadGrantNaming(gormDB)
	if err != nil {
		return false, err
	}
	records, err := orm.DatabaseRecords(gormDB, clusterID, database.EffectiveName())
	if err != nil {
		return false, err
	}

	mine := false
	for _, record := range records {
		if !naming.SameName(record.DatabaseName, database.EffectiveName()) {
			continue
		}
		if !record.Trusted {
			return false, &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: record.Uuid,
				ClusterID: record.ClusterId, Name: record.DatabaseName, Reason: record.UntrustedReason}
		}
		// The resource's own note of a step in hand is not yet a record, and a
		// tombstone is a record of no resource.
		if record.Uuid == orm.CreateKey(string(database.UID)) || orm.IsTombstoneKey(record.Uuid) {
			continue
		}
		if record.Uuid != string(database.UID) {
			return false, nil
		}
		mine = record.DatabaseName == database.EffectiveName() &&
			record.Name == database.Name &&
			record.Namespace == database.Namespace
	}
	// The row under this resource's own UID, looked up by key: a name edited
	// in SQL hides the row from the name-based lookup above, and it must still
	// block and report. The lookup is by uuid alone, regardless of cluster_id,
	// so a SQL writer who changes only cluster_id on the row cannot hide it.
	own, ok, err := orm.OwnDatabaseRow(gormDB, clusterID, string(database.UID))
	if err != nil {
		return false, err
	}
	if ok && !own.Trusted {
		return false, &orm.UntrustedRowError{Table: orm.TableDatabases, Uuid: own.Uuid,
			ClusterID: own.ClusterId, Name: own.DatabaseName, Reason: own.UntrustedReason}
	}
	return mine, nil
}

// UserMine reports whether the user referenced by the DatabaseUser resource
// is unowned, owned by this resource, or an existing account this resource may
// adopt under a tombstone/reservation of its namespace. rowGone is as
// DatabaseMine's. An error means the answer is unknown.
func (in *AdminConnection) UserMine(gormDB *gorm.DB, clusterID string, user *DatabaseUser,
	rowGone ...orm.UserRowGone) (bool, error) {

	names := make([]string, 0, 2)
	names = append(names, user.EffectiveUsername())
	if user.EffectiveUsername() != user.Status.Username && user.Status.Username != "" {
		names = append(names, user.Status.Username)
	}

	host := user.EffectiveHost()
	for _, name := range names {
		// If it doesn't exist, go ahead and take it — unless a tombstone of
		// another namespace keeps the account, as DatabaseMine.
		existing, err := orm.UserExists(gormDB, name, host)
		if err != nil {
			return false, err
		}
		if existing == nil {
			kept, err := userNameKeptByTombstone(gormDB, clusterID, user.Namespace, name, host)
			if err != nil || kept {
				return !kept, err
			}
			continue
		}

		// If it does exist, the ownership ledger has to agree — by recording
		// this resource, or by a tombstone of its namespace authorizing adoption.
		recorded, err := in.UserRecorded(gormDB, clusterID, user, name)
		if err != nil {
			return false, err
		}
		if !recorded {
			adoptable, err := in.UserAdoptable(gormDB, clusterID, user, name, rowGone...)
			if err != nil || !adoptable {
				return false, err
			}
		}
	}
	return true, nil
}

// UserAdoptable reports whether the account named exists on the server, is not
// already recorded as this resource's own, and is named by a tombstone or
// reservation row of this resource's own namespace — or by a row of that
// namespace whose resource is gone or replaced (rowGone) — with no other
// resource's row claiming it.
func (in *AdminConnection) UserAdoptable(gormDB *gorm.DB, clusterID string, user *DatabaseUser, name string,
	rowGone ...orm.UserRowGone) (bool, error) {

	if user.UID == "" || name == "" {
		return false, nil
	}
	host := user.EffectiveHost()
	existing, err := orm.UserExists(gormDB, name, host)
	if err != nil || existing == nil {
		return false, err
	}
	recorded, err := in.UserRecorded(gormDB, clusterID, user, name)
	if err != nil || recorded {
		return false, err
	}
	// A tombstone of another cluster keeps the account even when this
	// cluster's own tombstone authorizes adoption.
	kept, err := userNameKeptByTombstone(gormDB, clusterID, user.Namespace, name, host)
	if err != nil || kept {
		return false, err
	}
	records, err := orm.UserRecords(gormDB, clusterID, name, host)
	if err != nil {
		return false, err
	}

	var gone orm.UserRowGone
	if len(rowGone) > 0 {
		gone = rowGone[0]
	}
	uid := string(user.UID)
	authorized := false
	for _, record := range records {
		if record.Username != name || !strings.EqualFold(record.Host, host) {
			continue
		}
		if !record.Trusted {
			return false, &orm.UntrustedRowError{Table: orm.TableUsers, Uuid: record.Uuid,
				ClusterID: record.ClusterId, Name: record.Username, Reason: record.UntrustedReason}
		}
		if orm.IsTombstoneKey(record.Uuid) {
			if record.Namespace == user.Namespace {
				authorized = true
			}
			continue
		}
		if record.Uuid == uid || record.Uuid == orm.CreateKey(uid) || record.Uuid == orm.RenameKey(uid) {
			continue
		}
		if record.Namespace == user.Namespace && gone != nil {
			left, err := gone(record)
			if err != nil {
				return false, err
			}
			if left {
				// A leftover row of this namespace: the same-namespace resume.
				authorized = true
				continue
			}
		}
		// Another resource's row claims the name.
		return false, nil
	}
	return authorized, nil
}

// UserRecorded reports whether the ownership ledger positively matches this
// DatabaseUser resource for the given user name, and no other resource claims
// that name. It does not consider whether the user exists. A tombstone is not
// a record of any resource; it authorizes adoption (see UserAdoptable).
func (in *AdminConnection) UserRecorded(gormDB *gorm.DB, clusterID string, user *DatabaseUser, name string) (bool, error) {

	host := user.EffectiveHost()
	records, err := orm.UserRecords(gormDB, clusterID, name, host)
	if err != nil {
		return false, err
	}

	mine := false
	for _, record := range records {
		if record.Username != name || !strings.EqualFold(record.Host, host) {
			continue
		}
		if !record.Trusted {
			return false, &orm.UntrustedRowError{Table: orm.TableUsers, Uuid: record.Uuid,
				ClusterID: record.ClusterId, Name: record.Username, Reason: record.UntrustedReason}
		}
		// The resource's own notes of steps in hand are not yet records, and a
		// tombstone is a record of no resource.
		if record.Uuid == orm.CreateKey(string(user.UID)) ||
			record.Uuid == orm.RenameKey(string(user.UID)) || orm.IsTombstoneKey(record.Uuid) {
			continue
		}
		if record.Uuid != string(user.UID) {
			return false, nil
		}
		mine = record.Name == user.Name && record.Namespace == user.Namespace
	}
	// The row under this resource's own UID, looked up by key: a username or
	// host edited in SQL hides the row from the name-based lookup above,
	// and it must still block and report. The lookup is by uuid alone,
	// regardless of cluster_id, so a SQL writer who changes only cluster_id
	// on the row cannot hide it.
	own, ok, err := orm.OwnUserRow(gormDB, clusterID, string(user.UID))
	if err != nil {
		return false, err
	}
	if ok && !own.Trusted {
		return false, &orm.UntrustedRowError{Table: orm.TableUsers, Uuid: own.Uuid,
			ClusterID: own.ClusterId, Name: own.Username, Reason: own.UntrustedReason}
	}
	return mine, nil
}
