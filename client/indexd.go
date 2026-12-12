package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mike76-dev/sombrero/stores"
	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/slabs"
	"go.sia.tech/renterd/v2/api"
	sdk "go.sia.tech/siastorage"
	"golang.org/x/crypto/blake2b"
	"golang.org/x/sync/errgroup"
)

// uploadWorkers is the number of concurrent slab uploads per share.
// Slab uploads are latency-bound, so a few parallel uploads multiply
// throughput at the cost of holding that many slabs in memory.
const uploadWorkers = 3

// slabDownloadThreads is the maximum number of concurrent slab downloads
// within a single Read call. A read range only spans multiple slabs when
// the slab size is smaller than the read chunk size (low dataShards).
const slabDownloadThreads = 4

// defragWait is how long a defragmentation round waits for the packer to take
// up what the previous one queued, and defragPoll how often it looks. A share
// whose queue stays full is one the packer or the writers have enough to do
// with, and repacking its slabs can wait for the next check.
const (
	defragWait = 2 * time.Minute
	defragPoll = 5 * time.Second
)

// packInterval is how often the packer looks for buffered pieces to combine on
// its own. It only serves as a fallback: an upload that leaves a piece behind
// signals the packer directly.
const packInterval = time.Minute

// retryDelay is how long a worker waits after a failed job, and retryMax how far
// that wait is allowed to grow while the failures keep coming. A storage backend
// with no hosts to write to fails every job it is given, and at the shortest
// wait each worker asks it again once a second, for as long as the outage lasts.
const (
	retryDelay = time.Second
	retryMax   = time.Minute
)

// defaultSlabRetryDelays are the waits before retrying a slab download that reached too few hosts,
// which is usually transient.
var defaultSlabRetryDelays = []time.Duration{time.Second, 3 * time.Second}

// nextRetry doubles the wait after another failure, up to retryMax.
func nextRetry(d time.Duration) time.Duration {
	if d < retryDelay {
		return retryDelay
	}

	return min(d*2, retryMax)
}

// shutdownDrainTimeout is how long Close lets the background workers finish
// what they already have in flight before cutting them off. A backend call that
// is cut short after it has done its work leaves a slab behind — uploaded but
// never pinned — so shutdown gives it a window to come back on its own. The
// cancellation that follows is what guarantees that Close returns at all.
const shutdownDrainTimeout = 30 * time.Second

// completionAttempts and completionRetryDelay bound the retries of recording
// an uploaded slab in the database. By that point the slab has been paid for
// and the claimed pieces are no longer in the queue, so completion is worth a
// few attempts before the pieces are put back.
const (
	completionAttempts   = 3
	completionRetryDelay = time.Second
)

// completeWithRetry retries the given completion on failures, so that a batch
// whose slab has already been uploaded is not abandoned over a database
// hiccup. ErrNotFound is not retried: it is a definite answer, not a failure.
func completeWithRetry(complete func() error) (err error) {
	for i := range completionAttempts {
		if i > 0 {
			time.Sleep(completionRetryDelay)
		}
		if err = complete(); err == nil || errors.Is(err, stores.ErrNotFound) {
			return err
		}
	}
	return err
}

// storageBackend is the minimal interface for `indexd` SDK.
type storageBackend interface {
	Account(ctx context.Context) (AccountInfo, error)

	// Upload stores the data and pins it. meta is what the object comes to say
	// about its own contents, and may be nil for an object that says nothing.
	Upload(ctx context.Context, r io.Reader, dataShards, parityShards uint8, meta json.RawMessage) (types.Hash256, error)
	Download(ctx context.Context, key types.Hash256, offset, length uint64, w io.Writer) error

	// Retag replaces what the object of the slab says about its own contents,
	// which is a request of its own: the data stays where it is.
	Retag(ctx context.Context, key types.Hash256, meta json.RawMessage) error

	// Pin takes over an object that is already on the network, pinning what it
	// is made of into this account without moving any of it.
	Pin(ctx context.Context, obj SlabObject) error

	// Object returns one object of this account, which is also how to find out
	// whether it has it at all.
	Object(ctx context.Context, key types.Hash256) (SlabObject, error)
	DeleteObject(ctx context.Context, key types.Hash256) error
	PruneSlabs(ctx context.Context) error
	ListObjects(ctx context.Context, cursor ObjectCursor, limit int) ([]PinnedObject, error)
	Close() error
}

// SlabObject is what the client reads off an object of an indexd account. The
// SDK's own handle stays behind the backend, so everything above it can be
// tested without one.
type SlabObject interface {
	ID() types.Hash256
	Size() uint64
	CreatedAt() time.Time
	UpdatedAt() time.Time
	Metadata() json.RawMessage
}

// ObjectCursor resumes the object event log directly after the event it names.
// The zero cursor starts from the beginning.
type ObjectCursor struct {
	After time.Time
	Key   types.Hash256
}

// AccountInfo is the little of an indexd account the client asks after: the
// pinning limit and how much of it is used.
type AccountInfo struct {
	MaxPinnedData uint64
	PinnedData    uint64
}

// errObjectNotFound is what a backend answers for an object the account does
// not hold, whatever its transport said.
var errObjectNotFound = errors.New("the account does not hold the object")

// errRefused marks an answer that waiting will not change: the backend turned
// the request down for what it was, rather than failing to carry it.
var errRefused = errors.New("the backend refused the request")

// PinnedObject is one entry of the object event log of the connection's indexd
// app account: a slab this connection pinned, or the record of one it dropped.
type PinnedObject struct {
	Key       types.Hash256
	Size      uint64
	UpdatedAt time.Time
	Deleted   bool

	// Object is what the event carried, which is the object itself: the log hands
	// it over, so nothing has to ask after it a second time.
	Object SlabObject
}

// objectPageSize is how many object events are fetched per request when the
// whole log is walked.
const objectPageSize = 100

// objCacheSize is the maximum number of slab objects cached by sdkBackend.
const objCacheSize = 128

// sdkBackend is a wrapper around the SDK.
type sdkBackend struct {
	sdk *sdk.SDK

	// Slab objects are content-addressed and immutable, so the lookups are
	// cached to save a round trip on repeat downloads of the same slab.
	mu       sync.Mutex
	objCache map[types.Hash256]*sdk.Object
	objOrder []types.Hash256
}

// sdkObject is the SDK's handle behind SlabObject. The keys stay inside it, and
// the backend asserts it back where a pin or a seal needs them.
type sdkObject struct {
	obj *sdk.Object
}

func (o sdkObject) ID() types.Hash256         { return o.obj.ID() }
func (o sdkObject) Size() uint64              { return o.obj.Size() }
func (o sdkObject) CreatedAt() time.Time      { return o.obj.CreatedAt() }
func (o sdkObject) UpdatedAt() time.Time      { return o.obj.UpdatedAt() }
func (o sdkObject) Metadata() json.RawMessage { return json.RawMessage(o.obj.Metadata()) }

// handleOf is the SDK handle behind an object this backend handed out.
func handleOf(obj SlabObject) (*sdk.Object, error) {
	o, ok := obj.(sdkObject)
	if !ok {
		return nil, fmt.Errorf("the object %s was not opened by this backend", obj.ID())
	}

	return o.obj, nil
}

// object returns the slab object with the given key, looking it up remotely
// on a cache miss.
func (b *sdkBackend) object(ctx context.Context, key types.Hash256) (*sdk.Object, error) {
	b.mu.Lock()
	obj, ok := b.objCache[key]
	b.mu.Unlock()
	if ok {
		return obj, nil
	}

	obj, err := b.sdk.Object(ctx, key)
	if err != nil {
		return nil, markNotFound(err)
	}

	b.mu.Lock()
	if _, ok := b.objCache[key]; !ok {
		b.objCache[key] = obj
		b.objOrder = append(b.objOrder, key)
		if len(b.objOrder) > objCacheSize {
			delete(b.objCache, b.objOrder[0])
			b.objOrder = b.objOrder[1:]
		}
	}
	b.mu.Unlock()

	return obj, nil
}

// forgetObject removes the slab object with the given key from the cache.
func (b *sdkBackend) forgetObject(key types.Hash256) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, ok := b.objCache[key]; !ok {
		return
	}

	delete(b.objCache, key)
	for i, k := range b.objOrder {
		if k == key {
			b.objOrder = append(b.objOrder[:i], b.objOrder[i+1:]...)
			break
		}
	}
}

// Account calls sdk.Account.
func (b *sdkBackend) Account(ctx context.Context) (AccountInfo, error) {
	resp, err := b.sdk.Account(ctx)
	if err != nil {
		return AccountInfo{}, err
	}

	return AccountInfo{MaxPinnedData: resp.MaxPinnedData, PinnedData: resp.PinnedData}, nil
}

// Upload uploads the object and directly pins it. The tag goes with it, sealed
// by the SDK with the app key, so that the object can later say what it holds.
func (b *sdkBackend) Upload(ctx context.Context, r io.Reader, dataShards, parityShards uint8, meta json.RawMessage) (types.Hash256, error) {
	obj, err := b.sdk.Upload(ctx, sdk.NewEmptyObject(), r, sdk.WithRedundancy(dataShards, parityShards))
	if err != nil {
		return types.Hash256{}, err
	}
	if len(meta) > 0 {
		obj = obj.WithMetadata(meta)
	}

	key := obj.ID()
	if err := b.sdk.PinObject(ctx, obj); err != nil {
		if derr := b.sdk.DeleteObject(ctx, key); derr != nil {
			return types.Hash256{}, fmt.Errorf("failed to pin slab %s: %w; failed to delete orphaned slab: %w", key, err, derr)
		}

		if perr := b.PruneSlabs(ctx); perr != nil {
			return types.Hash256{}, fmt.Errorf("failed to pin slab %s: %w; failed to prune: %w", key, err, perr)
		}

		return types.Hash256{}, fmt.Errorf("failed to pin slab %s: %w", key, err)
	}

	return key, nil
}

