package controller

import (
	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

var _ = Describe("AdminConnection_Types", func() {

	Describe("AllowedNamespace", func() {
		DescribeTable("Namespace rules",
			func(namespaceList []string, name string, good bool) {
				adminConnection := &mysqlv2alpha1.AdminConnection{
					Namespace: "default", Name: "unused",
				}
				adminConnection.Spec.AllowedNamespaces = namespaceList
				condition := adminConnection.AllowedNamespace("default", name)

				if good {
					Expect(condition).To(BeTrue())
				} else {
					Expect(condition).To(BeFalse())
				}
			},
			Entry("Allow itself when no list", []string{}, "default", true),
			Entry("Disallow explicit thing", []string{}, "kube-system", false),
			Entry("Allow itself when any list", []string{"test1", "test2"}, "default", true),
			Entry("Disallow explicit thing not in list", []string{"test1"}, "kube-system", false),
			Entry("Allow explicit thing in list", []string{"test1"}, "test1", true),
			Entry("Allow all tests", []string{"test*"}, "test1", true),
			Entry("Allow all tests (2)", []string{"test*"}, "test-fun", true),
			Entry("Allow self with prefix", []string{"test*"}, "default", true),
			Entry("Disallow non-match with prefix", []string{"test*"}, "kube-system", false),
			Entry("Allow a prefix ending in a dash", []string{"team-a-*"}, "team-a-web", true),
			Entry("Disallow what lacks the dash", []string{"team-a-*"}, "team-ab", false),
		)

		// Asked with a dry run, so that nothing is left behind.
		DescribeTable("Entries accepted by the CRD schema",
			func(entry string, accepted bool) {
				adminConnection := &mysqlv2alpha1.AdminConnection{
					Namespace: "default", Name: "entries",
					Spec: mysqlv2alpha1.AdminConnectionSpec{
						Host:              "db.example.invalid",
						AllowedNamespaces: []string{entry},
					},
				}
				err := k8sClient.Create(ctx, adminConnection, client.DryRunAll)
				if accepted {
					Expect(err).ToNot(HaveOccurred())
				} else {
					Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
				}
			},
			Entry("a name", "team-a", true),
			Entry("a one letter name", "a", true),
			Entry("a prefix", "team*", true),
			Entry("a prefix ending in a dash", "team-a-*", true),
			Entry("a one letter prefix", "a*", true),
			Entry("a name ending in a dash", "team-", false),
			Entry("every namespace", "*", false),
			Entry("a prefix starting with a dash", "-team*", false),
			Entry("two stars", "team**", false),
			Entry("a star inside", "te*am", false),
			Entry("an upper case letter", "Team*", false),
		)

		DescribeTable("count only in the admin namespace",
			func(adminNamespace string, namespace string, good bool) {
				adminConnection := &mysqlv2alpha1.AdminConnection{
					Namespace: "local", Name: "unused",
				}
				adminConnection.Spec.AllowedNamespaces = []string{"listed", "pre*"}
				Expect(adminConnection.AllowedNamespace(adminNamespace, namespace)).To(Equal(good))
			},
			Entry("its own namespace", "central", "local", true),
			Entry("its own namespace with no admin namespace", "", "local", true),
			Entry("a listed namespace", "central", "listed", false),
			Entry("a matching namespace", "central", "prefixed", false),
			Entry("a listed namespace with no admin namespace", "", "listed", false),
			Entry("a listed namespace when it is central", "local", "listed", true),
		)
	})

	Describe("DatabaseMine", func() {
		var gormDB *gorm.DB
		var err error
		var managedDatabase *orm.ManagedDatabase
		var database *mysqlv2alpha1.Database
		cache := make(map[types.UID]*orm.ConnectionDefinition)
		var saveGormDb, createDb bool

		BeforeEach(func() {
			gormDB, err = ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
			Expect(err).NotTo(HaveOccurred())
			Expect(gormDB).NotTo(BeNil())

			newUID := uuid.New()
			database = &mysqlv2alpha1.Database{
				UID:       types.UID(newUID.String()),
				Namespace: "default",
				Name:      "test",
				Spec: mysqlv2alpha1.DatabaseSpec{
					// A name no other spec uses: a second claim on a name
					// means it is not owned.
					Name: "mine-check",
				},
			}

			managedDatabase = &orm.ManagedDatabase{
				Uuid:         newUID.String(),
				ClusterId:    testClusterID,
				Namespace:    database.Namespace,
				Name:         database.Name,
				DatabaseName: database.Spec.Name,
			}
			saveGormDb = true
			createDb = true
		})

		JustBeforeEach(func() {
			if saveGormDb {
				tx := gormDB.Create(managedDatabase)
				Expect(tx.Error).ToNot(HaveOccurred())
				// Signed, as the operator would have written it.
				Expect(orm.AdminSweepResignDatabaseRow(gormDB, testClusterID, managedDatabase.Uuid)).To(Succeed())
			}

			if createDb {
				createQuery := "CREATE DATABASE `" + database.Spec.Name + "`"
				tx := gormDB.Exec(createQuery)
				Expect(tx.Error).ToNot(HaveOccurred())
			}
		})

		JustAfterEach(func() {
			if createDb {
				dropQuery := "DROP DATABASE IF EXISTS `" + database.Spec.Name + "`"
				tx := gormDB.Exec(dropQuery)
				Expect(tx.Error).ToNot(HaveOccurred())
			}
			// Only this spec's own record.
			Expect(gormDB.Delete(&orm.ManagedDatabase{}, "uuid = ?", managedDatabase.Uuid).Error).To(Succeed())
		})

		Describe("Database does exist in the table, and in the server, and it is a match.", func() {
			It("returns true for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeTrue())
			})
		})

		Describe("Database doesn't exist in the table or server", func() {
			BeforeEach(func() {
				createDb = false
				saveGormDb = false
			})
			It("returns true for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeTrue())
			})
		})

		Describe("Database does exist in the table, but not in the server", func() {
			BeforeEach(func() {
				createDb = false
			})
			It("returns true for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeTrue())
			})
		})

		Describe("Another record claims the same database", func() {
			const otherUID = "another-claim"

			JustBeforeEach(func() {
				other := *managedDatabase
				other.Uuid = otherUID
				Expect(gormDB.Create(&other).Error).To(Succeed())
				Expect(orm.AdminSweepResignDatabaseRow(gormDB, testClusterID, otherUID)).To(Succeed())
				DeferCleanup(func() {
					Expect(gormDB.Delete(&orm.ManagedDatabase{}, "uuid = ?", otherUID).Error).To(Succeed())
				})
			})

			It("returns false for mine.", func() {
				Expect(ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)).To(BeFalse())
			})
		})

		Describe("Another record differs from the database name only in case", func() {
			const otherUID = "another-case"

			JustBeforeEach(func() {
				other := *managedDatabase
				other.Uuid = otherUID
				other.DatabaseName = "Mine-Check"
				Expect(gormDB.Create(&other).Error).To(Succeed())
				Expect(orm.AdminSweepResignDatabaseRow(gormDB, testClusterID, otherUID)).To(Succeed())
				DeferCleanup(func() {
					Expect(gormDB.Delete(&orm.ManagedDatabase{}, "uuid = ?", otherUID).Error).To(Succeed())
				})
			})

			It("returns true for mine.", func() {
				Expect(ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)).To(BeTrue())
			})
		})

		Describe("Database does exist in the table, and in the server, but not my UID", func() {
			BeforeEach(func() {
				managedDatabase.Uuid = uuid.New().String()
			})
			It("returns false for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeFalse())
			})
		})

		Describe("Database does exist in the table, and in the server, but not my k8s name", func() {
			BeforeEach(func() {
				managedDatabase.Name = "wrongk8sname"
			})
			It("returns false for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeFalse())
			})
		})

		Describe("Database does exist in the table, and in the server, but not my k8s namespace", func() {
			BeforeEach(func() {
				managedDatabase.Namespace = "wrongnamespace"
			})
			It("returns false for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeFalse())
			})
		})

		Describe("Database does exist in the table, and in the server, but not my database name", func() {
			BeforeEach(func() {
				managedDatabase.DatabaseName = "wrongdatabasename"
			})
			It("returns false for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, testClusterID, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeFalse())
			})
		})
	})

	Describe("UserMine", func() {
		var gormDB *gorm.DB
		var err error
		var managedUser *orm.ManagedUser
		var user *mysqlv2alpha1.DatabaseUser
		cache := make(map[types.UID]*orm.ConnectionDefinition)
		var saveGormDb, createUser bool

		BeforeEach(func() {
			gormDB, err = ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
			Expect(err).NotTo(HaveOccurred())
			Expect(gormDB).NotTo(BeNil())

			newUID := uuid.New()
			user = &mysqlv2alpha1.DatabaseUser{
				UID:       types.UID(newUID.String()),
				Namespace: "default",
				Name:      "test",
				Spec: mysqlv2alpha1.DatabaseUserSpec{
					Username: "mine-check",
				},
			}

			managedUser = &orm.ManagedUser{
				Uuid:      newUID.String(),
				ClusterId: testClusterID,
				Namespace: user.Namespace,
				Name:      user.Name,
				Username:  user.Spec.Username,
			}
			saveGormDb = true
			createUser = true
		})

		JustBeforeEach(func() {
			if saveGormDb {
				tx := gormDB.Create(managedUser)
				Expect(tx.Error).ToNot(HaveOccurred())
				// Signed, as the operator would have written it.
				Expect(orm.AdminSweepResignUserRow(gormDB, testClusterID, managedUser.Uuid)).To(Succeed())
			}

			if createUser {
				createQuery := "CREATE USER '" + mysqlv2alpha1.Escape(user.Spec.Username) + "'"
				tx := gormDB.Exec(createQuery)
				Expect(tx.Error).ToNot(HaveOccurred())
			}
		})

		JustAfterEach(func() {
			if createUser {
				dropQuery := "DROP USER IF EXISTS '" + mysqlv2alpha1.Escape(user.Spec.Username) + "'"
				tx := gormDB.Exec(dropQuery)
				Expect(tx.Error).ToNot(HaveOccurred())
			}
			// Only this spec's own record.
			Expect(gormDB.Delete(&orm.ManagedUser{}, "uuid = ?", managedUser.Uuid).Error).To(Succeed())
		})

		Describe("Another record claims the same user", func() {
			const otherUID = "another-user-claim"

			JustBeforeEach(func() {
				other := *managedUser
				other.Uuid = otherUID
				Expect(gormDB.Create(&other).Error).To(Succeed())
				Expect(orm.AdminSweepResignUserRow(gormDB, testClusterID, otherUID)).To(Succeed())
				DeferCleanup(func() {
					Expect(gormDB.Delete(&orm.ManagedUser{}, "uuid = ?", otherUID).Error).To(Succeed())
				})
			})

			It("returns false for mine.", func() {
				Expect(ServerAdminConnection.UserMine(gormDB, testClusterID, user)).To(BeFalse())
			})
		})

		Describe("User does exist in the table, and in the server, and it is a match.", func() {
			It("returns true for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, testClusterID, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeTrue())
			})
		})

		Describe("User doesn't exist in the table or server", func() {
			BeforeEach(func() {
				createUser = false
				saveGormDb = false
			})
			It("returns true for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, testClusterID, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeTrue())
			})
		})

		Describe("User does exist in the table, but not in the server", func() {
			BeforeEach(func() {
				createUser = false
			})
			It("returns true for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, testClusterID, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeTrue())
			})
		})

		Describe("User does exist in the table, and in the server, but not my UID", func() {
			BeforeEach(func() {
				managedUser.Uuid = uuid.New().String()
			})
			It("returns false for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, testClusterID, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeFalse())
			})
		})

		Describe("User does exist in the table, and in the server, but not my k8s name", func() {
			BeforeEach(func() {
				managedUser.Name = "wrongk8sname"
			})
			It("returns false for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, testClusterID, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeFalse())
			})
		})

		Describe("User does exist in the table, and in the server, but not my k8s namespace", func() {
			BeforeEach(func() {
				managedUser.Namespace = "wrongnamespace"
			})
			It("returns false for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, testClusterID, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeFalse())
			})
		})

		Describe("User does exist in the table, and in the server, but not my user name", func() {
			BeforeEach(func() {
				managedUser.Username = "wrongusername"
			})
			It("returns false for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, testClusterID, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeFalse())
			})
		})
	})
})

