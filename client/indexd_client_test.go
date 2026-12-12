package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mike76-dev/sombrero/stores"
	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/slabs"
	sdk "go.sia.tech/siastorage"
	"lukechampine.com/frand"
)

type fakeBackend struct {
	mu         sync.Mutex
	objects    map[types.Hash256][]byte
	nextID     uint64
	uploadGate chan struct{}
	uploadErr  error
	deleteErr  error
	uploads    int
	deletes    int

	// The account's quota and what is pinned under it; a zero quota means a vast one.
	maxPinned  uint64
	pinnedData uint64

	// tags keeps what each uploaded object was told to say about its contents,
	// in the order the uploads were made, and retags what the objects were told
	// afterwards, by key.
	tags     []json.RawMessage
	retags   map[types.Hash256]json.RawMessage
	retagErr error

	retagAttempts int

	// pinned holds the objects taken over from somewhere else, which is what an
	// import of another account's data does rather than uploading it again.
	pinned map[types.Hash256]SlabObject
	pinErr error

	downloadErrs []error // returned by the next downloads, one each
	downloads    int

	// events mirrors the object event log of the real backend: an append-only
	// record of every pin and unpin, ordered by a timestamp that ticks once
	// per event so that no two events share one.
	events []PinnedObject
	clock  time.Time
}

// eventEpoch is where the fake backend's clock starts. It is in the past, so
// that a test that does not deliberately backdate its events still produces
// slabs old enough for an orphan scan to consider them.
var eventEpoch = time.Now().Add(-24 * time.Hour)

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		objects: make(map[types.Hash256][]byte),
		nextID:  1,
		clock:   eventEpoch,
	}
}

func newGatedFakeBackend() *fakeBackend {
	return &fakeBackend{
		objects:    make(map[types.Hash256][]byte),
		nextID:     1,
		clock:      eventEpoch,
		uploadGate: make(chan struct{}, 1024),
	}
}

// record appends an event to the log. The caller holds the lock.
func (fb *fakeBackend) record(ev PinnedObject) {
	fb.clock = fb.clock.Add(time.Second)
	ev.UpdatedAt = fb.clock
	fb.events = append(fb.events, ev)
}

// touch moves the recorded pin of the given object to now, which is what an
// upload that has only just finished looks like to a scan.
func (fb *fakeBackend) touch(key types.Hash256) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for i := range fb.events {
		if fb.events[i].Key == key {
			fb.events[i].UpdatedAt = time.Now()
		}
	}
}

func (fb *fakeBackend) allowUploads(n int) {
	if fb.uploadGate == nil {
		return
	}
	for range n {
		fb.uploadGate <- struct{}{}
	}
}

// failUploads makes every following upload fail with the given error, until it
// is called again with nil.
func (fb *fakeBackend) failUploads(err error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.uploadErr = err
}

// failDeletes makes every following object deletion fail with the given
// error, until it is called again with nil.
func (fb *fakeBackend) failDeletes(err error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.deleteErr = err
}

// uploadAttempts returns how often an upload has been started.
func (fb *fakeBackend) uploadAttempts() int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.uploads
}

// deleteCount returns how often an object has been deleted.
func (fb *fakeBackend) deleteCount() int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.deletes
}

func (fb *fakeBackend) nextKey() types.Hash256 {
	var h types.Hash256
	h[0] = byte(fb.nextID)
	h[1] = byte(fb.nextID >> 8)
	h[2] = byte(fb.nextID >> 16)
	h[3] = byte(fb.nextID >> 24)
	h[4] = byte(fb.nextID >> 32)
	h[5] = byte(fb.nextID >> 40)
	h[6] = byte(fb.nextID >> 48)
	h[7] = byte(fb.nextID >> 56)
	fb.nextID++
	return h
}

func (fb *fakeBackend) Account(ctx context.Context) (AccountInfo, error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	max := fb.maxPinned
	if max == 0 {
		max = 1 << 40
	}
	return AccountInfo{MaxPinnedData: max, PinnedData: fb.pinnedData}, nil
}

func (fb *fakeBackend) Upload(ctx context.Context, r io.Reader, dataShards, parityShards uint8, meta json.RawMessage) (types.Hash256, error) {
	fb.mu.Lock()
	fb.uploads++
	fb.tags = append(fb.tags, meta)
	fb.mu.Unlock()

	if fb.uploadGate != nil {
		select {
		case <-ctx.Done():
			return types.Hash256{}, ctx.Err()
		case <-fb.uploadGate:
		}
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()

	if fb.uploadErr != nil {
		return types.Hash256{}, fb.uploadErr
	}

	data, err := io.ReadAll(r)
	if err != nil {
		return types.Hash256{}, err
	}

	key := fb.nextKey()
	fb.objects[key] = append([]byte(nil), data...)
	fb.record(PinnedObject{Key: key, Size: uint64(len(data))})
	return key, nil
}

// failDownloads makes the next downloads fail with the given errors, one each.
func (fb *fakeBackend) failDownloads(errs ...error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.downloadErrs = append(fb.downloadErrs, errs...)
}

// downloadAttempts returns how often a download has been started.
func (fb *fakeBackend) downloadAttempts() int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.downloads
}

func (fb *fakeBackend) Download(ctx context.Context, key types.Hash256, offset, length uint64, w io.Writer) error {
	fb.mu.Lock()
	fb.downloads++
	var fail error
	if len(fb.downloadErrs) > 0 {
		fail, fb.downloadErrs = fb.downloadErrs[0], fb.downloadErrs[1:]
	}
	data, ok := fb.objects[key]
	fb.mu.Unlock()

	if fail != nil {
		_, _ = w.Write([]byte("stray bytes")) // as a download that fails partway does
		return fail
	}

	if !ok {
		return errors.New("object not found")
	}

	end := offset + length
	if offset > uint64(len(data)) || end > uint64(len(data)) {
		return errors.New("download range out of bounds")
	}

	_, err := w.Write(data[offset:end])
	return err
}

func (fb *fakeBackend) DeleteObject(ctx context.Context, key types.Hash256) error {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.deleteErr != nil {
		return fb.deleteErr
	}
	fb.deletes++
	delete(fb.objects, key)
	fb.record(PinnedObject{Key: key, Deleted: true})
	return nil
}

func (fb *fakeBackend) PruneSlabs(ctx context.Context) error {
	return nil
}

// ListObjects returns one page of the event log, the way the real backend
// paginates it: the events strictly after the cursor, oldest first.
func (fb *fakeBackend) ListObjects(ctx context.Context, cursor ObjectCursor, limit int) ([]PinnedObject, error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	// The real backend serves the log ordered by (UpdatedAt, Key); a test that
	// backdates or touches an event may have left this one out of order.
	log := append([]PinnedObject(nil), fb.events...)
	sort.Slice(log, func(i, j int) bool {
		if !log[i].UpdatedAt.Equal(log[j].UpdatedAt) {
			return log[i].UpdatedAt.Before(log[j].UpdatedAt)
		}
		return bytes.Compare(log[i].Key[:], log[j].Key[:]) < 0
	})

	page := make([]PinnedObject, 0, limit)
	for _, ev := range log {
		after := ev.UpdatedAt.After(cursor.After) ||
			(ev.UpdatedAt.Equal(cursor.After) && bytes.Compare(ev.Key[:], cursor.Key[:]) > 0)
		if !after {
			continue
		}
		page = append(page, ev)
		if len(page) >= limit {
			break
		}
	}

	return page, nil
}

// SealObject implements AccountObjects the way the fakes exchange seals.
func (fb *fakeBackend) SealObject(obj SlabObject) (slabs.SealedObject, error) {
	return sealFake(obj.(*fakeObject)), nil
}

// Object answers for the objects this account holds, which is what confirms that
// a pin took. One it does not hold is answered the way the backend answers for
// it, so that the two are told apart.
func (fb *fakeBackend) Object(ctx context.Context, key types.Hash256) (SlabObject, error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	if _, uploaded := fb.objects[key]; uploaded {
		return &fakeObject{id: key}, nil
	}
	if obj, pinned := fb.pinned[key]; pinned {
		return obj, nil
	}

	return nil, fmt.Errorf("%w: %s", errObjectNotFound, key)
}

// Pin takes over an object the account does not hold yet, the way pinning one
// does: the slabs come to be this account's and the data stays where it is.
func (fb *fakeBackend) Pin(ctx context.Context, obj SlabObject) error {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	if fb.pinErr != nil {
		return fb.pinErr
	}
	if fb.pinned == nil {
		fb.pinned = make(map[types.Hash256]SlabObject)
	}
	fb.pinned[obj.ID()] = obj

	return nil
}

// Retag records what the object was told to say about itself, the way the real
// backend pins it again with the new metadata and no new data.
func (fb *fakeBackend) Retag(ctx context.Context, key types.Hash256, meta json.RawMessage) error {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	fb.retagAttempts++
	if fb.retagErr != nil {
		return fb.retagErr
	}
	_, uploaded := fb.objects[key]
	_, pinned := fb.pinned[key]
	if !uploaded && !pinned {
		return errors.New("no such object")
	}
	if fb.retags == nil {
		fb.retags = make(map[types.Hash256]json.RawMessage)
	}
	fb.retags[key] = meta

	return nil
}

// retagged returns what the object of the key was last told to say about itself.
func (fb *fakeBackend) retagged(key types.Hash256) (json.RawMessage, bool) {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	meta, ok := fb.retags[key]

	return meta, ok
}

func (fb *fakeBackend) Close() error {
	return nil
}

func TestIndexdClient_FileLifecycle(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	c := newIndexdClient(db, newFakeBackend(), share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	content := []byte("hello world")
	rootFile := "root.txt"

	// 1. Upload a small file to the root folder.
	uploadID, err := c.StartUpload(ctx, acc, rootFile)
	if err != nil {
		t.Fatalf("StartUpload(root): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), rootFile, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(root): %v", err)
	}
	if err := c.FinishUpload(ctx, rootFile, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(root): %v", err)
	}
	waitForRead(t, ctx, c, acc, rootFile, content)

	// 2. Download that file.
	mustReadEquals(t, ctx, c, acc, rootFile, content)

	// 3. Rename that file.
	rootRenamed := "root-renamed.txt"
	if err := c.Rename(ctx, acc, rootFile, rootRenamed, false, false); err != nil {
		t.Fatalf("Rename(root): %v", err)
	}

	// 4. Download again.
	mustReadEquals(t, ctx, c, acc, rootRenamed, content)

	// 5. Create a directory in the root folder.
	dir := "docs"
	if err := c.MakeDirectory(ctx, acc, dir); err != nil {
		t.Fatalf("MakeDirectory: %v", err)
	}

	// 6. Upload a small file to that directory.
	dirFile := "docs/file.txt"
	uploadID, err = c.StartUpload(ctx, acc, dirFile)
	if err != nil {
		t.Fatalf("StartUpload(dir): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), dirFile, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(dir): %v", err)
	}
	if err := c.FinishUpload(ctx, dirFile, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(dir): %v", err)
	}
	waitForRead(t, ctx, c, acc, dirFile, content)

	// 7. Rename the directory.
	dirRenamed := "docs-renamed"
	if err := c.Rename(ctx, acc, dir, dirRenamed, true, false); err != nil {
		t.Fatalf("Rename(dir): %v", err)
	}

	// 8. Download again.
	dirFileAfterDirRename := "docs-renamed/file.txt"
	mustReadEquals(t, ctx, c, acc, dirFileAfterDirRename, content)

	// 9. Rename the file.
	dirFileRenamed := "docs-renamed/file-renamed.txt"
	if err := c.Rename(ctx, acc, dirFileAfterDirRename, dirFileRenamed, false, false); err != nil {
		t.Fatalf("Rename(dir/file): %v", err)
	}

	// 10. Download again.
	mustReadEquals(t, ctx, c, acc, dirFileRenamed, content)

	// 11. Delete the file in the root folder.
	if err := c.Delete(ctx, acc, rootRenamed, false); err != nil {
		t.Fatalf("Delete(root): %v", err)
	}
	if _, err := c.Object(ctx, acc, rootRenamed); !errors.Is(err, stores.ErrNotFound) {
		t.Fatalf("expected deleted root file to be not found, got %v", err)
	}

	// 12. Delete the directory.
	if err := c.Delete(ctx, acc, dirRenamed, true); err != nil {
		t.Fatalf("Delete(dir): %v", err)
	}
	if _, err := c.Object(ctx, acc, dirRenamed); !errors.Is(err, stores.ErrNotFound) {
		t.Fatalf("expected deleted directory to be not found, got %v", err)
	}
}

func mustReadEquals(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string, want []byte) {
	t.Helper()

	var buf bytes.Buffer
	if err := c.Read(ctx, acc, path, 0, uint64(len(want)), &buf); err != nil {
		t.Fatalf("Read(%s): %v", path, err)
	}

	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("Read(%s): got %q, want %q", path, buf.Bytes(), want)
	}
}

func waitForRead(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string, want []byte) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var buf bytes.Buffer
		err := c.Read(ctx, acc, path, 0, uint64(len(want)), &buf)
		if err == nil && bytes.Equal(buf.Bytes(), want) {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %s to become readable", path)
}