// Download downloads the object by its key.
func (b *sdkBackend) Download(ctx context.Context, key types.Hash256, offset, length uint64, w io.Writer) error {
	obj, err := b.object(ctx, key)
	if err != nil {
		return err
	}

	rc, err := b.sdk.Download(ctx, obj, sdk.WithDownloadRange(offset, length))
	if err != nil {
		return err
	}
	defer rc.Close()

	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := rc.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// Pin calls sdk.PinObject, which takes over the object's slabs for this account.
// The object has to be one this backend handed out or opened: only the SDK's own
// handle carries the keys a pin is made with.
func (b *sdkBackend) Pin(ctx context.Context, obj SlabObject) error {
	o, err := handleOf(obj)
	if err != nil {
		return err
	}

	return b.sdk.PinObject(ctx, o)
}

// Retag replaces what the object says about its contents, which is one request
// that moves no data.
func (b *sdkBackend) Retag(ctx context.Context, key types.Hash256, meta json.RawMessage) error {
	obj, err := b.object(ctx, key)
	if err != nil {
		return err
	}

	if err := b.sdk.UpdateObjectMetadata(ctx, obj.WithMetadata(meta)); err != nil {
		return markRefusal(err)
	}

	// The cached copy would otherwise go on saying what the object used to.
	b.forgetObject(key)

	return nil
}

// markRefusal wraps an answer that waiting will not change, so that the caller
// can tell it from a backend that failed to answer at all. The metadata cap is
// matched by its wording, which is all the SDK passes on of it.
func markRefusal(err error) error {
	if errors.Is(err, sdk.ErrUnauthorized) || errors.Is(err, sdk.ErrInvalidState) ||
		strings.Contains(err.Error(), "metadata size limit") {
		return fmt.Errorf("%w: %w", errRefused, err)
	}

	return err
}

// markNotFound translates the backend's way of saying there is no such object,
// which reaches the SDK as the indexer's wording and nothing more.
func markNotFound(err error) error {
	if strings.Contains(strings.ToLower(err.Error()), "not found") {
		return fmt.Errorf("%w: %w", errObjectNotFound, err)
	}

	return err
}

// SealObject locks the object with this account's app key, which is how a
// description carries what it takes to pin the object elsewhere. Only an object
// this backend handed out can be sealed: the keys live in the SDK's own handle.
func (b *sdkBackend) SealObject(obj SlabObject) (slabs.SealedObject, error) {
	o, err := handleOf(obj)
	if err != nil {
		return slabs.SealedObject{}, err
	}

	return b.sdk.SealObject(o)
}

// ObjectFromSealed opens a sealed pin with this account's app key, which fits
// the descriptions this account made.
func (b *sdkBackend) ObjectFromSealed(sealed slabs.SealedObject) (SlabObject, error) {
	obj, err := b.sdk.ObjectFromSealed(sealed)
	if err != nil {
		return nil, err
	}

	return sdkObject{obj: obj}, nil
}

// DeleteObject calls sdk.DeleteObject.
func (b *sdkBackend) DeleteObject(ctx context.Context, key types.Hash256) error {
	b.forgetObject(key)
	if err := b.sdk.DeleteObject(ctx, key); err != nil {
		return markNotFound(err)
	}

	return nil
}

// PruneSlabs calls sdk.PruneSlabs. The zero cutoff leaves the guard to the
// indexer, which holds back what was pinned recently, so an upload that is
// still in flight is not swept up.
func (b *sdkBackend) PruneSlabs(ctx context.Context) error {
	return b.sdk.PruneSlabs(ctx, time.Time{})
}

// ListObjects returns one page of the account's object event log, oldest event
// first. A deleted object is reported as an event without an object, which is
// how the log keeps a record of what is gone.
func (b *sdkBackend) ListObjects(ctx context.Context, cursor ObjectCursor, limit int) ([]PinnedObject, error) {
	events, err := b.sdk.ObjectEvents(ctx, sdk.EventCursor{After: cursor.After, AfterID: cursor.Key}, limit)
	if err != nil {
		return nil, err
	}

	objs := make([]PinnedObject, 0, len(events))
	for _, ev := range events {
		obj := PinnedObject{
			Key:       ev.ID,
			UpdatedAt: ev.UpdatedAt,
			Deleted:   ev.Deleted || ev.Object == nil,
		}
		if ev.Object != nil {
			obj.Size = ev.Object.Size()
			obj.Object = sdkObject{obj: ev.Object}
		}
		objs = append(objs, obj)
	}

	return objs, nil
}

// Close calls sdk.Close.
func (b *sdkBackend) Close() error {
	return b.sdk.Close()
}

// IndexdClient implements a Client for interacting with indexd.
//
// A client serves one (workgroup, share) connection and is authenticated as
// that workgroup's indexd app. Its background workers therefore only claim
// the jobs of its own workgroup and share: data claimed by any other client
// would be pinned under an account its owners do not control.
type IndexdClient struct {
	share        string
	workgroup    int
	db           *stores.Database
	backend      storageBackend
	meter        transferMeter
	dataShards   uint8
	parityShards uint8
	slabSize     uint64
	maxBufferAge time.Duration
	fragLevel    float64
	fragInterval time.Duration
	defrag       bool
	debug        bool

	// Shutdown happens in two stages. Close closes drainChan, on which the
	// background loops stop taking on new work, and cancels ctx once they
	// have had shutdownDrainTimeout to finish what is still in flight. A
	// backend call aborted by that cancellation fails like any other, so the
	// piece it was uploading is requeued rather than lost.
	ctx          context.Context
	cancel       context.CancelFunc
	drainChan    chan struct{}
	drainTimeout time.Duration
	closeOnce    sync.Once
	jobsChan     chan struct{}
	packChan     chan struct{}
	retagChan    chan struct{}
	wg           sync.WaitGroup

	// retagging holds the slabs whose objects are to be told what they hold,
	// which a rename or a delete leaves them owing. Keeping them in a set has
	// one object retagged once however many changes touched it.
	mu        sync.Mutex
	retagging map[types.Hash256]struct{}

	// uploaders holds the account writing each upload under way, which
	// FinishUpload is not told and the activity feed names.
	uploadersMu sync.Mutex
	uploaders   map[string]stores.Account

	// claimed holds the metadata IDs of the pieces this client has claimed
	// and not yet completed or requeued, so that the janitor for stranded
	// pieces does not mistake work in progress for a leftover of a crash.
	claimedMu sync.Mutex
	claimed   map[uint64]struct{}

	storage         storageCache
	slabRetryDelays []time.Duration // a field so tests can shorten it

	// A backend that is down fails every job it is given, so each loop collapses the
	// run of identical failures it reports into one line at a time.
	uploadFailures *repeatedFailure
	packFailures   *repeatedFailure
	lastPlan       string                     // the packing plan last reported; the packer alone touches it
	lastFrag       *stores.FragmentationStats // the reading last reported; the monitor alone touches it

	// backlog holds writes back while too much is waiting to be uploaded; nil means no limit.
	backlog *Backlog

	// restriction remembers whether the workgroup's renter may write at all.
	restriction restriction
}

// Restricted implements Restricter: whether the workgroup's renter is held to reading.
func (ic *IndexdClient) Restricted(ctx context.Context) (bool, error) {
	return ic.restriction.get(func() (bool, error) { return ic.db.WorkgroupRestricted(ic.workgroup) })
}

// refuseRestricted fails a write for a renter held to reading.
func (ic *IndexdClient) refuseRestricted(ctx context.Context) error {
	restricted, err := ic.Restricted(ctx)
	if err != nil {
		return fmt.Errorf("couldn't check the renter's standing: %w", err)
	}
	if restricted {
		return ErrRestricted
	}
	return nil
}

// Backlog returns how much all shares keep buffered, and the limit.
func (ic *IndexdClient) Backlog() (buffered, limit uint64) {
	if ic.backlog == nil {
		return 0, 0
	}
	return ic.backlog.Load()
}

// markClaimed records the given pieces as being worked on.
func (ic *IndexdClient) markClaimed(ids ...uint64) {
	ic.claimedMu.Lock()
	defer ic.claimedMu.Unlock()
	for _, id := range ids {
		ic.claimed[id] = struct{}{}
	}
}

// unmarkClaimed removes the given pieces from the work in progress.
func (ic *IndexdClient) unmarkClaimed(ids ...uint64) {
	ic.claimedMu.Lock()
	defer ic.claimedMu.Unlock()
	for _, id := range ids {
		delete(ic.claimed, id)
	}
}

// isClaimed reports whether the piece is being worked on right now.
func (ic *IndexdClient) isClaimed(id uint64) bool {
	ic.claimedMu.Lock()
	defer ic.claimedMu.Unlock()
	_, ok := ic.claimed[id]
	return ok
}

// PackingOptions describes when the data that does not fill a slab is uploaded
// anyway, instead of waiting to be packed together with the data of other
// files. The zero value keeps it waiting for as long as that takes, which is
// what makes every uploaded slab a full one.
type PackingOptions struct {
	// MaxAge is how long the leftover data may wait before it is uploaded as
	// an incomplete slab, however little there is. Zero means forever.
	MaxAge time.Duration
}

// FragmentationOptions describes how the slabs are watched for the dead space
// that editing and deleting files leaves behind in them.
type FragmentationOptions struct {
	// Threshold is the fraction of a slab that may be dead space before the
	// slab is reported. Anything outside of (0, 1] falls back to the default.
	Threshold float64

	// Interval is how often to look. Zero turns the check off.
	Interval time.Duration

	// Defragment has the check repack what it reports, instead of only
	// reporting it.
	Defragment bool
}

// NewIndexdClient returns an initialized IndexdClient serving the given
// workgroup's connection to the share. A nil backlog puts no limit on the buffered data.
func NewIndexdClient(db *stores.Database, sdkClient *sdk.SDK, share string, workgroup int, dataShards, parityShards uint8, packing PackingOptions, fragmentation FragmentationOptions, backlog *Backlog, debug bool) Client {
	backend := &sdkBackend{
		sdk:      sdkClient,
		objCache: make(map[types.Hash256]*sdk.Object),
	}
	return newIndexdClient(db, backend, share, workgroup, dataShards, parityShards, packing, fragmentation, debug, withBacklog(backlog))
}

// indexdOption sets what most tests leave out.
type indexdOption func(*IndexdClient)

// withBacklog limits the buffered data by the given backlog.
func withBacklog(b *Backlog) indexdOption {
	return func(ic *IndexdClient) { ic.backlog = b }
}

// newIndexdClient allows using a mock SDK for testing.
func newIndexdClient(db *stores.Database, backend storageBackend, share string, workgroup int, dataShards, parityShards uint8, packing PackingOptions, fragmentation FragmentationOptions, debug bool, opts ...indexdOption) Client {
	ctx, cancel := context.WithCancel(context.Background())
	ic := &IndexdClient{
		share:        share,
		workgroup:    workgroup,
		db:           db,
		uploaders:    make(map[string]stores.Account),
		backend:      backend,
		dataShards:   dataShards,
		parityShards: parityShards,
		slabSize:     uint64(dataShards) * proto.SectorSize,
		maxBufferAge: packing.MaxAge,
		fragLevel:    fragmentation.Threshold,
		fragInterval: fragmentation.Interval,
		defrag:       fragmentation.Defragment,
		debug:        debug,
		ctx:          ctx,
		cancel:       cancel,
		drainChan:    make(chan struct{}),
		drainTimeout: shutdownDrainTimeout,
		jobsChan:     make(chan struct{}, uploadWorkers),
		packChan:     make(chan struct{}, 1),
		retagChan:    make(chan struct{}, 1),
		claimed:      make(map[uint64]struct{}),

		slabRetryDelays: defaultSlabRetryDelays,
		uploadFailures:  newRepeatedFailure(),
		packFailures:    newRepeatedFailure(),
	}
	for _, opt := range opts {
		opt(ic)
	}

	// A threshold of zero would report every slab that holds any dead space
	// at all, which is not what leaving the setting out asks for.
	if ic.fragLevel <= 0 || ic.fragLevel > 1 {
		ic.fragLevel = stores.DefaultFragmentationThreshold
	}

	// Start background upload threads.
	for range uploadWorkers {
		ic.wg.Add(1)
		go func() {
			defer ic.wg.Done()
			ic.processUploads(ic.ctx)
		}()
	}

	// Start the background packer. The claims are scoped to this client's
	// workgroup and share, so this is the only packer for them: a second one
	// would compete for the same buffered pieces, each ending up with too few
	// of them to fill a slab.
	ic.wg.Add(1)
	go func() {
		defer ic.wg.Done()
		ic.packSlabs(ic.ctx)
	}()

	// Start background cleanup of stale upload jobs.
	ic.wg.Add(1)
	go func() {
		defer ic.wg.Done()
		ic.cleanupUploadJobs(ic.ctx)
	}()

	// Start the worker that tells the objects what they hold after a change has
	// left them saying something else.
	ic.wg.Add(1)
	go func() {
		defer ic.wg.Done()
		ic.retagObjects(ic.ctx)
	}()

	// The slabs an older server left saying nothing are told what they hold.
	ic.wg.Add(1)
	go func() {
		defer ic.wg.Done()
		ic.tagSilentSlabs(ic.ctx)
	}()

	// Repacking is driven by the check, so turning the check off leaves it to
	// the API to ask for.
	if ic.defrag && ic.fragInterval == 0 {
		log.Printf("share %s: defragment is set while the fragmentation check is off, so the slabs are only repacked when the API asks", share)
	}

	// Start the fragmentation monitor, unless it is turned off.
	if ic.fragInterval > 0 {
		ic.wg.Add(1)
		go func() {
			defer ic.wg.Done()
			ic.monitorFragmentation(ic.ctx)
		}()
	}

	return ic
}

// Info queries the general information about the share.
func (ic *IndexdClient) Info(ctx context.Context) (GeneralInfo, error) {
	sh, err := ic.db.GetShare(ic.share)
	if err != nil {
		return GeneralInfo{}, err
	}

	return GeneralInfo{
		Bucket:    "",
		CreatedAt: sh.CreatedAt,
	}, nil
}

// Storage queries the information about the underlying storage.
func (ic *IndexdClient) Storage(ctx context.Context) (StorageInfo, error) {
	return ic.storage.get(ctx, ic.queryStorage)
}

// queryStorage asks the indexer about the space the account has. What waits in
// the buffers is counted as used already, since it is pinned once it is up, so
// that the room reported is what further writes may take; a quota lowered
// below the data pinned leaves none.
func (ic *IndexdClient) queryStorage(ctx context.Context) (StorageInfo, error) {
	acc, err := ic.backend.Account(ctx)
	if err != nil {
		return StorageInfo{}, err
	}
	pending, err := ic.db.BufferedBytes(ic.share, ic.workgroup)
	if err != nil {
		return StorageInfo{}, err
	}
	used := acc.PinnedData + pending
	var remaining uint64
	if acc.MaxPinnedData > used {
		remaining = acc.MaxPinnedData - used
	}
	return StorageInfo{
		Type:             "indexd",
		RemainingStorage: remaining,
		UsedStorage:      acc.PinnedData,
		MinShards:        int(ic.dataShards),
		TotalShards:      int(ic.parityShards + ic.dataShards),
	}, nil
}

// IsEmpty returns true if the directory contains no objects.
func (ic *IndexdClient) IsEmpty(ctx context.Context, acc stores.Account, path string) (bool, error) {
	return ic.db.DirectoryEmpty(acc, ic.share, path)
}

// PathSecurity reports who owns the path and who holds grants on it, for the
// security descriptors.
func (ic *IndexdClient) PathSecurity(ctx context.Context, path string) (stores.PathSecurity, error) {
	return ic.db.PathSecurity(ic.share, path)
}

// PathAccess reports what the account may do at the path, for the handle's
// access rights.
func (ic *IndexdClient) PathAccess(ctx context.Context, acc stores.Account, path string) (stores.PathAccess, error) {
	return ic.db.PathAccess(acc, ic.share, path)
}

// List lists the contents of a directory.
func (ic *IndexdClient) List(ctx context.Context, acc stores.Account, path string) (ois []ObjectInfo, err error) {
	oms, err := ic.db.ListObjects(acc, ic.share, path)
	if err != nil {
		return nil, err
	}

	for _, om := range oms {
		oi := ObjectInfo{
			Key:        om.Path,
			CreatedAt:  om.CreatedAt,
			ModifiedAt: om.ModifiedAt,
			Size:       om.Size,
			Parked:     om.Parked,
		}
		if om.IsDir && om.Path != "/" {
			oi.Key += "/"
		}
		ois = append(ois, oi)
	}

	return ois, nil
}

// Search implements Searcher through the database.
func (ic *IndexdClient) Search(ctx context.Context, acc stores.Account, text string) (ois []ObjectInfo, err error) {
	oms, err := ic.db.SearchObjects(acc, ic.share, text)
	if err != nil {
		return nil, err
	}
	for _, om := range oms {
		oi := ObjectInfo{Key: om.Path, CreatedAt: om.CreatedAt, ModifiedAt: om.ModifiedAt, Size: om.Size, Parked: om.Parked}
		if om.IsDir {
			oi.Key += "/"
		}
		ois = append(ois, oi)
	}
	return ois, nil
}

// Object retrieves the information about a file or a directory.
func (ic *IndexdClient) Object(ctx context.Context, acc stores.Account, path string) (ObjectInfo, error) {
	if path == "" {
		info, err := ic.Info(ctx)
		if err != nil {
			return ObjectInfo{}, err
		}

		return ObjectInfo{
			Key:        "/",
			CreatedAt:  info.CreatedAt,
			ModifiedAt: info.CreatedAt,
			Size:       0,
		}, nil
	}

	om, err := ic.db.Object(acc, ic.share, path)
	if err != nil {
		return ObjectInfo{}, err
	}

	oi := ObjectInfo{
		Key:        om.Path,
		CreatedAt:  om.CreatedAt,
		ModifiedAt: om.ModifiedAt,
		Size:       om.Size,
		Parked:     om.Parked,
	}

	if om.IsDir && om.Path != "/" {
		oi.Key += "/"
	}

	return oi, nil
}

// Transferred implements Meter.
func (ic *IndexdClient) Transferred() Transfer {
	return ic.meter.Transferred()
}

// upload stores the data as a slab of the connection's shape, and download
// fetches a range of one; both count what passes.
func (ic *IndexdClient) upload(ctx context.Context, r io.Reader, meta json.RawMessage) (types.Hash256, error) {
	return ic.backend.Upload(ctx, countingReader{r, &ic.meter.uploaded}, ic.dataShards, ic.parityShards, meta)
}

func (ic *IndexdClient) download(ctx context.Context, key types.Hash256, offset, length uint64, w io.Writer) error {
	return ic.backend.Download(ctx, key, offset, length, countingWriter{w, &ic.meter.downloaded})
}

// hashPath is a helper function that calculates the hash of a path.
func hashPath(acc stores.Account, path string) [32]byte {
	return blake2b.Sum256(append([]byte(acc.Username), []byte(acc.Workgroup+path)...))
}

// Parents retrieves the information about the directory at path and the one above it.
func (ic *IndexdClient) Parents(ctx context.Context, acc stores.Account, path string) (currentDir, parentDir FileInfo, err error) {
	current, parent, err := ic.db.CurrentAndParent(acc, ic.share, path)
	if err != nil {
		return
	}

	var info GeneralInfo
	var rootHash [32]byte
	if (current.Path == "") || (parent.Path == "") {
		info, err = ic.Info(ctx)
		if err != nil {
			return
		}
		rootHash = hashPath(acc, "/")
	}

	currentDir.ID = make([]byte, 16)
	if current.Path == "" {
		currentDir.ID64 = binary.LittleEndian.Uint64(rootHash[:8])
		currentDir.CreatedAt = info.CreatedAt
		currentDir.ModifiedAt = info.CreatedAt
		copy(currentDir.ID, rootHash[:16])
	} else {
		hash := hashPath(acc, current.Path)
		currentDir.ID64 = binary.LittleEndian.Uint64(hash[:8])
		currentDir.CreatedAt = current.CreatedAt
		currentDir.ModifiedAt = current.ModifiedAt
		copy(currentDir.ID, hash[:16])
	}

	parentDir.ID = make([]byte, 16)
	if parent.Path == "" {
		parentDir.ID64 = binary.LittleEndian.Uint64(rootHash[:8])
		parentDir.CreatedAt = info.CreatedAt
		parentDir.ModifiedAt = info.CreatedAt
		copy(parentDir.ID, rootHash[:16])
	} else {
		hash := hashPath(acc, parent.Path)
		parentDir.ID64 = binary.LittleEndian.Uint64(hash[:8])
		parentDir.CreatedAt = parent.CreatedAt
		parentDir.ModifiedAt = parent.ModifiedAt
		copy(parentDir.ID, hash[:16])
	}

	return
}

// Read downloads a file from the Sia network. The slabs covering the requested
// range are downloaded concurrently and assembled in order.
func (ic *IndexdClient) Read(ctx context.Context, acc stores.Account, path string, offset, length uint64, buf io.Writer) (err error) {
	slabs, err := ic.db.GetMetadata(acc, ic.share, path, offset, length)
	if err != nil {
		return err
	}
	return ic.readSlices(ctx, slabs, offset, length, buf)
}

// Versions implements client.Versioner: the versions of a file the account may read.
// The path decides the right, as the file is gone while an overwrite is under way.
func (ic *IndexdClient) Versions(ctx context.Context, acc stores.Account, path string) ([]VersionInfo, error) {
	if _, err := ic.db.PathAccess(acc, ic.share, path); err != nil {
		return nil, err
	}
	versions, err := ic.db.Versions(ic.share, path)
	if err != nil {
		return nil, err
	}
	infos := make([]VersionInfo, 0, len(versions))
	for _, v := range versions {
		infos = append(infos, VersionInfo{ID: v.ID, Size: v.Size, ModifiedAt: v.ModifiedAt, ReplacedAt: v.ReplacedAt, ReplacedBy: v.ReplacedBy, Kept: v.Kept})
	}
	return infos, nil
}

// Snapshots implements client.Versioner.
func (ic *IndexdClient) Snapshots(ctx context.Context, acc stores.Account, path string) ([]time.Time, error) {
	if _, err := ic.db.PathAccess(acc, ic.share, path); err != nil {
		return nil, err
	}
	return ic.db.Snapshots(ic.share, path)
}

// ListAt implements client.Versioner.
func (ic *IndexdClient) ListAt(ctx context.Context, acc stores.Account, path string, at time.Time) ([]ObjectInfo, error) {
	oms, err := ic.db.ListObjectsAt(acc, ic.share, path, at)
	if err != nil {
		return nil, err
	}
	ois := make([]ObjectInfo, 0, len(oms))
	for _, om := range oms {
		oi := ObjectInfo{Key: om.Path, CreatedAt: om.CreatedAt, ModifiedAt: om.ModifiedAt, Size: om.Size, Parked: om.Parked}
		if om.IsDir {
			oi.Key += "/"
		}
		ois = append(ois, oi)
	}
	return ois, nil
}

// ObjectAt implements client.Versioner.
func (ic *IndexdClient) ObjectAt(ctx context.Context, acc stores.Account, path string, at time.Time) (VersionInfo, error) {
	if _, err := ic.db.PathAccess(acc, ic.share, path); err != nil {
		return VersionInfo{}, err
	}
	v, err := ic.db.ObjectAt(acc, ic.share, path, at)
	if err != nil {
		return VersionInfo{}, err
	}
	return VersionInfo{ID: v.ID, Size: v.Size, ModifiedAt: v.ModifiedAt, ReplacedAt: v.ReplacedAt}, nil
}

// ReadVersion implements client.Versioner.
func (ic *IndexdClient) ReadVersion(ctx context.Context, acc stores.Account, path string, id uint64, offset, length uint64, buf io.Writer) error {
	if _, err := ic.db.PathAccess(acc, ic.share, path); err != nil {
		return err
	}
	slabs, err := ic.db.VersionMetadata(ic.share, path, id, offset, length)
	if err != nil {
		return err
	}
	return ic.readSlices(ctx, slabs, offset, length, buf)
}

// RestoreVersion implements client.Versioner. The restore is a replacement of
// the file, so the slabs it releases are unpinned as after any other.
func (ic *IndexdClient) RestoreVersion(ctx context.Context, acc stores.Account, path string, id uint64) error {
	if err := ic.refuseRestricted(ctx); err != nil {
		return err
	}
	pa, err := ic.db.PathAccess(acc, ic.share, path)
	if err != nil {
		return err
	}
	if !pa.Write {
		return stores.ErrAccessDenied
	}

	replaced := ic.slabsOf(path, false)
	slabs, err := ic.db.RestoreVersion(acc, ic.share, path, id)
	if err != nil {
		return err
	}
	ic.retag(replaced)
	recordActivity(ic.db, ic.share, acc, stores.ActivityRestore, path, "", ic.sizeOf(acc, path))

	select {
	case ic.packChan <- struct{}{}:
	default:
	}

	if len(slabs) > 0 && ic.unpinSlabs(ctx, slabs) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after restoring a version of %s: %v", path, err)
		}
	}
	return nil
}

