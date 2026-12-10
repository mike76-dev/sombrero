package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/stores"
	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/accounts"
	sdk "go.sia.tech/siastorage"
)

// fakeAdmin is an indexd admin API in memory that checks what the service sends.
type fakeAdmin struct {
	quotas      map[string]accounts.Quota
	connectKeys map[string]accounts.ConnectKey
	preAuth     []accounts.PreAuthorizedKeyRequest
	deleted     []proto.Account
	fail        error
	keysInUse   bool  // the indexer has not pruned the deleted accounts yet
	rateErr     error // the explorer's exchange rate is unavailable
}

func newFakeAdmin() *fakeAdmin {
	return &fakeAdmin{
		quotas:      map[string]accounts.Quota{"default": {Key: "default", MaxPinnedData: 1e12, TotalUses: 5, FundTargetBytes: 4e9}},
		connectKeys: map[string]accounts.ConnectKey{},
	}
}

func (f *fakeAdmin) Quota(_ context.Context, key string) (accounts.Quota, error) {
	q, ok := f.quotas[key]
	if !ok {
		return accounts.Quota{}, ErrNotFound
	}
	return q, nil
}

func (f *fakeAdmin) PutQuota(_ context.Context, key string, req accounts.PutQuotaRequest) error {
	if f.fail != nil {
		return f.fail
	}
	f.quotas[key] = accounts.Quota{Key: key, Description: req.Description, MaxPinnedData: req.MaxPinnedData, TotalUses: req.TotalUses, FundTargetBytes: *req.FundTargetBytes}
	return nil
}

func (f *fakeAdmin) CreateConnectKey(_ context.Context, req accounts.AppConnectKeyRequest) (accounts.ConnectKey, error) {
	if f.fail != nil {
		return accounts.ConnectKey{}, f.fail
	}
	if _, ok := f.quotas[req.Quota]; !ok {
		return accounts.ConnectKey{}, ErrNotFound
	}
	k := accounts.ConnectKey{Key: fmt.Sprintf("ck_%d", len(f.connectKeys)+1), Description: req.Description, Quota: req.Quota}
	f.connectKeys[k.Key] = k
	return k, nil
}

func (f *fakeAdmin) ConnectKey(_ context.Context, key string) (accounts.ConnectKey, error) {
	k, ok := f.connectKeys[key]
	if !ok {
		return accounts.ConnectKey{}, ErrNotFound
	}
	return k, nil
}

func (f *fakeAdmin) UpdateConnectKey(_ context.Context, req accounts.AppConnectKeyRequest) error {
	k, ok := f.connectKeys[req.Key]
	if !ok {
		return ErrNotFound
	}
	k.Quota, k.Description = req.Quota, req.Description
	f.connectKeys[req.Key] = k
	return nil
}

func (f *fakeAdmin) DeleteConnectKey(_ context.Context, key string) error {
	if _, ok := f.connectKeys[key]; !ok {
		return ErrNotFound
	}
	if f.keysInUse {
		return ErrKeyInUse
	}
	delete(f.connectKeys, key)
	return nil
}

func (f *fakeAdmin) AddPreAuthorizedKey(_ context.Context, req accounts.PreAuthorizedKeyRequest) (accounts.PreAuthorizedKey, error) {
	if !req.PublicKey.VerifyHash(req.SigHash(), req.Signature) {
		return accounts.PreAuthorizedKey{}, errors.New("invalid signature")
	}
	if _, ok := f.connectKeys[req.ConnectKey]; !ok {
		return accounts.PreAuthorizedKey{}, ErrNotFound
	}
	f.preAuth = append(f.preAuth, req)
	return accounts.PreAuthorizedKey{PublicKey: req.PublicKey, ConnectKey: req.ConnectKey}, nil
}

func (f *fakeAdmin) DeleteAccount(_ context.Context, account proto.Account) error {
	f.deleted = append(f.deleted, account)
	return nil
}

// ExchangeRate is a siacoin's price in any currency, or the failure set on the fake.
func (f *fakeAdmin) ExchangeRate(context.Context, string) (float64, error) {
	if f.rateErr != nil {
		return 0, f.rateErr
	}
	return 0.004, nil
}

// fakeConnector derives an app key per pre-authorized key and remembers where it went.
type fakeConnector struct {
	servers []string
	appKeys map[types.PublicKey]types.PrivateKey
	fail    error
}