func newTestAccount(t *testing.T, db *stores.Database, username, password string) stores.Account {
	t.Helper()

	u := uuid.New()
	if err := db.AddWorkgroup(stores.Workgroup{UUID: u}); err != nil {
		t.Fatalf("AddWorkgroup: %v", err)
	}

	acc := stores.Account{
		Username:  username,
		Password:  password,
		Workgroup: u.String(),
	}

	if err := db.AddAccount(acc); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}

	got, err := db.FindAccount(username, u.String())
	if err != nil {
		t.Fatalf("FindAccount: %v", err)
	}
	if got.ID == 0 {
		t.Fatalf("FindAccount returned empty account for %s/%s", username, u.String())
	}

	return got
}

func newTestShare(t *testing.T, db *stores.Database, name string) stores.Share {
	t.Helper()

	sh := stores.Share{
		Name:         name,
		Type:         "indexd",
		ServerName:   "test-server",
		Password:     "",
		Bucket:       "",
		Remark:       "test share",
		DataShards:   1,
		ParityShards: 0,
	}

	if err := db.RegisterShare(sh); err != nil {
		t.Fatalf("RegisterShare: %v", err)
	}

	got, err := db.GetShare(name)
	if err != nil {
		t.Fatalf("GetShare: %v", err)
	}
	if got.Name == "" {
		t.Fatalf("GetShare returned empty share for %s", name)
	}

	return got
}

func grantFullAccess(t *testing.T, db *stores.Database, sh stores.Share, acc stores.Account) {
	t.Helper()

	wgUUID, err := uuid.Parse(acc.Workgroup)
	if err != nil {
		t.Fatalf("parse workgroup UUID: %v", err)
	}
	wg, err := db.FindWorkgroup(wgUUID)
	if err != nil {
		t.Fatalf("FindWorkgroup: %v", err)
	}
	// AddConnection is idempotent; safe to call once per (workgroup, share) pair.
	if err := db.AddConnection(wg, sh, make(types.PrivateKey, 64)); err != nil {
		t.Fatalf("AddConnection: %v", err)
	}
	if err := db.SetAccessRights(stores.AccessRights{
		ShareName:     sh.Name,
		AccountID:     acc.ID,
		ReadAccess:    true,
		WriteAccess:   true,
		DeleteAccess:  true,
		ExecuteAccess: true,
	}); err != nil {
		t.Fatalf("SetAccessRights: %v", err)
	}
}

func makeLargeMixedContent() []byte {
	full := int(proto.SectorSize)
	buf := make([]byte, 2*full+12345)
	for i := range buf {
		buf[i] = byte(i % 251)
	}
	return buf
}

func uploadInThreeChunks(t *testing.T, ctx context.Context, c Client, path, uploadID string, content []byte) {
	t.Helper()

	full := int(proto.SectorSize)

	parts := []struct {
		partNumber int
		offset     uint64
		data       []byte
	}{
		{1, 0, content[:full]},
		{2, uint64(full), content[full : 2*full]},
		{3, uint64(2 * full), content[2*full:]},
	}

	for _, p := range parts {
		if _, err := c.Write(ctx, bytes.NewReader(p.data), path, uploadID, p.partNumber, p.offset, uint64(len(p.data))); err != nil {
			t.Fatalf("Write(%s, part %d): %v", path, p.partNumber, err)
		}
	}
}

func mustReadFull(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string, want []byte) {
	t.Helper()

	var buf bytes.Buffer
	if err := c.Read(ctx, acc, path, 0, uint64(len(want)), &buf); err != nil {
		t.Fatalf("Read(%s): %v", path, err)
	}

	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("Read(%s) mismatch: got %d bytes, want %d bytes", path, len(buf.Bytes()), len(want))
	}
}

func waitForMixedState(t *testing.T, db *stores.Database, acc stores.Account, share, path string, wantRemote, wantLocal int) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		slabs, err := db.GetMetadata(acc, share, path, 0, 1<<62)
		if err == nil {
			var remote, local int
			for _, s := range slabs {
				if s.Key != (types.Hash256{}) {
					remote++
				} else if s.Data != nil {
					local++
				}
			}
			if remote == wantRemote && local == wantLocal {
				return
			}
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for mixed state on %s: want remote=%d, local=%d", path, wantRemote, wantLocal)
}

func waitForObjectNotFound(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, err := c.Object(ctx, acc, path)
		if errors.Is(err, stores.ErrNotFound) {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %s to disappear", path)
}

func TestIndexdClient_RenameDuringMixedUpload(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newGatedFakeBackend()
	c := newIndexdClient(db, backend, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	content := makeLargeMixedContent()
	origPath := "big.bin"

	uploadID, err := c.StartUpload(ctx, acc, origPath)
	if err != nil {
		t.Fatalf("StartUpload: %v", err)
	}

	uploadInThreeChunks(t, ctx, c, origPath, uploadID, content)

	if err := c.FinishUpload(ctx, origPath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload: %v", err)
	}

	// Initially everything is local: 2 full slabs + 1 short local tail.
	waitForMixedState(t, db, acc, share.Name, origPath, 0, 3)
	mustReadFull(t, ctx, c, acc, origPath, content)

	// Let exactly one full slab upload.
	backend.allowUploads(1)
	waitForMixedState(t, db, acc, share.Name, origPath, 1, 2)
	mustReadFull(t, ctx, c, acc, origPath, content)

	// Rename while upload is still in progress.
	newPath := "big-renamed.bin"
	if err := c.Rename(ctx, acc, origPath, newPath, false, false); err != nil {
		t.Fatalf("Rename: %v", err)
	}

	// Old path should disappear, new path should be fully readable.
	waitForObjectNotFound(t, ctx, c, acc, origPath)
	mustReadFull(t, ctx, c, acc, newPath, content)

	// Allow remaining full slab to upload.
	backend.allowUploads(1)

	// Final state: 2 uploaded slabs, 1 short local tail.
	waitForMixedState(t, db, acc, share.Name, newPath, 2, 1)
	mustReadFull(t, ctx, c, acc, newPath, content)
}

func TestIndexdClient_RangedReads(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newGatedFakeBackend()
	c := newIndexdClient(db, backend, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	content := makeLargeMixedContent()
	path := "ranges.bin"

	uploadID, err := c.StartUpload(ctx, acc, path)
	if err != nil {
		t.Fatalf("StartUpload: %v", err)
	}

	uploadInThreeChunks(t, ctx, c, path, uploadID, content)

	if err := c.FinishUpload(ctx, path, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload: %v", err)
	}

	// Let exactly one full slab upload, so that the ranges below cover both
	// remote and buffered slabs.
	backend.allowUploads(1)
	waitForMixedState(t, db, acc, share.Name, path, 1, 2)

	full := uint64(proto.SectorSize)
	size := uint64(len(content))
	ranges := []struct{ offset, length uint64 }{
		{0, size},            // whole file
		{100, 1000},          // within the remote slab
		{full - 500, 1000},   // across the remote/buffered boundary
		{full + 1234, 4096},  // within the buffered slab
		{2*full - 100, 200},  // across the buffered/tail boundary
		{size - 345, 345},    // end of the tail
		{0, 1},               // first byte
		{size - 1, 1},        // last byte
		{full - 1, full + 2}, // spanning all three slabs
	}

	for _, r := range ranges {
		mustReadRange(t, ctx, c, acc, path, content, r.offset, r.length)
	}

	// Let the remaining full slab upload and verify the same ranges again.
	backend.allowUploads(1)
	waitForMixedState(t, db, acc, share.Name, path, 2, 1)

	for _, r := range ranges {
		mustReadRange(t, ctx, c, acc, path, content, r.offset, r.length)
	}
}

// TestIndexdClient_SlabDownloadRetry covers retrying a slab download that reached too few hosts.
func TestIndexdClient_SlabDownloadRetry(t *testing.T) {
	shortage := fmt.Errorf("failed to download slab: %w", sdk.ErrNotEnoughShards)

	// setup uploads one full slab, so that reading it goes to the backend.
	setup := func(t *testing.T) (*IndexdClient, *fakeBackend, stores.Account, []byte) {
		ctx := context.Background()
		db := stores.NewTestStore(t, ctx)
		t.Cleanup(db.Close)

		acc := newTestAccount(t, db, "alice", "secret123")
		share := newTestShare(t, db, "testshare")
		grantFullAccess(t, db, share, acc)

		backend := newFakeBackend()
		c := newIndexdClient(db, backend, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false).(*IndexdClient)
		t.Cleanup(func() { _ = c.Close() })
		c.slabRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}

		content := frand.Bytes(int(proto.SectorSize))
		uploadFile(t, ctx, c, acc, "slab.bin", content)
		waitForMixedState(t, db, acc, share.Name, "slab.bin", 1, 0)

		return c, backend, acc, content
	}

	read := func(ctx context.Context, c *IndexdClient, acc stores.Account, n int) ([]byte, error) {
		var buf bytes.Buffer
		err := c.Read(ctx, acc, "slab.bin", 0, uint64(n), &buf)
		return buf.Bytes(), err
	}

	t.Run("a passing shortage is retried", func(t *testing.T) {
		c, backend, acc, content := setup(t)
		before := backend.downloadAttempts()
		backend.failDownloads(shortage, shortage)

		got, err := read(context.Background(), c, acc, len(content))
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if !bytes.Equal(got, content) {
			t.Fatal("the data read differs from what was written, stray bytes of a failed attempt included")
		}
		if n := backend.downloadAttempts() - before; n != 3 {
			t.Errorf("%d attempts, want 3", n)
		}
	})

	t.Run("a lasting shortage fails once the retries run out", func(t *testing.T) {
		c, backend, acc, content := setup(t)
		before := backend.downloadAttempts()
		backend.failDownloads(shortage, shortage, shortage, shortage)

		if _, err := read(context.Background(), c, acc, len(content)); !errors.Is(err, sdk.ErrNotEnoughShards) {
			t.Fatalf("Read: %v, want ErrNotEnoughShards", err)
		}
		if n := backend.downloadAttempts() - before; n != 3 {
			t.Errorf("%d attempts, want 3", n)
		}
	})

	t.Run("other errors are not retried", func(t *testing.T) {
		c, backend, acc, content := setup(t)
		before := backend.downloadAttempts()
		backend.failDownloads(errors.New("object not found"))

		if _, err := read(context.Background(), c, acc, len(content)); err == nil {
			t.Fatal("Read succeeded, want the error")
		}
		if n := backend.downloadAttempts() - before; n != 1 {
			t.Errorf("%d attempts, want 1", n)
		}
	})

	t.Run("a cancelled read stops waiting to retry", func(t *testing.T) {
		c, backend, acc, content := setup(t)
		c.slabRetryDelays = []time.Duration{time.Hour}
		backend.failDownloads(shortage)

		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)

		start := time.Now()
		if _, err := read(ctx, c, acc, len(content)); !errors.Is(err, context.Canceled) {
			t.Fatalf("Read: %v, want context.Canceled", err)
		}
		if waited := time.Since(start); waited > 2*time.Second {
			t.Errorf("the cancelled read took %v to return", waited)
		}
	})
}

func mustReadRange(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string, content []byte, offset, length uint64) {
	t.Helper()

	var buf bytes.Buffer
	if err := c.Read(ctx, acc, path, offset, length, &buf); err != nil {
		t.Fatalf("Read(%s, %d, %d): %v", path, offset, length, err)
	}

	want := content[offset : offset+length]
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("Read(%s, %d, %d) mismatch: got %d bytes, want %d bytes", path, offset, length, len(buf.Bytes()), len(want))
	}
}

