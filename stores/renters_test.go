package stores

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// addPlan stores a plan and returns it.
func addPlan(t *testing.T, db *Database, key string, price int64) Plan {
	t.Helper()
	p := Plan{Key: key, Name: "Plan " + key, QuotaBytes: 100e9, Price: price, MaxMembers: 5, MaxWorkgroups: 2, Active: true}
	if err := db.SavePlan(p); err != nil {
		t.Fatalf("SavePlan(%q): %v", key, err)
	}
	return p
}

// addRenter stores a renter on the plan with a password and returns it.
func addRenter(t *testing.T, db *Database, email, handle, plan string) Renter {
	t.Helper()
	r, err := db.CreateRenter(Renter{Email: email, Handle: handle, Plan: plan, Country: "de"}, "secret123")
	if err != nil {
		t.Fatalf("CreateRenter(%q): %v", handle, err)
	}
	return r
}

// TestPlans verifies that a plan is saved, replaced in place, found by key and
// listed cheapest first, and that the key must suit an indexd quota name.
func TestPlans(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()

	addPlan(t, db, "team", 2900)
	small := addPlan(t, db, "small", 900)
	got, err := db.Plan("small")
	if err != nil || got != small {
		t.Fatalf("Plan: want %+v, got %+v, %v", small, got, err)
	}

	small.Name, small.QuotaBytes, small.Active = "Starter", 50e9, false
	if err := db.SavePlan(small); err != nil {
		t.Fatalf("SavePlan again: %v", err)
	}
	if got, err := db.Plan("small"); err != nil || got != small {
		t.Errorf("want the plan replaced, got %+v, %v", got, err)
	}

	plans, err := db.Plans()
	if err != nil || len(plans) != 2 || plans[0].Key != "small" || plans[1].Key != "team" {
		t.Errorf("want both plans cheapest first, got %+v, %v", plans, err)
	}
	if _, err := db.Plan("none"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown plan: want ErrNotFound, got %v", err)
	}
	for _, bad := range []Plan{
		{Key: "Has Spaces", Name: "x", MaxMembers: 1, MaxWorkgroups: 1},
		{Key: "zero-members", Name: "x", MaxMembers: 0, MaxWorkgroups: 1},
	} {
		if err := db.SavePlan(bad); err == nil {
			t.Errorf("SavePlan(%+v): want an error", bad)
		}
	}
}

