package files

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/mike76-dev/sombrero/client"
)

// quotaClient is a writable client on an indexd share with the given room left.
func quotaClient(remaining uint64) *mockClient {
	mc := managedClient()
	mc.storage = func() (client.StorageInfo, error) {
		return client.StorageInfo{Type: "indexd", UsedStorage: 1000, RemainingStorage: remaining}, nil
	}
	return mc
}

// TestUploadRefusedByQuota verifies the 507 for a body over the room left, before it is
// read, and for a write the buffer cap held back; a backend that cannot say is written to.
func TestUploadRefusedByQuota(t *testing.T) {
	mc := quotaClient(10)
	h, w := loggedIn(t, &mockStore{}, &mockServer{client: mc, partSize: 100}, "alice", "hunter2")
	if r := upload(h, w, "path=/x.txt", bytes.Repeat([]byte("x"), 11)); r.Code != http.StatusInsufficientStorage {
		t.Errorf("a body over the room left: want %d, got %d (%s)", http.StatusInsufficientStorage, r.Code, r.Body.String())
	}
	if len(mc.started) != 0 {
		t.Errorf("want nothing started for a refused body, got %v", mc.started)
	}
	if r := upload(h, w, "path=/x.txt", bytes.Repeat([]byte("x"), 10)); r.Code != http.StatusCreated {
		t.Errorf("a body that fits: want %d, got %d (%s)", http.StatusCreated, r.Code, r.Body.String())
	}

	full := quotaClient(1 << 30)
	full.writeErr = client.ErrBacklogFull
	fh, fw := loggedIn(t, &mockStore{}, &mockServer{client: full, partSize: 100}, "alice", "hunter2")
	if r := upload(fh, fw, "path=/x.txt", []byte("x")); r.Code != http.StatusInsufficientStorage {
		t.Errorf("a full buffer: want %d, got %d (%s)", http.StatusInsufficientStorage, r.Code, r.Body.String())
	}
	if len(full.aborted) != 1 {
		t.Errorf("a full buffer: want the upload aborted, got %v", full.aborted)
	}

	unknown := managedClient()
	uh, uw := loggedIn(t, &mockStore{}, &mockServer{client: unknown, partSize: 100}, "alice", "hunter2")
	if r := upload(uh, uw, "path=/x.txt", bytes.Repeat([]byte("x"), 11)); r.Code != http.StatusCreated {
		t.Errorf("a backend that cannot say: want %d, got %d (%s)", http.StatusCreated, r.Code, r.Body.String())
	}
}

// TestDAVUploadRefusedByQuota verifies the same two answers over WebDAV.
func TestDAVUploadRefusedByQuota(t *testing.T) {
	mc := quotaClient(10)
	h := New(&mockStore{}, &mockServer{client: mc, partSize: 64}).DAV()
	if w := davBody(h, http.MethodPut, "/dav/docs/Projects/x.txt", bytes.Repeat([]byte("x"), 11), nil); w.Code != http.StatusInsufficientStorage {
		t.Errorf("a body over the room left: want %d, got %d (%s)", http.StatusInsufficientStorage, w.Code, w.Body.String())
	}
	if len(mc.started) != 0 {
		t.Errorf("want nothing started for a refused body, got %v", mc.started)
	}
	if w := davBody(h, http.MethodPut, "/dav/docs/Projects/x.txt", bytes.Repeat([]byte("x"), 10), nil); w.Code != http.StatusCreated {
		t.Errorf("a body that fits: want %d, got %d (%s)", http.StatusCreated, w.Code, w.Body.String())
	}

	full := quotaClient(1 << 30)
	full.writeErr = client.ErrBacklogFull
	fh := New(&mockStore{}, &mockServer{client: full, partSize: 64}).DAV()
	w := davBody(fh, http.MethodPut, "/dav/docs/Projects/x.txt", bytes.Repeat([]byte("x"), 100), nil)
	if w.Code != http.StatusInsufficientStorage {
		t.Errorf("a full buffer: want %d, got %d (%s)", http.StatusInsufficientStorage, w.Code, w.Body.String())
	}
	if len(full.aborted) != 1 {
		t.Errorf("a full buffer: want the upload aborted, got %v", full.aborted)
	}

	other := quotaClient(1 << 30)
	other.writeErr = errors.New("disk on fire")
	oh := New(&mockStore{}, &mockServer{client: other, partSize: 64}).DAV()
	if w := davBody(oh, http.MethodPut, "/dav/docs/Projects/x.txt", bytes.Repeat([]byte("x"), 100), nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("another failed write: want the library's %d kept, got %d", http.StatusMethodNotAllowed, w.Code)
	}
}

