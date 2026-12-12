package stores

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"
)

// initSQL creates the tables of an empty database at the current version.
//
//go:embed init.sql
var initSQL string

// migration upgrades the schema by one version.
type migration struct {
	name string
	sql  string
}

// migrations upgrade an existing database, the first one from version 1 to 2. A schema change
// goes into init.sql and is appended here; TestMigrations checks that the two agree.
var migrations = []migration{
	{name: "vacuum the buffers eagerly", sql: `
		ALTER TABLE buffers SET (
			toast.autovacuum_vacuum_scale_factor = 0,
			toast.autovacuum_vacuum_threshold = 10000,
			toast.autovacuum_vacuum_cost_limit = 2000
		)
	`},
	{name: "let a share opt out of backups", sql: `
		ALTER TABLE shares ADD COLUMN skip_backup BOOLEAN NOT NULL DEFAULT FALSE
	`},
	{name: "remember how far a slab was filled", sql: `
		CREATE TABLE slabs (
			share_name TEXT NOT NULL,
			workgroup INT NOT NULL REFERENCES workgroups(id) ON DELETE CASCADE,
			slab_key BYTEA NOT NULL,
			filled BIGINT NOT NULL,
			CONSTRAINT slabs_share_fk FOREIGN KEY (share_name) REFERENCES shares(share_name) ON DELETE CASCADE,
			CONSTRAINT slabs_unique UNIQUE (share_name, workgroup, slab_key),
			CONSTRAINT slabs_key_length CHECK (octet_length(slab_key) = 32)
		);
		CREATE INDEX idx_slabs_workgroup ON slabs (workgroup);
		INSERT INTO slabs (share_name, workgroup, slab_key, filled)
		SELECT o.share_name, o.workgroup, m.slab_key, MAX(m.data_offset + m.data_length)
		FROM metadata m
		JOIN objects o ON o.id = m.object_id
		WHERE m.slab_key IS NOT NULL
		GROUP BY o.share_name, o.workgroup, m.slab_key
	`},
	{name: "forget how far a slab was filled", sql: `
		DROP TABLE slabs
	`},
	{name: "share folders with other workgroups", sql: `
		CREATE TABLE grants (
			share_name TEXT NOT NULL,
			directory_id BIGINT NOT NULL,
			workgroup INT NOT NULL REFERENCES workgroups(id) ON DELETE CASCADE,
			level SMALLINT NOT NULL,
			CONSTRAINT grants_share_fk FOREIGN KEY (share_name) REFERENCES shares(share_name) ON DELETE CASCADE,
			CONSTRAINT grants_directory_fk FOREIGN KEY (share_name, directory_id) REFERENCES directories(share_name, id) ON DELETE CASCADE,
			CONSTRAINT grants_connection_fk FOREIGN KEY (workgroup, share_name) REFERENCES connections(workgroup, share_name) ON DELETE CASCADE,
			CONSTRAINT grants_unique UNIQUE (share_name, directory_id, workgroup),
			CONSTRAINT grants_level CHECK (level BETWEEN 0 AND 3)
		);
		CREATE INDEX idx_grants_workgroup ON grants (workgroup);
		CREATE INDEX idx_grants_connection ON grants (workgroup, share_name)
	`},
	{name: "look grants up from the queries", sql: `
		CREATE FUNCTION granted_level(TEXT, INT, TEXT) RETURNS SMALLINT AS $$
    SELECT MAX(g.level)
    FROM grants g
    JOIN directories d ON d.share_name = g.share_name AND d.id = g.directory_id
    WHERE g.share_name = $1 AND g.workgroup = $2
    AND (d.full_path = $3 OR starts_with($3, d.full_path || '/'))
$$ LANGUAGE SQL STABLE;
		CREATE FUNCTION owns_ancestor(TEXT, INT, TEXT) RETURNS BOOLEAN AS $$
    SELECT EXISTS (
        SELECT 1 FROM directories d
        WHERE d.share_name = $1 AND d.account = $2
        AND (d.full_path = $3 OR starts_with($3, d.full_path || '/'))
    )
$$ LANGUAGE SQL STABLE
	`},
	{name: "keep the previous versions of files", sql: `
		CREATE TABLE versions (
			object_id BIGINT PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
			replaced_by INT REFERENCES accounts(id) ON DELETE SET NULL,
			replaced_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			session_until TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX idx_versions_replaced ON versions (replaced_at)
	`},
	{name: "note the files renamed away from their names", sql: `
		CREATE TABLE displaced (
			object_id BIGINT PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
			path TEXT NOT NULL,
			at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`},
	{name: "note the version a file was restored from", sql: `
		ALTER TABLE objects ADD COLUMN restored_from BIGINT REFERENCES objects(id) ON DELETE SET NULL
	`},
	{name: "exempt kept versions from the limits", sql: `
		ALTER TABLE versions ADD COLUMN kept BOOLEAN NOT NULL DEFAULT FALSE
	`},
	{name: "keep the previous versions of renterd files", sql: `
		CREATE TABLE renterd_versions (
			id BIGSERIAL PRIMARY KEY,
			share_name TEXT NOT NULL,
			path TEXT NOT NULL,
			size BIGINT NOT NULL,
			modified_at TIMESTAMPTZ NOT NULL,
			replaced_by INT REFERENCES accounts(id) ON DELETE SET NULL,
			replaced_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			session_until TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			kept BOOLEAN NOT NULL DEFAULT FALSE
		);
		CREATE INDEX idx_renterd_versions_path ON renterd_versions (share_name, path);
		CREATE INDEX idx_renterd_versions_replaced ON renterd_versions (replaced_at);
		CREATE TABLE renterd_restored (
			share_name TEXT NOT NULL,
			path TEXT NOT NULL,
			version_id BIGINT NOT NULL REFERENCES renterd_versions(id) ON DELETE CASCADE,
			PRIMARY KEY (share_name, path)
		);
		CREATE TABLE renterd_displaced (
			share_name TEXT NOT NULL,
			path TEXT NOT NULL,
			origin TEXT NOT NULL,
			at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (share_name, path)
		)
	`},
	{name: "record the activity on the shares", sql: `
		CREATE TABLE activity (
			id BIGSERIAL PRIMARY KEY,
			share_name TEXT NOT NULL,
			workgroup TEXT NOT NULL,
			username TEXT NOT NULL,
			action TEXT NOT NULL,
			path TEXT NOT NULL,
			target TEXT NOT NULL DEFAULT '',
			size BIGINT NOT NULL DEFAULT 0,
			at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE INDEX idx_activity_feed ON activity (share_name, workgroup, id);
		CREATE INDEX idx_activity_at ON activity (at)
	`},
	{name: "keep the sharing links", sql: `
		CREATE TABLE links (
			token TEXT PRIMARY KEY,
			share_name TEXT NOT NULL,
			path TEXT NOT NULL,
			account INT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			expires_at TIMESTAMPTZ
		);
		CREATE INDEX idx_links_file ON links (share_name, path);
		CREATE INDEX idx_links_account ON links (account)
	`},
	{name: "keep the renters of the hosted service", sql: `
		CREATE TABLE plans (
			key TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			quota_bytes BIGINT NOT NULL,
			price BIGINT NOT NULL,
			max_members INT NOT NULL,
			max_workgroups INT NOT NULL,
			active BOOLEAN NOT NULL DEFAULT TRUE,
			CONSTRAINT plans_key CHECK (key ~ '^[a-z0-9-]{1,32}$'),
			CONSTRAINT plans_limits CHECK (quota_bytes >= 0 AND price >= 0 AND max_members >= 1 AND max_workgroups >= 1)
		);
		CREATE TABLE renters (
			id SERIAL PRIMARY KEY,
			email TEXT NOT NULL UNIQUE,
			handle TEXT NOT NULL UNIQUE,
			email_verified_at TIMESTAMPTZ,
			password_hash TEXT NOT NULL DEFAULT '',
			plan TEXT NOT NULL REFERENCES plans(key),
			connect_key TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			status_since TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			billing_name TEXT NOT NULL DEFAULT '',
			billing_address TEXT NOT NULL DEFAULT '',
			country TEXT NOT NULL DEFAULT '',
			tax_id TEXT NOT NULL DEFAULT '',
			stripe_customer TEXT NOT NULL DEFAULT '',
			deposit_index BIGINT UNIQUE,
			deposit_address TEXT UNIQUE,
			credit BIGINT NOT NULL DEFAULT 0,
			terms_version TEXT NOT NULL DEFAULT '',
			terms_accepted_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			notes TEXT NOT NULL DEFAULT '',
			CONSTRAINT renters_handle CHECK (handle ~ '^[a-z0-9]{3,20}$'),
			CONSTRAINT renters_status CHECK (status IN ('pending', 'awaiting_payment', 'active', 'past_due', 'restricted', 'suspended', 'closed')),
			CONSTRAINT renters_country CHECK (country = '' OR country ~ '^[A-Z]{2}$'),
			CONSTRAINT renters_credit CHECK (credit >= 0)
		);
		CREATE INDEX idx_renters_plan ON renters (plan);
		ALTER TABLE workgroups ADD COLUMN renter INT REFERENCES renters(id);
		CREATE INDEX idx_workgroups_renter ON workgroups (renter);
		CREATE TABLE renter_tokens (
			token_hash BYTEA PRIMARY KEY,
			renter INT NOT NULL REFERENCES renters(id) ON DELETE CASCADE,
			purpose TEXT NOT NULL,
			expires_at TIMESTAMPTZ NOT NULL,
			CONSTRAINT renter_tokens_purpose CHECK (purpose IN ('verify', 'reset')),
			CONSTRAINT renter_tokens_hash_length CHECK (octet_length(token_hash) = 32)
		);
		CREATE INDEX idx_renter_tokens_renter ON renter_tokens (renter);
		CREATE TABLE invoice_sequences (
			year INT PRIMARY KEY,
			last INT NOT NULL
		);
		CREATE TABLE invoices (
			id SERIAL PRIMARY KEY,
			number TEXT UNIQUE,
			renter INT NOT NULL REFERENCES renters(id),
			period_start DATE NOT NULL,
			period_end DATE NOT NULL,
			plan TEXT NOT NULL,
			plan_name TEXT NOT NULL,
			currency TEXT NOT NULL,
			net BIGINT NOT NULL,
			tax_rate INT NOT NULL DEFAULT 0,
			tax BIGINT NOT NULL DEFAULT 0,
			credit_applied BIGINT NOT NULL DEFAULT 0,
			total BIGINT NOT NULL,
			tax_note TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'draft',
			issued_at TIMESTAMPTZ,
			due_at TIMESTAMPTZ,
			paid_at TIMESTAMPTZ,
			paid_via TEXT NOT NULL DEFAULT '',
			paid_reference TEXT NOT NULL DEFAULT '',
			pdf BYTEA,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			CONSTRAINT invoices_period CHECK (period_end >= period_start),
			CONSTRAINT invoices_currency CHECK (currency ~ '^[A-Z]{3}$'),
			CONSTRAINT invoices_amounts CHECK (net >= 0 AND tax_rate >= 0 AND tax >= 0 AND credit_applied >= 0 AND total >= 0),
			CONSTRAINT invoices_status CHECK (status IN ('draft', 'open', 'paid', 'overdue', 'void', 'refunded')),
			CONSTRAINT invoices_paid_via CHECK (paid_via IN ('', 'stripe', 'siacoin', 'credit', 'manual'))
		);
		CREATE INDEX idx_invoices_renter ON invoices (renter, id);
		CREATE INDEX idx_invoices_open ON invoices (status) WHERE status IN ('open', 'overdue');
		CREATE TABLE quotes (
			id SERIAL PRIMARY KEY,
			invoice INT NOT NULL REFERENCES invoices(id) ON DELETE CASCADE,
			hastings NUMERIC(40, 0) NOT NULL,
			rate NUMERIC(20, 10) NOT NULL,
			quoted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			valid_until TIMESTAMPTZ NOT NULL
		);
		CREATE INDEX idx_quotes_invoice ON quotes (invoice, id);
		CREATE TABLE ledger (
			output_id BYTEA PRIMARY KEY,
			txn_id BYTEA NOT NULL,
			renter INT NOT NULL REFERENCES renters(id),
			value_hastings NUMERIC(40, 0) NOT NULL,
			currency TEXT NOT NULL,
			rate NUMERIC(20, 10) NOT NULL,
			fiat_value BIGINT NOT NULL,
			height BIGINT,
			block_id BYTEA,
			state TEXT NOT NULL DEFAULT 'pending',
			seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			final_at TIMESTAMPTZ,
			invoice INT REFERENCES invoices(id),
			quote INT REFERENCES quotes(id),
			credit BIGINT NOT NULL DEFAULT 0,
			CONSTRAINT ledger_currency CHECK (currency ~ '^[A-Z]{3}$'),
			CONSTRAINT ledger_output_length CHECK (octet_length(output_id) = 32),
			CONSTRAINT ledger_txn_length CHECK (octet_length(txn_id) = 32),
			CONSTRAINT ledger_block_length CHECK (block_id IS NULL OR octet_length(block_id) = 32),
			CONSTRAINT ledger_state CHECK (state IN ('pending', 'seen', 'final'))
		);
		CREATE INDEX idx_ledger_renter ON ledger (renter, seen_at);
		CREATE INDEX idx_ledger_invoice ON ledger (invoice)
	`},
	{name: "park the uploads the indexer refuses", sql: `
		ALTER TABLE upload_jobs ADD COLUMN parked_at TIMESTAMPTZ
	`},
	{name: "keep the plan a renter moves down to", sql: `
		ALTER TABLE renters ADD COLUMN next_plan TEXT NOT NULL DEFAULT ''
	`},
	{name: "keep the stored card and the charges tried", sql: `
		ALTER TABLE renters ADD COLUMN stripe_payment_method TEXT NOT NULL DEFAULT '';
		ALTER TABLE invoices ADD COLUMN charge_attempted_at TIMESTAMPTZ
	`},
	{name: "name the stored payment method and keep the payment in progress", sql: `
		ALTER TABLE renters ADD COLUMN stripe_method_label TEXT NOT NULL DEFAULT '';
		ALTER TABLE invoices ADD COLUMN pending_reference TEXT NOT NULL DEFAULT ''
	`},
	{name: "mark the status the operator holds a renter at", sql: `
		ALTER TABLE renters ADD COLUMN held BOOLEAN NOT NULL DEFAULT FALSE
	`},
}

