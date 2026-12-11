// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// creative_asset_repo.go has no source-text test and cannot get a meaningful one: every statement
// it runs carries behaviour no string assertion can reach — the SELECT ... FOR UPDATE that locks
// the parent brief and orders this write against ArchiveBrief, the guarded insert's parent-brief
// gate, the ON CONFLICT ... DO UPDATE idempotency no-op, and the (project, brief) scoping on the
// reads. Deliberately described as a SHAPE rather than counted: an earlier version of this comment
// said "two statements", which the FOR UPDATE lock silently falsified. None of these are visible
// in the SQL text the way a bind-argument count is; they are only observable against a real
// database. This file is that database test.
//
// It is in-package (not the external dbtest_test package) for the same reason
// audience_reconcile_live_test.go is: NewCreativeAssetRepo takes the instrumented *Pool wrapper,
// which dbtest.Pool does not hand back — it exposes only the embedded *pgxpool.Pool. Building the
// repo therefore has to happen where *Pool is constructible.

var (
	creativeAssetPoolOnce sync.Once
	creativeAssetPool     *Pool
	creativeAssetPoolErr  error
)

// creativeAssetTestPool mirrors reconcileTestPool: it stands up a migrated *Pool against
// TEST_DATABASE_URL, skipping off CI and failing on CI when the variable is unset (a skipped live
// test reports success, which on a runner that promised a database is a green build for a suite
// that never ran). It cannot import dbtest — dbtest imports this package, so the reverse is an
// import cycle — so it repeats the minimal bootstrap.
func creativeAssetTestPool(t *testing.T) *Pool {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL is empty on a CI runner: this live-database test would skip entirely")
		}
		t.Skip("TEST_DATABASE_URL is not set; skipping the live-database test")
	}

	creativeAssetPoolOnce.Do(func() {
		if err := Migrate(dsn); err != nil {
			creativeAssetPoolErr = err
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		creativeAssetPool, creativeAssetPoolErr = NewPool(ctx, dsn)
	})
	if creativeAssetPoolErr != nil {
		t.Fatalf("live-database harness: %v", creativeAssetPoolErr)
	}
	return creativeAssetPool
}

// creativeAssetUniqueID returns a value no other row in this schema shares, following the same
// name-prefix + crypto/rand-suffix shape as dbtest.UniqueID (the schema is shared across runs and
// never dropped, so a name-only id collides with the previous run's row).
func creativeAssetUniqueID(t *testing.T, suffix string) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("cannot generate a unique id: %v", err)
	}
	return "creative-asset-" + suffix + "-" + hex.EncodeToString(b[:])
}

// insertCreativeAssetTestBrief inserts a parent brief with the given status and returns its id and
// project. status is a parameter because the parent-brief gate is exactly what several cases turn
// on: 'approved' is an active parent an asset may attach to, 'archived' is one it may not.
func insertCreativeAssetTestBrief(ctx context.Context, t *testing.T, pool *Pool, status string) (briefID, projectID string) {
	t.Helper()
	projectID = creativeAssetUniqueID(t, "brief")
	err := pool.QueryRow(ctx, `
		INSERT INTO campaign_briefs (project_id, program_type, event_slug, status)
		VALUES ($1, 'events', $1, $2)
		RETURNING id`, projectID, status).Scan(&briefID)
	if err != nil {
		t.Fatalf("insert %q parent brief: %v", status, err)
	}
	return briefID, projectID
}

// newTestAsset builds an in-memory asset for a (project, brief) with a unique checksum, so two
// distinct assets never collide on the (brief_id, checksum) key by accident. A caller that needs
// a SECOND asset deliberately reusing the same key (the idempotency case) reads it back off the
// returned asset's Checksum field.
func newTestAsset(t *testing.T, projectID, briefID string) *model.CreativeAsset {
	t.Helper()
	imgBytes := []byte("\x89PNG\r\n\x1a\n" + creativeAssetUniqueID(t, "bytes"))
	return &model.CreativeAsset{
		ProjectID: projectID,
		BriefID:   briefID,
		MimeType:  model.MimeTypePNG,
		ByteSize:  int64(len(imgBytes)),
		Checksum:  creativeAssetUniqueID(t, "sum"),
		Bytes:     imgBytes,
		CreatedBy: json.RawMessage(`{"principal":"first-uploader"}`),
	}
}

// TestCreativeAssetRepo_CreateAsset_StoresAndReturnsMetadata covers the happy path: an asset under
// an active same-project brief is stored and its metadata comes back. It also pins the deliberate
// decision that the WRITE does not ship the bytes back (createCreativeAssetQuery scans
// creativeAssetCols, which omits bytes) — the upload endpoint returns metadata only.
func TestCreativeAssetRepo_CreateAsset_StoresAndReturnsMetadata(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	asset := newTestAsset(t, projectID, briefID)

	stored, _, err := repo.CreateAsset(ctx, asset)
	if err != nil {
		t.Fatalf("CreateAsset: %v", err)
	}
	if stored.ID == "" {
		t.Error("stored.ID is empty — the row was not returned")
	}
	if stored.ProjectID != projectID || stored.BriefID != briefID {
		t.Errorf("scope = (%s, %s), want (%s, %s)", stored.ProjectID, stored.BriefID, projectID, briefID)
	}
	if stored.MimeType != asset.MimeType || stored.ByteSize != asset.ByteSize || stored.Checksum != asset.Checksum {
		t.Errorf("metadata mismatch: got mime=%q size=%d sum=%q", stored.MimeType, stored.ByteSize, stored.Checksum)
	}
	if stored.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero — the DEFAULT now() was not returned")
	}
	if stored.Bytes != nil {
		t.Errorf("the write returned %d bytes, want none — creativeAssetCols omits bytes so a write never ships the image back", len(stored.Bytes))
	}
}

// TestCreativeAssetRepo_CreateAsset_StoresByteSizeMatchingPayload pins byte_size to the bytes
// that were actually PERSISTED, not to the value the caller happened to pass in.
//
// This is a different assertion from the metadata check in the happy-path test above, which
// compares stored.ByteSize against asset.ByteSize — both sides of that comparison trace back to
// one in-memory field, so it proves the value round-tripped, not that it describes the image. A
// binding that stored a constant, the wrong argument, or a stale size would still have to be
// read back as itself, and the column exists precisely so callers and metrics can read the size
// WITHOUT loading the multi-megabyte blob: nothing else would ever notice it disagreed with the
// image. So the comparison here has the database compute length(bytes) over the stored row and
// asserts byte_size equals THAT, which is the claim the column actually makes.
func TestCreativeAssetRepo_CreateAsset_StoresByteSizeMatchingPayload(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	asset := newTestAsset(t, projectID, briefID)
	// A payload whose length is not a value the code could produce by accident: not zero, and
	// not equal to any other bound argument's length.
	asset.Bytes = append(asset.Bytes, make([]byte, 512)...)
	asset.ByteSize = int64(len(asset.Bytes))

	stored, _, err := repo.CreateAsset(ctx, asset)
	if err != nil {
		t.Fatalf("CreateAsset: %v", err)
	}

	// The database compares the column against the stored image itself. storedLen is the length
	// of the BYTEA as persisted, so this fails whether byte_size was written as 0, as some other
	// argument, or as a size that simply does not describe these bytes.
	var storedSize, storedLen int64
	if err := pool.QueryRow(ctx,
		`SELECT byte_size, length(bytes) FROM creative_assets WHERE id=$1`, stored.ID).
		Scan(&storedSize, &storedLen); err != nil {
		t.Fatalf("read back byte_size and length(bytes): %v", err)
	}
	if storedSize != storedLen {
		t.Errorf("byte_size = %d but the stored image is %d bytes — the column callers read "+
			"INSTEAD of loading the blob does not describe the blob", storedSize, storedLen)
	}
	if storedLen != int64(len(asset.Bytes)) {
		t.Errorf("stored image is %d bytes, want the %d that were uploaded", storedLen, len(asset.Bytes))
	}
	// And the value handed back to the caller agrees with what is on disk, so a caller that
	// trusts the returned metadata is not reading a different number from the stored one.
	if stored.ByteSize != storedLen {
		t.Errorf("CreateAsset returned byte_size %d, but the stored row holds %d", stored.ByteSize, storedLen)
	}
}

