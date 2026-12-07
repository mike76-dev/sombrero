package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/service"
	"github.com/mike76-dev/sombrero/stores"
)

// fakeService keeps renters in memory and hands out predictable tokens.
type fakeService struct {
	closed   bool
	renters  map[string]stores.Renter // by e-mail
	tokens   map[string]string        // token to e-mail
	resent   []string
	resets   []string
	password map[string]string
}

func newFakeService() *fakeService {
	return &fakeService{renters: map[string]stores.Renter{}, tokens: map[string]string{}, password: map[string]string{}}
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

func (f *fakeService) ResetPassword(_ context.Context, token, password string) error {
	if len(password) < 8 {
		return service.ValidationError("the password needs at least 8 characters")
	}
	email, ok := f.tokens[token]
	if !ok {
		return stores.ErrNotFound
	}
	delete(f.tokens, token)
	f.password[email] = password
	return nil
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
	{ID: 1, Number: "2027-00001", Renter: 1, PlanName: "Small", Currency: "EUR", Net: 900, TaxRate: 1900, Tax: 171, Total: 1071, Status: stores.InvoiceOpen},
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

func (f *fakeService) InvoicePDF(id int) ([]byte, error) {
	return []byte("%PDF-1.4 fake"), nil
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
	if !got.Signup || got.Currency != "EUR" || got.TermsVersion != "2027-01" || len(got.Plans) != 1 || got.Plans[0].Key != "small" {
		t.Errorf("want the settings with the plan, got %+v", got)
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

	if w := call(h, http.MethodGet, "/me", nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("GET /me before a login: want 401, got %d", w.Code)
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
	if w := call(h, http.MethodGet, "/me", nil, in); w.Code != http.StatusUnauthorized {
		t.Errorf("GET /me after the lifetime: want 401, got %d", w.Code)
	}
	h.now = time.Now

	in = call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "secret123"}, nil)
	if w := call(h, http.MethodPost, "/logout", nil, in); w.Code != http.StatusNoContent {
		t.Errorf("logout: want 204, got %d", w.Code)
	}
	if w := call(h, http.MethodGet, "/me", nil, in); w.Code != http.StatusUnauthorized {
		t.Errorf("GET /me after the logout: want 401, got %d", w.Code)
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

// TestInvoices verifies that a renter sees their own invoices and documents, and nobody else's.
func TestInvoices(t *testing.T) {
	h, _ := newHandler()
	call(h, http.MethodPost, "/signup", signup, nil)
	in := call(h, http.MethodPost, "/login", map[string]string{"email": "alice@example.com", "password": "secret123"}, nil)

	if w := call(h, http.MethodGet, "/invoices", nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("GET /invoices without a login: want 401, got %d", w.Code)
	}
	w := call(h, http.MethodGet, "/invoices", nil, in)
	var got []InvoiceInfo
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || w.Code != http.StatusOK || len(got) != 1 || got[0].Number != "2027-00001" || got[0].Total != 1071 {
		t.Fatalf("GET /invoices: want the renter's one invoice, got %d %+v, %v", w.Code, got, err)
	}
	if w := call(h, http.MethodGet, "/invoices/2027-00001", nil, in); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"taxRate":1900`) {
		t.Errorf("GET /invoices/2027-00001: want the invoice, got %d (%s)", w.Code, w.Body.String())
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

// TestInternalErrors verifies that what the service cannot explain is a bare 500.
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