func (c *fakeConnector) Connect(_ context.Context, serverName string, preAuthorized types.PrivateKey) (types.PrivateKey, *sdk.SDK, error) {
	if c.fail != nil {
		return nil, nil, c.fail
	}
	c.servers = append(c.servers, serverName)
	appKey := types.GeneratePrivateKey()
	if c.appKeys == nil {
		c.appKeys = map[types.PublicKey]types.PrivateKey{}
	}
	c.appKeys[preAuthorized.PublicKey()] = appKey
	return appKey, nil, nil
}

// testConfig is a service on the share, billed in euro under a tax rule with a
// home rate, a business area and short periods.
func testConfig(share string) stores.ServiceConfig {
	return stores.ServiceConfig{
		Enabled: true, Share: share, PublicURL: "https://storage.example", TermsVersion: "2027-01",
		Billing: stores.BillingConfig{
			Currency: "EUR",
			LeadTime: stores.Period(7 * 24 * time.Hour), Grace: stores.Period(7 * 24 * time.Hour),
			Restriction: stores.Period(14 * 24 * time.Hour), Retention: stores.Period(60 * 24 * time.Hour),
			Issuer: "Example Storage\n1 Main Street\nTax number 12/345/67890",
			Tax: stores.TaxConfig{
				Home: "DE", Rates: map[string]float64{"DE": 19, "AT": 20},
				BusinessArea: []string{"AT", "FR", "NL"}, BusinessNote: "Reverse charge: the recipient accounts for the tax.",
			},
		},
	}
}

// newService sets up a store with an indexd share, a plan and a renter on it.
func newService(t *testing.T) (*Service, *stores.Database, *fakeAdmin, *fakeConnector, stores.Renter) {
	t.Helper()
	db := stores.NewTestStore(t, context.Background())
	t.Cleanup(db.Close)
	if err := db.RegisterShare(stores.Share{Name: "shared", Type: "indexd", ServerName: "https://indexer.example"}); err != nil {
		t.Fatalf("RegisterShare: %v", err)
	}
	for _, p := range []stores.Plan{
		{Key: "small", Name: "Small", QuotaBytes: 50e9, Price: 900, MaxMembers: 3, MaxWorkgroups: 2, Active: true},
		{Key: "team", Name: "Team", QuotaBytes: 500e9, Price: 2900, MaxMembers: 10, MaxWorkgroups: 5, Active: true},
	} {
		if err := db.SavePlan(p); err != nil {
			t.Fatalf("SavePlan: %v", err)
		}
	}
	r, err := db.CreateRenter(stores.Renter{Email: "alice@example.com", Handle: "acme", Plan: "small"}, "secret123")
	if err != nil {
		t.Fatalf("CreateRenter: %v", err)
	}
	admin, conn := newFakeAdmin(), &fakeConnector{}
	appID := types.HashBytes([]byte("sombrero"))
	s := New(db, admin, conn, nil, testConfig("shared"), appID)
	for _, key := range []string{"small", "team"} {
		p, _ := db.Plan(key)
		if err := s.SyncPlan(context.Background(), p); err != nil {
			t.Fatalf("SyncPlan(%s): %v", key, err)
		}
	}
	return s, db, admin, conn, r
}

// TestSyncPlan verifies that a plan becomes the quota of its key with the default quota's
// funding target, keeps its own target on a change, and is not stored when indexd refuses.
func TestSyncPlan(t *testing.T) {
	s, db, admin, _, _ := newService(t)
	ctx := context.Background()

	q := admin.quotas["small"]
	if q.MaxPinnedData != 50e9 || q.TotalUses != 2 || q.FundTargetBytes != 4e9 || q.Description != "Small" {
		t.Errorf("want the plan as a quota with the default funding target, got %+v", q)
	}
	admin.quotas["small"] = accounts.Quota{Key: "small", MaxPinnedData: 50e9, TotalUses: 2, FundTargetBytes: 7e9}
	if err := s.SavePlan(ctx, stores.Plan{Key: "small", Name: "Starter", QuotaBytes: 60e9, Price: 900, MaxMembers: 3, MaxWorkgroups: 3, Active: true}); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}
	if q := admin.quotas["small"]; q.MaxPinnedData != 60e9 || q.TotalUses != 3 || q.FundTargetBytes != 7e9 || q.Description != "Starter" {
		t.Errorf("want the quota changed with its own funding target kept, got %+v", q)
	}
	if p, err := db.Plan("small"); err != nil || p.Name != "Starter" || p.MaxWorkgroups != 3 {
		t.Errorf("want the plan stored, got %+v, %v", p, err)
	}

	admin.fail = errors.New("indexd down")
	if err := s.SavePlan(ctx, stores.Plan{Key: "big", Name: "Big", QuotaBytes: 1e12, MaxMembers: 1, MaxWorkgroups: 1}); err == nil {
		t.Fatal("SavePlan with indexd down: want an error")
	}
	if _, err := db.Plan("big"); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("want nothing stored when indexd refuses, got %v", err)
	}
	delete(admin.quotas, "default")
	admin.fail = nil
	if err := s.SyncPlan(ctx, stores.Plan{Key: "big", Name: "Big", QuotaBytes: 1e12, MaxMembers: 1, MaxWorkgroups: 1}); err == nil {
		t.Error("a new quota with no default to copy from: want an error")
	}
}