// TestCreativeAssetRepo_CreateAsset_IsIdempotentOnChecksum covers the ON CONFLICT (brief_id,
// checksum) DO UPDATE path: re-uploading the SAME bytes to the SAME brief returns the EXISTING row
// rather than a second copy, and the FIRST uploader's created_by is preserved (the SET is a no-op
// on byte_size precisely so a later re-sender does not re-author the asset). This is the behaviour
// DO NOTHING could not provide — it would suppress RETURNING on the conflict and surface ErrNoRows
// for a duplicate.
func TestCreativeAssetRepo_CreateAsset_IsIdempotentOnChecksum(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	asset := newTestAsset(t, projectID, briefID)

	first, firstCreated, err := repo.CreateAsset(ctx, asset)
	if err != nil {
		t.Fatalf("first CreateAsset: %v", err)
	}
	if !firstCreated {
		t.Error("first CreateAsset reported created=false; the initial upload DID insert the row, " +
			"and reporting otherwise makes the transport answer 200 for a genuine creation")
	}

	// A second upload of the same checksum by a DIFFERENT actor.
	reupload := newTestAsset(t, projectID, briefID)
	reupload.Checksum = asset.Checksum
	reupload.Bytes = asset.Bytes
	reupload.ByteSize = asset.ByteSize
	reupload.CreatedBy = json.RawMessage(`{"principal":"second-uploader"}`)

	second, secondCreated, err := repo.CreateAsset(ctx, reupload)
	if err != nil {
		t.Fatalf("re-upload CreateAsset: %v", err)
	}
	// The flag is the ONLY thing that separates these two outcomes: the returned row is fully
	// populated and identical either way, so without it the transport answers 201 for a retry
	// that created nothing.
	if secondCreated {
		t.Error("re-upload reported created=true, but the ON CONFLICT path returned the EXISTING " +
			"row and inserted nothing; a client retrying would be told it created a resource")
	}
	if second.ID != first.ID {
		t.Errorf("re-upload returned a new id %s, want the existing %s — the upload was not idempotent", second.ID, first.ID)
	}

	// Exactly one row exists for this (brief, checksum).
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM creative_assets WHERE brief_id=$1 AND checksum=$2`, briefID, asset.Checksum).
		Scan(&n); err != nil {
		t.Fatalf("count assets: %v", err)
	}
	if n != 1 {
		t.Errorf("row count = %d, want 1 — a duplicate was stored", n)
	}

	// The first uploader's authorship survives: a re-send does not re-author.
	var createdBy []byte
	if err := pool.QueryRow(ctx, `SELECT created_by FROM creative_assets WHERE id=$1`, first.ID).Scan(&createdBy); err != nil {
		t.Fatalf("read back created_by: %v", err)
	}
	if !bytes.Contains(createdBy, []byte("first-uploader")) {
		t.Errorf("created_by = %s, want the first uploader preserved — a re-send must not re-author the asset", createdBy)
	}
}

// TestCreativeAssetRepo_CreateAsset_RejectsInactiveOrForeignBrief covers the three ways the
// parent-brief gate must refuse an insert, all mapped to ErrNotFound so none reveals whether a
// brief the caller cannot see exists: no such brief, an archived brief, and a brief owned by a
// different project. Each asserts nothing was stored (via assertNothingStored), because returning
// ErrNotFound is not the same claim as storing no row — a gate could do the wrong one of the two.
func TestCreativeAssetRepo_CreateAsset_RejectsInactiveOrForeignBrief(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	// assertNothingStored proves the gate refused the write, not merely that it returned an
	// error: a bug that both stored a row AND returned ErrNotFound would pass the error check
	// alone. Every subtest below asserts it, so the comment's "nothing was stored" promise holds
	// for all three refusal paths, not just the archived one.
	assertNothingStored := func(t *testing.T, briefID string) {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM creative_assets WHERE brief_id=$1`, briefID).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		if n != 0 {
			t.Errorf("row count = %d, want 0 — the gate returned ErrNotFound but stored a row anyway", n)
		}
	}

	t.Run("absent brief", func(t *testing.T) {
		// A well-formed brief id that names nothing. The INSERT ... SELECT finds no active parent,
		// so nothing is inserted and RETURNING is empty → ErrNotFound (no FK violation, because
		// nothing was inserted).
		briefID := "00000000-0000-4000-8000-000000000000"
		asset := newTestAsset(t, creativeAssetUniqueID(t, "proj"), briefID)
		_, _, err := repo.CreateAsset(ctx, asset)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
		assertNothingStored(t, briefID)
	})

	t.Run("archived brief", func(t *testing.T) {
		briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "archived")
		asset := newTestAsset(t, projectID, briefID)
		_, _, err := repo.CreateAsset(ctx, asset)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound — an archived brief must not accrue assets", err)
		}
		assertNothingStored(t, briefID)
	})

	t.Run("brief owned by another project", func(t *testing.T) {
		briefID, _ := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		// Same (existing, active) brief, but a caller scoped to a DIFFERENT project. The FK would
		// accept it — the brief exists — but the WHERE project_id gate must not. This is a tenant
		// boundary, so it is the most important of the three to prove stored NOTHING, not just to
		// prove it returned an error.
		asset := newTestAsset(t, creativeAssetUniqueID(t, "other-proj"), briefID)
		_, _, err := repo.CreateAsset(ctx, asset)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound — a caller must not attach an asset to another project's brief", err)
		}
		assertNothingStored(t, briefID)
	})
}

// TestCreativeAssetRepo_CreateAsset_AcceptsDraftBrief pins the deliberate choice of ACTIVE
// (not APPROVED) as the parent predicate.
//
// Every other successful case in this file uses an 'approved' brief, so the predicate could be
// narrowed to status = 'approved' without failing any of them — and that narrowing would break
// the actual product behaviour: uploading a creative is part of COMPOSING a brief, which happens
// BEFORE approval. (Campaign creation gates on approval; asset upload deliberately does not.)
// A guard no test reaches is not a guard, so this drives the state that distinguishes the two.
func TestCreativeAssetRepo_CreateAsset_AcceptsDraftBrief(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "draft")
	asset := newTestAsset(t, projectID, briefID)

	stored, _, err := repo.CreateAsset(ctx, asset)
	if err != nil {
		t.Fatalf("CreateAsset under a DRAFT brief: %v — an asset must be storable while the "+
			"brief is still being composed; the parent predicate is ACTIVE, not APPROVED", err)
	}
	// And it reads back, so the same predicate is proven on both statements rather than only
	// on the write.
	if _, err := repo.GetAsset(ctx, projectID, briefID, stored.ID); err != nil {
		t.Fatalf("GetAsset under a DRAFT brief: %v", err)
	}
}

