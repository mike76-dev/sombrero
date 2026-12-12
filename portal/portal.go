// Package portal serves the renter area of the hosted service: where a renter
// signs up, logs in and manages their subscription. It is mounted below a
// prefix of the server's choosing and sees the paths with the prefix taken off.
package portal

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/mike76-dev/sombrero/api"
	"github.com/mike76-dev/sombrero/service"
	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/core/types"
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
	Tax(country, taxID string) (rate int, note string)
	Signup(ctx context.Context, req service.SignupRequest) (stores.Renter, error)
	VerifyEmail(ctx context.Context, token string, now time.Time) (stores.Renter, error)
	ResendVerification(ctx context.Context, email string) error
	RequestPasswordReset(ctx context.Context, email string) error
	ResetPassword(ctx context.Context, token, password string) (stores.Renter, error)
	Login(email, password string) (stores.Renter, error)
	Renter(id int) (stores.Renter, error)

	Invoices(renter int) ([]stores.Invoice, error)
	InvoiceByNumber(renter int, number string) (stores.Invoice, error)
	InvoicePDF(id int) ([]byte, error)
	RequestPlanChange(ctx context.Context, r stores.Renter, plan string, now time.Time) (stores.Renter, stores.Invoice, error)
	Usage(ctx context.Context, r stores.Renter) (service.Usage, error)
	SiacoinOffered() bool
	Received(inv stores.Invoice) (int64, error)
	QuoteSiacoin(ctx context.Context, r stores.Renter, inv stores.Invoice, now time.Time) (service.SiacoinQuote, error)
	OnlineOffered() bool
	StripeCheckout(ctx context.Context, r stores.Renter, inv stores.Invoice) (string, error)
	RemoveMethod(ctx context.Context, r stores.Renter) error
	HandleStripeEvent(ctx context.Context, ev service.StripeEvent, now time.Time) error

	Workgroups(renter int) ([]stores.Workgroup, error)
	WorkgroupOf(renter int, id string) (stores.Workgroup, error)
	CreateWorkgroup(ctx context.Context, r stores.Renter, suffix, username, password string) (stores.Workgroup, error)
	RemoveWorkgroup(ctx context.Context, wg stores.Workgroup) error
	Members(wg stores.Workgroup) ([]string, error)
	AddMember(r stores.Renter, wg stores.Workgroup, username, password string) error
	RemoveMember(wg stores.Workgroup, username string) error
	SetMemberPassword(wg stores.Workgroup, username, password string) error
}

// Settings is what the renter area shows before anybody is logged in. Share is
// the name of the share the members connect to.
type Settings struct {
	Signup       bool          `json:"signup"`
	Currency     string        `json:"currency"`
	TermsVersion string        `json:"termsVersion,omitempty"`
	Terms        bool          `json:"terms"` // the terms of service are published
	Share        string        `json:"share"`
	Plans        []stores.Plan `json:"plans"`
	Siacoin      bool          `json:"siacoin"` // invoices can be paid in Siacoin
	Online       bool          `json:"online"`  // invoices can be paid online, through Stripe
}

// WorkgroupInfo is a workgroup of the renter with the names of its members.
type WorkgroupInfo struct {
	UUID    string   `json:"uuid"`
	Name    string   `json:"name"`
	Members []string `json:"members"`
}

