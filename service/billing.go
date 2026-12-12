package service

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/mike76-dev/sombrero/stores"
)

// billingInterval is how often the invoices are issued and the statuses moved.
const billingInterval = time.Hour

// ErrRenterClosed is returned when a closed renter is to be invoiced.
var ErrRenterClosed = errors.New("the renter is closed")

// Run issues the invoices that are due and moves the renters along the dunning
// ladder, now and every interval, until the context ends.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(billingInterval)
	defer ticker.Stop()
	for {
		if err := s.Bill(ctx, time.Now()); err != nil {
			log.Printf("Billing: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Bill marks the invoices past their due date overdue, moves every renter along the
// ladder and issues the invoices whose lead time has come; it reports the first failure.
func (s *Service) Bill(ctx context.Context, now time.Time) error {
	if _, err := s.store.MarkInvoicesOverdue(now); err != nil {
		return err
	}
	renters, err := s.store.Renters()
	if err != nil {
		return err
	}
	var first error
	for _, r := range renters {
		if err := s.billRenter(ctx, r, now); err != nil {
			log.Printf("Billing: renter %s: %v", r.Handle, err)
			if first == nil {
				first = fmt.Errorf("renter %s: %w", r.Handle, err)
			}
		}
	}
	return first
}

// billRenter is Bill for one renter; for a closed one it is the deletion of the
// connect key the indexer refused at the closing, until the indexer takes it.
func (s *Service) billRenter(ctx context.Context, r stores.Renter, now time.Time) error {
	if r.Status == stores.RenterClosed {
		if r.ConnectKey == "" {
			return nil
		}
		if err := s.deleteConnectKey(ctx, r); err != nil && !errors.Is(err, ErrKeyInUse) {
			return err
		}
		return nil
	}
	invoices, err := s.store.Invoices(r.ID)
	if err != nil {
		return err
	}
	r, err = s.reconcile(ctx, r, invoices, now)
	if err != nil {
		return err
	}
	if r.NextPlan != "" {
		if r, err = s.movePlan(ctx, r, invoices, now); err != nil {
			return err
		}
	}
	if r.Status == stores.RenterAwaitingPayment && !anyInvoice(invoices) {
		// The first invoice the verification failed to issue is issued here instead.
		inv, err := s.issueInvoice(ctx, r, nextPeriodStart(invoices, now), now)
		if err != nil {
			return err
		}
		if err := s.sendInvoice(ctx, r, inv); err != nil {
			log.Printf("Billing: failed to mail the invoice %s to %s: %v", inv.Number, r.Handle, err)
		}
		return nil
	}
	if r.Status != stores.RenterActive && r.Status != stores.RenterPastDue {
		return nil
	}
	// The stored method is tried for what is open, once a day while the grace runs.
	for _, inv := range invoices {
		if inv.Status == stores.InvoiceOpen || inv.Status == stores.InvoiceOverdue {
			if err := s.chargeMethod(ctx, r, inv, now); err != nil {
				log.Printf("Billing: %v", err)
			}
		}
	}
	start := nextPeriodStart(invoices, now)
	if now.Before(start.Add(-s.cfg.Billing.LeadTime.Or(stores.DefaultLeadTime))) {
		return nil
	}
	inv, err := s.issueInvoice(ctx, r, start, now)
	if err != nil {
		return err
	}
	if err := s.sendInvoice(ctx, r, inv); err != nil {
		log.Printf("Billing: failed to mail the invoice %s to %s: %v", inv.Number, r.Handle, err)
	}
	if err := s.chargeMethod(ctx, r, inv, now); err != nil {
		log.Printf("Billing: %v", err)
	}
	return nil
}

// movePlan carries out the renter's pending move down once the period invoiced
// at the lower plan has begun. A move the renter has outgrown by the operator's
// hand is dropped, with the invoice standing as issued.
func (s *Service) movePlan(ctx context.Context, r stores.Renter, invoices []stores.Invoice, now time.Time) (stores.Renter, error) {
	start, issued := planStart(invoices, r.NextPlan, r.Plan)
	if !issued || now.Before(start) {
		return r, nil
	}
	moved, err := s.ChangePlan(ctx, r, r.NextPlan)
	if errors.Is(err, ErrPlanTooSmall) {
		log.Printf("Billing: renter %s no longer fits the plan %s and stays on %s", r.Handle, r.NextPlan, r.Plan)
		r.NextPlan = ""
		return r, s.store.UpdateRenter(r)
	} else if err != nil {
		return r, err
	}
	log.Printf("Billing: renter %s moved to the plan %s", r.Handle, r.Plan)
	return moved, nil
}

// anyInvoice reports whether an invoice stands that is not void.
func anyInvoice(invoices []stores.Invoice) bool {
	for _, inv := range invoices {
		if inv.Status != stores.InvoiceVoid {
			return true
		}
	}
	return false
}

// planStart is the first day invoiced at the plan after the days invoiced at the
// current one, where such an invoice stands; an earlier stay on the plan does not count.
func planStart(invoices []stores.Invoice, plan, current string) (time.Time, bool) {
	var covered, start time.Time
	for _, inv := range invoices {
		if inv.Plan == current && inv.Status != stores.InvoiceVoid && inv.PeriodEnd.After(covered) {
			covered = inv.PeriodEnd
		}
	}
	for _, inv := range invoices {
		if inv.Plan == plan && inv.Status != stores.InvoiceVoid && !inv.PeriodStart.Before(covered) && (start.IsZero() || inv.PeriodStart.Before(start)) {
			start = inv.PeriodStart
		}
	}
	return start, !start.IsZero()
}

// reconcile moves the renter to the status their overdue invoices call for and returns
// them as they stand; one who has not paid for anything yet, or is closed, stays put.
func (s *Service) reconcile(ctx context.Context, r stores.Renter, invoices []stores.Invoice, now time.Time) (stores.Renter, error) {
	switch r.Status {
	case stores.RenterAwaitingPayment:
		return s.activate(ctx, r, invoices)
	case stores.RenterActive, stores.RenterPastDue, stores.RenterRestricted, stores.RenterSuspended:
	default:
		return r, nil
	}
	if r.Held {
		return r, nil
	}
	var oldest time.Time
	for _, inv := range invoices {
		if inv.Status == stores.InvoiceOverdue && (oldest.IsZero() || inv.DueAt.Before(oldest)) {
			oldest = inv.DueAt
		}
	}
	grace := s.cfg.Billing.Grace.Or(stores.DefaultGrace)
	restriction := s.cfg.Billing.Restriction.Or(stores.DefaultRestriction)
	var want stores.RenterStatus
	switch {
	case oldest.IsZero():
		want = stores.RenterActive
	case now.After(oldest.Add(grace + restriction)):
		want = stores.RenterSuspended
	case now.After(oldest.Add(grace)):
		want = stores.RenterRestricted
	default:
		want = stores.RenterPastDue
	}
	if want == stores.RenterSuspended && now.After(r.StatusSince.Add(s.cfg.Billing.Retention.Or(stores.DefaultRetention))) {
		log.Printf("Billing: renter %s has been suspended past the retention period and awaits closing", r.Handle)
	}
	if want == r.Status {
		return r, nil
	}
	return s.setStatus(ctx, r, want)
}

// activate provisions a renter whose first invoice is paid and makes them active.
// A provisioning that fails leaves them awaiting payment, with the payment kept,
// and is tried again on the next run.
func (s *Service) activate(ctx context.Context, r stores.Renter, invoices []stores.Invoice) (stores.Renter, error) {
	paid := false
	for _, inv := range invoices {
		switch inv.Status {
		case stores.InvoicePaid:
			paid = true
		case stores.InvoiceOpen, stores.InvoiceOverdue:
			return r, nil
		}
	}
	if !paid {
		return r, nil
	}
	if err := s.Provision(ctx, r); err != nil {
		return r, err
	}
	return s.setStatus(ctx, r, stores.RenterActive)
}

// SetRenterStatus moves the renter by the operator's hand, recorded like a move of
// the ladder's; one activated before their first payment is provisioned on the way.
func (s *Service) SetRenterStatus(ctx context.Context, r stores.Renter, status stores.RenterStatus) error {
	if status == stores.RenterActive && (r.Status == stores.RenterPending || r.Status == stores.RenterAwaitingPayment) {
		if err := s.Provision(ctx, r); err != nil {
			return err
		}
	}
	if _, err := s.setStatus(ctx, r, status); err != nil {
		return err
	}
	// A restriction or suspension by hand holds until the operator lifts it; the ladder stays off.
	return s.store.HoldRenter(r.ID, status == stores.RenterRestricted || status == stores.RenterSuspended)
}

func (s *Service) setStatus(ctx context.Context, r stores.Renter, status stores.RenterStatus) (stores.Renter, error) {
	if err := s.store.SetRenterStatus(r.ID, status); err != nil {
		return r, err
	}
	log.Printf("Billing: renter %s is now %s", r.Handle, status)
	wgs, err := s.store.RenterWorkgroups(r.ID)
	if err != nil {
		return r, err
	}
	for _, wg := range wgs {
		a := stores.Activity{Share: s.cfg.Share, Workgroup: wg.UUID.String(), Action: stores.ActivityRenter, Path: string(status)}
		if err := s.store.RecordActivity(a); err != nil {
			log.Printf("Billing: failed to record the status of %s: %v", wg.Name, err)
		}
	}
	return s.store.Renter(r.ID)
}

// nextPeriodStart is where the renter's next invoice period begins: at the end
// of the last one invoiced, or today for a renter without one.
func nextPeriodStart(invoices []stores.Invoice, now time.Time) time.Time {
	var last time.Time
	for _, inv := range invoices {
		if inv.Status != stores.InvoiceVoid && inv.PeriodEnd.After(last) {
			last = inv.PeriodEnd
		}
	}
	if last.IsZero() {
		y, m, d := now.UTC().Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	return last
}

// IssueNextInvoice issues the renter's invoice for the period after the last one
// invoiced, whatever the lead time says: the operator's call.
func (s *Service) IssueNextInvoice(ctx context.Context, r stores.Renter, now time.Time) (stores.Invoice, error) {
	if r.Status == stores.RenterClosed {
		return stores.Invoice{}, ErrRenterClosed
	}
	invoices, err := s.store.Invoices(r.ID)
	if err != nil {
		return stores.Invoice{}, err
	}
	return s.issueInvoice(ctx, r, nextPeriodStart(invoices, now), now)
}

// issueInvoice makes the renter's invoice for the month from start at the plan's
// price, or the price of the plan they move down to when the month begins.
func (s *Service) issueInvoice(ctx context.Context, r stores.Renter, start, now time.Time) (stores.Invoice, error) {
	key := r.Plan
	if r.NextPlan != "" {
		key = r.NextPlan
	}
	plan, err := s.store.Plan(key)
	if err != nil {
		return stores.Invoice{}, fmt.Errorf("the plan %q is gone: %w", key, err)
	}
	inv := stores.Invoice{PeriodStart: start, PeriodEnd: start.AddDate(0, 1, 0), Plan: plan.Key, PlanName: plan.Name, Net: plan.Price}
	return s.issue(ctx, r, plan, inv, now)
}

// issue completes the invoice, given its period, plan and net amount, with the
// tax rule and the credit the renter holds; numbered, rendered and stored.
func (s *Service) issue(ctx context.Context, r stores.Renter, plan stores.Plan, inv stores.Invoice, now time.Time) (stores.Invoice, error) {
	r, err := s.store.Renter(r.ID)
	if err != nil {
		return stores.Invoice{}, err
	}
	rate, note := TaxRule(s.cfg.Billing.Tax).Apply(r.Country, r.TaxID)
	inv.Renter, inv.Currency = r.ID, s.cfg.Billing.Currency
	inv.TaxRate, inv.Tax, inv.TaxNote = rate, taxOn(inv.Net, rate), note
	inv.CreditApplied = min(r.Credit, inv.Net+inv.Tax)
	inv, err = s.store.CreateInvoice(inv)
	if err != nil {
		return stores.Invoice{}, err
	}
	// The renter has at least the lead time to pay, however late the invoice comes.
	due := inv.PeriodStart
	if soonest := now.Add(s.cfg.Billing.LeadTime.Or(stores.DefaultLeadTime)); due.Before(soonest) {
		due = soonest
	}
	issued, err := s.store.IssueInvoice(inv.ID, now, due, func(inv stores.Invoice) ([]byte, error) {
		return renderInvoice(invoiceDocument{invoice: inv, renter: r, plan: plan, cfg: s.cfg})
	})
	if err != nil {
		// The draft would otherwise hold the credit it took.
		if voidErr := s.store.VoidInvoice(inv.ID); voidErr != nil {
			log.Printf("Billing: failed to void the draft %d: %v", inv.ID, voidErr)
		}
		return stores.Invoice{}, err
	}
	log.Printf("Billing: issued invoice %s to renter %s", issued.Number, r.Handle)
	return issued, nil
}

// PayInvoice settles the invoice by the method with the reference, and brings
// the renter back to active where nothing else is overdue.
func (s *Service) PayInvoice(ctx context.Context, id int, via stores.PaymentMethod, reference string, now time.Time) (stores.Invoice, error) {
	if via == stores.PaidManual {
		if err := s.notPending(id); err != nil {
			return stores.Invoice{}, err
		}
	}
	if err := s.store.MarkInvoicePaid(id, via, reference, now); err != nil {
		return stores.Invoice{}, err
	}
	inv, err := s.store.Invoice(id)
	if err != nil {
		return stores.Invoice{}, err
	}
	return inv, s.reconcileRenter(ctx, inv.Renter, now)
}

// VoidInvoice cancels the invoice, which gives the renter back the credit it
// took and what was paid towards it in Siacoin, and moves the renter as the
// rest of their invoices call for.
func (s *Service) VoidInvoice(ctx context.Context, id int, now time.Time) error {
	if err := s.notPending(id); err != nil {
		return err
	}
	inv, err := s.store.Invoice(id)
	if err != nil {
		return err
	}
	if err := s.store.VoidInvoice(id); err != nil {
		return err
	}
	outputs, err := s.store.InvoiceOutputs(id)
	if err != nil {
		return err
	}
	for _, e := range outputs {
		if e.State == stores.LedgerPending || e.Credit != 0 {
			continue
		}
		e.Invoice, e.Credit = 0, e.FiatValue
		if err := s.store.SaveOutput(e); err != nil {
			return err
		}
		if err := s.store.AddCredit(e.Renter, e.FiatValue); err != nil {
			return err
		}
		log.Printf("Billing: the output %s paid towards the voided invoice %s is credit now", e.OutputID, inv.Number)
	}
	return s.reconcileRenter(ctx, inv.Renter, now)
}

// notPending refuses to settle or cancel an invoice by hand while an online
// payment for it awaits the bank's answer.
func (s *Service) notPending(id int) error {
	inv, err := s.store.Invoice(id)
	if err != nil {
		return err
	}
	if inv.Pending != "" {
		return ValidationError("a payment for the invoice is being processed")
	}
	return nil
}

// reconcileRenter is reconcile for the renter with the ID, read afresh.
func (s *Service) reconcileRenter(ctx context.Context, renter int, now time.Time) error {
	r, err := s.store.Renter(renter)
	if err != nil {
		return err
	}
	invoices, err := s.store.Invoices(r.ID)
	if err != nil {
		return err
	}
	_, err = s.reconcile(ctx, r, invoices, now)
	return err
}

// cell keeps a value that a spreadsheet would take for a formula from being run as one.
func cell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// ExportInvoices writes the invoices issued from one time up to another as CSV,
// one row per invoice, for the books.
func (s *Service) ExportInvoices(w io.Writer, from, to time.Time) error {
	invoices, err := s.store.InvoicesBetween(from, to)
	if err != nil {
		return err
	}
	renters, err := s.rentersByID()
	if err != nil {
		return err
	}
	cw := csv.NewWriter(w)
	cw.Write([]string{"number", "issued", "due", "renter", "email", "country", "tax_id", "period_start", "period_end", "plan",
		"currency", "net", "tax_rate_percent", "tax", "credit_applied", "total", "status", "paid_at", "paid_via", "paid_reference"})
	for _, inv := range invoices {
		r := renters[inv.Renter]
		cw.Write([]string{inv.Number, day(inv.IssuedAt), day(inv.DueAt), cell(r.Handle), cell(r.Email), r.Country, cell(r.TaxID),
			day(inv.PeriodStart), day(inv.PeriodEnd), cell(inv.PlanName), inv.Currency,
			decimal(inv.Net, inv.Currency), strconv.FormatFloat(float64(inv.TaxRate)/100, 'f', -1, 64), decimal(inv.Tax, inv.Currency),
			decimal(inv.CreditApplied, inv.Currency), decimal(inv.Total, inv.Currency), string(inv.Status),
			day(inv.PaidAt), string(inv.PaidVia), inv.PaidReference})
	}
	cw.Flush()
	return cw.Error()
}

// ExportLedger writes the outputs first seen from one time up to another as
// CSV, one row per output, with their valuation.
func (s *Service) ExportLedger(w io.Writer, from, to time.Time) error {
	entries, err := s.store.LedgerBetween(from, to)
	if err != nil {
		return err
	}
	renters, err := s.rentersByID()
	if err != nil {
		return err
	}
	invoices := map[int]string{}
	cw := csv.NewWriter(w)
	cw.Write([]string{"output_id", "txn_id", "renter", "seen_at", "final_at", "state", "siacoin", "currency", "rate", "fiat_value", "invoice", "credit"})
	for _, e := range entries {
		number := ""
		if e.Invoice != 0 {
			if number = invoices[e.Invoice]; number == "" {
				if inv, err := s.store.Invoice(e.Invoice); err == nil {
					number, invoices[e.Invoice] = inv.Number, inv.Number
				}
			}
		}
		cw.Write([]string{e.OutputID.String(), e.TxnID.String(), cell(renters[e.Renter].Handle), stamp(e.SeenAt), stamp(e.FinalAt), string(e.State),
			e.Value.String(), e.Currency, strconv.FormatFloat(e.Rate, 'f', -1, 64), decimal(e.FiatValue, e.Currency), number, decimal(e.Credit, e.Currency)})
	}
	cw.Flush()
	return cw.Error()
}

// rentersByID is every renter, keyed by ID.
func (s *Service) rentersByID() (map[int]stores.Renter, error) {
	renters, err := s.store.Renters()
	if err != nil {
		return nil, err
	}
	byID := make(map[int]stores.Renter, len(renters))
	for _, r := range renters {
		byID[r.ID] = r
	}
	return byID, nil
}

// day and stamp format a time for the books, empty for a zero one.
func day(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02")
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