// TestCreativeAssets_MimeTypeCheckRejectsUnsupported pins the database's MIME allow-list.
// Every other insert in this file uses image/png, so removing or widening the CHECK would leave
// the suite green. Both sides are asserted: an unsupported type is refused, and the OTHER
// permitted type is accepted — a CHECK narrowed to just 'image/png' is as wrong as one dropped.
func TestCreativeAssets_MimeTypeCheckRejectsUnsupported(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")

	insert := func(mime string) error {
		_, err := pool.Exec(ctx, `
			INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes)
			VALUES ($1, $2, $3, 4, $4, '\x89504e47'::bytea)`,
			projectID, briefID, mime, creativeAssetUniqueID(t, "sum"))
		return err
	}

	// A plausible image type that is NOT in the allow-list — the case that matters, since the
	// list is an allow-list rather than a rejection of obvious junk.
	err := insert("image/gif")
	if err == nil {
		t.Fatal("mime_type 'image/gif' was accepted — the CHECK allow-list is missing or widened")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("err = %v, want a check_violation (SQLSTATE 23514) on mime_type", err)
	}

	// The second PERMITTED type must still be accepted, so the test fails on a CHECK narrowed to
	// image/png alone — which model.MimeTypeJPEG would then contradict.
	if err := insert(model.MimeTypeJPEG); err != nil {
		t.Fatalf("mime_type %q must be accepted — it is one of the two supported formats and "+
			"model.MimeTypeJPEG names it: %v", model.MimeTypeJPEG, err)
	}
}

// TestCreativeAssets_ByteSizeChecksBindSizeToPayload pins the column-level CHECK on byte_size:
// that it EQUALS octet_length(bytes). That single constraint is what refuses a negative value
// too — octet_length() is never negative — which is why the separate CHECK (byte_size >= 0)
// that briefly sat beside it was removed.
//
// The equality is the important one. Callers and metrics read this column INSTEAD of loading the
// blob, so a value that does not describe the image is invisible to every reader that uses the
// column as intended. CreateAsset binds a.ByteSize and a.Bytes as INDEPENDENT parameters —
// nothing in the insert derives one from the other — so the database is the only place the
// relationship can actually be enforced.
//
// Like the FK test, this writes DIRECTLY, to isolate the DATABASE constraint from the
// repository: going through CreateAsset would test whichever values the caller happened to set,
// while a direct insert tests the column. Three cases, because the constraint has three edges:
// negative, mismatched, and the legal zero/empty pair. All three are enforced by the SINGLE
// equality CHECK: a separate CHECK (byte_size >= 0) was removed as redundant, because
// octet_length() is never negative so the equality already implies it — and deleting the >= 0
// clause broke none of these cases, which is what proved it was doing nothing.
func TestCreativeAssets_ByteSizeChecksBindSizeToPayload(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")

	_, err := pool.Exec(ctx, `
		INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes)
		VALUES ($1, $2, 'image/png', -1, $3, '\x89504e47'::bytea)`,
		projectID, briefID, creativeAssetUniqueID(t, "sum"))
	if err == nil {
		t.Fatal("a byte_size of -1 was accepted for a 4-byte image — " +
			"CHECK (byte_size = octet_length(bytes)) is missing")
	}
	// 23514 = check_violation. Asserting the code keeps this from passing on an unrelated error.
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("err = %v, want a check_violation (SQLSTATE 23514) on byte_size", err)
	}

	// A MISMATCH is refused too, which is the case that matters: CreateAsset binds ByteSize and
	// Bytes independently, so a buggy caller or a direct writer can otherwise persist a size that
	// does not describe the blob — and every reader that uses this column as intended (instead of
	// loading the blob) would trust it.
	_, err = pool.Exec(ctx, `
		INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes)
		VALUES ($1, $2, 'image/png', 999, $3, '\x89504e47'::bytea)`,
		projectID, briefID, creativeAssetUniqueID(t, "sum"))
	if err == nil {
		t.Fatal("byte_size = 999 was accepted for a 4-byte image — " +
			"CHECK (byte_size = octet_length(bytes)) is missing")
	}
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("err = %v, want a check_violation (SQLSTATE 23514) on the size/blob equality", err)
	}

	// Zero is legal — an empty payload is a question for the upload endpoint's validation, not
	// something the column itself should refuse. Asserting this keeps the CHECK from being
	// silently tightened to > 0, which would reject a row the repository can legitimately write.
	if _, err := pool.Exec(ctx, `
		INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes)
		VALUES ($1, $2, 'image/png', 0, $3, ''::bytea)`,
		projectID, briefID, creativeAssetUniqueID(t, "sum")); err != nil {
		t.Fatalf("byte_size = 0 must be accepted by the column, got: %v", err)
	}
}

// TestCreativeAssets_ByteSizeUpperBoundIsEnforcedByTheTable pins the 30 MiB per-row ceiling at
// the COLUMN, which is what migration 000029 added and what 000028 deferred to it.
//
// Why the table and not only the handler. internal/service refuses an oversize upload with a
// len() on the decoded slice, but that guards the HTTP path alone: byte_size is caller-supplied
// on the INSERT (createCreativeAssetQuery binds it as $4), so a repository caller, a backfill or
// any future writer reaches the row without passing that check. The dispatcher then assumes a
// tripping asset adds at most 30 MiB (maxVariantAssetBytes in internal/dispatch), an assumption
// nothing below the handler enforced until this constraint existed.
//
// The write BYPASSES the repository deliberately, for the same reason the tenant-FK test does:
// going through CreateAsset would test whichever value the caller set, while a direct insert
// tests the COLUMN. Both edges are asserted, because a bound is only pinned if the test would
// notice it moving in either direction — an off-by-one to `<` would still reject 30 MiB + 1 and
// only the at-the-limit case catches it.
//
// The payload is built with repeat() in SQL rather than shipped from Go: a 30 MiB bytea in a
// bind parameter is a 30 MiB round trip per case, and the CHECK reads the size from the varlena
// header (byteaoctetlen does not detoast), so where the bytes are generated is irrelevant to
// what is under test.
func TestCreativeAssets_ByteSizeUpperBoundIsEnforcedByTheTable(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")

	// maxCreativeStoredBytes in internal/service. Stated as a literal rather than imported: the
	// point of this test is that the DATABASE agrees with that number, and deriving it from the
	// same constant would make the test agree with itself if the constant moved.
	const maxStored = 31457280

	// ONE BYTE OVER must be refused. This is the case that was reachable before 000029.
	_, err := pool.Exec(ctx, `
		INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes)
		VALUES ($1, $2, 'image/png', $4::bigint, $3, repeat('a', $5::int)::bytea)`,
		projectID, briefID, creativeAssetUniqueID(t, "sum"), maxStored+1, maxStored+1)
	if err == nil {
		t.Fatal("a byte_size of 30 MiB + 1 was accepted — CHECK (byte_size <= 31457280) is " +
			"missing, so a writer that bypasses the upload handler can persist an oversize blob")
	}
	// 23514 = check_violation. Asserting the code keeps this from passing on an unrelated error
	// (an FK failure or a bad bind would otherwise read as success here).
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("err = %v, want a check_violation (SQLSTATE 23514) on the byte_size upper bound", err)
	}

	// EXACTLY AT the limit must be accepted. Without this the bound could be tightened to `<`
	// (or to any smaller number) and the over-limit case above would still pass, while the
	// endpoint's own ceiling — which admits exactly 30 MiB — started failing at the database.
	if _, err := pool.Exec(ctx, `
		INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes)
		VALUES ($1, $2, 'image/png', $4::bigint, $3, repeat('a', $5::int)::bytea)`,
		projectID, briefID, creativeAssetUniqueID(t, "sum"), maxStored, maxStored); err != nil {
		t.Fatalf("byte_size = 31457280 (exactly the handler's ceiling) must be accepted, got: %v", err)
	}
}