// memberBody is the body of the calls that make or change a member.
type memberBody struct {
	Suffix   string `json:"suffix"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// Account is a renter as they see themselves.
type Account struct {
	Email          string              `json:"email"`
	EmailVerified  bool                `json:"emailVerified"`
	Handle         string              `json:"handle"`
	Status         stores.RenterStatus `json:"status"`
	StatusSince    time.Time           `json:"statusSince"`
	Plan           string              `json:"plan"`
	NextPlan       string              `json:"nextPlan,omitempty"`
	MethodStored   bool                `json:"methodStored"`            // a payment method is charged for the invoices to come
	PaymentMethod  string              `json:"paymentMethod,omitempty"` // the stored method as the renter knows it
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
		Status: r.Status, StatusSince: r.StatusSince, Plan: r.Plan, NextPlan: r.NextPlan, MethodStored: r.StripeMethod != "", PaymentMethod: r.StripeLabel, Credit: r.Credit,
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
	mails    map[string][]time.Time // when each address of origin last had mails sent

	now func() time.Time // the clock, replaceable by the tests
}

// New returns a handler for the renter area over the service.
func New(svc Service, cfg stores.ServiceConfig) *Handler {
	h := &Handler{router: httprouter.New(), svc: svc, cfg: cfg, sessions: map[string]session{}, mails: map[string][]time.Time{}, now: time.Now}
	h.router.GET("/settings", h.settingsHandler)
	h.router.GET("/terms", h.termsHandler)
	h.router.GET("/tax", h.taxHandler)
	h.router.POST("/signup", h.signupHandler)
	h.router.POST("/verify", h.verifyHandler)
	h.router.POST("/resend", h.resendHandler)
	h.router.POST("/login", h.loginHandler)
	h.router.POST("/logout", h.logoutHandler)
	h.router.POST("/reset", h.resetHandler)
	h.router.POST("/password", h.passwordHandler)
	h.router.GET("/me", h.meHandler)
	h.router.GET("/usage", h.withSession(h.usageHandler))
	h.router.POST("/plan", h.withSession(h.managing(h.planHandler)))
	h.router.GET("/invoices", h.withSession(h.invoicesHandler))
	h.router.GET("/invoices/:number", h.withSession(h.invoiceHandler))
	h.router.GET("/invoices/:number/pdf", h.withSession(h.invoicePDFHandler))
	h.router.POST("/invoices/:number/quote", h.withSession(h.quoteHandler))
	h.router.POST("/invoices/:number/checkout", h.withSession(h.checkoutHandler))
	h.router.DELETE("/method", h.withSession(h.methodHandlerDELETE))
	h.router.POST("/stripe/webhook", h.webhookHandler)
	h.router.GET("/workgroups", h.withSession(h.workgroupsHandler))
	h.router.POST("/workgroups", h.withSession(h.managing(h.createWorkgroupHandler)))
	h.router.DELETE("/workgroups/:uuid", h.withSession(h.managing(h.removeWorkgroupHandler)))
	h.router.POST("/workgroups/:uuid/members", h.withSession(h.managing(h.addMemberHandler)))
	h.router.DELETE("/workgroups/:uuid/members/:username", h.withSession(h.managing(h.removeMemberHandler)))
	h.router.PUT("/workgroups/:uuid/members/:username/password", h.withSession(h.managing(h.memberPasswordHandler)))
	return h
}

// managing answers 409 unless the subscription is one whose workgroups and
// members may be changed: a paid one, or one still within its grace period.
func (h *Handler) managing(next sessionHandle) sessionHandle {
	return func(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
		switch r.Status {
		case stores.RenterActive, stores.RenterPastDue:
			next(w, req, ps, r)
		default:
			writeError(w, "the subscription is not active", http.StatusConflict)
		}
	}
}

func (h *Handler) workgroupsHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params, r stores.Renter) {
	wgs, err := h.svc.Workgroups(r.ID)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	infos := make([]WorkgroupInfo, 0, len(wgs))
	for _, wg := range wgs {
		members, err := h.svc.Members(wg)
		if err != nil {
			h.writeServiceError(w, err)
			return
		}
		if members == nil {
			members = []string{}
		}
		infos = append(infos, WorkgroupInfo{UUID: wg.UUID.String(), Name: wg.Name, Members: members})
	}
	writeJSON(w, infos)
}

func (h *Handler) createWorkgroupHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params, r stores.Renter) {
	var body memberBody
	if !h.decode(w, req, &body) {
		return
	}
	wg, err := h.svc.CreateWorkgroup(req.Context(), r, strings.TrimSpace(body.Suffix), body.Username, body.Password)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	members, err := h.svc.Members(wg)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	if members == nil {
		members = []string{}
	}
	writeJSONStatus(w, http.StatusCreated, WorkgroupInfo{UUID: wg.UUID.String(), Name: wg.Name, Members: members})
}

// ownWorkgroup resolves the workgroup of the path for the renter, answering 404 for anybody else's.
func (h *Handler) ownWorkgroup(w http.ResponseWriter, ps httprouter.Params, r stores.Renter) (stores.Workgroup, bool) {
	wg, err := h.svc.WorkgroupOf(r.ID, ps.ByName("uuid"))
	if err != nil {
		h.writeServiceError(w, err)
		return stores.Workgroup{}, false
	}
	return wg, true
}

func (h *Handler) removeWorkgroupHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	wg, ok := h.ownWorkgroup(w, ps, r)
	if !ok {
		return
	}
	if err := h.svc.RemoveWorkgroup(req.Context(), wg); err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) addMemberHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	wg, ok := h.ownWorkgroup(w, ps, r)
	if !ok {
		return
	}
	var body memberBody
	if !h.decode(w, req, &body) {
		return
	}
	if err := h.svc.AddMember(r, wg, body.Username, body.Password); err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) removeMemberHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	wg, ok := h.ownWorkgroup(w, ps, r)
	if !ok {
		return
	}
	if err := h.svc.RemoveMember(wg, ps.ByName("username")); err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) memberPasswordHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	wg, ok := h.ownWorkgroup(w, ps, r)
	if !ok {
		return
	}
	var body memberBody
	if !h.decode(w, req, &body) {
		return
	}
	if err := h.svc.SetMemberPassword(wg, ps.ByName("username"), body.Password); err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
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
	writeJSON(w, Settings{Signup: h.cfg.Signup, Currency: h.cfg.Billing.Currency, TermsVersion: h.cfg.TermsVersion, Terms: h.cfg.Terms != "", Share: h.cfg.Share, Plans: plans, Siacoin: h.svc.SiacoinOffered(), Online: h.svc.OnlineOffered()})
}

// termsHandler serves the terms of service as the operator's HTML file has
// them, read afresh so that an edit shows without a restart.
func (h *Handler) termsHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	if h.cfg.Terms == "" {
		writeError(w, "the terms of service are not published", http.StatusNotFound)
		return
	}
	body, err := os.ReadFile(h.cfg.Terms)
	if err != nil {
		log.Printf("renter area: failed to read the terms: %v", err)
		writeError(w, "the terms of service could not be read", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body)
}

// TaxInfo is what the signup shows a visitor about the tax on the prices: the
// rate in hundredths of a percent, and the note printed on the invoice.
type TaxInfo struct {
	Rate int    `json:"rate"`
	Note string `json:"note,omitempty"`
}

// taxHandler answers GET /tax?country=XX&taxID=... for the country and whether a tax ID is given.
func (h *Handler) taxHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	q := req.URL.Query()
	rate, note := h.svc.Tax(strings.TrimSpace(q.Get("country")), strings.TrimSpace(q.Get("taxID")))
	writeJSON(w, TaxInfo{Rate: rate, Note: note})
}

func (h *Handler) signupHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var body service.SignupRequest
	if !h.decode(w, req, &body) || !h.rationMail(w, req) {
		return
	}
	r, err := h.svc.Signup(req.Context(), body)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.noteMail(req)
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
	if !h.decode(w, req, &body) || !h.rationMail(w, req) {
		return
	}
	if err := h.svc.ResendVerification(req.Context(), body.Email); err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.noteMail(req)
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
	clearSession(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) resetHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	var body struct {
		Email string `json:"email"`
	}
	if !h.decode(w, req, &body) || !h.rationMail(w, req) {
		return
	}
	if err := h.svc.RequestPasswordReset(req.Context(), body.Email); err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.noteMail(req)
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
	r, err := h.svc.ResetPassword(req.Context(), body.Token, body.Password)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	// Whoever held the old password is logged out everywhere.
	h.mu.Lock()
	for token, s := range h.sessions {
		if s.renter == r.ID {
			delete(h.sessions, token)
		}
	}
	h.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// Mails sent at a visitor's request are rationed by the address of origin, so
// that nobody floods an inbox or the mail server through the signup, the
// resend or the reset.
const (
	mailLimit  = 5
	mailWindow = 15 * time.Minute
)

// rationMail refuses a request for a mail once its address of origin has had
// its share, and reports whether the request may go on; a mail that goes out
// is then counted with noteMail.
func (h *Handler) rationMail(w http.ResponseWriter, req *http.Request) bool {
	host := api.RemoteHost(req)
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	recent := h.mails[host][:0]
	for _, t := range h.mails[host] {
		if now.Sub(t) < mailWindow {
			recent = append(recent, t)
		}
	}
	h.mails[host] = recent
	if len(recent) >= mailLimit {
		writeError(w, "too many requests; please try again later", http.StatusTooManyRequests)
		return false
	}
	return true
}

// noteMail counts a mail sent at the request's asking against its address of origin.
func (h *Handler) noteMail(req *http.Request) {
	host := api.RemoteHost(req)
	h.mu.Lock()
	h.mails[host] = append(h.mails[host], h.now())
	h.mu.Unlock()
}

// meHandler tells the page who is logged in: nobody is 204, not a failure, since the
// page asks on every load and the rate limiter counts the failures of the area.
func (h *Handler) meHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	h.withSession(func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params, r stores.Renter) {
		writeJSON(w, accountOf(r))
	}, http.StatusNoContent)(w, req, nil)
}

func (h *Handler) usageHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params, r stores.Renter) {
	u, err := h.svc.Usage(req.Context(), r)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, u)
}

// planHandler moves the renter to the plan of the body, and answers with the account as it stands then.
func (h *Handler) planHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params, r stores.Renter) {
	var body struct {
		Plan string `json:"plan"`
	}
	if !h.decode(w, req, &body) {
		return
	}
	r, _, err := h.svc.RequestPlanChange(req.Context(), r, strings.TrimSpace(body.Plan), h.now())
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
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
	Received      int64                `json:"received"`   // paid so far in Siacoin on an invoice still open
	Processing    bool                 `json:"processing"` // an online payment awaits the bank's confirmation
}

func invoiceInfo(inv stores.Invoice, received int64) InvoiceInfo {
	return InvoiceInfo{
		Number: inv.Number, PeriodStart: inv.PeriodStart, PeriodEnd: inv.PeriodEnd, PlanName: inv.PlanName,
		Currency: inv.Currency, Net: inv.Net, TaxRate: inv.TaxRate, Tax: inv.Tax, CreditApplied: inv.CreditApplied, Total: inv.Total,
		TaxNote: inv.TaxNote, Status: inv.Status, IssuedAt: inv.IssuedAt, DueAt: inv.DueAt, PaidAt: inv.PaidAt, Received: received,
		Processing: inv.Pending != "" && (inv.Status == stores.InvoiceOpen || inv.Status == stores.InvoiceOverdue),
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
		received, err := h.received(inv)
		if err != nil {
			h.writeServiceError(w, err)
			return
		}
		infos = append(infos, invoiceInfo(inv, received))
	}
	writeJSON(w, infos)
}

func (h *Handler) invoiceHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	inv, err := h.svc.InvoiceByNumber(r.ID, ps.ByName("number"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	received, err := h.received(inv)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, invoiceInfo(inv, received))
}

// received is what an invoice still open has been paid so far; a settled one shows nothing.
func (h *Handler) received(inv stores.Invoice) (int64, error) {
	if inv.Status != stores.InvoiceOpen && inv.Status != stores.InvoiceOverdue {
		return 0, nil
	}
	return h.svc.Received(inv)
}

// QuoteInfo is a Siacoin quote with the amount spelled out for the page.
type QuoteInfo struct {
	service.SiacoinQuote
	Siacoins string `json:"siacoins"`
}

// quoteHandler answers POST /invoices/:number/quote with the siacoins to pay for the rest of the invoice.
func (h *Handler) quoteHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	inv, err := h.svc.InvoiceByNumber(r.ID, ps.ByName("number"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	q, err := h.svc.QuoteSiacoin(req.Context(), r, inv, h.now())
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, QuoteInfo{SiacoinQuote: q, Siacoins: siacoins(q.Hastings)})
}

// checkoutHandler answers POST /invoices/:number/checkout with where the renter pays online.
func (h *Handler) checkoutHandler(w http.ResponseWriter, req *http.Request, ps httprouter.Params, r stores.Renter) {
	inv, err := h.svc.InvoiceByNumber(r.ID, ps.ByName("number"))
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	link, err := h.svc.StripeCheckout(req.Context(), r, inv)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, struct {
		URL string `json:"url"`
	}{link})
}

func (h *Handler) methodHandlerDELETE(w http.ResponseWriter, req *http.Request, _ httprouter.Params, r stores.Renter) {
	if err := h.svc.RemoveMethod(req.Context(), r); err != nil {
		h.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// maxEvent bounds a webhook event, which carries one Stripe object.
const maxEvent = 256 << 10

// webhookHandler takes the events Stripe posts, after checking their signature.
func (h *Handler) webhookHandler(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	if !h.svc.OnlineOffered() {
		writeError(w, "online payments are not offered", http.StatusNotFound)
		return
	}
	payload, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxEvent))
	if err != nil {
		writeError(w, "the event is too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err := service.VerifyStripeSignature(req.Header.Get("Stripe-Signature"), payload, h.cfg.Stripe.WebhookSecret, h.now()); err != nil {
		log.Printf("renter area: a webhook event was refused: %v", err)
		writeError(w, "bad signature", http.StatusBadRequest)
		return
	}
	var ev service.StripeEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		writeError(w, "malformed event", http.StatusBadRequest)
		return
	}
	if err := h.svc.HandleStripeEvent(req.Context(), ev, h.now()); err != nil {
		// Stripe retries an event not answered with success, which is what a passing failure needs.
		log.Printf("renter area: the event %s (%s) failed: %v", ev.ID, ev.Type, err)
		writeError(w, "the event could not be handled", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// siacoins spells hastings out in whole siacoins with up to six decimals, rounded
// up, so that a payer who types the number does not fall short.
func siacoins(h types.Currency) string {
	micro := new(big.Int).Div(h.Big(), big.NewInt(1e18))
	if new(big.Int).Mod(h.Big(), big.NewInt(1e18)).Sign() > 0 {
		micro.Add(micro, big.NewInt(1))
	}
	whole, frac := new(big.Int).DivMod(micro, big.NewInt(1e6), new(big.Int))
	s := whole.String()
	if frac.Sign() > 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%06d", frac.Int64()), "0")
	}
	return s + " SC"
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

// withSession answers 401, or the status given instead, where the request carries
// no live session, and takes the browser's cookie away so that it stops asking.
func (h *Handler) withSession(next sessionHandle, missing ...int) httprouter.Handle {
	status := http.StatusUnauthorized
	if len(missing) > 0 {
		status = missing[0]
	}
	return func(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
		id, ok := h.authenticate(req)
		if ok {
			r, err := h.svc.Renter(id)
			if err == nil {
				next(w, req, ps, r)
				return
			} else if !errors.Is(err, stores.ErrNotFound) {
				h.writeServiceError(w, err)
				return
			}
		}
		if _, err := req.Cookie(sessionCookie); err == nil {
			clearSession(w)
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
		} else {
			writeError(w, "not logged in", status)
		}
	}
}

// clearSession takes the session cookie away from the browser.
func clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/renter", MaxAge: -1, HttpOnly: true})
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
	case errors.As(err, &ve), errors.Is(err, stores.ErrInvalidHandle), errors.Is(err, service.ErrInvalidSuffix):
		writeError(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, stores.ErrRenterLogin):
		writeError(w, err.Error(), http.StatusUnauthorized)
	case errors.Is(err, service.ErrSignupClosed):
		writeError(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, stores.ErrNotFound), errors.Is(err, stores.ErrAccountNotFound):
		writeError(w, "not found", http.StatusNotFound)
	case errors.Is(err, service.ErrHandleTaken), errors.Is(err, service.ErrSignupTaken), errors.Is(err, stores.ErrRenterExists),
		errors.Is(err, service.ErrWorkgroupLimit), errors.Is(err, service.ErrMemberLimit),
		errors.Is(err, service.ErrPlanTooSmall), errors.Is(err, service.ErrPlanChangeFixed),
		errors.Is(err, stores.ErrWorkgroupExists), errors.Is(err, stores.ErrAccountExists):
		writeError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, service.ErrSiacoinOff), errors.Is(err, service.ErrOnlineOff):
		writeError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, service.ErrStripe):
		log.Printf("renter area: %v", err)
		writeError(w, "the payment service did not answer; please try again later", http.StatusBadGateway)
	case errors.Is(err, service.ErrRateStale):
		writeError(w, err.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, service.ErrIndexd), errors.Is(err, service.ErrShareUnavailable), errors.Is(err, service.ErrWalletd):
		log.Printf("renter area: %v", err)
		writeError(w, "the storage service did not answer; please try again later", http.StatusBadGateway)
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