var _ = Describe("AdminConnection.ResolveEndpoint", func() {
	const namespace = "resolve-endpoint"

	connection := func(spec mysqlv2alpha1.AdminConnectionSpec) *mysqlv2alpha1.AdminConnection {
		return &mysqlv2alpha1.AdminConnection{
			Namespace: namespace, Name: "server",
			Spec: spec,
		}
	}
	endpoints := func(data map[string]string) *v1.ConfigMap {
		return &v1.ConfigMap{
			Namespace: namespace, Name: "endpoints",
			Data: data,
		}
	}
	ref := func(hostKey, portKey string) mysqlv2alpha1.EndpointConfigMapRef {
		return mysqlv2alpha1.EndpointConfigMapRef{Name: "endpoints", HostKey: hostKey, PortKey: portKey}
	}
	resolve := func(ac *mysqlv2alpha1.AdminConnection, objects ...client.Object) (string, int32, error) {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()
		return ac.ResolveEndpoint(ctx, c)
	}

	It("uses the inline host and port", func() {
		host, port, err := resolve(connection(mysqlv2alpha1.AdminConnectionSpec{Host: "db.example.invalid", Port: 3307}))
		Expect(err).ToNot(HaveOccurred())
		Expect(host).To(Equal("db.example.invalid"))
		Expect(port).To(Equal(int32(3307)))
	})

	It("defaults an unset inline port to 3306", func() {
		host, port, err := resolve(connection(mysqlv2alpha1.AdminConnectionSpec{Host: "db.example.invalid"}))
		Expect(err).ToNot(HaveOccurred())
		Expect(host).To(Equal("db.example.invalid"))
		Expect(port).To(Equal(int32(3306)))
	})

	It("reads host and port from the ConfigMap", func() {
		ac := connection(mysqlv2alpha1.AdminConnectionSpec{EndpointConfigMap: ref("db-host", "db-port")})
		host, port, err := resolve(ac, endpoints(map[string]string{"db-host": "cm.example.invalid", "db-port": "3307"}))
		Expect(err).ToNot(HaveOccurred())
		Expect(host).To(Equal("cm.example.invalid"))
		Expect(port).To(Equal(int32(3307)))
	})

	It("defaults the port when portKey is unset", func() {
		ac := connection(mysqlv2alpha1.AdminConnectionSpec{EndpointConfigMap: ref("db-host", "")})
		host, port, err := resolve(ac, endpoints(map[string]string{"db-host": "cm.example.invalid"}))
		Expect(err).ToNot(HaveOccurred())
		Expect(host).To(Equal("cm.example.invalid"))
		Expect(port).To(Equal(int32(3306)))
	})

	It("defaults the port when the port key is absent from the ConfigMap", func() {
		ac := connection(mysqlv2alpha1.AdminConnectionSpec{EndpointConfigMap: ref("db-host", "db-port")})
		host, port, err := resolve(ac, endpoints(map[string]string{"db-host": "cm.example.invalid"}))
		Expect(err).ToNot(HaveOccurred())
		Expect(host).To(Equal("cm.example.invalid"))
		Expect(port).To(Equal(int32(3306)))
	})

	It("errors when the ConfigMap is missing", func() {
		ac := connection(mysqlv2alpha1.AdminConnectionSpec{EndpointConfigMap: ref("db-host", "")})
		_, _, err := resolve(ac)
		Expect(err).To(HaveOccurred())
	})

	It("errors when the host key is missing", func() {
		ac := connection(mysqlv2alpha1.AdminConnectionSpec{EndpointConfigMap: ref("db-host", "")})
		_, _, err := resolve(ac, endpoints(map[string]string{"other": "value"}))
		Expect(err).To(HaveOccurred())
	})

	It("errors when the host key is empty", func() {
		ac := connection(mysqlv2alpha1.AdminConnectionSpec{EndpointConfigMap: ref("db-host", "")})
		_, _, err := resolve(ac, endpoints(map[string]string{"db-host": ""}))
		Expect(err).To(HaveOccurred())
	})

	DescribeTable("errors on a port that is not between 1 and 65535", func(value string) {
		ac := connection(mysqlv2alpha1.AdminConnectionSpec{EndpointConfigMap: ref("db-host", "db-port")})
		_, _, err := resolve(ac, endpoints(map[string]string{"db-host": "cm.example.invalid", "db-port": value}))
		Expect(err).To(HaveOccurred())
	},
		Entry("not a number", "abc"),
		Entry("zero", "0"),
		Entry("too large", "65536"),
	)

	It("reads only from its own namespace", func() {
		ac := connection(mysqlv2alpha1.AdminConnectionSpec{EndpointConfigMap: ref("db-host", "")})
		elsewhere := &v1.ConfigMap{
			Namespace: "elsewhere", Name: "endpoints",
			Data: map[string]string{"db-host": "other.example.invalid"},
		}
		_, _, err := resolve(ac, elsewhere)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("AdminConnectionSpec endpoint admission (CEL)", func() {
	DescribeTable("host and endpointConfigMap rules",
		func(spec mysqlv2alpha1.AdminConnectionSpec, accepted bool) {
			adminConnection := &mysqlv2alpha1.AdminConnection{
				Namespace: "default", Name: "endpoint-cel",
				Spec: spec,
			}
			err := k8sClient.Create(ctx, adminConnection, client.DryRunAll)
			if accepted {
				Expect(err).ToNot(HaveOccurred())
			} else {
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
			}
		},
		Entry("inline host alone", mysqlv2alpha1.AdminConnectionSpec{Host: "db.example.invalid"}, true),
		Entry("inline host and port", mysqlv2alpha1.AdminConnectionSpec{Host: "db.example.invalid", Port: 3307}, true),
		Entry("ConfigMap ref alone", mysqlv2alpha1.AdminConnectionSpec{
			EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{Name: "endpoints", HostKey: "db-host"},
		}, true),
		Entry("ConfigMap ref with portKey", mysqlv2alpha1.AdminConnectionSpec{
			EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{Name: "endpoints", HostKey: "db-host", PortKey: "db-port"},
		}, true),
		Entry("neither host nor ref", mysqlv2alpha1.AdminConnectionSpec{}, false),
		Entry("both host and ref", mysqlv2alpha1.AdminConnectionSpec{
			Host:              "db.example.invalid",
			EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{Name: "endpoints", HostKey: "db-host"},
		}, false),
		Entry("port with a ref", mysqlv2alpha1.AdminConnectionSpec{
			Port:              3306,
			EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{Name: "endpoints", HostKey: "db-host"},
		}, false),
		Entry("ref with a non-DNS-1123 name", mysqlv2alpha1.AdminConnectionSpec{
			EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{Name: "Endpoints_Bad", HostKey: "db-host"},
		}, false),
		Entry("ref with an empty hostKey", mysqlv2alpha1.AdminConnectionSpec{
			EndpointConfigMap: mysqlv2alpha1.EndpointConfigMapRef{Name: "endpoints", HostKey: ""},
		}, false),
	)

	// Sent unstructured so spec is present as {} (Go's omitzero would omit an
	// empty struct's spec entirely, failing root required instead).
	It("rejects an explicit empty spec object", func() {
		raw := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": mysqlv2alpha1.GroupVersion.String(),
			"kind":       "AdminConnection",
			"metadata":   map[string]any{"namespace": "default", "name": "empty-spec"},
			"spec":       map[string]any{},
		}}
		err := k8sClient.Create(ctx, raw, client.DryRunAll)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
	})

	It("does not default an omitted inline port to 3306 on the object", func() {
		adminConnection := &mysqlv2alpha1.AdminConnection{
			Namespace: "default", Name: "no-port-default",
			Spec: mysqlv2alpha1.AdminConnectionSpec{Host: "db.example.invalid"},
		}
		Expect(k8sClient.Create(ctx, adminConnection)).To(Succeed())
		DeferCleanup(deleteAndWait, adminConnection)
		Expect(adminConnection.Spec.Port).To(Equal(int32(0)))
		host, port, err := adminConnection.ResolveEndpoint(ctx, k8sClient)
		Expect(err).ToNot(HaveOccurred())
		Expect(host).To(Equal("db.example.invalid"))
		Expect(port).To(Equal(int32(3306)))
	})
})
