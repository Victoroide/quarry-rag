package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type removalKey struct{}

type removalConnection struct {
	client *Client
	conn   *pgxpool.Conn
}

const fixtureDocumentLockKey = "hashtextextended($1::uuid::text, 487011)"

func lockFixtureDocument(ctx context.Context, tx pgx.Tx, id string) error {
	// Use the same UUID lock as the reservation trigger.
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock("+fixtureDocumentLockKey+")", id)
	return err
}

// ErrVectorDocumentGone reports vectors that were not written, because their document was removed since they were
// computed. Another document can have its ID now.
var ErrVectorDocumentGone = errors.New("the document of the vectors is gone")

// lockDocumentVectors waits for the vector writes of a document that is about to be removed, and keeps further ones
// waiting until tx ends. The removal then sees all vectors that go with the document. The caller holds no lock on the
// document row yet.
func lockDocumentVectors(ctx context.Context, tx pgx.Tx, id domain.DocumentID) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock("+documentVectorLockKey+")", string(id)); err != nil {
		return fmt.Errorf("lock the vectors of the document: %w", err)
	}
	return nil
}

// holdVectorDocuments keeps the documents of chunks from being removed until tx ends, and then checks that each one is
// still the document that its vectors were computed for. Every writer takes the keys in the order of the IDs, so two
// writers with a removal between them cannot wait for each other. tx reads committed data, because the check needs a
// snapshot that is newer than the wait.
func holdVectorDocuments(ctx context.Context, tx pgx.Tx, chunks []domain.Chunk) error {
	type lifetime struct{ id, incarnation string }
	seen := make(map[lifetime]bool, 1)
	for i := range chunks {
		id, err := uuid.Parse(string(chunks[i].DocumentID))
		if err != nil {
			return fmt.Errorf("document ID of chunk %s: %w", chunks[i].ID, err)
		}
		seen[lifetime{id.String(), chunks[i].VectorIncarnation}] = true
	}
	lifetimes := make([]lifetime, 0, len(seen))
	for l := range seen {
		lifetimes = append(lifetimes, l)
	}
	slices.SortFunc(lifetimes, func(a, b lifetime) int {
		return strings.Compare(a.id+a.incarnation, b.id+b.incarnation)
	})
	ids, incarnations := make([]string, len(lifetimes)), make([]string, len(lifetimes))
	batch := &pgx.Batch{}
	for i, l := range lifetimes {
		ids[i], incarnations[i] = l.id, l.incarnation
		batch.Queue("SELECT pg_advisory_xact_lock_shared("+documentVectorLockKey+")", l.id)
	}
	var gone int
	batch.Queue(`SELECT count(*) FROM unnest($1::uuid[],$2::text[]) AS w(id,incarnation) WHERE NOT EXISTS (
		SELECT 1 FROM documents d WHERE d.id=w.id AND (w.incarnation='' OR COALESCE(d.incarnation,d.id)::text=w.incarnation))`,
		ids, incarnations).QueryRow(func(row pgx.Row) error { return row.Scan(&gone) })
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("hold the documents of the vectors: %w", err)
	}
	if gone > 0 {
		return domain.RejectedVectorMutation(ErrVectorDocumentGone)
	}
	return nil
}

// WithOrdinaryRemoval guards fixture-shaped document IDs through ordinary cleanup.
func (c *Client) WithOrdinaryRemoval(ctx context.Context, id domain.DocumentID, remove func(context.Context) error) error {
	parsed, err := uuid.Parse(string(id))
	if err != nil || parsed.Version() != 5 {
		return remove(ctx)
	}
	conn, err := c.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	// Hold the fence over the existing autocommitted removals, including the
	// last vector sweep, without changing their partial failure behavior.
	if _, err = conn.Exec(ctx, "SELECT pg_advisory_lock("+fixtureDocumentLockKey+")", parsed.String()); err != nil {
		discardRemovalConnection(ctx, conn)
		return err
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var released bool
		if unlockErr := conn.QueryRow(unlockCtx, "SELECT pg_advisory_unlock("+fixtureDocumentLockKey+")", parsed.String()).Scan(&released); unlockErr != nil || !released {
			discardRemovalConnection(ctx, conn)
		}
	}()
	var reserved bool
	if readErr := conn.QueryRow(ctx, `SELECT evaluation_fixture_reserved($1)`, parsed.String()).Scan(&reserved); readErr != nil {
		return readErr
	}
	if reserved {
		return domain.ErrFixtureDeletionRequired
	}
	return remove(context.WithValue(ctx, removalKey{}, removalConnection{client: c, conn: conn}))
}

func discardRemovalConnection(ctx context.Context, conn *pgxpool.Conn) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	endDedicatedSession(closeCtx, conn.Hijack())
}

func (c *Client) removalSession(ctx context.Context) *pgxpool.Conn {
	if removal, ok := ctx.Value(removalKey{}).(removalConnection); ok && removal.client == c {
		return removal.conn
	}
	return nil
}

// beginRemoval reads committed data, so a removal sees the vectors that were written while it waited.
func (c *Client) beginRemoval(ctx context.Context) (pgx.Tx, error) {
	options := pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	if conn := c.removalSession(ctx); conn != nil {
		return beginSession(ctx, conn, options)
	}
	return c.Pool.BeginTx(ctx, options)
}

func (c *Client) execRemoval(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	if conn := c.removalSession(ctx); conn != nil {
		return execWriterSQL(ctx, conn, query, args...)
	}
	return execWriterSQL(ctx, c.Pool, query, args...)
}

// removeDocument runs the statement that deletes one document row, after the vector writes of the document.
func (c *Client) removeDocument(ctx context.Context, id domain.DocumentID, query string, args ...any) (pgconn.CommandTag, error) {
	tx, err := c.beginRemoval(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if lockErr := lockDocumentVectors(ctx, tx, id); lockErr != nil {
		return pgconn.CommandTag{}, lockErr
	}
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return tag, err
	}
	return tag, commitWriterSQL(ctx, tx)
}
