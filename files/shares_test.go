package files

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/client"
	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/renterd/v2/api"
)

// The shares of the mock store: docs takes no guests, pub does.
var (
	docs = stores.Share{Name: "docs", Type: "indexd", Remark: "the documents", Password: "secret"}
	pub  = stores.Share{Name: "pub", Type: "renterd", AllowGuest: true}
)

// mockClient implements the parts of client.Client the listing uses. The
// embedded interface is nil, so any other call panics.
type mockClient struct {
	client.Client
	list       func(string) ([]client.ObjectInfo, error)
	object     func(string) (client.ObjectInfo, error)
	read       func(string, uint64, uint64, io.Writer) error
	pathAccess func(string) (stores.PathAccess, error)
	search     func(string) ([]client.ObjectInfo, error)
	listed     []string
	searched   []string
	mu         sync.Mutex
	reads      [][2]uint64

	// The upload hooks and what the client saw of one.
	storage    func() (client.StorageInfo, error)
	restricted bool
	startErr   error
	writeErr   error
	finishErr  error
	started    []string
	written    []sentPart
	finished   []api.MultipartCompletedPart
	aborted    []string

	// The housekeeping hooks and what the client was asked to do.
	mkdirErr  error
	deleteErr error
	renameErr error
	empty     func(string) (bool, error)
	made      []string
	deleted   []deletion
	renamed   []renaming

	// The version hooks and what the client was asked to do with versions.
	versions        func(string) ([]client.VersionInfo, error)
	deletedFiles    func(string) ([]client.DeletedFile, error)
	readVersion     func(string, uint64, uint64, uint64, io.Writer) error
	snapshots       func(string) ([]time.Time, error)
	listAt          func(string, time.Time) ([]client.ObjectInfo, error)
	objectAt        func(string, time.Time) (client.VersionInfo, error)
	restoreErr      error
	dropVersionsErr error
	keepErr         error
	restored        []versionRef
	versionsDropped []versionRef
	kept            []keeping
	emptied         []string
}

// versionRef is a version the mock client was asked to restore or delete.
type versionRef struct {
	path string
	id   uint64
}

// keeping is a version the mock client was asked to keep or release.
type keeping struct {
	versionRef
	keep bool
}

func (m *mockClient) Versions(_ context.Context, _ stores.Account, p string) ([]client.VersionInfo, error) {
	if m.versions != nil {
		return m.versions(p)
	}
	return nil, nil
}

func (m *mockClient) ReadVersion(_ context.Context, _ stores.Account, p string, id, offset, length uint64, w io.Writer) error {
	if m.readVersion != nil {
		return m.readVersion(p, id, offset, length, w)
	}
	return stores.ErrNotFound
}

func (m *mockClient) RestoreVersion(_ context.Context, _ stores.Account, p string, id uint64) error {
	if m.restoreErr != nil {
		return m.restoreErr
	}
	m.restored = append(m.restored, versionRef{p, id})
	return nil
}

func (m *mockClient) DeleteVersions(_ context.Context, _ stores.Account, p string, id uint64) error {
	if m.dropVersionsErr != nil {
		return m.dropVersionsErr
	}
	m.versionsDropped = append(m.versionsDropped, versionRef{p, id})
	return nil
}

func (m *mockClient) DeletedFiles(_ context.Context, _ stores.Account, dir string) ([]client.DeletedFile, error) {
	if m.deletedFiles != nil {
		return m.deletedFiles(dir)
	}
	return nil, nil
}

func (m *mockClient) DeleteVersionsUnder(_ context.Context, _ stores.Account, dir string) error {
	if m.dropVersionsErr != nil {
		return m.dropVersionsErr
	}
	m.versionsDropped = append(m.versionsDropped, versionRef{dir + "/", 0})
	return nil
}

func (m *mockClient) KeepVersion(_ context.Context, _ stores.Account, p string, id uint64, keep bool) error {
	if m.keepErr != nil {
		return m.keepErr
	}
	m.kept = append(m.kept, keeping{versionRef{p, id}, keep})
	return nil
}