// TestCreativeAssets_CompositeTenantFKRejectsMismatchedProject pins the DATABASE-level
// parent-tenant constraint, independently of CreateAsset's WHERE EXISTS gate.
//
// The two are not redundant. CreateAsset's gate protects the API path; this FK protects the
// TABLE, from every writer — a worker, a backfill, a migration, a psql session. The row copies
// project_id and GetAsset TRUSTS that copy for tenant scoping, so a row whose project_id names
// a different project than its brief would read out under the wrong tenant. That is exactly the
// hole migration 000007 closed for campaign_audiences, and the reason this table takes a
// composite (brief_id, project_id) FK rather than the brief_id-only form.
//
// The write here deliberately BYPASSES the repository and inserts directly, because going
// through CreateAsset would be refused by its parent-brief guards before reaching the table and
// would prove only that those guards work. Only a direct insert can reach the constraint.
func TestCreativeAssets_CompositeTenantFKRejectsMismatchedProject(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	foreignProject := creativeAssetUniqueID(t, "foreign-proj")

	_, err := pool.Exec(ctx, `
		INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes)
		VALUES ($1, $2, 'image/png', 4, $3, '\x89504e47'::bytea)`,
		foreignProject, briefID, creativeAssetUniqueID(t, "sum"))
	if err == nil {
		t.Fatalf("a direct insert pairing brief %s (project %s) with project_id %q succeeded — "+
			"the composite (brief_id, project_id) FK is missing, so a non-API writer can create "+
			"an asset that GetAsset would serve under the wrong tenant",
			briefID, projectID, foreignProject)
	}
	// 23503 = foreign_key_violation. Asserting the CODE (not merely "some error") keeps the test
	// from passing on an unrelated failure such as a bad column list or a CHECK violation.
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("err = %v, want a foreign_key_violation (SQLSTATE 23503) from the composite parent FK", err)
	}

	// The SAME insert with the brief's own project must succeed, so the test proves the FK is
	// selective rather than that the insert is simply broken.
	if _, err := pool.Exec(ctx, `
		INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes)
		VALUES ($1, $2, 'image/png', 4, $3, '\x89504e47'::bytea)`,
		projectID, briefID, creativeAssetUniqueID(t, "sum")); err != nil {
		t.Fatalf("the matching-project insert must be accepted, got: %v", err)
	}
}

// TestCreativeAssetRepo_GetAsset_ReturnsBytesScopedToTenant covers the dispatch-time read: GetAsset
// returns the stored image WITH its bytes (creativeAssetColsWithBytes), and only to a caller whose
// (project, brief) matches. The scope lives in the WHERE clause, so a mismatch is ErrNotFound and a
// Meta variant can never load a creative owned by another tenant or brief.
func TestCreativeAssetRepo_GetAsset_ReturnsBytesScopedToTenant(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	asset := newTestAsset(t, projectID, briefID)
	stored, _, err := repo.CreateAsset(ctx, asset)
	if err != nil {
		t.Fatalf("CreateAsset: %v", err)
	}

	t.Run("in-scope read returns the bytes", func(t *testing.T) {
		got, err := repo.GetAsset(ctx, projectID, briefID, stored.ID)
		if err != nil {
			t.Fatalf("GetAsset: %v", err)
		}
		if !bytes.Equal(got.Bytes, asset.Bytes) {
			t.Errorf("bytes mismatch: got %d bytes, want %d — the dispatch read must return the image itself", len(got.Bytes), len(asset.Bytes))
		}
		if got.Checksum != asset.Checksum || got.MimeType != asset.MimeType {
			t.Errorf("metadata mismatch: got sum=%q mime=%q", got.Checksum, got.MimeType)
		}
	})

	t.Run("wrong project is ErrNotFound", func(t *testing.T) {
		_, err := repo.GetAsset(ctx, creativeAssetUniqueID(t, "wrong-proj"), briefID, stored.ID)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound — a read outside the caller's project must not resolve", err)
		}
	})

	t.Run("wrong brief is ErrNotFound", func(t *testing.T) {
		otherBriefID, _ := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		_, err := repo.GetAsset(ctx, projectID, otherBriefID, stored.ID)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound — an asset is scoped to its own brief", err)
		}
	})

	t.Run("an archived parent brief makes the asset unreadable", func(t *testing.T) {
		// Archival must apply to the WHOLE nested resource, not half of it. CreateAsset already
		// refuses an archived parent; if GetAsset kept serving the bytes, archival would leave
		// the asset readable while it could no longer be created — the inconsistency GetAudience
		// documents. The asset is created while the brief is active, then the brief is archived
		// underneath it, which is the only ordering that can produce this state.
		//
		// This subtest pins LIFECYCLE VISIBILITY only: an archived brief must refuse
		// its children on every operation, so dropping the EXISTS from getCreativeAssetQuery
		// fails here. It is no longer load-bearing for the INSERT: CreateAsset takes
		// SELECT ... FOR UPDATE on the parent, and
		// TestCreativeAssetRepo_CreateAsset_SerializesAgainstArchival carries that decision.
		// Weakening this read would expose archived assets — its own bug — but would not
		// reopen the archival race.
		liveBriefID, liveProjectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		a := newTestAsset(t, liveProjectID, liveBriefID)
		created, _, err := repo.CreateAsset(ctx, a)
		if err != nil {
			t.Fatalf("CreateAsset under the active brief: %v", err)
		}
		// Readable while the parent is active — so the assertion below pins the ARCHIVAL, not a
		// read that never worked.
		if _, err := repo.GetAsset(ctx, liveProjectID, liveBriefID, created.ID); err != nil {
			t.Fatalf("GetAsset before archival: %v", err)
		}

		if _, err := pool.Exec(ctx, `UPDATE campaign_briefs SET status='archived' WHERE id=$1`, liveBriefID); err != nil {
			t.Fatalf("archive the parent brief: %v", err)
		}

		if _, err := repo.GetAsset(ctx, liveProjectID, liveBriefID, created.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound — an archived brief's assets must leave "+
				"the live lifecycle, not stay readable after create has begun refusing them", err)
		}
	})

	t.Run("absent asset is ErrNotFound", func(t *testing.T) {
		_, err := repo.GetAsset(ctx, projectID, briefID, "00000000-0000-4000-8000-000000000000")
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
	})
}

