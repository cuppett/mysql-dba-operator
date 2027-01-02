package controller

import (
	"github.com/cuppett/mysql-dba-operator/orm"

	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	. "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
)

var _ = Describe("DatabaseUser", func() {

	Describe("Creation Scenario", func() {

		It("Happy Path", func(ctx SpecContext) {

			databaseUser := &DatabaseUser{
				Name:      "test-user",
				Namespace: ServerAdminConnection.Namespace,
				Spec: DatabaseUserSpec{
					AdminConnection: AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Username:       "test-user",
					Authentication: generatedPassword("test-user-password"),
				},
			}

			err := k8sClient.Create(ctx, databaseUser)
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				databaseNamespacedName := types.NamespacedName{
					Namespace: databaseUser.Namespace,
					Name:      databaseUser.Name,
				}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).ToNot(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("Created user"))

			// Getting database connection
			cache := make(map[types.UID]*orm.ConnectionDefinition)
			gormDB, err := ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
			Expect(err).ToNot(HaveOccurred())

			// Poll: the row is signed in a single upsert and leases are
			// stamped at write, so ownership converges without an unsigned
			// window.
			Eventually(func() (bool, error) {
				return ServerAdminConnection.UserMine(gormDB, testClusterID, databaseUser)
			}).WithContext(ctx).Should(BeTrue())

		}, NodeTimeout(time.Second*30))

		It("User Removed Path", func(ctx SpecContext) {

			// Pre-reqs
			username := "missing-user"
			databaseNamespacedName := types.NamespacedName{
				Name:      username,
				Namespace: ServerAdminConnection.Namespace,
			}

			// Getting database connection
			cache := make(map[types.UID]*orm.ConnectionDefinition)
			gormDB, err := ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
			Expect(err).ToNot(HaveOccurred())

			databaseUser := &DatabaseUser{
				Name:      username,
				Namespace: ServerAdminConnection.Namespace,
				Spec: DatabaseUserSpec{
					AdminConnection: AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Username:       username,
					Authentication: generatedPassword(username + "-password"),
				},
			}

			err = k8sClient.Create(ctx, databaseUser)
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).ToNot(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("Created user"))

			// Check the actual database if the user exists again
			var count int64
			gormDB.Model(&orm.MySqlUser{}).Where("User = ?", username).Count(&count)
			Expect(count).To(Equal(int64(1)))

			// Remove database user underneath
			dropQuery := "DROP USER '" + Escape(username) + "'"
			tx := gormDB.Exec(dropQuery)
			Expect(tx.Error).ToNot(HaveOccurred())

			// Tickle so it gets put back via reconcile.
			// Continue to do this until we stop getting 409.
			Eventually(func() error {

				err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
				Expect(err).ToNot(HaveOccurred())
				databaseUser.Spec.TlsOptions = &TlsOptions{Required: TlsRequired}
				err = k8sClient.Update(ctx, databaseUser)
				return err
			}).WithContext(ctx).Should(Succeed())

			Eventually(func() int64 {
				// Check the actual database if the user exists again
				gormDB.Model(&orm.MySqlUser{}).Where("User = ?", username).Count(&count)
				return count
			}).WithContext(ctx).Should(Equal(int64(1)))

			err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
			Expect(err).ToNot(HaveOccurred())
			// The recreate reconcile reports "Created user"; a follow-up
			// reconcile (triggered by the status/spec write) may already have
			// altered the user again. Both are healthy terminal states; the
			// invariant is that the user exists and is owned, checked above.
			Expect(databaseUser.Status.Message).To(Or(Equal("Created user"), Equal("User altered")))

			// Poll: the row is signed in a single upsert and leases are
			// stamped at write, so ownership converges without an unsigned
			// window.
			Eventually(func() (bool, error) {
				return ServerAdminConnection.UserMine(gormDB, testClusterID, databaseUser)
			}).WithContext(ctx).Should(BeTrue())

		}, NodeTimeout(time.Second*30))

		It("User Removed With Database", func(ctx SpecContext) {

			// Pre-reqs
			username := "missing-user-with-db"
			databaseNamespacedName := types.NamespacedName{
				Name:      username,
				Namespace: ServerAdminConnection.Namespace,
			}

			// Getting database connection
			cache := make(map[types.UID]*orm.ConnectionDefinition)
			gormDB, err := ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
			Expect(err).ToNot(HaveOccurred())

			// Creating database to use.
			database := &Database{
				Name:      "test-database-grant",
				Namespace: ServerAdminConnection.Namespace,
				Spec: DatabaseSpec{
					AdminConnection: AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Name: "test-database-grant",
				},
			}
			err = k8sClient.Create(ctx, database)
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() string {
				databaseObject := &Database{}
				databaseNamespacedName := types.NamespacedName{
					Namespace: database.Namespace,
					Name:      database.Name,
				}
				err := k8sClient.Get(ctx, databaseNamespacedName, databaseObject)
				Expect(err).ToNot(HaveOccurred())
				return databaseObject.Status.Message
			}).WithContext(ctx).Should(Equal("Database in sync"))

			databaseUser := &DatabaseUser{
				Name:      username,
				Namespace: ServerAdminConnection.Namespace,
				Spec: DatabaseUserSpec{
					AdminConnection: AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Username:       username,
					Authentication: generatedPassword(username + "-password"),
					DatabasePermissions: []DatabasePermission{
						{
							Name: "test-database-grant",
							Grants: []string{
								"ALL",
							},
						},
					},
				},
			}

			err = k8sClient.Create(ctx, databaseUser)
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).ToNot(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("Created user"))

			// Check the actual database if the user exists again
			var count int64
			gormDB.Model(&orm.MySqlUser{}).Where("User = ?", username).Count(&count)
			Expect(count).To(Equal(int64(1)))

			// Check the actual database if the user grant exists
			gormDB.Model(&orm.MySqlDb{}).Where("User = ?", username).Count(&count)
			Expect(count).To(Equal(int64(1)))

			// Remove database user underneath
			dropQuery := "DROP USER '" + Escape(username) + "'"
			tx := gormDB.Exec(dropQuery)
			Expect(tx.Error).ToNot(HaveOccurred())

			// Tickle so it gets put back via reconcile.
			// Continue to do this until we stop getting 409.
			Eventually(func() error {

				err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
				Expect(err).ToNot(HaveOccurred())
				databaseUser.Spec.TlsOptions = &TlsOptions{Required: TlsRequired}
				err = k8sClient.Update(ctx, databaseUser)
				return err
			}).WithContext(ctx).Should(Succeed())

			// Check the actual database if the user exists again
			Eventually(func() int64 {
				gormDB.Model(&orm.MySqlUser{}).Where("User = ?", username).Count(&count)
				return count
			}).WithContext(ctx).Should(Equal(int64(1)))

			err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
			Expect(err).ToNot(HaveOccurred())
			Expect(databaseUser.Status.Message).To(Equal("Created user"))

			// Check the actual database if the user grant exists again
			Eventually(func() int64 {
				gormDB.Model(&orm.MySqlDb{}).Where("User = ?", username).Count(&count)
				return count
			}).WithContext(ctx).Should(Equal(int64(1)))

			Eventually(func() int {
				err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
				Expect(err).ToNot(HaveOccurred())
				return len(databaseUser.Status.Grants)
			}).WithContext(ctx).Should(Equal(1))

			// Poll: the row is signed in a single upsert and leases are
			// stamped at write, so ownership converges without an unsigned
			// window.
			Eventually(func() (bool, error) {
				return ServerAdminConnection.UserMine(gormDB, testClusterID, databaseUser)
			}).WithContext(ctx).Should(BeTrue())

		}, NodeTimeout(time.Second*30))
	})

	Describe("Rename Scenario", func() {

		It("Should have an existing user to rename", func(ctx SpecContext) {
			// Pre-reqs
			cache := make(map[types.UID]*orm.ConnectionDefinition)
			gormDB, err := ServerAdminConnection.GetDatabaseConnection(ctx, k8sClient, testClusterID, cache)
			Expect(err).ToNot(HaveOccurred())

			// Create database user to be renamed
			createQuery := "CREATE USER '" + Escape("existing_user") + "'"
			tx := gormDB.Exec(createQuery)
			Expect(tx.Error).ToNot(HaveOccurred())
		})

		It("Happy Path", func(ctx SpecContext) {

			databaseNamespacedName := types.NamespacedName{
				Name:      "test-user-name",
				Namespace: ServerAdminConnection.Namespace,
			}

			databaseUser := &DatabaseUser{
				Name:      "test-user-name",
				Namespace: ServerAdminConnection.Namespace,
				Spec: DatabaseUserSpec{
					AdminConnection: AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Username:       "test-user-name",
					Authentication: generatedPassword("test-user-name-password"),
				},
			}
			err := k8sClient.Create(ctx, databaseUser)
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				databaseNamespacedName := types.NamespacedName{
					Namespace: databaseUser.Namespace,
					Name:      databaseUser.Name,
				}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).ToNot(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("Created user"))

			// Continue to do this until we stop getting 409.
			Eventually(func() error {

				err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
				Expect(err).ToNot(HaveOccurred())
				databaseUser.Spec.Username = "test-user-renamed"
				err = k8sClient.Update(ctx, databaseUser)
				return err
			}).WithContext(ctx).Should(Succeed())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).ToNot(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("User renamed"))

			// Fetching again and checking the actual username.
			databaseUser = &DatabaseUser{}
			err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
			Expect(err).ToNot(HaveOccurred())
			Expect(databaseUser.Status.Username).To(Equal("test-user-renamed"))

		}, NodeTimeout(time.Second*60))

		It("Fail Rename To Existing User", func(ctx SpecContext) {
			databaseNamespacedName := types.NamespacedName{
				Name:      "orig-user-name",
				Namespace: ServerAdminConnection.Namespace,
			}

			databaseUser := &DatabaseUser{
				Name:      "orig-user-name",
				Namespace: ServerAdminConnection.Namespace,
				Spec: DatabaseUserSpec{
					AdminConnection: AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Username:       "orig-user-name",
					Authentication: generatedPassword("orig-user-name-password"),
				},
			}
			err := k8sClient.Create(ctx, databaseUser)
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				databaseNamespacedName := types.NamespacedName{
					Namespace: databaseUser.Namespace,
					Name:      databaseUser.Name,
				}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).ToNot(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("Created user"))

			// Continue to do this until we stop getting 409.
			Eventually(func() error {

				err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
				Expect(err).ToNot(HaveOccurred())
				databaseUser.Spec.Username = "existing_user"
				err = k8sClient.Update(ctx, databaseUser)
				return err
			}).WithContext(ctx).Should(Succeed())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).NotTo(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("Ownership failed. Unable to update user."))

			// Fetching again and checking the actual username.
			databaseUser = &DatabaseUser{}
			err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
			Expect(err).ToNot(HaveOccurred())
			Expect(databaseUser.Status.Username).To(Equal("orig-user-name"))

		}, NodeTimeout(time.Second*30))

		It("Allow Rename To Non-Existent User", func(ctx SpecContext) {

			databaseNamespacedName := types.NamespacedName{
				Name:      "switch-good-user",
				Namespace: ServerAdminConnection.Namespace,
			}

			databaseUser := &DatabaseUser{
				Name:      "switch-good-user",
				Namespace: ServerAdminConnection.Namespace,
				Spec: DatabaseUserSpec{
					AdminConnection: AdminConnectionRef{
						Name: ServerAdminConnection.Name,
					},
					Username:       "existing_user",
					Authentication: generatedPassword("switch-good-user-password"),
				},
			}
			err := k8sClient.Create(ctx, databaseUser)
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				databaseNamespacedName := types.NamespacedName{
					Namespace: databaseUser.Namespace,
					Name:      databaseUser.Name,
				}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).ToNot(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("Invalid username specified."))

			// Continue to do this until we stop getting 409.
			Eventually(func() error {

				err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
				Expect(err).ToNot(HaveOccurred())
				databaseUser.Spec.Username = "switch-good-user"
				err = k8sClient.Update(ctx, databaseUser)
				return err
			}).WithContext(ctx).Should(Succeed())

			Eventually(func() string {
				userObject := &DatabaseUser{}
				err := k8sClient.Get(ctx, databaseNamespacedName, userObject)
				Expect(err).NotTo(HaveOccurred())
				return userObject.Status.Message
			}).WithContext(ctx).Should(Equal("Created user"))

			// Fetching again and checking the actual username.
			err = k8sClient.Get(ctx, databaseNamespacedName, databaseUser)
			Expect(err).ToNot(HaveOccurred())
			Expect(databaseUser.Status.Username).To(Equal("switch-good-user"))

		}, NodeTimeout(time.Second*30))
	})
})
