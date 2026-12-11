package stores

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"go.sia.tech/core/types"
)

// draftInvoice stores a draft for the renter's month at the net amount with 19% tax.
func draftInvoice(t *testing.T, db *Database, renter int, net, credit int64) Invoice {
	t.Helper()
	start := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	inv, err := db.CreateInvoice(Invoice{
		Renter: renter, PeriodStart: start, PeriodEnd: start.AddDate(0, 1, -1), Plan: "small", PlanName: "Small", Currency: "eur",
		Net: net, TaxRate: 1900, Tax: net * 19 / 100, CreditApplied: credit, TaxNote: "Tax note",
	})
	if err != nil {
		t.Fatalf("CreateInvoice: %v", err)
	}
	return inv
}

// TestInvoices verifies the life of an invoice: an unnumbered draft, issued with the next
// number of its year and a stored document, overdue, paid, refunded or void, listed per renter.
func TestInvoices(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	alice := addRenter(t, db, "alice@example.com", "alice", "small")
	bob := addRenter(t, db, "bob@example.com", "bob", "small")

	inv := draftInvoice(t, db, alice.ID, 900, 0)
	if inv.ID == 0 || inv.Number != "" || inv.Status != InvoiceDraft || inv.Total != 1071 || inv.Currency != "EUR" || inv.TaxNote != "Tax note" || !inv.IssuedAt.IsZero() {
		t.Errorf("want a draft totalling 1071 in EUR with no number, got %+v", inv)
	}
	if _, err := db.CreateInvoice(Invoice{Renter: alice.ID, PeriodStart: inv.PeriodStart, PeriodEnd: inv.PeriodEnd, Currency: "euro"}); err == nil {
		t.Error("an invoice in no ISO currency: want an error")
	}
	if inv.PeriodStart.Format(time.DateOnly) != "2027-03-01" || inv.PeriodEnd.Format(time.DateOnly) != "2027-03-31" {
		t.Errorf("want the period kept, got %v to %v", inv.PeriodStart, inv.PeriodEnd)
	}
	if _, err := db.InvoicePDF(inv.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a draft's document: want ErrNotFound, got %v", err)
	}

	now := time.Date(2027, 2, 22, 10, 0, 0, 0, time.UTC)
	due := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	var rendered Invoice
	render := func(inv Invoice) ([]byte, error) {
		rendered = inv
		return []byte("PDF " + inv.Number), nil
	}
	issued, err := db.IssueInvoice(inv.ID, now, due, render)
	if err != nil {
		t.Fatalf("IssueInvoice: %v", err)
	}
	if issued.Number != "2027-00001" || issued.Status != InvoiceOpen || !issued.IssuedAt.Equal(now) || !issued.DueAt.Equal(due) {
		t.Errorf("want the first number of 2027, open, issued now and due in March, got %+v", issued)
	}
	if rendered.Number != issued.Number || rendered.Status != InvoiceOpen {
		t.Errorf("want the document rendered from the issued invoice, got %+v", rendered)
	}
	if pdf, err := db.InvoicePDF(inv.ID); err != nil || !bytes.Equal(pdf, []byte("PDF 2027-00001")) {
		t.Errorf("want the stored document, got %q, %v", pdf, err)
	}
	if _, err := db.IssueInvoice(inv.ID, now, due, render); !errors.Is(err, ErrInvoiceState) {
		t.Errorf("issuing twice: want ErrInvoiceState, got %v", err)
	}
	if got, err := db.InvoiceByNumber("2027-00001"); err != nil || got.ID != inv.ID {
		t.Errorf("InvoiceByNumber: want the invoice, got %+v, %v", got, err)
	}

	// A failing render leaves the draft unnumbered, and the number is not used up.
	second := draftInvoice(t, db, bob.ID, 900, 0)
	if _, err := db.IssueInvoice(second.ID, now, due, func(Invoice) ([]byte, error) { return nil, errors.New("no printer") }); err == nil {
		t.Fatal("IssueInvoice with a failing render: want an error")
	}
	if got, _ := db.Invoice(second.ID); got.Status != InvoiceDraft || got.Number != "" {
		t.Errorf("want the draft untouched after a failed render, got %+v", got)
	}
	if got, err := db.IssueInvoice(second.ID, now, due, render); err != nil || got.Number != "2027-00002" {
		t.Errorf("want the second number of 2027, got %+v, %v", got, err)
	}
	next := time.Date(2028, 1, 5, 0, 0, 0, 0, time.UTC)
	if got, err := db.IssueInvoice(draftInvoice(t, db, alice.ID, 900, 0).ID, next, next, render); err != nil || got.Number != "2028-00001" {
		t.Errorf("want the numbers to restart with the year, got %+v, %v", got, err)
	}

	// Overdue, then paid.
	if late, err := db.MarkInvoicesOverdue(due.Add(-time.Hour)); err != nil || len(late) != 0 {
		t.Errorf("before the due date: want nothing overdue, got %+v, %v", late, err)
	}
	late, err := db.MarkInvoicesOverdue(due.Add(time.Hour))
	if err != nil || len(late) != 2 || late[0].Status != InvoiceOverdue {
		t.Errorf("after the due date: want both March invoices overdue, got %+v, %v", late, err)
	}
	paidAt := due.Add(2 * time.Hour)
	if err := db.MarkInvoicePaid(inv.ID, PaidStripe, "pi_123", paidAt); err != nil {
		t.Fatalf("MarkInvoicePaid: %v", err)
	}
	paid, _ := db.Invoice(inv.ID)
	if paid.Status != InvoicePaid || paid.PaidVia != PaidStripe || paid.PaidReference != "pi_123" || !paid.PaidAt.Equal(paidAt) {
		t.Errorf("want the invoice paid by Stripe, got %+v", paid)
	}
	if err := db.MarkInvoicePaid(inv.ID, PaidManual, "", paidAt); !errors.Is(err, ErrInvoiceState) {
		t.Errorf("paying twice: want ErrInvoiceState, got %v", err)
	}
	if err := db.ReopenInvoice(inv.ID); err != nil {
		t.Fatalf("ReopenInvoice: %v", err)
	}
	if reopened, _ := db.Invoice(inv.ID); reopened.Status != InvoiceOpen || reopened.PaidVia != "" || reopened.PaidReference != "" || !reopened.PaidAt.IsZero() {
		t.Errorf("want the invoice open again without a payment, got %+v", reopened)
	}
	if err := db.ReopenInvoice(inv.ID); !errors.Is(err, ErrInvoiceState) {
		t.Errorf("reopening an open invoice: want ErrInvoiceState, got %v", err)
	}
	if err := db.MarkInvoicePaid(inv.ID, PaidStripe, "pi_123", paidAt); err != nil {
		t.Fatalf("MarkInvoicePaid again: %v", err)
	}
	if found, err := db.InvoiceByReference("pi_123"); err != nil || found.ID != inv.ID {
		t.Errorf("InvoiceByReference: want the invoice, got %+v, %v", found, err)
	}
	if _, err := db.InvoiceByReference(""); !errors.Is(err, ErrNotFound) {
		t.Errorf("InvoiceByReference of nothing: want ErrNotFound, got %v", err)
	}
	if err := db.MarkChargeTried(inv.ID, paidAt); err != nil {
		t.Fatalf("MarkChargeTried: %v", err)
	}
	if tried, _ := db.Invoice(inv.ID); !tried.ChargeTriedAt.Equal(paidAt) {
		t.Errorf("want the charge noted, got %+v", tried)
	}
	if err := db.MarkInvoicePending(second.ID, "pi_sepa"); err != nil {
		t.Fatalf("MarkInvoicePending: %v", err)
	}
	if pending, _ := db.Invoice(second.ID); pending.Pending != "pi_sepa" {
		t.Errorf("want the payment under way noted, got %+v", pending)
	}
	if err := db.MarkInvoicePaid(second.ID, PaidStripe, "pi_sepa", paidAt); err != nil {
		t.Fatalf("MarkInvoicePaid of the pending invoice: %v", err)
	}
	if settled, _ := db.Invoice(second.ID); settled.Pending != "" {
		t.Errorf("want the payment under way cleared by the payment, got %+v", settled)
	}
	if err := db.ReopenInvoice(second.ID); err != nil {
		t.Fatalf("ReopenInvoice: %v", err)
	}
	if err := db.MarkInvoicePaid(999, PaidManual, "", paidAt); !errors.Is(err, ErrNotFound) {
		t.Errorf("paying nothing: want ErrNotFound, got %v", err)
	}
	if open, err := db.OpenInvoices(); err != nil || len(open) != 2 || open[0].Renter != alice.ID || open[1].ID != second.ID {
		t.Errorf("want the 2028 invoice and bob's open, newest first, got %+v, %v", open, err)
	}

	// Refund and void.
	if err := db.RefundInvoice(inv.ID); err != nil {
		t.Fatalf("RefundInvoice: %v", err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != InvoiceRefunded {
		t.Errorf("want the invoice refunded, got %+v", got)
	}
	if err := db.RefundInvoice(second.ID); !errors.Is(err, ErrInvoiceState) {
		t.Errorf("refunding an unpaid invoice: want ErrInvoiceState, got %v", err)
	}
	if err := db.VoidInvoice(second.ID); err != nil {
		t.Fatalf("VoidInvoice: %v", err)
	}
	if got, _ := db.Invoice(second.ID); got.Status != InvoiceVoid {
		t.Errorf("want the invoice void, got %+v", got)
	}
	if err := db.VoidInvoice(inv.ID); !errors.Is(err, ErrInvoiceState) {
		t.Errorf("voiding a refunded invoice: want ErrInvoiceState, got %v", err)
	}

	invoices, err := db.Invoices(alice.ID)
	if err != nil || len(invoices) != 2 || invoices[0].Number != "2028-00001" || invoices[1].ID != inv.ID {
		t.Errorf("want alice's invoices newest first, got %+v, %v", invoices, err)
	}
	if invoices, err := db.Invoices(999); err != nil || len(invoices) != 0 {
		t.Errorf("want nothing for nobody, got %+v, %v", invoices, err)
	}
}

// TestInvoiceCredit verifies that an invoice takes the credit it applies from the renter, never
// more than they hold, gives it back when voided, and is paid at once when credit covers it.
func TestInvoiceCredit(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	alice := addRenter(t, db, "alice@example.com", "alice", "small")
	if err := db.AddCredit(alice.ID, 1500); err != nil {
		t.Fatalf("AddCredit: %v", err)
	}

	inv := draftInvoice(t, db, alice.ID, 900, 500)
	if inv.CreditApplied != 500 || inv.Total != 571 {
		t.Errorf("want 500 applied and 571 due, got %+v", inv)
	}
	if r, _ := db.Renter(alice.ID); r.Credit != 1000 {
		t.Errorf("want 1000 of credit left, got %d", r.Credit)
	}
	if _, err := db.CreateInvoice(Invoice{Renter: alice.ID, PeriodStart: inv.PeriodStart, PeriodEnd: inv.PeriodEnd, Currency: "EUR", Net: 900, Tax: 171, CreditApplied: 1001}); !errors.Is(err, ErrInsufficientCredit) {
		t.Errorf("applying more than held: want ErrInsufficientCredit, got %v", err)
	}
	if _, err := db.CreateInvoice(Invoice{Renter: alice.ID, PeriodStart: inv.PeriodStart, PeriodEnd: inv.PeriodEnd, Currency: "EUR", Net: 100, CreditApplied: 200}); err == nil {
		t.Error("applying more than the amount: want an error")
	}
	if err := db.VoidInvoice(inv.ID); err != nil {
		t.Fatalf("VoidInvoice: %v", err)
	}
	if r, _ := db.Renter(alice.ID); r.Credit != 1500 {
		t.Errorf("want the credit back after voiding, got %d", r.Credit)
	}

	covered := draftInvoice(t, db, alice.ID, 900, 1071)
	now := time.Date(2027, 2, 22, 0, 0, 0, 0, time.UTC)
	issued, err := db.IssueInvoice(covered.ID, now, now, func(inv Invoice) ([]byte, error) { return []byte("x"), nil })
	if err != nil {
		t.Fatalf("IssueInvoice: %v", err)
	}
	if issued.Status != InvoicePaid || issued.PaidVia != PaidCredit || !issued.PaidAt.Equal(now) || issued.Total != 0 {
		t.Errorf("want the covered invoice paid by credit at issue, got %+v", issued)
	}
	if r, _ := db.Renter(alice.ID); r.Credit != 429 {
		t.Errorf("want 429 of credit left, got %d", r.Credit)
	}
}

// TestQuotes verifies that a quote keeps its amount and rate exactly, that the
// live quote is the newest unexpired one, and that quotes go with their invoice.
func TestQuotes(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	alice := addRenter(t, db, "alice@example.com", "alice", "small")
	inv := draftInvoice(t, db, alice.ID, 900, 0)

	now := time.Now().Truncate(time.Second)
	amount := types.Siacoins(1234).Add(types.NewCurrency64(5))
	q, err := db.AddQuote(inv.ID, amount, 0.0031415926, now.Add(30*time.Minute))
	if err != nil {
		t.Fatalf("AddQuote: %v", err)
	}
	if q.ID == 0 || q.Invoice != inv.ID || !q.Hastings.Equals(amount) || q.Rate != 0.0031415926 || !q.ValidUntil.Equal(now.Add(30*time.Minute)) || q.QuotedAt.IsZero() {
		t.Errorf("want the quote stored exactly, got %+v", q)
	}
	if got, err := db.Quote(q.ID); err != nil || got != q {
		t.Errorf("Quote: want %+v, got %+v, %v", q, got, err)
	}
	if live, err := db.LiveQuote(inv.ID, now); err != nil || live.ID != q.ID {
		t.Errorf("want the quote live now, got %+v, %v", live, err)
	}
	if _, err := db.LiveQuote(inv.ID, now.Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Errorf("after the window: want ErrNotFound, got %v", err)
	}
	newer, err := db.AddQuote(inv.ID, types.Siacoins(1300), 0.003, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("AddQuote again: %v", err)
	}
	if live, err := db.LiveQuote(inv.ID, now); err != nil || live.ID != newer.ID {
		t.Errorf("want the newest quote, got %+v, %v", live, err)
	}
	if _, err := db.AddQuote(999, amount, 0.003, now); err == nil {
		t.Error("a quote for no invoice: want an error")
	}
	if _, err := db.Quote(999); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown quote: want ErrNotFound, got %v", err)
	}
}

// TestLedger verifies that an output is recorded once with its first valuation,
// moved on through its states, matched, listed per renter and deleted.
func TestLedger(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()
	addPlan(t, db, "small", 900)
	alice := addRenter(t, db, "alice@example.com", "alice", "small")
	bob := addRenter(t, db, "bob@example.com", "bob", "small")
	inv := draftInvoice(t, db, alice.ID, 900, 0)
	q, err := db.AddQuote(inv.ID, types.Siacoins(1000), 0.003, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("AddQuote: %v", err)
	}

	e := LedgerEntry{OutputID: types.Hash256{1}, TxnID: types.Hash256{2}, Renter: alice.ID, Value: types.Siacoins(1000), Currency: "eur", Rate: 0.003, FiatValue: 300}
	if err := db.SaveOutput(e); err != nil {
		t.Fatalf("SaveOutput: %v", err)
	}
	if pending, err := db.PendingOutputs(); err != nil || len(pending) != 1 || pending[0].OutputID != e.OutputID {
		t.Errorf("want the output listed as pending, got %+v, %v", pending, err)
	}
	if attached, err := db.InvoiceOutputs(inv.ID); err != nil || len(attached) != 0 {
		t.Errorf("want nothing matched to the invoice yet, got %+v, %v", attached, err)
	}
	got, err := db.Output(e.OutputID)
	if err != nil || got.State != LedgerPending || got.Height != 0 || got.BlockID != (types.BlockID{}) || !got.Value.Equals(e.Value) || got.Currency != "EUR" || got.Rate != 0.003 || got.FiatValue != 300 || got.SeenAt.IsZero() || got.Invoice != 0 {
		t.Errorf("want a pending output valued at 300 EUR cents, got %+v", got)
	}

	// Seen in a block and matched: the progress changes, the valuation does not.
	e.State, e.Height, e.BlockID, e.Invoice, e.Quote, e.Currency, e.Rate, e.FiatValue = LedgerSeen, 500000, types.BlockID{3}, inv.ID, q.ID, "USD", 0.009, 900
	if err := db.SaveOutput(e); err != nil {
		t.Fatalf("SaveOutput again: %v", err)
	}
	seen, _ := db.Output(e.OutputID)
	if seen.State != LedgerSeen || seen.Height != 500000 || seen.BlockID != e.BlockID || seen.Invoice != inv.ID || seen.Quote != q.ID {
		t.Errorf("want the output seen and matched, got %+v", seen)
	}
	if seen.Currency != "EUR" || seen.Rate != 0.003 || seen.FiatValue != 300 || !seen.SeenAt.Equal(got.SeenAt) {
		t.Errorf("want the first valuation kept, got %+v", seen)
	}

	// Final, with a surplus as credit; a reorganised output goes back to pending.
	e.State, e.FinalAt, e.Credit = LedgerFinal, time.Now().Truncate(time.Second), 50
	if err := db.SaveOutput(e); err != nil {
		t.Fatalf("SaveOutput final: %v", err)
	}
	if final, _ := db.Output(e.OutputID); final.State != LedgerFinal || !final.FinalAt.Equal(e.FinalAt) || final.Credit != 50 {
		t.Errorf("want the output final with 50 of credit, got %+v", final)
	}
	e.State, e.Height, e.BlockID, e.FinalAt = LedgerPending, 0, types.BlockID{}, time.Time{}
	if err := db.SaveOutput(e); err != nil {
		t.Fatalf("SaveOutput reorganised: %v", err)
	}
	if back, _ := db.Output(e.OutputID); back.State != LedgerPending || back.Height != 0 || back.BlockID != (types.BlockID{}) || !back.FinalAt.IsZero() {
		t.Errorf("want the output pending again, got %+v", back)
	}

	other := LedgerEntry{OutputID: types.Hash256{9}, TxnID: types.Hash256{8}, Renter: bob.ID, Value: types.Siacoins(1), Currency: "EUR", Rate: 0.003, FiatValue: 0}
	if err := db.SaveOutput(other); err != nil {
		t.Fatalf("SaveOutput for bob: %v", err)
	}
	if entries, err := db.Ledger(alice.ID); err != nil || len(entries) != 1 || entries[0].OutputID != e.OutputID {
		t.Errorf("want alice's one output, got %+v, %v", entries, err)
	}
	if err := db.SaveOutput(LedgerEntry{OutputID: types.Hash256{7}, TxnID: types.Hash256{7}, Renter: 999, Currency: "EUR"}); err == nil {
		t.Error("an output for nobody: want an error")
	}
	if err := db.SaveOutput(LedgerEntry{OutputID: types.Hash256{7}, TxnID: types.Hash256{7}, Renter: bob.ID}); err == nil {
		t.Error("an output in no currency: want an error")
	}

	if err := db.DeleteOutput(e.OutputID); err != nil {
		t.Fatalf("DeleteOutput: %v", err)
	}
	if _, err := db.Output(e.OutputID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a deleted output: want ErrNotFound, got %v", err)
	}
	if err := db.DeleteOutput(e.OutputID); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting again: want ErrNotFound, got %v", err)
	}
	if entries, err := db.Ledger(bob.ID); err != nil || len(entries) != 1 {
		t.Errorf("want bob's output kept, got %+v, %v", entries, err)
	}
}
