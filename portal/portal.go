// Package portal serves the renter area of the hosted service: where a renter
// signs up, logs in and manages their subscription. It is mounted below a
// prefix of the server's choosing and sees the paths with the prefix taken off.
package portal

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/mike76-dev/sombrero/service"
	"github.com/mike76-dev/sombrero/stores"
)

const (
	// sessionCookie carries the session token between the calls.
	sessionCookie = "sombrero_renter"

	// sessionLifetime is how long a login is good for.
	sessionLifetime = 7 * 24 * time.Hour

	// maxBody bounds a request body, which holds a form of short fields.
	maxBody = 16 << 10
)

// Service is the part of the hosted service the renter area works through.
type Service interface {
	Plans() ([]stores.Plan, error)
	Signup(ctx context.Context, req service.SignupRequest) (stores.Renter, error)
	VerifyEmail(ctx context.Context, token string, now time.Time) (stores.Renter, error)
	ResendVerification(ctx context.Context, email string) error
	RequestPasswordReset(ctx context.Context, email string) error
	ResetPassword(ctx context.Context, token, password string) error
	Login(email, password string) (stores.Renter, error)
	Renter(id int) (stores.Renter, error)

	Invoices(renter int) ([]stores.Invoice, error)
	InvoiceByNumber(renter int, number string) (stores.Invoice, error)
	InvoicePDF(id int) ([]byte, error)
}

// Settings is what the renter area shows before anybody is logged in.
type Settings struct {
	Signup       bool          `json:"signup"`
	Currency     string        `json:"currency"`
	TermsVersion string        `json:"termsVersion,omitempty"`
	Plans        []stores.Plan `json:"plans"`
}

// Account is a renter as they see themselves.
type Account struct {
	Email          string              `json:"email"`
	EmailVerified  bool                `json:"emailVerified"`
	Handle         string              `json:"handle"`
	Status         stores.RenterStatus `json:"status"`
	StatusSince    time.Time           `json:"statusSince"`
	Plan           string              `json:"plan"`
	Credit         int64               `json:"credit"`
	BillingName    string              `json:"billingName"`
	BillingAddress string              `json:"billingAddress"`
	Country        string              `json:"country"`
	TaxID          string              `json:"taxID,omitempty"`
	TermsVersion   string              `json:"termsVersion,omitempty"`
	CreatedAt      time.Time           `json:"createdAt"`
}

func accountOf(r stores.Renter) Account {
	return Account{
		Email: r.Email, EmailVerified: !r.EmailVerifiedAt.IsZero(), Handle: r.Handle,
		Status: r.Status, StatusSince: r.StatusSince, Plan: r.Plan, Credit: r.Credit,
		BillingName: r.BillingName, BillingAddress: r.BillingAddress, Country: r.Country, TaxID: r.TaxID,
		TermsVersion: r.TermsVersion, CreatedAt: r.CreatedAt,
	}
}

// session is a login that has not expired yet.
type session struct {
	renter  int
	expires time.Time
}

// Handler serves the renter area's API.
type Handler struct {
	router *httprouter.Router
	svc    Service
	cfg    stores.ServiceConfig

	mu       sync.Mutex
	sessions map[string]session

	now func() time.Time // the clock, replaceable by the tests
}

// New returns a handler for the renter area over the service.
func New(svc Service, cfg stores.ServiceConfig) *Handler {
	h := &Handler{router: httprouter.New(), svc: svc, cfg: cfg, sessions: map[string]session{}, now: time.Now}
	h.router.GET("/settings", h.settingsHandler)
	h.router.POST("/signup", h.signupHandler)
	h.router.POST("/verify", h.verifyHandler)
	h.router.POST("/resend", h.resendHandler)
	h.router.POST("/login", h.loginHandler)
	h.router.POST("/logout", h.logoutHandler)
	h.router.POST("/reset", h.resetHandler)
	h.router.POST("/password", h.passwordHandler)
	h.router.GET("/me", h.withSession(h.meHandler))
	h.router.GET("/invoices", h.withSession(h.invoicesHandler))
	h.router.GET("/invoices/:number", h.withSession(h.invoiceHandler))
	h.router.GET("/invoices/:number/pdf", h.withSession(h.invoicePDFHandler))
	return h
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	h.router.ServeHTTP(w, req)
}

