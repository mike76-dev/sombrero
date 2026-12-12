package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mike76-dev/sombrero/service"
	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/core/types"
)

// fakeService keeps renters in memory and hands out predictable tokens.
type fakeService struct {
	closed     bool
	renters    map[string]stores.Renter // by e-mail
	tokens     map[string]string        // token to e-mail
	resent     []string
	resets     []string
	password   map[string]string
	workgroups []*fakeWorkgroup
	events     []string // the types of the webhook events handled
}

func newFakeService() *fakeService {
	return &fakeService{renters: map[string]stores.Renter{}, tokens: map[string]string{}, password: map[string]string{}}
}

func (f *fakeService) Tax(country, taxID string) (int, string) {
	if country == "DE" {
		return 1900, ""
	}
	return 0, "Outside the area."
}

func (f *fakeService) Plans() ([]stores.Plan, error) {
	return []stores.Plan{{Key: "small", Name: "Small", QuotaBytes: 50e9, Price: 900, MaxMembers: 3, MaxWorkgroups: 1, Active: true}}, nil
}

func (f *fakeService) Signup(_ context.Context, req service.SignupRequest) (stores.Renter, error) {
	if f.closed {
		return stores.Renter{}, service.ErrSignupClosed
	}
	if len(req.Password) < 8 {
		return stores.Renter{}, service.ValidationError("the password needs at least 8 characters")
	}
	if req.Handle == "admin" {
		return stores.Renter{}, service.ErrHandleTaken
	}
	if _, ok := f.renters[req.Email]; ok {
		return stores.Renter{}, stores.ErrRenterExists
	}
	r := stores.Renter{ID: len(f.renters) + 1, Email: req.Email, Handle: req.Handle, Plan: req.Plan, Status: stores.RenterPending, Country: req.Country}
	f.renters[req.Email] = r
	f.password[req.Email] = req.Password
	f.tokens["verify-"+req.Handle] = req.Email
	return r, nil
}

func (f *fakeService) VerifyEmail(_ context.Context, token string, now time.Time) (stores.Renter, error) {
	email, ok := f.tokens[token]
	if !ok {
		return stores.Renter{}, stores.ErrNotFound
	}
	delete(f.tokens, token)
	r := f.renters[email]
	r.EmailVerifiedAt, r.Status = now, stores.RenterAwaitingPayment
	f.renters[email] = r
	return r, nil
}

func (f *fakeService) ResendVerification(_ context.Context, email string) error {
	f.resent = append(f.resent, email)
	return nil
}

func (f *fakeService) RequestPasswordReset(_ context.Context, email string) error {
	f.resets = append(f.resets, email)
	if _, ok := f.renters[email]; ok {
		f.tokens["reset-"+email] = email
	}
	return nil
}

func (f *fakeService) ResetPassword(_ context.Context, token, password string) (stores.Renter, error) {
	if len(password) < 8 {
		return stores.Renter{}, service.ValidationError("the password needs at least 8 characters")
	}
	email, ok := f.tokens[token]
	if !ok {
		return stores.Renter{}, stores.ErrNotFound
	}
	delete(f.tokens, token)
	f.password[email] = password
	return f.renters[email], nil
}

func (f *fakeService) Login(email, password string) (stores.Renter, error) {
	r, ok := f.renters[email]
	if !ok || f.password[email] != password {
		return stores.Renter{}, stores.ErrRenterLogin
	}
	return r, nil
}

func (f *fakeService) Renter(id int) (stores.Renter, error) {
	for _, r := range f.renters {
		if r.ID == id {
			return r, nil
		}
	}
	return stores.Renter{}, stores.ErrNotFound
}

// The invoices: one of the first renter's, one of somebody else's.
var invoices = []stores.Invoice{
	{ID: 1, Number: "2027-00001", Renter: 1, PlanName: "Small", Currency: "EUR", Net: 900, TaxRate: 1900, Tax: 171, Total: 1071, Status: stores.InvoiceOpen, Pending: "pi_debit"},
	{ID: 2, Number: "2027-00002", Renter: 2, PlanName: "Small", Currency: "EUR", Net: 900, Total: 900, Status: stores.InvoicePaid},
}