// sizeOf is the size of the file at the path, zero where it cannot be told.
func (ic *IndexdClient) sizeOf(acc stores.Account, path string) uint64 {
	om, err := ic.db.Object(acc, ic.share, path)
	if err != nil {
		return 0
	}
	return om.Size
}

// uploader is the account that started the upload, forgotten with this.
func (ic *IndexdClient) uploader(id string) stores.Account {
	ic.uploadersMu.Lock()
	defer ic.uploadersMu.Unlock()
	acc := ic.uploaders[id]
	delete(ic.uploaders, id)
	return acc
}

// KeepVersion implements client.Versioner. Keeping a version takes the right
// to write the file.
func (ic *IndexdClient) KeepVersion(ctx context.Context, acc stores.Account, path string, id uint64, keep bool) error {
	if err := ic.refuseRestricted(ctx); err != nil {
		return err
	}
	pa, err := ic.db.PathAccess(acc, ic.share, path)
	if err != nil {
		return err
	}
	if !pa.Write {
		return stores.ErrAccessDenied
	}
	return ic.db.KeepVersion(ic.share, path, id, keep)
}

// DeleteVersions implements client.Versioner. Deleting versions takes the
// right to delete the file.
func (ic *IndexdClient) DeleteVersions(ctx context.Context, acc stores.Account, path string, id uint64) error {
	pa, err := ic.db.PathAccess(acc, ic.share, path)
	if err != nil {
		return err
	}
	if !pa.Delete {
		return stores.ErrAccessDenied
	}

	slabs, err := ic.db.DeleteVersions(ic.share, path, id)
	if err != nil {
		return err
	}
	if len(slabs) > 0 && ic.unpinSlabs(ctx, slabs) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after deleting versions of %s: %v", path, err)
		}
	}
	return nil
}

