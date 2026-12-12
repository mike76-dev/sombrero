package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/stores"
)

// TestTaxRule verifies the three outcomes of the rule: the home rate or a country's
// own for consumers, the zero rate with its note for a business in the area, exemption.
func TestTaxRule(t *testing.T) {
	rule := TaxRule(testConfig("shared").Billing.Tax)
	for _, c := range []struct {
		country, taxID string
		rate           int
		note           string
	}{
		{"DE", "", 1900, ""},
		{"DE", "DE123456789", 1900, ""},
		{"AT", "", 2000, ""},
		{"AT", "ATU12345678", 0, rule.BusinessNote},
		{"FR", "", 1900, ""},
		{"FR", "FR12345678901", 0, rule.BusinessNote},
		{"US", "12-3456789", 1900, ""},
		{"", "", 1900, ""},
	} {
		if rate, note := rule.Apply(c.country, c.taxID); rate != c.rate || note != c.note {
			t.Errorf("Apply(%q, %q): want %d %q, got %d %q", c.country, c.taxID, c.rate, c.note, rate, note)
		}
	}
	// With a rate for other countries, a country without a rate of its own takes it, whoever the customer is.
	zero := 0.0
	other := rule
	other.OtherRate, other.OtherNote = &zero, "Not subject to tax here."
	for _, c := range []struct {
		country, taxID string
		rate           int
		note           string
	}{{"US", "", 0, "Not subject to tax here."}, {"US", "12-3456789", 0, "Not subject to tax here."}, {"AT", "", 2000, ""}, {"DE", "", 1900, ""}} {
		if rate, note := other.Apply(c.country, c.taxID); rate != c.rate || note != c.note {
			t.Errorf("Apply(%q, %q) with a rate for other countries: want %d %q, got %d %q", c.country, c.taxID, c.rate, c.note, rate, note)
		}
	}
	exempt := TaxRule(stores.TaxConfig{Exempt: true, ExemptNote: "No tax is charged."})
	if rate, note := exempt.Apply("DE", ""); rate != 0 || note != "No tax is charged." {
		t.Errorf("an exempt rule: want 0 and the note, got %d %q", rate, note)
	}
	if got := taxOn(900, 1900); got != 171 {
		t.Errorf("taxOn(900, 19%%): want 171, got %d", got)
	}
	if got := taxOn(999, 1900); got != 190 {
		t.Errorf("taxOn(999, 19%%): want 190 rounded half up from 189.81, got %d", got)
	}
}

// at is a moment in the tests' calendar.
// TestBusinessTaxID verifies which tax IDs earn the zero rate of the business area.
func TestBusinessTaxID(t *testing.T) {
	for _, c := range []struct {
		country, id string
		want        bool
	}{
		{"AT", "ATU12345678", true}, {"AT", "at u123 456-78", true}, {"GR", "EL123456789", true},
		{"AT", "DE123456789", false}, {"AT", "x", false}, {"AT", "", false}, {"AT", "AT1", false},
	} {
		if got := businessTaxID(c.country, c.id); got != c.want {
			t.Errorf("businessTaxID(%q, %q): want %v, got %v", c.country, c.id, c.want, got)
		}
	}
}

// TestCell verifies that a value a spreadsheet would run as a formula is quoted.
func TestCell(t *testing.T) {
	for in, want := range map[string]string{"acme": "acme", "=1+1": "'=1+1", "+49": "'+49", "-x": "'-x", "@a": "'@a", "": ""} {
		if got := cell(in); got != want {
			t.Errorf("cell(%q): want %q, got %q", in, want, got)
		}
	}
}

func at(day string) time.Time {
	t, err := time.Parse(time.RFC3339, day)
	if err != nil {
		panic(err)
	}
	return t
}

