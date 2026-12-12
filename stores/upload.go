package stores

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.sia.tech/core/types"
	"lukechampine.com/frand"
)

// SlabSlice represents a slice of data within an uploaded slab.
type SlabSlice struct {
	Key    types.Hash256
	Offset uint64
	Length uint64
	At     uint64
	Data   []byte
}

// UploadJob represents a pending upload job that is being processed
// asynchronously. UploadID is zero for a job that belongs to no upload, which
// is what a piece queued again after it was already stored gets.
type UploadJob struct {
	ID         uint64
	UploadID   uint64
	MetadataID uint64
	ObjectID   uint64
	BufferID   uint64
	ObjOffset  uint64
	DataOffset uint64
	DataLength uint64
	Data       []byte
}

// ErrNoUploadJobs is returned when there are no pending upload jobs available for processing.
var ErrNoUploadJobs = errors.New("no upload jobs available")

// PieceOwner is the file a piece of an upload belongs to. Size is what the file
// measured when the piece was claimed, which is zero while it is still being
// written.
type PieceOwner struct {
	Share string
	Path  string
	Size  uint64
}

// SlabRun is one run of a file that a slab holds: whose it is, where it sits in
// the file, and where in the slab it is to be found.
type SlabRun struct {
	Share      string
	Path       string
	ObjOffset  uint64
	DataOffset uint64
	DataLength uint64
	Size       uint64
}

// SlabRuns returns the runs that the files of this workgroup's connection to the
// share keep in the slab, which is what its object is to say about itself.
//
// A slab nothing references any more has none, which is how a tag that is no
// longer owed is told apart from one that is. The runs of any other connection
// are left out: each one pins the slab under an account of its own, and a tag is
// of the account that carries it.
func (db *Database) SlabRuns(share string, workgroup int, key types.Hash256) (runs []SlabRun, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT o.share_name, o.full_path, m.obj_offset, m.data_offset, m.data_length, o.size
			FROM metadata m
			JOIN objects o ON o.id = m.object_id
			WHERE m.slab_key = $1
			AND o.share_name = $2
			AND o.workgroup = $3
			AND o.temporary = FALSE
			ORDER BY m.data_offset, m.id
		`
		rows, err := tx.Query(ctx, query, key[:], share, workgroup)
		if err != nil {
			return fmt.Errorf("failed to retrieve the runs of slab %s: %w", key, err)
		}
		defer rows.Close()

		for rows.Next() {
			var run SlabRun
			if err := rows.Scan(&run.Share, &run.Path, &run.ObjOffset, &run.DataOffset, &run.DataLength, &run.Size); err != nil {
				return fmt.Errorf("failed to scan a run of slab %s: %w", key, err)
			}
			runs = append(runs, run)
		}

		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	return runs, nil
}

// SlabsOfPath returns the slabs the file at the path is made of, or those of
// everything under it where the path names a folder.
func (db *Database) SlabsOfPath(share string, workgroup int, path string, batch bool) (keys []types.Hash256, err error) {
	path = normalizePath(path)
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT DISTINCT m.slab_key
			FROM metadata m
			JOIN objects o ON o.id = m.object_id
			WHERE o.share_name = $1
			AND o.workgroup = $2
			AND m.slab_key IS NOT NULL
			AND (
				o.full_path = $3
				OR ($4::BOOLEAN AND o.full_path LIKE $3 || '/%')
			)
		`
		rows, err := tx.Query(ctx, query, share, workgroup, path, batch)
		if err != nil {
			return fmt.Errorf("failed to retrieve the slabs of %q: %w", path, err)
		}
		defer rows.Close()

		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return fmt.Errorf("failed to scan a slab of %q: %w", path, err)
			}
			var key types.Hash256
			copy(key[:], raw)
			keys = append(keys, key)
		}

		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	return keys, nil
}

// PieceOwners returns the file each of the given metadata entries belongs to,
// which is what an object is tagged with so that it can say what it holds.
func (db *Database) PieceOwners(ids []uint64) (owners map[uint64]PieceOwner, err error) {
	owners = make(map[uint64]PieceOwner, len(ids))
	if len(ids) == 0 {
		return owners, nil
	}

	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT m.id, o.share_name, o.full_path, o.size
			FROM metadata m
			JOIN objects o ON o.id = m.object_id
			WHERE m.id = ANY($1)
		`
		rows, err := tx.Query(ctx, query, ids)
		if err != nil {
			return fmt.Errorf("failed to retrieve the files of the pieces: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var id, size uint64
			var share, path string
			if err := rows.Scan(&id, &share, &path, &size); err != nil {
				return fmt.Errorf("failed to scan the file of a piece: %w", err)
			}
			owners[id] = PieceOwner{Share: share, Path: path, Size: size}
		}

		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	return owners, nil
}

// collectStorage scans pairs of buffer IDs and slab keys, as returned by the
// queries that gather the storage referenced by a set of metadata entries.
// Exactly one of the two is set in any given row.
func collectStorage(rows pgx.Rows) (bids []uint64, keys [][]byte, err error) {
	defer rows.Close()

	for rows.Next() {
		var (
			bid *uint64
			key []byte
		)
		if err := rows.Scan(&bid, &key); err != nil {
			return nil, nil, fmt.Errorf("failed to scan storage reference: %w", err)
		}
		if bid != nil {
			bids = append(bids, *bid)
		}
		if key != nil {
			keys = append(keys, key)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("failed to iterate storage references: %w", err)
	}

	return bids, keys, nil
}

// unreferencedSlabs returns those of the given slab keys that no metadata entry
// references any more, and stages them for unpinning in the same transaction.
// The staging is what makes the unpin survive a crash or an unreachable storage
// backend: a slab stays listed until its unpin is confirmed, so it cannot leak.
// It has to be called after the referencing metadata has been deleted, so that
// slabs which are still shared with surviving files stay pinned.
func unreferencedSlabs(ctx context.Context, tx pgx.Tx, share string, workgroup int, keys [][]byte) (slabs []types.Hash256, err error) {
	if len(keys) == 0 {
		return nil, nil
	}

	const query = `
		WITH unreferenced AS (
			SELECT u.k
			FROM UNNEST($3::BYTEA[]) AS u(k)
			WHERE NOT EXISTS (
				SELECT 1
				FROM metadata m
				WHERE m.slab_key = u.k
			)
		),
		staged AS (
			INSERT INTO pending_unpins (share_name, workgroup, slab_key)
			SELECT $1, $2, u.k
			FROM unreferenced u
			ON CONFLICT DO NOTHING
		)
		SELECT k FROM unreferenced
	`

	rows, err := tx.Query(ctx, query, share, workgroup, keys)
	if err != nil {
		return nil, fmt.Errorf("failed to filter unreferenced slabs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("failed to scan slab key: %w", err)
		}
		if len(raw) != 32 {
			return nil, fmt.Errorf("invalid slab key length: %d", len(raw))
		}
		var h types.Hash256
		copy(h[:], raw)
		slabs = append(slabs, h)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate slab keys: %w", err)
	}

	return slabs, nil
}

// SlabReferenced reports whether any metadata entry references the given
// slab. Slabs are content-addressed, so the slab that one file's upload
// produced may equally be referenced by other files of the same content; it
// must not be unpinned as long as that is the case.
func (db *Database) SlabReferenced(key types.Hash256) (referenced bool, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT EXISTS (
				SELECT 1
				FROM metadata
				WHERE slab_key = $1
			)
		`

		if err := tx.QueryRow(ctx, query, key[:]).Scan(&referenced); err != nil {
			return fmt.Errorf("failed to check slab references: %w", err)
		}
		return nil
	})
	return
}