func (f *fakeService) Invoices(renter int) ([]stores.Invoice, error) {
	var own []stores.Invoice
	for _, inv := range invoices {
		if inv.Renter == renter {
			own = append(own, inv)
		}
	}
	return own, nil
}

func (f *fakeService) InvoiceByNumber(renter int, number string) (stores.Invoice, error) {
	for _, inv := range invoices {
		if inv.Number == number && inv.Renter == renter {
			return inv, nil
		}
	}
	return stores.Invoice{}, stores.ErrNotFound
}

// RequestPlanChange moves up at once and down at the period's end, as the service does, by the plan's name.
func (f *fakeService) RequestPlanChange(_ context.Context, r stores.Renter, plan string, _ time.Time) (stores.Renter, stores.Invoice, error) {
	switch plan {
	case r.Plan:
		r.NextPlan = ""
	case "large":
		r.Plan, r.NextPlan = plan, ""
	case "small":
		r.NextPlan = plan
	default:
		return r, stores.Invoice{}, service.ValidationError("the plan is not offered")
	}
	f.renters[r.Email] = r
	return r, stores.Invoice{}, nil
}

func (f *fakeService) Usage(_ context.Context, r stores.Renter) (service.Usage, error) {
	return service.Usage{Used: 1e9, Quota: 50e9}, nil
}

func (f *fakeService) SiacoinOffered() bool { return true }

func (f *fakeService) OnlineOffered() bool { return true }

// StripeCheckout sends an open invoice to a checkout page named after it.
func (f *fakeService) StripeCheckout(_ context.Context, r stores.Renter, inv stores.Invoice) (string, error) {
	if inv.Status != stores.InvoiceOpen {
		return "", service.ValidationError("the invoice is not open")
	}
	return "https://checkout.example/" + inv.Number, nil
}

func (f *fakeService) RemoveMethod(_ context.Context, r stores.Renter) error {
	r.StripeMethod, r.StripeLabel = "", ""
	f.renters[r.Email] = r
	return nil
}

func (f *fakeService) HandleStripeEvent(_ context.Context, ev service.StripeEvent, _ time.Time) error {
	f.events = append(f.events, ev.Type)
	return nil
}

func (f *fakeService) Received(inv stores.Invoice) (int64, error) { return 100, nil }

// QuoteSiacoin quotes a fixed amount for an open invoice at one siacoin per cent.
func (f *fakeService) QuoteSiacoin(_ context.Context, r stores.Renter, inv stores.Invoice, now time.Time) (service.SiacoinQuote, error) {
	if inv.Status != stores.InvoiceOpen {
		return service.SiacoinQuote{}, service.ValidationError("the invoice is not open")
	}
	return service.SiacoinQuote{Address: "addr:" + r.Handle, Hastings: types.Siacoins(uint32(inv.Total - 100)), Rate: 0.01, Open: inv.Total - 100, Received: 100, ValidUntil: now.Add(30 * time.Minute)}, nil
}

func (f *fakeService) InvoicePDF(id int) ([]byte, error) {
	return []byte("%PDF-1.4 fake"), nil
}

// fakeWorkgroup is a workgroup in memory with its members' passwords.
type fakeWorkgroup struct {
	wg      stores.Workgroup
	members map[string]string
}

func (f *fakeService) Workgroups(renter int) ([]stores.Workgroup, error) {
	var own []stores.Workgroup
	for _, w := range f.workgroups {
		if w.wg.Renter == renter {
			own = append(own, w.wg)
		}
	}
	return own, nil
}

func (f *fakeService) WorkgroupOf(renter int, id string) (stores.Workgroup, error) {
	for _, w := range f.workgroups {
		if w.wg.UUID.String() == id && w.wg.Renter == renter {
			return w.wg, nil
		}
	}
	return stores.Workgroup{}, stores.ErrNotFound
}