// TestRenters verifies that a renter is created pending with folded e-mail and handle, found
// three ways, kept unique, edited, moved between statuses, listed, and owns their workgroups.
func TestRenters(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	addPlan(t, db, "team", 2900)

	r, err := db.CreateRenter(Renter{Email: " Alice@Example.COM ", Handle: "Acme", Plan: "small", Country: "de", BillingName: "Acme GmbH", TermsVersion: "2027-01", TermsAcceptedAt: time.Now()}, "secret123")
	if err != nil {
		t.Fatalf("CreateRenter: %v", err)
	}
	if r.ID == 0 || r.Email != "alice@example.com" || r.Handle != "acme" || r.Country != "DE" || r.Status != RenterPending || r.StatusSince.IsZero() || r.CreatedAt.IsZero() {
		t.Errorf("want a pending renter with folded e-mail and handle, got %+v", r)
	}
	if !r.EmailVerifiedAt.IsZero() || r.TermsAcceptedAt.IsZero() || r.DepositAddress != "" || r.Credit != 0 {
		t.Errorf("want no verification, the terms accepted, no deposit address and no credit, got %+v", r)
	}

	for _, bad := range []Renter{
		{Email: "bob@example.com", Handle: "acme", Plan: "small"},
		{Email: "ALICE@example.com", Handle: "other", Plan: "small"},
	} {
		if _, err := db.CreateRenter(bad, ""); !errors.Is(err, ErrRenterExists) {
			t.Errorf("CreateRenter(%+v): want ErrRenterExists, got %v", bad, err)
		}
	}
	for _, handle := range []string{"ab", "has-dash", "toolongtoolongtoolong", ""} {
		if _, err := db.CreateRenter(Renter{Email: handle + "@example.com", Handle: handle, Plan: "small"}, ""); !errors.Is(err, ErrInvalidHandle) {
			t.Errorf("CreateRenter with handle %q: want ErrInvalidHandle, got %v", handle, err)
		}
	}
	if _, err := db.CreateRenter(Renter{Email: "bob@example.com", Handle: "bob", Plan: "none"}, ""); err == nil {
		t.Error("CreateRenter on an unknown plan: want an error")
	}

	for name, find := range map[string]func() (Renter, error){
		"by ID":     func() (Renter, error) { return db.Renter(r.ID) },
		"by e-mail": func() (Renter, error) { return db.RenterByEmail("alice@EXAMPLE.com") },
		"by handle": func() (Renter, error) { return db.RenterByHandle("ACME") },
	} {
		if got, err := find(); err != nil || got.ID != r.ID || got.Email != r.Email {
			t.Errorf("%s: want the renter, got %+v, %v", name, got, err)
		}
	}
	if _, err := db.Renter(999); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown renter: want ErrNotFound, got %v", err)
	}

	r.Plan, r.NextPlan, r.ConnectKey, r.BillingAddress, r.TaxID, r.Notes = "team", "small", "ck_123", "1 Main Street\nSpringfield", "DE123456789", "first customer"
	if err := db.SetRenterStripe(r.ID, "cus_1", "pm_1", "Visa ending in 4242"); err != nil {
		t.Fatalf("SetRenterStripe: %v", err)
	}
	if err := db.UpdateRenter(r); err != nil {
		t.Fatalf("UpdateRenter: %v", err)
	}
	got, err := db.Renter(r.ID)
	if err != nil || got.Plan != "team" || got.NextPlan != "small" || got.ConnectKey != "ck_123" || got.BillingAddress != r.BillingAddress || got.TaxID != r.TaxID || got.StripeCustomer != "cus_1" || got.StripeMethod != "pm_1" || got.StripeLabel != "Visa ending in 4242" || got.Notes != r.Notes {
		t.Errorf("want the edits stored, got %+v, %v", got, err)
	}
	if err := db.UpdateRenter(Renter{ID: 999, Email: "x@example.com", Plan: "team"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateRenter of nobody: want ErrNotFound, got %v", err)
	}

	bob := addRenter(t, db, "bob@example.com", "bob", "small")
	bob.Email = "alice@example.com"
	if err := db.UpdateRenter(bob); !errors.Is(err, ErrRenterExists) {
		t.Errorf("UpdateRenter to a taken e-mail: want ErrRenterExists, got %v", err)
	}

	if err := db.SetRenterStatus(r.ID, RenterActive); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	active, _ := db.Renter(r.ID)
	if active.Status != RenterActive || !active.StatusSince.After(r.StatusSince) {
		t.Errorf("want active since now, got %+v", active)
	}
	if err := db.SetRenterStatus(r.ID, RenterActive); err != nil {
		t.Fatalf("SetRenterStatus again: %v", err)
	}
	if again, _ := db.Renter(r.ID); !again.StatusSince.Equal(active.StatusSince) {
		t.Errorf("want the date kept on a repeated status, got %v then %v", active.StatusSince, again.StatusSince)
	}
	if err := db.SetRenterStatus(r.ID, "bogus"); err == nil {
		t.Error("SetRenterStatus(bogus): want an error")
	}
	if err := db.SetRenterStatus(999, RenterActive); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetRenterStatus of nobody: want ErrNotFound, got %v", err)
	}

	if err := db.VerifyRenterEmail(r.ID); err != nil {
		t.Fatalf("VerifyRenterEmail: %v", err)
	}
	verified, _ := db.Renter(r.ID)
	if verified.EmailVerifiedAt.IsZero() {
		t.Error("want the e-mail verified")
	}
	if err := db.VerifyRenterEmail(r.ID); err != nil {
		t.Fatalf("VerifyRenterEmail again: %v", err)
	}
	if again, _ := db.Renter(r.ID); !again.EmailVerifiedAt.Equal(verified.EmailVerifiedAt) {
		t.Error("want the first verification date kept")
	}

	renters, err := db.Renters()
	if err != nil || len(renters) != 2 || renters[0].ID != r.ID || renters[1].ID != bob.ID {
		t.Errorf("want both renters oldest first, got %+v, %v", renters, err)
	}

	// Workgroups name their renter, and a renter sees only their own.
	for _, wg := range []Workgroup{{UUID: uuid.New(), Name: "acme", Renter: r.ID}, {UUID: uuid.New(), Name: "acme-sales", Renter: r.ID}, {UUID: uuid.New(), Name: "bob", Renter: bob.ID}, {UUID: uuid.New(), Name: "self-hosted"}} {
		if err := db.AddWorkgroup(wg); err != nil {
			t.Fatalf("AddWorkgroup(%s): %v", wg.Name, err)
		}
	}
	wgs, err := db.RenterWorkgroups(r.ID)
	if err != nil || len(wgs) != 2 || wgs[0].Name != "acme" || wgs[1].Name != "acme-sales" || wgs[0].Renter != r.ID {
		t.Errorf("want alice's two workgroups, got %+v, %v", wgs, err)
	}
	if wg, err := db.FindWorkgroupByName("self-hosted"); err != nil || wg.Renter != 0 {
		t.Errorf("want no renter on the self-hosted workgroup, got %+v, %v", wg, err)
	}
	if wg, err := db.FindWorkgroupByName("bob"); err != nil || wg.Renter != bob.ID {
		t.Errorf("want bob's workgroup to name bob, got %+v, %v", wg, err)
	}
	if all, err := db.GetWorkgroups(); err != nil || len(all) != 4 {
		t.Errorf("want all four workgroups listed, got %d, %v", len(all), err)
	}
	if err := db.AddWorkgroup(Workgroup{UUID: uuid.New(), Renter: 999}); err == nil {
		t.Error("AddWorkgroup for nobody: want an error")
	}
}