// UnreferencedSlabs returns those of the given slab keys that no metadata
// entry references, in the order they were given. Unlike the helper of the
// same purpose used by the deletions, it only reads: the caller is scanning
// what the storage backend holds, most of which is expected to be referenced
// and must not be staged for unpinning.
//
// A key that is not referenced is not necessarily an orphan. An upload records
// its slab only after the backend has pinned it, so a slab whose upload is
// still in flight looks exactly the same from here; it is up to the caller to
// tell the two apart by age.
func (db *Database) UnreferencedSlabs(keys []types.Hash256) (unreferenced []types.Hash256, err error) {
	if len(keys) == 0 {
		return nil, nil
	}

	raw := make([][]byte, len(keys))
	for i, key := range keys {
		raw[i] = key[:]
	}

	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT u.ord
			FROM UNNEST($1::BYTEA[]) WITH ORDINALITY AS u(k, ord)
			WHERE NOT EXISTS (
				SELECT 1
				FROM metadata m
				WHERE m.slab_key = u.k
			)
			ORDER BY u.ord
		`

		rows, err := tx.Query(ctx, query, raw)
		if err != nil {
			return fmt.Errorf("failed to filter unreferenced slabs: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var ord int64
			if err := rows.Scan(&ord); err != nil {
				return fmt.Errorf("failed to scan slab position: %w", err)
			}
			if ord < 1 || ord > int64(len(keys)) {
				return fmt.Errorf("slab position out of range: %d", ord)
			}
			unreferenced = append(unreferenced, keys[ord-1])
		}

		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return
}

// StageUnpin lists the given slab for unpinning by the given share and
// workgroup connection, which is retried until it is confirmed. Staging is
// idempotent.
func (db *Database) StageUnpin(share string, workgroup int, key types.Hash256) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			INSERT INTO pending_unpins (share_name, workgroup, slab_key)
			VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`

		if _, err := tx.Exec(ctx, query, share, workgroup, key[:]); err != nil {
			return fmt.Errorf("failed to stage unpin: %w", err)
		}
		return nil
	})
}

// PendingUnpins returns the slabs whose unpinning by the given share and
// workgroup connection has not been confirmed yet.
func (db *Database) PendingUnpins(share string, workgroup int) (slabs []types.Hash256, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT slab_key
			FROM pending_unpins
			WHERE share_name = $1
				AND workgroup = $2
		`

		rows, err := tx.Query(ctx, query, share, workgroup)
		if err != nil {
			return fmt.Errorf("failed to list pending unpins: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				return fmt.Errorf("failed to scan slab key: %w", err)
			}
			if len(raw) != 32 {
				return fmt.Errorf("invalid slab key length: %d", len(raw))
			}
			var h types.Hash256
			copy(h[:], raw)
			slabs = append(slabs, h)
		}

		if err := rows.Err(); err != nil {
			return fmt.Errorf("failed to iterate pending unpins: %w", err)
		}
		return nil
	})

	if err != nil {
		return nil, err
	}
	return
}

// UnstageUnpin removes the given slab from the pending unpins, either because
// it has been unpinned or because its key has become referenced again.
func (db *Database) UnstageUnpin(share string, workgroup int, key types.Hash256) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			DELETE FROM pending_unpins
			WHERE share_name = $1
				AND workgroup = $2
				AND slab_key = $3
		`

		if _, err := tx.Exec(ctx, query, share, workgroup, key[:]); err != nil {
			return fmt.Errorf("failed to unstage unpin: %w", err)
		}
		return nil
	})
}