func (f *fakeService) CreateWorkgroup(_ context.Context, r stores.Renter, suffix, username, password string) (stores.Workgroup, error) {
	if suffix != "" && !regexp.MustCompile(`^[a-z0-9]{1,20}$`).MatchString(suffix) {
		return stores.Workgroup{}, service.ErrInvalidSuffix
	}
	if len(f.workgroups) >= 2 {
		return stores.Workgroup{}, service.ErrWorkgroupLimit
	}
	name := r.Handle
	if suffix != "" {
		name += "-" + suffix
	}
	w := &fakeWorkgroup{wg: stores.Workgroup{ID: len(f.workgroups) + 1, UUID: uuid.New(), Name: name, Renter: r.ID}, members: map[string]string{}}
	if username != "" {
		if len(password) < 8 {
			return stores.Workgroup{}, service.ValidationError("the password needs at least 8 characters")
		}
		w.members[username] = password
	}
	f.workgroups = append(f.workgroups, w)
	return w.wg, nil
}

func (f *fakeService) RemoveWorkgroup(_ context.Context, wg stores.Workgroup) error {
	for i, w := range f.workgroups {
		if w.wg.ID == wg.ID {
			f.workgroups = append(f.workgroups[:i], f.workgroups[i+1:]...)
			return nil
		}
	}
	return stores.ErrNotFound
}

func (f *fakeService) find(wg stores.Workgroup) *fakeWorkgroup {
	for _, w := range f.workgroups {
		if w.wg.ID == wg.ID {
			return w
		}
	}
	return nil
}

