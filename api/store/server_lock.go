package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/datapointchris/ypl/api/store/generated"
)

// The keys of the advisory locks the store takes: "ypl" in ASCII in the high
// bytes, then which lock. goose's migration lock uses a key of its own.
const (
	serverLockKey int64 = 0x79706c_00000001
	writeLockKey  int64 = 0x79706c_00000002
)

// lockCheck is how often a server checks that the connection holding its lock
// still answers.
const lockCheck = 10 * time.Second

// ServerLock is the store held by one server, for as long as the connection
// that took it lives.
type ServerLock struct {
	conn *pgx.Conn
	lost chan error
	stop context.CancelFunc
	done chan struct{}
}

// TakeServerLock waits until no other server holds the store login reaches,
// then holds it on a connection of its own until Release, or until this
// process exits, however it exits. holder is the connection's application
// name, which a waiting server reads to name who it waits on. waiting hears
// that name once, when the first try finds the lock held. The error wraps
// ctx's once ctx ends first.
//
// Only the server takes this lock, so two servers never sync one store and
// push the same planned writes to YouTube twice. The commands under `api/cmd/`
// run beside a server and take no lock.
func TakeServerLock(ctx context.Context, login Login, holder string, waiting func(heldBy string)) (*ServerLock, error) {
	config, err := login.connConfig(holder)
	if err != nil {
		return nil, err
	}
	var conn *pgx.Conn
	err = waitForServer(ctx, login, func(ctx context.Context) error {
		var err error
		conn, err = pgx.ConnectConfig(ctx, config)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := takeOrWait(ctx, generated.New(conn), waiting); err != nil {
		_ = conn.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	watch, stop := context.WithCancel(context.WithoutCancel(ctx))
	held := &ServerLock{conn: conn, lost: make(chan error, 1), stop: stop, done: make(chan struct{})}
	go held.watch(watch)
	return held, nil
}

// takeOrWait takes the server lock at once when it is free, and otherwise
// tells waiting who holds it and waits for it.
func takeOrWait(ctx context.Context, q *generated.Queries, waiting func(heldBy string)) error {
	taken, err := q.TryServerLock(ctx, serverLockKey)
	if err != nil {
		return fmt.Errorf("take the server lock: %w", err)
	}
	if taken {
		return nil
	}
	heldBy, err := q.ServerLockHolder(ctx, serverLockKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read who holds the server lock: %w", err)
	}
	waiting(heldBy.String)
	if err := q.TakeServerLock(ctx, serverLockKey); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("the server lock is held by %s: %w", heldBy.String, ctx.Err())
		}
		return fmt.Errorf("wait for the server lock held by %s: %w", heldBy.String, err)
	}
	return nil
}

// watch checks the lock's connection every lockCheck, and reports on Lost the
// first time it does not answer.
func (l *ServerLock) watch(ctx context.Context) {
	defer close(l.done)
	ticker := time.NewTicker(lockCheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := l.conn.Ping(ctx); err != nil && ctx.Err() == nil {
			l.lost <- fmt.Errorf("the connection holding the server lock ended, so another server may take the store: %w", err)
			return
		}
	}
}

// Lost hears once, when the connection holding the lock stops answering. The
// server lock ended with it, so the server has to stop.
func (l *ServerLock) Lost() <-chan error {
	return l.lost
}

// Release lets the lock go by closing its connection.
func (l *ServerLock) Release() {
	l.stop()
	<-l.done
	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()
	_ = l.conn.Close(ctx)
}
