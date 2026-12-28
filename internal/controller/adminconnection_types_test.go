package controller

import (
	"github.com/cuppett/mysql-dba-operator/orm"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

var _ = Describe("AdminConnection_Types", func() {

	Describe("AllowedNamespace", func() {
		DescribeTable("Namespace rules",
			func(namespaceList []string, name string, good bool) {
				adminConnection := &mysqlv2alpha1.AdminConnection{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "unused"},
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
					ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "entries"},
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
					ObjectMeta: metav1.ObjectMeta{Namespace: "local", Name: "unused"},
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
			gormDB, err = ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, cache)
			Expect(err).NotTo(HaveOccurred())
			Expect(gormDB).NotTo(BeNil())

			newUID := uuid.New()
			database = &mysqlv2alpha1.Database{
				ObjectMeta: metav1.ObjectMeta{
					UID:       types.UID(newUID.String()),
					Namespace: "default",
					Name:      "test",
				},
				Spec: mysqlv2alpha1.DatabaseSpec{
					// A name no other spec uses: a second claim on a name
					// means it is not owned.
					Name: "mine-check",
				},
			}

			managedDatabase = &orm.ManagedDatabase{
				Uuid:         newUID.String(),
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
				Expect(tx.Error).To(BeNil())
			}

			if createDb {
				createQuery := "CREATE DATABASE `" + database.Spec.Name + "`"
				tx := gormDB.Exec(createQuery)
				Expect(tx.Error).To(BeNil())
			}
		})

		JustAfterEach(func() {
			if createDb {
				dropQuery := "DROP DATABASE IF EXISTS `" + database.Spec.Name + "`"
				tx := gormDB.Exec(dropQuery)
				Expect(tx.Error).To(BeNil())
			}
			// Only this spec's own record.
			Expect(gormDB.Delete(&orm.ManagedDatabase{}, "uuid = ?", managedDatabase.Uuid).Error).To(Succeed())
		})

		Describe("Database does exist in the table, and in the server, and it is a match.", func() {
			It("returns true for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, database)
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
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeTrue())
			})
		})

		Describe("Database does exist in the table, but not in the server", func() {
			BeforeEach(func() {
				createDb = false
			})
			It("returns true for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, database)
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
				DeferCleanup(func() {
					Expect(gormDB.Delete(&orm.ManagedDatabase{}, "uuid = ?", otherUID).Error).To(Succeed())
				})
			})

			It("returns false for mine.", func() {
				Expect(ServerAdminConnection.DatabaseMine(gormDB, database)).To(BeFalse())
			})
		})

		Describe("Another record differs from the database name only in case", func() {
			const otherUID = "another-case"

			JustBeforeEach(func() {
				other := *managedDatabase
				other.Uuid = otherUID
				other.DatabaseName = "Mine-Check"
				Expect(gormDB.Create(&other).Error).To(Succeed())
				DeferCleanup(func() {
					Expect(gormDB.Delete(&orm.ManagedDatabase{}, "uuid = ?", otherUID).Error).To(Succeed())
				})
			})

			It("returns true for mine.", func() {
				Expect(ServerAdminConnection.DatabaseMine(gormDB, database)).To(BeTrue())
			})
		})

		Describe("Database does exist in the table, and in the server, but not my UID", func() {
			BeforeEach(func() {
				managedDatabase.Uuid = uuid.New().String()
			})
			It("returns false for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeFalse())
			})
		})

		Describe("Database does exist in the table, and in the server, but not my k8s name", func() {
			BeforeEach(func() {
				managedDatabase.Name = "wrongk8sname"
			})
			It("returns false for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeFalse())
			})
		})

		Describe("Database does exist in the table, and in the server, but not my k8s namespace", func() {
			BeforeEach(func() {
				managedDatabase.Namespace = "wrongnamespace"
			})
			It("returns false for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, database)
				Expect(err).ToNot(HaveOccurred())
				Expect(isDatabaseMine).To(BeFalse())
			})
		})

		Describe("Database does exist in the table, and in the server, but not my database name", func() {
			BeforeEach(func() {
				managedDatabase.DatabaseName = "wrongdatabasename"
			})
			It("returns false for mine.", func() {
				isDatabaseMine, err := ServerAdminConnection.DatabaseMine(gormDB, database)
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
			gormDB, err = ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, cache)
			Expect(err).NotTo(HaveOccurred())
			Expect(gormDB).NotTo(BeNil())

			newUID := uuid.New()
			user = &mysqlv2alpha1.DatabaseUser{
				ObjectMeta: metav1.ObjectMeta{
					UID:       types.UID(newUID.String()),
					Namespace: "default",
					Name:      "test",
				},
				Spec: mysqlv2alpha1.DatabaseUserSpec{
					Username: "mine-check",
				},
			}

			managedUser = &orm.ManagedUser{
				Uuid:      newUID.String(),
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
				Expect(tx.Error).To(BeNil())
			}

			if createUser {
				createQuery := "CREATE USER '" + mysqlv2alpha1.Escape(user.Spec.Username) + "'"
				tx := gormDB.Exec(createQuery)
				Expect(tx.Error).To(BeNil())
			}
		})

		JustAfterEach(func() {
			if createUser {
				dropQuery := "DROP USER IF EXISTS '" + mysqlv2alpha1.Escape(user.Spec.Username) + "'"
				tx := gormDB.Exec(dropQuery)
				Expect(tx.Error).To(BeNil())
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
				DeferCleanup(func() {
					Expect(gormDB.Delete(&orm.ManagedUser{}, "uuid = ?", otherUID).Error).To(Succeed())
				})
			})

			It("returns false for mine.", func() {
				Expect(ServerAdminConnection.UserMine(gormDB, user)).To(BeFalse())
			})
		})

		Describe("User does exist in the table, and in the server, and it is a match.", func() {
			It("returns true for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, user)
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
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeTrue())
			})
		})

		Describe("User does exist in the table, but not in the server", func() {
			BeforeEach(func() {
				createUser = false
			})
			It("returns true for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeTrue())
			})
		})

		Describe("User does exist in the table, and in the server, but not my UID", func() {
			BeforeEach(func() {
				managedUser.Uuid = uuid.New().String()
			})
			It("returns false for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeFalse())
			})
		})

		Describe("User does exist in the table, and in the server, but not my k8s name", func() {
			BeforeEach(func() {
				managedUser.Name = "wrongk8sname"
			})
			It("returns false for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeFalse())
			})
		})

		Describe("User does exist in the table, and in the server, but not my k8s namespace", func() {
			BeforeEach(func() {
				managedUser.Namespace = "wrongnamespace"
			})
			It("returns false for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeFalse())
			})
		})

		Describe("User does exist in the table, and in the server, but not my user name", func() {
			BeforeEach(func() {
				managedUser.Username = "wrongusername"
			})
			It("returns false for mine.", func() {
				isUserMine, err := ServerAdminConnection.UserMine(gormDB, user)
				Expect(err).ToNot(HaveOccurred())
				Expect(isUserMine).To(BeFalse())
			})
		})
	})
})