// TestWorkgroupRestricted verifies that only the workgroups of a restricted or
// suspended renter refuse writes, and a self-hosted one never does.
func TestWorkgroupRestricted(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()

	addPlan(t, db, "team", 2900)
	r := addRenter(t, db, "alice@example.com", "acme", "team")
	acme, selfHosted := Workgroup{UUID: uuid.New(), Name: "acme", Renter: r.ID}, Workgroup{UUID: uuid.New(), Name: "self-hosted"}
	for _, wg := range []Workgroup{acme, selfHosted} {
		if err := db.AddWorkgroup(wg); err != nil {
			t.Fatalf("AddWorkgroup(%s): %v", wg.Name, err)
		}
	}
	id := func(name string) int {
		wg, err := db.FindWorkgroupByName(name)
		if err != nil {
			t.Fatalf("FindWorkgroupByName(%s): %v", name, err)
		}
		return wg.ID
	}

	for _, tt := range []struct {
		status RenterStatus
		want   bool
	}{{RenterActive, false}, {RenterPastDue, false}, {RenterRestricted, true}, {RenterSuspended, true}} {
		if err := db.SetRenterStatus(r.ID, tt.status); err != nil {
			t.Fatalf("SetRenterStatus(%s): %v", tt.status, err)
		}
		if got, err := db.WorkgroupRestricted(id("acme")); err != nil || got != tt.want {
			t.Errorf("%s: want %v, got %v, %v", tt.status, tt.want, got, err)
		}
		if got, err := db.WorkgroupSuspended(acme.UUID.String()); err != nil || got != (tt.status == RenterSuspended) {
			t.Errorf("%s: want suspended %v, got %v, %v", tt.status, tt.status == RenterSuspended, got, err)
		}
	}
	if got, err := db.WorkgroupSuspended(selfHosted.UUID.String()); err != nil || got {
		t.Errorf("a self-hosted workgroup: want not suspended, got %v, %v", got, err)
	}
	if err := db.HoldRenter(r.ID, true); err != nil {
		t.Fatalf("HoldRenter: %v", err)
	}
	if held, _ := db.Renter(r.ID); !held.Held {
		t.Errorf("want the renter held, got %+v", held)
	}
	if err := db.HoldRenter(999, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("holding nobody: want ErrNotFound, got %v", err)
	}
	if got, err := db.WorkgroupRestricted(id("self-hosted")); err != nil || got {
		t.Errorf("a self-hosted workgroup: want false, got %v, %v", got, err)
	}
	if got, err := db.WorkgroupRestricted(999); err != nil || got {
		t.Errorf("no workgroup: want false, got %v, %v", got, err)
	}
}