// TestCreativeAssetRepo_CreateAsset_SerializesAgainstArchival pins the ordering between an upload
// and a concurrent archival of its parent brief.
//
// This is the one property `INSERT ... WHERE EXISTS` cannot provide on its own, and it is worth a
// deterministic test rather than a comment because the failure is SILENT and PERMANENT. Under
// READ COMMITTED each statement takes a fresh snapshot, so an unlocked EXISTS gate can observe the
// brief as active while `ArchiveBrief` commits, and the insert then lands under a parent that is
// archived by the time it commits. `creative_assets` has no prune and briefs are never hard
// deleted, so the blob is unreachable storage retained forever — nothing later reconciles it away.
//
// The interleaving is FORCED, not raced. An archival is opened in its own transaction and left
// uncommitted, which takes the row lock; the upload then runs on another connection and must
// block on that lock rather than reading past it. Racing two goroutines and hoping for the window
// would make this test pass for timing reasons on a fast machine, which is precisely the kind of
// green that let this defect survive several review rounds.
//
// The assertion is on the OUTCOME, not on the mechanism: whichever order the two take, the
// database must not end up holding an asset whose parent is archived. That bound is independent
// of how the repository chooses to serialize.
func TestCreativeAssetRepo_CreateAsset_SerializesAgainstArchival(t *testing.T) {
	ctx := context.Background()
	pool := creativeAssetTestPool(t)
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "draft")
	asset := newTestAsset(t, projectID, briefID)

	// Hold the archival open so the upload cannot slip past it on timing.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin archival tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err = tx.Exec(ctx,
		`UPDATE campaign_briefs SET status = 'archived' WHERE id = $1`, briefID); err != nil {
		t.Fatalf("archive brief inside tx: %v", err)
	}

	type result struct {
		err error
	}
	done := make(chan result, 1)
	go func() {
		_, _, cerr := repo.CreateAsset(ctx, asset)
		done <- result{err: cerr}
	}()

	// A correctly serialized CreateAsset takes the same brief row lock and therefore BLOCKS.
	//
	// Assert that POSITIVELY, by asking Postgres which backends are waiting on another
	// backend's lock — not by sleeping and inferring a block from the absence of a return. A
	// timeout proves only that nothing came back within the window, which a goroutine that was
	// never scheduled or was waiting on a pool connection satisfies just as well; the archival
	// would then commit and even an unlocked implementation would read the archived row and
	// return ErrNotFound, passing the test for the wrong reason. Same shape as
	// waitForBlockedBackend in dbtest/audience_lease_live_test.go, which exists for this reason.
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case res := <-done:
			if res.err == nil {
				t.Fatal("CreateAsset returned a stored asset while an uncommitted archival held " +
					"the parent brief row: the parent gate read past the concurrent archival " +
					"instead of serializing against it, so this blob can be committed under an " +
					"archived brief. creative_assets has no prune, so that row is unreachable " +
					"storage retained forever")
			}
			t.Fatalf("CreateAsset returned %v while the archival held the row: it did not wait "+
				"on the parent row lock", res.err)
		default:
		}
		var blocked int
		if qerr := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity a
			WHERE a.datname = current_database()
			  AND a.pid <> pg_backend_pid()
			  AND cardinality(pg_blocking_pids(a.pid)) > 0`).Scan(&blocked); qerr != nil {
			t.Fatalf("inspect pg_stat_activity for a blocked backend: %v", qerr)
		}
		if blocked > 0 {
			break // CreateAsset is genuinely waiting on the archival's row lock.
		}
		if time.Now().After(deadline) {
			t.Fatal("no backend ever blocked on the archival transaction's row lock; CreateAsset " +
				"is not taking FOR UPDATE against the parent brief row")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Let the archival win. This test forces the ARCHIVE-FIRST order only: because the archival
	// transaction already owns the lock, CreateAsset must wait, then observe 'archived' and store
	// nothing. The opposite order (upload first) is legitimate and commits — see the port's
	// ordering contract; it is deliberately not what this test exercises.
	if cerr := tx.Commit(ctx); cerr != nil {
		t.Fatalf("commit archival: %v", cerr)
	}

	select {
	case res := <-done:
		if !errors.Is(res.err, domain.ErrNotFound) {
			t.Fatalf("after the archival committed, CreateAsset returned %v, want ErrNotFound: an "+
				"archived brief may not accrue an asset", res.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CreateAsset never returned after the archival committed")
	}

	// Independent of the call's return value, the database must not hold the row.
	var n int
	if serr := pool.QueryRow(ctx,
		`SELECT count(*) FROM creative_assets WHERE brief_id = $1`, briefID).Scan(&n); serr != nil {
		t.Fatalf("count assets: %v", serr)
	}
	if n != 0 {
		t.Fatalf("found %d creative_assets rows under an archived brief, want 0", n)
	}
}

// insertCreativeAssetTestCampaign inserts one campaign on a brief with the given status and
// config_snapshot, returning nothing: every caller cares only that the row exists, because
// DeleteAsset's refusal is driven by the EXISTENCE of a matching campaign, not its identity.
//
// snapshot is `any` rather than a string so a caller can pass nil for the NULL case — which is
// not an edge case here but the main one: claimCampaignDispatchQuery inserts its 'pending' claim
// row with no snapshot at all, before the dispatcher has resolved any asset.
func insertCreativeAssetTestCampaign(ctx context.Context, t *testing.T, pool *Pool, projectID, briefID, status string, snapshot any) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO campaigns (project_id, brief_id, platform, variant, slot_version,
		                       campaign_name, status, config_snapshot)
		VALUES ($1, $2, 'meta-ads', 'a', 1, 'n', $3, $4::jsonb)`,
		projectID, briefID, status, snapshot); err != nil {
		t.Fatalf("insert campaign (status=%s): %v", status, err)
	}
}