// readSlices fetches the slices of a range, clipped to it, and writes them out in order.
func (ic *IndexdClient) readSlices(ctx context.Context, slabs []stores.SlabSlice, offset, length uint64, buf io.Writer) error {
	end := offset + length

	parts := make([][]byte, len(slabs))
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(slabDownloadThreads)

	for i, slab := range slabs {
		// The slices returned by GetMetadata are already clipped to the
		// requested range; clamp once more to be safe.
		slabStart := slab.At
		slabEnd := slab.At + slab.Length
		if slabEnd <= offset || slabStart >= end {
			continue
		}

		readStart := max(offset, slabStart)
		readEnd := min(end, slabEnd)
		rangeOffset := slab.Offset + (readStart - slabStart)
		rangeLength := readEnd - readStart

		if (slab.Key != types.Hash256{}) {
			eg.Go(func() error {
				var part bytes.Buffer
				part.Grow(int(rangeLength))
				if err := ic.downloadSlab(egCtx, slab.Key, rangeOffset, rangeLength, &part); err != nil {
					return err
				}

				parts[i] = part.Bytes()
				return nil
			})
		} else if slab.Data != nil {
			parts[i] = slab.Data[readStart-slabStart : readEnd-slabStart]
		}
	}

	if err := eg.Wait(); err != nil {
		return err
	}

	for _, part := range parts {
		if part == nil {
			continue
		}
		if _, err := buf.Write(part); err != nil {
			return err
		}
	}

	return nil
}

// downloadSlab downloads a range of a slab into buf, retrying when too few of its hosts answered.
// Other errors fail at once.
func (ic *IndexdClient) downloadSlab(ctx context.Context, key types.Hash256, offset, length uint64, buf *bytes.Buffer) error {
	for attempt := 0; ; attempt++ {
		buf.Reset() // a failed attempt may have written part of the range
		err := ic.download(ctx, key, offset, length, buf)
		if err == nil || !errors.Is(err, sdk.ErrNotEnoughShards) || attempt >= len(ic.slabRetryDelays) {
			return err
		}

		if ic.debug {
			log.Printf("slab %s: %v, retrying in %v", key, err, ic.slabRetryDelays[attempt])
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(ic.slabRetryDelays[attempt]):
		}
	}
}

// StartUpload initiates a multipart upload.
func (ic *IndexdClient) StartUpload(ctx context.Context, acc stores.Account, path string) (uploadID string, err error) {
	if strings.HasSuffix(path, ":Zone.Identifier") { // Don't upload Windows' zone identifier files
		return
	}
	if err := ic.refuseRestricted(ctx); err != nil {
		return "", err
	}

	uploadID, err = ic.db.CreateUpload(acc, ic.share, path)
	if err == nil {
		ic.uploadersMu.Lock()
		ic.uploaders[uploadID] = acc
		ic.uploadersMu.Unlock()
	}
	return
}

// AbortUpload aborts an initiated multipart upload.
func (ic *IndexdClient) AbortUpload(ctx context.Context, path string, uploadID string) (err error) {
	if strings.HasSuffix(path, ":Zone.Identifier") { // Don't upload Windows' zone identifier files
		return nil
	}

	ic.uploader(uploadID)
	slabs, err := ic.db.RemoveUpload(uploadID)
	if err != nil {
		return fmt.Errorf("couldn't abort upload: %v", err)
	}
	if len(slabs) == 0 {
		return nil
	}

	// The slabs are staged in the database, so a failure here only delays
	// their unpinning until the periodic retry.
	if ic.unpinSlabs(ctx, slabs) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after aborting upload of %s: %v", path, err)
		}
	}

	return nil
}