// CreateUpload creates a new upload entry in the database and returns the generated upload ID.
func (db *Database) CreateUpload(acc Account, share, path string) (uploadID string, err error) {
	path = normalizePath(path)
	dir, name := splitPath(path)
	if name == "" {
		return "", ErrNameInvalid
	}

	id := make([]byte, 32)
	frand.Read(id)
	uploadID = hex.EncodeToString(id)

	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			WITH caller AS (
				SELECT id, workgroup
				FROM accounts
				WHERE id = $3
			),
			parent AS (
				SELECT d.id
				FROM directories d
				JOIN accounts owner ON owner.id = d.account
				CROSS JOIN caller c
				WHERE d.share_name = $1
					AND d.full_path = $2
					AND (
						d.account = c.id
						OR (d.private = FALSE AND (owner.workgroup = c.workgroup OR owner.workgroup = anonymous_workgroup()))
						OR granted_level(d.share_name, c.workgroup, d.full_path) >= 1
						OR owns_ancestor(d.share_name, c.id, d.full_path)
					)

				UNION ALL

				SELECT NULL::bigint
				FROM caller
				WHERE $2 = '/'
			),
			-- Only an upload whose object is still temporary is in flight. Once it
			-- has been finalized, its uploads entry may linger until the buffered
			-- slabs have made it to the Sia network, and must not block the path,
			-- nor may the file it finalized once that is hidden as a version.
			no_existing_upload AS (
				SELECT 1
				FROM parent p
				WHERE NOT EXISTS (
					SELECT 1
					FROM uploads u
					JOIN objects o ON o.id = u.object_id
					LEFT JOIN versions v ON v.object_id = o.id
					WHERE o.share_name = $1
						AND o.full_path = $4
						AND o.temporary = TRUE
						AND v.object_id IS NULL
				)
			),
			not_read_only AS (
				SELECT 1
				FROM parent p
				CROSS JOIN caller c
				WHERE NOT EXISTS (
					SELECT 1
					FROM objects o
					JOIN directories d
						ON d.share_name = o.share_name
						AND d.id = o.directory_id
					WHERE o.share_name = $1
						AND o.full_path = $4
						AND o.temporary = FALSE
						AND o.account <> c.id
						AND d.read_only = TRUE
				)
			),
			staging AS (
				INSERT INTO objects (
					share_name,
					directory_id,
					name,
					full_path,
					size,
					account,
					workgroup,
					temporary
				)
				SELECT
					$1,
					p.id,
					$5,
					$4,
					0,
					c.id,
					c.workgroup,
					TRUE
				FROM parent p
				JOIN no_existing_upload n ON TRUE
				JOIN not_read_only r ON TRUE
				CROSS JOIN caller c
				RETURNING id
			)
			INSERT INTO uploads (upload_id, object_id)
			SELECT $6, s.id
			FROM staging s
			RETURNING id
		`

		var uid uint64
		if err = tx.QueryRow(ctx, query, share, dir, acc.ID, path, name, id).Scan(&uid); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("failed to create upload: %w", err)
		}
		return nil
	})

	if err != nil {
		return "", err
	}
	return
}

// RemoveUpload deletes an upload entry from the database and removes any associated
// buffers that are not referenced by other uploads or metadata entries.
func (db *Database) RemoveUpload(uploadID string) (slabs []types.Hash256, err error) {
	id, err := hex.DecodeString(uploadID)
	if err != nil {
		return nil, err
	}

	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const lookup = `
			SELECT u.id, u.object_id, o.share_name, o.workgroup
			FROM uploads u
			JOIN objects o ON o.id = u.object_id
			WHERE u.upload_id = $1
				AND o.temporary = TRUE
		`

		var uid, soid uint64
		var share string
		var workgroup int
		if err := tx.QueryRow(ctx, lookup, id).Scan(&uid, &soid, &share, &workgroup); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("failed to lookup upload: %w", err)
		}

		const collectStorageQuery = `
			SELECT DISTINCT m.buffer_id, m.slab_key
			FROM metadata m
			WHERE m.object_id = $1
		`

		rows, err := tx.Query(ctx, collectStorageQuery, soid)
		if err != nil {
			return fmt.Errorf("failed to collect storage: %w", err)
		}

		bids, keys, err := collectStorage(rows)
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `DELETE FROM uploads WHERE id = $1`, uid); err != nil {
			return fmt.Errorf("failed to delete upload: %w", err)
		}

		if _, err := tx.Exec(ctx, `DELETE FROM objects WHERE id = $1`, soid); err != nil {
			return fmt.Errorf("failed to delete temporary object: %w", err)
		}

		for _, id := range bids {
			if _, err := tx.Exec(ctx, `
				DELETE FROM buffers b
				WHERE b.id = $1
					AND NOT EXISTS (
						SELECT 1
						FROM metadata m
						WHERE m.buffer_id = b.id
					)
			`, id); err != nil {
				return fmt.Errorf("failed to delete orphaned buffer: %w", err)
			}
		}

		// The metadata is gone by now, so any slab that is still referenced
		// belongs to another file and must stay pinned.
		slabs, err = unreferencedSlabs(ctx, tx, share, workgroup, keys)
		return err
	})

	if err != nil {
		return nil, err
	}
	return
}

// AddBufferedSlab adds a new buffered slab entry and associates it with
// the given upload ID and offset.
func (db *Database) AddBufferedSlab(uploadID string, offset uint64, data []byte) error {
	id, err := hex.DecodeString(uploadID)
	if err != nil {
		return err
	}

	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			WITH target_upload AS (
				SELECT u.id, u.object_id, o.share_name
				FROM uploads u
				JOIN objects o ON o.id = u.object_id
				WHERE u.upload_id = $1
			),
			new_buffer AS (
				INSERT INTO buffers (share_name, data)
				SELECT tu.share_name, $2
				FROM target_upload tu
				RETURNING id
			),
			new_metadata AS (
				INSERT INTO metadata (
					object_id,
					obj_offset,
					upload_id,
					buffer_id,
					data_offset,
					data_length
				)
				SELECT
					tu.object_id,
					$3,
					tu.id,
					nb.id,
					0,
					octet_length($2)
				FROM target_upload tu
				CROSS JOIN new_buffer nb
				RETURNING id
			)
			INSERT INTO upload_jobs (upload_id, metadata_id)
			SELECT tu.id, nm.id
			FROM target_upload tu
			CROSS JOIN new_metadata nm
		`

		tag, err := tx.Exec(ctx, query, id, data, offset)
		if err != nil {
			return fmt.Errorf("failed to add buffered slab: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ClaimUploadJob retrieves and locks the next pending upload job of the given
// share and workgroup for processing. The claim is scoped that narrowly
// because each (workgroup, share) connection uploads under its own indexd app
// account with its own redundancy settings; a job claimed by any other
// connection would pin the data under the wrong account.
func (db *Database) ClaimUploadJob(share string, workgroup int, minSize uint64) (job UploadJob, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		// Only the queue entry is locked, so that the claim does not collide
		// with unrelated work on the objects and their metadata. Deleting the
		// entry is what makes the claim exclusive.
		const query = `
			WITH picked AS (
				SELECT
					uj.id,
					uj.upload_id,
					uj.metadata_id
				FROM upload_jobs uj
				JOIN metadata m ON m.id = uj.metadata_id
				JOIN buffers b ON b.id = m.buffer_id
				JOIN objects o ON o.id = m.object_id
				WHERE o.share_name = $1
					AND o.workgroup = $2
					AND m.data_length >= $3
					AND uj.parked_at IS NULL
				ORDER BY uj.created_at
				FOR UPDATE OF uj SKIP LOCKED
				LIMIT 1
			),
			deleted AS (
				DELETE FROM upload_jobs uj
				USING picked p
				WHERE uj.id = p.id
				RETURNING uj.id, uj.upload_id, uj.metadata_id
			)
			SELECT
				d.id,
				COALESCE(d.upload_id, 0),
				m.id,
				m.object_id,
				m.buffer_id,
				m.obj_offset,
				m.data_offset,
				m.data_length,
				b.data
			FROM deleted d
			JOIN metadata m ON m.id = d.metadata_id
			JOIN buffers b ON b.id = m.buffer_id
		`

		var data []byte
		err := tx.QueryRow(ctx, query, share, workgroup, minSize).Scan(
			&job.ID,
			&job.UploadID,
			&job.MetadataID,
			&job.ObjectID,
			&job.BufferID,
			&job.ObjOffset,
			&job.DataOffset,
			&job.DataLength,
			&data,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNoUploadJobs
			}
			return fmt.Errorf("failed to claim upload job: %w", err)
		}

		end := job.DataOffset + job.DataLength
		if end > uint64(len(data)) {
			return fmt.Errorf("buffer slice out of bounds: offset %d, length %d, buffer size %d", job.DataOffset, job.DataLength, len(data))
		}
		job.Data = data[job.DataOffset:end]
		return nil
	})
	return
}

