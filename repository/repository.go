package repository

import (
	"database/sql"
	"encoding/json"

	"github.com/jmoiron/sqlx"
	"github.com/tengen-io/server/pubsub"
)

// conn is the subset of the sqlx surface that both *sqlx.DB and *sqlx.Tx
// implement. Routing every statement through r.conn() guarantees that work
// executed inside WithTx runs against the open transaction rather than the
// connection pool, which is what makes CreateGame/Delete/Publish atomic.
type conn interface {
	Query(query string, args ...interface{}) (*sql.Rows, error)
	Exec(query string, args ...interface{}) (sql.Result, error)
	Prepare(query string) (*sql.Stmt, error)
	QueryRowx(query string, args ...interface{}) *sqlx.Row
	Queryx(query string, args ...interface{}) (*sqlx.Rows, error)
	Rebind(query string) string
}

type Repository struct {
	db     *sqlx.DB
	tx     *sqlx.Tx
	pubsub *pubsub.DbPubSub
}

func NewRepository(db *sqlx.DB, pubsub *pubsub.DbPubSub) *Repository {
	return &Repository{
		db:     db,
		pubsub: pubsub,
	}
}

// conn returns the active transaction handle when one is open, otherwise the
// pooled database handle. All read/write statements in this package must go
// through conn() so they participate in the surrounding transaction.
func (r *Repository) conn() conn {
	if r.tx != nil {
		return r.tx
	}
	return r.db
}

// WithTx runs f inside a single database transaction. The repository passed to
// f routes every statement through the transaction. If f returns an error the
// transaction is rolled back, leaving no half-applied state; only when f
// succeeds is the transaction (and any pg_notify events it enqueued) committed.
func (r *Repository) WithTx(f func(r *Repository) error) error {
	tx, err := r.db.Beginx()
	if err != nil {
		return err
	}

	rTx := &Repository{
		db:     r.db,
		tx:     tx,
		pubsub: r.pubsub,
	}

	if err := f(rTx); err != nil {
		// Rollback discards every statement f issued. Ignore the returned
		// error (e.g. already-aborted txn); the caller cares about f's error.
		if rbErr := tx.Rollback(); rbErr != nil {
			return err
		}
		return err
	}

	return tx.Commit()
}

// Publish enqueues a Postgres NOTIFY. When called within WithTx the NOTIFY is
// part of the same transaction, so it is only delivered if the transaction
// commits: a failed match never produces a notification, and a committed match
// always does. Outside a transaction it opens a short-lived one.
func (r *Repository) Publish(topic pubsub.TopicCategory, payload pubsub.Event) error {
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	if r.tx != nil {
		_, err = r.tx.Exec("SELECT pg_notify($1, $2)", string(topic), string(payloadBytes))
		return err
	}

	return r.WithTx(func(rr *Repository) error {
		_, err := rr.tx.Exec("SELECT pg_notify($1, $2)", string(topic), string(payloadBytes))
		return err
	})
}

// Subscribe returns a channel of events for the topic together with an
// unsubscribe function. Callers MUST invoke unsubscribe when they are done
// (typically via defer) so the broker removes the listener and its fan-out
// goroutine does not leak. The returned channel is closed by unsubscribe or by
// pubsub shutdown, so a ranging loop terminates cleanly.
func (r *Repository) Subscribe(topic pubsub.Topic) (<-chan pubsub.Event, func()) {
	return r.pubsub.Subscribe(topic)
}

// Close releases background resources owned by the repository, namely the
// pubsub Postgres listener and its fan-out goroutines.
func (r *Repository) Close() {
	if r.pubsub != nil {
		r.pubsub.Stop()
	}
}
