package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/stores"
)

// fakeStripe is a Stripe that remembers what was asked of it and answers as told.
type fakeStripe struct {
	customers int
	sessions  []CheckoutParams
	intents   []IntentParams
	detached  []string
	status    string // what a charge comes back as; succeeded by default
	fail      error
	noLabel   bool // the method lookup fails
}

func (f *fakeStripe) CreateCustomer(_ context.Context, email, name, handle string) (string, error) {
	if f.fail != nil {
		return "", f.fail
	}
	f.customers++
	return fmt.Sprintf("cus_%d", f.customers), nil
}

func (f *fakeStripe) CreateCheckoutSession(_ context.Context, p CheckoutParams) (string, error) {
	if f.fail != nil {
		return "", f.fail
	}
	f.sessions = append(f.sessions, p)
	return "https://checkout.example/" + p.Invoice, nil
}

func (f *fakeStripe) CreatePaymentIntent(_ context.Context, p IntentParams) (Intent, error) {
	if f.fail != nil {
		return Intent{}, f.fail
	}
	f.intents = append(f.intents, p)
	status := f.status
	if status == "" {
		status = "succeeded"
	}
	in := Intent{ID: fmt.Sprintf("pi_%d", len(f.intents)), Status: status, Amount: p.Amount, Currency: p.Currency, PaymentMethod: p.PaymentMethod, Customer: p.Customer}
	in.Metadata.Invoice = p.Invoice
	in.LastError.Message = "the card was declined"
	return in, nil
}

func (f *fakeStripe) PaymentIntent(_ context.Context, id string) (Intent, error) {
	in := Intent{ID: id, Status: "succeeded", PaymentMethod: "pm_" + id, Customer: "cus_1"}
	return in, nil
}

func (f *fakeStripe) PaymentMethod(_ context.Context, id string) (Method, error) {
	if f.noLabel {
		return Method{}, errors.New("no such method")
	}
	return Method{ID: id, Type: "card", Label: "Visa ending in 4242"}, nil
}

func (f *fakeStripe) DetachPaymentMethod(_ context.Context, id string) error {
	f.detached = append(f.detached, id)
	return nil
}

// event is a webhook event of the type carrying the object.
func event(kind string, object any) StripeEvent {
	raw, _ := json.Marshal(object)
	return StripeEvent{ID: "evt_" + kind, Type: kind, Object: raw}
}