// TestCreativeAssetRepo_CreateAsset_EnforcesPerBriefCount pins the count arm of the per-brief
// quota, and the dedupe exemption that sits inside it.
//
// The BYTE arm is deliberately not exercised here: reaching MaxCreativeAssetBytesPerBrief means
// inserting 512 MiB through the connection, which would dominate the suite's runtime for a branch
// of the same `if` the count arm already proves is reached. What IS asserted below is the part a
// reader cannot check by inspection — that the check runs inside the insert's transaction, after
// the brief lock, and that a re-upload of bytes already stored is not counted against it.
//
// The dedupe exemption is the subtlety worth a test. Without it, a brief sitting exactly at the
// cap would refuse a plain RETRY of an upload it already holds: the client re-sends identical
// bytes, the row already exists, nothing would be stored — and it would still get a 409. That is
// the opposite of what (brief_id, checksum) uniqueness is for.
func TestCreativeAssetRepo_CreateAsset_EnforcesPerBriefCount(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")

	// Fill the brief to exactly the cap. The first asset's checksum is kept so the dedupe case
	// below re-sends bytes that are genuinely already stored.
	var firstChecksum string
	for i := 0; i < model.MaxCreativeAssetsPerBrief; i++ {
		a := newTestAsset(t, projectID, briefID)
		if _, _, err := repo.CreateAsset(ctx, a); err != nil {
			t.Fatalf("CreateAsset #%d while filling to the cap: %v", i, err)
		}
		if i == 0 {
			firstChecksum = a.Checksum
		}
	}

	t.Run("one past the cap is refused", func(t *testing.T) {
		_, _, err := repo.CreateAsset(ctx, newTestAsset(t, projectID, briefID))
		if !errors.Is(err, domain.ErrCreativeAssetQuotaExceeded) {
			t.Fatalf("err = %v, want domain.ErrCreativeAssetQuotaExceeded", err)
		}
	})

	t.Run("the refusal stores nothing", func(t *testing.T) {
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM creative_assets WHERE brief_id = $1`, briefID).Scan(&count); err != nil {
			t.Fatalf("count assets: %v", err)
		}
		if count != model.MaxCreativeAssetsPerBrief {
			t.Fatalf("brief holds %d assets, want %d — the refused insert must not have committed",
				count, model.MaxCreativeAssetsPerBrief)
		}
	})

	t.Run("a dedupe hit is admitted at the cap", func(t *testing.T) {
		dup := newTestAsset(t, projectID, briefID)
		dup.Checksum = firstChecksum
		got, created, err := repo.CreateAsset(ctx, dup)
		if err != nil {
			t.Fatalf("CreateAsset with an already-stored checksum at the cap: %v — a retry of an "+
				"upload the brief already holds stores nothing and must not be refused", err)
		}
		if created {
			t.Error("created = true for an already-stored checksum; want the idempotent path")
		}
		if got.Checksum != firstChecksum {
			t.Errorf("checksum = %q, want the existing row's %q", got.Checksum, firstChecksum)
		}
	})

	t.Run("another brief is unaffected", func(t *testing.T) {
		// The quota is per brief, so a full brief must not block a sibling. The aggregate is
		// scoped by brief_id alone; this is what proves that scoping is real rather than
		// accidentally global.
		otherBriefID, otherProjectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		if _, _, err := repo.CreateAsset(ctx, newTestAsset(t, otherProjectID, otherBriefID)); err != nil {
			t.Fatalf("CreateAsset on an empty sibling brief: %v", err)
		}
	})
}

// TestCreativeAssetRepo_GetAssetMetadata_ScopesLikeGetAssetWithoutBytes pins the two properties
// that make this a separate method: identical scoping to GetAsset, and no blob.
//
// Asserting Bytes is nil is the whole point of the method existing. If it quietly selected the
// bytes column, every metadata read would ship up to 30 MiB that is then discarded — invisible in
// behaviour, visible only in the database's egress, which is exactly the kind of regression no
// other assertion in this file would catch.
func TestCreativeAssetRepo_GetAssetMetadata_ScopesLikeGetAssetWithoutBytes(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	asset := newTestAsset(t, projectID, briefID)
	asset.Width, asset.Height = 1200, 628
	stored, _, err := repo.CreateAsset(ctx, asset)
	if err != nil {
		t.Fatalf("CreateAsset: %v", err)
	}

	t.Run("in-scope read returns metadata and no bytes", func(t *testing.T) {
		got, err := repo.GetAssetMetadata(ctx, projectID, briefID, stored.ID)
		if err != nil {
			t.Fatalf("GetAssetMetadata: %v", err)
		}
		if got.Bytes != nil {
			t.Errorf("Bytes is %d bytes long, want nil — the metadata read must not materialise the blob", len(got.Bytes))
		}
		if got.Checksum != asset.Checksum || got.ByteSize != asset.ByteSize || got.MimeType != asset.MimeType {
			t.Errorf("metadata mismatch: got sum=%q size=%d mime=%q", got.Checksum, got.ByteSize, got.MimeType)
		}
		if got.Width != 1200 || got.Height != 628 {
			t.Errorf("dimensions = %dx%d, want 1200x628", got.Width, got.Height)
		}
	})

	t.Run("wrong project is ErrNotFound", func(t *testing.T) {
		if _, err := repo.GetAssetMetadata(ctx, creativeAssetUniqueID(t, "wrong-proj"), briefID, stored.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
	})

	t.Run("wrong brief is ErrNotFound", func(t *testing.T) {
		otherBriefID, _ := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		if _, err := repo.GetAssetMetadata(ctx, projectID, otherBriefID, stored.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
	})

	t.Run("an archived parent brief hides the metadata too", func(t *testing.T) {
		liveBriefID, liveProjectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		created, _, err := repo.CreateAsset(ctx, newTestAsset(t, liveProjectID, liveBriefID))
		if err != nil {
			t.Fatalf("CreateAsset under the active brief: %v", err)
		}
		if _, err := repo.GetAssetMetadata(ctx, liveProjectID, liveBriefID, created.ID); err != nil {
			t.Fatalf("GetAssetMetadata before archival: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE campaign_briefs SET status='archived' WHERE id=$1`, liveBriefID); err != nil {
			t.Fatalf("archive the parent brief: %v", err)
		}
		if _, err := repo.GetAssetMetadata(ctx, liveProjectID, liveBriefID, created.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound — archival applies to every read of a brief's children", err)
		}
	})

	t.Run("absent asset is ErrNotFound", func(t *testing.T) {
		if _, err := repo.GetAssetMetadata(ctx, projectID, briefID, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
	})
}

// TestCreativeAssetRepo_ListAssets_SeparatesAnEmptyLibraryFromAnInvisibleBrief pins the single
// decision the list query's shape exists for.
//
// Selecting from creative_assets alone returns zero rows for BOTH "this brief holds nothing" and
// "this brief is archived, foreign, or does not exist" — so an unprivileged caller probing any id
// would be told it owns an empty library. Driving the query FROM campaign_briefs with a LEFT JOIN
// is what separates them: the empty brief yields one all-NULL row, the invisible brief yields
// none. The two subtests below are the pair; neither alone proves anything.
func TestCreativeAssetRepo_ListAssets_SeparatesAnEmptyLibraryFromAnInvisibleBrief(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	t.Run("an empty brief lists nothing and is not an error", func(t *testing.T) {
		briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		assets, count, bytesUsed, err := repo.ListAssets(ctx, projectID, briefID)
		if err != nil {
			t.Fatalf("ListAssets on an empty brief: %v", err)
		}
		if assets == nil {
			t.Error("assets is nil, want a non-nil empty slice — the result type publishes it as []")
		}
		if len(assets) != 0 || count != 0 || bytesUsed != 0 {
			t.Errorf("len=%d count=%d bytes=%d, want 0, 0, 0", len(assets), count, bytesUsed)
		}
	})

	t.Run("an absent brief is ErrNotFound", func(t *testing.T) {
		_, _, _, err := repo.ListAssets(ctx, creativeAssetUniqueID(t, "nobody"), "00000000-0000-4000-8000-000000000000")
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
	})

	t.Run("an archived brief is ErrNotFound", func(t *testing.T) {
		briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "archived")
		_, _, _, err := repo.ListAssets(ctx, projectID, briefID)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
	})

	t.Run("a foreign project is ErrNotFound", func(t *testing.T) {
		briefID, _ := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		_, _, _, err := repo.ListAssets(ctx, creativeAssetUniqueID(t, "wrong-proj"), briefID)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
	})
}