// TestRenterPasswords verifies that a renter logs in with the e-mail in any case and the
// password, that a wrong password, unknown address or missing password does not, and resets.
func TestRenterPasswords(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	alice := addRenter(t, db, "alice@example.com", "alice", "small")
	if _, err := db.CreateRenter(Renter{Email: "nopass@example.com", Handle: "nopass", Plan: "small"}, ""); err != nil {
		t.Fatalf("CreateRenter without a password: %v", err)
	}

	if got, err := db.AuthenticateRenter("ALICE@example.com", "secret123"); err != nil || got.ID != alice.ID {
		t.Errorf("want alice logged in, got %+v, %v", got, err)
	}
	for _, c := range [][2]string{{"alice@example.com", "wrong"}, {"nobody@example.com", "secret123"}, {"nopass@example.com", ""}, {"nopass@example.com", "anything"}} {
		if _, err := db.AuthenticateRenter(c[0], c[1]); !errors.Is(err, ErrRenterLogin) {
			t.Errorf("AuthenticateRenter(%q, %q): want ErrRenterLogin, got %v", c[0], c[1], err)
		}
	}

	if err := db.SetRenterPassword(alice.ID, "newpass456"); err != nil {
		t.Fatalf("SetRenterPassword: %v", err)
	}
	if _, err := db.AuthenticateRenter("alice@example.com", "secret123"); !errors.Is(err, ErrRenterLogin) {
		t.Errorf("the old password: want ErrRenterLogin, got %v", err)
	}
	if _, err := db.AuthenticateRenter("alice@example.com", "newpass456"); err != nil {
		t.Errorf("the new password: %v", err)
	}
	if err := db.SetRenterPassword(999, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetRenterPassword of nobody: want ErrNotFound, got %v", err)
	}
}

// TestDropUnverifiedRenters verifies that a signup whose verification lapsed is
// dropped, while one with a live token and a renter made by hand stay.
func TestDropUnverifiedRenters(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	lapsed := addRenter(t, db, "lapsed@example.com", "lapsed", "small")
	live := addRenter(t, db, "live@example.com", "live", "small")
	byHand := addRenter(t, db, "byhand@example.com", "byhand", "small")
	if _, err := db.CreateRenterToken(lapsed.ID, TokenVerify, -time.Minute); err != nil {
		t.Fatalf("CreateRenterToken: %v", err)
	}
	if _, err := db.CreateRenterToken(live.ID, TokenVerify, -time.Minute); err != nil {
		t.Fatalf("CreateRenterToken: %v", err)
	}
	if _, err := db.CreateRenterToken(live.ID, TokenVerify, time.Hour); err != nil {
		t.Fatalf("CreateRenterToken: %v", err)
	}
	if dropped, err := db.DropUnverifiedRenters(); err != nil || dropped != 1 {
		t.Fatalf("DropUnverifiedRenters: want one dropped, got %d, %v", dropped, err)
	}
	if _, err := db.Renter(lapsed.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("want the lapsed signup gone, got %v", err)
	}
	for _, kept := range []Renter{live, byHand} {
		if _, err := db.Renter(kept.ID); err != nil {
			t.Errorf("want %s kept, got %v", kept.Handle, err)
		}
	}
}