// ClaimPackedSlab claims the buffers that together fill one slab of the given
// share and workgroup, so that they can be uploaded as a single packed slab.
// The claim is scoped to one workgroup because the slab is pinned under the
// claiming connection's indexd app account, and files of another workgroup
// must not end up owned by this one. The buffers are returned in the order in
// which they are to be concatenated, and the last one commonly overshoots the
// slab boundary; it is up to the caller to only use as much of it as fits.
//
// Only buffers belonging to finalized uploads are eligible. A buffer whose
// upload is still in flight may yet be abandoned or replaced, which would leave
// the data of an aborted upload sitting in a slab that has already been paid
// for.
//
// A positive maxAge also claims buffers that fall short of a slab, once the
// oldest of them has been waiting that long, however little there is. Such a
// claim fills the slab only partly, which costs as much as a full one, so with
// maxAge left at zero the buffers wait for as long as it takes. The age is
// measured from the creation of a buffer's upload, so it is not reset when a
// failed claim requeues the buffer, and the remainder that a split leaves
// behind keeps the age of the upload it came from. A piece that belongs to no
// upload ages from its queue entry instead.
//
// ErrNoUploadJobs is returned when neither applies, in which case nothing is
// claimed.
func (db *Database) ClaimPackedSlab(share string, workgroup int, slabSize uint64, maxAge time.Duration) (jobs []UploadJob, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		// A running total cannot be computed over a locking select, so the
		// candidate prefix is cut at the slab boundary without locking first.
		// The rows are then locked and the claim conditions re-checked over
		// what was actually locked, so a row snatched away by a concurrent
		// claim in between only shrinks this one below the slab size, in
		// which case nothing is claimed. Cutting by size rather than by row
		// count keeps a claim to one slab's worth of data no matter how many
		// small pieces it takes to get there.
		//
		// Only the queue entries are locked, so that the claim does not
		// collide with unrelated work on the objects and their metadata.
		//
		// A buffer that already fills a slab on its own is left to
		// ClaimUploadJob, which makes the two claims disjoint.
		const query = `
			WITH candidate AS (
				SELECT
					uj.id,
					m.data_length,
					SUM(m.data_length) OVER (
						ORDER BY m.object_id, m.obj_offset, uj.id
					) AS total
				FROM upload_jobs uj
				JOIN metadata m ON m.id = uj.metadata_id
				JOIN objects o ON o.id = m.object_id
				WHERE o.share_name = $1
					AND o.workgroup = $2
					AND m.buffer_id IS NOT NULL
					AND m.upload_id IS NULL
					AND m.data_length < $3::BIGINT
					AND uj.parked_at IS NULL
			),
			cutoff AS (
				SELECT c.id
				FROM candidate c
				WHERE c.total - c.data_length < $3::BIGINT
			),
			locked AS (
				SELECT
					uj.id,
					uj.upload_id,
					uj.metadata_id,
					COALESCE(u.created_at, uj.created_at) AS created_at,
					m.object_id,
					m.buffer_id,
					m.obj_offset,
					m.data_offset,
					m.data_length
				FROM upload_jobs uj
				JOIN cutoff c ON c.id = uj.id
				LEFT JOIN uploads u ON u.id = uj.upload_id
				JOIN metadata m ON m.id = uj.metadata_id
				WHERE m.buffer_id IS NOT NULL
					AND m.upload_id IS NULL
					AND m.data_length < $3::BIGINT
					AND uj.parked_at IS NULL
				FOR UPDATE OF uj SKIP LOCKED
			),
			running AS (
				SELECT
					l.*,
					SUM(l.data_length) OVER (
						ORDER BY l.object_id, l.obj_offset, l.id
					) AS total
				FROM locked l
			),
			available AS (
				SELECT
					COALESCE(SUM(data_length), 0) AS total,
					MIN(created_at) AS oldest
				FROM locked
			),
			picked AS (
				SELECT r.*
				FROM running r
				CROSS JOIN available a
				WHERE r.total - r.data_length < $3::BIGINT
					AND (
						a.total >= $3::BIGINT
						OR (
							$4::DOUBLE PRECISION > 0
							AND a.oldest <= NOW() - MAKE_INTERVAL(secs => $4::DOUBLE PRECISION)
						)
					)
			),
			-- Data-modifying CTEs always run to completion, so the claimed
			-- entries leave the queue whether or not this is read below.
			deleted AS (
				DELETE FROM upload_jobs uj
				USING picked p
				WHERE uj.id = p.id
				RETURNING uj.id
			)
			SELECT
				p.id,
				COALESCE(p.upload_id, 0),
				p.metadata_id,
				p.object_id,
				p.buffer_id,
				p.obj_offset,
				p.data_offset,
				p.data_length,
				SUBSTRING(b.data FROM p.data_offset::INT + 1 FOR p.data_length::INT)
			FROM picked p
			JOIN buffers b ON b.id = p.buffer_id
			ORDER BY p.object_id, p.obj_offset, p.id
		`

		rows, err := tx.Query(ctx, query, share, workgroup, int64(slabSize), maxAge.Seconds())
		if err != nil {
			return fmt.Errorf("failed to claim packed slab: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var job UploadJob
			if err := rows.Scan(
				&job.ID,
				&job.UploadID,
				&job.MetadataID,
				&job.ObjectID,
				&job.BufferID,
				&job.ObjOffset,
				&job.DataOffset,
				&job.DataLength,
				&job.Data,
			); err != nil {
				return fmt.Errorf("failed to scan packed slab item: %w", err)
			}
			if uint64(len(job.Data)) != job.DataLength {
				return fmt.Errorf("buffer slice out of bounds: offset %d, length %d, slice size %d", job.DataOffset, job.DataLength, len(job.Data))
			}
			jobs = append(jobs, job)
		}

		if err := rows.Err(); err != nil {
			return fmt.Errorf("failed to iterate packed slab items: %w", err)
		}

		if len(jobs) == 0 {
			return ErrNoUploadJobs
		}
		return nil
	})

	if err != nil {
		return nil, err
	}
	return
}

