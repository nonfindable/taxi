package legalrepair

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"log"
	"strings"
	"time"
)

//go:embed rebuild.sql
var rebuildSQL string

// State describes the legal_* schema as found at startup.
type State int

const (
	// StateOK: legal_documents exists with document_type; nothing to do.
	StateOK State = iota
	// StateMissing: legal_documents does not exist; it is created and seeded (non-destructive).
	StateMissing
	// StateIncompatible: legal_documents exists without document_type; the legal tables are rebuilt.
	StateIncompatible
)

// Inspect reports the state of the legal_documents table.
func Inspect(ctx context.Context, db *sql.DB) (State, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='legal_documents'`).Scan(&n)
	if err != nil {
		return StateOK, err
	}
	if n == 0 {
		return StateMissing, nil
	}
	var c int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('legal_documents') WHERE name='document_type'`).Scan(&c)
	if err != nil {
		return StateOK, err
	}
	if c == 0 {
		return StateIncompatible, nil
	}
	return StateOK, nil
}

// NeedsRebuild reports whether legal_documents is missing or exists but lacks document_type.
func NeedsRebuild(ctx context.Context, db *sql.DB) (bool, error) {
	st, err := Inspect(ctx, db)
	return st != StateOK, err
}

// Ensure repairs the legal_* schema. It is idempotent and runs in one transaction (SQLite DDL is
// transactional), so a failure leaves the schema exactly as it was rather than half rebuilt.
//
//   - Missing legal_documents: the tables are created IF NOT EXISTS and the documents seeded. Existing
//     legal_acceptances / terms flags are left alone.
//   - Incompatible legal_documents: the old legal_documents and legal_acceptances are renamed to
//     *_legacy_<timestamp> backups (never dropped: acceptances are the evidence of who agreed to which
//     terms), fresh tables are created and seeded, and terms_accepted flags are reset so everyone
//     re-accepts against the new documents.
func Ensure(ctx context.Context, db *sql.DB) error {
	st, err := Inspect(ctx, db)
	if err != nil {
		return err
	}
	switch st {
	case StateOK:
		return nil
	case StateMissing:
		log.Printf("legalrepair: legal_documents missing; creating and seeding legal_* tables (existing acceptances kept)")
		return inTx(ctx, db, func(tx *sql.Tx) error {
			return applyStatements(ctx, tx, createOnlyStatements(rebuildSQL))
		})
	default:
		suffix := time.Now().UTC().Format("20060102_150405")
		log.Printf("legalrepair: legal_documents schema missing document_type; rebuilding legal_* tables (old tables kept as *_legacy_%s)", suffix)
		return inTx(ctx, db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_legal_documents_one_active_per_type`); err != nil {
				return fmt.Errorf("legalrepair: drop active index: %w", err)
			}
			for _, t := range []string{"legal_documents", "legal_acceptances"} {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?1`, t).Scan(&n); err != nil {
					return err
				}
				if n == 0 {
					continue
				}
				if _, err := tx.ExecContext(ctx, "ALTER TABLE "+t+" RENAME TO "+t+"_legacy_"+suffix); err != nil {
					return fmt.Errorf("legalrepair: back up %s: %w", t, err)
				}
			}
			// The remaining DROPs in rebuild.sql now only hit legal_pending_resume (transient state).
			return applyStatements(ctx, tx, splitSQLStatements(rebuildSQL))
		})
	}
}

func inTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// createOnlyStatements turns the rebuild script into a non-destructive one: no DROPs, no resets of
// terms flags, CREATE ... IF NOT EXISTS.
func createOnlyStatements(sqlText string) []string {
	var out []string
	for _, q := range splitSQLStatements(sqlText) {
		up := strings.ToUpper(strings.TrimSpace(q))
		switch {
		case strings.HasPrefix(up, "DROP "), strings.HasPrefix(up, "UPDATE "):
			continue
		case strings.HasPrefix(up, "CREATE TABLE ") && !strings.HasPrefix(up, "CREATE TABLE IF NOT EXISTS"):
			q = "CREATE TABLE IF NOT EXISTS " + strings.TrimSpace(q)[len("CREATE TABLE "):]
		case strings.HasPrefix(up, "CREATE UNIQUE INDEX ") && !strings.HasPrefix(up, "CREATE UNIQUE INDEX IF NOT EXISTS"):
			q = "CREATE UNIQUE INDEX IF NOT EXISTS " + strings.TrimSpace(q)[len("CREATE UNIQUE INDEX "):]
		}
		out = append(out, q)
	}
	return out
}

func applyStatements(ctx context.Context, tx *sql.Tx, stmts []string) error {
	for i, q := range stmts {
		if q == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, q); err != nil {
			preview := q
			if len(preview) > 180 {
				preview = preview[:180] + "..."
			}
			return fmt.Errorf("statement %d: %w\n%s", i, err, preview)
		}
	}
	return nil
}

// splitSQLStatements splits on ';' outside single-quoted SQL strings (” is escape).
func splitSQLStatements(sql string) []string {
	sql = strings.TrimSpace(sql)
	var out []string
	var b strings.Builder
	inStr := false
	runes := []rune(sql)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if inStr {
			b.WriteRune(c)
			if c == '\'' {
				if i+1 < len(runes) && runes[i+1] == '\'' {
					b.WriteRune(runes[i+1])
					i++
					continue
				}
				inStr = false
			}
			continue
		}
		if c == '\'' {
			inStr = true
			b.WriteRune(c)
			continue
		}
		if c == ';' {
			s := strings.TrimSpace(b.String())
			if s != "" {
				out = append(out, s)
			}
			b.Reset()
			continue
		}
		b.WriteRune(c)
	}
	s := strings.TrimSpace(b.String())
	if s != "" {
		out = append(out, s)
	}
	return out
}