func (m *mockClient) EmptyFile(_ context.Context, _ stores.Account, p string, _ bool) error {
	m.emptied = append(m.emptied, p)
	return nil
}

func (m *mockClient) MarkRestored(_ context.Context, _ string, _ []uint64) error {
	return nil
}

func (m *mockClient) Snapshots(_ context.Context, _ stores.Account, p string) ([]time.Time, error) {
	if m.snapshots != nil {
		return m.snapshots(p)
	}
	return nil, nil
}

func (m *mockClient) ListAt(_ context.Context, _ stores.Account, p string, at time.Time) ([]client.ObjectInfo, error) {
	if m.listAt != nil {
		return m.listAt(p, at)
	}
	return nil, nil
}

func (m *mockClient) ObjectAt(_ context.Context, _ stores.Account, p string, at time.Time) (client.VersionInfo, error) {
	if m.objectAt != nil {
		return m.objectAt(p, at)
	}
	return client.VersionInfo{}, stores.ErrNotFound
}

// deletion and renaming are what the mock client was asked to delete or move.
type deletion struct {
	path  string
	batch bool
}

type renaming struct {
	from, to       string
	isDir, replace bool
}

func (m *mockClient) MakeDirectory(_ context.Context, _ stores.Account, p string) error {
	if m.mkdirErr != nil {
		return m.mkdirErr
	}
	m.made = append(m.made, p)
	return nil
}

func (m *mockClient) Delete(_ context.Context, _ stores.Account, p string, batch bool) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	m.deleted = append(m.deleted, deletion{p, batch})
	return nil
}

func (m *mockClient) Rename(_ context.Context, _ stores.Account, from, to string, isDir, replace bool) error {
	if m.renameErr != nil {
		return m.renameErr
	}
	m.renamed = append(m.renamed, renaming{from, to, isDir, replace})
	return nil
}

func (m *mockClient) IsEmpty(_ context.Context, _ stores.Account, p string) (bool, error) {
	if m.empty != nil {
		return m.empty(p)
	}
	return true, nil
}

// sentPart is one part the mock client was given.
type sentPart struct {
	number int
	offset uint64
	data   []byte
}

func (m *mockClient) Read(_ context.Context, _ stores.Account, p string, offset, length uint64, w io.Writer) error {
	m.mu.Lock()
	m.reads = append(m.reads, [2]uint64{offset, length})
	m.mu.Unlock()
	if m.read != nil {
		return m.read(p, offset, length, w)
	}
	return stores.ErrNotFound
}

func (m *mockClient) PathAccess(_ context.Context, _ stores.Account, p string) (stores.PathAccess, error) {
	if m.pathAccess != nil {
		return m.pathAccess(p)
	}
	return stores.PathAccess{Write: true, Delete: true}, nil
}

// Storage answers through the hook; without one, like a backend that cannot say.
func (m *mockClient) Storage(context.Context) (client.StorageInfo, error) {
	if m.storage == nil {
		return client.StorageInfo{}, errors.New("storage unknown")
	}
	return m.storage()
}

func (m *mockClient) Restricted(context.Context) (bool, error) {
	return m.restricted, nil
}

func (m *mockClient) StartUpload(_ context.Context, _ stores.Account, p string) (string, error) {
	if m.startErr != nil {
		return "", m.startErr
	}
	m.started = append(m.started, p)
	return "upload-1", nil
}

func (m *mockClient) Write(_ context.Context, r io.Reader, _, _ string, number int, offset, length uint64) (string, error) {
	if m.writeErr != nil {
		return "", m.writeErr
	}
	data, err := io.ReadAll(r)
	if err != nil || uint64(len(data)) != length {
		return "", errors.New("short part")
	}
	m.written = append(m.written, sentPart{number: number, offset: offset, data: data})
	return fmt.Sprintf("etag-%d", number), nil
}

func (m *mockClient) FinishUpload(_ context.Context, _, _ string, parts []api.MultipartCompletedPart) error {
	if m.finishErr != nil {
		return m.finishErr
	}
	m.finished = parts
	return nil
}