func (f *fakeService) Members(wg stores.Workgroup) ([]string, error) {
	var names []string
	for name := range f.find(wg).members {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func (f *fakeService) AddMember(_ stores.Renter, wg stores.Workgroup, username, password string) error {
	w := f.find(wg)
	if _, ok := w.members[username]; ok {
		return stores.ErrAccountExists
	}
	if len(w.members) >= 3 {
		return service.ErrMemberLimit
	}
	w.members[username] = password
	return nil
}

func (f *fakeService) RemoveMember(wg stores.Workgroup, username string) error {
	w := f.find(wg)
	if _, ok := w.members[username]; !ok {
		return stores.ErrAccountNotFound
	}
	delete(w.members, username)
	return nil
}

func (f *fakeService) SetMemberPassword(wg stores.Workgroup, username, password string) error {
	w := f.find(wg)
	if _, ok := w.members[username]; !ok {
		return stores.ErrAccountNotFound
	}
	w.members[username] = password
	return nil
}

func newHandler() (*Handler, *fakeService) {
	f := newFakeService()
	cfg := stores.ServiceConfig{Enabled: true, Signup: true, TermsVersion: "2027-01", Billing: stores.BillingConfig{Currency: "EUR"}}
	return New(f, cfg), f
}

// call sends the body as JSON with the cookies of an earlier response, if any.
func call(h http.Handler, method, path string, body any, from *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if from != nil {
		for _, c := range from.Result().Cookies() {
			req.AddCookie(c)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

var signup = service.SignupRequest{
	Email: "alice@example.com", Password: "secret123", Plan: "small", Handle: "acme",
	BillingName: "Alice", BillingAddress: "1 Main Street", Country: "DE", AcceptTerms: true,
}

// TestSettings verifies that the area says whether it takes signups and what it offers.
func TestSettings(t *testing.T) {
	h, _ := newHandler()
	w := call(h, http.MethodGet, "/settings", nil, nil)
	var got Settings
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("GET /settings: %d, %v", w.Code, err)
	}
	if !got.Signup || got.Currency != "EUR" || got.TermsVersion != "2027-01" || got.Terms || len(got.Plans) != 1 || got.Plans[0].Key != "small" {
		t.Errorf("want the settings with the plan, got %+v", got)
	}
	if w := call(h, http.MethodGet, "/tax?country=DE", nil, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"rate":1900`) {
		t.Errorf("GET /tax for DE: want the rate, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodGet, "/tax?country=US&taxID=1", nil, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"note":"Outside the area."`) {
		t.Errorf("GET /tax for US: want the note, got %d (%s)", w.Code, w.Body.String())
	}
}

// TestTerms verifies that the terms are served from the operator's file, and
// reported as missing without one.
func TestTerms(t *testing.T) {
	h, _ := newHandler()
	if w := call(h, http.MethodGet, "/terms", nil, nil); w.Code != http.StatusNotFound {
		t.Errorf("GET /terms without a file: want 404, got %d", w.Code)
	}

	path := filepath.Join(t.TempDir(), "terms.html")
	if err := os.WriteFile(path, []byte("<h3>Scope</h3>"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	h.cfg.Terms = path
	w := call(h, http.MethodGet, "/terms", nil, nil)
	if w.Code != http.StatusOK || w.Body.String() != "<h3>Scope</h3>" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Errorf("GET /terms: want the file as HTML, got %d %q (%s)", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
	w = call(h, http.MethodGet, "/settings", nil, nil)
	if !strings.Contains(w.Body.String(), `"terms":true`) {
		t.Errorf("want the settings to say the terms are published, got %s", w.Body.String())
	}
}

// TestSignupAndVerify verifies the signup answers, and that the verification
// link logs the renter in.
func TestSignupAndVerify(t *testing.T) {
	h, f := newHandler()
	w := call(h, http.MethodPost, "/signup", signup, nil)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"status":"pending"`) {
		t.Fatalf("signup: want 201 and a pending renter, got %d (%s)", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "connectKey") || strings.Contains(w.Body.String(), `"id"`) {
		t.Errorf("want the account without the renter's internals, got %s", w.Body.String())
	}
	for name, body := range map[string]struct {
		req  any
		code int
	}{
		"a short password":  {service.SignupRequest{Email: "bob@example.com", Password: "short", Handle: "bob", Plan: "small"}, http.StatusBadRequest},
		"a reserved handle": {service.SignupRequest{Email: "bob@example.com", Password: "secret123", Handle: "admin", Plan: "small"}, http.StatusConflict},
		"a taken address":   {signup, http.StatusConflict},
		"garbage":           {"nonsense", http.StatusBadRequest},
	} {
		if w := call(h, http.MethodPost, "/signup", body.req, nil); w.Code != body.code {
			t.Errorf("%s: want %d, got %d (%s)", name, body.code, w.Code, w.Body.String())
		}
	}

	if w := call(h, http.MethodGet, "/me", nil, nil); w.Code != http.StatusNoContent || len(w.Result().Cookies()) != 0 {
		t.Errorf("GET /me before a login: want 204 and no cookie, got %d, %v", w.Code, w.Result().Cookies())
	}
	if w := call(h, http.MethodGet, "/invoices", nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("GET /invoices before a login: want 401, got %d", w.Code)
	}
	if w := call(h, http.MethodPost, "/verify", map[string]string{"token": "bogus"}, nil); w.Code != http.StatusNotFound {
		t.Errorf("a bad token: want 404, got %d", w.Code)
	}
	verified := call(h, http.MethodPost, "/verify", map[string]string{"token": "verify-acme"}, nil)
	if verified.Code != http.StatusOK || !strings.Contains(verified.Body.String(), `"status":"awaiting_payment"`) || !strings.Contains(verified.Body.String(), `"emailVerified":true`) {
		t.Fatalf("verify: want 200 and the renter awaiting payment, got %d (%s)", verified.Code, verified.Body.String())
	}
	if w := call(h, http.MethodGet, "/me", nil, verified); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"handle":"acme"`) {
		t.Errorf("GET /me after the verification: want 200 and the renter, got %d (%s)", w.Code, w.Body.String())
	}

	if w := call(h, http.MethodPost, "/resend", map[string]string{"email": "nobody@example.com"}, nil); w.Code != http.StatusNoContent || len(f.resent) != 1 {
		t.Errorf("resend: want 204 whoever asks, got %d, %v", w.Code, f.resent)
	}

	f.closed = true
	if w := call(h, http.MethodPost, "/signup", service.SignupRequest{Email: "carol@example.com", Password: "secret123", Handle: "carol", Plan: "small"}, nil); w.Code != http.StatusForbidden {
		t.Errorf("a closed signup: want 403, got %d", w.Code)
	}
}

// TestLoginAndReset verifies the login, the logout, the session's end, and the
// password reset by token.
func TestLoginAndReset(t *testing.T) {
	h, f := newHandler()
	call(h, http.MethodPost, "/signup", signup, nil)

	if w := call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "wrong"}, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("a wrong password: want 401, got %d", w.Code)
	}
	in := call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "secret123"}, nil)
	if in.Code != http.StatusOK || len(in.Result().Cookies()) != 1 {
		t.Fatalf("login: want 200 with a cookie, got %d (%s)", in.Code, in.Body.String())
	}
	if c := in.Result().Cookies()[0]; c.Name != sessionCookie || c.Path != "/renter" || !c.HttpOnly {
		t.Errorf("want a renter cookie for the area only, got %+v", c)
	}
	if w := call(h, http.MethodGet, "/me", nil, in); w.Code != http.StatusOK {
		t.Errorf("GET /me: want 200, got %d", w.Code)
	}

	// Time runs out on the session.
	h.now = func() time.Time { return time.Now().Add(sessionLifetime + time.Minute) }
	// The stale cookie goes with the answer, so that the browser stops sending it.
	if w := call(h, http.MethodGet, "/me", nil, in); w.Code != http.StatusNoContent || len(w.Result().Cookies()) != 1 || w.Result().Cookies()[0].MaxAge >= 0 {
		t.Errorf("GET /me after the lifetime: want 204 clearing the cookie, got %d, %v", w.Code, w.Result().Cookies())
	}
	if w := call(h, http.MethodGet, "/invoices", nil, in); w.Code != http.StatusUnauthorized || len(w.Result().Cookies()) != 1 {
		t.Errorf("GET /invoices after the lifetime: want 401 clearing the cookie, got %d, %v", w.Code, w.Result().Cookies())
	}
	h.now = time.Now

	in = call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "secret123"}, nil)
	if w := call(h, http.MethodPost, "/logout", nil, in); w.Code != http.StatusNoContent {
		t.Errorf("logout: want 204, got %d", w.Code)
	}
	if w := call(h, http.MethodGet, "/me", nil, in); w.Code != http.StatusNoContent {
		t.Errorf("GET /me after the logout: want 204, got %d", w.Code)
	}

	if w := call(h, http.MethodPost, "/reset", map[string]string{"email": "alice@example.com"}, nil); w.Code != http.StatusNoContent || len(f.resets) != 1 {
		t.Fatalf("reset: want 204, got %d", w.Code)
	}
	if w := call(h, http.MethodPost, "/password", map[string]string{"token": "reset-alice@example.com", "password": "short"}, nil); w.Code != http.StatusBadRequest {
		t.Errorf("a short new password: want 400, got %d", w.Code)
	}
	if w := call(h, http.MethodPost, "/password", map[string]string{"token": "reset-alice@example.com", "password": "newsecret"}, nil); w.Code != http.StatusNoContent {
		t.Errorf("a new password: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodPost, "/password", map[string]string{"token": "reset-alice@example.com", "password": "newsecret"}, nil); w.Code != http.StatusNotFound {
		t.Errorf("a used token: want 404, got %d", w.Code)
	}
	if w := call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "newsecret"}, nil); w.Code != http.StatusOK {
		t.Errorf("login with the new password: want 200, got %d", w.Code)
	}
}