// TestStripeCheckout verifies the session for an invoice, the customer made for
// it, and the card and payment the completed session brings.
func TestStripeCheckout(t *testing.T) {
	s, db, _, _, r, inv := siacoinService(t)
	mailer := &recordingMailer{}
	s.SetMailer(mailer)
	fs := &fakeStripe{}
	s.SetStripe(fs)
	ctx := context.Background()
	now := at("2026-03-10T12:30:00Z")

	link, err := s.StripeCheckout(ctx, r, inv)
	if err != nil || link != "https://checkout.example/"+inv.Number {
		t.Fatalf("StripeCheckout: want the link, got %q, %v", link, err)
	}
	if len(fs.sessions) != 1 || fs.sessions[0].Amount != 1071 || fs.sessions[0].Currency != "EUR" || fs.sessions[0].Customer != "cus_1" || !strings.HasSuffix(fs.sessions[0].SuccessURL, "/renter/invoices/"+inv.Number+"?paid=1") {
		t.Errorf("want a session for the whole invoice as the new customer, got %+v", fs.sessions)
	}
	if r, _ = db.Renter(r.ID); r.StripeCustomer != "cus_1" {
		t.Errorf("want the customer on the renter, got %+v", r)
	}
	if _, err := s.StripeCheckout(ctx, r, inv); err != nil || fs.customers != 1 {
		t.Errorf("a second session: want the customer kept, got %d, %v", fs.customers, err)
	}

	session := map[string]any{"customer": "cus_1", "payment_intent": "pi_checkout", "payment_status": "paid", "metadata": map[string]string{"invoice": inv.Number}}
	if err := s.HandleStripeEvent(ctx, event("checkout.session.completed", session), now); err != nil {
		t.Fatalf("HandleStripeEvent: %v", err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoicePaid || got.PaidVia != stores.PaidStripe || got.PaidReference != "pi_checkout" {
		t.Errorf("want the invoice paid by the session's payment, got %+v", got)
	}
	if r, _ = db.Renter(r.ID); r.StripeMethod != "pm_pi_checkout" || r.StripeLabel != "Visa ending in 4242" {
		t.Errorf("want the method stored with its label, got %+v", r)
	}
	// The intent's own event follows and changes nothing.
	intent := map[string]any{"id": "pi_checkout", "status": "succeeded", "amount": 1071, "currency": "eur", "metadata": map[string]string{"invoice": inv.Number}}
	if err := s.HandleStripeEvent(ctx, event("payment_intent.succeeded", intent), now); err != nil {
		t.Errorf("the succeeded event after the session: %v", err)
	}
	if r, _ = db.Renter(r.ID); r.Credit != 0 {
		t.Errorf("the session's own intent: want no credit, got %d", r.Credit)
	}
	// Another payment for the settled invoice is kept as credit, since Stripe took it.
	other := map[string]any{"id": "pi_other", "status": "succeeded", "amount": 1071, "currency": "eur", "metadata": map[string]string{"invoice": inv.Number}}
	if err := s.HandleStripeEvent(ctx, event("payment_intent.succeeded", other), now); err != nil {
		t.Errorf("a second payment: %v", err)
	}
	if r, _ = db.Renter(r.ID); r.Credit != 1071 {
		t.Errorf("a second payment: want it as credit, got %d", r.Credit)
	}
	paid, _ := db.Invoice(inv.ID)
	if _, err := s.StripeCheckout(ctx, r, paid); err == nil {
		t.Error("a session for a paid invoice: want an error")
	}

	// A refund takes the payment off the books.
	charge := map[string]any{"payment_intent": "pi_checkout", "refunded": true}
	if err := s.HandleStripeEvent(ctx, event("charge.refunded", charge), now); err != nil {
		t.Fatalf("the refund event: %v", err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoiceRefunded {
		t.Errorf("want the invoice refunded, got %s", got.Status)
	}
	// The period is owed again: a replacement is issued for it, which the credit of the second payment covers.
	invoices, _ := db.Invoices(r.ID)
	if len(invoices) != 2 || invoices[0].Status != stores.InvoicePaid || invoices[0].PaidVia != stores.PaidCredit || invoices[0].CreditApplied != 1071 || !invoices[0].PeriodStart.Equal(inv.PeriodStart) {
		t.Errorf("want a replacement for the refunded period paid from the credit, got %+v", invoices)
	}
	if err := s.HandleStripeEvent(ctx, event("charge.refunded", charge), now); err != nil {
		t.Errorf("the refund event again: %v", err)
	}
	if err := s.HandleStripeEvent(ctx, event("customer.updated", map[string]any{}), now); err != nil {
		t.Errorf("an event of no interest: %v", err)
	}

	if err := s.RemoveMethod(ctx, r); err != nil || len(fs.detached) != 1 || fs.detached[0] != "pm_pi_checkout" {
		t.Errorf("RemoveMethod: want the method detached, got %v, %v", fs.detached, err)
	}
	if r, _ = db.Renter(r.ID); r.StripeMethod != "" || r.StripeLabel != "" {
		t.Errorf("want the method off the renter, got %+v", r)
	}
}

// TestStripeProcessing verifies a payment the bank confirms later: the invoice stays open with
// the payment under way, nothing is charged meanwhile, and the intent's event settles or clears it.
func TestStripeProcessing(t *testing.T) {
	s, db, _, _, r, inv := siacoinService(t)
	mailer := &recordingMailer{}
	s.SetMailer(mailer)
	fs := &fakeStripe{noLabel: true}
	s.SetStripe(fs)
	ctx := context.Background()
	now := at("2026-03-10T12:30:00Z")

	session := map[string]any{"customer": "cus_1", "payment_intent": "pi_debit", "payment_status": "unpaid", "metadata": map[string]string{"invoice": inv.Number}}
	if err := s.HandleStripeEvent(ctx, event("checkout.session.completed", session), now); err != nil {
		t.Fatalf("HandleStripeEvent: %v", err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoiceOpen || got.Pending != "pi_debit" {
		t.Errorf("want the invoice open with the payment under way, got %+v", got)
	}
	if r, _ = db.Renter(r.ID); r.StripeMethod != "pm_pi_debit" || r.StripeLabel != "" {
		t.Errorf("want the method stored without a label, got %+v", r)
	}
	var ve ValidationError
	if err := s.VoidInvoice(ctx, inv.ID, now); !errors.As(err, &ve) {
		t.Errorf("voiding while the payment is under way: want a validation error, got %v", err)
	}
	if _, err := s.PayInvoice(ctx, inv.ID, stores.PaidManual, "wire", now); !errors.As(err, &ve) {
		t.Errorf("a manual payment while the payment is under way: want a validation error, got %v", err)
	}
	if err := s.Bill(ctx, now.Add(time.Hour)); err != nil || len(fs.intents) != 0 {
		t.Errorf("want no charge while the payment is under way, got %d charges, %v", len(fs.intents), err)
	}
	intent := map[string]any{"id": "pi_debit", "status": "succeeded", "metadata": map[string]string{"invoice": inv.Number}}
	if err := s.HandleStripeEvent(ctx, event("payment_intent.succeeded", intent), now.Add(48*time.Hour)); err != nil {
		t.Fatalf("the succeeded event: %v", err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoicePaid || got.Pending != "" {
		t.Errorf("want the invoice paid with nothing under way, got %+v", got)
	}

	// A stored method charged off-session can be processing as well; a failure then clears it.
	fs.status = "processing"
	if err := s.Bill(ctx, at("2026-04-04T09:00:00Z")); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	invoices, _ := db.Invoices(r.ID)
	if len(invoices) != 2 || invoices[0].Status != stores.InvoiceOpen || invoices[0].Pending != "pi_1" || len(mailer.sent) != 1 {
		t.Fatalf("want the new invoice open with the charge under way and only its own mail, got %+v, %d mails", invoices, len(mailer.sent))
	}
	failed := map[string]any{"id": "pi_1", "status": "requires_payment_method", "payment_method": "pm_pi_debit", "metadata": map[string]string{"invoice": invoices[0].Number}}
	if err := s.HandleStripeEvent(ctx, event("payment_intent.payment_failed", failed), at("2026-04-06T09:00:00Z")); err != nil {
		t.Fatalf("the failed event: %v", err)
	}
	if got, _ := db.Invoice(invoices[0].ID); got.Pending != "" {
		t.Errorf("want the failed payment cleared, got %+v", got)
	}
	if len(mailer.sent) != 2 || !strings.Contains(mailer.sent[1].Body, "The stored payment method could not be charged") {
		t.Errorf("want the renter told without a label, got %+v", mailer.sent)
	}
}

// TestMethodLabel verifies how the methods read to the renter.
func TestMethodLabel(t *testing.T) {
	for _, c := range []struct{ kind, brand, last4, bank, want string }{
		{"card", "visa", "4242", "", "Visa ending in 4242"},
		{"card", "", "", "", "Card"},
		{"sepa_debit", "", "3000", "", "SEPA direct debit ending in 3000"},
		{"us_bank_account", "", "6789", "STRIPE TEST BANK", "Bank account at STRIPE TEST BANK ending in 6789"},
		{"klarna", "", "", "", "Klarna"},
		{"", "", "", "", "Payment method"},
	} {
		if got := methodLabel(c.kind, c.brand, c.last4, c.bank); got != c.want {
			t.Errorf("methodLabel(%q, %q, %q, %q): want %q, got %q", c.kind, c.brand, c.last4, c.bank, c.want, got)
		}
	}
}

// TestStripeCharge verifies that a stored method pays an invoice on issue, that a declined
// charge is mailed and tried again a day later, and that a failed intent's event is mailed too.
func TestStripeCharge(t *testing.T) {
	s, db, _, _, r := newService(t)
	mailer := &recordingMailer{}
	s.SetMailer(mailer)
	fs := &fakeStripe{}
	s.SetStripe(fs)
	ctx := context.Background()
	if err := db.SetRenterStripe(r.ID, "cus_1", "pm_1", ""); err != nil {
		t.Fatalf("SetRenterStripe: %v", err)
	}
	r, _ = db.Renter(r.ID)
	r = activeRenter(t, s, db, r, at("2026-03-10T12:00:00Z"))

	// The next month's invoice is charged at once.
	if err := s.Bill(ctx, at("2026-04-04T09:00:00Z")); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	invoices, _ := db.Invoices(r.ID)
	if len(invoices) != 2 || invoices[0].Status != stores.InvoicePaid || invoices[0].PaidVia != stores.PaidStripe || invoices[0].PaidReference != "pi_1" {
		t.Fatalf("want the new invoice paid by the stored card, got %+v", invoices)
	}
	if len(fs.intents) != 1 || fs.intents[0].Amount != 1071 || fs.intents[0].PaymentMethod != "pm_1" || fs.intents[0].Invoice != invoices[0].Number {
		t.Errorf("want one charge for the invoice, got %+v", fs.intents)
	}

	// A declined card: the renter is told, and the charge waits a day.
	fs.status = "requires_payment_method"
	if err := s.Bill(ctx, at("2026-05-04T09:00:00Z")); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	invoices, _ = db.Invoices(r.ID)
	if len(invoices) != 3 || invoices[0].Status != stores.InvoiceOpen || invoices[0].ChargeTriedAt.IsZero() {
		t.Fatalf("want the third invoice open with the charge tried, got %+v", invoices)
	}
	if len(mailer.sent) == 0 || !strings.Contains(mailer.sent[len(mailer.sent)-1].Body, "could not be charged") {
		t.Errorf("want the renter told of the failed charge, got %+v", mailer.sent)
	}
	tries := len(fs.intents)
	if err := s.Bill(ctx, at("2026-05-04T15:00:00Z")); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if len(fs.intents) != tries {
		t.Errorf("want no second try within a day, got %d charges", len(fs.intents))
	}
	fs.status = ""
	if err := s.Bill(ctx, at("2026-05-05T10:00:00Z")); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if len(fs.intents) != tries+1 {
		t.Errorf("want the charge tried again a day later, got %d charges", len(fs.intents))
	}
	if got, _ := db.Invoice(invoices[0].ID); got.Status != stores.InvoicePaid {
		t.Errorf("want the third invoice paid on the second try, got %s", got.Status)
	}

	// A failed intent's event mails the renter the link.
	mails := len(mailer.sent)
	fourth, _ := s.IssueNextInvoice(ctx, r, at("2026-05-05T10:00:00Z"))
	intent := map[string]any{"id": "pi_x", "status": "requires_payment_method", "payment_method": "pm_1", "metadata": map[string]string{"invoice": fourth.Number}, "last_payment_error": map[string]string{"message": "insufficient funds"}}
	if err := s.HandleStripeEvent(ctx, event("payment_intent.payment_failed", map[string]any{"id": "pi_page", "status": "requires_payment_method", "payment_method": "pm_new", "metadata": map[string]string{"invoice": fourth.Number}}), at("2026-05-05T11:00:00Z")); err != nil || len(mailer.sent) != mails {
		t.Errorf("a decline on the payment page: want no mail, got %d mails, %v", len(mailer.sent)-mails, err)
	}
	if err := s.HandleStripeEvent(ctx, event("payment_intent.payment_failed", intent), at("2026-05-05T11:00:00Z")); err != nil {
		t.Fatalf("the failed event: %v", err)
	}
	if len(mailer.sent) != mails+1 || !strings.Contains(mailer.sent[mails].Body, "/renter/invoices/"+fourth.Number) {
		t.Errorf("want a mail with the invoice link, got %+v", mailer.sent[mails:])
	}
	if err := s.HandleStripeEvent(ctx, event("payment_intent.succeeded", map[string]any{"id": "pi_y", "metadata": map[string]string{"invoice": "2099-00001"}}), at("2026-05-05T11:00:00Z")); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("a payment for an unknown invoice: want ErrNotFound, got %v", err)
	}
}

// TestStripeSignature verifies the check of the webhook signature.
func TestStripeSignature(t *testing.T) {
	payload := []byte(`{"id":"evt_1"}`)
	now := time.Now()
	good := StripeSignatureHeader("whsec_1", payload, now)
	if err := VerifyStripeSignature(good, payload, "whsec_1", now); err != nil {
		t.Errorf("a good signature: %v", err)
	}
	for name, c := range map[string]struct {
		header  string
		payload []byte
		at      time.Time
	}{
		"another secret":  {StripeSignatureHeader("whsec_2", payload, now), payload, now},
		"another payload": {good, []byte(`{"id":"evt_2"}`), now},
		"too old":         {good, payload, now.Add(10 * time.Minute)},
		"garbage":         {"t=abc,v1=def", payload, now},
		"empty":           {"", payload, now},
	} {
		if err := VerifyStripeSignature(c.header, c.payload, "whsec_1", c.at); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: want ErrBadSignature, got %v", name, err)
		}
	}
	var ev StripeEvent
	if err := json.Unmarshal([]byte(`{"id":"evt_1","type":"charge.refunded","data":{"object":{"refunded":true}}}`), &ev); err != nil || ev.Type != "charge.refunded" || string(ev.Object) != `{"refunded":true}` {
		t.Errorf("want the event's type and object, got %+v, %v", ev, err)
	}
}