func TestIndexdClient_DeleteDuringMixedUpload(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newGatedFakeBackend()
	c := newIndexdClient(db, backend, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	content := makeLargeMixedContent()
	path := "big-delete.bin"

	uploadID, err := c.StartUpload(ctx, acc, path)
	if err != nil {
		t.Fatalf("StartUpload: %v", err)
	}

	uploadInThreeChunks(t, ctx, c, path, uploadID, content)

	if err := c.FinishUpload(ctx, path, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload: %v", err)
	}

	waitForMixedState(t, db, acc, share.Name, path, 0, 3)
	mustReadFull(t, ctx, c, acc, path, content)

	// Allow just one slab to upload.
	backend.allowUploads(1)
	waitForMixedState(t, db, acc, share.Name, path, 1, 2)
	mustReadFull(t, ctx, c, acc, path, content)

	// Delete while some slabs are still local.
	if err := c.Delete(ctx, acc, path, false); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	waitForObjectNotFound(t, ctx, c, acc, path)

	// Reading after delete must fail.
	var buf bytes.Buffer
	err = c.Read(ctx, acc, path, 0, uint64(len(content)), &buf)
	if !errors.Is(err, stores.ErrNotFound) {
		t.Fatalf("expected Read after delete to return ErrNotFound, got %v", err)
	}

	// Even if uploads are later unlocked, the file must stay gone.
	backend.allowUploads(10)
	waitForObjectNotFound(t, ctx, c, acc, path)
}

func TestIndexdClient_RenameDirectoryDuringMixedUpload(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newGatedFakeBackend()
	c := newIndexdClient(db, backend, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	dir := "docs"
	if err := c.MakeDirectory(ctx, acc, dir); err != nil {
		t.Fatalf("MakeDirectory: %v", err)
	}

	content := makeLargeMixedContent()
	origPath := "docs/big.bin"

	uploadID, err := c.StartUpload(ctx, acc, origPath)
	if err != nil {
		t.Fatalf("StartUpload: %v", err)
	}

	uploadInThreeChunks(t, ctx, c, origPath, uploadID, content)

	if err := c.FinishUpload(ctx, origPath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload: %v", err)
	}

	// Initially all slabs are still local.
	waitForMixedState(t, db, acc, share.Name, origPath, 0, 3)
	mustReadFull(t, ctx, c, acc, origPath, content)

	// Let one full slab upload.
	backend.allowUploads(1)
	waitForMixedState(t, db, acc, share.Name, origPath, 1, 2)
	mustReadFull(t, ctx, c, acc, origPath, content)

	// Rename the directory while upload is still in progress.
	newDir := "docs-renamed"
	if err := c.Rename(ctx, acc, dir, newDir, true, false); err != nil {
		t.Fatalf("Rename(dir): %v", err)
	}

	// Old path should disappear.
	waitForObjectNotFound(t, ctx, c, acc, origPath)

	// New file path should remain fully readable.
	newPath := "docs-renamed/big.bin"
	mustReadFull(t, ctx, c, acc, newPath, content)

	// Metadata should have moved with the renamed directory.
	waitForMixedState(t, db, acc, share.Name, newPath, 1, 2)

	// Let the remaining full slab upload.
	backend.allowUploads(1)

	// Final state: 2 remote slabs, 1 short local tail.
	waitForMixedState(t, db, acc, share.Name, newPath, 2, 1)
	mustReadFull(t, ctx, c, acc, newPath, content)
}

func TestIndexdClient_OverwriteFileDuringMixedUpload(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newGatedFakeBackend()
	c := newIndexdClient(db, backend, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	origContent := []byte("old content")
	targetPath := "overwrite.bin"

	uploadID, err := c.StartUpload(ctx, acc, targetPath)
	if err != nil {
		t.Fatalf("StartUpload(original): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(origContent), targetPath, uploadID, 1, 0, uint64(len(origContent))); err != nil {
		t.Fatalf("Write(original): %v", err)
	}
	if err := c.FinishUpload(ctx, targetPath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(original): %v", err)
	}
	waitForRead(t, ctx, c, acc, targetPath, origContent)
	mustReadEquals(t, ctx, c, acc, targetPath, origContent)

	// Upload replacement content under a temp name.
	newContent := makeLargeMixedContent()
	tempPath := "temp.bin"

	uploadID, err = c.StartUpload(ctx, acc, tempPath)
	if err != nil {
		t.Fatalf("StartUpload(replacement): %v", err)
	}

	uploadInThreeChunks(t, ctx, c, tempPath, uploadID, newContent)

	if err := c.FinishUpload(ctx, tempPath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(replacement): %v", err)
	}

	// Initially all three slabs are local.
	waitForMixedState(t, db, acc, share.Name, tempPath, 0, 3)
	mustReadFull(t, ctx, c, acc, tempPath, newContent)

	// Let one full slab upload.
	backend.allowUploads(1)
	waitForMixedState(t, db, acc, share.Name, tempPath, 1, 2)
	mustReadFull(t, ctx, c, acc, tempPath, newContent)

	// Overwrite the existing file with `force=true` mid-upload.
	if err := c.Rename(ctx, acc, tempPath, targetPath, false, true); err != nil {
		t.Fatalf("Rename(force overwrite): %v", err)
	}

	// The old content should become inaccessible.
	mustNotReadEquals(t, ctx, c, acc, targetPath, origContent)

	// The temp path should disappear.
	waitForObjectNotFound(t, ctx, c, acc, tempPath)

	// The target path should now return the new content immediately.
	mustReadFull(t, ctx, c, acc, targetPath, newContent)

	// And it should still be mid-upload.
	waitForMixedState(t, db, acc, share.Name, targetPath, 1, 2)

	// Let the remaining full slab upload.
	backend.allowUploads(1)

	// Final state: 2 remote slabs, 1 short local tail.
	waitForMixedState(t, db, acc, share.Name, targetPath, 1, 2)
	mustReadFull(t, ctx, c, acc, targetPath, newContent)
}

func mustNotReadEquals(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string, notWant []byte) {
	t.Helper()

	var buf bytes.Buffer
	if err := c.Read(ctx, acc, path, 0, uint64(len(notWant)), &buf); err != nil {
		t.Fatalf("Read(%s): %v", path, err)
	}
	if bytes.Equal(buf.Bytes(), notWant) {
		t.Fatalf("Read(%s) unexpectedly matched old content", path)
	}
}

func newTestWorkgroup(t *testing.T, db *stores.Database) stores.Workgroup {
	t.Helper()

	u := uuid.New()
	if err := db.AddWorkgroup(stores.Workgroup{UUID: u}); err != nil {
		t.Fatalf("AddWorkgroup: %v", err)
	}
	got, err := db.FindWorkgroup(u)
	if err != nil {
		t.Fatalf("FindWorkgroup: %v", err)
	}
	if got.ID == 0 {
		t.Fatalf("FindWorkgroup returned empty workgroup for %s", u)
	}
	return got
}

func newTestWorkgroupWithPublicDirs(t *testing.T, db *stores.Database, dirs ...stores.PublicDir) stores.Workgroup {
	t.Helper()

	u := uuid.New()
	if err := db.AddWorkgroup(stores.Workgroup{UUID: u, PublicDirs: dirs}); err != nil {
		t.Fatalf("AddWorkgroup: %v", err)
	}
	got, err := db.FindWorkgroup(u)
	if err != nil {
		t.Fatalf("FindWorkgroup: %v", err)
	}
	if got.ID == 0 {
		t.Fatalf("FindWorkgroup returned empty workgroup for %s", u)
	}
	return got
}

func newTestAccountInWorkgroup(t *testing.T, db *stores.Database, username, password string, wg stores.Workgroup) stores.Account {
	t.Helper()

	acc := stores.Account{
		Username:  username,
		Password:  password,
		Workgroup: wg.UUID.String(),
	}
	if err := db.AddAccount(acc); err != nil {
		t.Fatalf("AddAccount(%s): %v", username, err)
	}
	got, err := db.FindAccount(username, wg.UUID.String())
	if err != nil {
		t.Fatalf("FindAccount(%s): %v", username, err)
	}
	if got.ID == 0 {
		t.Fatalf("FindAccount returned empty account for %s", username)
	}
	return got
}

// workgroupID returns the numeric ID of the account's workgroup, which the
// client under test is bound to for claiming upload jobs.
func workgroupID(t *testing.T, db *stores.Database, acc stores.Account) int {
	t.Helper()

	u, err := uuid.Parse(acc.Workgroup)
	if err != nil {
		t.Fatalf("parse workgroup UUID %q: %v", acc.Workgroup, err)
	}
	wg, err := db.FindWorkgroup(u)
	if err != nil {
		t.Fatalf("FindWorkgroup(%s): %v", u, err)
	}
	return wg.ID
}

func mustNotFound(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string, size int) {
	t.Helper()

	var buf bytes.Buffer
	err := c.Read(ctx, acc, path, 0, uint64(size), &buf)
	if !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("Read(%s) as %s: expected ErrNotFound, got %v", path, acc.Username, err)
	}
}

// TestIndexdClient_CrossWorkgroupIsolation verifies that files uploaded by an
// account in one workgroup are never visible to an account in a different
// workgroup, even when both are connected to the same share.
func TestIndexdClient_CrossWorkgroupIsolation(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg1 := newTestWorkgroup(t, db)
	wg2 := newTestWorkgroup(t, db)
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg1)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg2)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg1.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	content := []byte("alice's secret data")
	path := "secret.txt"

	uploadID, err := c.StartUpload(ctx, alice, path)
	if err != nil {
		t.Fatalf("StartUpload: %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), path, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := c.FinishUpload(ctx, path, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload: %v", err)
	}
	waitForRead(t, ctx, c, alice, path, content)

	mustReadEquals(t, ctx, c, alice, path, content)
	mustNotFound(t, ctx, c, bob, path, len(content))
}

// TestIndexdClient_WithinWorkgroupPrivacy verifies that files in private
// directories (the default) are invisible to other accounts in the same
// workgroup, and that root-level files are always private.
func TestIndexdClient_WithinWorkgroupPrivacy(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg := newTestWorkgroup(t, db)
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	content := []byte("alice's private content")

	// Upload to root (directory_id = NULL, always private).
	rootPath := "root.txt"
	uploadID, err := c.StartUpload(ctx, alice, rootPath)
	if err != nil {
		t.Fatalf("StartUpload(root): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), rootPath, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(root): %v", err)
	}
	if err := c.FinishUpload(ctx, rootPath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(root): %v", err)
	}
	waitForRead(t, ctx, c, alice, rootPath, content)

	// Upload to a private directory (MakeDirectory always sets private=true).
	if err := c.MakeDirectory(ctx, alice, "private-dir"); err != nil {
		t.Fatalf("MakeDirectory: %v", err)
	}
	dirPath := "private-dir/file.txt"
	uploadID, err = c.StartUpload(ctx, alice, dirPath)
	if err != nil {
		t.Fatalf("StartUpload(dir): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), dirPath, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(dir): %v", err)
	}
	if err := c.FinishUpload(ctx, dirPath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(dir): %v", err)
	}
	waitForRead(t, ctx, c, alice, dirPath, content)

	mustReadEquals(t, ctx, c, alice, rootPath, content)
	mustReadEquals(t, ctx, c, alice, dirPath, content)

	mustNotFound(t, ctx, c, bob, rootPath, len(content))
	mustNotFound(t, ctx, c, bob, dirPath, len(content))
}

// TestIndexdClient_WithinWorkgroupPublicDirectory verifies that files in a
// public directory (private=false) are visible to all accounts in the same
// workgroup, while a private directory in the same workgroup remains hidden.
func TestIndexdClient_WithinWorkgroupPublicDirectory(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg := newTestWorkgroup(t, db)
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	// Create a public directory directly via the store. This workgroup has no PublicDirs
	// configured, so MakeDirectory would produce a private dir; bypassing it lets the
	// test focus on the visibility SQL rather than the name-matching logic.
	if err := db.CreateDirectory(alice, share.Name, "/shared", false, false); err != nil {
		t.Fatalf("CreateDirectory(public): %v", err)
	}

	content := []byte("shared content")
	sharedPath := "shared/file.txt"

	uploadID, err := c.StartUpload(ctx, alice, sharedPath)
	if err != nil {
		t.Fatalf("StartUpload(shared): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), sharedPath, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(shared): %v", err)
	}
	if err := c.FinishUpload(ctx, sharedPath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(shared): %v", err)
	}
	waitForRead(t, ctx, c, alice, sharedPath, content)

	mustReadEquals(t, ctx, c, alice, sharedPath, content)
	mustReadEquals(t, ctx, c, bob, sharedPath, content)

	// Verify a private directory in the same workgroup still hides its files from bob.
	if err := c.MakeDirectory(ctx, alice, "private-dir"); err != nil {
		t.Fatalf("MakeDirectory(private): %v", err)
	}
	privatePath := "private-dir/secret.txt"
	uploadID, err = c.StartUpload(ctx, alice, privatePath)
	if err != nil {
		t.Fatalf("StartUpload(private): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), privatePath, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(private): %v", err)
	}
	if err := c.FinishUpload(ctx, privatePath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(private): %v", err)
	}
	waitForRead(t, ctx, c, alice, privatePath, content)

	mustReadEquals(t, ctx, c, alice, privatePath, content)
	mustNotFound(t, ctx, c, bob, privatePath, len(content))
}

// TestIndexdClient_MakeDirectoryAutoPublic verifies that MakeDirectory creates a
// non-private directory when its name matches the workgroup's PublicDirs list,
// making files inside visible to all workgroup members, while a non-matching
// directory name still results in a private directory.
func TestIndexdClient_MakeDirectoryAutoPublic(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg := newTestWorkgroupWithPublicDirs(t, db, stores.PublicDir{Path: "shared"})
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	// "shared" is in PublicDirs so MakeDirectory must create a non-private directory.
	if err := c.MakeDirectory(ctx, alice, "shared"); err != nil {
		t.Fatalf("MakeDirectory(shared): %v", err)
	}

	content := []byte("workgroup content")
	sharedPath := "shared/file.txt"
	uploadID, err := c.StartUpload(ctx, alice, sharedPath)
	if err != nil {
		t.Fatalf("StartUpload(shared): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), sharedPath, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(shared): %v", err)
	}
	if err := c.FinishUpload(ctx, sharedPath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(shared): %v", err)
	}
	waitForRead(t, ctx, c, alice, sharedPath, content)

	mustReadEquals(t, ctx, c, alice, sharedPath, content)
	mustReadEquals(t, ctx, c, bob, sharedPath, content)

	// "other" is not in PublicDirs, so it stays private.
	if err := c.MakeDirectory(ctx, alice, "other"); err != nil {
		t.Fatalf("MakeDirectory(other): %v", err)
	}
	privatePath := "other/secret.txt"
	uploadID, err = c.StartUpload(ctx, alice, privatePath)
	if err != nil {
		t.Fatalf("StartUpload(private): %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), privatePath, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(private): %v", err)
	}
	if err := c.FinishUpload(ctx, privatePath, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(private): %v", err)
	}
	waitForRead(t, ctx, c, alice, privatePath, content)

	mustReadEquals(t, ctx, c, alice, privatePath, content)
	mustNotFound(t, ctx, c, bob, privatePath, len(content))
}

// TestIndexdClient_PublicDirCaseSensitivity verifies that the CaseSensitive flag
// of a public folder controls whether the directory-name comparison is exact.
func TestIndexdClient_PublicDirCaseSensitivity(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	content := []byte("test data")

	t.Run("case-insensitive matches uppercase name", func(t *testing.T) {
		share := newTestShare(t, db, "share-ci")
		wg := newTestWorkgroupWithPublicDirs(t, db, stores.PublicDir{Path: "shared"})
		alice := newTestAccountInWorkgroup(t, db, "alice-ci", "secret", wg)
		bob := newTestAccountInWorkgroup(t, db, "bob-ci", "secret", wg)
		grantFullAccess(t, db, share, alice)
		grantFullAccess(t, db, share, bob)

		c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
		t.Cleanup(func() { _ = c.Close() })

		// "SHARED" should match "shared" in PublicDirs when case-insensitive.
		if err := c.MakeDirectory(ctx, alice, "SHARED"); err != nil {
			t.Fatalf("MakeDirectory: %v", err)
		}
		path := "SHARED/file.txt"
		uploadID, err := c.StartUpload(ctx, alice, path)
		if err != nil {
			t.Fatalf("StartUpload: %v", err)
		}
		if _, err := c.Write(ctx, bytes.NewReader(content), path, uploadID, 1, 0, uint64(len(content))); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := c.FinishUpload(ctx, path, uploadID, nil); err != nil {
			t.Fatalf("FinishUpload: %v", err)
		}
		waitForRead(t, ctx, c, alice, path, content)

		mustReadEquals(t, ctx, c, bob, path, content)
	})

	t.Run("case-sensitive does not match uppercase name", func(t *testing.T) {
		share := newTestShare(t, db, "share-cs")
		wg := newTestWorkgroupWithPublicDirs(t, db, stores.PublicDir{Path: "shared", CaseSensitive: true})
		alice := newTestAccountInWorkgroup(t, db, "alice-cs", "secret", wg)
		bob := newTestAccountInWorkgroup(t, db, "bob-cs", "secret", wg)
		grantFullAccess(t, db, share, alice)
		grantFullAccess(t, db, share, bob)

		c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
		t.Cleanup(func() { _ = c.Close() })

		// "SHARED" must not match "shared" in PublicDirs when case-sensitive.
		if err := c.MakeDirectory(ctx, alice, "SHARED"); err != nil {
			t.Fatalf("MakeDirectory: %v", err)
		}
		path := "SHARED/file.txt"
		uploadID, err := c.StartUpload(ctx, alice, path)
		if err != nil {
			t.Fatalf("StartUpload: %v", err)
		}
		if _, err := c.Write(ctx, bytes.NewReader(content), path, uploadID, 1, 0, uint64(len(content))); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := c.FinishUpload(ctx, path, uploadID, nil); err != nil {
			t.Fatalf("FinishUpload: %v", err)
		}
		waitForRead(t, ctx, c, alice, path, content)

		mustNotFound(t, ctx, c, bob, path, len(content))
	})
}

// TestIndexdClient_PublicDirCrossWorkgroupIsolation verifies that a public
// directory (created via PublicDirs name-matching) in one workgroup is invisible
// to accounts that belong to a different workgroup.
func TestIndexdClient_PublicDirCrossWorkgroupIsolation(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg1 := newTestWorkgroupWithPublicDirs(t, db, stores.PublicDir{Path: "shared"})
	wg2 := newTestWorkgroup(t, db)
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg1)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg2)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg1.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	if err := c.MakeDirectory(ctx, alice, "shared"); err != nil {
		t.Fatalf("MakeDirectory(shared): %v", err)
	}

	content := []byte("wg1 only content")
	path := "shared/file.txt"
	uploadID, err := c.StartUpload(ctx, alice, path)
	if err != nil {
		t.Fatalf("StartUpload: %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), path, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := c.FinishUpload(ctx, path, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload: %v", err)
	}
	waitForRead(t, ctx, c, alice, path, content)

	mustReadEquals(t, ctx, c, alice, path, content)
	// Bob belongs to a different workgroup and must not see Alice's public dir.
	mustNotFound(t, ctx, c, bob, path, len(content))
}