// TestCreateWorkgroup verifies the first workgroup: named after the handle, connect key under
// the plan's quota, a signed single-use pre-authorized key, full rights; then the limits.
func TestCreateWorkgroup(t *testing.T) {
	s, db, admin, conn, r := newService(t)
	ctx := context.Background()

	wg, err := s.CreateWorkgroup(ctx, r, "", "alice", "pw123456")
	if err != nil {
		t.Fatalf("CreateWorkgroup: %v", err)
	}
	if wg.Name != "acme" || wg.Renter != r.ID || wg.ID == 0 {
		t.Errorf("want the workgroup named after the handle and owned by the renter, got %+v", wg)
	}
	renter, _ := db.Renter(r.ID)
	ck, ok := admin.connectKeys[renter.ConnectKey]
	if !ok || ck.Quota != "small" || ck.Description != "acme" {
		t.Errorf("want a connect key under the small quota stored on the renter, got %q, %+v", renter.ConnectKey, admin.connectKeys)
	}
	if len(admin.preAuth) != 1 || admin.preAuth[0].ConnectKey != renter.ConnectKey || admin.preAuth[0].TotalUses != 1 || admin.preAuth[0].AllowedAppID == nil || *admin.preAuth[0].AllowedAppID != s.appID {
		t.Errorf("want one single-use pre-authorized key for this app under the connect key, got %+v", admin.preAuth)
	}
	if len(conn.servers) != 1 || conn.servers[0] != "https://indexer.example" {
		t.Errorf("want the connection made at the share's indexer, got %v", conn.servers)
	}
	share, _ := db.GetShare("shared")
	connected, appKey, err := db.IsConnected(wg, share)
	if err != nil || !connected || appKey.PublicKey() != conn.appKeys[admin.preAuth[0].PublicKey].PublicKey() {
		t.Errorf("want the connection stored with the derived app key, got %v %v %v", connected, appKey, err)
	}
	acc, err := db.FindAccount("alice", wg.UUID.String())
	if err != nil {
		t.Fatalf("FindAccount: %v", err)
	}
	if ar, err := db.GetAccessRights(share, acc); err != nil || !ar.ReadAccess || !ar.WriteAccess || !ar.DeleteAccess || !ar.ExecuteAccess {
		t.Errorf("want full rights for the first member, got %+v, %v", ar, err)
	}

	second, err := s.CreateWorkgroup(ctx, renter, "Sales", "bob", "pw123456")
	if err != nil || second.Name != "acme-sales" {
		t.Fatalf("want a second workgroup acme-sales, got %+v, %v", second, err)
	}
	if len(admin.connectKeys) != 1 || len(admin.preAuth) != 2 {
		t.Errorf("want the connect key reused and a second pre-authorized key, got %d keys, %d pre-authorizations", len(admin.connectKeys), len(admin.preAuth))
	}
	if _, err := s.CreateWorkgroup(ctx, renter, "more", "carol", "pw123456"); !errors.Is(err, ErrWorkgroupLimit) {
		t.Errorf("a third workgroup on a plan of two: want ErrWorkgroupLimit, got %v", err)
	}
	if _, err := s.CreateWorkgroup(ctx, renter, "no spaces", "carol", "pw123456"); !errors.Is(err, ErrInvalidSuffix) {
		t.Errorf("a bad suffix: want ErrInvalidSuffix, got %v", err)
	}

	if err := s.AddMember(renter, wg, "carol", "pw123456"); err != nil {
		t.Fatalf("AddMember: %v", err)
	}
	if err := s.AddMember(renter, second, "dave", "pw123456"); !errors.Is(err, ErrMemberLimit) {
		t.Errorf("a fourth member on a plan of three: want ErrMemberLimit, got %v", err)
	}
	if n, err := db.RenterMemberCount(r.ID); err != nil || n != 3 {
		t.Errorf("want three members across the workgroups, got %d, %v", n, err)
	}
	carol, _ := db.FindAccount("carol", wg.UUID.String())
	if ar, err := db.GetAccessRights(share, carol); err != nil || !ar.WriteAccess {
		t.Errorf("want full rights for the added member, got %+v, %v", ar, err)
	}
}

