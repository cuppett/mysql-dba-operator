package controller

// A stand-in for a server which goes quiet: it passes what it is given to the
// test server until a statement it has been told about, and then does not
// answer it.

import (
	"bytes"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// What becomes of a statement which gets no answer.
type unanswered int

const (
	// neverRun: the server does not get it.
	neverRun unanswered = iota
	// runAtOnce: the server carries it out, and the reply is lost.
	runAtOnce
	// runLater: the server carries it out when released, long after the
	// operator has given up on it.
	runLater
	// runHeldFirst: not itself held back. What is held is carried out first,
	// and then this statement, as the server would take them in turn.
	runHeldFirst
	// answeredLate: the server gets it after a pause, and answers it.
	answeredLate
	// cutShort: the server carries it out, and only the start of the reply
	// arrives.
	cutShort
)

// latePause is how long an answeredLate statement waits, and replyStart how much
// of a cutShort reply arrives.
const (
	latePause  = 1500 * time.Millisecond
	replyStart = 1000
)

type quietProxy struct {
	listener net.Listener

	mu    sync.Mutex
	open  []net.Conn
	quiet func(statement string) (unanswered, bool)
	held  []func()
}

func startQuietProxy() *quietProxy {
	GinkgoHelper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).ToNot(HaveOccurred())
	proxy := &quietProxy{listener: listener}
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
	DeferCleanup(proxy.close)
	return proxy
}

func (p *quietProxy) port() int32 { return int32(p.listener.Addr().(*net.TCPAddr).Port) }

// goQuiet gives no answer from now on to the statements the function picks out,
// doing with each what it says.
func (p *quietProxy) goQuiet(pick func(statement string) (unanswered, bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.quiet = pick
}

// recover answers everything again, and lets the statements held back be run.
func (p *quietProxy) recover() {
	p.mu.Lock()
	held := p.held
	p.quiet, p.held = nil, nil
	p.mu.Unlock()
	for _, run := range held {
		run()
	}
}

// close drops every connection, which releases anything still waiting.
func (p *quietProxy) close() {
	_ = p.listener.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, conn := range p.open {
		_ = conn.Close()
	}
	p.open = nil
}

func (p *quietProxy) keep(conn net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open = append(p.open, conn)
}

func (p *quietProxy) serve(operator net.Conn, address string) {
	p.keep(operator)
	server, err := net.Dial("tcp", address)
	if err != nil {
		_ = operator.Close()
		return
	}
	// The connection to the server stays until the spec ends, so that what it
	// was sent is carried out.
	p.keep(server)

	// The greeting. Without TLS the statements can be read.
	sequence, greeting, err := readPacket(server)
	if err != nil {
		return
	}
	flags := 1 + bytes.IndexByte(greeting[1:], 0) + 1 + 4 + 8 + 1
	greeting[flags+1] &^= 0x08
	if writePacket(operator, sequence, greeting) != nil {
		return
	}

	var muted atomic.Bool
	// let is how much of a muted reply still gets through.
	var let atomic.Int64
	// replied is closed once the server has sent something since muting.
	replied := make(chan struct{}, 1)
	go func() {
		buffer := make([]byte, 1<<16)
		for {
			read, err := server.Read(buffer)
			if read > 0 {
				if muted.Load() {
					if part := min(int64(read), let.Load()); part > 0 {
						let.Add(-part)
						_, _ = operator.Write(buffer[:part])
					}
					select {
					case replied <- struct{}{}:
					default:
					}
				} else if _, err := operator.Write(buffer[:read]); err != nil {
					_, _ = io.Copy(io.Discard, server)
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	const comQuery, comPrepare, comExecute = 0x03, 0x16, 0x17
	for {
		sequence, payload, err := readPacket(operator)
		if err != nil {
			return
		}
		if sequence == 0 && len(payload) > 0 &&
			(payload[0] == comQuery || payload[0] == comPrepare || payload[0] == comExecute) {

			text := string(payload[1:])
			// Executing a prepared statement does not repeat its text.
			if payload[0] == comExecute {
				text = "EXECUTE PREPARED"
			}
			p.mu.Lock()
			var fate unanswered
			picked := false
			if p.quiet != nil {
				fate, picked = p.quiet(text)
			}
			if picked && fate == runLater {
				p.held = append(p.held, func() {
					muted.Store(true)
					_ = writePacket(server, 0, payload)
					<-replied
				})
			}
			var first []func()
			if picked && fate == runHeldFirst {
				first, p.held, p.quiet = p.held, nil, nil
				picked = false
			}
			p.mu.Unlock()
			for _, run := range first {
				run()
			}
			if picked && fate == answeredLate {
				time.Sleep(latePause)
				picked = false
			}
			if picked {
				if fate == cutShort {
					let.Store(replyStart)
					muted.Store(true)
					_ = writePacket(server, sequence, payload)
				}
				if fate == runAtOnce {
					muted.Store(true)
					_ = writePacket(server, sequence, payload)
				}
				// Nothing more from this connection is passed on.
				_, _ = io.Copy(io.Discard, operator)
				return
			}
		}
		if writePacket(server, sequence, payload) != nil {
			return
		}
	}
}
