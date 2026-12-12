package stores

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestParkedUploadJobs verifies that a parked piece is out of both claims' reach, marks its
// file parked in the listings, is reported fresh once with its owner, and comes back unparked.
func TestParkedUploadJobs(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	acc, share, wg := newSlabTestFixture(t, db)
	plantBufferedFile(t, db, share, acc, "/big.bin", 100, false)
	plantBufferedFile(t, db, share, acc, "/small.bin", 10, false)

	job, err := db.ClaimUploadJob(share, wg, 100)
	if err != nil {
		t.Fatalf("ClaimUploadJob: %v", err)
	}
	fresh, err := db.ParkUploadJobs([]UploadJob{job})
	if err != nil {
		t.Fatalf("ParkUploadJobs: %v", err)
	}
	if len(fresh) != 1 || fresh[0].Path != "/big.bin" || fresh[0].Size != 100 || fresh[0].Owner.Username != acc.Username || fresh[0].Owner.Workgroup != acc.Workgroup {
		t.Errorf("want the big file freshly parked with its owner, got %+v", fresh)
	}
	if again, err := db.ParkUploadJobs([]UploadJob{job}); err != nil || len(again) != 0 {
		t.Errorf("parking the same piece again: want nothing fresh, got %+v, %v", again, err)
	}

	if _, err := db.ClaimUploadJob(share, wg, 100); !errors.Is(err, ErrNoUploadJobs) {
		t.Errorf("a parked piece: want it out of the single claim's reach, got %v", err)
	}
	backdateUploads(t, db, time.Hour)
	backdateJobs(t, db, time.Hour)
	if jobs, err := db.ClaimPackedSlab(share, wg, 1000, time.Minute); err != nil || len(jobs) != 1 || jobs[0].MetadataID == job.MetadataID {
		t.Errorf("want only the small piece packed, got %+v, %v", jobs, err)
	}
	if n := pendingJobs(t, db); n != 1 {
		t.Errorf("want the parked piece still queued, got %d", n)
	}
	if parked, err := db.ParkedBytes(share, wg); err != nil || parked != 100 {
		t.Errorf("ParkedBytes: want the big file's 100, got %d, %v", parked, err)
	}
	if buffered, _, err := db.BufferUsage(); err != nil || buffered != 10 {
		t.Errorf("BufferUsage: want the parked piece left out, got %d, %v", buffered, err)
	}

	objects, err := db.ListObjects(acc, share, "/")
	if err != nil || len(objects) != 2 {
		t.Fatalf("ListObjects: %+v, %v", objects, err)
	}
	for _, o := range objects {
		if o.Parked != (o.Path == "/big.bin") {
			t.Errorf("want only the big file parked in the listing, got %+v", o)
		}
	}
	if o, err := db.Object(acc, share, "/big.bin"); err != nil || !o.Parked {
		t.Errorf("want the big file parked, got %+v, %v", o, err)
	}
	if found, err := db.SearchObjects(acc, share, "big"); err != nil || len(found) != 1 || !found[0].Parked {
		t.Errorf("want the search to show the file parked, got %+v, %v", found, err)
	}

	if n, err := db.UnparkUploadJobs(share, wg); err != nil || n != 1 {
		t.Errorf("UnparkUploadJobs: want one, got %d, %v", n, err)
	}
	if n, err := db.UnparkUploadJobs(share, wg); err != nil || n != 0 {
		t.Errorf("UnparkUploadJobs again: want none, got %d, %v", n, err)
	}
	if got, err := db.ClaimUploadJob(share, wg, 100); err != nil || got.MetadataID != job.MetadataID {
		t.Errorf("want the piece claimable again, got %+v, %v", got, err)
	}
	if o, err := db.Object(acc, share, "/big.bin"); err != nil || o.Parked {
		t.Errorf("want the big file no longer parked, got %+v, %v", o, err)
	}
}
