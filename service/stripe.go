package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mike76-dev/sombrero/stores"
)

var (
	// ErrOnlineOff is returned when no Stripe account is configured to take online payments.
	ErrOnlineOff = errors.New("online payments are not offered")
	// ErrStripe is in every error of a request Stripe did not answer well.
	ErrStripe = errors.New("Stripe API")
	// ErrBadSignature is returned for a webhook event not signed with the secret, or too old.
	ErrBadSignature = errors.New("the event is not signed by Stripe")
)

// Stripe is what the service asks of Stripe; StripeAPI is the real one. Stripe
// sees the invoice number and the amount, and nothing else about the renter.
type Stripe interface {
	CreateCustomer(ctx context.Context, email, name, handle string) (string, error)
	CreateCheckoutSession(ctx context.Context, p CheckoutParams) (string, error)
	CreatePaymentIntent(ctx context.Context, p IntentParams) (Intent, error)
	PaymentIntent(ctx context.Context, id string) (Intent, error)
	PaymentMethod(ctx context.Context, id string) (Method, error)
	DetachPaymentMethod(ctx context.Context, id string) error
}

// Method is a payment method as the renter knows it: its type at Stripe, and
// a label such as "Visa ending in 4242".
type Method struct {
	ID    string
	Type  string
	Label string
}

// CheckoutParams is a Checkout session for an invoice: the renter pays the
// amount once and the payment method is kept for the invoices to come.
type CheckoutParams struct {
	Customer   string
	Currency   string
	Amount     int64
	Invoice    string
	SuccessURL string
	CancelURL  string
}

// IntentParams is an off-session charge of the stored method for an invoice;
// the key keeps a retried request from charging twice.
type IntentParams struct {
	Customer       string
	PaymentMethod  string
	Currency       string
	Amount         int64
	Invoice        string
	IdempotencyKey string
}

// Intent is a PaymentIntent as far as the service reads it. Status is Stripe's word for
// where it stands: succeeded pays, processing awaits the bank's confirmation.
type Intent struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	PaymentMethod string `json:"payment_method"`
	Customer      string `json:"customer"`
	Metadata      struct {
		Invoice string `json:"invoice"`
	} `json:"metadata"`
	LastError struct {
		Message string `json:"message"`
	} `json:"last_payment_error"`
}

// StripeAPI is a client of Stripe's API with the restricted key.
type StripeAPI struct {
	key  string
	http *http.Client
}

// NewStripeAPI returns a client with the key.
func NewStripeAPI(key string) *StripeAPI {
	return &StripeAPI{key: key, http: &http.Client{Timeout: 30 * time.Second}}
}

const stripeAddress = "https://api.stripe.com/v1"

// CreateCustomer makes the customer the renter's payments are made as.
func (s *StripeAPI) CreateCustomer(ctx context.Context, email, name, handle string) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	form := url.Values{"email": {email}, "name": {name}, "description": {handle}}
	err := s.call(ctx, http.MethodPost, "/customers", form, "", &out)
	return out.ID, err
}

// CreateCheckoutSession opens a session for the invoice and returns where the renter pays.
func (s *StripeAPI) CreateCheckoutSession(ctx context.Context, p CheckoutParams) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	form := url.Values{}
	form.Set("mode", "payment")
	form.Set("customer", p.Customer)
	form.Set("client_reference_id", p.Invoice)
	form.Set("success_url", p.SuccessURL)
	form.Set("cancel_url", p.CancelURL)
	form.Set("line_items[0][quantity]", "1")
	form.Set("line_items[0][price_data][currency]", strings.ToLower(p.Currency))
	form.Set("line_items[0][price_data][unit_amount]", strconv.FormatInt(p.Amount, 10))
	form.Set("line_items[0][price_data][product_data][name]", "Invoice "+p.Invoice)
	form.Set("payment_intent_data[setup_future_usage]", "off_session")
	form.Set("payment_intent_data[metadata][invoice]", p.Invoice)
	form.Set("metadata[invoice]", p.Invoice)
	err := s.call(ctx, http.MethodPost, "/checkout/sessions", form, "", &out)
	return out.URL, err
}

// CreatePaymentIntent charges the stored method off-session. A method that
// declines or asks for the renter is not an error of the request: the intent says so.
func (s *StripeAPI) CreatePaymentIntent(ctx context.Context, p IntentParams) (Intent, error) {
	var out Intent
	form := url.Values{
		"amount":            {strconv.FormatInt(p.Amount, 10)},
		"currency":          {strings.ToLower(p.Currency)},
		"customer":          {p.Customer},
		"payment_method":    {p.PaymentMethod},
		"off_session":       {"true"},
		"confirm":           {"true"},
		"metadata[invoice]": {p.Invoice},
	}
	err := s.call(ctx, http.MethodPost, "/payment_intents", form, p.IdempotencyKey, &out)
	var declined *stripeError
	if errors.As(err, &declined) && declined.Intent.ID != "" {
		return declined.Intent, nil
	}
	return out, err
}