func (m *mockClient) AbortUpload(_ context.Context, p, _ string) error {
	m.aborted = append(m.aborted, p)
	return nil
}

func (m *mockClient) List(_ context.Context, _ stores.Account, p string) ([]client.ObjectInfo, error) {
	m.listed = append(m.listed, p)
	if m.list != nil {
		return m.list(p)
	}
	return nil, nil
}

func (m *mockClient) Search(_ context.Context, _ stores.Account, text string) ([]client.ObjectInfo, error) {
	m.searched = append(m.searched, text)
	if m.search != nil {
		return m.search(text)
	}
	return nil, nil
}

func (m *mockClient) Object(_ context.Context, _ stores.Account, p string) (client.ObjectInfo, error) {
	if m.object != nil {
		return m.object(p)
	}
	return client.ObjectInfo{}, stores.ErrNotFound
}

// mockServer hands out one client for every share, or fails to.
type mockServer struct {
	client   client.Client
	partSize uint64
	err      error
}

func (m *mockServer) ShareClient(stores.Share, string) (client.Client, uint64, error) {
	return m.client, m.partSize, m.err
}

// loggedIn returns a handler over the store and the server with a session of
// the named account, and the response that holds its cookie.
func loggedIn(t *testing.T, ms *mockStore, srv Server, username, password string) (*Handler, *httptest.ResponseRecorder) {
	t.Helper()
	h := New(ms, srv)
	w := login(h, "partners", username, password)
	if w.Code != http.StatusOK {
		t.Fatalf("login as %s: want %d, got %d (%s)", username, http.StatusOK, w.Code, w.Body.String())
	}
	return h, w
}

// TestSharesListsWhatTheAccountReaches verifies that the shares come with
// the account's rights on each, and that a guest sees only the shares that
// take guests.
func TestSharesListsWhatTheAccountReaches(t *testing.T) {
	h, w := loggedIn(t, &mockStore{}, &mockServer{}, "alice", "hunter2")
	r := call(h, http.MethodGet, "/shares", "", w)
	if r.Code != http.StatusOK {
		t.Fatalf("GET /shares: want %d, got %d (%s)", http.StatusOK, r.Code, r.Body.String())
	}
	var got []ShareInfo
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
		t.Fatalf("decoding the shares: %v", err)
	}
	want := []ShareInfo{
		{Name: "docs", Type: "indexd", Remark: "the documents", Rights: Rights{Read: true, Write: true, Delete: true}},
		{Name: "pub", Type: "renterd", Rights: Rights{Read: true}},
	}
	if len(got) != len(want) {
		t.Fatalf("want %d shares, got %+v", len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("share %d: want %+v, got %+v", i, want[i], got[i])
		}
	}

	h, w = loggedIn(t, &mockStore{}, &mockServer{}, "guest", "")
	r = call(h, http.MethodGet, "/shares", "", w)
	got = nil
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
		t.Fatalf("decoding the guest's shares: %v", err)
	}
	if len(got) != 1 || got[0].Name != "pub" {
		t.Errorf("want the guest to see pub alone, got %+v", got)
	}

	if r := call(h, http.MethodGet, "/shares", "", nil); r.Code != http.StatusUnauthorized {
		t.Errorf("GET /shares without a session: want %d, got %d", http.StatusUnauthorized, r.Code)
	}
}