// FinishUpload completes a multipart upload.
func (ic *IndexdClient) FinishUpload(ctx context.Context, path string, uploadID string, _ []api.MultipartCompletedPart) error {
	if strings.HasSuffix(path, ":Zone.Identifier") { // Don't upload Windows' zone identifier files
		return nil
	}

	// A file written over the one that was there leaves the slabs of the old one
	// holding runs of a file that no longer has them, so they are noted while
	// they still say what they held. Truncating a file is a rewrite of it too.
	replaced := ic.slabsOf(path, false)
	acc := ic.uploader(uploadID)
	action := stores.ActivityUpload
	if _, err := ic.db.Object(acc, ic.share, path); err == nil {
		action = stores.ActivityUpdate
	}

	slabs, err := ic.db.FinalizeUpload(uploadID)
	if err != nil {
		return fmt.Errorf("couldn't finalize upload: %v", err)
	}

	ic.retag(replaced)
	recordActivity(ic.db, ic.share, acc, action, path, "", ic.sizeOf(acc, path))

	// Finalizing is what makes a piece that is left buffered eligible for
	// packing, so this is the point at which the packer has new work.
	select {
	case ic.packChan <- struct{}{}:
	default:
	}

	// The slabs only the replaced file referenced are staged in the database,
	// so a failure here only delays their unpinning until the periodic retry.
	if len(slabs) > 0 && ic.unpinSlabs(ctx, slabs) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after replacing %s: %v", path, err)
		}
	}

	return nil
}

// Write uploads the provided chunk of data to the Sia network.
func (ic *IndexdClient) Write(ctx context.Context, r io.Reader, path string, uploadID string, partNumber int, offset, length uint64) (_ string, err error) {
	if strings.HasSuffix(path, ":Zone.Identifier") { // Don't upload Windows' zone identifier files
		return
	}

	if err := ic.refuseRestricted(ctx); err != nil {
		return "", err
	}
	// A quota used up, the buffers counted, takes nothing more; what fits is accepted whole.
	if st, err := ic.Storage(ctx); err == nil && st.RemainingStorage == 0 {
		return "", ErrQuotaFull
	}
	buf, err := io.ReadAll(r)
	if err != nil {
		return "", fmt.Errorf("couldn't read data: %v", err)
	}
	if uint64(len(buf)) != length {
		return "", fmt.Errorf("short read: expected %d bytes, got %d", length, len(buf))
	}

	if ic.backlog != nil {
		// The packer may be all that can drain a full backlog, so it is not left asleep.
		if ic.backlog.full() {
			select {
			case ic.packChan <- struct{}{}:
			default:
			}
		}
		if err := ic.backlog.reserve(ctx, ic.drainChan, length); err != nil {
			return "", fmt.Errorf("couldn't buffer the data: %w", err)
		}
	}

	if err := ic.db.AddBufferedSlab(uploadID, offset, buf); err != nil {
		return "", fmt.Errorf("couldn't add buffered slab to the database: %v", err)
	}

	// Wake up an idle upload worker.
	select {
	case ic.jobsChan <- struct{}{}:
	default:
	}

	return
}

// Delete deletes a file or a directory. Only the slabs that are left
// unreferenced by the deletion are unpinned; a slab shared with a surviving
// file stays in place.
func (ic *IndexdClient) Delete(ctx context.Context, acc stores.Account, path string, batch bool) (err error) {
	// What the deleted files were made of is noted before they are gone. The
	// slabs that nothing references afterwards are unpinned below; the ones that
	// other files still hold runs in are left saying one run too many, and are
	// told what they hold now.
	touched := ic.slabsOf(path, batch)

	var slabs []types.Hash256
	action := stores.ActivityDelete
	if batch {
		slabs, err = ic.db.DeleteDirectory(acc, ic.share, path)
		action = stores.ActivityRmdir
	} else {
		slabs, err = ic.db.DeleteFile(acc, ic.share, path)
	}
	if err != nil {
		return err
	}

	ic.retag(touched)
	recordActivity(ic.db, ic.share, acc, action, path, "", 0)

	if len(slabs) == 0 {
		return nil
	}

	// The slabs are staged in the database, so a failure here only delays
	// their unpinning until the periodic retry.
	if ic.unpinSlabs(ctx, slabs) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after deleting %s: %v", path, err)
		}
	}

	return nil
}

// DeleteVersionsUnder implements client.Versioner. The folder is gone by the
// time this is asked, so its parent answers for the right to delete there.
func (ic *IndexdClient) DeleteVersionsUnder(ctx context.Context, acc stores.Account, dir string) error {
	pa, err := ic.db.PathAccess(acc, ic.share, dir)
	if err != nil {
		return err
	}
	if !pa.Delete {
		return stores.ErrAccessDenied
	}

	slabs, err := ic.db.DeleteVersionsUnder(ic.share, dir)
	if err != nil {
		return err
	}
	if len(slabs) > 0 && ic.unpinSlabs(ctx, slabs) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after deleting the versions under %s: %v", dir, err)
		}
	}
	return nil
}

// DeletedFiles implements client.Versioner.
func (ic *IndexdClient) DeletedFiles(ctx context.Context, acc stores.Account, dir string) ([]DeletedFile, error) {
	if _, err := ic.db.PathAccess(acc, ic.share, dir); err != nil {
		return nil, err
	}
	deleted, err := ic.db.DeletedFiles(acc, ic.share, dir)
	if err != nil {
		return nil, err
	}
	files := make([]DeletedFile, 0, len(deleted))
	for _, d := range deleted {
		files = append(files, DeletedFile{Path: d.Path, ID: d.ID, Size: d.Size, ModifiedAt: d.ModifiedAt, DeletedAt: d.DeletedAt, DeletedBy: d.DeletedBy})
	}
	return files, nil
}

// MarkRestored implements client.Versioner.
func (ic *IndexdClient) MarkRestored(ctx context.Context, path string, ids []uint64) error {
	return ic.db.MarkRestored(ic.share, path, ids)
}

// EmptyFile implements client.Versioner. The contents go the way a deleted
// file's do, with what only they held unpinned, and the versions stay.
func (ic *IndexdClient) EmptyFile(ctx context.Context, acc stores.Account, path string, deliberate bool) error {
	if err := ic.refuseRestricted(ctx); err != nil {
		return err
	}
	touched := ic.slabsOf(path, false)
	slabs, err := ic.db.EmptyFile(acc, ic.share, path, deliberate)
	if err != nil {
		return err
	}

	ic.retag(touched)

	if len(slabs) > 0 && ic.unpinSlabs(ctx, slabs) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after emptying %s: %v", path, err)
		}
	}
	return nil
}

// MakeDirectory creates a new directory in the specified path.
// If the directory name matches one of the workgroup's public folders, it is created as
// non-private so that all workgroup members can see files placed inside it, and it inherits
// the read-only flag of that public folder.
func (ic *IndexdClient) MakeDirectory(ctx context.Context, acc stores.Account, path string) error {
	if err := ic.refuseRestricted(ctx); err != nil {
		return err
	}
	private, readOnly := true, false
	if u, err := uuid.Parse(acc.Workgroup); err == nil {
		if wg, err := ic.db.FindWorkgroup(u); err == nil {
			name := path[strings.LastIndex(path, "/")+1:]
			if dir, ok := wg.FindPublicDir(name); ok {
				private, readOnly = false, dir.ReadOnly
			}
		}
	}
	if err := ic.db.CreateDirectory(acc, ic.share, path, private, readOnly); err != nil {
		return err
	}
	recordActivity(ic.db, ic.share, acc, stores.ActivityMkdir, path, "", 0)
	return nil
}

// Rename renames a file or a directory. What was renamed over goes, and the
// slabs only it referenced are unpinned.
func (ic *IndexdClient) Rename(ctx context.Context, acc stores.Account, oldName, newName string, isDir, force bool) error {
	if err := ic.refuseRestricted(ctx); err != nil {
		return err
	}
	var slabs []types.Hash256
	var err error
	if isDir {
		slabs, err = ic.db.RenameDirectory(acc, ic.share, oldName, newName, force)
	} else {
		slabs, err = ic.db.RenameFile(acc, ic.share, oldName, newName, force)
	}
	if err != nil {
		return err
	}

	// The objects are still of the same bytes, under names they no longer go by.
	ic.retag(ic.slabsOf(newName, isDir))
	recordActivity(ic.db, ic.share, acc, stores.ActivityRename, oldName, newName, 0)

	// The slabs are staged in the database, so a failure here only delays
	// their unpinning until the periodic retry.
	if len(slabs) > 0 && ic.unpinSlabs(ctx, slabs) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after renaming over %s: %v", newName, err)
		}
	}

	return nil
}

// slabsOf returns the slabs the path is made of, for the changes that leave the
// objects saying something other than what is so.
func (ic *IndexdClient) slabsOf(path string, batch bool) []types.Hash256 {
	keys, err := ic.db.SlabsOfPath(ic.share, ic.workgroup, path, batch)
	if err != nil {
		log.Printf("failed to look up the slabs of %s: %v", path, err)
		return nil
	}

	return keys
}

// pinnedObjects walks the whole object event log of this connection's app
// account and returns what it currently holds, keyed by slab. The log records
// every pin and unpin the account ever made, so the events are folded into the
// latest state of each key and the dropped ones are left out.
func (ic *IndexdClient) pinnedObjects(ctx context.Context) (map[types.Hash256]PinnedObject, error) {
	pinned := make(map[types.Hash256]PinnedObject)

	var cursor ObjectCursor
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		page, err := ic.backend.ListObjects(ctx, cursor, objectPageSize)
		if err != nil {
			return nil, fmt.Errorf("couldn't list objects: %v", err)
		}
		if len(page) == 0 {
			return pinned, nil
		}

		for _, obj := range page {
			if obj.Deleted {
				delete(pinned, obj.Key)
				continue
			}
			pinned[obj.Key] = obj
		}

		// The log is paginated on (UpdatedAt, Key) ascending and read with a
		// strict "greater than", so the last event of a page is the next
		// cursor. A backend that returns a page ending where the previous one
		// did would have this walk go around forever, so it stops instead.
		last := page[len(page)-1]
		if !last.UpdatedAt.After(cursor.After) && last.Key == cursor.Key {
			return pinned, nil
		}
		cursor = ObjectCursor{After: last.UpdatedAt, Key: last.Key}
	}
}