// PaymentIntent reads the intent, for the method a Checkout session saved.
func (s *StripeAPI) PaymentIntent(ctx context.Context, id string) (Intent, error) {
	var out Intent
	err := s.call(ctx, http.MethodGet, "/payment_intents/"+url.PathEscape(id), nil, "", &out)
	return out, err
}

// PaymentMethod reads the method, for its type and the label the renter sees.
func (s *StripeAPI) PaymentMethod(ctx context.Context, id string) (Method, error) {
	// The details sit under a field named after the type: card, sepa_debit and so on.
	var raw map[string]json.RawMessage
	if err := s.call(ctx, http.MethodGet, "/payment_methods/"+url.PathEscape(id), nil, "", &raw); err != nil {
		return Method{}, err
	}
	var m Method
	json.Unmarshal(raw["id"], &m.ID)
	json.Unmarshal(raw["type"], &m.Type)
	var details struct {
		Brand    string `json:"brand"`
		Last4    string `json:"last4"`
		BankName string `json:"bank_name"`
	}
	json.Unmarshal(raw[m.Type], &details)
	m.Label = methodLabel(m.Type, details.Brand, details.Last4, details.BankName)
	return m, nil
}

// methodNames is how the types of methods Stripe offers read to the renter; a
// type not listed reads as Stripe spells it, with spaces.
var methodNames = map[string]string{
	"card":            "Card",
	"sepa_debit":      "SEPA direct debit",
	"bacs_debit":      "Bacs direct debit",
	"acss_debit":      "Pre-authorized debit",
	"us_bank_account": "Bank account",
	"au_becs_debit":   "BECS direct debit",
	"link":            "Link",
	"paypal":          "PayPal",
	"revolut_pay":     "Revolut Pay",
	"amazon_pay":      "Amazon Pay",
}

// methodLabel names a method for the renter: the card's brand, or the kind of
// account, with the last digits where the bank gives them.
func methodLabel(kind, brand, last4, bank string) string {
	name := methodNames[kind]
	switch {
	case kind == "card" && brand != "":
		name = brand
	case name == "":
		name = strings.ReplaceAll(kind, "_", " ")
	}
	if name == "" {
		name = "payment method"
	}
	name = strings.ToUpper(name[:1]) + name[1:]
	if bank != "" {
		name += " at " + bank
	}
	if last4 != "" {
		name += " ending in " + last4
	}
	return name
}

// DetachPaymentMethod forgets the method at Stripe.
func (s *StripeAPI) DetachPaymentMethod(ctx context.Context, id string) error {
	return s.call(ctx, http.MethodPost, "/payment_methods/"+url.PathEscape(id)+"/detach", url.Values{}, "", nil)
}

// stripeError is what Stripe answers with instead of the object asked for.
type stripeError struct {
	Status  int
	Code    string `json:"code"`
	Message string `json:"message"`
	Intent  Intent `json:"payment_intent"`
}

func (e *stripeError) Error() string {
	return fmt.Sprintf("%v: %d %s: %s", ErrStripe, e.Status, e.Code, e.Message)
}

func (e *stripeError) Unwrap() error { return ErrStripe }

// call makes the request with the form, if any, and decodes the answer into out.
func (s *StripeAPI) call(ctx context.Context, method, path string, form url.Values, idempotencyKey string, out any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, stripeAddress+path, body)
	if err != nil {
		return fmt.Errorf("failed to build the request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStripe, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("failed to read the response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var failure struct {
			Error stripeError `json:"error"`
		}
		if json.Unmarshal(data, &failure) != nil || failure.Error.Message == "" {
			return fmt.Errorf("%w: %s", ErrStripe, resp.Status)
		}
		failure.Error.Status = resp.StatusCode
		return &failure.Error
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("failed to decode the response: %w", err)
		}
	}
	return nil
}

// StripeEvent is a webhook event as far as the service reads it: its type and the object it carries.
type StripeEvent struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Object json.RawMessage
}

func (e *StripeEvent) UnmarshalJSON(b []byte) error {
	var raw struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	e.ID, e.Type, e.Object = raw.ID, raw.Type, raw.Data.Object
	return nil
}

// signatureTolerance is how old a signed event may be, against a replay.
const signatureTolerance = 5 * time.Minute