// CleanupUploadJobs removes upload jobs whose metadata no longer references a buffer,
// e.g. after a requeued job was completed by another worker.
func (db *Database) CleanupUploadJobs() error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			DELETE FROM upload_jobs uj
			WHERE NOT EXISTS (
				SELECT 1
				FROM metadata m
				JOIN buffers b ON b.id = m.buffer_id
				WHERE m.id = uj.metadata_id
			)
		`

		if _, err := tx.Exec(ctx, query); err != nil {
			return fmt.Errorf("failed to clean up stale upload jobs: %w", err)
		}
		return nil
	})
}

// BufferedBytes returns how much data of the given share and workgroup is
// waiting in the database to be uploaded, whether it is queued or claimed.
func (db *Database) BufferedBytes(share string, workgroup int) (bytes uint64, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT COALESCE(SUM(m.data_length), 0)
			FROM metadata m
			JOIN objects o ON o.id = m.object_id
			WHERE o.share_name = $1
				AND o.workgroup = $2
				AND m.buffer_id IS NOT NULL
		`

		var total int64
		if err := tx.QueryRow(ctx, query, share, workgroup).Scan(&total); err != nil {
			return fmt.Errorf("failed to measure the buffered data: %w", err)
		}
		bytes = uint64(total)
		return nil
	})
	return
}

// VersionsBytes returns how much data the kept versions of the share and
// workgroup's files hold, which stays pinned until they are purged.
func (db *Database) VersionsBytes(share string, workgroup int) (bytes uint64, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT COALESCE(SUM(o.size), 0)
			FROM versions v
			JOIN objects o ON o.id = v.object_id
			WHERE o.share_name = $1
				AND o.workgroup = $2
		`
		var total int64
		if err := tx.QueryRow(ctx, query, share, workgroup).Scan(&total); err != nil {
			return fmt.Errorf("failed to measure the versions: %w", err)
		}
		bytes = uint64(total)
		return nil
	})
	return
}

// ParkedFile is a file with a piece the indexer refused, and who wrote it.
type ParkedFile struct {
	Path  string
	Size  uint64
	Owner Account
}

// ParkUploadJobs puts the claimed jobs back in the queue as parked, out of the
// claims' reach, and returns the files that had no parked piece before.
func (db *Database) ParkUploadJobs(jobs []UploadJob) (fresh []ParkedFile, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		ids := make([]uint64, 0, len(jobs))
		for _, job := range jobs {
			ids = append(ids, job.MetadataID)
		}
		const before = `
			SELECT DISTINCT o.id
			FROM metadata m
			JOIN objects o ON o.id = m.object_id
			WHERE m.id = ANY($1)
				AND NOT EXISTS (
					SELECT 1 FROM metadata pm
					JOIN upload_jobs puj ON puj.metadata_id = pm.id
					WHERE pm.object_id = o.id AND puj.parked_at IS NOT NULL
				)
		`
		rows, err := tx.Query(ctx, before, ids)
		if err != nil {
			return fmt.Errorf("failed to find the files being parked: %w", err)
		}
		objects, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return fmt.Errorf("failed to find the files being parked: %w", err)
		}

		const park = `
			INSERT INTO upload_jobs (upload_id, metadata_id, parked_at)
			SELECT NULLIF($1, 0::BIGINT), m.id, NOW()
			FROM metadata m
			WHERE m.id = $2
			ON CONFLICT (metadata_id) DO UPDATE SET parked_at = NOW()
		`
		for _, job := range jobs {
			if _, err := tx.Exec(ctx, park, job.UploadID, job.MetadataID); err != nil {
				return fmt.Errorf("failed to park the upload job: %w", err)
			}
		}

		const owners = `
			SELECT o.full_path, o.size, a.account_name, w.uuid
			FROM objects o
			JOIN accounts a ON a.id = o.account
			JOIN workgroups w ON w.id = o.workgroup
			WHERE o.id = ANY($1)
			ORDER BY o.full_path
		`
		rows, err = tx.Query(ctx, owners, objects)
		if err != nil {
			return fmt.Errorf("failed to find the owners of the parked files: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var f ParkedFile
			var u uuid.UUID
			if err := rows.Scan(&f.Path, &f.Size, &f.Owner.Username, &u); err != nil {
				return fmt.Errorf("failed to scan a parked file: %w", err)
			}
			f.Owner.Workgroup = u.String()
			fresh = append(fresh, f)
		}
		return rows.Err()
	})
	return
}

// UnparkUploadJobs puts the parked jobs of the share and workgroup back within
// the claims' reach, and returns how many there were.
func (db *Database) UnparkUploadJobs(share string, workgroup int) (n int, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			UPDATE upload_jobs uj
			SET parked_at = NULL
			FROM metadata m
			JOIN objects o ON o.id = m.object_id
			WHERE uj.metadata_id = m.id
				AND uj.parked_at IS NOT NULL
				AND o.share_name = $1
				AND o.workgroup = $2
		`
		tag, err := tx.Exec(ctx, query, share, workgroup)
		if err != nil {
			return fmt.Errorf("failed to unpark the upload jobs: %w", err)
		}
		n = int(tag.RowsAffected())
		return nil
	})
	return
}

// ParkedBytes returns how much data of the share and workgroup waits parked,
// which the indexer refused for want of room.
func (db *Database) ParkedBytes(share string, workgroup int) (bytes uint64, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT COALESCE(SUM(m.data_length), 0)
			FROM upload_jobs uj
			JOIN metadata m ON m.id = uj.metadata_id
			JOIN objects o ON o.id = m.object_id
			WHERE uj.parked_at IS NOT NULL
				AND o.share_name = $1
				AND o.workgroup = $2
		`

		var total int64
		if err := tx.QueryRow(ctx, query, share, workgroup).Scan(&total); err != nil {
			return fmt.Errorf("failed to measure the parked data: %w", err)
		}
		bytes = uint64(total)
		return nil
	})
	return
}

// BufferUsage returns how much data all shares keep buffered on its way up, the
// parked pieces left out since nothing drains them, and how much disk the
// buffers table takes, which also counts dead rows not yet vacuumed.
func (db *Database) BufferUsage() (buffered, onDisk uint64, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT GREATEST(COALESCE(SUM(octet_length(data)), 0) - (
				SELECT COALESCE(SUM(m.data_length), 0)
				FROM upload_jobs uj JOIN metadata m ON m.id = uj.metadata_id
				WHERE uj.parked_at IS NOT NULL AND m.buffer_id IS NOT NULL
			), 0), pg_total_relation_size('buffers')
			FROM buffers
		`

		var b, d int64
		if err := tx.QueryRow(ctx, query).Scan(&b, &d); err != nil {
			return fmt.Errorf("failed to measure the buffers: %w", err)
		}
		buffered, onDisk = uint64(b), uint64(d)
		return nil
	})
	return
}