// DeleteAll deletes all objects on the share. This is used when a share is removed to ensure
// that all data is deleted from the Sia network.
func (ic *IndexdClient) DeleteAll(ctx context.Context) error {
	pinned, err := ic.pinnedObjects(ctx)
	if err != nil {
		return err
	}

	for key := range pinned {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ic.backend.DeleteObject(ctx, key); err != nil {
			log.Printf("couldn't delete object %s: %v", key, err)
		}
	}

	if err := ic.backend.PruneSlabs(ctx); err != nil {
		return fmt.Errorf("couldn't prune slabs: %v", err)
	}

	return nil
}

// OrphanedSlabs reports the slabs this connection has pinned that no file in
// the database references and that have been pinned for at least minAge. The
// age is what separates an orphan from an upload in flight: a slab is pinned
// before it is recorded, so a slab that has just appeared is expected to be
// unreferenced and must be left alone.
func (ic *IndexdClient) OrphanedSlabs(ctx context.Context, minAge time.Duration) ([]OrphanedSlab, error) {
	if minAge <= 0 {
		minAge = DefaultOrphanMinAge
	}

	pinned, err := ic.pinnedObjects(ctx)
	if err != nil {
		return nil, err
	}

	cutoff := time.Now().Add(-minAge)
	keys := make([]types.Hash256, 0, len(pinned))
	for key, obj := range pinned {
		if obj.UpdatedAt.After(cutoff) {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, nil
	}

	unreferenced, err := ic.db.UnreferencedSlabs(keys)
	if err != nil {
		return nil, fmt.Errorf("couldn't check slab references: %v", err)
	}

	orphans := make([]OrphanedSlab, 0, len(unreferenced))
	for _, key := range unreferenced {
		orphans = append(orphans, OrphanedSlab{
			Key:      key,
			Size:     pinned[key].Size,
			PinnedAt: pinned[key].UpdatedAt,
		})
	}

	// Oldest first: the longest-standing leak is the one worth looking at.
	sort.Slice(orphans, func(i, j int) bool {
		if !orphans[i].PinnedAt.Equal(orphans[j].PinnedAt) {
			return orphans[i].PinnedAt.Before(orphans[j].PinnedAt)
		}
		return bytes.Compare(orphans[i].Key[:], orphans[j].Key[:]) < 0
	})

	return orphans, nil
}

// UnpinOrphanedSlabs drops the slabs that OrphanedSlabs finds. The scan is run
// again here rather than taking a list from the caller, so that what is dropped
// is what is unreferenced and old enough at this moment, not what was when
// somebody last looked.
//
// Each slab is staged in the database before the backend is asked to drop it,
// so a slab the backend refuses is retried by the periodic unpin retry instead
// of being forgotten.
func (ic *IndexdClient) UnpinOrphanedSlabs(ctx context.Context, minAge time.Duration) (UnpinResult, error) {
	orphans, err := ic.OrphanedSlabs(ctx, minAge)
	if err != nil {
		return UnpinResult{}, err
	}
	if len(orphans) == 0 {
		return UnpinResult{}, nil
	}

	var res UnpinResult
	for _, orphan := range orphans {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		if err := ic.db.StageUnpin(ic.share, ic.workgroup, orphan.Key); err != nil {
			log.Printf("failed to stage unpin of orphaned slab %s: %v", orphan.Key, err)
			res.Failed++
			continue
		}
		if err := ic.backend.DeleteObject(ctx, orphan.Key); err != nil {
			log.Printf("failed to unpin orphaned slab %s, leaving it staged for retry: %v", orphan.Key, err)
			res.Failed++
			continue
		}
		if err := ic.db.UnstageUnpin(ic.share, ic.workgroup, orphan.Key); err != nil {
			log.Printf("failed to confirm unpin of orphaned slab %s: %v", orphan.Key, err)
		}

		res.Unpinned++
		res.Freed += orphan.Size
	}

	if res.Unpinned > 0 {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after unpinning orphans of share %s: %v", ic.share, err)
		}
		log.Printf("share %s, workgroup %d: unpinned %d orphaned slab(s), freeing %d bytes", ic.share, ic.workgroup, res.Unpinned, res.Freed)
	}

	return res, nil
}

// Close closes the client and releases all resources. The background workers
// are first asked to stop taking on new work and given shutdownDrainTimeout to
// finish what they still have in flight; whatever is left running by then is
// cancelled, so that Close always returns.
func (ic *IndexdClient) Close() error {
	ic.closeOnce.Do(func() { close(ic.drainChan) })

	drained := make(chan struct{})
	go func() {
		ic.wg.Wait()
		close(drained)
	}()

	select {
	case <-drained:
	case <-time.After(ic.drainTimeout):
		ic.cancel()
		<-drained
	}

	// Also releases the context of a shutdown that drained in time.
	ic.cancel()

	return ic.backend.Close()
}

// unpinSlabs deletes the given slabs, which have been staged as pending
// unpins, from the storage backend and confirms each successful one, so that
// only the failed ones stay staged for the periodic retry. It reports whether
// anything was unpinned, in which case the caller wants to prune.
func (ic *IndexdClient) unpinSlabs(ctx context.Context, keys []types.Hash256) bool {
	var dropped bool
	for _, key := range keys {
		err := ic.backend.DeleteObject(ctx, key)
		switch {
		case isNotFound(err):
			// A slab the account no longer holds is as unpinned as it gets:
			// asking again would only fail the same way.
			log.Printf("slab %s is not in the account any more, so it counts as unpinned", key)
		case err != nil:
			log.Printf("failed to delete slab %s, leaving it staged for retry: %v", key, err)
			continue
		default:
			dropped = true
		}
		if err := ic.db.UnstageUnpin(ic.share, ic.workgroup, key); err != nil {
			log.Printf("failed to confirm unpin of slab %s: %v", key, err)
		}
	}

	return dropped
}

// UnpinSlabs drops slabs that nothing references any more, for a caller that
// could not stage them: the workgroup whose connection pinned them is going,
// and this connection with it. What the backend refuses stays pinned.
func (ic *IndexdClient) UnpinSlabs(ctx context.Context, keys []types.Hash256) {
	if ic.unpinSlabs(ctx, keys) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after unpinning for a removed workgroup: %v", err)
		}
	}
}

// isNotFound reports whether the backend answered that there is no such object.
func isNotFound(err error) bool {
	return errors.Is(err, errObjectNotFound)
}

// retryPendingUnpins retries the unpins that could not be confirmed earlier,
// e.g. because the storage backend was unreachable or the process stopped in
// between. A slab whose key has become referenced again in the meantime — an
// upload of the same content is assigned the same key — is unstaged instead
// of unpinned.
func (ic *IndexdClient) retryPendingUnpins(ctx context.Context) {
	keys, err := ic.db.PendingUnpins(ic.share, ic.workgroup)
	if err != nil {
		log.Printf("failed to list pending unpins: %v", err)
		return
	}

	pending := keys[:0]
	for _, key := range keys {
		referenced, err := ic.db.SlabReferenced(key)
		if err != nil {
			log.Printf("failed to check references of slab %s: %v", key, err)
			continue
		}
		if referenced {
			if err := ic.db.UnstageUnpin(ic.share, ic.workgroup, key); err != nil {
				log.Printf("failed to unstage referenced slab %s: %v", key, err)
			}
			continue
		}
		pending = append(pending, key)
	}

	if len(pending) == 0 {
		return
	}
	if ic.unpinSlabs(ctx, pending) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after retrying unpins: %v", err)
		}
	}
}

// requeueStrandedPieces requeues the pieces whose claim never completed,
// which is what a process stop between claiming and completing leaves behind.
// suspects carries the pieces that were already stranded on the previous
// sweep, and only those are requeued: a claim that is merely slow gets a full
// sweep interval to finish, and the pieces this client is working on right
// now are skipped outright. It returns the suspects for the next sweep.
func (ic *IndexdClient) requeueStrandedPieces(suspects map[uint64]struct{}) map[uint64]struct{} {
	ids, err := ic.db.StrandedPieces(ic.share, ic.workgroup)
	if err != nil {
		log.Printf("failed to list stranded pieces: %v", err)
		return suspects
	}

	next := make(map[uint64]struct{}, len(ids))
	var confirmed []uint64
	for _, id := range ids {
		if ic.isClaimed(id) {
			continue
		}
		next[id] = struct{}{}
		if _, ok := suspects[id]; ok {
			confirmed = append(confirmed, id)
		}
	}

	if len(confirmed) == 0 {
		return next
	}

	if err := ic.db.RequeueStrandedPieces(confirmed); err != nil {
		log.Printf("failed to requeue stranded pieces: %v", err)
		return next
	}
	log.Printf("share %s: requeued %d stranded pieces", ic.share, len(confirmed))

	// The requeued pieces are new work for the workers and the packer.
	select {
	case ic.jobsChan <- struct{}{}:
	default:
	}
	select {
	case ic.packChan <- struct{}{}:
	default:
	}

	return next
}

// dropSlabIfUnreferenced unpins the given slab unless a file still references
// it. A slab whose completion found none of its files left is usually
// orphaned, but slabs are content-addressed: another file of the same content
// may share the key, and unpinning it would destroy that file's data. When in
// doubt, the slab is left pinned, which at worst leaks storage.
func (ic *IndexdClient) dropSlabIfUnreferenced(ctx context.Context, key types.Hash256) {
	referenced, err := ic.db.SlabReferenced(key)
	if err != nil {
		log.Printf("failed to check references of slab %s, leaving it pinned: %v", key, err)
		return
	}
	if referenced {
		return
	}

	// Staging first makes the unpin survive a failure to reach the backend:
	// the slab stays listed until the periodic retry confirms it.
	if err := ic.db.StageUnpin(ic.share, ic.workgroup, key); err != nil {
		log.Printf("failed to stage unpin of slab %s: %v", key, err)
	}
	if ic.unpinSlabs(ctx, []types.Hash256{key}) {
		if err := ic.backend.PruneSlabs(ctx); err != nil {
			log.Printf("failed to prune slabs after late completion for %s: %v", key, err)
		}
	}
}