// TestFolderRefusedWhenRestricted verifies that a folder or a move the backend
// refuses for a restricted renter answers 507 over the file API and WebDAV alike.
func TestFolderRefusedWhenRestricted(t *testing.T) {
	mc := managedClient()
	mc.mkdirErr, mc.renameErr = client.ErrRestricted, client.ErrRestricted
	h, w := loggedIn(t, &mockStore{}, &mockServer{client: mc}, "alice", "hunter2")
	if r := manage(h, w, http.MethodPost, "folder?path=/new"); r.Code != http.StatusInsufficientStorage {
		t.Errorf("a folder while restricted: want %d, got %d (%s)", http.StatusInsufficientStorage, r.Code, r.Body.String())
	}
	if r := manage(h, w, http.MethodPost, "rename?path=/readme.txt&to=/x.txt"); r.Code != http.StatusInsufficientStorage {
		t.Errorf("a move while restricted: want %d, got %d (%s)", http.StatusInsufficientStorage, r.Code, r.Body.String())
	}
	dav := New(&mockStore{}, &mockServer{client: mc}).DAV()
	if r := davBody(dav, "MKCOL", "/dav/docs/Projects/2026", nil, nil); r.Code != http.StatusInsufficientStorage {
		t.Errorf("MKCOL while restricted: want %d, got %d (%s)", http.StatusInsufficientStorage, r.Code, r.Body.String())
	}
	if r := davBody(dav, "MOVE", "/dav/docs/readme.txt", nil, map[string]string{"Destination": "/dav/docs/x.txt"}); r.Code != http.StatusInsufficientStorage {
		t.Errorf("MOVE while restricted: want %d, got %d (%s)", http.StatusInsufficientStorage, r.Code, r.Body.String())
	}
}

// TestUploadRefusedWhenRestricted verifies the 507 for a restricted renter on the
// file API and over WebDAV, before the body is read and for a write refused midway.
func TestUploadRefusedWhenRestricted(t *testing.T) {
	mc := quotaClient(1 << 30)
	mc.restricted = true
	h, w := loggedIn(t, &mockStore{}, &mockServer{client: mc, partSize: 100}, "alice", "hunter2")
	if r := upload(h, w, "path=/x.txt", []byte("x")); r.Code != http.StatusInsufficientStorage {
		t.Errorf("file API: want %d, got %d (%s)", http.StatusInsufficientStorage, r.Code, r.Body.String())
	}
	dh := New(&mockStore{}, &mockServer{client: mc, partSize: 64}).DAV()
	if w := davBody(dh, http.MethodPut, "/dav/docs/Projects/x.txt", []byte("x"), nil); w.Code != http.StatusInsufficientStorage {
		t.Errorf("WebDAV: want %d, got %d (%s)", http.StatusInsufficientStorage, w.Code, w.Body.String())
	}
	if len(mc.started) != 0 {
		t.Errorf("want nothing started for a restricted renter, got %v", mc.started)
	}

	midway := quotaClient(1 << 30)
	midway.writeErr = client.ErrRestricted
	mh, mw := loggedIn(t, &mockStore{}, &mockServer{client: midway, partSize: 100}, "alice", "hunter2")
	if r := upload(mh, mw, "path=/x.txt", []byte("x")); r.Code != http.StatusInsufficientStorage {
		t.Errorf("file API, refused midway: want %d, got %d (%s)", http.StatusInsufficientStorage, r.Code, r.Body.String())
	}
	mdh := New(&mockStore{}, &mockServer{client: midway, partSize: 64}).DAV()
	if w := davBody(mdh, http.MethodPut, "/dav/docs/Projects/x.txt", bytes.Repeat([]byte("x"), 100), nil); w.Code != http.StatusInsufficientStorage {
		t.Errorf("WebDAV, refused midway: want %d, got %d (%s)", http.StatusInsufficientStorage, w.Code, w.Body.String())
	}
	if len(midway.aborted) != 2 {
		t.Errorf("want both uploads aborted, got %v", midway.aborted)
	}
}

// TestSharesReportStorage verifies that an indexd share lists the three numbers
// of the workgroup's quota and the room left, and a renterd share none.
func TestSharesReportStorage(t *testing.T) {
	mc := quotaClient(5000)
	ms := &mockStore{
		versionsBytes: func(share string, _ int) (uint64, error) { return 300, nil },
		bufferedBytes: func(share string, _ int) (uint64, error) { return 40, nil },
	}
	h, w := loggedIn(t, ms, &mockServer{client: mc, partSize: 100}, "alice", "hunter2")
	r := call(h, http.MethodGet, "/shares", "", w)
	if r.Code != http.StatusOK {
		t.Fatalf("GET /shares: want %d, got %d (%s)", http.StatusOK, r.Code, r.Body.String())
	}
	var got []ShareInfo
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
		t.Fatalf("decoding the shares: %v", err)
	}
	if len(got) != 2 || got[0].Name != "docs" || got[1].Name != "pub" {
		t.Fatalf("want docs and pub, got %+v", got)
	}
	want := ShareStorage{Used: 1000, Versions: 300, Buffered: 40, Remaining: 5000}
	if got[0].Storage == nil || *got[0].Storage != want {
		t.Errorf("want the storage of docs %+v, got %+v", want, got[0].Storage)
	}
	if got[1].Storage != nil {
		t.Errorf("want no storage for the renterd share, got %+v", got[1].Storage)
	}
}