// TestRenterTokens verifies that a token is consumed once, for its purpose only,
// before it expires, and that expiry sweeps the old ones.
func TestRenterTokens(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	alice := addRenter(t, db, "alice@example.com", "alice", "small")

	verify, err := db.CreateRenterToken(alice.ID, TokenVerify, time.Hour)
	if err != nil || len(verify) < 40 {
		t.Fatalf("CreateRenterToken: want a long token, got %q, %v", verify, err)
	}
	if _, err := db.ConsumeRenterToken(verify, TokenReset); !errors.Is(err, ErrNotFound) {
		t.Errorf("a token for another purpose: want ErrNotFound, got %v", err)
	}
	if got, err := db.ConsumeRenterToken(verify, TokenVerify); err != nil || got.ID != alice.ID {
		t.Errorf("want alice from her token, got %+v, %v", got, err)
	}
	if _, err := db.ConsumeRenterToken(verify, TokenVerify); !errors.Is(err, ErrNotFound) {
		t.Errorf("a token used twice: want ErrNotFound, got %v", err)
	}
	if _, err := db.ConsumeRenterToken("nothing", TokenVerify); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown token: want ErrNotFound, got %v", err)
	}

	expired, err := db.CreateRenterToken(alice.ID, TokenReset, -time.Minute)
	if err != nil {
		t.Fatalf("CreateRenterToken: %v", err)
	}
	if _, err := db.ConsumeRenterToken(expired, TokenReset); !errors.Is(err, ErrNotFound) {
		t.Errorf("an expired token: want ErrNotFound, got %v", err)
	}
	if _, err := db.CreateRenterToken(alice.ID, TokenReset, time.Hour); err != nil {
		t.Fatalf("CreateRenterToken: %v", err)
	}
	if n, err := db.ExpireRenterTokens(); err != nil || n != 1 {
		t.Errorf("ExpireRenterTokens: want one dropped, got %d, %v", n, err)
	}
	if _, err := db.CreateRenterToken(999, TokenReset, time.Hour); err == nil {
		t.Error("CreateRenterToken for nobody: want an error")
	}
}

// TestDepositAddresses verifies that renters get consecutive derivation indexes,
// each address once, and that a failing derivation assigns nothing.
func TestDepositAddresses(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	alice := addRenter(t, db, "alice@example.com", "alice", "small")
	bob := addRenter(t, db, "bob@example.com", "bob", "small")

	derive := func(index uint64) (string, error) { return "addr:" + string(rune('a'+index)), nil }
	got, err := db.AssignDepositAddress(alice.ID, derive)
	if err != nil || got.DepositIndex != 0 || got.DepositAddress != "addr:a" {
		t.Fatalf("want index 0 for the first renter, got %+v, %v", got, err)
	}
	if _, err := db.AssignDepositAddress(bob.ID, func(uint64) (string, error) { return "", errors.New("no seed") }); err == nil || err.Error() != "no seed" {
		t.Errorf("a failing derivation: want its error, got %v", err)
	}
	if r, _ := db.Renter(bob.ID); r.DepositAddress != "" {
		t.Errorf("want nothing assigned after a failure, got %+v", r)
	}
	if got, err := db.AssignDepositAddress(bob.ID, derive); err != nil || got.DepositIndex != 1 || got.DepositAddress != "addr:b" {
		t.Errorf("want index 1 for the second renter, got %+v, %v", got, err)
	}
	if _, err := db.AssignDepositAddress(alice.ID, derive); !errors.Is(err, ErrDepositAssigned) {
		t.Errorf("a second address: want ErrDepositAssigned, got %v", err)
	}
	if _, err := db.AssignDepositAddress(999, derive); !errors.Is(err, ErrNotFound) {
		t.Errorf("an address for nobody: want ErrNotFound, got %v", err)
	}
	if addresses, err := db.DepositAddresses(); err != nil || len(addresses) != 2 || addresses["addr:a"] != alice.ID || addresses["addr:b"] != bob.ID {
		t.Errorf("want both addresses mapped to their renters, got %v, %v", addresses, err)
	}
}

// TestRenterCredit verifies that credit is added and taken, never below zero.
func TestRenterCredit(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	alice := addRenter(t, db, "alice@example.com", "alice", "small")

	if err := db.AddCredit(alice.ID, 500); err != nil {
		t.Fatalf("AddCredit: %v", err)
	}
	if err := db.AddCredit(alice.ID, -200); err != nil {
		t.Fatalf("AddCredit negative: %v", err)
	}
	if err := db.AddCredit(alice.ID, -301); !errors.Is(err, ErrInsufficientCredit) {
		t.Errorf("taking too much: want ErrInsufficientCredit, got %v", err)
	}
	if r, err := db.Renter(alice.ID); err != nil || r.Credit != 300 {
		t.Errorf("want 300 of credit, got %+v, %v", r, err)
	}
	if err := db.AddCredit(999, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("credit for nobody: want ErrNotFound, got %v", err)
	}
}