// processUpload checks if there is a complete slab and uploads it.
func (ic *IndexdClient) processUpload(ctx context.Context) error {
	job, err := ic.db.ClaimUploadJob(ic.share, ic.workgroup, ic.slabSize)
	if err != nil {
		return err
	}
	ic.markClaimed(job.MetadataID)
	defer ic.unmarkClaimed(job.MetadataID)

	key, err := ic.upload(ctx, bytes.NewReader(job.Data), ic.tag([]stores.UploadJob{job}))
	if err != nil {
		if permanentRefusal(err) {
			ic.park([]stores.UploadJob{job}, err)
			return nil
		}
		_ = ic.db.RequeueUploadJob(job.UploadID, job.MetadataID)
		return fmt.Errorf("couldn't upload slab: %v", err)
	}

	err = completeWithRetry(func() error {
		return ic.db.CompleteUploadJob(job.MetadataID, job.BufferID, key)
	})
	if err != nil {
		if errors.Is(err, stores.ErrNotFound) {
			// The file has likely been deleted.
			ic.dropSlabIfUnreferenced(ctx, key)
			return nil
		}

		// The claim is already out of the queue, so leaving the completion
		// unrecorded would strand the buffer; requeue it instead. The slab is
		// left pinned, because the failure may have been an ambiguous commit
		// that did record it, and deleting it then would lose file data. If
		// it truly went unrecorded, the requeued buffer uploads the same
		// content again, which yields the same key.
		if rerr := ic.db.RequeueUploadJob(job.UploadID, job.MetadataID); rerr != nil {
			log.Printf("failed to requeue piece %d of unrecorded slab %s: %v", job.MetadataID, key, rerr)
		}
		return fmt.Errorf("couldn't complete upload job for slab %s: %v", key, err)
	}

	return nil
}

// permanentRefusal reports whether the indexer refused a slab for a reason no retry
// will change: the account is over its storage limit, or the redundancy is not accepted.
func permanentRefusal(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "storage limit exceeded") || strings.Contains(msg, "redundancy")
}

// park takes the refused jobs out of the queue until there is room again, and
// notes each file that just became stuck in the feed.
func (ic *IndexdClient) park(jobs []stores.UploadJob, cause error) {
	fresh, err := ic.db.ParkUploadJobs(jobs)
	if err != nil {
		log.Printf("failed to park %d piece(s) of share %s, workgroup %d: %v", len(jobs), ic.share, ic.workgroup, err)
		for _, job := range jobs {
			_ = ic.db.RequeueUploadJob(job.UploadID, job.MetadataID)
		}
		return
	}
	log.Printf("share %s, workgroup %d: parked %d piece(s) the indexer refused: %v", ic.share, ic.workgroup, len(jobs), cause)
	for _, f := range fresh {
		recordActivity(ic.db, ic.share, f.Owner, stores.ActivityParked, f.Path, "", f.Size)
	}
}

// unparkIfRoom puts the parked jobs back in the queue once the indexer reports
// room for all of them, so that a renter who freed space or upgraded sees them
// stored, and nothing is uploaded only to be refused and parked again.
func (ic *IndexdClient) unparkIfRoom(ctx context.Context) {
	parked, err := ic.db.ParkedBytes(ic.share, ic.workgroup)
	if err != nil || parked == 0 {
		return
	}
	acc, err := ic.backend.Account(ctx)
	if err != nil || acc.MaxPinnedData < acc.PinnedData+parked {
		return
	}
	n, err := ic.db.UnparkUploadJobs(ic.share, ic.workgroup)
	if err != nil {
		log.Printf("failed to unpark the upload jobs of share %s, workgroup %d: %v", ic.share, ic.workgroup, err)
		return
	}
	if n == 0 {
		return
	}
	log.Printf("share %s, workgroup %d: %d parked piece(s) back in the queue", ic.share, ic.workgroup, n)
	select {
	case ic.jobsChan <- struct{}{}:
	default:
	}
	select {
	case ic.packChan <- struct{}{}:
	default:
	}
}

// packSlab concatenates the claimed pieces into the slab to upload, cutting the
// last one short at the slab boundary. The pieces are trimmed in place, so that
// what is left of each of them is the part that made it into the slab.
func packSlab(jobs []stores.UploadJob, size uint64) []byte {
	slab := make([]byte, 0, size)
	for i := range jobs {
		if uint64(len(slab)+len(jobs[i].Data)) > size {
			jobs[i].Data = jobs[i].Data[:size-uint64(len(slab))]
		}
		slab = append(slab, jobs[i].Data...)
	}

	return slab
}

// logPackedSlab reports which pieces went into the slab about to be uploaded,
// in the order in which they are laid out in it. The pieces are already trimmed
// to what fitted, so this is what the slab is made of, not what was claimed. A
// retry of the same plan says nothing.
func (ic *IndexdClient) logPackedSlab(jobs []stores.UploadJob, size int) {
	var b strings.Builder
	fmt.Fprintf(&b, "share %s, workgroup %d: packing %d piece(s) into a slab of %d out of %d bytes", ic.share, ic.workgroup, len(jobs), size, ic.slabSize)

	var offset uint64
	for _, job := range jobs {
		taken := uint64(len(job.Data))
		fmt.Fprintf(&b, "\n\tobject %d, metadata %d, buffer %d: %d bytes at slab offset %d", job.ObjectID, job.MetadataID, job.BufferID, taken, offset)
		if taken < job.DataLength {
			fmt.Fprintf(&b, " (split, %d bytes left for the next slab)", job.DataLength-taken)
		}
		offset += taken
	}

	plan := b.String()
	if plan == ic.lastPlan {
		return
	}
	ic.lastPlan = plan
	log.Println(plan)
}

// packing returns when an incomplete slab is uploaded. A full backlog uploads any
// leftovers at once, since writes held back by it would never complete them.
func (ic *IndexdClient) packing() time.Duration {
	if ic.backlog != nil && ic.backlog.full() {
		return time.Nanosecond
	}
	return ic.maxBufferAge
}

// processPackedSlab checks if the buffered pieces of several files add up to a
// slab and, if so, uploads them together as a single packed slab.
func (ic *IndexdClient) processPackedSlab(ctx context.Context) error {
	jobs, err := ic.db.ClaimPackedSlab(ic.share, ic.workgroup, ic.slabSize, ic.packing())
	if err != nil {
		return err
	}
	for _, job := range jobs {
		ic.markClaimed(job.MetadataID)
	}
	defer func() {
		for _, job := range jobs {
			ic.unmarkClaimed(job.MetadataID)
		}
	}()

	slab := packSlab(jobs, ic.slabSize)
	if ic.debug {
		ic.logPackedSlab(jobs, len(slab))
	}

	key, err := ic.upload(ctx, bytes.NewReader(slab), ic.tag(jobs))
	if err != nil {
		if permanentRefusal(err) {
			ic.park(jobs, err)
			return nil
		}
		for _, job := range jobs {
			if rerr := ic.db.RequeueUploadJob(job.UploadID, job.MetadataID); rerr != nil {
				log.Printf("failed to requeue packed piece %d: %v", job.MetadataID, rerr)
			}
		}
		return fmt.Errorf("couldn't upload packed slab: %v", err)
	}

	err = completeWithRetry(func() error {
		return ic.db.CompletePackedSlab(jobs, key)
	})
	if err != nil {
		if errors.Is(err, stores.ErrNotFound) {
			// Every file that went into the slab has been deleted since.
			ic.dropSlabIfUnreferenced(ctx, key)
			return nil
		}

		// The claim is already out of the queue, so leaving the completion
		// unrecorded would strand the pieces; requeue them instead. The slab
		// is left pinned, because the failure may have been an ambiguous
		// commit that did record it, and deleting it then would lose file
		// data. If it truly went unrecorded, the repacked pieces usually form
		// the identical slab again; at worst this one stays behind
		// unreferenced, under the key named below.
		for _, job := range jobs {
			if rerr := ic.db.RequeueUploadJob(job.UploadID, job.MetadataID); rerr != nil {
				log.Printf("failed to requeue piece %d of unrecorded packed slab %s: %v", job.MetadataID, key, rerr)
			}
		}
		return fmt.Errorf("couldn't complete packed slab %s: %v", key, err)
	}

	if ic.debug {
		log.Printf("share %s, workgroup %d: uploaded packed slab %s of %d bytes from %d piece(s)", ic.share, ic.workgroup, key, len(slab), len(jobs))
	}

	return nil
}

// packSlabs combines the pieces that are left buffered into packed slabs in the
// background.
func (ic *IndexdClient) packSlabs(ctx context.Context) {
	ticker := time.NewTicker(packInterval)
	defer ticker.Stop()

	delay := retryDelay
	for {
		select {
		case <-ic.drainChan:
			return
		default:
		}

		// A packed slab may leave a remainder behind that, together with
		// what is still buffered, fills another one, so keep going until
		// there is nothing left to pack.
		err := ic.processPackedSlab(ctx)
		if err == nil {
			delay = retryDelay
			continue
		}

		if !errors.Is(err, stores.ErrNoUploadJobs) {
			// A slab cut short by Close is not a failure worth
			// reporting; its pieces are back in the queue.
			if ctx.Err() != nil {
				return
			}

			ic.packFailures.report(fmt.Sprintf("share %s, workgroup %d: failed to pack a slab", ic.share, ic.workgroup), delay, err)

			// The pieces are back in the queue, so the wait is what
			// keeps a backend that fails every slab from being asked
			// again every second for as long as it is down.
			select {
			case <-ic.drainChan:
				return
			case <-time.After(delay):
			}
			delay = nextRetry(delay)
			continue
		}

		delay = retryDelay

		// Nothing to pack: wait until another upload has left a piece
		// behind, with a periodic fallback in case the signal was missed.
		select {
		case <-ic.drainChan:
			return
		case <-ic.packChan:
		case <-ticker.C:
		}
	}
}

// cleanupUploadJobs periodically removes upload jobs that can no longer be
// processed, retries unconfirmed unpins, and requeues stranded pieces.
// Running once right away picks up what a previous run left behind.
func (ic *IndexdClient) cleanupUploadJobs(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	var suspects map[uint64]struct{}
	for {
		if err := ic.db.CleanupUploadJobs(); err != nil {
			log.Printf("failed to clean up upload jobs: %v", err)
		}
		ic.retryPendingUnpins(ctx)
		suspects = ic.requeueStrandedPieces(suspects)
		ic.unparkIfRoom(ctx)

		select {
		case <-ic.drainChan:
			return
		case <-ticker.C:
		}
	}
}