// TestCreativeAssetRepo_ListAssets_ReturnsOwnRowsOldestFirstWithTotals covers the rest of the
// contract: scoping, order, and totals derived from the rows actually returned.
//
// The totals matter more than they look. They are what the upload path's quota check compares
// against, so a list whose figures came from anywhere other than its own rows would publish a
// quota the insert does not enforce — and the client would discover the disagreement only by
// being refused.
func TestCreativeAssetRepo_ListAssets_ReturnsOwnRowsOldestFirstWithTotals(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	var want []string
	var wantBytes int64
	for i := 0; i < 3; i++ {
		a := newTestAsset(t, projectID, briefID)
		stored, _, err := repo.CreateAsset(ctx, a)
		if err != nil {
			t.Fatalf("CreateAsset #%d: %v", i, err)
		}
		want = append(want, stored.ID)
		wantBytes += a.ByteSize
	}
	// A second brief's asset must not leak in. Without the join's brief predicate this is the
	// row that would.
	otherBriefID, otherProjectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	if _, _, err := repo.CreateAsset(ctx, newTestAsset(t, otherProjectID, otherBriefID)); err != nil {
		t.Fatalf("CreateAsset on the sibling brief: %v", err)
	}

	assets, count, bytesUsed, err := repo.ListAssets(ctx, projectID, briefID)
	if err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	if count != 3 || len(assets) != 3 {
		t.Fatalf("count = %d, len(assets) = %d, want 3 and 3 — only this brief's rows", count, len(assets))
	}
	if bytesUsed != wantBytes {
		t.Errorf("bytes_used = %d, want %d (the sum of exactly the rows returned)", bytesUsed, wantBytes)
	}
	for i, a := range assets {
		if a.ID != want[i] {
			t.Errorf("assets[%d].ID = %q, want %q — oldest first", i, a.ID, want[i])
		}
		if a.Bytes != nil {
			t.Errorf("assets[%d] carries %d bytes, want nil — the list is metadata only", i, len(a.Bytes))
		}
		if a.ProjectID != projectID || a.BriefID != briefID {
			t.Errorf("assets[%d] scoped to %q/%q, want %q/%q", i, a.ProjectID, a.BriefID, projectID, briefID)
		}
	}
}

// TestCreativeAssetRepo_DeleteAsset_RefusesWhileALiveCampaignCouldNeedIt is the reference check,
// arm by arm.
//
// Each subtest gets its own brief and asset. Sharing one would make the cases order-dependent —
// the first successful delete removes the row every later case needs — and an order-dependent
// test of a refusal is one that can pass because nothing was there to delete.
func TestCreativeAssetRepo_DeleteAsset_RefusesWhileALiveCampaignCouldNeedIt(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	// newAsset stands up a fresh brief holding one asset, and returns both.
	newAsset := func(t *testing.T) (assetID, briefID, projectID string) {
		t.Helper()
		briefID, projectID = insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		stored, _, err := repo.CreateAsset(ctx, newTestAsset(t, projectID, briefID))
		if err != nil {
			t.Fatalf("CreateAsset: %v", err)
		}
		return stored.ID, briefID, projectID
	}
	assertStillStored := func(t *testing.T, assetID string) {
		t.Helper()
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM creative_assets WHERE id = $1)`, assetID).Scan(&exists); err != nil {
			t.Fatalf("check the asset survived: %v", err)
		}
		if !exists {
			t.Fatal("the asset was deleted despite the refusal — the delete and its guard must be one statement")
		}
	}

	t.Run("an unreferenced asset is deleted", func(t *testing.T) {
		assetID, briefID, projectID := newAsset(t)
		if err := repo.DeleteAsset(ctx, projectID, briefID, assetID); err != nil {
			t.Fatalf("DeleteAsset: %v", err)
		}
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM creative_assets WHERE id = $1)`, assetID).Scan(&exists); err != nil {
			t.Fatalf("check the asset is gone: %v", err)
		}
		if exists {
			t.Error("the row survived a successful delete — this is a HARD delete, the storage is the point")
		}
	})

	t.Run("a campaign naming the asset refuses the delete", func(t *testing.T) {
		assetID, briefID, projectID := newAsset(t)
		insertCreativeAssetTestCampaign(ctx, t, pool, projectID, briefID, "created",
			`{"creative":{"imageAssetId":"`+assetID+`"}}`)
		if err := repo.DeleteAsset(ctx, projectID, briefID, assetID); !errors.Is(err, domain.ErrCreativeAssetInUse) {
			t.Fatalf("err = %v, want domain.ErrCreativeAssetInUse", err)
		}
		assertStillStored(t, assetID)
	})

	t.Run("a campaign naming the asset without hyphens refuses the delete", func(t *testing.T) {
		// uuid.Parse accepts the 32-character dashless form, so a snapshot can legitimately carry
		// the id in that shape. Matching only the hyphenated spelling would let a delete through
		// that frees bytes a live campaign still resolves.
		assetID, briefID, projectID := newAsset(t)
		insertCreativeAssetTestCampaign(ctx, t, pool, projectID, briefID, "created",
			`{"creative":{"imageAssetId":"`+strings.ReplaceAll(assetID, "-", "")+`"}}`)
		if err := repo.DeleteAsset(ctx, projectID, briefID, assetID); !errors.Is(err, domain.ErrCreativeAssetInUse) {
			t.Fatalf("err = %v, want domain.ErrCreativeAssetInUse", err)
		}
		assertStillStored(t, assetID)
	})

	t.Run("a campaign with no snapshot yet refuses the delete", func(t *testing.T) {
		// This is the arm that is not a hedge. claimCampaignDispatchQuery inserts the 'pending'
		// claim row with config_snapshot NULL BEFORE the dispatcher resolves any asset, so a
		// delete in that window frees bytes a dispatch already in flight is about to read — and
		// no snapshot naming the asset exists yet to prevent it.
		assetID, briefID, projectID := newAsset(t)
		insertCreativeAssetTestCampaign(ctx, t, pool, projectID, briefID, "pending", nil)
		if err := repo.DeleteAsset(ctx, projectID, briefID, assetID); !errors.Is(err, domain.ErrCreativeAssetInUse) {
			t.Fatalf("err = %v, want domain.ErrCreativeAssetInUse — a claim without a snapshot is "+
				"exactly the window in which a referencing snapshot does not exist yet", err)
		}
		assertStillStored(t, assetID)
	})

	t.Run("a deleted campaign does not block the delete", func(t *testing.T) {
		// The counterpart to the NULL arm: if 'deleted' rows held assets hostage, a brief's
		// storage could never be reclaimed, since campaigns are retired by a status flip and
		// their rows stay forever. A soft-deleted campaign dispatches nothing.
		assetID, briefID, projectID := newAsset(t)
		insertCreativeAssetTestCampaign(ctx, t, pool, projectID, briefID, "deleted",
			`{"creative":{"imageAssetId":"`+assetID+`"}}`)
		insertCreativeAssetTestCampaign(ctx, t, pool, projectID, briefID, "deleted", nil)
		if err := repo.DeleteAsset(ctx, projectID, briefID, assetID); err != nil {
			t.Fatalf("DeleteAsset with only soft-deleted campaigns on the brief: %v", err)
		}
	})

	t.Run("a campaign naming a different asset does not block the delete", func(t *testing.T) {
		assetID, briefID, projectID := newAsset(t)
		insertCreativeAssetTestCampaign(ctx, t, pool, projectID, briefID, "created",
			`{"creative":{"imageAssetId":"00000000-0000-4000-8000-000000000000"}}`)
		if err := repo.DeleteAsset(ctx, projectID, briefID, assetID); err != nil {
			t.Fatalf("DeleteAsset: %v — only a campaign that could need THIS asset may refuse it", err)
		}
	})

	t.Run("a campaign on another brief does not block the delete", func(t *testing.T) {
		assetID, briefID, projectID := newAsset(t)
		otherBriefID, otherProjectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		insertCreativeAssetTestCampaign(ctx, t, pool, otherProjectID, otherBriefID, "pending", nil)
		if err := repo.DeleteAsset(ctx, projectID, briefID, assetID); err != nil {
			t.Fatalf("DeleteAsset: %v — the reference check is scoped to the asset's own brief", err)
		}
	})

	t.Run("wrong project, wrong brief, archived parent and absent id are all ErrNotFound", func(t *testing.T) {
		assetID, briefID, projectID := newAsset(t)
		if err := repo.DeleteAsset(ctx, creativeAssetUniqueID(t, "wrong-proj"), briefID, assetID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("wrong project: err = %v, want domain.ErrNotFound", err)
		}
		otherBriefID, _ := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
		if err := repo.DeleteAsset(ctx, projectID, otherBriefID, assetID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("wrong brief: err = %v, want domain.ErrNotFound", err)
		}
		if err := repo.DeleteAsset(ctx, projectID, briefID, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("absent id: err = %v, want domain.ErrNotFound", err)
		}
		// None of those may have removed the row they failed to address.
		assertStillStored(t, assetID)

		if _, err := pool.Exec(ctx, `UPDATE campaign_briefs SET status='archived' WHERE id=$1`, briefID); err != nil {
			t.Fatalf("archive the parent brief: %v", err)
		}
		if err := repo.DeleteAsset(ctx, projectID, briefID, assetID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("archived parent: err = %v, want domain.ErrNotFound", err)
		}
		assertStillStored(t, assetID)
	})
}

