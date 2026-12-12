package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/portal"
	"github.com/mike76-dev/sombrero/service"
	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/wallet"
)

// browser calls the renter area as a browser would, keeping the session cookie between calls.
type browser struct {
	t       *testing.T
	h       http.Handler
	cookies map[string]*http.Cookie
}

func (b *browser) call(method, path string, body any) *httptest.ResponseRecorder {
	b.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	for _, c := range b.cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, req)
	for _, c := range w.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	return w
}

// get decodes the answer of a GET that has to succeed.
func (b *browser) get(path string, out any) {
	b.t.Helper()
	w := b.call(http.MethodGet, path, nil)
	if w.Code != http.StatusOK {
		b.t.Fatalf("GET %s: %d (%s)", path, w.Code, w.Body.String())
	}
	if err := json.NewDecoder(w.Body).Decode(out); err != nil {
		b.t.Fatalf("GET %s: %v", path, err)
	}
}

// post decodes the answer of a POST that has to succeed.
func (b *browser) post(path string, body, out any) {
	b.t.Helper()
	w := b.call(http.MethodPost, path, body)
	if w.Code/100 != 2 {
		b.t.Fatalf("POST %s: %d (%s)", path, w.Code, w.Body.String())
	}
	if out != nil {
		if err := json.NewDecoder(w.Body).Decode(out); err != nil {
			b.t.Fatalf("POST %s: %v", path, err)
		}
	}
}

// stack is the real service on the test database, with the indexer, the
// wallet and Stripe faked, behind the real renter area.
type stack struct {
	svc    *service.Service
	db     *stores.Database
	web    *browser
	mailer *service.MailRecorder
	wallet *service.FakeWallet
	stripe *service.FakeStripe
}

func newStack(t *testing.T) *stack {
	t.Helper()
	ctx := context.Background()
	db := stores.NewTestStore(t, ctx)
	t.Cleanup(db.Close)
	if err := db.RegisterShare(stores.Share{Name: "shared", Type: "indexd", ServerName: "https://indexer.example"}); err != nil {
		t.Fatalf("RegisterShare: %v", err)
	}
	cfg := service.ConfigFor("shared")
	cfg.Signup = true
	cfg.Stripe = stores.StripeConfig{SecretKey: "rk_test_1", WebhookSecret: "whsec_test"}
	svc := service.New(db, service.NewFakeAdmin(), service.NewFakeConnector(), nil, cfg, types.HashBytes([]byte("sombrero")))
	for _, p := range []stores.Plan{
		{Key: "small", Name: "Small", QuotaBytes: 50e9, Price: 900, MaxMembers: 3, MaxWorkgroups: 2, Active: true},
		{Key: "team", Name: "Team", QuotaBytes: 500e9, Price: 2900, MaxMembers: 10, MaxWorkgroups: 5, Active: true},
	} {
		if err := db.SavePlan(p); err != nil {
			t.Fatalf("SavePlan: %v", err)
		}
		if err := svc.SyncPlan(ctx, p); err != nil {
			t.Fatalf("SyncPlan: %v", err)
		}
	}
	st := &stack{svc: svc, db: db, mailer: &service.MailRecorder{}, wallet: &service.FakeWallet{}, stripe: &service.FakeStripe{}}
	svc.SetMailer(st.mailer)
	if err := svc.SetWallet(st.wallet, wallet.NewSeedPhrase()); err != nil {
		t.Fatalf("SetWallet: %v", err)
	}
	svc.SetStripe(st.stripe)
	st.web = &browser{t: t, h: portal.New(svc, cfg), cookies: map[string]*http.Cookie{}}
	return st
}

// bill runs the hourly billing at the time, which has to pass.
func (st *stack) bill(t *testing.T, now time.Time) {
	t.Helper()
	if err := st.svc.Bill(context.Background(), now); err != nil {
		t.Fatalf("Bill at %s: %v", now.Format(time.RFC3339), err)
	}
}

// status is the renter's status as the overview shows it.
func (st *stack) status(t *testing.T) stores.RenterStatus {
	t.Helper()
	var me portal.Account
	st.web.get("/me", &me)
	return me.Status
}

// invoices is the renter's invoice list, newest first.
func (st *stack) invoices(t *testing.T) []portal.InvoiceInfo {
	t.Helper()
	var list []portal.InvoiceInfo
	st.web.get("/invoices", &list)
	return list
}

// issueNext runs the billing a day into the lead time of the next period and
// returns the invoice it issues.
func (st *stack) issueNext(t *testing.T, periodEnd time.Time) portal.InvoiceInfo {
	t.Helper()
	before := len(st.invoices(t))
	st.bill(t, periodEnd.Add(-6*24*time.Hour))
	list := st.invoices(t)
	if len(list) != before+1 {
		t.Fatalf("want one invoice issued for the next period, got %+v", list)
	}
	return list[0]
}