// TestMailRation verifies that the mails a visitor asks for are rationed by their
// address, failed requests not counted, and that the ration expires.
func TestMailRation(t *testing.T) {
	h, f := newHandler()
	call(h, http.MethodPost, "/signup", signup, nil)
	for i := 0; i < mailLimit-1; i++ {
		if w := call(h, http.MethodPost, "/resend", map[string]string{"email": "alice@example.com"}, nil); w.Code != http.StatusNoContent {
			t.Fatalf("resend %d: want 204, got %d", i, w.Code)
		}
	}
	if w := call(h, http.MethodPost, "/reset", map[string]string{"email": "alice@example.com"}, nil); w.Code != http.StatusTooManyRequests {
		t.Errorf("one mail past the ration: want 429, got %d", w.Code)
	}
	if len(f.resets) != 0 {
		t.Errorf("want no reset mailed past the ration, got %d", len(f.resets))
	}
	h.now = func() time.Time { return time.Now().Add(mailWindow + time.Minute) }
	if w := call(h, http.MethodPost, "/reset", map[string]string{"email": "alice@example.com"}, nil); w.Code != http.StatusNoContent {
		t.Errorf("after the window: want 204, got %d", w.Code)
	}
}

// TestResetEndsSessions verifies that setting a new password logs the renter out everywhere.
func TestResetEndsSessions(t *testing.T) {
	h, f := newHandler()
	call(h, http.MethodPost, "/signup", signup, nil)
	in := call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "secret123"}, nil)
	if w := call(h, http.MethodGet, "/me", nil, in); w.Code != http.StatusOK {
		t.Fatalf("GET /me: want 200, got %d", w.Code)
	}
	f.tokens["reset-token"] = "alice@example.com"
	if w := call(h, http.MethodPost, "/password", map[string]string{"token": "reset-token", "password": "newsecret1"}, nil); w.Code != http.StatusNoContent {
		t.Fatalf("POST /password: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodGet, "/me", nil, in); w.Code != http.StatusNoContent {
		t.Errorf("GET /me with the old session: want 204, got %d", w.Code)
	}
}

