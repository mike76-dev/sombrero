CREATE TABLE shares (
    share_name TEXT NOT NULL UNIQUE,
    share_type TEXT NOT NULL,
    server_name TEXT NOT NULL,
    api_password TEXT NOT NULL DEFAULT '',
    bucket TEXT NOT NULL DEFAULT '',
    remark TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    data_shards INT NOT NULL DEFAULT 0,
    parity_shards INT NOT NULL DEFAULT 0,
    allow_guest BOOLEAN NOT NULL DEFAULT FALSE,
    allow_anonymous BOOLEAN NOT NULL DEFAULT FALSE,
    public_dir TEXT NOT NULL DEFAULT '',
    skip_backup BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE TABLE workgroups (
    id SERIAL PRIMARY KEY,
    uuid BYTEA NOT NULL,
    name TEXT UNIQUE,
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    CONSTRAINT workgroups_uuid_length CHECK (octet_length(uuid) = 16),
    CONSTRAINT workgroups_unique UNIQUE (uuid)
);

CREATE FUNCTION anonymous_workgroup() RETURNS INT AS $$
    SELECT id FROM workgroups WHERE uuid = '\x00000000000000000000000000000000'
$$ LANGUAGE SQL STABLE;

CREATE TABLE public_dirs (
    id SERIAL PRIMARY KEY,
    workgroup INT NOT NULL REFERENCES workgroups(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    read_only BOOLEAN NOT NULL DEFAULT FALSE,
    case_sensitive BOOLEAN NOT NULL DEFAULT FALSE,
    CONSTRAINT public_dirs_unique UNIQUE (workgroup, path)
);
CREATE INDEX idx_public_dirs_workgroup ON public_dirs (workgroup);

CREATE TABLE accounts (
    id SERIAL PRIMARY KEY,
    account_name TEXT NOT NULL,
    password_hash BYTEA NOT NULL,
    workgroup INT NOT NULL REFERENCES workgroups(id) ON DELETE CASCADE,
    created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    CONSTRAINT accounts_password_hash_length CHECK (octet_length(password_hash) = 16),
    CONSTRAINT accounts_unique UNIQUE (account_name, workgroup)
);
CREATE INDEX idx_accounts_workgroup ON accounts (workgroup);

CREATE TABLE connections (
    workgroup INT NOT NULL REFERENCES workgroups(id) ON DELETE CASCADE,
    share_name TEXT NOT NULL REFERENCES shares(share_name) ON DELETE CASCADE,
    app_key BYTEA,
    CONSTRAINT connections_unique UNIQUE (workgroup, share_name),
    CONSTRAINT connections_app_key_length CHECK (app_key IS NULL OR octet_length(app_key) = 64)
);
CREATE INDEX idx_connections_workgroup ON connections (workgroup);
CREATE INDEX idx_connections_share ON connections (share_name);

CREATE TABLE policies (
    share_name TEXT NOT NULL,
    account INT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    workgroup INT NOT NULL,
    read_access BOOLEAN NOT NULL,
    write_access BOOLEAN NOT NULL,
    delete_access BOOLEAN NOT NULL,
    execute_access BOOLEAN NOT NULL,
    CONSTRAINT policies_share_fk FOREIGN KEY (share_name) REFERENCES shares(share_name) ON DELETE CASCADE,
    CONSTRAINT policies_connection_fk FOREIGN KEY (workgroup, share_name) REFERENCES connections(workgroup, share_name) ON DELETE CASCADE,
    CONSTRAINT share_account UNIQUE (share_name, account)
);
CREATE INDEX idx_policies_account ON policies (account);
CREATE INDEX idx_policies_connection ON policies (workgroup, share_name);

CREATE TABLE bans (
    host TEXT UNIQUE NOT NULL,
    reason TEXT NOT NULL DEFAULT ''
);

CREATE TABLE directories (
    id BIGSERIAL,
    share_name TEXT NOT NULL,
    parent_id BIGINT,
    name TEXT NOT NULL,
    full_path TEXT NOT NULL,
    account INT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    workgroup INT NOT NULL REFERENCES workgroups(id) ON DELETE CASCADE,
    private BOOLEAN NOT NULL DEFAULT TRUE,
    read_only BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (share_name, id),
    UNIQUE (id),
    FOREIGN KEY (share_name) REFERENCES shares(share_name) ON DELETE CASCADE,
    FOREIGN KEY (share_name, parent_id) REFERENCES directories(share_name, id) ON DELETE CASCADE,
    UNIQUE (share_name, full_path),
    UNIQUE (share_name, parent_id, name)
);

CREATE TABLE objects (
    id BIGSERIAL PRIMARY KEY,
    share_name TEXT NOT NULL,
    directory_id BIGINT,
    name TEXT NOT NULL,
    full_path TEXT NOT NULL,
    size BIGINT NOT NULL DEFAULT 0,
    account INT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    workgroup INT NOT NULL REFERENCES workgroups(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    modified_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    temporary BOOLEAN NOT NULL DEFAULT FALSE,
    restored_from BIGINT REFERENCES objects(id) ON DELETE SET NULL,
    FOREIGN KEY (share_name) REFERENCES shares(share_name) ON DELETE CASCADE,
    FOREIGN KEY (share_name, directory_id) REFERENCES directories(share_name, id) ON DELETE CASCADE
);

CREATE INDEX idx_directories_lookup_path ON directories (share_name, full_path);
CREATE INDEX idx_directories_lookup_parent ON directories (parent_id);
CREATE INDEX idx_directories_list ON directories (share_name, parent_id, name);
CREATE INDEX idx_directories_account ON directories (account);
CREATE INDEX idx_directories_workgroup ON directories (workgroup);
CREATE INDEX idx_objects_list ON objects (share_name, directory_id, name);
CREATE INDEX idx_objects_lookup_directory ON objects (directory_id);
CREATE INDEX idx_objects_account ON objects (account);
CREATE INDEX idx_objects_workgroup ON objects (workgroup);
CREATE UNIQUE INDEX idx_objects_lookup_path ON objects (share_name, full_path) WHERE temporary = FALSE;
CREATE UNIQUE INDEX idx_objects_lookup_entry ON objects (share_name, directory_id, name) WHERE temporary = FALSE;

-- level is a ladder, not flags: 0 read, 1 write, 2 delete, 3 admin.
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
CREATE INDEX idx_grants_connection ON grants (workgroup, share_name);

-- The highest level the workgroup holds on the path, its own grant or an
-- ancestor's: a grant covers the whole subtree under its folder.
CREATE FUNCTION granted_level(TEXT, INT, TEXT) RETURNS SMALLINT AS $$
    SELECT MAX(g.level)
    FROM grants g
    JOIN directories d ON d.share_name = g.share_name AND d.id = g.directory_id
    WHERE g.share_name = $1 AND g.workgroup = $2
    AND (d.full_path = $3 OR starts_with($3, d.full_path || '/'))
$$ LANGUAGE SQL STABLE;

-- Whether the account owns the folder at the path or one above it: the owner
-- of a granted folder keeps seeing and managing whatever grantees put inside.
CREATE FUNCTION owns_ancestor(TEXT, INT, TEXT) RETURNS BOOLEAN AS $$
    SELECT EXISTS (
        SELECT 1 FROM directories d
        WHERE d.share_name = $1 AND d.account = $2
        AND (d.full_path = $3 OR starts_with($3, d.full_path || '/'))
    )
$$ LANGUAGE SQL STABLE;

CREATE TABLE buffers (
    id BIGSERIAL PRIMARY KEY,
    share_name TEXT NOT NULL,
    data BYTEA STORAGE EXTERNAL NOT NULL,
    CONSTRAINT buffers_share_fk FOREIGN KEY (share_name) REFERENCES shares(share_name) ON DELETE CASCADE
) WITH (
    toast.autovacuum_vacuum_scale_factor = 0,
    toast.autovacuum_vacuum_threshold = 10000,
    toast.autovacuum_vacuum_cost_limit = 2000
);
CREATE INDEX idx_buffers_share ON buffers (share_name);

CREATE TABLE uploads (
    id BIGSERIAL PRIMARY KEY,
    upload_id BYTEA NOT NULL UNIQUE,
    object_id BIGINT NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uploads_id_length CHECK (octet_length(upload_id) = 32)
);
CREATE INDEX idx_uploads_object ON uploads (object_id);

CREATE TABLE metadata (
    id BIGSERIAL PRIMARY KEY,
    object_id BIGINT NOT NULL,
    obj_offset BIGINT NOT NULL,
    upload_id BIGINT REFERENCES uploads(id) ON DELETE CASCADE,
    slab_key BYTEA,
    buffer_id BIGINT,
    data_offset BIGINT NOT NULL,
    data_length BIGINT NOT NULL,
    CONSTRAINT metadata_object_fk FOREIGN KEY (object_id) REFERENCES objects(id) ON DELETE CASCADE,
    CONSTRAINT metadata_slab_key_length CHECK (slab_key IS NULL OR octet_length(slab_key) = 32),
    CONSTRAINT metadata_buffer_fk FOREIGN KEY (buffer_id) REFERENCES buffers(id),
    CONSTRAINT metadata_storage_check CHECK (
        (slab_key IS NOT NULL AND buffer_id IS NULL) OR
        (slab_key IS NULL AND buffer_id IS NOT NULL)
    )
);

CREATE INDEX idx_metadata_object ON metadata (object_id);
CREATE INDEX idx_metadata_offset ON metadata (object_id, obj_offset);
CREATE INDEX idx_metadata_slab_key ON metadata (slab_key);
CREATE INDEX idx_metadata_slab_key_offset ON metadata (slab_key, data_offset);
CREATE INDEX idx_metadata_buffer_id ON metadata (buffer_id) WHERE buffer_id IS NOT NULL;
CREATE INDEX idx_metadata_upload_id ON metadata (upload_id);
CREATE UNIQUE INDEX idx_metadata_object_offset ON metadata (object_id, obj_offset);

-- A parked job is one the indexer refused for good, such as over the storage
-- limit; it waits out of the queue until the client finds room again.
CREATE TABLE upload_jobs (
    id BIGSERIAL PRIMARY KEY,
    upload_id BIGINT REFERENCES uploads(id) ON DELETE CASCADE,
    metadata_id BIGINT NOT NULL UNIQUE REFERENCES metadata(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    parked_at TIMESTAMPTZ
);
CREATE INDEX idx_upload_jobs_upload_id ON upload_jobs (upload_id) WHERE upload_id IS NOT NULL;

CREATE TABLE pending_unpins (
    share_name TEXT NOT NULL,
    workgroup INT NOT NULL REFERENCES workgroups(id) ON DELETE CASCADE,
    slab_key BYTEA NOT NULL,
    CONSTRAINT pending_unpins_share_fk FOREIGN KEY (share_name) REFERENCES shares(share_name) ON DELETE CASCADE,
    CONSTRAINT pending_unpins_unique UNIQUE (share_name, workgroup, slab_key),
    CONSTRAINT pending_unpins_key_length CHECK (octet_length(slab_key) = 32)
);
CREATE INDEX idx_pending_unpins_workgroup ON pending_unpins (workgroup);

-- A version is a replaced file kept hidden the way an upload in progress is.
-- session_until is the latest save of the editing session that replaced it;
-- a kept version is exempt from the count and age limits.
CREATE TABLE versions (
    object_id BIGINT PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
    replaced_by INT REFERENCES accounts(id) ON DELETE SET NULL,
    replaced_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    session_until TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    kept BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX idx_versions_replaced ON versions (replaced_at);

-- A version of a file on a renterd share, which the bucket holds as a hidden
-- object named after the id; the columns are those of versions.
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

-- A renterd file that holds one of its versions unchanged, as restored_from
-- notes it for an indexd file.
CREATE TABLE renterd_restored (
    share_name TEXT NOT NULL,
    path TEXT NOT NULL,
    version_id BIGINT NOT NULL REFERENCES renterd_versions(id) ON DELETE CASCADE,
    PRIMARY KEY (share_name, path)
);

-- A renterd file renamed away from a name, as displaced notes an indexd file.
CREATE TABLE renterd_displaced (
    share_name TEXT NOT NULL,
    path TEXT NOT NULL,
    origin TEXT NOT NULL,
    at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (share_name, path)
);

-- A file renamed away from a name, noted so that deleting it soon after,
-- once another file has taken the name, counts as replacing that file.
CREATE TABLE displaced (
    object_id BIGINT PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Something an account did on a share, for the activity feed of its workgroup;
-- target is the new path of a rename, size that of an upload.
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
CREATE INDEX idx_activity_at ON activity (at);

-- A sharing link: whoever holds the token reads the file as the account that
-- made the link, until it expires, where it does, or is deleted.
CREATE TABLE links (
    token TEXT PRIMARY KEY,
    share_name TEXT NOT NULL,
    path TEXT NOT NULL,
    account INT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ
);
CREATE INDEX idx_links_file ON links (share_name, path);
CREATE INDEX idx_links_account ON links (account);

-- The hosted service. Amounts are in the smallest unit of the service's
-- currency. A plan is an indexd quota with a price: key names the quota,
-- max_workgroups is its use count.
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

-- The paying party: one e-mail, one plan, one indexd connect key; the handle
-- names its first workgroup. Rows are never deleted, the invoices refer to them.
CREATE TABLE renters (
    id SERIAL PRIMARY KEY,
    email TEXT NOT NULL UNIQUE,
    handle TEXT NOT NULL UNIQUE,
    email_verified_at TIMESTAMPTZ,
    password_hash TEXT NOT NULL DEFAULT '',
    plan TEXT NOT NULL REFERENCES plans(key),
    next_plan TEXT NOT NULL DEFAULT '',
    connect_key TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending',
    status_since TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    held BOOLEAN NOT NULL DEFAULT FALSE,
    billing_name TEXT NOT NULL DEFAULT '',
    billing_address TEXT NOT NULL DEFAULT '',
    country TEXT NOT NULL DEFAULT '',
    tax_id TEXT NOT NULL DEFAULT '',
    stripe_customer TEXT NOT NULL DEFAULT '',
    stripe_payment_method TEXT NOT NULL DEFAULT '',
    stripe_method_label TEXT NOT NULL DEFAULT '',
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

-- A single-use token mailed to a renter, stored as its SHA-256.
CREATE TABLE renter_tokens (
    token_hash BYTEA PRIMARY KEY,
    renter INT NOT NULL REFERENCES renters(id) ON DELETE CASCADE,
    purpose TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    CONSTRAINT renter_tokens_purpose CHECK (purpose IN ('verify', 'reset')),
    CONSTRAINT renter_tokens_hash_length CHECK (octet_length(token_hash) = 32)
);
CREATE INDEX idx_renter_tokens_renter ON renter_tokens (renter);

-- The last invoice number given out in each year; numbers are gap-free.
CREATE TABLE invoice_sequences (
    year INT PRIMARY KEY,
    last INT NOT NULL
);

-- An invoice in its currency (ISO 4217); tax_rate is in hundredths of a
-- percent, tax_note the sentence printed on the tax treatment. number and
-- pdf are set when the invoice is issued and never change afterwards.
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
    charge_attempted_at TIMESTAMPTZ,
    pending_reference TEXT NOT NULL DEFAULT '',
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

-- A Siacoin amount for an invoice at a rate in its currency per siacoin,
-- good until valid_until.
CREATE TABLE quotes (
    id SERIAL PRIMARY KEY,
    invoice INT NOT NULL REFERENCES invoices(id) ON DELETE CASCADE,
    hastings NUMERIC(40, 0) NOT NULL,
    rate NUMERIC(20, 10) NOT NULL,
    quoted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    valid_until TIMESTAMPTZ NOT NULL
);
CREATE INDEX idx_quotes_invoice ON quotes (invoice, id);

-- An output the receiving wallet saw on a renter's deposit address, valued in
-- the currency at the rate when first seen; what no invoice took is credit.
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
CREATE INDEX idx_ledger_invoice ON ledger (invoice);