// StrandedPieces returns the metadata entries of the given share and
// workgroup that reference a buffer but have no entry in the upload queue.
// This is what a claim leaves behind when the process stops between claiming
// and completing: nothing would ever pick the piece up again on its own. It
// is also, briefly, the state of a claim that is still being worked on, so it
// is up to the caller to tell the two apart.
func (db *Database) StrandedPieces(share string, workgroup int) (ids []uint64, err error) {
	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			SELECT m.id
			FROM metadata m
			JOIN objects o ON o.id = m.object_id
			WHERE o.share_name = $1
				AND o.workgroup = $2
				AND m.buffer_id IS NOT NULL
				AND NOT EXISTS (
					SELECT 1
					FROM upload_jobs uj
					WHERE uj.metadata_id = m.id
				)
		`

		rows, err := tx.Query(ctx, query, share, workgroup)
		if err != nil {
			return fmt.Errorf("failed to list stranded pieces: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var id uint64
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("failed to scan metadata ID: %w", err)
			}
			ids = append(ids, id)
		}

		if err := rows.Err(); err != nil {
			return fmt.Errorf("failed to iterate stranded pieces: %w", err)
		}
		return nil
	})

	if err != nil {
		return nil, err
	}
	return
}

// RequeueStrandedPieces puts the given metadata entries back in the upload
// queue, so that their pieces are claimed again. An entry that no longer
// references a buffer, or that is back in the queue already, is skipped.
func (db *Database) RequeueStrandedPieces(ids []uint64) error {
	if len(ids) == 0 {
		return nil
	}

	arr := make([]int64, len(ids))
	for i, id := range ids {
		arr[i] = int64(id)
	}

	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		// A finalized piece has had its upload ID cleared from the metadata,
		// and is requeued without one: what it was uploaded under is no longer
		// recorded anywhere, so the entry carries its own age from here on.
		const query = `
			INSERT INTO upload_jobs (upload_id, metadata_id)
			SELECT m.upload_id, m.id
			FROM metadata m
			WHERE m.id = ANY($1::BIGINT[])
				AND m.buffer_id IS NOT NULL
			ON CONFLICT (metadata_id) DO NOTHING
		`

		if _, err := tx.Exec(ctx, query, arr); err != nil {
			return fmt.Errorf("failed to requeue stranded pieces: %w", err)
		}
		return nil
	})
}

// CompleteUploadJob marks the given upload job as completed by associating the provided slab key
// with the corresponding metadata entry and removing the buffer if it is no longer referenced.
func (db *Database) CompleteUploadJob(metadataID uint64, bufferID uint64, slabKey types.Hash256) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const updateQuery = `
			UPDATE metadata
			SET
				slab_key = $3,
				buffer_id = NULL,
				upload_id = NULL
			WHERE id = $1
				AND buffer_id = $2
			RETURNING data_length
		`

		var length int64
		err := tx.QueryRow(ctx, updateQuery, metadataID, bufferID, slabKey[:]).Scan(&length)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("failed to update metadata: %w", err)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			var (
				currentBid  *uint64
				currentSlab []byte
			)

			const checkQuery = `
				SELECT buffer_id, slab_key
				FROM metadata
				WHERE id = $1
			`

			err := tx.QueryRow(ctx, checkQuery, metadataID).Scan(&currentBid, &currentSlab)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrNotFound
				}
				return fmt.Errorf("failed to verify metadata state: %w", err)
			}

			if currentBid == nil && len(currentSlab) == len(slabKey) {
				var existing types.Hash256
				copy(existing[:], currentSlab)
				if existing == slabKey {
					return nil
				}
				return fmt.Errorf("metadata %d already completed with different slab key", metadataID)
			}

			return ErrNotFound
		}

		const deleteQuery = `
			DELETE FROM buffers b
			WHERE b.id = $1
				AND NOT EXISTS (
					SELECT 1
					FROM metadata m
					WHERE m.buffer_id = b.id
				)
		`

		if _, err := tx.Exec(ctx, deleteQuery, bufferID); err != nil {
			return fmt.Errorf("failed to delete orphaned buffer: %w", err)
		}

		return nil
	})
}

// packedItemDone reports whether the metadata entry has already been completed
// with the given slab key, which is the case when a batch is retried after it
// had partly gone through. An entry that has disappeared is reported as not
// done, so that a slab none of whose items survived can be unpinned.
func packedItemDone(ctx context.Context, tx pgx.Tx, metadataID uint64, slabKey types.Hash256) (bool, error) {
	const query = `
		SELECT buffer_id, slab_key
		FROM metadata
		WHERE id = $1
	`

	var (
		bid *uint64
		raw []byte
	)

	if err := tx.QueryRow(ctx, query, metadataID).Scan(&bid, &raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("failed to verify metadata state: %w", err)
	}

	if bid != nil {
		return false, fmt.Errorf("metadata %d references an unexpected buffer", metadataID)
	}
	if len(raw) != len(slabKey) {
		return false, fmt.Errorf("invalid slab key length: %d", len(raw))
	}

	var existing types.Hash256
	copy(existing[:], raw)
	if existing != slabKey {
		return false, fmt.Errorf("metadata %d already completed with different slab key", metadataID)
	}

	return true, nil
}

// splitPackedItem moves the part of the item's buffer that did not fit into the
// slab into a buffer of its own and queues it, so that it becomes the head of
// the next packed slab. The remainder is copied inside the database, which
// keeps the bytes that did make it into the slab from lingering there.
func splitPackedItem(ctx context.Context, tx pgx.Tx, job UploadJob, taken uint64) error {
	// The entry stays free of an upload ID: only buffers of finalized
	// uploads are packed, and the remainder of one is no different.
	const query = `
		WITH remainder AS (
			INSERT INTO buffers (share_name, data)
			SELECT
				b.share_name,
				SUBSTRING(b.data FROM $2::INT + 1 FOR $3::INT)
			FROM buffers b
			WHERE b.id = $1
			RETURNING id
		),
		entry AS (
			INSERT INTO metadata (
				object_id,
				obj_offset,
				buffer_id,
				data_offset,
				data_length
			)
			SELECT $4, $5, r.id, 0, $3
			FROM remainder r
			RETURNING id
		)
		INSERT INTO upload_jobs (upload_id, metadata_id)
		SELECT NULLIF($6, 0::BIGINT), e.id
		FROM entry e
	`

	rest := job.DataLength - taken
	tag, err := tx.Exec(
		ctx,
		query,
		job.BufferID,
		int64(job.DataOffset+taken),
		int64(rest),
		job.ObjectID,
		int64(job.ObjOffset+taken),
		job.UploadID,
	)
	if err != nil {
		return fmt.Errorf("failed to split buffer %d: %w", job.BufferID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("failed to split buffer %d: buffer is gone", job.BufferID)
	}

	return nil
}

// CompletePackedSlab marks a batch of buffers as uploaded under the given slab
// key. The items are laid out in the slab in the order in which they are
// passed, each one at the offset that follows the previous one.
//
// The data of the last item may have been trimmed by the caller to what fitted
// into the slab, in which case the remainder is moved into a buffer of its own
// and queued for the next packed slab.
//
// Items whose metadata has meanwhile disappeared, e.g. because the file was
// deleted while the slab was being uploaded, are skipped. ErrNotFound is only
// returned when nothing of the batch is left, which is the one case where the
// caller may unpin the slab it has just uploaded.
func (db *Database) CompletePackedSlab(jobs []UploadJob, slabKey types.Hash256) error {
	if len(jobs) == 0 {
		return errors.New("cannot complete an empty packed slab")
	}

	for i, job := range jobs {
		taken := uint64(len(job.Data))
		if taken == 0 || taken > job.DataLength {
			return fmt.Errorf("item %d takes %d of %d buffered bytes", i, taken, job.DataLength)
		}
		if taken < job.DataLength && i != len(jobs)-1 {
			return fmt.Errorf("item %d is split, but only the last item of a packed slab may be", i)
		}
	}

	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		var completed, offset uint64
		for _, job := range jobs {
			taken := uint64(len(job.Data))

			// The length only changes for a split item, for which it
			// shrinks to the part that made it into the slab.
			const updateQuery = `
				UPDATE metadata
				SET
					slab_key = $3,
					data_offset = $4,
					data_length = $5,
					buffer_id = NULL,
					upload_id = NULL
				WHERE id = $1
					AND buffer_id = $2
			`

			tag, err := tx.Exec(ctx, updateQuery, job.MetadataID, job.BufferID, slabKey[:], int64(offset), int64(taken))
			if err != nil {
				return fmt.Errorf("failed to update metadata: %w", err)
			}

			offset += taken

			if tag.RowsAffected() == 0 {
				// Either the entry is gone or this batch has already been
				// completed, in which case its remainder was queued then.
				done, err := packedItemDone(ctx, tx, job.MetadataID, slabKey)
				if err != nil {
					return err
				}
				if done {
					completed++
				}
				continue
			}

			completed++

			if taken < job.DataLength {
				if err := splitPackedItem(ctx, tx, job, taken); err != nil {
					return err
				}
			}

			const deleteQuery = `
				DELETE FROM buffers b
				WHERE b.id = $1
					AND NOT EXISTS (
						SELECT 1
						FROM metadata m
						WHERE m.buffer_id = b.id
					)
			`

			if _, err := tx.Exec(ctx, deleteQuery, job.BufferID); err != nil {
				return fmt.Errorf("failed to delete orphaned buffer: %w", err)
			}
		}

		if completed == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// RequeueUploadJob re-adds the given upload job to the queue for retrying. An
// upload ID of zero requeues the piece without one, as it was claimed. A piece
// whose file was deleted in the meantime is gone with it and is left alone.
func (db *Database) RequeueUploadJob(uploadID, metadataID uint64) error {
	return db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			INSERT INTO upload_jobs (upload_id, metadata_id)
			SELECT NULLIF($1, 0::BIGINT), m.id
			FROM metadata m
			WHERE m.id = $2
			ON CONFLICT (metadata_id) DO NOTHING
		`

		_, err := tx.Exec(ctx, query, uploadID, metadataID)
		if err != nil {
			return fmt.Errorf("failed to requeue upload job: %w", err)
		}
		return nil
	})
}