// TestIssueInvoice verifies the first invoice of a renter: its period, amounts,
// due date and document, and that a second one follows on from it.
func TestIssueInvoice(t *testing.T) {
	s, db, _, _, r := newService(t)
	ctx := context.Background()
	r.BillingName, r.BillingAddress, r.Country = "Acme Ltd", "1 High Street\nLondon", "GB"
	if err := db.UpdateRenter(r); err != nil {
		t.Fatalf("UpdateRenter: %v", err)
	}
	if err := db.SetRenterStatus(r.ID, stores.RenterActive); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	r, _ = db.Renter(r.ID)

	now := at("2026-03-10T15:04:05Z")
	inv, err := s.IssueNextInvoice(ctx, r, now)
	if err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	if inv.Number != "2026-00001" || inv.Status != stores.InvoiceOpen || !inv.PeriodStart.Equal(at("2026-03-10T00:00:00Z")) || !inv.PeriodEnd.Equal(at("2026-04-10T00:00:00Z")) {
		t.Errorf("want the first invoice of the year for a month from today, got %+v", inv)
	}
	if inv.Net != 900 || inv.TaxRate != 1900 || inv.Tax != 171 || inv.Total != 1071 || inv.Currency != "EUR" || inv.PlanName != "Small" {
		t.Errorf("want 900 net plus 19%% tax at the home rate for a consumer abroad, got %+v", inv)
	}
	if !inv.DueAt.Equal(now.Add(7 * 24 * time.Hour)) {
		t.Errorf("want the invoice due a lead time after issue, got %v", inv.DueAt)
	}
	pdf, err := db.InvoicePDF(inv.ID)
	if err != nil || !bytes.HasPrefix(pdf, []byte("%PDF-")) || len(pdf) < 1000 {
		t.Errorf("want a stored PDF document, got %d bytes, %v", len(pdf), err)
	}

	second, err := s.IssueNextInvoice(ctx, r, now)
	if err != nil {
		t.Fatalf("IssueNextInvoice again: %v", err)
	}
	if second.Number != "2026-00002" || !second.PeriodStart.Equal(inv.PeriodEnd) || !second.DueAt.Equal(inv.PeriodEnd) {
		t.Errorf("want the next period following on, due on its first day, got %+v", second)
	}

	if err := db.SetRenterStatus(r.ID, stores.RenterClosed); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	r, _ = db.Renter(r.ID)
	if _, err := s.IssueNextInvoice(ctx, r, now); !errors.Is(err, ErrRenterClosed) {
		t.Errorf("a closed renter: want ErrRenterClosed, got %v", err)
	}
}

// TestIssueInvoiceCredit verifies that credit is taken, that an invoice it covers
// is paid at once, and that a business customer in the area pays no tax.
func TestIssueInvoiceCredit(t *testing.T) {
	s, db, _, _, r := newService(t)
	ctx := context.Background()
	r.Country, r.TaxID = "AT", "ATU12345678"
	if err := db.UpdateRenter(r); err != nil {
		t.Fatalf("UpdateRenter: %v", err)
	}
	if err := db.AddCredit(r.ID, 1000); err != nil {
		t.Fatalf("AddCredit: %v", err)
	}
	r, _ = db.Renter(r.ID)

	inv, err := s.IssueNextInvoice(ctx, r, at("2026-03-10T15:04:05Z"))
	if err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	if inv.Tax != 0 || inv.TaxNote == "" || inv.CreditApplied != 900 || inv.Total != 0 || inv.Status != stores.InvoicePaid || inv.PaidVia != stores.PaidCredit {
		t.Errorf("want no tax with the note, the credit applied and the invoice paid, got %+v", inv)
	}
	if r, _ = db.Renter(r.ID); r.Credit != 100 {
		t.Errorf("want 100 credit left, got %d", r.Credit)
	}
}