// TestCreateWorkgroupUndo verifies that a connection the indexer refuses leaves
// neither the workgroup nor its member behind, and that a missing share is refused.
func TestCreateWorkgroupUndo(t *testing.T) {
	s, db, _, conn, r := newService(t)
	ctx := context.Background()

	conn.fail = errors.New("indexer unreachable")
	if _, err := s.CreateWorkgroup(ctx, r, "", "alice", "pw123456"); err == nil {
		t.Fatal("CreateWorkgroup with the indexer down: want an error")
	}
	if wgs, err := db.RenterWorkgroups(r.ID); err != nil || len(wgs) != 0 {
		t.Errorf("want no workgroup left behind, got %+v, %v", wgs, err)
	}
	if wg, err := db.FindWorkgroupByName("acme"); err != nil || wg.ID != 0 {
		t.Errorf("want the name free again, got %+v, %v", wg, err)
	}
	renter, _ := db.Renter(r.ID)
	if renter.ConnectKey == "" {
		t.Error("want the connect key kept for the next attempt")
	}

	conn.fail = nil
	if _, err := s.CreateWorkgroup(ctx, renter, "", "alice", "pw123456"); err != nil {
		t.Errorf("CreateWorkgroup after the indexer is back: %v", err)
	}

	other := New(db, newFakeAdmin(), conn, nil, testConfig("missing"), s.appID)
	if _, err := other.CreateWorkgroup(ctx, renter, "x", "alice", "pw123456"); !errors.Is(err, ErrShareUnavailable) {
		t.Errorf("a missing share: want ErrShareUnavailable, got %v", err)
	}
}

// TestChangePlan verifies that a plan change moves the connect key to the new
// quota and is refused below what the renter already uses.
func TestChangePlan(t *testing.T) {
	s, db, admin, _, r := newService(t)
	ctx := context.Background()

	if _, err := s.CreateWorkgroup(ctx, r, "", "alice", "pw123456"); err != nil {
		t.Fatalf("CreateWorkgroup: %v", err)
	}
	r, _ = db.Renter(r.ID)
	r, err := s.ChangePlan(ctx, r, "team")
	if err != nil || r.Plan != "team" {
		t.Fatalf("ChangePlan: want the team plan, got %+v, %v", r, err)
	}
	if ck := admin.connectKeys[r.ConnectKey]; ck.Quota != "team" {
		t.Errorf("want the connect key under the team quota, got %+v", ck)
	}
	if stored, _ := db.Renter(r.ID); stored.Plan != "team" {
		t.Errorf("want the plan stored, got %+v", stored)
	}

	for i := range 4 {
		if _, err := s.CreateWorkgroup(ctx, r, fmt.Sprintf("w%d", i), "alice", "pw123456"); err != nil {
			t.Fatalf("CreateWorkgroup %d: %v", i, err)
		}
	}
	if _, err := s.ChangePlan(ctx, r, "small"); !errors.Is(err, ErrPlanTooSmall) {
		t.Errorf("a downgrade below five workgroups: want ErrPlanTooSmall, got %v", err)
	}
	if _, err := s.ChangePlan(ctx, r, "none"); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("an unknown plan: want ErrNotFound, got %v", err)
	}
}

// TestRemoveWorkgroup verifies that removing a workgroup deletes its account at the
// indexer and frees its slot in the plan.
func TestRemoveWorkgroup(t *testing.T) {
	s, db, admin, _, r := newService(t)
	ctx := context.Background()

	wg, err := s.CreateWorkgroup(ctx, r, "", "alice", "pw123456")
	if err != nil {
		t.Fatalf("CreateWorkgroup: %v", err)
	}
	r, _ = db.Renter(r.ID)
	if _, err := s.CreateWorkgroup(ctx, r, "sales", "bob", "pw123456"); err != nil {
		t.Fatalf("CreateWorkgroup(sales): %v", err)
	}
	if err := s.RemoveWorkgroup(ctx, wg); err != nil {
		t.Fatalf("RemoveWorkgroup: %v", err)
	}
	if len(admin.deleted) != 1 {
		t.Errorf("want the one account deleted at the indexer, got %v", admin.deleted)
	}
	if wgs, err := db.RenterWorkgroups(r.ID); err != nil || len(wgs) != 1 || wgs[0].Name != "acme-sales" {
		t.Errorf("want only acme-sales left, got %+v, %v", wgs, err)
	}
	if _, err := s.CreateWorkgroup(ctx, r, "", "alice", "pw123456"); err != nil {
		t.Errorf("want the slot free again, got %v", err)
	}
}