// uploadFile uploads content to path as acc and waits until it can be read back.
func uploadFile(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string, content []byte) {
	t.Helper()

	uploadID, err := c.StartUpload(ctx, acc, path)
	if err != nil {
		t.Fatalf("StartUpload(%s) as %s: %v", path, acc.Username, err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(content), path, uploadID, 1, 0, uint64(len(content))); err != nil {
		t.Fatalf("Write(%s) as %s: %v", path, acc.Username, err)
	}
	if err := c.FinishUpload(ctx, path, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(%s) as %s: %v", path, acc.Username, err)
	}
	waitForRead(t, ctx, c, acc, path, content)
}

// TestIndexdClient_ReadOnlyPublicDir verifies that a file in a read-only public
// folder stays readable for the whole workgroup but may only be deleted,
// renamed over, or overwritten by the account that owns it.
func TestIndexdClient_ReadOnlyPublicDir(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg := newTestWorkgroupWithPublicDirs(t, db, stores.PublicDir{Path: "readonly", ReadOnly: true})
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	if err := c.MakeDirectory(ctx, alice, "readonly"); err != nil {
		t.Fatalf("MakeDirectory: %v", err)
	}

	content := []byte("alice's shared report")
	path := "readonly/report.txt"
	uploadFile(t, ctx, c, alice, path, content)

	// The folder is public, so bob sees the file.
	mustReadEquals(t, ctx, c, bob, path, content)

	// The folder is read-only, so bob may neither delete nor overwrite the file.
	if err := c.Delete(ctx, bob, path, false); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("Delete as bob: expected ErrNotFound, got %v", err)
	}
	if _, err := c.StartUpload(ctx, bob, path); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("StartUpload as bob: expected ErrNotFound, got %v", err)
	}
	mustReadEquals(t, ctx, c, bob, path, content)

	// Alice, who owns the file, may overwrite it.
	updated := []byte("alice's revised report")
	uploadFile(t, ctx, c, alice, path, updated)
	mustReadEquals(t, ctx, c, bob, path, updated)
	content = updated

	// Bob may still place his own file into the folder, and alice can read it.
	bobContent := []byte("bob's own notes")
	bobPath := "readonly/notes.txt"
	uploadFile(t, ctx, c, bob, bobPath, bobContent)
	mustReadEquals(t, ctx, c, alice, bobPath, bobContent)

	// Bob may not rename his own file over alice's; both files stay intact.
	if err := c.Rename(ctx, bob, bobPath, path, false, true); !errors.Is(err, stores.ErrAccessDenied) {
		t.Errorf("Rename as bob over alice's file: expected ErrAccessDenied, got %v", err)
	}
	mustReadEquals(t, ctx, c, alice, path, content)
	mustReadEquals(t, ctx, c, bob, bobPath, bobContent)

	// Alice, who owns the file, may delete it.
	if err := c.Delete(ctx, alice, path, false); err != nil {
		t.Fatalf("Delete as alice: %v", err)
	}
	mustNotFound(t, ctx, c, alice, path, len(content))
}

// TestIndexdClient_RewritablePublicDir verifies that in a public folder that is
// not read-only, any member of the workgroup may delete and rename over the
// files of the other members.
func TestIndexdClient_RewritablePublicDir(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg := newTestWorkgroupWithPublicDirs(t, db, stores.PublicDir{Path: "shared"})
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	if err := c.MakeDirectory(ctx, alice, "shared"); err != nil {
		t.Fatalf("MakeDirectory: %v", err)
	}

	content := []byte("alice's draft")
	path := "shared/draft.txt"
	uploadFile(t, ctx, c, alice, path, content)
	mustReadEquals(t, ctx, c, bob, path, content)

	// Bob overwrites alice's file.
	bobContent := []byte("bob's revision")
	uploadFile(t, ctx, c, bob, path, bobContent)
	mustReadEquals(t, ctx, c, alice, path, bobContent)

	// Bob also renames another of his files over it.
	renamed := []byte("bob's second revision")
	bobPath := "shared/revision.txt"
	uploadFile(t, ctx, c, bob, bobPath, renamed)
	if err := c.Rename(ctx, bob, bobPath, path, false, true); err != nil {
		t.Fatalf("Rename as bob: %v", err)
	}
	mustReadEquals(t, ctx, c, alice, path, renamed)
	bobContent = renamed

	// Bob deletes the file, too.
	if err := c.Delete(ctx, bob, path, false); err != nil {
		t.Fatalf("Delete as bob: %v", err)
	}
	mustNotFound(t, ctx, c, alice, path, len(bobContent))
}

// TestIndexdClient_OverwriteOwnFile verifies that a file can be uploaded again
// after a previous upload to the same path has been finalized. The uploads entry
// of the finished upload lingers until its buffered slabs reach the Sia network,
// and must not be mistaken for an upload that is still in flight.
func TestIndexdClient_OverwriteOwnFile(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	c := newIndexdClient(db, newFakeBackend(), share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	path := "file.txt"
	uploadFile(t, ctx, c, acc, path, []byte("first revision"))

	second := []byte("second revision")
	uploadFile(t, ctx, c, acc, path, second)
	mustReadEquals(t, ctx, c, acc, path, second)

	// A second upload to a path that already has one in flight is still refused.
	inFlight, err := c.StartUpload(ctx, acc, "pending.txt")
	if err != nil {
		t.Fatalf("StartUpload(pending): %v", err)
	}
	if _, err := c.StartUpload(ctx, acc, "pending.txt"); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("StartUpload(pending) while in flight: expected ErrNotFound, got %v", err)
	}
	if err := c.AbortUpload(ctx, "pending.txt", inFlight); err != nil {
		t.Fatalf("AbortUpload(pending): %v", err)
	}
}

// TestIndexdClient_UpdateWorkgroupRestampsDirectories verifies that changing the
// public folders of a workgroup also re-applies them to the folders that already
// exist, so that a folder can be shared, switched to read-only, and made private
// again after it has been created.
func TestIndexdClient_UpdateWorkgroupRestampsDirectories(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg := newTestWorkgroup(t, db)
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	// The workgroup has no public folders yet, so the directory starts private.
	if err := c.MakeDirectory(ctx, alice, "team"); err != nil {
		t.Fatalf("MakeDirectory: %v", err)
	}

	content := []byte("team content")
	path := "team/notes.txt"
	uploadFile(t, ctx, c, alice, path, content)
	mustNotFound(t, ctx, c, bob, path, len(content))

	setPublicDirs := func(dirs ...stores.PublicDir) {
		t.Helper()
		wg.PublicDirs = dirs
		if err := db.UpdateWorkgroup(wg); err != nil {
			t.Fatalf("UpdateWorkgroup: %v", err)
		}
	}

	// Sharing the folder makes the existing file visible to the workgroup, and
	// rewritable, since the entry is not read-only.
	setPublicDirs(stores.PublicDir{Path: "team"})
	mustReadEquals(t, ctx, c, bob, path, content)

	// Switching the entry to read-only protects the existing file from bob.
	setPublicDirs(stores.PublicDir{Path: "team", ReadOnly: true})
	mustReadEquals(t, ctx, c, bob, path, content)
	if err := c.Delete(ctx, bob, path, false); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("Delete as bob: expected ErrNotFound, got %v", err)
	}

	// A case-sensitive entry that no longer matches makes the folder private.
	setPublicDirs(stores.PublicDir{Path: "TEAM", ReadOnly: true, CaseSensitive: true})
	mustNotFound(t, ctx, c, bob, path, len(content))

	// Dropping the list entirely leaves the folder private, too.
	setPublicDirs(stores.PublicDir{Path: "team"})
	mustReadEquals(t, ctx, c, bob, path, content)
	setPublicDirs()
	mustNotFound(t, ctx, c, bob, path, len(content))

	// Alice, who owns the folder, keeps her access throughout.
	mustReadEquals(t, ctx, c, alice, path, content)
}