// TestBill verifies the cycle: the first invoice on activation, the next one a
// lead time before the period, and the ladder down from active and back up on payment.
func TestBill(t *testing.T) {
	s, db, _, _, r := newService(t)
	ctx := context.Background()
	if _, err := s.CreateWorkgroup(ctx, r, "", "alice", "pw123456"); err != nil {
		t.Fatalf("CreateWorkgroup: %v", err)
	}
	if err := db.SetRenterStatus(r.ID, stores.RenterActive); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	status := func() stores.RenterStatus {
		r, _ := db.Renter(r.ID)
		return r.Status
	}
	invoices := func() []stores.Invoice {
		invs, _ := db.Invoices(r.ID)
		return invs
	}

	day0 := at("2026-03-10T12:00:00Z")
	if err := s.Bill(ctx, day0); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if invs := invoices(); len(invs) != 1 || invs[0].Status != stores.InvoiceOpen {
		t.Fatalf("want the first invoice issued on the first run, got %+v", invs)
	}
	if err := s.Bill(ctx, day0.Add(time.Hour)); err != nil || len(invoices()) != 1 {
		t.Fatalf("want no second invoice an hour later, got %d, %v", len(invoices()), err)
	}

	// Due a week after issue; the day after, overdue and past due.
	if err := s.Bill(ctx, day0.Add(8*24*time.Hour)); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if invs := invoices(); invs[0].Status != stores.InvoiceOverdue || status() != stores.RenterPastDue {
		t.Errorf("want the invoice overdue and the renter past due, got %s, %s", invs[0].Status, status())
	}
	// A week of grace, then restricted; two more, then suspended.
	if err := s.Bill(ctx, day0.Add(15*24*time.Hour)); err != nil || status() != stores.RenterRestricted {
		t.Errorf("want the renter restricted after the grace period, got %s, %v", status(), err)
	}
	if err := s.Bill(ctx, day0.Add(30*24*time.Hour)); err != nil || status() != stores.RenterSuspended {
		t.Errorf("want the renter suspended after the restriction period, got %s, %v", status(), err)
	}
	if n := len(invoices()); n != 1 {
		t.Errorf("want no invoices issued to a restricted or suspended renter, got %d", n)
	}
	share, _ := db.GetShare("shared")
	wgs, _ := db.RenterWorkgroups(r.ID)
	acc, _ := db.FindAccount("alice", wgs[0].UUID.String())
	feed, err := db.Activity(share.Name, acc, 0, 10)
	if err != nil || len(feed) != 3 || feed[0].Action != stores.ActivityRenter || feed[0].Path != "/suspended" {
		t.Errorf("want the three transitions in the workgroup's feed, newest first, got %+v, %v", feed, err)
	}

	// Paid by hand: active again, and the next period is invoiced from the end of the first.
	paid, err := s.PayInvoice(ctx, invoices()[0].ID, stores.PaidManual, "bank transfer", day0.Add(31*24*time.Hour))
	if err != nil || paid.Status != stores.InvoicePaid || paid.PaidReference != "bank transfer" {
		t.Fatalf("PayInvoice: want it paid with the reference, got %+v, %v", paid, err)
	}
	if status() != stores.RenterActive {
		t.Errorf("want the renter active again, got %s", status())
	}
	if err := s.Bill(ctx, day0.Add(31*24*time.Hour)); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	invs := invoices()
	if len(invs) != 2 || !invs[0].PeriodStart.Equal(paid.PeriodEnd) || invs[0].Status != stores.InvoiceOpen {
		t.Fatalf("want the next period invoiced from the end of the paid one, got %+v", invs)
	}

	// Voided, the period is open again and is invoiced anew.
	if err := s.VoidInvoice(ctx, invs[0].ID, day0.Add(32*24*time.Hour)); err != nil {
		t.Fatalf("VoidInvoice: %v", err)
	}
	if err := s.Bill(ctx, day0.Add(32*24*time.Hour)); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if invs = invoices(); len(invs) != 3 || invs[0].Status != stores.InvoiceOpen || !invs[0].PeriodStart.Equal(paid.PeriodEnd) || invs[1].Status != stores.InvoiceVoid {
		t.Errorf("want a fresh invoice for the voided period, got %+v", invs)
	}
}

// TestExport verifies the CSV of the invoices of a month.
func TestExport(t *testing.T) {
	s, db, _, _, r := newService(t)
	ctx := context.Background()
	if err := db.SetRenterStatus(r.ID, stores.RenterActive); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	r, _ = db.Renter(r.ID)
	if _, err := s.IssueNextInvoice(ctx, r, at("2026-03-10T12:00:00Z")); err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	if _, err := s.IssueNextInvoice(ctx, r, at("2026-04-03T12:00:00Z")); err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}

	var buf bytes.Buffer
	if err := s.ExportInvoices(&buf, at("2026-03-01T00:00:00Z"), at("2026-04-01T00:00:00Z")); err != nil {
		t.Fatalf("ExportInvoices: %v", err)
	}
	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatalf("want a header and the one invoice of March, got %v, %v", rows, err)
	}
	if rows[1][0] != "2026-00001" || rows[1][3] != "acme" || rows[1][10] != "EUR" || rows[1][11] != "9.00" || rows[1][12] != "19" || rows[1][13] != "1.71" || rows[1][15] != "10.71" {
		t.Errorf("want the invoice's number, renter and amounts, got %v", rows[1])
	}
	buf.Reset()
	if err := s.ExportLedger(&buf, at("2026-03-01T00:00:00Z"), at("2026-04-01T00:00:00Z")); err != nil || !strings.HasPrefix(buf.String(), "output_id,") {
		t.Errorf("want the ledger header at least, got %q, %v", buf.String(), err)
	}
}

// TestMoney verifies the amount formatting the documents use.
func TestMoney(t *testing.T) {
	for _, c := range []struct {
		amount int64
		code   string
		want   string
	}{{1071, "EUR", "10.71 EUR"}, {5, "USD", "0.05 USD"}, {-250, "GBP", "-2.50 GBP"}, {1500, "JPY", "1500 JPY"}, {12345, "KWD", "12.345 KWD"}, {99, "XXX", "0.99 XXX"}} {
		if got := money(c.amount, c.code); got != c.want {
			t.Errorf("money(%d, %s): want %q, got %q", c.amount, c.code, c.want, got)
		}
	}
	for rate, want := range map[int]string{1900: "19", 2050: "20.5", 775: "7.75", 0: "0"} {
		if got := percent(rate); got != want {
			t.Errorf("percent(%d): want %q, got %q", rate, want, got)
		}
	}
}