// logFragmentation reports what the check found. A connection holding no slabs
// has nothing to report: that is what every check of a share nobody has
// uploaded to finds, from the first one the connection runs onwards. A reading
// that has not changed since the last one says nothing either.
func (ic *IndexdClient) logFragmentation(stats stores.FragmentationStats) {
	if stats.Slabs == 0 {
		ic.lastFrag = nil
		return
	}
	if ic.lastFrag != nil && *ic.lastFrag == stats {
		return
	}
	ic.lastFrag = &stats

	if stats.Fragmented > 0 {
		log.Printf("share %s, workgroup %d: %d of %d slab(s) have %.0f%% or more dead space, which is %d bytes of the total %d wasted",
			ic.share, ic.workgroup, stats.Fragmented, stats.Slabs, ic.fragLevel*100, stats.FragmentedWasted, stats.Wasted)
		return
	}

	log.Printf("share %s, workgroup %d: no slab has %.0f%% or more dead space, with %d bytes wasted across %d slab(s)",
		ic.share, ic.workgroup, ic.fragLevel*100, stats.Wasted, stats.Slabs)
}

// checkFragmentation measures the dead space in the share's slabs. Nothing is
// repacked yet: the level is only reported.
func (ic *IndexdClient) checkFragmentation() (stores.FragmentationStats, error) {
	stats, err := ic.db.Fragmentation(ic.share, ic.workgroup, ic.slabSize, ic.fragLevel)
	if err != nil {
		return stores.FragmentationStats{}, err
	}

	if ic.debug {
		ic.logFragmentation(stats)
	}
	return stats, nil
}

// Fragmentation reports the dead space in this connection's slabs, listing
// those that reach threshold. A threshold outside of (0, 1] reports at the
// level the connection is configured with.
func (ic *IndexdClient) Fragmentation(ctx context.Context, threshold float64) (FragmentationReport, error) {
	if threshold <= 0 || threshold > 1 {
		threshold = ic.fragLevel
	}

	stats, err := ic.db.Fragmentation(ic.share, ic.workgroup, ic.slabSize, threshold)
	if err != nil {
		return FragmentationReport{}, fmt.Errorf("couldn't summarize the slabs: %v", err)
	}

	slabs, err := ic.db.PackedSlabs(ic.share, ic.workgroup, ic.slabSize, threshold)
	if err != nil {
		return FragmentationReport{}, fmt.Errorf("couldn't list the fragmented slabs: %v", err)
	}

	return FragmentationReport{
		Threshold: threshold,
		Stats:     stats,
		Slabs:     slabs,
	}, nil
}

// slabsFor is how many slabs the given amount of data is paid for by, once it
// has been packed.
func slabsFor(data, slabSize uint64) uint64 {
	return (data + slabSize - 1) / slabSize
}

// defragBatch picks the slabs one round empties: enough of the most fragmented
// ones that emptying them leaves the share paying for fewer slabs than it does
// now. Anything less frees nothing, since a slab short of full is paid for like
// a full one, so a listing that holds no such prefix is left alone.
//
// What is already buffered counts towards that, because the pieces are packed
// together with it: a slab whose remains fit in the room left in the slab those
// buffers will fill rides along at no cost of its own. Without that, a share
// would have to hold 1/threshold fragmented slabs before a round could act.
func defragBatch(slabs []stores.PackedSlab, slabSize, buffered uint64) []stores.PackedSlab {
	if slabSize == 0 {
		return nil
	}

	waiting := slabsFor(buffered, slabSize)

	var used uint64
	for i, slab := range slabs {
		used += slab.Used
		if uint64(i+1)+waiting >= slabsFor(buffered+used, slabSize)+1 {
			return slabs[:i+1]
		}
	}

	return nil
}

// defragmentSlab downloads what is still referenced in one slab and hands it to
// the database to be queued again. The slab is left pinned: the unpin it is
// staged for is confirmed by the periodic retry, which gives a read that
// started before the rewrite time to finish against the slab it was told to
// read from.
func (ic *IndexdClient) defragmentSlab(ctx context.Context, key types.Hash256) (uint64, error) {
	pieces, err := ic.db.SlabPieces(ic.share, ic.workgroup, key)
	if err != nil {
		return 0, err
	}
	if len(pieces) == 0 {
		return 0, nil
	}

	// Only what is live is downloaded, one piece at a time: the dead space
	// between them is what this is here to stop paying for, and the pieces of
	// a slab are few enough not to be worth running in parallel.
	var moved uint64
	for i := range pieces {
		var piece bytes.Buffer
		piece.Grow(int(pieces[i].DataLength))
		if err := ic.download(ctx, key, pieces[i].DataOffset, pieces[i].DataLength, &piece); err != nil {
			return 0, fmt.Errorf("couldn't download piece %d: %v", pieces[i].MetadataID, err)
		}
		if uint64(piece.Len()) != pieces[i].DataLength {
			return 0, fmt.Errorf("piece %d came back as %d of its %d bytes", pieces[i].MetadataID, piece.Len(), pieces[i].DataLength)
		}

		pieces[i].Data = piece.Bytes()
		moved += pieces[i].DataLength
	}

	if _, err := ic.db.RebufferSlab(ic.share, ic.workgroup, key, pieces); err != nil {
		return 0, err
	}

	// The runs are buffered again, to be uploaded into slabs of their own. What
	// is left of this one is less than it says it holds, and a round that moved
	// only some of the runs leaves it holding the rest.
	ic.retag([]types.Hash256{key})

	return moved, nil
}

// Defragment moves what is left in the most fragmented slabs back into the
// upload queue, for the packer to combine into fewer slabs than they take up
// now.
func (ic *IndexdClient) Defragment(ctx context.Context) (DefragmentReport, error) {
	slabs, err := ic.db.PackedSlabs(ic.share, ic.workgroup, ic.slabSize, ic.fragLevel)
	if err != nil {
		return DefragmentReport{}, fmt.Errorf("couldn't list the fragmented slabs: %v", err)
	}

	buffered, err := ic.db.BufferedBytes(ic.share, ic.workgroup)
	if err != nil {
		return DefragmentReport{}, fmt.Errorf("couldn't measure the buffered data: %v", err)
	}

	var report DefragmentReport
	for _, slab := range defragBatch(slabs, ic.slabSize, buffered) {
		moved, err := ic.defragmentSlab(ctx, slab.Key)
		if errors.Is(err, stores.ErrSlabInUse) || errors.Is(err, stores.ErrSlabChanged) {
			// The files moved on since they were listed. What the round did
			// move stays queued, and the next one sees them as they are now.
			continue
		}
		if err != nil {
			return report, fmt.Errorf("couldn't defragment slab %s: %v", slab.Key, err)
		}
		if moved == 0 {
			continue
		}

		report.Slabs++
		report.Moved += moved
		report.Reclaimed += slab.Wasted()
	}

	if report.Slabs > 0 {
		select {
		case ic.packChan <- struct{}{}:
		default:
		}
	}

	return report, nil
}

// awaitPacker waits until the data waiting in the database falls short of a
// slab, so that a round only adds to a queue the packer has caught up with. It
// reports whether it is worth going on.
func (ic *IndexdClient) awaitPacker(ctx context.Context) bool {
	deadline := time.Now().Add(defragWait)
	for {
		buffered, err := ic.db.BufferedBytes(ic.share, ic.workgroup)
		if err != nil {
			log.Printf("failed to measure the buffered data of share %s, workgroup %d: %v", ic.share, ic.workgroup, err)
			return false
		}
		if buffered < ic.slabSize {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}

		select {
		case <-ctx.Done():
			return false
		case <-ic.drainChan:
			return false
		case <-time.After(defragPoll):
		}
	}
}

// defragment repacks the fragmented slabs of the connection until nothing is
// left worth moving, one round at a time.
func (ic *IndexdClient) defragment(ctx context.Context) {
	for {
		if !ic.awaitPacker(ctx) {
			return
		}

		report, err := ic.Defragment(ctx)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("failed to defragment share %s, workgroup %d: %v", ic.share, ic.workgroup, err)
			}
			return
		}
		if report.Slabs == 0 {
			return
		}

		log.Printf("share %s, workgroup %d: moved %d bytes out of %d slab(s) to be packed again, freeing %d bytes of dead space",
			ic.share, ic.workgroup, report.Moved, report.Slabs, report.Reclaimed)
	}
}

// monitorFragmentation runs the fragmentation check in the background. Running
// once right away gives a reading without waiting out the first interval.
func (ic *IndexdClient) monitorFragmentation(ctx context.Context) {
	ticker := time.NewTicker(ic.fragInterval)
	defer ticker.Stop()

	for {
		// A check cut short by Close is not worth reporting.
		stats, err := ic.checkFragmentation()
		if err != nil && ctx.Err() == nil {
			log.Printf("failed to check the fragmentation of share %s, workgroup %d: %v", ic.share, ic.workgroup, err)
		}
		if err == nil && ic.defrag && stats.Fragmented > 0 {
			ic.defragment(ctx)
		}

		select {
		case <-ic.drainChan:
			return
		case <-ticker.C:
		}
	}
}

// processUploads runs the upload jobs in the background.
func (ic *IndexdClient) processUploads(ctx context.Context) {
	delay := retryDelay
	for {
		select {
		case <-ic.drainChan:
			return
		default:
		}

		err := ic.processUpload(ctx)
		if err == nil {
			delay = retryDelay
			continue
		}

		if errors.Is(err, stores.ErrNoUploadJobs) {
			delay = retryDelay
			// Wait until a new job is signaled, with a periodic fallback
			// poll in case the signal was missed.
			select {
			case <-ic.drainChan:
				return
			case <-ic.jobsChan:
			case <-time.After(time.Second):
			}
			continue
		}

		// A job cut short by Close is not a failure worth reporting.
		if ctx.Err() != nil {
			return
		}

		ic.uploadFailures.report(fmt.Sprintf("share %s, workgroup %d: failed to run upload job", ic.share, ic.workgroup), delay, err)

		select {
		case <-ic.drainChan:
			return
		case <-time.After(delay):
		}
		delay = nextRetry(delay)
	}
}
