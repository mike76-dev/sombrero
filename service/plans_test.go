package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/stores"
)

// activeRenter makes the renter active with the month from the day paid.
func activeRenter(t *testing.T, s *Service, db *stores.Database, r stores.Renter, now time.Time) stores.Renter {
	t.Helper()
	ctx := context.Background()
	if err := db.SetRenterStatus(r.ID, stores.RenterActive); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	r, _ = db.Renter(r.ID)
	inv, err := s.IssueNextInvoice(ctx, r, now)
	if err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	if _, err := s.PayInvoice(ctx, inv.ID, stores.PaidManual, "wire", now); err != nil {
		t.Fatalf("PayInvoice: %v", err)
	}
	r, _ = db.Renter(r.ID)
	return r
}

// TestUpgrade verifies that a dearer plan is the renter's at once, with an
// invoice for the difference over the days left of the month paid.
func TestUpgrade(t *testing.T) {
	s, db, admin, _, r := newService(t)
	s.SetMailer(&recordingMailer{})
	ctx := context.Background()
	r = activeRenter(t, s, db, r, at("2026-03-10T15:00:00Z"))
	if _, err := s.CreateWorkgroup(ctx, r, "", "alice", "pw123456"); err != nil {
		t.Fatalf("CreateWorkgroup: %v", err)
	}
	r, _ = db.Renter(r.ID)

	// Ten of the 31 days are used up; the difference is 2000 over the 21 left.
	r, inv, err := s.RequestPlanChange(ctx, r, "team", at("2026-03-20T09:00:00Z"))
	if err != nil || r.Plan != "team" || r.NextPlan != "" {
		t.Fatalf("RequestPlanChange: want the team plan at once, got %+v, %v", r, err)
	}
	if ck := admin.connectKeys[r.ConnectKey]; ck.Quota != "team" {
		t.Errorf("want the connect key under the team quota, got %+v", ck)
	}
	if inv.Net != 2000*21/31 || inv.Status != stores.InvoiceOpen || !inv.PeriodStart.Equal(at("2026-03-20T00:00:00Z")) || !inv.PeriodEnd.Equal(at("2026-04-10T00:00:00Z")) || inv.PlanName != "Team, upgrade from Small" {
		t.Errorf("want the pro-rated invoice for the rest of the month, got %+v", inv)
	}
	if invoices, _ := db.Invoices(r.ID); len(invoices) != 2 {
		t.Errorf("want the month's invoice and the upgrade's, got %d", len(invoices))
	}

	// The same plan again is nothing; a plan not offered is refused.
	if _, inv, err := s.RequestPlanChange(ctx, r, "team", at("2026-03-21T09:00:00Z")); err != nil || inv.ID != 0 {
		t.Errorf("the plan held: want nothing to happen, got %+v, %v", inv, err)
	}
	var ve ValidationError
	if _, _, err := s.RequestPlanChange(ctx, r, "gold", at("2026-03-21T09:00:00Z")); !errors.As(err, &ve) {
		t.Errorf("an unknown plan: want a validation error, got %v", err)
	}
}

// TestDowngrade verifies that a cheaper plan waits for the period's end, holds
// the renter to its limits meanwhile, and is invoiced and carried out on time.
func TestDowngrade(t *testing.T) {
	s, db, admin, _, r := newService(t)
	s.SetMailer(&recordingMailer{})
	ctx := context.Background()
	r, err := s.ChangePlan(ctx, r, "team")
	if err != nil {
		t.Fatalf("ChangePlan: %v", err)
	}
	r = activeRenter(t, s, db, r, at("2026-03-10T15:00:00Z"))
	for _, suffix := range []string{"", "two"} {
		if _, err := s.CreateWorkgroup(ctx, r, suffix, "alice", "pw123456"); err != nil {
			t.Fatalf("CreateWorkgroup(%q): %v", suffix, err)
		}
	}
	r, _ = db.Renter(r.ID)

	r, inv, err := s.RequestPlanChange(ctx, r, "small", at("2026-03-20T09:00:00Z"))
	if err != nil || r.Plan != "team" || r.NextPlan != "small" || inv.ID != 0 {
		t.Fatalf("RequestPlanChange: want the move pending without an invoice, got %+v, %+v, %v", r, inv, err)
	}
	if _, err := s.CreateWorkgroup(ctx, r, "three", "alice", "pw123456"); !errors.Is(err, ErrWorkgroupLimit) {
		t.Errorf("a third workgroup with the small plan pending: want ErrWorkgroupLimit, got %v", err)
	}

	// The invoice for the next month comes a lead time early, at the small plan's price.
	if err := s.Bill(ctx, at("2026-04-04T09:00:00Z")); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	invoices, _ := db.Invoices(r.ID)
	if len(invoices) != 2 || invoices[0].Plan != "small" || invoices[0].Net != 900 {
		t.Fatalf("want the next month invoiced at the small plan, got %+v", invoices)
	}
	if r, _ = db.Renter(r.ID); r.Plan != "team" {
		t.Errorf("want the team plan until the month ends, got %+v", r)
	}
	if _, _, err := s.RequestPlanChange(ctx, r, "team", at("2026-04-05T09:00:00Z")); !errors.Is(err, ErrPlanChangeFixed) {
		t.Errorf("cancelling after the invoice: want ErrPlanChangeFixed, got %v", err)
	}

	if err := s.Bill(ctx, at("2026-04-10T01:00:00Z")); err != nil {
		t.Fatalf("Bill at the month's end: %v", err)
	}
	r, _ = db.Renter(r.ID)
	if r.Plan != "small" || r.NextPlan != "" {
		t.Errorf("want the renter on the small plan, got %+v", r)
	}
	if ck := admin.connectKeys[r.ConnectKey]; ck.Quota != "small" {
		t.Errorf("want the connect key under the small quota, got %+v", ck)
	}
}

