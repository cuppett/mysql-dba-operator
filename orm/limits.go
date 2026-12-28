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

// A time limit on everything asked of a server.
//
// It is set on the driver's connection, which every statement goes through,
// whatever sends it: gorm and its migrator, prepared statements, transactions
// and the reading of rows.

package orm

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ErrUnanswered means the server did not answer in time. The statement may
// have been carried out, or may still be running.
var ErrUnanswered = errors.New("the server did not answer in time")

// ConnectionLimits are how long one caller waits for a server, and how long a
// server which did not answer is remembered. A zero field means the default.
type ConnectionLimits struct {
	FailureHold   time.Duration
	Connect       time.Duration
	Statement     time.Duration
	LongStatement time.Duration
}

// Limits are how long one pool waits for its server. Once a statement has run
// out of time nothing more is sent on the pool.
type Limits struct {
	statement     time.Duration
	longStatement time.Duration

	mu sync.Mutex
	// setUpBy, when set, is when all of the setting up has to be done.
	setUpBy time.Time
	// unanswered is what ran out of time first, at since.
	unanswered error
	since      time.Time
}

// NewLimits gives each statement the time of the first argument, and those which
// can rightly take long that of the second.
func NewLimits(statement time.Duration, longStatement time.Duration) *Limits {
	return &Limits{statement: statement, longStatement: longStatement}
}

// SettingUp gives everything from now until SetUp one limit together.
func (l *Limits) SettingUp(within time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setUpBy = time.Now().Add(within)
}

// SetUp ends what SettingUp began.
func (l *Limits) SetUp() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setUpBy = time.Time{}
}

// Unanswered returns why nothing more is sent, and since when, or a nil error
// while the server has answered everything in time.
func (l *Limits) Unanswered() (time.Time, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.since, l.unanswered
}

// longRunning reports whether a statement can rightly take long: these wait for
// open transactions on a database's tables to finish, and dropping one removes
// all its files.
func longRunning(statement string) bool {
	statement = strings.ToUpper(strings.TrimSpace(statement))
	return strings.HasPrefix(statement, "DROP DATABASE") || strings.HasPrefix(statement, "ALTER DATABASE")
}

// limited is one statement under its limit.
type limited struct {
	limits *Limits
	// parent is the context the statement was asked for under, and ctx the one
	// it runs under, which ends at the limit too.
	parent context.Context
	ctx    context.Context
	cancel context.CancelFunc
	within time.Duration
}

// limit returns the statement's limit, or the error which stops it being sent.
func (l *Limits) limit(parent context.Context, statement string) (limited, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unanswered != nil {
		return limited{}, l.unanswered
	}
	within := l.statement
	if longRunning(statement) {
		within = l.longStatement
	}
	if !l.setUpBy.IsZero() {
		within = min(within, time.Until(l.setUpBy))
	}
	ctx, cancel := context.WithTimeout(parent, within)
	return limited{limits: l, parent: parent, ctx: ctx, cancel: cancel, within: within}, nil
}

// ranOut reports whether the statement's own limit ended it. A parent that has
// ended, as when the operator is stopping, says nothing about the server.
func (s limited) ranOut() bool {
	return s.ctx != nil && errors.Is(s.ctx.Err(), context.DeadlineExceeded) && s.parent.Err() == nil
}

// outcome returns the error of the statement, noting a server that did not
// answer it in time.
func (s limited) outcome(err error) error {
	if err == nil || !s.ranOut() {
		return err
	}
	return s.note(err)
}

func (s limited) note(err error) error {
	l := s.limits
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unanswered == nil {
		l.unanswered = fmt.Errorf("%w (%s): %w", ErrUnanswered, s.within.Round(time.Millisecond), err)
		l.since = time.Now()
	}
	return l.unanswered
}

// serverConn is what the driver's connection does, all of which the pool is to
// go on using.
type serverConn interface {
	driver.Conn
	driver.ConnPrepareContext
	driver.ConnBeginTx
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.NamedValueChecker
	driver.SessionResetter
	driver.Validator
}

// serverStmt is what the driver's prepared statement does.
type serverStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
	driver.NamedValueChecker
	driver.ColumnConverter //nolint:staticcheck // the driver's statements have it
}