// TestIndexdClient_RenamePublicDirMovesAllContents verifies that renaming a
// public folder also moves the entries the caller may not touch directly: the
// files of the other members and their read-only subfolders have to follow the
// renamed folder instead of keeping their old paths.
func TestIndexdClient_RenamePublicDirMovesAllContents(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg := newTestWorkgroupWithPublicDirs(t, db,
		stores.PublicDir{Path: "shared"},
		stores.PublicDir{Path: "ro", ReadOnly: true},
	)
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	// Alice sets up a public folder holding one of her files and a read-only
	// subfolder with another one.
	if err := c.MakeDirectory(ctx, alice, "shared"); err != nil {
		t.Fatalf("MakeDirectory(shared): %v", err)
	}
	if err := c.MakeDirectory(ctx, alice, "shared/ro"); err != nil {
		t.Fatalf("MakeDirectory(shared/ro): %v", err)
	}
	doc := []byte("alice's document")
	report := []byte("alice's report")
	uploadFile(t, ctx, c, alice, "shared/doc.txt", doc)
	uploadFile(t, ctx, c, alice, "shared/ro/report.txt", report)

	// Bob may rename the folder, since it is public and not read-only.
	if err := c.Rename(ctx, bob, "shared", "team", true, false); err != nil {
		t.Fatalf("Rename as bob: %v", err)
	}

	// Everything inside moved along, for both members.
	mustReadEquals(t, ctx, c, alice, "team/doc.txt", doc)
	mustReadEquals(t, ctx, c, bob, "team/doc.txt", doc)
	mustReadEquals(t, ctx, c, alice, "team/ro/report.txt", report)
	mustReadEquals(t, ctx, c, bob, "team/ro/report.txt", report)
	mustNotFound(t, ctx, c, alice, "shared/doc.txt", len(doc))
	mustNotFound(t, ctx, c, alice, "shared/ro/report.txt", len(report))
}

// TestIndexdClient_DuplicatePublicDirEntries verifies that when the same path
// appears twice in the public folder list, the first entry decides the flags
// everywhere: in the stored list and on the directories it is applied to.
func TestIndexdClient_DuplicatePublicDirEntries(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	wg := newTestWorkgroup(t, db)
	alice := newTestAccountInWorkgroup(t, db, "alice", "secret", wg)
	bob := newTestAccountInWorkgroup(t, db, "bob", "secret", wg)

	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, alice)
	grantFullAccess(t, db, share, bob)

	c := newIndexdClient(db, newFakeBackend(), share.Name, wg.ID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	if err := c.MakeDirectory(ctx, alice, "dup"); err != nil {
		t.Fatalf("MakeDirectory: %v", err)
	}
	content := []byte("alice's file")
	path := "dup/file.txt"
	uploadFile(t, ctx, c, alice, path, content)

	// The first entry is not read-only and wins over the second.
	wg.PublicDirs = []stores.PublicDir{
		{Path: "dup"},
		{Path: "dup", ReadOnly: true},
	}
	if err := db.UpdateWorkgroup(wg); err != nil {
		t.Fatalf("UpdateWorkgroup: %v", err)
	}

	stored, err := db.FindWorkgroup(wg.UUID)
	if err != nil {
		t.Fatalf("FindWorkgroup: %v", err)
	}
	if len(stored.PublicDirs) != 1 || stored.PublicDirs[0].ReadOnly {
		t.Fatalf("stored config: want [{dup}], got %+v", stored.PublicDirs)
	}

	// The folder is stamped rewritable accordingly, so bob may delete
	// alice's file.
	if err := c.Delete(ctx, bob, path, false); err != nil {
		t.Fatalf("Delete as bob: %v", err)
	}
	mustNotFound(t, ctx, c, alice, path, len(content))
}

// uploadBuffered uploads a file in one part and finalizes it. A file smaller
// than a slab stays buffered in the database until it is packed.
func uploadBuffered(t *testing.T, ctx context.Context, c Client, acc stores.Account, path string, data []byte) {
	t.Helper()

	uploadID, err := c.StartUpload(ctx, acc, path)
	if err != nil {
		t.Fatalf("StartUpload(%s): %v", path, err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(data), path, uploadID, 1, 0, uint64(len(data))); err != nil {
		t.Fatalf("Write(%s): %v", path, err)
	}
	if err := c.FinishUpload(ctx, path, uploadID, nil); err != nil {
		t.Fatalf("FinishUpload(%s): %v", path, err)
	}
}

// waitForObjects waits until the backend holds the expected number of objects.
func waitForObjects(t *testing.T, fb *fakeBackend, want int) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		fb.mu.Lock()
		n := len(fb.objects)
		fb.mu.Unlock()

		if n == want {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	fb.mu.Lock()
	n := len(fb.objects)
	fb.mu.Unlock()
	t.Fatalf("timed out waiting for %d uploaded objects, got %d", want, n)
}

// TestIndexdClient_PackedSlab verifies that the pieces of several files that
// are each too small for a slab of their own are uploaded together as one
// packed slab, that every file still reads back whole, and that the slab is
// only unpinned once the last of those files is deleted.
func TestIndexdClient_PackedSlab(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	// With a single data shard, three files of this size stay buffered on
	// their own, while together they exceed one slab.
	slabSize := uint64(proto.SectorSize)
	size := slabSize/2 - slabSize/8

	names := []string{"a.bin", "b.bin", "c.bin"}
	contents := make(map[string][]byte, len(names))
	for _, name := range names {
		data := make([]byte, size)
		frand.Read(data)
		contents[name] = data
		uploadBuffered(t, ctx, c, acc, name, data)
	}

	// The three of them make exactly one packed slab, with the tail of the
	// last file left over.
	waitForObjects(t, fb, 1)

	fb.mu.Lock()
	var packed []byte
	for _, data := range fb.objects {
		packed = data
	}
	fb.mu.Unlock()

	if uint64(len(packed)) != slabSize {
		t.Fatalf("want a packed slab of %d bytes, got %d", slabSize, len(packed))
	}

	// Every file reads back whole, including the one that spans the packed
	// slab and the buffer holding its remainder.
	for _, name := range names {
		mustReadEquals(t, ctx, c, acc, name, contents[name])
	}

	// Deleting a file that shares the slab must not take the slab with it.
	for _, name := range names[:2] {
		if err := c.Delete(ctx, acc, name, false); err != nil {
			t.Fatalf("Delete(%s): %v", name, err)
		}
	}

	fb.mu.Lock()
	n := len(fb.objects)
	fb.mu.Unlock()
	if n != 1 {
		t.Fatalf("want the shared slab to survive, got %d objects", n)
	}
	mustReadEquals(t, ctx, c, acc, names[2], contents[names[2]])

	// Once the last file that references it is gone, so is the slab.
	if err := c.Delete(ctx, acc, names[2], false); err != nil {
		t.Fatalf("Delete(%s): %v", names[2], err)
	}
	waitForObjects(t, fb, 0)
}

// TestIndexdClient_PackedSlabRangedReads verifies that partial reads of files
// that share a packed slab return the right bytes. Their slices start at a
// non-zero offset within the slab, so a ranged read has to clip on top of that
// base rather than from the start of the slab.
func TestIndexdClient_PackedSlabRangedReads(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	// The same layout as TestIndexdClient_PackedSlab: three equal files, of
	// which the first two fit into the slab whole, while the third is split
	// between the slab and a buffer holding its tail.
	slabSize := uint64(proto.SectorSize)
	size := slabSize/2 - slabSize/8
	inSlab := slabSize - 2*size // the part of the third file that made it into the slab

	names := []string{"a.bin", "b.bin", "c.bin"}
	contents := make(map[string][]byte, len(names))
	for _, name := range names {
		data := make([]byte, size)
		frand.Read(data)
		contents[name] = data
		uploadBuffered(t, ctx, c, acc, name, data)
	}

	waitForObjects(t, fb, 1)

	// Wait until the metadata points at the uploaded slab, otherwise the reads
	// below would still be served from the buffers.
	waitForMixedState(t, db, acc, share.Name, "a.bin", 1, 0)
	waitForMixedState(t, db, acc, share.Name, "b.bin", 1, 0)
	waitForMixedState(t, db, acc, share.Name, "c.bin", 1, 1)

	// Make sure the packing came out as expected, so that the ranges below
	// really do read from the middle of the slab.
	if slices := mustGetMetadata(t, db, acc, share.Name, "b.bin", size); slices[0].Offset == 0 {
		t.Fatal("b.bin should start at a non-zero offset within the packed slab")
	}
	if slices := mustGetMetadata(t, db, acc, share.Name, "c.bin", size); len(slices) != 2 || slices[0].Length != inSlab {
		t.Fatalf("c.bin should be split into %d slab bytes and a buffered tail, got %d slices", inSlab, len(slices))
	}

	ranges := []struct {
		path           string
		offset, length uint64
	}{
		// The first file starts at the very beginning of the slab.
		{"a.bin", 0, size},
		{"a.bin", 0, 1},
		{"a.bin", 100, 1000},
		{"a.bin", size - 1, 1},

		// The second one sits in the middle of the slab, so every read has to
		// start from its own base offset.
		{"b.bin", 0, size},
		{"b.bin", 1, size - 2},
		{"b.bin", 0, 1},
		{"b.bin", size / 3, size / 3},
		{"b.bin", size - 1, 1},

		// The third one is split between the end of the slab and the buffer
		// holding its tail.
		{"c.bin", 0, size},
		{"c.bin", 10, inSlab - 20},
		{"c.bin", inSlab - 100, 200},
		{"c.bin", inSlab, size - inSlab},
		{"c.bin", inSlab + 5, 100},
		{"c.bin", size - 1, 1},
	}

	for _, r := range ranges {
		mustReadRange(t, ctx, c, acc, r.path, contents[r.path], r.offset, r.length)
	}

	// The same ranges must still hold once the other files that share the slab
	// are gone and only the third one keeps it pinned.
	for _, name := range names[:2] {
		if err := c.Delete(ctx, acc, name, false); err != nil {
			t.Fatalf("Delete(%s): %v", name, err)
		}
	}

	for _, r := range ranges {
		if r.path != "c.bin" {
			continue
		}
		mustReadRange(t, ctx, c, acc, r.path, contents[r.path], r.offset, r.length)
	}
}

func mustGetMetadata(t *testing.T, db *stores.Database, acc stores.Account, share, path string, size uint64) []stores.SlabSlice {
	t.Helper()

	slices, err := db.GetMetadata(acc, share, path, 0, size)
	if err != nil {
		t.Fatalf("GetMetadata(%s): %v", path, err)
	}
	if len(slices) == 0 {
		t.Fatalf("GetMetadata(%s): no slices", path)
	}

	return slices
}

// TestIndexdClient_PackedSlabUploadFailure verifies that a packed slab whose
// upload fails puts its pieces back in the queue, so that they are packed again
// once the storage backend recovers.
func TestIndexdClient_PackedSlabUploadFailure(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	fb := newFakeBackend()
	fb.failUploads(errors.New("backend is down"))

	c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	slabSize := uint64(proto.SectorSize)
	size := slabSize/2 - slabSize/8

	names := []string{"a.bin", "b.bin", "c.bin"}
	contents := make(map[string][]byte, len(names))
	for _, name := range names {
		data := make([]byte, size)
		frand.Read(data)
		contents[name] = data
		uploadBuffered(t, ctx, c, acc, name, data)
	}

	// Wait for the packer to have tried and failed at least once.
	deadline := time.Now().Add(10 * time.Second)
	for fb.uploadAttempts() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the packer to attempt an upload")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The files are readable throughout, straight from their buffers.
	for _, name := range names {
		mustReadEquals(t, ctx, c, acc, name, contents[name])
	}

	fb.failUploads(nil)
	waitForObjects(t, fb, 1)

	for _, name := range names {
		mustReadEquals(t, ctx, c, acc, name, contents[name])
	}
}

// startStuckUpload brings up a client whose backend blocks in the middle of an
// upload, and returns once a worker is in there. Closing such a client is what
// the two tests below are about, so none of them registers a cleanup that
// closes it: a Close that never returns would hang the whole test binary,
// which is the very failure being tested. A leaked worker costs nothing.
func startStuckUpload(t *testing.T, ctx context.Context, db *stores.Database, acc stores.Account, share, path string) (Client, *fakeBackend, []byte) {
	t.Helper()

	fb := newGatedFakeBackend()
	c := newIndexdClient(db, fb, share, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)

	// A full slab is uploaded as it is, without waiting to be packed.
	content := make([]byte, proto.SectorSize)
	frand.Read(content)
	uploadBuffered(t, ctx, c, acc, path, content)

	deadline := time.Now().Add(10 * time.Second)
	for fb.uploadAttempts() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the upload to start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	return c, fb, content
}

// mustClose closes the client in the background and fails if it does not return
// within the given time.
func mustClose(t *testing.T, c Client, within time.Duration) {
	t.Helper()

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()

	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(within):
		t.Fatalf("Close did not return within %s", within)
	}
}