// TestCancelDowngrade verifies that asking for the plan held cancels a pending move.
func TestCancelDowngrade(t *testing.T) {
	s, db, _, _, r := newService(t)
	ctx := context.Background()
	r, _ = s.ChangePlan(ctx, r, "team")
	r = activeRenter(t, s, db, r, at("2026-03-10T15:00:00Z"))
	if r, _, _ = s.RequestPlanChange(ctx, r, "small", at("2026-03-20T09:00:00Z")); r.NextPlan != "small" {
		t.Fatalf("want the move pending, got %+v", r)
	}
	if r, _, err := s.RequestPlanChange(ctx, r, "team", at("2026-03-21T09:00:00Z")); err != nil || r.NextPlan != "" {
		t.Errorf("want the move cancelled, got %+v, %v", r, err)
	}
	if _, _, err := s.RequestPlanChange(ctx, r, "none", at("2026-03-21T09:00:00Z")); err == nil {
		t.Error("an unknown plan: want an error")
	}
}

// TestUsage verifies the usage against the quota, with and without a connect key.
func TestUsage(t *testing.T) {
	s, db, admin, _, r := newService(t)
	ctx := context.Background()
	if u, err := s.Usage(ctx, r); err != nil || u.Used != 0 || u.Quota != 50e9 {
		t.Errorf("without a connect key: want nothing used of the quota, got %+v, %v", u, err)
	}
	r, err := s.EnsureConnectKey(ctx, r)
	if err != nil {
		t.Fatalf("EnsureConnectKey: %v", err)
	}
	ck := admin.connectKeys[r.ConnectKey]
	ck.PinnedData = 5e9
	admin.connectKeys[r.ConnectKey] = ck
	r, _ = db.Renter(r.ID)
	if u, err := s.Usage(ctx, r); err != nil || u.Used != 5e9 || u.Quota != 50e9 {
		t.Errorf("want the pinned data against the quota, got %+v, %v", u, err)
	}
}

// TestUpgradeProRata verifies that the difference is spread over the days of
// the period itself, which a period starting late in a month does not have 30 of.
func TestUpgradeProRata(t *testing.T) {
	s, db, _, _, r := newService(t)
	s.SetMailer(&recordingMailer{})
	ctx := context.Background()
	r = activeRenter(t, s, db, r, at("2026-01-31T10:00:00Z"))

	// The period runs from January 31 to March 3: 31 days, 30 of them left on February 1.
	_, inv, err := s.RequestPlanChange(ctx, r, "team", at("2026-02-01T09:00:00Z"))
	if err != nil || inv.Net != 2000*30/31 || !inv.PeriodEnd.Equal(at("2026-03-03T00:00:00Z")) {
		t.Errorf("want the difference over 30 of 31 days, got %+v, %v", inv, err)
	}
}

// TestDowngradeAfterUpgrade verifies that a move back to a plan held earlier in
// the period waits for the period's end like any other, and can be cancelled.
func TestDowngradeAfterUpgrade(t *testing.T) {
	s, db, _, _, r := newService(t)
	s.SetMailer(&recordingMailer{})
	ctx := context.Background()
	r = activeRenter(t, s, db, r, at("2026-03-01T10:00:00Z"))
	if r, _, _ = s.RequestPlanChange(ctx, r, "team", at("2026-03-10T09:00:00Z")); r.Plan != "team" {
		t.Fatalf("want the team plan at once, got %+v", r)
	}
	if r, _, _ = s.RequestPlanChange(ctx, r, "small", at("2026-03-12T09:00:00Z")); r.NextPlan != "small" {
		t.Fatalf("want the move back pending, got %+v", r)
	}
	if err := s.Bill(ctx, at("2026-03-13T09:00:00Z")); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if r, _ = db.Renter(r.ID); r.Plan != "team" || r.NextPlan != "small" {
		t.Errorf("want the renter still on the team plan until the period ends, got %+v", r)
	}
	if r, _, err := s.RequestPlanChange(ctx, r, "team", at("2026-03-14T09:00:00Z")); err != nil || r.NextPlan != "" {
		t.Errorf("want the move cancelled, got %+v, %v", r, err)
	}
}