// TestCreativeAssetRepo_DeleteAsset_FreesTheBriefsQuota closes the loop between the two features
// this commit adds: the delete endpoint exists BECAUSE the quota refuses, and its 409 tells the
// caller to delete and retry. If deleting did not actually move the count, that remedy would be
// advice to no effect — a brief would be permanently full with no way back.
func TestCreativeAssetRepo_DeleteAsset_FreesTheBriefsQuota(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)

	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")
	var firstID string
	for i := 0; i < model.MaxCreativeAssetsPerBrief; i++ {
		stored, _, err := repo.CreateAsset(ctx, newTestAsset(t, projectID, briefID))
		if err != nil {
			t.Fatalf("CreateAsset #%d: %v", i, err)
		}
		if i == 0 {
			firstID = stored.ID
		}
	}
	if _, _, err := repo.CreateAsset(ctx, newTestAsset(t, projectID, briefID)); !errors.Is(err, domain.ErrCreativeAssetQuotaExceeded) {
		t.Fatalf("err = %v, want domain.ErrCreativeAssetQuotaExceeded at the cap", err)
	}
	if err := repo.DeleteAsset(ctx, projectID, briefID, firstID); err != nil {
		t.Fatalf("DeleteAsset: %v", err)
	}
	if _, _, err := repo.CreateAsset(ctx, newTestAsset(t, projectID, briefID)); err != nil {
		t.Fatalf("CreateAsset after freeing one slot: %v — the 409's remedy must actually work", err)
	}
}

// TestCreativeAssetRepo_CreateAsset_StoresRole covers the two first-upload cases (#716): a role
// is stored and returned as given, and an absent role is stored as NULL (not the empty string)
// and read back as the model's empty "unset" by every read.
func TestCreativeAssetRepo_CreateAsset_StoresRole(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)
	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")

	for _, role := range []string{model.CreativeAssetRoleLogo, model.CreativeAssetRoleImage, ""} {
		t.Run("role="+role, func(t *testing.T) {
			asset := newTestAsset(t, projectID, briefID)
			asset.Role = role
			stored, created, err := repo.CreateAsset(ctx, asset)
			if err != nil {
				t.Fatalf("CreateAsset: %v", err)
			}
			if !created || stored.Role != role {
				t.Errorf("created=%v role=%q, want created with role %q", created, stored.Role, role)
			}
			var isNull bool
			if err := pool.QueryRow(ctx, `SELECT role IS NULL FROM creative_assets WHERE id = $1`, stored.ID).Scan(&isNull); err != nil {
				t.Fatalf("read back role: %v", err)
			}
			if isNull != (role == "") {
				t.Errorf("role IS NULL = %v for role %q; unset must be NULL and a set role must not be", isNull, role)
			}
			meta, err := repo.GetAssetMetadata(ctx, projectID, briefID, stored.ID)
			if err != nil {
				t.Fatalf("GetAssetMetadata: %v", err)
			}
			if meta.Role != role {
				t.Errorf("GetAssetMetadata role = %q, want %q", meta.Role, role)
			}
		})
	}

	assets, _, _, err := repo.ListAssets(ctx, projectID, briefID)
	if err != nil {
		t.Fatalf("ListAssets: %v", err)
	}
	got := map[string]int{}
	for _, a := range assets {
		got[a.Role]++
	}
	if got[model.CreativeAssetRoleLogo] != 1 || got[model.CreativeAssetRoleImage] != 1 || got[""] != 1 {
		t.Errorf("ListAssets roles = %v, want one each of logo, image and unset", got)
	}
}

// TestCreativeAssetRepo_CreateAsset_RoleFillsButNeverOverwrites covers the conflict arm's one
// write (#716): a re-upload of the same bytes fills a role that is unset, never replaces a set
// one with a different role, and never clears one when it carries none. Each step is still the
// idempotent path (created=false, same id).
func TestCreativeAssetRepo_CreateAsset_RoleFillsButNeverOverwrites(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	repo := NewCreativeAssetRepo(pool)
	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")

	asset := newTestAsset(t, projectID, briefID)
	first, _, err := repo.CreateAsset(ctx, asset)
	if err != nil {
		t.Fatalf("first CreateAsset: %v", err)
	}
	if first.Role != "" {
		t.Fatalf("first role = %q, want unset", first.Role)
	}

	reupload := func(role, want string) {
		t.Helper()
		again := *asset
		again.Role = role
		got, created, err := repo.CreateAsset(ctx, &again)
		if err != nil {
			t.Fatalf("re-upload with role %q: %v", role, err)
		}
		if created || got.ID != first.ID {
			t.Fatalf("re-upload with role %q: created=%v id=%s, want the existing %s", role, created, got.ID, first.ID)
		}
		if got.Role != want {
			t.Errorf("re-upload with role %q returned role %q, want %q", role, got.Role, want)
		}
		var stored *string
		if err := pool.QueryRow(ctx, `SELECT role FROM creative_assets WHERE id = $1`, first.ID).Scan(&stored); err != nil {
			t.Fatalf("read back role: %v", err)
		}
		if stored == nil || *stored != want {
			t.Errorf("stored role = %v after a re-upload with role %q, want %q", stored, role, want)
		}
	}

	reupload(model.CreativeAssetRoleLogo, model.CreativeAssetRoleLogo)  // fills the unset role
	reupload(model.CreativeAssetRoleImage, model.CreativeAssetRoleLogo) // never overwrites it
	reupload("", model.CreativeAssetRoleLogo)                           // never clears it
}

// TestCreativeAssets_RoleCheckRejectsUnknown pins 000063's allow-list at the table: a value
// outside ('logo', 'image') is refused with a check_violation, and an empty string is refused
// too, which is why the writer stores "unset" as NULL.
func TestCreativeAssets_RoleCheckRejectsUnknown(t *testing.T) {
	pool := creativeAssetTestPool(t)
	ctx := context.Background()
	briefID, projectID := insertCreativeAssetTestBrief(ctx, t, pool, "approved")

	for _, role := range []string{"banner", ""} {
		_, err := pool.Exec(ctx, `
			INSERT INTO creative_assets (project_id, brief_id, mime_type, byte_size, checksum, bytes, role)
			VALUES ($1, $2, 'image/png', 4, $3, '\x89504e47'::bytea, $4)`,
			projectID, briefID, creativeAssetUniqueID(t, "sum"), role)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "creative_assets_role_check" {
			t.Errorf("role %q: err = %v, want a check_violation on creative_assets_role_check", role, err)
		}
	}
}