// limitedConn puts a limit on each thing asked over the connection.
type limitedConn struct {
	serverConn
	limits *Limits
	// query is the last statement to return rows, whose limit covers reading
	// them. A connection is used by one goroutine at a time.
	query limited
}

// finished releases the last query, whose rows have been read.
func (c *limitedConn) finished() {
	if c.query.cancel != nil {
		c.query.cancel()
		c.query = limited{}
	}
}

func (c *limitedConn) start(parent context.Context, statement string) (limited, error) {
	c.finished()
	return c.limits.limit(parent, statement)
}

func (c *limitedConn) ExecContext(ctx context.Context, statement string,
	args []driver.NamedValue) (driver.Result, error) {

	s, err := c.start(ctx, statement)
	if err != nil {
		return nil, err
	}
	defer s.cancel()
	result, err := c.serverConn.ExecContext(s.ctx, statement, args)
	return result, s.outcome(err)
}

func (c *limitedConn) QueryContext(ctx context.Context, statement string,
	args []driver.NamedValue) (driver.Rows, error) {

	s, err := c.start(ctx, statement)
	if err != nil {
		return nil, err
	}
	rows, err := c.serverConn.QueryContext(s.ctx, statement, args)
	if err != nil {
		err = s.outcome(err)
		s.cancel()
		return nil, err
	}
	c.query = s
	return rows, nil
}

func (c *limitedConn) PrepareContext(ctx context.Context, statement string) (driver.Stmt, error) {
	s, err := c.start(ctx, statement)
	if err != nil {
		return nil, err
	}
	defer s.cancel()
	prepared, err := c.serverConn.PrepareContext(s.ctx, statement)
	if err != nil {
		return nil, s.outcome(err)
	}
	own, ok := prepared.(serverStmt)
	if !ok {
		_ = prepared.Close()
		return nil, errors.New("the driver's prepared statement cannot be limited")
	}
	return &limitedStmt{serverStmt: own, conn: c, text: statement}, nil
}

func (c *limitedConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	s, err := c.start(ctx, "START TRANSACTION")
	if err != nil {
		return nil, err
	}
	defer s.cancel()
	tx, err := c.serverConn.BeginTx(s.ctx, options)
	if err != nil {
		return nil, s.outcome(err)
	}
	return &limitedTx{Tx: tx, conn: c, ctx: context.WithoutCancel(ctx)}, nil
}

func (c *limitedConn) Ping(ctx context.Context) error {
	s, err := c.start(ctx, "")
	if err != nil {
		return err
	}
	defer s.cancel()
	return s.outcome(c.serverConn.Ping(s.ctx))
}

// IsValid is asked as the connection goes back to the pool, when any rows have
// been read.
func (c *limitedConn) IsValid() bool {
	if c.serverConn.IsValid() {
		c.finished()
		return true
	}
	c.noteRows()
	return false
}

func (c *limitedConn) Close() error {
	c.noteRows()
	c.finished()
	return c.serverConn.Close()
}

// noteRows covers a server which stopped while its rows were being read, which
// ends the connection.
func (c *limitedConn) noteRows() {
	if c.query.ranOut() && !c.serverConn.IsValid() {
		_ = c.query.note(c.query.ctx.Err())
	}
}

// limitedTx ends transactions by statement, as the driver's own Commit and
// Rollback take no context.
type limitedTx struct {
	driver.Tx
	conn *limitedConn
	ctx  context.Context
}

func (t *limitedTx) Commit() error {
	_, err := t.conn.ExecContext(t.ctx, "COMMIT", nil)
	return err
}

func (t *limitedTx) Rollback() error {
	_, err := t.conn.ExecContext(t.ctx, "ROLLBACK", nil)
	return err
}

type limitedStmt struct {
	serverStmt
	conn *limitedConn
	text string
}

func (p *limitedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s, err := p.conn.start(ctx, p.text)
	if err != nil {
		return nil, err
	}
	defer s.cancel()
	result, err := p.serverStmt.ExecContext(s.ctx, args)
	return result, s.outcome(err)
}

func (p *limitedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s, err := p.conn.start(ctx, p.text)
	if err != nil {
		return nil, err
	}
	rows, err := p.serverStmt.QueryContext(s.ctx, args)
	if err != nil {
		err = s.outcome(err)
		s.cancel()
		return nil, err
	}
	p.conn.query = s
	return rows, nil
}