// TestIndexdClient_CloseDrainsUpload verifies that closing a client lets an
// upload that is already in flight finish, so that the slab it is carrying is
// recorded rather than left behind unpinned.
func TestIndexdClient_CloseDrainsUpload(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	c, fb, content := startStuckUpload(t, ctx, db, acc, share.Name, "big.bin")

	// Let the upload through just after the shutdown has begun, well within
	// the drain window. Close has to wait for it rather than cancel it.
	go func() {
		time.Sleep(50 * time.Millisecond)
		fb.allowUploads(1)
	}()

	mustClose(t, c, 10*time.Second)

	slices := mustGetMetadata(t, db, acc, share.Name, "big.bin", uint64(len(content)))
	if len(slices) != 1 || slices[0].Key == (types.Hash256{}) {
		t.Fatalf("want the drained upload recorded as one slab, got %d slice(s)", len(slices))
	}

	fb.mu.Lock()
	n := len(fb.objects)
	fb.mu.Unlock()
	if n != 1 {
		t.Fatalf("want 1 uploaded object, got %d", n)
	}
}

// TestIndexdClient_CloseCancelsStuckUpload verifies that an upload that does not
// come back within the drain window does not hold up the shutdown: it is
// cancelled, and the piece it was carrying goes back into the queue for the
// next run to pick up.
func TestIndexdClient_CloseCancelsStuckUpload(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	c, fb, content := startStuckUpload(t, ctx, db, acc, share.Name, "big.bin")

	// The gate is never opened, so only the cancellation can end the upload.
	// The drain window is shortened to keep the test quick; the client is not
	// serving anyone else by this point, so nothing else observes it.
	c.(*IndexdClient).drainTimeout = 200 * time.Millisecond

	mustClose(t, c, 10*time.Second)

	// The cancelled upload left the file in its buffer rather than losing it,
	// so a later run can upload it again.
	slices := mustGetMetadata(t, db, acc, share.Name, "big.bin", uint64(len(content)))
	for _, s := range slices {
		if s.Key != (types.Hash256{}) {
			t.Fatal("the cancelled upload should not have been recorded as a slab")
		}
	}

	fb.mu.Lock()
	n := len(fb.objects)
	fb.mu.Unlock()
	if n != 0 {
		t.Fatalf("want no uploaded objects, got %d", n)
	}
}

// TestIndexdClient_PackedSlabFilesDeletedDuringUpload verifies that a packed
// slab whose every file is deleted while it is being uploaded does not stay
// pinned, since nothing references it by the time it lands.
func TestIndexdClient_PackedSlabFilesDeletedDuringUpload(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	fb := newGatedFakeBackend()
	c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	slabSize := uint64(proto.SectorSize)
	size := slabSize/2 - slabSize/8

	names := []string{"a.bin", "b.bin", "c.bin"}
	for _, name := range names {
		data := make([]byte, size)
		frand.Read(data)
		uploadBuffered(t, ctx, c, acc, name, data)
	}

	// Hold the packer in the backend, its pieces already claimed.
	deadline := time.Now().Add(10 * time.Second)
	for fb.uploadAttempts() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the packer to start an upload")
		}
		time.Sleep(10 * time.Millisecond)
	}

	for _, name := range names {
		if err := c.Delete(ctx, acc, name, false); err != nil {
			t.Fatalf("Delete(%s): %v", name, err)
		}
	}

	// Let the slab land on a share where none of its files exist any more.
	fb.allowUploads(1)

	deadline = time.Now().Add(10 * time.Second)
	for fb.deleteCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the orphaned packed slab to be deleted")
		}
		time.Sleep(10 * time.Millisecond)
	}

	fb.mu.Lock()
	n := len(fb.objects)
	fb.mu.Unlock()
	if n != 0 {
		t.Fatalf("want no objects left, got %d", n)
	}
}

// syncBuffer collects log output written from several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestCompleteWithRetry verifies that recording an uploaded slab is retried on
// transient failures, while a definite ErrNotFound is returned right away. A
// batch that fell out of the queue at claim time depends on this to not be
// abandoned over a database hiccup.
func TestCompleteWithRetry(t *testing.T) {
	t.Run("first try", func(t *testing.T) {
		var calls int
		if err := completeWithRetry(func() error {
			calls++
			return nil
		}); err != nil || calls != 1 {
			t.Fatalf("want success after 1 call, got err %v after %d calls", err, calls)
		}
	})

	t.Run("not found is definite", func(t *testing.T) {
		var calls int
		if err := completeWithRetry(func() error {
			calls++
			return stores.ErrNotFound
		}); !errors.Is(err, stores.ErrNotFound) || calls != 1 {
			t.Fatalf("want ErrNotFound after 1 call, got err %v after %d calls", err, calls)
		}
	})

	t.Run("transient failure", func(t *testing.T) {
		var calls int
		if err := completeWithRetry(func() error {
			calls++
			if calls == 1 {
				return errors.New("hiccup")
			}
			return nil
		}); err != nil || calls != 2 {
			t.Fatalf("want success after 2 calls, got err %v after %d calls", err, calls)
		}
	})

	t.Run("persistent failure", func(t *testing.T) {
		fail := errors.New("database is down")
		var calls int
		if err := completeWithRetry(func() error {
			calls++
			return fail
		}); !errors.Is(err, fail) || calls != completionAttempts {
			t.Fatalf("want %v after %d calls, got err %v after %d calls", fail, completionAttempts, err, calls)
		}
	})
}

// TestIndexdClient_LateCompletionSharedSlab verifies that a slab whose own
// files disappeared during the upload is only unpinned when no other file
// references its key. Slabs are content-addressed, so a duplicate file may
// legitimately hold the key of an upload whose file is already gone, and
// unpinning it then would destroy that file's data.
func TestIndexdClient_LateCompletionSharedSlab(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })
	ic := c.(*IndexdClient)

	// Upload a full-slab file and wait until its slab key is recorded.
	content := make([]byte, proto.SectorSize)
	frand.Read(content)
	uploadBuffered(t, ctx, c, acc, "a.bin", content)
	key := waitForSlabKey(t, db, acc, share.Name, "a.bin", uint64(len(content)))

	// A late completion of some other upload that produced the same key has
	// to leave the slab alone: a.bin references it.
	ic.dropSlabIfUnreferenced(ctx, key)
	if n := fb.deleteCount(); n != 0 {
		t.Fatalf("dropped a slab that a live file references")
	}
	mustReadEquals(t, ctx, c, acc, "a.bin", content)

	// A key that no file references is deleted as before.
	orphan, err := fb.Upload(ctx, bytes.NewReader([]byte("orphaned")), 1, 0, nil)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	ic.dropSlabIfUnreferenced(ctx, orphan)
	if n := fb.deleteCount(); n != 1 {
		t.Fatalf("want the orphaned slab deleted, got %d deletions", n)
	}
}

// waitForSlabKey waits until the file's single slab has been uploaded and
// recorded, and returns its key.
func waitForSlabKey(t *testing.T, db *stores.Database, acc stores.Account, share, path string, size uint64) types.Hash256 {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for {
		slabs, err := db.GetMetadata(acc, share, path, 0, size)
		if err == nil && len(slabs) == 1 && slabs[0].Key != (types.Hash256{}) {
			return slabs[0].Key
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the slab of %s to be recorded", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestIndexdClient_UnpinRetry verifies that a slab whose unpin could not reach
// the storage backend stays staged and is unpinned by the periodic retry, and
// that a staged slab whose key a live file references again is unstaged
// instead of unpinned.
// TestIndexdClient_OverwriteUnpinsTheOldSlab verifies that writing a file over
// the one that was there unpins the slab only the old one referenced, instead
// of leaving it pinned until an orphan scan finds it.
func TestIndexdClient_OverwriteUnpinsTheOldSlab(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	first := frand.Bytes(proto.SectorSize)
	uploadFile(t, ctx, c, acc, "doc.bin", first)
	old := waitForSlabKey(t, db, acc, share.Name, "doc.bin", uint64(len(first)))

	second := frand.Bytes(proto.SectorSize)
	uploadFile(t, ctx, c, acc, "doc.bin", second)
	if key := waitForSlabKey(t, db, acc, share.Name, "doc.bin", uint64(len(second))); key == old {
		t.Fatal("the rewritten file still points at the old slab")
	}

	if n := fb.deleteCount(); n != 1 {
		t.Fatalf("want the old slab unpinned once, got %d deletions", n)
	}
	fb.mu.Lock()
	_, still := fb.objects[old]
	fb.mu.Unlock()
	if still {
		t.Fatal("the old slab is still in the account")
	}
}

// TestIndexdClient_RenameOverUnpinsTheOldSlab verifies that renaming a file over
// another unpins the slab only the replaced file referenced.
func TestIndexdClient_RenameOverUnpinsTheOldSlab(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	content := frand.Bytes(proto.SectorSize)
	uploadFile(t, ctx, c, acc, "doc.bin", content)
	kept := waitForSlabKey(t, db, acc, share.Name, "doc.bin", uint64(len(content)))
	replaced := frand.Bytes(proto.SectorSize)
	uploadFile(t, ctx, c, acc, "doc.bin.tmp", replaced)
	old := waitForSlabKey(t, db, acc, share.Name, "doc.bin.tmp", uint64(len(replaced)))

	// The atomic save: the new contents go in under a temporary name and are
	// renamed over the file.
	if err := c.Rename(ctx, acc, "doc.bin.tmp", "doc.bin", false, true); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	mustReadEquals(t, ctx, c, acc, "doc.bin", replaced)

	if n := fb.deleteCount(); n != 1 {
		t.Fatalf("want the replaced file's slab unpinned once, got %d deletions", n)
	}
	fb.mu.Lock()
	_, keptStill := fb.objects[old]
	_, oldStill := fb.objects[kept]
	fb.mu.Unlock()
	if !keptStill || oldStill {
		t.Fatalf("want the slab of the new contents kept and the replaced one gone, got kept %v, replaced %v", keptStill, oldStill)
	}
}

// TestIndexdClient_UnpinOfAGoneSlabIsDone verifies that a slab the indexer no
// longer has counts as unpinned, rather than being asked about forever: a file
// restored from a catalog after its slabs were unpinned leaves such a slab
// behind when it is deleted again.
func TestIndexdClient_UnpinOfAGoneSlabIsDone(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	wgID := workgroupID(t, db, acc)
	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, wgID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })
	ic := c.(*IndexdClient)

	fb.failDeletes(fmt.Errorf("%w: it is gone already", errObjectNotFound))
	key := types.Hash256{42}
	if err := db.StageUnpin(share.Name, wgID, key); err != nil {
		t.Fatalf("StageUnpin: %v", err)
	}
	ic.retryPendingUnpins(ctx)
	if staged, err := db.PendingUnpins(share.Name, wgID); err != nil || len(staged) != 0 {
		t.Errorf("a slab the indexer does not have is still staged: %v, %v", staged, err)
	}
}

func TestIndexdClient_UnpinRetry(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	wgID := workgroupID(t, db, acc)
	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, wgID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })
	ic := c.(*IndexdClient)

	content := make([]byte, proto.SectorSize)
	frand.Read(content)
	uploadBuffered(t, ctx, c, acc, "a.bin", content)
	waitForSlabKey(t, db, acc, share.Name, "a.bin", uint64(len(content)))

	// The backend is down when the file is deleted: the file is gone, but
	// its slab stays pinned and staged for retry.
	fb.failDeletes(errors.New("backend is down"))
	if err := c.Delete(ctx, acc, "a.bin", false); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	waitForObjects(t, fb, 1)
	staged, err := db.PendingUnpins(share.Name, wgID)
	if err != nil || len(staged) != 1 {
		t.Fatalf("want 1 staged unpin, got %v, %v", staged, err)
	}

	// Once the backend is back, the periodic retry unpins and confirms.
	fb.failDeletes(nil)
	ic.retryPendingUnpins(ctx)
	waitForObjects(t, fb, 0)
	if staged, err := db.PendingUnpins(share.Name, wgID); err != nil || len(staged) != 0 {
		t.Fatalf("want no staged unpins left, got %v, %v", staged, err)
	}

	// A staged slab whose key a live file references is unstaged untouched.
	content2 := make([]byte, proto.SectorSize)
	frand.Read(content2)
	uploadBuffered(t, ctx, c, acc, "b.bin", content2)
	key := waitForSlabKey(t, db, acc, share.Name, "b.bin", uint64(len(content2)))

	if err := db.StageUnpin(share.Name, wgID, key); err != nil {
		t.Fatalf("StageUnpin: %v", err)
	}
	ic.retryPendingUnpins(ctx)
	if staged, err := db.PendingUnpins(share.Name, wgID); err != nil || len(staged) != 0 {
		t.Fatalf("want the referenced slab unstaged, got %v, %v", staged, err)
	}
	mustReadEquals(t, ctx, c, acc, "b.bin", content2)
}