var verifyLink = regexp.MustCompile(`/renter/verify/(\S+)`)

// TestRenterJourney walks a renter from the signup through a payment in Siacoin,
// the workgroups, a payment and a charge through Stripe, the ladder of an unpaid
// invoice down to the suspension, and the way back.
func TestRenterJourney(t *testing.T) {
	st := newStack(t)
	ctx := context.Background()
	web := st.web

	// The signup, with the address verified through the link in the mail.
	signup := service.SignupRequest{
		Email: "renter@example.com", Password: "secret123", Plan: "small", Handle: "acme",
		BillingName: "Acme", BillingAddress: "1 Main Street\nSpringfield", Country: "DE", AcceptTerms: true,
	}
	if w := web.call(http.MethodPost, "/signup", signup); w.Code != http.StatusCreated {
		t.Fatalf("signup: want 201, got %d (%s)", w.Code, w.Body.String())
	}
	if w := web.call(http.MethodGet, "/me", nil); w.Code != http.StatusNoContent {
		t.Fatalf("GET /me before the verification: want 204, got %d", w.Code)
	}
	mails := st.mailer.Sent()
	match := verifyLink.FindStringSubmatch(mails[len(mails)-1].Body)
	if match == nil {
		t.Fatalf("want the verification link in the mail, got %q", mails[len(mails)-1].Body)
	}
	web.post("/verify", map[string]string{"token": match[1]}, nil)
	if got := st.status(t); got != stores.RenterAwaitingPayment {
		t.Fatalf("after the verification: want awaiting payment, got %s", got)
	}
	list := st.invoices(t)
	if len(list) != 1 || list[0].Status != stores.InvoiceOpen || list[0].Total != 1071 {
		t.Fatalf("want the first invoice open with the tax, got %+v", list)
	}
	first := list[0]

	// Paid in Siacoin: quoted, seen in the pool, then confirmed once.
	var quote portal.QuoteInfo
	web.post("/invoices/"+first.Number+"/quote", nil, &quote)
	var address types.Address
	if err := address.UnmarshalText([]byte(quote.Address)); err != nil || quote.Hastings.IsZero() {
		t.Fatalf("want a deposit address and an amount, got %+v, %v", quote, err)
	}
	ev := service.Payment(address, quote.Hastings, 0, types.BlockID{}, 0)
	st.wallet.Report(nil, []wallet.Event{ev})
	if err := st.svc.WatchOnce(ctx, time.Now()); err != nil {
		t.Fatalf("WatchOnce: %v", err)
	}
	if list = st.invoices(t); list[0].Status != stores.InvoiceOpen || list[0].Received != 0 {
		t.Fatalf("an unconfirmed payment: want the invoice still open and nothing received, got %+v", list[0])
	}
	st.wallet.Report([]wallet.Event{service.Confirm(ev, 10, types.BlockID{10}, 1)}, nil)
	if err := st.svc.WatchOnce(ctx, time.Now()); err != nil {
		t.Fatalf("WatchOnce: %v", err)
	}
	if list = st.invoices(t); list[0].Status != stores.InvoicePaid {
		t.Fatalf("one confirmation: want the invoice paid, got %+v", list[0])
	}
	if got := st.status(t); got != stores.RenterActive {
		t.Fatalf("after the payment: want active, got %s", got)
	}
	var usage service.Usage
	web.get("/usage", &usage)
	if usage.Quota != 50e9 || usage.Used != 0 {
		t.Errorf("want the plan's quota with nothing used, got %+v", usage)
	}

	// The provisioning made the first workgroup; the renter adds a member and a second one.
	var groups []portal.WorkgroupInfo
	web.get("/workgroups", &groups)
	if len(groups) != 1 {
		t.Fatalf("want the provisioned workgroup, got %+v", groups)
	}
	web.post("/workgroups/"+groups[0].UUID+"/members", map[string]string{"username": "bob", "password": "secret123"}, nil)
	var wg portal.WorkgroupInfo
	web.post("/workgroups", map[string]string{"suffix": "team", "username": "alice", "password": "secret123"}, &wg)
	web.get("/workgroups", &groups)
	if len(groups) != 2 || len(wg.Members) != 1 || wg.Members[0] != "alice" {
		t.Fatalf("want two workgroups, the new one with its member, got %+v and %+v", groups, wg)
	}
	renter, err := st.db.RenterByEmail("renter@example.com")
	if err != nil {
		t.Fatalf("RenterByEmail: %v", err)
	}
	own, err := st.svc.Workgroups(renter.ID)
	if err != nil || len(own) != 2 {
		t.Fatalf("Workgroups: want both, got %+v, %v", own, err)
	}
	if restricted, err := st.db.WorkgroupRestricted(own[0].ID); err != nil || restricted {
		t.Fatalf("an active renter's workgroup: want writes allowed, got %v, %v", restricted, err)
	}

	// The second invoice is paid through the checkout page, which stores the method.
	second := st.issueNext(t, first.PeriodEnd)
	var link struct {
		URL string `json:"url"`
	}
	web.post("/invoices/"+second.Number+"/checkout", nil, &link)
	if !strings.HasSuffix(link.URL, second.Number) {
		t.Fatalf("want the checkout link for the invoice, got %q", link.URL)
	}
	payload := []byte(`{"id":"evt_1","type":"checkout.session.completed","data":{"object":{"customer":"cus_1","payment_intent":"pi_checkout","payment_status":"paid","metadata":{"invoice":"` + second.Number + `"}}}}`)
	req := httptest.NewRequest(http.MethodPost, "/stripe/webhook", bytes.NewReader(payload))
	req.Header.Set("Stripe-Signature", service.StripeSignatureHeader("whsec_test", payload, time.Now()))
	w := httptest.NewRecorder()
	web.h.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("the webhook: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if list = st.invoices(t); list[0].Status != stores.InvoicePaid {
		t.Fatalf("after the session: want the second invoice paid, got %+v", list[0])
	}
	var me portal.Account
	web.get("/me", &me)
	if !me.MethodStored || me.PaymentMethod != "Visa ending in 4242" {
		t.Fatalf("want the stored method on the overview, got %+v", me)
	}

	// The third is charged to the stored method as soon as it is issued.
	third := st.issueNext(t, second.PeriodEnd)
	if third.Status != stores.InvoicePaid || len(st.stripe.Charges()) != 1 {
		t.Fatalf("want the third invoice charged on issue, got %+v, %d charges", third, len(st.stripe.Charges()))
	}

	// The fourth is declined, and the renter goes down the ladder until it is paid.
	st.stripe.Answer("requires_payment_method")
	fourth := st.issueNext(t, third.PeriodEnd)
	if fourth.Status != stores.InvoiceOpen {
		t.Fatalf("want the fourth invoice open after the decline, got %+v", fourth)
	}
	if mails = st.mailer.Sent(); !strings.Contains(mails[len(mails)-1].Body, "Visa ending in 4242, could not be charged") {
		t.Errorf("want the renter told which method failed, got %q", mails[len(mails)-1].Body)
	}
	due := fourth.DueAt
	for _, step := range []struct {
		after time.Duration
		want  stores.RenterStatus
	}{
		{24 * time.Hour, stores.RenterPastDue},
		{8 * 24 * time.Hour, stores.RenterRestricted},
		{22 * 24 * time.Hour, stores.RenterSuspended},
	} {
		st.bill(t, due.Add(step.after))
		if got := st.status(t); got != step.want {
			t.Fatalf("%s after the due date: want %s, got %s", step.after, step.want, got)
		}
		restricted, _ := st.db.WorkgroupRestricted(own[0].ID)
		if want := step.want != stores.RenterPastDue; restricted != want {
			t.Errorf("%s after the due date: want writes refused %v, got %v", step.after, want, restricted)
		}
		suspended, _ := st.db.WorkgroupSuspended(own[0].UUID.String())
		if want := step.want == stores.RenterSuspended; suspended != want {
			t.Errorf("%s after the due date: want logins refused %v, got %v", step.after, want, suspended)
		}
	}
	if w := web.call(http.MethodPost, "/workgroups", map[string]string{"suffix": "more", "username": "carol", "password": "secret123"}); w.Code != http.StatusConflict {
		t.Errorf("a workgroup while suspended: want 409, got %d", w.Code)
	}
	inv, err := st.db.InvoiceByNumber(fourth.Number)
	if err != nil {
		t.Fatalf("InvoiceByNumber: %v", err)
	}
	if _, err := st.svc.PayInvoice(ctx, inv.ID, stores.PaidManual, "wire", due.Add(22*24*time.Hour)); err != nil {
		t.Fatalf("PayInvoice: %v", err)
	}
	if got := st.status(t); got != stores.RenterActive {
		t.Fatalf("after the late payment: want active, got %s", got)
	}
	if restricted, _ := st.db.WorkgroupRestricted(own[0].ID); restricted {
		t.Error("after the late payment: want writes allowed again")
	}
}