// TestListingAFolder verifies that a listing names what the client lists,
// folders told from files, and that the paths reach the client the way the
// SMB layer spells them.
func TestListingAFolder(t *testing.T) {
	created := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	mc := &mockClient{
		list: func(p string) ([]client.ObjectInfo, error) {
			switch p {
			case "":
				return []client.ObjectInfo{
					{Key: "/Projects/", CreatedAt: created, ModifiedAt: created},
					{Key: "/readme.txt", Size: 12, CreatedAt: created, ModifiedAt: created.Add(time.Hour)},
				}, nil
			case "Projects/":
				return []client.ObjectInfo{{Key: "/Projects/plan.pdf", Size: 5 << 20}}, nil
			}
			return nil, nil
		},
		object: func(p string) (client.ObjectInfo, error) {
			switch p {
			case "Projects":
				return client.ObjectInfo{Key: "/Projects/"}, nil
			case "readme.txt":
				return client.ObjectInfo{Key: "/readme.txt", Size: 12}, nil
			}
			return client.ObjectInfo{}, stores.ErrNotFound
		},
	}
	h, w := loggedIn(t, &mockStore{}, &mockServer{client: mc}, "alice", "hunter2")

	r := call(h, http.MethodGet, "/share/docs/list", "", w)
	if r.Code != http.StatusOK {
		t.Fatalf("listing the root: want %d, got %d (%s)", http.StatusOK, r.Code, r.Body.String())
	}
	var got Listing
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
		t.Fatalf("decoding the listing: %v", err)
	}
	want := Listing{Share: "docs", Path: "/", Entries: []Entry{
		{Name: "Projects", Path: "/Projects", Dir: true, CreatedAt: created, ModifiedAt: created},
		{Name: "readme.txt", Path: "/readme.txt", Size: 12, CreatedAt: created, ModifiedAt: created.Add(time.Hour)},
	}}
	if got.Share != want.Share || got.Path != want.Path || len(got.Entries) != len(want.Entries) {
		t.Fatalf("want %+v, got %+v", want, got)
	}
	for i := range want.Entries {
		if !got.Entries[i].CreatedAt.Equal(want.Entries[i].CreatedAt) || !got.Entries[i].ModifiedAt.Equal(want.Entries[i].ModifiedAt) {
			t.Errorf("entry %d: want the times %v/%v, got %v/%v", i, want.Entries[i].CreatedAt, want.Entries[i].ModifiedAt, got.Entries[i].CreatedAt, got.Entries[i].ModifiedAt)
		}
		got.Entries[i].CreatedAt, got.Entries[i].ModifiedAt = want.Entries[i].CreatedAt, want.Entries[i].ModifiedAt
		if got.Entries[i] != want.Entries[i] {
			t.Errorf("entry %d: want %+v, got %+v", i, want.Entries[i], got.Entries[i])
		}
	}

	// A folder below the root, named with or without the leading slash.
	for _, p := range []string{"/Projects", "Projects", "/Projects/"} {
		r := call(h, http.MethodGet, "/share/docs/list?path="+p, "", w)
		if r.Code != http.StatusOK {
			t.Fatalf("listing %q: want %d, got %d (%s)", p, http.StatusOK, r.Code, r.Body.String())
		}
		var got Listing
		json.NewDecoder(r.Body).Decode(&got)
		if got.Path != "/Projects" || len(got.Entries) != 1 || got.Entries[0].Name != "plan.pdf" || got.Entries[0].Dir {
			t.Errorf("listing %q: got %+v", p, got)
		}
	}
	if len(mc.listed) != 4 || mc.listed[0] != "" || mc.listed[1] != "Projects/" {
		t.Errorf("want the client asked for \"\" and then \"Projects/\", got %q", mc.listed)
	}

	// An empty folder is an empty list, not a null.
	mc.list = func(string) ([]client.ObjectInfo, error) { return nil, nil }
	r = call(h, http.MethodGet, "/share/docs/list?path=/Projects", "", w)
	if body := r.Body.String(); r.Code != http.StatusOK || !strings.Contains(body, `"entries":[]`) {
		t.Errorf("an empty folder: want an empty entries list, got %d %s", r.Code, body)
	}
}