// TestCloseRenter verifies that closing deletes every connected account at the
// indexer, then the connect key and the workgroups, and marks the renter closed.
func TestCloseRenter(t *testing.T) {
	s, db, admin, conn, r := newService(t)
	ctx := context.Background()

	for _, suffix := range []string{"", "sales"} {
		if _, err := s.CreateWorkgroup(ctx, r, suffix, "alice", "pw123456"); err != nil {
			t.Fatalf("CreateWorkgroup(%q): %v", suffix, err)
		}
		r, _ = db.Renter(r.ID)
	}
	if err := s.CloseRenter(ctx, r); err != nil {
		t.Fatalf("CloseRenter: %v", err)
	}
	if len(admin.deleted) != 2 {
		t.Fatalf("want both accounts deleted at the indexer, got %v", admin.deleted)
	}
	for _, appKey := range conn.appKeys {
		found := false
		for _, acc := range admin.deleted {
			found = found || acc == AccountOf(appKey)
		}
		if !found {
			t.Errorf("want the account of %v deleted", appKey.PublicKey())
		}
	}
	if _, ok := admin.connectKeys[r.ConnectKey]; ok {
		t.Error("want the connect key deleted")
	}
	if wgs, err := db.RenterWorkgroups(r.ID); err != nil || len(wgs) != 0 {
		t.Errorf("want the workgroups gone, got %+v, %v", wgs, err)
	}
	if closed, _ := db.Renter(r.ID); closed.Status != stores.RenterClosed || closed.ConnectKey != "" {
		t.Errorf("want the renter closed without a connect key, got %+v", closed)
	}
}

// TestCloseRenterKeyInUse verifies that a connect key the indexer still holds on
// to does not stop the closing, and goes on a later billing run.
func TestCloseRenterKeyInUse(t *testing.T) {
	s, db, admin, _, r := newService(t)
	ctx := context.Background()
	if _, err := s.CreateWorkgroup(ctx, r, "", "alice", "pw123456"); err != nil {
		t.Fatalf("CreateWorkgroup: %v", err)
	}
	r, _ = db.Renter(r.ID)

	admin.keysInUse = true
	if err := s.CloseRenter(ctx, r); err != nil {
		t.Fatalf("CloseRenter: %v", err)
	}
	closed, _ := db.Renter(r.ID)
	if closed.Status != stores.RenterClosed || closed.ConnectKey != r.ConnectKey {
		t.Fatalf("want the renter closed with the key kept, got %+v", closed)
	}
	if err := s.Bill(ctx, time.Now()); err != nil {
		t.Fatalf("Bill with the key in use: %v", err)
	}
	if _, ok := admin.connectKeys[r.ConnectKey]; !ok {
		t.Fatal("want the key still at the indexer")
	}

	admin.keysInUse = false
	if err := s.Bill(ctx, time.Now()); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if _, ok := admin.connectKeys[r.ConnectKey]; ok {
		t.Error("want the key deleted at the indexer")
	}
	if closed, _ = db.Renter(r.ID); closed.ConnectKey != "" {
		t.Errorf("want the key off the record, got %+v", closed)
	}
}

// TestWorkgroupName verifies the naming rule for a renter's workgroups.
func TestWorkgroupName(t *testing.T) {
	for _, c := range []struct{ suffix, want string }{{"", "acme"}, {"sales", "acme-sales"}, {"EU1", "acme-eu1"}} {
		if got, err := WorkgroupName("acme", c.suffix); err != nil || got != c.want {
			t.Errorf("WorkgroupName(acme, %q): want %q, got %q, %v", c.suffix, c.want, got, err)
		}
	}
	for _, suffix := range []string{"-", "a b", "toolongtoolongtoolongx", "ü"} {
		if _, err := WorkgroupName("acme", suffix); !errors.Is(err, ErrInvalidSuffix) {
			t.Errorf("WorkgroupName(acme, %q): want ErrInvalidSuffix, got %v", suffix, err)
		}
	}
}