func (h *Handler) settingsHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	plans, err := h.svc.Plans()
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	if plans == nil {
		plans = []stores.Plan{}
	}
	writeJSON(w, Settings{Signup: h.cfg.Signup, Currency: h.cfg.Billing.Currency, TermsVersion: h.cfg.TermsVersion, Plans: plans})
}

func (h *Handler) signupHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var body service.SignupRequest
	if !h.decode(w, req, &body) {
		return
	}
	r, err := h.svc.Signup(req.Context(), body)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, accountOf(r))
}

func (h *Handler) verifyHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var body struct {
		Token string `json:"token"`
	}
	if !h.decode(w, req, &body) {
		return
	}
	r, err := h.svc.VerifyEmail(req.Context(), body.Token, h.now())
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.setSession(w, req, r)
	writeJSON(w, accountOf(r))
}

func (h *Handler) resendHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var body struct {
		Email string `json:"email"`
	}
	if !h.decode(w, req, &body) {
		return
	}
	if err := h.svc.ResendVerification(req.Context(), body.Email); err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// loginHandler answers every bad credential the same, so that it gives nothing away.
func (h *Handler) loginHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !h.decode(w, req, &body) {
		return
	}
	r, err := h.svc.Login(body.Email, body.Password)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.setSession(w, req, r)
	writeJSON(w, accountOf(r))
}

func (h *Handler) logoutHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	if c, err := req.Cookie(sessionCookie); err == nil {
		h.mu.Lock()
		delete(h.sessions, c.Value)
		h.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/renter", MaxAge: -1, HttpOnly: true})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) resetHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var body struct {
		Email string `json:"email"`
	}
	if !h.decode(w, req, &body) {
		return
	}
	if err := h.svc.RequestPasswordReset(req.Context(), body.Email); err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) passwordHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var body struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if !h.decode(w, req, &body) {
		return
	}
	if err := h.svc.ResetPassword(req.Context(), body.Token, body.Password); err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) meHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params, r stores.Renter) {
	writeJSON(w, accountOf(r))
}

// InvoiceInfo is an invoice as the renter sees it: the amounts and dates, not the bookkeeping.
type InvoiceInfo struct {
	Number        string               `json:"number"`
	PeriodStart   time.Time            `json:"periodStart"`
	PeriodEnd     time.Time            `json:"periodEnd"`
	PlanName      string               `json:"planName"`
	Currency      string               `json:"currency"`
	Net           int64                `json:"net"`
	TaxRate       int                  `json:"taxRate"`
	Tax           int64                `json:"tax"`
	CreditApplied int64                `json:"creditApplied"`
	Total         int64                `json:"total"`
	TaxNote       string               `json:"taxNote,omitempty"`
	Status        stores.InvoiceStatus `json:"status"`
	IssuedAt      time.Time            `json:"issuedAt"`
	DueAt         time.Time            `json:"dueAt"`
	PaidAt        time.Time            `json:"paidAt,omitzero"`
}

func invoiceInfo(inv stores.Invoice) InvoiceInfo {
	return InvoiceInfo{
		Number: inv.Number, PeriodStart: inv.PeriodStart, PeriodEnd: inv.PeriodEnd, PlanName: inv.PlanName,
		Currency: inv.Currency, Net: inv.Net, TaxRate: inv.TaxRate, Tax: inv.Tax, CreditApplied: inv.CreditApplied, Total: inv.Total,
		TaxNote: inv.TaxNote, Status: inv.Status, IssuedAt: inv.IssuedAt, DueAt: inv.DueAt, PaidAt: inv.PaidAt,
	}
}