// TestInvoices verifies that a renter sees their own invoices and documents, and nobody else's.
func TestInvoices(t *testing.T) {
	h, f := newHandler()
	call(h, http.MethodPost, "/signup", signup, nil)
	alice := f.renters["alice@example.com"]
	alice.StripeMethod, alice.StripeLabel = "pm_1", "Visa ending in 4242"
	f.renters[alice.Email] = alice
	in := call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "secret123"}, nil)

	if w := call(h, http.MethodGet, "/invoices", nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("GET /invoices without a login: want 401, got %d", w.Code)
	}
	w := call(h, http.MethodGet, "/invoices", nil, in)
	var got []InvoiceInfo
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || w.Code != http.StatusOK || len(got) != 1 || got[0].Number != "2027-00001" || got[0].Total != 1071 {
		t.Fatalf("GET /invoices: want the renter's one invoice, got %d %+v, %v", w.Code, got, err)
	}
	if w := call(h, http.MethodGet, "/invoices/2027-00001", nil, in); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"taxRate":1900`) || !strings.Contains(w.Body.String(), `"processing":true`) || strings.Contains(w.Body.String(), "pi_debit") {
		t.Errorf("GET /invoices/2027-00001: want the invoice with its payment under way, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodPost, "/invoices/2027-00001/quote", nil, in); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"address":"addr:acme"`) || !strings.Contains(w.Body.String(), `"siacoins":"971 SC"`) || !strings.Contains(w.Body.String(), `"received":100`) {
		t.Errorf("POST /invoices/2027-00001/quote: want the quote, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodPost, "/invoices/2027-00002/quote", nil, in); w.Code != http.StatusNotFound {
		t.Errorf("a quote for another's invoice: want 404, got %d", w.Code)
	}
	if w := call(h, http.MethodPost, "/invoices/2027-00001/checkout", nil, in); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"url":"https://checkout.example/2027-00001"`) {
		t.Errorf("POST /invoices/2027-00001/checkout: want the checkout link, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodGet, "/me", nil, in); !strings.Contains(w.Body.String(), `"methodStored":true`) || !strings.Contains(w.Body.String(), `"paymentMethod":"Visa ending in 4242"`) {
		t.Errorf("GET /me: want the stored method named, got %s", w.Body.String())
	}
	if w := call(h, http.MethodDelete, "/method", nil, in); w.Code != http.StatusNoContent {
		t.Errorf("DELETE /method: want 204, got %d", w.Code)
	}
	if w := call(h, http.MethodGet, "/me", nil, in); !strings.Contains(w.Body.String(), `"methodStored":false`) || strings.Contains(w.Body.String(), `"paymentMethod"`) {
		t.Errorf("GET /me after the removal: want no method, got %s", w.Body.String())
	}
	if w := call(h, http.MethodGet, "/invoices/2027-00002", nil, in); w.Code != http.StatusNotFound {
		t.Errorf("another renter's invoice: want 404, got %d", w.Code)
	}
	if w := call(h, http.MethodGet, "/invoices/2027-00001/pdf", nil, in); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/pdf" || !strings.HasPrefix(w.Body.String(), "%PDF") {
		t.Errorf("the PDF: want the document, got %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if w := call(h, http.MethodGet, "/invoices/2027-00002/pdf", nil, in); w.Code != http.StatusNotFound {
		t.Errorf("another renter's PDF: want 404, got %d", w.Code)
	}
}

// TestWorkgroups verifies that an active renter manages their workgroups and
// members, within the limits, and that one awaiting payment manages nothing.
func TestWorkgroups(t *testing.T) {
	h, f := newHandler()
	call(h, http.MethodPost, "/signup", signup, nil)
	in := call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "secret123"}, nil)

	if w := call(h, http.MethodGet, "/workgroups", nil, in); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("GET /workgroups: want an empty list, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodPost, "/workgroups", memberBody{}, in); w.Code != http.StatusConflict {
		t.Errorf("a renter awaiting payment: want 409, got %d (%s)", w.Code, w.Body.String())
	}

	r := f.renters["alice@example.com"]
	r.Status = stores.RenterActive
	f.renters["alice@example.com"] = r
	created := call(h, http.MethodPost, "/workgroups", memberBody{}, in)
	var wg WorkgroupInfo
	if err := json.NewDecoder(created.Body).Decode(&wg); err != nil || created.Code != http.StatusCreated || wg.Name != "acme" || len(wg.Members) != 0 {
		t.Fatalf("POST /workgroups: want the empty workgroup acme, got %d %+v, %v", created.Code, wg, err)
	}
	if w := call(h, http.MethodPost, "/workgroups", memberBody{Suffix: "Sales Team"}, in); w.Code != http.StatusBadRequest {
		t.Errorf("a bad suffix: want 400, got %d", w.Code)
	}
	if w := call(h, http.MethodPost, "/workgroups", memberBody{Suffix: "sales", Username: "bob", Password: "short"}, in); w.Code != http.StatusBadRequest {
		t.Errorf("a short member password: want 400, got %d", w.Code)
	}
	if w := call(h, http.MethodPost, "/workgroups", memberBody{Suffix: "sales", Username: "bob", Password: "pw123456"}, in); w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"members":["bob"]`) {
		t.Errorf("a second workgroup with a member: want 201, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodPost, "/workgroups", memberBody{Suffix: "more"}, in); w.Code != http.StatusConflict {
		t.Errorf("past the limit: want 409, got %d", w.Code)
	}

	base := "/workgroups/" + wg.UUID
	if w := call(h, http.MethodPost, base+"/members", memberBody{Username: "carol", Password: "pw123456"}, in); w.Code != http.StatusNoContent {
		t.Fatalf("add a member: want 204, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodPost, base+"/members", memberBody{Username: "carol", Password: "pw123456"}, in); w.Code != http.StatusConflict {
		t.Errorf("the same member again: want 409, got %d", w.Code)
	}
	if w := call(h, http.MethodPut, base+"/members/carol/password", memberBody{Password: "newpass123"}, in); w.Code != http.StatusNoContent || f.workgroups[0].members["carol"] != "newpass123" {
		t.Errorf("a new password: want 204 and the password set, got %d", w.Code)
	}
	if w := call(h, http.MethodPut, base+"/members/nobody/password", memberBody{Password: "newpass123"}, in); w.Code != http.StatusNotFound {
		t.Errorf("an unknown member: want 404, got %d", w.Code)
	}
	if w := call(h, http.MethodGet, "/workgroups", nil, in); !strings.Contains(w.Body.String(), `"members":["carol"]`) {
		t.Errorf("want carol listed, got %s", w.Body.String())
	}
	if w := call(h, http.MethodDelete, base+"/members/carol", nil, in); w.Code != http.StatusNoContent {
		t.Errorf("remove a member: want 204, got %d", w.Code)
	}

	// Nobody else's workgroup is found, logged in or not.
	other := "/workgroups/" + uuid.New().String()
	if w := call(h, http.MethodDelete, other, nil, in); w.Code != http.StatusNotFound {
		t.Errorf("another workgroup: want 404, got %d", w.Code)
	}
	if w := call(h, http.MethodDelete, base, nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("without a login: want 401, got %d", w.Code)
	}
	if w := call(h, http.MethodDelete, base, nil, in); w.Code != http.StatusNoContent || len(f.workgroups) != 1 {
		t.Errorf("remove the workgroup: want 204, got %d, %d left", w.Code, len(f.workgroups))
	}
}

// TestInternalErrors verifies that what the service cannot explain is a bare 500.
// TestPlanChange verifies the plan change and the usage of a logged-in renter.
func TestPlanChange(t *testing.T) {
	h, f := newHandler()
	call(h, http.MethodPost, "/signup", signup, nil)
	in := call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "secret123"}, nil)
	if w := call(h, http.MethodPost, "/plan", map[string]string{"plan": "large"}, in); w.Code != http.StatusConflict {
		t.Errorf("a renter awaiting payment: want 409, got %d (%s)", w.Code, w.Body.String())
	}

	r := f.renters["alice@example.com"]
	r.Status = stores.RenterActive
	f.renters["alice@example.com"] = r
	if w := call(h, http.MethodPost, "/plan", map[string]string{"plan": "large"}, in); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"plan":"large"`) {
		t.Errorf("an upgrade: want 200 with the plan, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodPost, "/plan", map[string]string{"plan": "small"}, in); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"nextPlan":"small"`) {
		t.Errorf("a downgrade: want 200 with the next plan, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodPost, "/plan", map[string]string{"plan": "gold"}, in); w.Code != http.StatusBadRequest {
		t.Errorf("an unknown plan: want 400, got %d (%s)", w.Code, w.Body.String())
	}
	if w := call(h, http.MethodGet, "/usage", nil, in); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"quota":50000000000`) {
		t.Errorf("GET /usage: want the quota, got %d (%s)", w.Code, w.Body.String())
	}
}

// TestWebhook verifies that only events signed with the secret reach the service.
func TestWebhook(t *testing.T) {
	h, f := newHandler()
	h.cfg.Stripe.WebhookSecret = "whsec_test"
	payload := []byte(`{"id":"evt_1","type":"payment_intent.succeeded","data":{"object":{"id":"pi_1","metadata":{"invoice":"2027-00001"}}}}`)
	post := func(signature string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/stripe/webhook", bytes.NewReader(payload))
		if signature != "" {
			req.Header.Set("Stripe-Signature", signature)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := post(""); w.Code != http.StatusBadRequest {
		t.Errorf("an unsigned event: want 400, got %d", w.Code)
	}
	if w := post(service.StripeSignatureHeader("whsec_other", payload, time.Now())); w.Code != http.StatusBadRequest {
		t.Errorf("an event signed with another secret: want 400, got %d", w.Code)
	}
	if w := post(service.StripeSignatureHeader("whsec_test", payload, time.Now().Add(-time.Hour))); w.Code != http.StatusBadRequest {
		t.Errorf("an old event: want 400, got %d", w.Code)
	}
	if w := post(service.StripeSignatureHeader("whsec_test", payload, time.Now())); w.Code != http.StatusNoContent || len(f.events) != 1 || f.events[0] != "payment_intent.succeeded" {
		t.Errorf("a signed event: want 204 and the event handled, got %d, %v", w.Code, f.events)
	}
}

func TestInternalErrors(t *testing.T) {
	h, f := newHandler()
	h.svc = failingService{f}
	if w := call(h, http.MethodPost, "/signup", signup, nil); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "internal error") {
		t.Errorf("want a bare 500, got %d (%s)", w.Code, w.Body.String())
	}
}

type failingService struct{ *fakeService }

func (failingService) Signup(context.Context, service.SignupRequest) (stores.Renter, error) {
	return stores.Renter{}, errors.New("the database is on fire")
}