// TestListingTellsTheRights verifies that a listing carries what the account
// may do in the folder: the policy at the root, narrowed below it.
func TestListingTellsTheRights(t *testing.T) {
	mc := managedClient()
	mc.list = func(string) ([]client.ObjectInfo, error) { return nil, nil }
	h, w := loggedIn(t, &mockStore{}, &mockServer{client: mc}, "alice", "hunter2")

	rightsOf := func(share, p string) FolderRights {
		r := call(h, http.MethodGet, "/share/"+share+"/list?path="+p, "", w)
		if r.Code != http.StatusOK {
			t.Fatalf("listing %s on %s: want %d, got %d (%s)", p, share, http.StatusOK, r.Code, r.Body.String())
		}
		var got Listing
		json.NewDecoder(r.Body).Decode(&got)
		return got.Rights
	}
	tests := []struct {
		name  string
		share string
		path  string
		want  FolderRights
	}{
		{"the root", "docs", "/", FolderRights{Write: true, Delete: true}},
		{"a folder of the account's", "docs", "/Projects", FolderRights{Write: true, Delete: true}},
		{"a read-only folder", "docs", "/Archive", FolderRights{}},
		{"a read-only share", "pub", "/", FolderRights{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rightsOf(tt.share, tt.path); got != tt.want {
				t.Errorf("want %+v, got %+v", tt.want, got)
			}
		})
	}

	// A client without folder rights leaves the policy as it is.
	plain := struct{ client.Client }{mc}
	ph, pw := loggedIn(t, &mockStore{}, &mockServer{client: plain}, "alice", "hunter2")
	r := call(ph, http.MethodGet, "/share/docs/list?path=/Archive", "", pw)
	var got Listing
	json.NewDecoder(r.Body).Decode(&got)
	if got.Rights != (FolderRights{Write: true, Delete: true}) {
		t.Errorf("without folder rights: want the policy, got %+v", got.Rights)
	}
}

// TestListingRefusals verifies the answers for what cannot be listed: a share
// that is not there or not the account's, a path that is not a folder or
// climbs out, and a share whose storage cannot be reached.
func TestListingRefusals(t *testing.T) {
	mc := &mockClient{object: func(p string) (client.ObjectInfo, error) {
		if p == "readme.txt" {
			return client.ObjectInfo{Key: "/readme.txt"}, nil
		}
		return client.ObjectInfo{}, stores.ErrNotFound
	}}
	h, w := loggedIn(t, &mockStore{}, &mockServer{client: mc}, "alice", "hunter2")

	tests := []struct {
		name string
		path string
		want int
	}{
		{"unknown share", "/share/nothing/list", http.StatusNotFound},
		{"share without rights", "/share/private/list", http.StatusForbidden},
		{"folder not there", "/share/docs/list?path=/gone", http.StatusNotFound},
		{"a file", "/share/docs/list?path=/readme.txt", http.StatusBadRequest},
		{"climbing path", "/share/docs/list?path=/Projects/../../etc", http.StatusBadRequest},
		{"no session", "", http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			from := w
			p := tt.path
			if p == "" {
				from, p = nil, "/share/docs/list"
			}
			if r := call(h, http.MethodGet, p, "", from); r.Code != tt.want {
				t.Errorf("want %d, got %d (%s)", tt.want, r.Code, r.Body.String())
			}
		})
	}

	// A guest on a share that takes none is refused, where alice is not.
	g, gw := loggedIn(t, &mockStore{}, &mockServer{client: mc}, "guest", "")
	if r := call(g, http.MethodGet, "/share/docs/list", "", gw); r.Code != http.StatusForbidden {
		t.Errorf("a guest on docs: want %d, got %d", http.StatusForbidden, r.Code)
	}
	if r := call(g, http.MethodGet, "/share/pub/list", "", gw); r.Code != http.StatusOK {
		t.Errorf("a guest on pub: want %d, got %d (%s)", http.StatusOK, r.Code, r.Body.String())
	}

	// A share whose storage cannot be reached, and a store that cannot answer.
	down, dw := loggedIn(t, &mockStore{}, &mockServer{err: errStore}, "alice", "hunter2")
	if r := call(down, http.MethodGet, "/share/docs/list", "", dw); r.Code != http.StatusServiceUnavailable {
		t.Errorf("storage down: want %d, got %d", http.StatusServiceUnavailable, r.Code)
	}
	broken, bw := loggedIn(t, &mockStore{getShare: func(string) (stores.Share, error) { return stores.Share{}, errStore }}, &mockServer{client: mc}, "alice", "hunter2")
	if r := call(broken, http.MethodGet, "/share/docs/list", "", bw); r.Code != http.StatusInternalServerError {
		t.Errorf("store failing: want %d, got %d", http.StatusInternalServerError, r.Code)
	}
}