// schemaVersion is the version of the schema that init.sql creates.
func schemaVersion() int {
	return 1 + len(migrations)
}

// prepareSchema brings the database to the schema this server works with,
// creating the tables in an empty one and migrating an older one.
func prepareSchema(ctx context.Context, tx pgx.Tx) error {
	// Two servers starting on the same database must not both create or migrate it.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('sombrero_schema'))"); err != nil {
		return fmt.Errorf("failed to lock the schema: %w", err)
	}

	if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_version (version INT NOT NULL)"); err != nil {
		return fmt.Errorf("failed to create the schema version table: %w", err)
	}

	var version int
	err := tx.QueryRow(ctx, "SELECT version FROM schema_version").Scan(&version)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// A database set up by hand from init.sql has the tables, only no version.
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('shares') IS NOT NULL").Scan(&exists); err != nil {
			return fmt.Errorf("failed to look for the tables: %w", err)
		}
		if !exists {
			if _, err := tx.Exec(ctx, initSQL); err != nil {
				return fmt.Errorf("failed to create the tables: %w", err)
			}
			log.Println("Created the database tables")
		}

		if _, err := tx.Exec(ctx, "INSERT INTO schema_version (version) VALUES ($1)", schemaVersion()); err != nil {
			return fmt.Errorf("failed to record the schema version: %w", err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("failed to read the schema version: %w", err)
	case version < 1 || version > schemaVersion():
		return fmt.Errorf("the database schema is at version %d, but this server works with version %d", version, schemaVersion())
	}

	// All in the one transaction: a failed migration leaves the database as it was.
	for ; version < schemaVersion(); version++ {
		m := migrations[version-1]
		if _, err := tx.Exec(ctx, m.sql); err != nil {
			return fmt.Errorf("failed to migrate the schema to version %d (%s): %w", version+1, m.name, err)
		}
		if _, err := tx.Exec(ctx, "UPDATE schema_version SET version = $1", version+1); err != nil {
			return fmt.Errorf("failed to record the schema version: %w", err)
		}
		log.Printf("Migrated the database schema to version %d: %s", version+1, m.name)
	}

	return nil
}