// FinalizeUpload finalizes the upload by making the associated object visible.
// A file that was there under the name is replaced, and the slabs only it
// referenced are returned, staged for the caller to unpin.
func (db *Database) FinalizeUpload(uploadID string) (slabs []types.Hash256, err error) {
	return db.finalizeUpload(uploadID, false)
}

// finalizeUpload is FinalizeUpload; a deliberate replacement, such as a
// restore, keeps the file it replaces whatever editing session is under way.
func (db *Database) finalizeUpload(uploadID string, deliberate bool) (slabs []types.Hash256, err error) {
	id, err := hex.DecodeString(uploadID)
	if err != nil {
		return nil, err
	}

	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		var uid, soid uint64
		var share, path string
		var aid uint64
		var workgroup int
		const lookup = `
			SELECT u.id, u.object_id, o.share_name, o.full_path, o.account, o.workgroup
			FROM uploads u
			JOIN objects o ON o.id = u.object_id
			WHERE u.upload_id = $1
				AND o.temporary = TRUE
		`

		if err := tx.QueryRow(ctx, lookup, id).Scan(&uid, &soid, &share, &path, &aid, &workgroup); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("failed to lookup upload: %w", err)
		}

		var ok bool
		const validate = `
			SELECT NOT EXISTS (
				SELECT 1
				FROM metadata
				WHERE object_id = $1
					AND (
						(slab_key IS NULL AND buffer_id IS NULL)
						OR
						(slab_key IS NOT NULL AND buffer_id IS NOT NULL)
					)
			)
		`

		if err := tx.QueryRow(ctx, validate, soid).Scan(&ok); err != nil {
			return fmt.Errorf("failed to validate metadata state: %w", err)
		}
		if !ok {
			return errors.New("cannot finalize upload: invalid metadata state")
		}

		var oid uint64
		const findVisible = `
			SELECT id
			FROM objects
			WHERE share_name = $1
				AND full_path = $2
				AND temporary = FALSE
		`

		err = tx.QueryRow(ctx, findVisible, share, path).Scan(&oid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("failed to find visible object: %w", err)
		}

		finalOid := soid

		if errors.Is(err, pgx.ErrNoRows) {
			const makeVisible = `
				UPDATE objects o
				SET
					temporary = FALSE,
					modified_at = NOW(),
					size = COALESCE((
						SELECT SUM(data_length)
						FROM metadata
						WHERE object_id = o.id
					), 0)
				WHERE o.id = $1
			`

			tag, err := tx.Exec(ctx, makeVisible, soid)
			if err != nil {
				return fmt.Errorf("failed to make object visible: %w", err)
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}
		} else {
			// The file being replaced is kept as a version where the policy says,
			// and gives up its storage otherwise.
			var bids []uint64
			var keys [][]byte
			keep, err := db.keepsReplaced(ctx, tx, share, path, []int64{int64(oid)}, aid, deliberate)
			if err != nil {
				return err
			}
			if keep {
				if err := keepVersion(ctx, tx, oid, aid); err != nil {
					return err
				}
			} else {
				const collectReplaced = `
					SELECT DISTINCT m.buffer_id, m.slab_key
					FROM metadata m
					WHERE m.object_id = $1
				`

				rows, err := tx.Query(ctx, collectReplaced, oid)
				if err != nil {
					return fmt.Errorf("failed to collect the storage of the replaced file: %w", err)
				}
				if bids, keys, err = collectStorage(rows); err != nil {
					return err
				}

				const deleteVisible = `
					DELETE FROM metadata
					WHERE object_id = $1
				`

				if _, err := tx.Exec(ctx, deleteVisible, oid); err != nil {
					return fmt.Errorf("failed to delete old metadata: %w", err)
				}
			}

			const moveMetadata = `
				UPDATE metadata
				SET object_id = $1
				WHERE object_id = $2
			`

			if _, err := tx.Exec(ctx, moveMetadata, oid, soid); err != nil {
				return fmt.Errorf("failed to move metadata: %w", err)
			}

			// The upload has to follow its metadata onto the visible object.
			// Deleting the temporary object below would otherwise cascade into
			// the uploads entry, taking the metadata that was just moved and any
			// pending upload job with it.
			const moveUpload = `
				UPDATE uploads
				SET object_id = $1
				WHERE id = $2
			`

			if _, err := tx.Exec(ctx, moveUpload, oid, uid); err != nil {
				return fmt.Errorf("failed to move upload: %w", err)
			}

			const updateVisible = `
				UPDATE objects
				SET
					account = $2,
					modified_at = NOW(),
					restored_from = NULL,
					size = COALESCE((
						SELECT SUM(data_length)
						FROM metadata
						WHERE object_id = $1
					), 0)
				WHERE id = $1
			`

			tag, err := tx.Exec(ctx, updateVisible, oid, aid)
			if err != nil {
				return fmt.Errorf("failed to update visible object: %w", err)
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}

			const deleteTemporary = `
				DELETE FROM objects
				WHERE id = $1
			`

			tag, err = tx.Exec(ctx, deleteTemporary, soid)
			if err != nil {
				return fmt.Errorf("failed to delete temporary object: %w", err)
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}

			for _, bid := range bids {
				if _, err := tx.Exec(ctx, `
					DELETE FROM buffers b
					WHERE b.id = $1
						AND NOT EXISTS (
							SELECT 1
							FROM metadata m
							WHERE m.buffer_id = b.id
						)
				`, bid); err != nil {
					return fmt.Errorf("failed to delete orphaned buffer: %w", err)
				}
			}

			// The new metadata is in place, so a slab the new file shares with
			// the old one is still referenced and stays pinned.
			if slabs, err = unreferencedSlabs(ctx, tx, share, workgroup, keys); err != nil {
				return err
			}
			if keep {
				if slabs, err = db.pruneVersions(ctx, tx, share, path); err != nil {
					return err
				}
			}

			finalOid = oid
		}

		const clearUploadID = `
			UPDATE metadata
			SET upload_id = NULL
			WHERE object_id = $1
				AND upload_id = $2
		`

		if _, err := tx.Exec(ctx, clearUploadID, finalOid, uid); err != nil {
			return fmt.Errorf("failed to clear upload ID from metadata: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return slabs, nil
}

// GetMetadata retrieves the metadata of the file at the specified path that
// intersects the given range. The returned slab slices are clipped to the range,
// so that only the requested part of any buffered slab data is fetched from the
// database.
func (db *Database) GetMetadata(acc Account, share, path string, offset, length uint64) (slabs []SlabSlice, err error) {
	path = normalizePath(path)

	err = db.txn(func(ctx context.Context, tx pgx.Tx) error {
		const query = `
			WITH caller AS (
				SELECT id, workgroup
				FROM accounts
				WHERE id = $3
			),
			target AS (
				SELECT o.id
				FROM objects o
				JOIN accounts owner ON owner.id = o.account
				LEFT JOIN directories od
					ON od.share_name = o.share_name
					AND od.id = o.directory_id
				CROSS JOIN caller c
				WHERE o.share_name = $1
					AND o.full_path = $2
					AND o.temporary = FALSE
					AND (
						o.account = c.id
						OR (
							od.private = FALSE
							AND (owner.workgroup = c.workgroup OR owner.workgroup = anonymous_workgroup())
						)
						OR granted_level(o.share_name, c.workgroup, o.full_path) >= 0
						OR owns_ancestor(o.share_name, c.id, o.full_path)
					)
			),
		` + clippedMetadata

		rows, err := tx.Query(ctx, query, share, path, acc.ID, int64(offset), int64(length))
		if err != nil {
			return fmt.Errorf("failed to query object metadata: %v", err)
		}
		slabs, err = scanSlabSlices(rows)
		return err
	})

	return
}

// clippedMetadata completes a query whose target CTE names one object: the
// metadata of it within the range $4, $5, clipped to the range.
const clippedMetadata = `
	clipped AS (
		SELECT
			m.slab_key,
			m.buffer_id,
			GREATEST(m.obj_offset, $4::BIGINT) AS obj_offset,
			m.data_offset + GREATEST(m.obj_offset, $4::BIGINT) - m.obj_offset AS data_offset,
			LEAST(m.obj_offset + m.data_length, $4::BIGINT + $5::BIGINT) - GREATEST(m.obj_offset, $4::BIGINT) AS data_length
		FROM metadata m
		JOIN target t ON t.id = m.object_id
		WHERE m.obj_offset < $4::BIGINT + $5::BIGINT
			AND m.obj_offset + m.data_length > $4::BIGINT
	)
	SELECT
		c.obj_offset,
		c.slab_key,
		c.data_offset,
		c.data_length,
		SUBSTRING(b.data FROM c.data_offset::INT + 1 FOR c.data_length::INT)
	FROM clipped c
	LEFT JOIN buffers b ON b.id = c.buffer_id
	ORDER BY c.obj_offset
`

// scanSlabSlices reads the rows of a clipped metadata query, ErrNotFound where
// there are none.
func scanSlabSlices(rows pgx.Rows) (slabs []SlabSlice, err error) {
	defer rows.Close()

	for rows.Next() {
		var (
			objOffset  uint64
			slabKey    []byte
			dataOffset uint64
			dataLength uint64
			chunk      []byte
		)

		if err := rows.Scan(&objOffset, &slabKey, &dataOffset, &dataLength, &chunk); err != nil {
			return nil, fmt.Errorf("failed to scan object metadata: %v", err)
		}

		if slabKey == nil {
			slabs = append(slabs, SlabSlice{
				Offset: dataOffset,
				Length: dataLength,
				At:     objOffset,
				Data:   chunk,
			})
			continue
		}

		if len(slabKey) != 32 {
			return nil, fmt.Errorf("invalid key length: %d", len(slabKey))
		}

		var key types.Hash256
		copy(key[:], slabKey)
		slabs = append(slabs, SlabSlice{
			Key:    key,
			Offset: dataOffset,
			Length: dataLength,
			At:     objOffset,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed while reading object metadata: %v", err)
	}
	if len(slabs) == 0 {
		return nil, ErrNotFound
	}
	return slabs, nil
}