// TestIndexdClient_StrandedPieceRecovery verifies that a piece claimed by a
// previous incarnation of the process, which died before completing it, is
// requeued by the janitor and then uploaded normally. The piece is only
// requeued on the second sweep that sees it stranded, so that a claim that is
// merely slow is not queued a second time.
func TestIndexdClient_StrandedPieceRecovery(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)
	wgID := workgroupID(t, db, acc)

	// The previous incarnation of the process buffers a full-slab file,
	// claims it, and dies before completing the upload.
	content := make([]byte, proto.SectorSize)
	frand.Read(content)
	uploadID, err := db.CreateUpload(acc, share.Name, "a.bin")
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	if err := db.AddBufferedSlab(uploadID, 0, content); err != nil {
		t.Fatalf("AddBufferedSlab: %v", err)
	}
	if _, err := db.FinalizeUpload(uploadID); err != nil {
		t.Fatalf("FinalizeUpload: %v", err)
	}
	if _, err := db.ClaimUploadJob(share.Name, wgID, uint64(proto.SectorSize)); err != nil {
		t.Fatalf("ClaimUploadJob: %v", err)
	}

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, wgID, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })
	ic := c.(*IndexdClient)

	// The first sweep only takes note of the stranded piece.
	suspects := ic.requeueStrandedPieces(nil)
	if len(suspects) != 1 {
		t.Fatalf("want 1 suspect after the first sweep, got %d", len(suspects))
	}
	if ids, err := db.StrandedPieces(share.Name, wgID); err != nil || len(ids) != 1 {
		t.Fatalf("want the piece still stranded after the first sweep, got %v, %v", ids, err)
	}

	// The second sweep requeues it, and an upload worker takes it from there.
	ic.requeueStrandedPieces(suspects)
	waitForSlabKey(t, db, acc, share.Name, "a.bin", uint64(len(content)))
	mustReadEquals(t, ctx, c, acc, "a.bin", content)
}

// pinUnrecorded pins an object that no file references, which is what a slab
// left behind by an upload the database never recorded looks like.
func pinUnrecorded(t *testing.T, ctx context.Context, backend *fakeBackend, size int) types.Hash256 {
	t.Helper()
	key, err := backend.Upload(ctx, bytes.NewReader(frand.Bytes(size)), 1, 0, nil)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	return key
}

func TestIndexdClient_OrphanedSlabs(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newFakeBackend()
	wg := workgroupID(t, db, acc)
	c := newIndexdClient(db, backend, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	// A file uploaded the normal way references its slab, so it is no orphan.
	content := makeLargeMixedContent()
	uploadID, err := c.StartUpload(ctx, acc, "kept.bin")
	if err != nil {
		t.Fatalf("StartUpload: %v", err)
	}
	uploadInThreeChunks(t, ctx, c, "kept.bin", uploadID, content)
	if err := c.FinishUpload(ctx, "kept.bin", uploadID, nil); err != nil {
		t.Fatalf("FinishUpload: %v", err)
	}
	waitForMixedState(t, db, acc, share.Name, "kept.bin", 2, 1)

	orphans, err := c.OrphanedSlabs(ctx, time.Minute)
	if err != nil {
		t.Fatalf("OrphanedSlabs: %v", err)
	}
	if len(orphans) != 0 {
		t.Fatalf("orphans: want none while every slab is referenced, got %+v", orphans)
	}

	// A slab that was pinned but never recorded is one.
	leaked := pinUnrecorded(t, ctx, backend, 4096)

	orphans, err = c.OrphanedSlabs(ctx, time.Minute)
	if err != nil {
		t.Fatalf("OrphanedSlabs: %v", err)
	}
	if len(orphans) != 1 || orphans[0].Key != leaked {
		t.Fatalf("orphans: want the unrecorded slab %s, got %+v", leaked, orphans)
	}
	if orphans[0].Size != 4096 {
		t.Errorf("size: want 4096, got %d", orphans[0].Size)
	}

	// The same slab, pinned just now, is indistinguishable from an upload in
	// flight and must be left alone.
	backend.touch(leaked)
	orphans, err = c.OrphanedSlabs(ctx, time.Hour)
	if err != nil {
		t.Fatalf("OrphanedSlabs: %v", err)
	}
	if len(orphans) != 0 {
		t.Fatalf("orphans: want a freshly pinned slab spared, got %+v", orphans)
	}
}

func TestIndexdClient_UnpinOrphanedSlabs(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newFakeBackend()
	wg := workgroupID(t, db, acc)
	c := newIndexdClient(db, backend, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	first := pinUnrecorded(t, ctx, backend, 1024)
	second := pinUnrecorded(t, ctx, backend, 2048)

	res, err := c.UnpinOrphanedSlabs(ctx, time.Minute)
	if err != nil {
		t.Fatalf("UnpinOrphanedSlabs: %v", err)
	}
	if res.Unpinned != 2 || res.Freed != 3072 || res.Failed != 0 {
		t.Fatalf("result: want 2 slabs of 3072 bytes freed, got %+v", res)
	}

	backend.mu.Lock()
	_, hasFirst := backend.objects[first]
	_, hasSecond := backend.objects[second]
	backend.mu.Unlock()
	if hasFirst || hasSecond {
		t.Error("the unpinned slabs are still held by the backend")
	}

	// Nothing is left staged: every unpin was confirmed.
	pending, err := db.PendingUnpins(share.Name, wg)
	if err != nil {
		t.Fatalf("PendingUnpins: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("pending unpins: want none after a confirmed run, got %v", pending)
	}

	// A second run has nothing left to do.
	res, err = c.UnpinOrphanedSlabs(ctx, time.Minute)
	if err != nil {
		t.Fatalf("UnpinOrphanedSlabs: %v", err)
	}
	if res.Unpinned != 0 {
		t.Errorf("result: want nothing left to unpin, got %+v", res)
	}
}

func TestIndexdClient_UnpinOrphanedSlabsKeepsFailuresStaged(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newFakeBackend()
	wg := workgroupID(t, db, acc)
	c := newIndexdClient(db, backend, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	leaked := pinUnrecorded(t, ctx, backend, 512)
	backend.failDeletes(errors.New("backend unreachable"))

	res, err := c.UnpinOrphanedSlabs(ctx, time.Minute)
	if err != nil {
		t.Fatalf("UnpinOrphanedSlabs: %v", err)
	}
	if res.Unpinned != 0 || res.Failed != 1 {
		t.Fatalf("result: want the unpin counted as failed, got %+v", res)
	}

	// Staged before the backend was asked, so the periodic retry picks it up.
	pending, err := db.PendingUnpins(share.Name, wg)
	if err != nil {
		t.Fatalf("PendingUnpins: %v", err)
	}
	if len(pending) != 1 || pending[0] != leaked {
		t.Fatalf("pending unpins: want the failed slab %s staged, got %v", leaked, pending)
	}
}

func TestIndexdClient_OrphanScanPaginates(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	backend := newFakeBackend()
	c := newIndexdClient(db, backend, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	// More objects than fit in one page of the event log, plus a deletion,
	// whose event carries no object and must not be counted as a pin.
	const pinned = objectPageSize*2 + 7
	for range pinned {
		pinUnrecorded(t, ctx, backend, 64)
	}
	dropped := pinUnrecorded(t, ctx, backend, 64)
	if err := backend.DeleteObject(ctx, dropped); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}

	orphans, err := c.OrphanedSlabs(ctx, time.Minute)
	if err != nil {
		t.Fatalf("OrphanedSlabs: %v", err)
	}
	if len(orphans) != pinned {
		t.Fatalf("orphans: want all %d pinned slabs across the pages, got %d", pinned, len(orphans))
	}
	for _, orphan := range orphans {
		if orphan.Key == dropped {
			t.Fatal("orphans: the slab that was already dropped is reported as still pinned")
		}
	}
}

// TestIndexdClient_FragmentationCheck verifies that the check measures the dead
// space in the share's slabs and reports it only when the debug flag is set.
func TestIndexdClient_FragmentationCheck(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	// The two files fill one slab between them, so the packer takes them
	// together as soon as the second one is finalized.
	slab := int(proto.SectorSize)
	first, second := slab*3/8, slab*5/8
	packing := PackingOptions{}

	var out syncBuffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	c := newIndexdClient(db, newFakeBackend(), share.Name, workgroupID(t, db, acc), 1, 0, packing, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	ic, ok := c.(*IndexdClient)
	if !ok {
		t.Fatalf("want an *IndexdClient, got %T", c)
	}

	// Nothing is uploaded yet, so there is nothing to be fragmented.
	stats, err := ic.checkFragmentation()
	if err != nil {
		t.Fatalf("checkFragmentation: %v", err)
	}
	if stats != (stores.FragmentationStats{}) {
		t.Fatalf("want an empty share to have no slabs, got %+v", stats)
	}

	uploadFile(t, ctx, c, acc, "first.bin", frand.Bytes(first))
	uploadFile(t, ctx, c, acc, "second.bin", frand.Bytes(second))
	waitForMixedState(t, db, acc, share.Name, "first.bin", 1, 0)
	waitForMixedState(t, db, acc, share.Name, "second.bin", 1, 0)

	// The slab is full, and nobody has taken anything out of it.
	stats, err = ic.checkFragmentation()
	if err != nil {
		t.Fatalf("checkFragmentation: %v", err)
	}
	if stats.Slabs != 1 || stats.Fragmented != 0 || stats.Wasted != 0 {
		t.Fatalf("want an untouched slab to hold no dead space, got %+v", stats)
	}

	// Deleting the first file punches a hole the second one does not fill.
	if err := c.Delete(ctx, acc, "first.bin", false); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	stats, err = ic.checkFragmentation()
	if err != nil {
		t.Fatalf("checkFragmentation: %v", err)
	}
	if stats.Slabs != 1 || stats.Fragmented != 1 {
		t.Fatalf("want the one slab reported as fragmented, got %+v", stats)
	}
	if stats.Wasted != uint64(first) || stats.FragmentedWasted != uint64(first) {
		t.Fatalf("want the deleted file's %d bytes wasted, got %+v", first, stats)
	}

	// The check is quiet unless the debug flag is set.
	if strings.Contains(out.String(), "dead space") {
		t.Fatalf("want no fragmentation logged without the debug flag, got %q", out.String())
	}

	ic.debug = true
	if _, err := ic.checkFragmentation(); err != nil {
		t.Fatalf("checkFragmentation: %v", err)
	}
	if !strings.Contains(out.String(), "1 of 1 slab(s) have 25% or more dead space") {
		t.Fatalf("want the fragmented slab reported, got %q", out.String())
	}

	// The report the API serves lists the slab at the connection's own level.
	report, err := c.Fragmentation(ctx, 0)
	if err != nil {
		t.Fatalf("Fragmentation: %v", err)
	}
	if report.Threshold != stores.DefaultFragmentationThreshold {
		t.Fatalf("want the configured threshold, got %v", report.Threshold)
	}
	if len(report.Slabs) != 1 || report.Slabs[0].Used == 0 || report.Slabs[0].Pieces != 1 {
		t.Fatalf("want the one slab listed, got %+v", report.Slabs)
	}
	if report.Stats != stats {
		t.Fatalf("want the report to agree with the check, got %+v and %+v", report.Stats, stats)
	}

	// Nothing is dead space in full, so the slab is counted but not listed.
	report, err = c.Fragmentation(ctx, 1)
	if err != nil {
		t.Fatalf("Fragmentation(1): %v", err)
	}
	if len(report.Slabs) != 0 || report.Stats.Slabs != 1 {
		t.Fatalf("want the slab counted but not listed, got %+v", report)
	}
}

// TestIndexdClient_FragmentationMonitor verifies that the monitor only runs
// when it is given an interval, and that it reports without waiting out the
// first one.
func TestIndexdClient_FragmentationMonitor(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	// One slab of the share's own, so that a check that runs has something to
	// report: a connection holding none says nothing either way.
	fb := newFakeBackend()
	first := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	uploadBuffered(t, ctx, first, acc, "whole.bin", frand.Bytes(int(proto.SectorSize)))
	waitForObjects(t, fb, 1)
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	run := func(t *testing.T, frag FragmentationOptions) string {
		t.Helper()

		var out syncBuffer
		log.SetOutput(&out)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })

		c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, frag, true)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && !strings.Contains(out.String(), "dead space") {
			time.Sleep(10 * time.Millisecond)
		}
		_ = c.Close()

		return out.String()
	}

	t.Run("off", func(t *testing.T) {
		if got := run(t, FragmentationOptions{}); strings.Contains(got, "dead space") {
			t.Fatalf("want no check without an interval, got %q", got)
		}
	})

	t.Run("on", func(t *testing.T) {
		got := run(t, FragmentationOptions{Interval: time.Hour})
		if !strings.Contains(got, "no slab has 25% or more dead space") {
			t.Fatalf("want a reading right away, got %q", got)
		}
	})
}

// TestIndexdClient_DeleteCancelsTheUploadInFlight is the copy a client gives up
// on while the storage backend is unreachable. The delete used to find nothing,
// because the object of an upload in flight is not on the share yet, and the
// close that came after it put the half-written file there - with its pieces
// still queued, which the workers then retried for as long as the backend was
// down.
func TestIndexdClient_DeleteCancelsTheUploadInFlight(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)

	fb := newFakeBackend()
	fb.failUploads(errors.New("no more hosts available"))

	c := newIndexdClient(db, fb, share.Name, workgroupID(t, db, acc), 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	data := frand.Bytes(int(proto.SectorSize) / 2)

	uploadID, err := c.StartUpload(ctx, acc, "half.bin")
	if err != nil {
		t.Fatalf("StartUpload: %v", err)
	}
	if _, err := c.Write(ctx, bytes.NewReader(data), "half.bin", uploadID, 1, 0, uint64(len(data))); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if err := c.Delete(ctx, acc, "half.bin", false); err != nil {
		t.Fatalf("the delete of the half-written file: %v", err)
	}

	// Whatever the handle does on its way out, the file the client asked to go
	// stays gone.
	if err := c.FinishUpload(ctx, "half.bin", uploadID, nil); err == nil {
		t.Fatal("the close finalized an upload the client had deleted")
	}

	ois, err := c.List(ctx, acc, "/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(ois) != 0 {
		t.Fatalf("the share holds %+v, want the cancelled file gone", ois)
	}
}

// TestNextRetry covers the wait between failed jobs: it starts at the shortest
// one and doubles up to the cap, so a storage backend that is down is asked
// again at a rate that does not grow with how long the outage lasts.
func TestNextRetry(t *testing.T) {
	if got := nextRetry(0); got != retryDelay {
		t.Errorf("the first wait is %s, want %s", got, retryDelay)
	}

	d := retryDelay
	for range 3 {
		next := nextRetry(d)
		if next != d*2 {
			t.Fatalf("the wait after %s is %s, want it doubled", d, next)
		}
		d = next
	}

	// However long the failures go on, the wait stops at the cap.
	for range 20 {
		d = nextRetry(d)
	}
	if d != retryMax {
		t.Errorf("the wait grew to %s, want it capped at %s", d, retryMax)
	}
}

// TestDefragBatch verifies which slabs a round takes on: enough of them that
// emptying them leaves fewer slabs paid for, counting the room left in the slab
// the buffered data will fill, and none at all when no prefix of the listing
// gets there, since repacking a slab into a slab frees nothing.
func TestDefragBatch(t *testing.T) {
	const size = 1000

	tests := []struct {
		name     string
		used     []uint64
		buffered uint64
		want     int
	}{
		{name: "nothing listed"},
		{name: "one slab cannot free itself", used: []uint64{500}},
		{name: "two halves make one", used: []uint64{500, 500}, want: 2},
		{name: "two nearly full ones make two", used: []uint64{900, 900}},
		{name: "four at three quarters make three", used: []uint64{750, 750, 750, 750}, want: 4},
		{name: "the shortest prefix wins", used: []uint64{500, 300, 200}, want: 2},
		{
			// The 600 rides along in the slab the 300 already waiting will
			// be packed into, so the slab it came out of is freed for good.
			name:     "a lone slab fits in what is already waiting",
			used:     []uint64{600},
			buffered: 300,
			want:     1,
		},
		{
			// Together they overflow that slab, which would need a second
			// one to hold what the first slab freed.
			name:     "a lone slab that overflows it is left alone",
			used:     []uint64{800},
			buffered: 300,
		},
		{
			// Two of them fit into the two slabs that the buffered data and
			// the first of them are worth.
			name:     "the buffered data shortens the batch",
			used:     []uint64{900, 800},
			buffered: 300,
			want:     2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			slabs := make([]stores.PackedSlab, len(tc.used))
			for i, used := range tc.used {
				slabs[i] = stores.PackedSlab{Size: size, Used: used}
			}

			if got := defragBatch(slabs, size, tc.buffered); len(got) != tc.want {
				t.Fatalf("want %d slab(s) in the batch, got %d", tc.want, len(got))
			}
		})
	}
}

// plantFragmentedSlabs fills n slabs with two files each and deletes the first
// of every pair, which leaves each slab half dead space. It returns what is
// left of them, by path.
func plantFragmentedSlabs(t *testing.T, ctx context.Context, c Client, fb *fakeBackend, acc stores.Account, n int) map[string][]byte {
	t.Helper()

	half := int(proto.SectorSize / 2)
	kept := make(map[string][]byte, n)

	for i := range n {
		gone := fmt.Sprintf("gone-%d.bin", i)
		stays := fmt.Sprintf("stays-%d.bin", i)

		// The two of them fill one slab exactly, the first one first.
		uploadBuffered(t, ctx, c, acc, gone, frand.Bytes(half))
		data := frand.Bytes(half)
		uploadBuffered(t, ctx, c, acc, stays, data)
		waitForObjects(t, fb, i+1)

		if err := c.Delete(ctx, acc, gone, false); err != nil {
			t.Fatalf("Delete(%s): %v", gone, err)
		}
		kept[stays] = data
	}

	return kept
}

// TestIndexdClient_Defragment verifies that the live pieces of the fragmented
// slabs are moved into one packed slab of their own, that the files still read
// back, and that the slabs they came out of are left for the unpin to confirm.
func TestIndexdClient_Defragment(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)
	wg := workgroupID(t, db, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	kept := plantFragmentedSlabs(t, ctx, c, fb, acc, 2)

	fb.mu.Lock()
	old := make(map[types.Hash256]struct{}, len(fb.objects))
	for key := range fb.objects {
		old[key] = struct{}{}
	}
	fb.mu.Unlock()

	report, err := c.Defragment(ctx)
	if err != nil {
		t.Fatalf("Defragment: %v", err)
	}
	if report.Slabs != 2 {
		t.Fatalf("want both slabs emptied, got %d", report.Slabs)
	}
	if want := uint64(proto.SectorSize); report.Moved != want || report.Reclaimed != want {
		t.Fatalf("want %d bytes moved and reclaimed, got %d moved and %d reclaimed", want, report.Moved, report.Reclaimed)
	}

	// What was left in the two slabs fills one, which the packer takes up.
	waitForObjects(t, fb, 3)

	fb.mu.Lock()
	var packed []byte
	for key, data := range fb.objects {
		if _, ok := old[key]; !ok {
			packed = data
		}
	}
	fb.mu.Unlock()

	if uint64(len(packed)) != proto.SectorSize {
		t.Fatalf("want the pieces repacked into a full slab, got %d bytes", len(packed))
	}
	for path, data := range kept {
		mustReadEquals(t, ctx, c, acc, path, data)
	}

	// The slabs they came from hold nothing any more, and are left staged for
	// the unpin the periodic retry confirms.
	staged, err := db.PendingUnpins(share.Name, wg)
	if err != nil {
		t.Fatalf("PendingUnpins: %v", err)
	}
	if len(staged) != len(old) {
		t.Fatalf("want the %d emptied slab(s) staged, got %v", len(old), staged)
	}
	for _, key := range staged {
		if _, ok := old[key]; !ok {
			t.Fatalf("slab %s was staged, which is not one of the emptied ones", key)
		}
	}

	// Nothing is left worth moving, so a second round does nothing.
	report, err = c.Defragment(ctx)
	if err != nil {
		t.Fatalf("Defragment again: %v", err)
	}
	if report.Slabs != 0 {
		t.Fatalf("want the second round to find nothing, got %+v", report)
	}
}

// TestIndexdClient_DefragmentLeavesALoneSlab verifies that a share holding one
// fragmented slab is left as it is: its pieces would be paid for by a slab of
// their own, so moving them frees nothing.
func TestIndexdClient_DefragmentLeavesALoneSlab(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)
	wg := workgroupID(t, db, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	plantFragmentedSlabs(t, ctx, c, fb, acc, 1)

	// The check does report it, so this is the round declining to act on it.
	slabs, err := db.PackedSlabs(share.Name, wg, uint64(proto.SectorSize), stores.DefaultFragmentationThreshold)
	if err != nil {
		t.Fatalf("PackedSlabs: %v", err)
	}
	if len(slabs) != 1 {
		t.Fatalf("want the half-dead slab reported, got %d", len(slabs))
	}

	report, err := c.Defragment(ctx)
	if err != nil {
		t.Fatalf("Defragment: %v", err)
	}
	if report.Slabs != 0 {
		t.Fatalf("want nothing moved, got %+v", report)
	}

	fb.mu.Lock()
	n := len(fb.objects)
	fb.mu.Unlock()
	if n != 1 {
		t.Fatalf("want the slab left where it is, got %d objects", n)
	}
}

// TestIndexdClient_DefragmentFromTheCheck verifies that the check repacks what
// it reports once it is told to, which is the only thing the setting changes.
func TestIndexdClient_DefragmentFromTheCheck(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)
	wg := workgroupID(t, db, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	plantFragmentedSlabs(t, ctx, c, fb, acc, 2)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The check alone leaves them fragmented.
	checking := newIndexdClient(db, fb, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{Interval: time.Hour}, false)
	time.Sleep(200 * time.Millisecond)
	if err := checking.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	fb.mu.Lock()
	n := len(fb.objects)
	fb.mu.Unlock()
	if n != 2 {
		t.Fatalf("want the slabs untouched by a check that only reports, got %d objects", n)
	}

	repacking := newIndexdClient(db, fb, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{
		Interval:   time.Hour,
		Defragment: true,
	}, false)
	t.Cleanup(func() { _ = repacking.Close() })

	waitForObjects(t, fb, 3)
}

// TestIndexdClient_DefragmentWaitsForThePacker verifies that a round holds off
// while a slab's worth of data is already waiting to go up. Repacking is worth
// nothing next to the writes of the moment, and what it moves would only pile
// up behind them.
func TestIndexdClient_DefragmentWaitsForThePacker(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)
	wg := workgroupID(t, db, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	plantFragmentedSlabs(t, ctx, c, fb, acc, 2)

	// A slab's worth of data that cannot go up, which is what a backend with
	// nowhere to write leaves behind.
	fb.failUploads(errors.New("no more hosts available"))
	uploadBuffered(t, ctx, c, acc, "waiting.bin", frand.Bytes(int(proto.SectorSize)))

	ic := c.(*IndexdClient)
	buffered, err := db.BufferedBytes(share.Name, wg)
	if err != nil {
		t.Fatalf("BufferedBytes: %v", err)
	}
	if buffered < ic.slabSize {
		t.Fatalf("want a slab's worth waiting, got %d bytes", buffered)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		ic.defragment(ctx)
	}()

	time.Sleep(500 * time.Millisecond)

	staged, err := db.PendingUnpins(share.Name, wg)
	if err != nil {
		t.Fatalf("PendingUnpins: %v", err)
	}
	if len(staged) != 0 {
		t.Fatalf("want nothing repacked while the queue is full, got %v", staged)
	}

	// Shutting down is what it gives way to, rather than waiting out its own
	// deadline.
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the round kept waiting after the connection was closed")
	}
}