func (h *Handler) invoicesHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params, r stores.Renter) {
	invoices, err := h.svc.Invoices(r.ID)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	infos := make([]InvoiceInfo, 0, len(invoices))
	for _, inv := range invoices {
		infos = append(infos, invoiceInfo(inv))
	}
	writeJSON(w, infos)
}

func (h *Handler) invoiceHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	inv, err := h.svc.InvoiceByNumber(r.ID, ps.ByName("number"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, invoiceInfo(inv))
}

func (h *Handler) invoicePDFHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	inv, err := h.svc.InvoiceByNumber(r.ID, ps.ByName("number"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	pdf, err := h.svc.InvoicePDF(inv.ID)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `inline; filename="invoice-`+inv.Number+`.pdf"`)
	w.Write(pdf)
}

// sessionHandle is a handler of a logged-in renter, given the renter as the store has them now.
type sessionHandle func(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter)

// withSession answers 401 where the request carries no live session.
func (h *Handler) withSession(next sessionHandle) httprouter.Handle {
	return func(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
		id, ok := h.authenticate(req)
		if !ok {
			writeError(w, "not logged in", http.StatusUnauthorized)
			return
		}
		r, err := h.svc.Renter(id)
		if errors.Is(err, stores.ErrNotFound) {
			writeError(w, "not logged in", http.StatusUnauthorized)
			return
		} else if err != nil {
			h.writeServiceError(w, err)
			return
		}
		next(w, req, ps, r)
	}
}

// setSession starts a session for the renter and hands the browser its cookie.
func (h *Handler) setSession(w http.ResponseWriter, req *http.Request, r stores.Renter) {
	now := h.now()
	token := rand.Text()
	h.mu.Lock()
	for t, s := range h.sessions {
		if !now.Before(s.expires) {
			delete(h.sessions, t)
		}
	}
	h.sessions[token] = session{renter: r.ID, expires: now.Add(sessionLifetime)}
	h.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/renter",
		MaxAge:   int(sessionLifetime / time.Second),
		HttpOnly: true,
		Secure:   req.TLS != nil || req.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteStrictMode,
	})
}

// authenticate returns the renter the request's cookie names, if the session is still good.
func (h *Handler) authenticate(req *http.Request) (int, bool) {
	c, err := req.Cookie(sessionCookie)
	if err != nil {
		return 0, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[c.Value]
	if !ok || !h.now().Before(s.expires) {
		delete(h.sessions, c.Value)
		return 0, false
	}
	return s.renter, true
}

// decode reads the JSON body into v, answering 400 where it cannot.
func (h *Handler) decode(w http.ResponseWriter, req *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxBody)).Decode(v); err != nil {
		writeError(w, "malformed request", http.StatusBadRequest)
		return false
	}
	return true
}

// writeServiceError answers with what the service said where that is for the
// renter to hear, and with a bare internal error otherwise.
func (h *Handler) writeServiceError(w http.ResponseWriter, err error) {
	var ve service.ValidationError
	switch {
	case errors.As(err, &ve), errors.Is(err, stores.ErrInvalidHandle):
		writeError(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, stores.ErrRenterLogin):
		writeError(w, err.Error(), http.StatusUnauthorized)
	case errors.Is(err, service.ErrSignupClosed):
		writeError(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, stores.ErrNotFound):
		writeError(w, "not found", http.StatusNotFound)
	case errors.Is(err, service.ErrHandleTaken), errors.Is(err, stores.ErrRenterExists):
		writeError(w, err.Error(), http.StatusConflict)
	default:
		log.Printf("renter area: %v", err)
		writeError(w, "internal error", http.StatusInternalServerError)
	}
}

func writeJSON(w http.ResponseWriter, obj any) {
	writeJSONStatus(w, http.StatusOK, obj)
}

func writeJSONStatus(w http.ResponseWriter, code int, obj any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(obj); err != nil {
		log.Printf("renter area: failed to encode the response: %v", err)
	}
}

// writeError writes an error message to the response body, as the API does.
func writeError(w http.ResponseWriter, message string, code int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(message)
}
