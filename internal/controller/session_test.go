package controller

// The operator's sessions read quoted values the way it writes them, whatever
// the server's own settings are.

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/go-sql-driver/mysql"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mysqlv2alpha1 "github.com/cuppett/mysql-dba-operator/api/v2alpha1"
	"github.com/cuppett/mysql-dba-operator/orm"
)

const noBackslashEscapes = "NO_BACKSLASH_ESCAPES"

// canLogIn connects to the test server with exactly this password.
func canLogIn(username string, password string) error {
	GinkgoHelper()
	config := mysql.NewConfig()
	config.User, config.Passwd = username, password
	config.Net = "tcp"
	config.Addr = net.JoinHostPort(ServerAdminConnection.Spec.Host,
		strconv.Itoa(int(ServerAdminConnection.Spec.Port)))
	config.TLSConfig = "preferred"
	connector, err := mysql.NewConnector(config)
	Expect(err).ToNot(HaveOccurred())
	db := sql.OpenDB(connector)
	defer func() { _ = db.Close() }()
	return db.PingContext(ctx)
}

func accountsOnServer(server *gorm.DB) []string {
	GinkgoHelper()
	var accounts []string
	Expect(server.Raw("SELECT CONCAT(User, '@', Host) FROM mysql.user").Scan(&accounts).Error).To(Succeed())
	return accounts
}

func globalMode(server *gorm.DB) string {
	GinkgoHelper()
	var mode string
	Expect(server.Raw("SELECT @@GLOBAL.sql_mode").Scan(&mode).Error).To(Succeed())
	return mode
}

// modes splits a sql_mode into its parts.
func modes(mode string) []string {
	return strings.FieldsFunc(mode, func(r rune) bool { return r == ',' })
}

// setServerWithoutBackslashEscapes turns backslash escapes off for every new
// session on the server, until the spec ends. The specs that use it are Serial.
func setServerWithoutBackslashEscapes(server *gorm.DB) {
	GinkgoHelper()
	before := globalMode(server)
	set := func(mode string) {
		GinkgoHelper()
		execSQL(server, "SET GLOBAL sql_mode = '"+mode+"'")
	}
	DeferCleanup(set, before)
	set(strings.Join(append(modes(before), noBackslashEscapes), ","))

	// A session that asks for nothing now has them off.
	plain, err := sql.Open("mysql", "root@tcp("+net.JoinHostPort(ServerAdminConnection.Spec.Host,
		strconv.Itoa(int(ServerAdminConnection.Spec.Port)))+")/?tls=preferred")
	Expect(err).ToNot(HaveOccurred())
	defer func() { _ = plain.Close() }()
	var session string
	Expect(plain.QueryRow("SELECT @@SESSION.sql_mode").Scan(&session)).To(Succeed())
	Expect(session).To(ContainSubstring(noBackslashEscapes))
}

// passwordsKeptExactly creates a user with the password and then changes it,
// expecting each to work exactly as given.
func passwordsKeptExactly(password string, withoutEscapes bool) {
	GinkgoHelper()
	const name = "exact"
	server := serverDB()
	if withoutEscapes {
		setServerWithoutBackslashEscapes(server)
	}
	user, secret := isolatedUserWithPassword(name, password)
	cluster := newIsolatedCluster(user, secret)
	DeferCleanup(forgetOnServer, server, []string{}, []string{name})
	before := accountsOnServer(server)
	expected := append([]string{name + "@%"}, before...)

	Expect(cluster.reconcile(user)).To(Succeed())
	Expect(canLogIn(name, password)).To(Succeed())
	Expect(accountsOnServer(server)).To(ConsistOf(expected))

	changed := "Next-" + password
	Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
	secret.Data["password"] = []byte(changed)
	Expect(cluster.client.Update(ctx, secret)).To(Succeed())

	Expect(cluster.reconcile(user)).To(Succeed())
	Expect(canLogIn(name, changed)).To(Succeed())
	Expect(canLogIn(name, password)).ToNot(Succeed())
	Expect(accountsOnServer(server)).To(ConsistOf(expected))
}

