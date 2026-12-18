package migrations

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

// 036: tracks which active legal bundle we last prompted the driver with; when admin bumps versions,
// fingerprint changes → new oferta. Converted from SQL: internal/db/legalfingerrepair also adds this
// column at startup, so the unconditional ALTER could fail with "duplicate column name".
func init() {
	goose.AddMigrationContext(upDriverLegalPromptFingerprint, noopDown)
}

func upDriverLegalPromptFingerprint(ctx context.Context, tx *sql.Tx) error {
	return addColumnIfMissing(ctx, tx, "drivers", "legal_terms_prompt_fingerprint",
		`ALTER TABLE drivers ADD COLUMN legal_terms_prompt_fingerprint TEXT`)
}