// TestIndexdClient_DefragmentRidesAlongWithTheQueue verifies that a share with
// a single fragmented slab repacks it once enough data is waiting to take its
// remains along: the slab is freed, and what came out of it is packed into one
// that was going to be paid for anyway.
func TestIndexdClient_DefragmentRidesAlongWithTheQueue(t *testing.T) {
	ctx := context.Background()

	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)

	acc := newTestAccount(t, db, "alice", "secret123")
	share := newTestShare(t, db, "testshare")
	grantFullAccess(t, db, share, acc)
	wg := workgroupID(t, db, acc)

	fb := newFakeBackend()
	c := newIndexdClient(db, fb, share.Name, wg, 1, 0, PackingOptions{}, FragmentationOptions{}, false)
	t.Cleanup(func() { _ = c.Close() })

	kept := plantFragmentedSlabs(t, ctx, c, fb, acc, 1)

	// On its own it is left alone: its half slab would be paid for by a slab
	// of its own.
	report, err := c.Defragment(ctx)
	if err != nil {
		t.Fatalf("Defragment: %v", err)
	}
	if report.Slabs != 0 {
		t.Fatalf("want the lone slab left alone, got %+v", report)
	}

	// A file waiting to go up, with room to spare in the slab it will fill.
	waiting := frand.Bytes(int(proto.SectorSize / 4))
	uploadBuffered(t, ctx, c, acc, "waiting.bin", waiting)

	report, err = c.Defragment(ctx)
	if err != nil {
		t.Fatalf("Defragment with data waiting: %v", err)
	}
	if report.Slabs != 1 {
		t.Fatalf("want the slab emptied now that its remains fit, got %+v", report)
	}
	if want := uint64(proto.SectorSize / 2); report.Moved != want {
		t.Fatalf("want %d bytes moved, got %d", want, report.Moved)
	}

	// The slab is gone from the listing and staged for the unpin, while what
	// came out of it is still readable from the database.
	slabs, err := db.PackedSlabs(share.Name, wg, uint64(proto.SectorSize), stores.DefaultFragmentationThreshold)
	if err != nil {
		t.Fatalf("PackedSlabs: %v", err)
	}
	if len(slabs) != 0 {
		t.Fatalf("want nothing fragmented left, got %+v", slabs)
	}
	staged, err := db.PendingUnpins(share.Name, wg)
	if err != nil {
		t.Fatalf("PendingUnpins: %v", err)
	}
	if len(staged) != 1 {
		t.Fatalf("want the emptied slab staged, got %v", staged)
	}
	for path, data := range kept {
		mustReadEquals(t, ctx, c, acc, path, data)
	}
	mustReadEquals(t, ctx, c, acc, "waiting.bin", waiting)
}