var awkwardPasswords = []TableEntry{
	Entry("a single quote", "Pass'word-1"),
	Entry("a double quote", `Pass"word-1`),
	Entry("a backslash", `Pass\word-1`),
	Entry("a trailing backslash", `Password-1\`),
	Entry("a newline", "Pass\nword-1"),
	Entry("all of these together", "P'a\"s\\s\nw\r\no'\\r\"d\\"),
	Entry("characters of several bytes beside a quote and a backslash", `Pässwörd-中'1\`),
	Entry("a byte that is not UTF-8, then a quote", "Pass\xe4'word-1"),
}

var _ = Describe("Passwords on a server with "+noBackslashEscapes, Serial, func() {
	DescribeTable("work exactly as given",
		func(password string) { passwordsKeptExactly(password, true) },
		awkwardPasswords)
})

var _ = Describe("Passwords on a server with its usual modes", func() {
	DescribeTable("work exactly as given",
		func(password string) { passwordsKeptExactly(password, false) },
		awkwardPasswords)
})

var _ = Describe("The operator's sessions", Serial, func() {

	It("all have backslash escapes and utf8mb4, and keep the other modes", func() {
		server := serverDB()
		setServerWithoutBackslashEscapes(server)
		cluster := newIsolatedCluster()
		pool, err := cluster.db.DB()
		Expect(err).ToNot(HaveOccurred())

		kept := []string{}
		for _, mode := range modes(globalMode(server)) {
			if mode != noBackslashEscapes {
				kept = append(kept, mode)
			}
		}

		// Held open together, so that the later ones are new connections.
		for range 5 {
			conn, err := pool.Conn(ctx)
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(conn.Close)
			var mode, charset string
			Expect(conn.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client").
				Scan(&mode, &charset)).To(Succeed())
			Expect(modes(mode)).To(ConsistOf(kept))
			Expect(charset).To(Equal("utf8mb4"))
		}
		Expect(pool.Stats().OpenConnections).To(BeNumerically(">=", 5))
	})

	DescribeTable("are not used when something does not pass their settings on",
		func(rewrite func(string) string, reason string) {
			user, secret := isolatedUserWithPassword("refused", testPassword)
			cluster := newIsolatedCluster(user, secret)
			server := serverDB()
			DeferCleanup(forgetOnServer, server, []string{}, []string{"refused"})

			proxy := startProxy(rewrite)
			changeAdminConnection(cluster, func(spec *mysqlv2alpha1.AdminConnectionSpec) {
				spec.Host, spec.Port = "127.0.0.1", proxy.port()
			})
			connections := &AdminConnectionReconciler{
				Client: cluster.client, Connections: cluster.users.Connections,
			}

			_, err := connections.Reconcile(ctx, requestFor(cluster.adminConnection))
			var refused *orm.SessionError
			Expect(errors.As(err, &refused)).To(BeTrue(), "%v", err)

			adminConnection := &mysqlv2alpha1.AdminConnection{}
			Expect(cluster.client.Get(ctx, client.ObjectKeyFromObject(cluster.adminConnection),
				adminConnection)).To(Succeed())
			Expect(adminConnection.Status.Message).To(And(
				ContainSubstring(reason), ContainSubstring("refused")))

			Expect(cluster.reconcile(user)).To(MatchError(ContainSubstring(reason)))
			Expect(userOnServer(server, "refused")).To(BeFalse())

			// Only the driver's own setting up and the check reached the server.
			Expect(proxy.statements()).ToNot(BeEmpty())
			Expect(proxy.statements()).To(HaveEach(Or(HavePrefix("SELECT @@"), HavePrefix("SET "))))
		},
		Entry("the sql_mode", func(statement string) string {
			if strings.HasPrefix(statement, "SET sql_mode") {
				return "SET sql_mode = '" + noBackslashEscapes + "'"
			}
			return statement
		}, noBackslashEscapes),
		Entry("the character set", func(statement string) string {
			if strings.HasPrefix(statement, "SET NAMES") {
				return "SET NAMES latin1"
			}
			return statement
		}, "character_set_client"),
	)
})

// rewritingProxy stands between the operator and the test server and changes
// the statements that pass through it.
type rewritingProxy struct {
	listener net.Listener
	rewrite  func(string) string

	mu   sync.Mutex
	seen []string
}

func startProxy(rewrite func(string) string) *rewritingProxy {
	GinkgoHelper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(listener.Close)
	proxy := &rewritingProxy{listener: listener, rewrite: rewrite}
	server := net.JoinHostPort(ServerAdminConnection.Spec.Host,
		strconv.Itoa(int(ServerAdminConnection.Spec.Port)))
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go proxy.serve(conn, server)
		}
	}()
	return proxy
}

func (p *rewritingProxy) port() int32 {
	return int32(p.listener.Addr().(*net.TCPAddr).Port)
}

func (p *rewritingProxy) statements() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

// readPacket reads one packet of the client/server protocol.
func readPacket(from io.Reader) (byte, []byte, error) {
	header := make([]byte, 4)
	if _, err := io.ReadFull(from, header); err != nil {
		return 0, nil, err
	}
	payload := make([]byte, binary.LittleEndian.Uint32([]byte{header[0], header[1], header[2], 0}))
	_, err := io.ReadFull(from, payload)
	return header[3], payload, err
}

func writePacket(to io.Writer, sequence byte, payload []byte) error {
	header := binary.LittleEndian.AppendUint32(nil, uint32(len(payload)))
	header[3] = sequence
	_, err := to.Write(append(header, payload...))
	return err
}

func (p *rewritingProxy) serve(operator net.Conn, address string) {
	defer func() { _ = operator.Close() }()
	server, err := net.Dial("tcp", address)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()

	// The greeting. Without TLS the statements can be read.
	sequence, greeting, err := readPacket(server)
	if err != nil {
		return
	}
	// Protocol version, server version, connection id, salt and a filler come
	// before the capability flags, whose 0x0800 offers TLS.
	flags := 1 + bytes.IndexByte(greeting[1:], 0) + 1 + 4 + 8 + 1
	greeting[flags+1] &^= 0x08
	if writePacket(operator, sequence, greeting) != nil {
		return
	}
	go func() { _, _ = io.Copy(operator, server) }()

	const comQuery = 0x03
	for {
		sequence, payload, err := readPacket(operator)
		if err != nil {
			return
		}
		if sequence == 0 && len(payload) > 0 && payload[0] == comQuery {
			statement := string(payload[1:])
			p.mu.Lock()
			p.seen = append(p.seen, statement)
			p.mu.Unlock()
			payload = append([]byte{comQuery}, p.rewrite(statement)...)
		}
		if writePacket(server, sequence, payload) != nil {
			return
		}
	}
}
