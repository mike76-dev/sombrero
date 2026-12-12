package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/mike76-dev/sombrero/stores"
)

// ErrPlanChangeFixed is returned when the next period is invoiced already at the
// plan the renter moves to, so that the move can no longer be changed.
var ErrPlanChangeFixed = errors.New("the next period is invoiced at the plan chosen; the plan can be changed again once it begins")

// Usage is what the renter's workgroups hold at the indexer against the plan's quota.
type Usage struct {
	Used  uint64 `json:"used"`
	Quota uint64 `json:"quota"`
}

// RequestPlanChange moves the renter to the plan as they ask. A dearer plan is
// theirs at once, with an invoice for the difference over the rest of the period
// paid; a cheaper one when that period ends, invoiced at its price. Asking for the
// plan they are on cancels a pending move. The invoice, where one is issued, is returned.
func (s *Service) RequestPlanChange(ctx context.Context, r stores.Renter, plan string, now time.Time) (stores.Renter, stores.Invoice, error) {
	p, err := s.store.Plan(plan)
	if errors.Is(err, stores.ErrNotFound) || (err == nil && !p.Active && plan != r.Plan) {
		return r, stores.Invoice{}, ValidationError("the plan is not offered")
	} else if err != nil {
		return r, stores.Invoice{}, err
	}
	current, err := s.store.Plan(r.Plan)
	if err != nil {
		return r, stores.Invoice{}, err
	}
	invoices, err := s.store.Invoices(r.ID)
	if err != nil {
		return r, stores.Invoice{}, err
	}
	if r.NextPlan != "" {
		if _, issued := planStart(invoices, r.NextPlan, r.Plan); issued {
			return r, stores.Invoice{}, ErrPlanChangeFixed
		}
	}
	if plan == r.Plan {
		r.NextPlan = ""
		return r, stores.Invoice{}, s.store.UpdateRenter(r)
	}
	if err := s.fits(r, p); err != nil {
		return r, stores.Invoice{}, err
	}
	if p.Price < current.Price {
		r.NextPlan = p.Key
		log.Printf("Service: renter %s moves to the plan %s when the period ends", r.Handle, p.Key)
		return r, stores.Invoice{}, s.store.UpdateRenter(r)
	}
	if r, err = s.ChangePlan(ctx, r, p.Key); err != nil {
		return r, stores.Invoice{}, err
	}
	log.Printf("Service: renter %s moved to the plan %s", r.Handle, p.Key)
	inv, err := s.upgradeInvoice(ctx, r, current, p, invoices, now)
	if err != nil {
		return r, stores.Invoice{}, err
	}
	if inv.ID != 0 {
		if err := s.sendInvoice(ctx, r, inv); err != nil {
			log.Printf("Service: failed to mail the invoice %s to %s: %v", inv.Number, r.Handle, err)
		}
	}
	return r, inv, nil
}

// upgradeInvoice issues the invoice for the difference between the plans over
// the days left of the period paid, by the days of its month; none where no
// period covers today or nothing is owed.
func (s *Service) upgradeInvoice(ctx context.Context, r stores.Renter, from, to stores.Plan, invoices []stores.Invoice, now time.Time) (stores.Invoice, error) {
	y, m, d := now.UTC().Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	var start, end time.Time
	for _, inv := range invoices {
		// The monthly invoice is the one starting first; an earlier upgrade's starts later in the period.
		if inv.Status != stores.InvoiceVoid && !today.Before(inv.PeriodStart) && today.Before(inv.PeriodEnd) && (start.IsZero() || inv.PeriodStart.Before(start)) {
			start, end = inv.PeriodStart, inv.PeriodEnd
		}
	}
	if end.IsZero() {
		return stores.Invoice{}, nil
	}
	days := func(from, to time.Time) int64 { return int64(to.Sub(from).Hours() / 24) }
	total, left := days(start, end), days(today, end)
	net := (to.Price - from.Price) * left / total
	if net <= 0 {
		return stores.Invoice{}, nil
	}
	inv := stores.Invoice{PeriodStart: today, PeriodEnd: end, Plan: to.Key, PlanName: fmt.Sprintf("%s, upgrade from %s", to.Name, from.Name), Net: net}
	return s.issue(ctx, r, to, inv, now)
}

// Usage is what the renter holds at the indexer under their connect key, against the plan's quota.
func (s *Service) Usage(ctx context.Context, r stores.Renter) (Usage, error) {
	plan, err := s.store.Plan(r.Plan)
	if err != nil {
		return Usage{}, err
	}
	u := Usage{Quota: uint64(plan.QuotaBytes)}
	if r.ConnectKey == "" {
		return u, nil
	}
	key, err := s.indexd.ConnectKey(ctx, r.ConnectKey)
	if err != nil {
		return u, err
	}
	u.Used = key.PinnedData
	return u, nil
}
