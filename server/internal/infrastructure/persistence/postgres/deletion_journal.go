package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

var errDeletionJournal = errors.New("independent deletion journal unavailable or inconsistent")
var deletionJournalID = regexp.MustCompile("^[0-9a-f]{32}$")

// Both the batch and restoration use a pinned, direct PostgreSQL session.
// The journal must be protected independently against rollback. A digest
// chain alone does not prove freshness against replacement of the whole DB.
type deletionJournal struct {
	conn     *sql.Conn
	ledgerID string
	owners   []string
	digest   string
}

func openDeletionJournal(ctx context.Context, db *sql.DB, ledgerID string) (*deletionJournal, error) {
	if db == nil || !deletionJournalID.MatchString(ledgerID) {
		return nil, errDeletionJournal
	}
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, errDeletionJournal
	}
	j := &deletionJournal{conn: c, ledgerID: ledgerID}
	var ok bool
	if c.QueryRowContext(ctx, `SELECT pg_catalog.pg_try_advisory_lock(1634890337, 140)`).Scan(&ok) != nil || !ok {
		j.close()
		return nil, errDeletionJournal
	}
	j.owners, j.digest, err = j.read(ctx)
	if err != nil {
		j.close()
		return nil, err
	}
	return j, nil
}

func (j *deletionJournal) close() {
	if j == nil || j.conn == nil {
		return
	}
	// Never return a session with a potentially outstanding lock to the pool.
	_ = j.conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = j.conn.Close()
	j.conn = nil
}

func journalHash(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func journalNext(prev string, n int, owner string) string {
	return journalHash(fmt.Sprintf("%s:%d:%s", prev, n, owner))
}

func (j *deletionJournal) read(ctx context.Context) ([]string, string, error) {
	if j == nil || j.conn == nil {
		return nil, "", errDeletionJournal
	}
	tx, err := j.conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, "", errDeletionJournal
	}
	defer tx.Rollback()
	var position int64
	var head string
	err = tx.QueryRowContext(ctx, `SELECT h.position,h.digest FROM public.deletion_journal_head h
 WHERE h.singleton AND h.ledger_id=$1 AND pg_catalog.to_regclass('public.users') IS NULL
 AND NOT pg_catalog.pg_is_in_recovery()
 AND EXISTS (SELECT 1 FROM pg_catalog.pg_locks WHERE locktype='advisory' AND pid=pg_catalog.pg_backend_pid()
 AND classid=1634890337 AND objid=140 AND objsubid=2 AND mode='ExclusiveLock' AND granted)`, j.ledgerID).Scan(&position, &head)
	if err != nil {
		return nil, "", errDeletionJournal
	}
	rows, err := tx.QueryContext(ctx, `SELECT position,owner_id,digest FROM public.deletion_journal_entries ORDER BY position`)
	if err != nil {
		return nil, "", errDeletionJournal
	}
	defer rows.Close()
	owners := []string{}
	seen := map[string]bool{}
	digest := journalHash("arran-deletions-v1:" + j.ledgerID)
	for rows.Next() {
		var n int
		var owner, stored string
		if rows.Scan(&n, &owner, &stored) != nil || n != len(owners)+1 || !deletionJournalID.MatchString(owner) || seen[owner] {
			return nil, "", errDeletionJournal
		}
		digest = journalNext(digest, n, owner)
		if stored != digest {
			return nil, "", errDeletionJournal
		}
		seen[owner] = true
		owners = append(owners, owner)
	}
	if rows.Err() != nil || position != int64(len(owners)) || digest != head || tx.Commit() != nil {
		return nil, "", errDeletionJournal
	}
	return owners, digest, nil
}

func (j *deletionJournal) valid(ctx context.Context) error {
	owners, digest, err := j.read(ctx)
	if err != nil || j.digest != digest || !slices.Equal(owners, j.owners) {
		return errDeletionJournal
	}
	return nil
}

// On any uncertainty discard the session and restart from a full read.
// Never commit application deletes until the independent commit is verified.
func (j *deletionJournal) append(ctx context.Context, owners []string) error {
	if err := j.valid(ctx); err != nil {
		return err
	}
	tx, err := j.conn.BeginTx(ctx, nil)
	if err != nil {
		return errDeletionJournal
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
		return errDeletionJournal
	}
	expected := slices.Clone(j.owners)
	digest := j.digest
	seen := map[string]bool{}
	for _, owner := range expected {
		seen[owner] = true
	}
	for _, owner := range owners {
		if !deletionJournalID.MatchString(owner) {
			return errDeletionJournal
		}
		if seen[owner] {
			continue
		}
		seen[owner] = true
		n := len(expected) + 1
		digest = journalNext(digest, n, owner)
		result, err := tx.ExecContext(ctx, `INSERT INTO public.deletion_journal_entries(position,owner_id,digest) VALUES($1,$2,$3)`, n, owner, digest)
		if err != nil {
			return errDeletionJournal
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return errDeletionJournal
		}
		expected = append(expected, owner)
	}
	if tx.Commit() != nil {
		return errDeletionJournal
	}
	j.owners, j.digest = expected, digest
	return j.valid(ctx)
}

func (j *deletionJournal) Owners() []string                { return slices.Clone(j.owners) }
func (j *deletionJournal) Digest() string                  { return j.digest }
func (j *deletionJournal) Valid(ctx context.Context) error { return j.valid(ctx) }
func (j *deletionJournal) Append(ctx context.Context, owners []string) error {
	return j.append(ctx, owners)
}