// VerifyStripeSignature checks the Stripe-Signature header of a webhook request
// against the payload with the secret, and that the event is recent.
func VerifyStripeSignature(header string, payload []byte, secret string, now time.Time) error {
	var timestamp string
	var signatures []string
	for _, part := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		switch {
		case !ok:
		case key == "t":
			timestamp = value
		case key == "v1":
			signatures = append(signatures, value)
		}
	}
	t, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || len(signatures) == 0 {
		return ErrBadSignature
	}
	if age := now.Sub(time.Unix(t, 0)); age > signatureTolerance || age < -signatureTolerance {
		return fmt.Errorf("%w: the event is %s old", ErrBadSignature, age)
	}
	want := stripeSignature(secret, timestamp, payload)
	for _, sig := range signatures {
		if hmac.Equal([]byte(sig), []byte(want)) {
			return nil
		}
	}
	return ErrBadSignature
}

// StripeSignatureHeader signs the payload as Stripe does, for the tests and for trying webhooks by hand.
func StripeSignatureHeader(secret string, payload []byte, now time.Time) string {
	timestamp := strconv.FormatInt(now.Unix(), 10)
	return "t=" + timestamp + ",v1=" + stripeSignature(secret, timestamp, payload)
}

func stripeSignature(secret, timestamp string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// OnlineOffered says whether invoices can be paid online, through Stripe.
func (s *Service) OnlineOffered() bool { return s.stripe != nil }

// SetStripe replaces the Stripe client, for the tests.
func (s *Service) SetStripe(c Stripe) { s.stripe = c }

// stripeCustomer is the renter's customer at Stripe, made on the first online payment.
func (s *Service) stripeCustomer(ctx context.Context, r stores.Renter) (stores.Renter, error) {
	if r.StripeCustomer != "" {
		return r, nil
	}
	id, err := s.stripe.CreateCustomer(ctx, r.Email, r.BillingName, r.Handle)
	if err != nil {
		return r, err
	}
	r.StripeCustomer = id
	return r, s.store.SetRenterStripe(r.ID, r.StripeCustomer, r.StripeMethod, r.StripeLabel)
}

// StripeCheckout opens a Checkout session for the rest of the invoice and
// returns where the renter pays; the method is kept for the invoices to come.
func (s *Service) StripeCheckout(ctx context.Context, r stores.Renter, inv stores.Invoice) (string, error) {
	if s.stripe == nil {
		return "", ErrOnlineOff
	}
	if inv.Status != stores.InvoiceOpen && inv.Status != stores.InvoiceOverdue {
		return "", ValidationError("the invoice is not open")
	}
	received, err := s.Received(inv)
	if err != nil {
		return "", err
	}
	if inv.Total-received <= 0 {
		return "", ValidationError("the invoice is covered by the payments received")
	}
	if r, err = s.stripeCustomer(ctx, r); err != nil {
		return "", err
	}
	page := s.link("/renter/invoices/" + inv.Number)
	return s.stripe.CreateCheckoutSession(ctx, CheckoutParams{
		Customer: r.StripeCustomer, Currency: inv.Currency, Amount: inv.Total - received, Invoice: inv.Number,
		SuccessURL: page + "?paid=1", CancelURL: page,
	})
}

// RemoveMethod forgets the stored payment method, here and at Stripe.
func (s *Service) RemoveMethod(ctx context.Context, r stores.Renter) error {
	if r.StripeMethod == "" {
		return nil
	}
	if s.stripe != nil {
		if err := s.stripe.DetachPaymentMethod(ctx, r.StripeMethod); err != nil {
			return err
		}
	}
	return s.store.SetRenterStripe(r.ID, r.StripeCustomer, "", "")
}

// chargeRetry is how long a failed charge of the stored method waits for the next try.
const chargeRetry = 24 * time.Hour

// chargeMethod charges the renter's stored method for the rest of the invoice, where one is
// stored, nothing is under way and the last try is a day old; a failure is mailed with the link.
func (s *Service) chargeMethod(ctx context.Context, r stores.Renter, inv stores.Invoice, now time.Time) error {
	if s.stripe == nil || r.StripeMethod == "" || r.StripeCustomer == "" || inv.Pending != "" {
		return nil
	}
	if !inv.ChargeTriedAt.IsZero() && now.Sub(inv.ChargeTriedAt) < chargeRetry {
		return nil
	}
	received, err := s.Received(inv)
	if err != nil {
		return err
	}
	if inv.Total-received <= 0 {
		return nil
	}
	if err := s.store.MarkChargeTried(inv.ID, now); err != nil {
		return err
	}
	intent, err := s.stripe.CreatePaymentIntent(ctx, IntentParams{
		Customer: r.StripeCustomer, PaymentMethod: r.StripeMethod, Currency: inv.Currency, Amount: inv.Total - received,
		Invoice: inv.Number, IdempotencyKey: inv.Number + "@" + now.UTC().Format("2006-01-02"),
	})
	if err != nil {
		return fmt.Errorf("failed to charge the payment method for %s: %w", inv.Number, err)
	}
	switch intent.Status {
	case "succeeded":
		return s.settleStripe(ctx, inv.Number, intent, now)
	case "processing":
		// A direct debit is confirmed by the bank days later; the event settles it then.
		log.Printf("Service: the payment %s for %s is being processed", intent.ID, inv.Number)
		return s.store.MarkInvoicePending(inv.ID, intent.ID)
	}
	log.Printf("Service: the payment method of %s was not charged for %s: %s %s", r.Handle, inv.Number, intent.Status, intent.LastError.Message)
	return s.sendChargeFailed(ctx, r, inv)
}

// sendChargeFailed mails the renter that the stored method did not pay the invoice.
func (s *Service) sendChargeFailed(ctx context.Context, r stores.Renter, inv stores.Invoice) error {
	method := "The stored payment method"
	if r.StripeLabel != "" {
		method += ", " + r.StripeLabel + ","
	}
	body := fmt.Sprintf("%s could not be charged for invoice %s over %s.\n\nPlease pay the invoice at the following address, where another payment method can be used:\n\n%s\n\nThe invoice is due on %s.\n",
		method, inv.Number, money(inv.Total, inv.Currency), s.link("/renter/invoices/"+inv.Number), inv.DueAt.UTC().Format("2 January 2006"))
	return s.mailer.Send(ctx, Message{To: r.Email, Subject: "Payment of invoice " + inv.Number, Body: body})
}

// settleStripe marks the invoice with the number paid by the intent. One settled
// by other means meanwhile keeps the amount as credit, since Stripe has taken it.
func (s *Service) settleStripe(ctx context.Context, number string, intent Intent, now time.Time) error {
	inv, err := s.store.InvoiceByNumber(number)
	if err != nil {
		return fmt.Errorf("the invoice %s of the payment %s: %w", number, intent.ID, err)
	}
	if _, err := s.PayInvoice(ctx, inv.ID, stores.PaidStripe, intent.ID, now); errors.Is(err, stores.ErrInvoiceState) {
		if inv.PaidReference == intent.ID || intent.Amount <= 0 {
			return nil
		}
		if !strings.EqualFold(intent.Currency, inv.Currency) {
			log.Printf("Service: the payment %s of %d %s for the settled invoice %s awaits the operator", intent.ID, intent.Amount, intent.Currency, number)
			return nil
		}
		log.Printf("Service: the invoice %s was settled before the payment %s arrived; %s credited", number, intent.ID, money(intent.Amount, inv.Currency))
		return s.store.AddCredit(inv.Renter, intent.Amount)
	} else if err != nil {
		return err
	}
	log.Printf("Service: the invoice %s is paid online, payment %s", number, intent.ID)
	return nil
}

// HandleStripeEvent acts on a webhook event: a completed Checkout stores the method and pays
// or notes the payment under way, an intent pays or fails, a refund is recorded; the rest is ignored.
func (s *Service) HandleStripeEvent(ctx context.Context, ev StripeEvent, now time.Time) error {
	switch ev.Type {
	case "checkout.session.completed":
		var session struct {
			Customer      string `json:"customer"`
			PaymentIntent string `json:"payment_intent"`
			PaymentStatus string `json:"payment_status"`
			AmountTotal   int64  `json:"amount_total"`
			Currency      string `json:"currency"`
			Metadata      struct {
				Invoice string `json:"invoice"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(ev.Object, &session); err != nil {
			return fmt.Errorf("malformed session: %w", err)
		}
		if session.PaymentIntent == "" || session.Metadata.Invoice == "" {
			return nil
		}
		inv, err := s.store.InvoiceByNumber(session.Metadata.Invoice)
		if err != nil {
			return err
		}
		if err := s.storeMethod(ctx, inv, session.Customer, session.PaymentIntent); err != nil {
			log.Printf("Service: failed to store the payment method of the payment %s: %v", session.PaymentIntent, err)
		}
		if session.PaymentStatus == "paid" {
			return s.settleStripe(ctx, inv.Number, Intent{ID: session.PaymentIntent, Amount: session.AmountTotal, Currency: session.Currency}, now)
		}
		// A direct debit leaves the session unpaid until the bank confirms it.
		log.Printf("Service: the payment %s for %s is being processed", session.PaymentIntent, inv.Number)
		return s.store.MarkInvoicePending(inv.ID, session.PaymentIntent)
	case "payment_intent.succeeded", "payment_intent.payment_failed":
		var intent Intent
		if err := json.Unmarshal(ev.Object, &intent); err != nil {
			return fmt.Errorf("malformed intent: %w", err)
		}
		if intent.Metadata.Invoice == "" {
			return nil
		}
		if ev.Type == "payment_intent.succeeded" {
			return s.settleStripe(ctx, intent.Metadata.Invoice, intent, now)
		}
		inv, err := s.store.InvoiceByNumber(intent.Metadata.Invoice)
		if err != nil {
			return err
		}
		r, err := s.store.Renter(inv.Renter)
		if err != nil {
			return err
		}
		log.Printf("Service: the payment %s for %s failed: %s", intent.ID, inv.Number, intent.LastError.Message)
		if inv.Pending == intent.ID {
			if err := s.store.MarkInvoicePending(inv.ID, ""); err != nil {
				return err
			}
		}
		// A decline on the payment page the renter saw themselves; the stored method's is mailed.
		if (inv.Status == stores.InvoiceOpen || inv.Status == stores.InvoiceOverdue) && r.StripeMethod != "" && intent.PaymentMethod == r.StripeMethod {
			return s.sendChargeFailed(ctx, r, inv)
		}
		return nil
	case "charge.refunded":
		var charge struct {
			PaymentIntent string `json:"payment_intent"`
			Refunded      bool   `json:"refunded"`
		}
		if err := json.Unmarshal(ev.Object, &charge); err != nil {
			return fmt.Errorf("malformed charge: %w", err)
		}
		if !charge.Refunded {
			return nil
		}
		inv, err := s.store.InvoiceByReference(charge.PaymentIntent)
		if errors.Is(err, stores.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		if err := s.store.RefundInvoice(inv.ID); errors.Is(err, stores.ErrInvoiceState) {
			return nil
		} else if err != nil {
			return err
		}
		log.Printf("Service: the invoice %s is refunded, payment %s", inv.Number, charge.PaymentIntent)
		if err := s.replaceInvoice(ctx, inv, now); err != nil {
			return err
		}
		return s.reconcileRenter(ctx, inv.Renter, now)
	}
	return nil
}

// replaceInvoice issues the refunded invoice's period anew, since it is owed again; a renter
// closed meanwhile is not billed, and a goodwill refund is followed by the operator voiding it.
func (s *Service) replaceInvoice(ctx context.Context, refunded stores.Invoice, now time.Time) error {
	r, err := s.store.Renter(refunded.Renter)
	if err != nil {
		return err
	}
	if r.Status == stores.RenterClosed {
		return nil
	}
	plan, err := s.store.Plan(refunded.Plan)
	if err != nil {
		return err
	}
	inv := stores.Invoice{PeriodStart: refunded.PeriodStart, PeriodEnd: refunded.PeriodEnd, Plan: refunded.Plan, PlanName: refunded.PlanName, Net: refunded.Net}
	inv, err = s.issue(ctx, r, plan, inv, now)
	if err != nil {
		return err
	}
	log.Printf("Service: the invoice %s replaces the refunded %s", inv.Number, refunded.Number)
	if err := s.sendInvoice(ctx, r, inv); err != nil {
		log.Printf("Service: failed to mail the invoice %s to %s: %v", inv.Number, r.Handle, err)
	}
	return nil
}

// storeMethod keeps the customer and the method a Checkout session paid with, for the
// invoices to come, with the label the renter sees it under; one that cannot be read is left empty.
func (s *Service) storeMethod(ctx context.Context, inv stores.Invoice, customer, intentID string) error {
	r, err := s.store.Renter(inv.Renter)
	if err != nil {
		return err
	}
	intent, err := s.stripe.PaymentIntent(ctx, intentID)
	if err != nil {
		return err
	}
	if customer != "" {
		r.StripeCustomer = customer
	}
	if intent.PaymentMethod != "" {
		r.StripeMethod, r.StripeLabel = intent.PaymentMethod, ""
		if m, err := s.stripe.PaymentMethod(ctx, intent.PaymentMethod); err != nil {
			log.Printf("Service: failed to read the payment method %s: %v", intent.PaymentMethod, err)
		} else {
			r.StripeLabel = m.Label
		}
	}
	return s.store.SetRenterStripe(r.ID, r.StripeCustomer, r.StripeMethod, r.StripeLabel)
}
