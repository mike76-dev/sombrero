package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/mike76-dev/sombrero/client"
	"github.com/mike76-dev/sombrero/service"
	"github.com/mike76-dev/sombrero/stores"
)

// Renting is the part of a store that keeps renters, plans and invoices. Only
// the database-backed store has it.
type Renting interface {
	Plan(key string) (stores.Plan, error)
	Plans() ([]stores.Plan, error)
	CreateRenter(r stores.Renter, password string) (stores.Renter, error)
	Renter(id int) (stores.Renter, error)
	Renters() ([]stores.Renter, error)
	UpdateRenter(r stores.Renter) error
	SetRenterStatus(id int, status stores.RenterStatus) error
	RenterWorkgroups(renter int) ([]stores.Workgroup, error)
	RenterMemberCount(id int) (int, error)
	AddCredit(id int, amount int64) error
	Invoices(renter int) ([]stores.Invoice, error)
	Invoice(id int) (stores.Invoice, error)
	InvoicePDF(id int) ([]byte, error)
}

// RenterService provisions renters at the indexer, plans as quotas and workgroups
// and members within them, and keeps their invoices. The service package implements it.
type RenterService interface {
	SavePlan(ctx context.Context, plan stores.Plan) error
	ChangePlan(ctx context.Context, r stores.Renter, plan string) (stores.Renter, error)
	CreateWorkgroup(ctx context.Context, r stores.Renter, suffix, username, password string) (stores.Workgroup, error)
	AddMember(r stores.Renter, wg stores.Workgroup, username, password string) error
	RemoveWorkgroup(ctx context.Context, wg stores.Workgroup) error
	SetRenterStatus(ctx context.Context, r stores.Renter, status stores.RenterStatus) error
	CloseRenter(ctx context.Context, r stores.Renter) error

	IssueNextInvoice(ctx context.Context, r stores.Renter, now time.Time) (stores.Invoice, error)
	PayInvoice(ctx context.Context, id int, via stores.PaymentMethod, reference string, now time.Time) (stores.Invoice, error)
	VoidInvoice(ctx context.Context, id int, now time.Time) error
	ExportInvoices(w io.Writer, from, to time.Time) error
	ExportLedger(w io.Writer, from, to time.Time) error
	Received(inv stores.Invoice) (int64, error)
}

// shareClients is the part of the running server that hands out the client a
// workgroup reaches a share through; only the real server has it.
type shareClients interface {
	ShareClient(share stores.Share, workgroup string) (client.Client, uint64, error)
}

// ServiceSettings is what the web UI has to know about the hosted service.
type ServiceSettings struct {
	Currency string `json:"currency"`
	Share    string `json:"share"`
}

// RenterSummary is one entry of GET /renters: the renter with what they hold and owe.
type RenterSummary struct {
	stores.Renter
	Workgroups int   `json:"workgroups"`
	Members    int   `json:"members"`
	Open       int64 `json:"open"`
}

// RenterWorkgroup is a renter's workgroup with its members and, where the
// connection answered, what it stores.
type RenterWorkgroup struct {
	stores.Workgroup
	Members []string          `json:"members"`
	Storage *WorkgroupStorage `json:"storage,omitempty"`
}

// WorkgroupStorage is what a workgroup's account at the indexer holds and has left.
type WorkgroupStorage struct {
	Used      uint64 `json:"used"`
	Remaining uint64 `json:"remaining"`
}

// RenterDetail is the response type of GET /renter/:id.
type RenterDetail struct {
	stores.Renter
	PlanDetails stores.Plan       `json:"planDetails"`
	Workgroups  []RenterWorkgroup `json:"workgroups"`
	Invoices    []stores.Invoice  `json:"invoices"`
}

// planKeyPattern is what a plan key, and so an indexd quota key, may be, and
// countryPattern what a country code is.
var (
	planKeyPattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	countryPattern = regexp.MustCompile(`^[A-Z]{2}$`)
)

// SetService gives the API the service that provisions renters.
func (api *API) SetService(svc RenterService) {
	api.service = svc
}

// renting is the store's renter side, or a refusal written for a server that
// does not run the service.
func (api *API) renting(w http.ResponseWriter) (Renting, bool) {
	rs, ok := api.store.(Renting)
	if !ok || api.service == nil {
		writeError(w, "the service is not enabled", http.StatusBadRequest)
		return nil, false
	}
	return rs, true
}

// writeServiceError maps what the store and the service refuse to a status.
func writeServiceError(w http.ResponseWriter, err error) {
	var ve service.ValidationError
	switch {
	case errors.Is(err, stores.ErrInvalidHandle), errors.Is(err, service.ErrInvalidSuffix), errors.As(err, &ve):
		writeError(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, stores.ErrRenterExists), errors.Is(err, stores.ErrWorkgroupExists), errors.Is(err, stores.ErrAccountExists),
		errors.Is(err, service.ErrWorkgroupLimit), errors.Is(err, service.ErrMemberLimit), errors.Is(err, service.ErrPlanTooSmall),
		errors.Is(err, service.ErrShareUnavailable), errors.Is(err, service.ErrRenterClosed),
		errors.Is(err, stores.ErrInvoiceState), errors.Is(err, stores.ErrInsufficientCredit):
		writeError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, service.ErrNotFound):
		writeError(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, stores.ErrNotFound):
		writeError(w, "not found", http.StatusNotFound)
	case errors.Is(err, service.ErrIndexd):
		// The operator reads this, and the indexer's own words say what to fix.
		writeError(w, err.Error(), http.StatusBadGateway)
	default:
		log.Printf("service: %v", err)
		writeError(w, "internal error", http.StatusInternalServerError)
	}
}

// plansHandlerGET handles the GET /plans calls.
func (api *API) plansHandlerGET(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	plans, err := rs.Plans()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if plans == nil {
		plans = []stores.Plan{}
	}
	writeJSON(w, plans)
}

// planHandlerPUT handles the PUT /plan/:key calls, which create or change a plan
// and write it to the indexer as a quota.
func (api *API) planHandlerPUT(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	if _, ok := api.renting(w); !ok {
		return
	}
	var plan stores.Plan
	if err := json.NewDecoder(req.Body).Decode(&plan); err != nil {
		writeError(w, "invalid plan structure", http.StatusBadRequest)
		return
	}
	plan.Key = strings.ToLower(ps.ByName("key"))
	plan.Name = strings.TrimSpace(plan.Name)
	switch {
	case !planKeyPattern.MatchString(plan.Key):
		writeError(w, "a plan key is 1 to 32 lower-case letters, digits and hyphens", http.StatusBadRequest)
	case plan.Name == "":
		writeError(w, "the plan needs a name", http.StatusBadRequest)
	case plan.QuotaBytes <= 0:
		writeError(w, "the plan needs a quota above zero", http.StatusBadRequest)
	case plan.Price <= 0:
		writeError(w, "the plan needs a price above zero", http.StatusBadRequest)
	case plan.MaxMembers < 1 || plan.MaxWorkgroups < 1:
		writeError(w, "the plan has to allow at least one workgroup and one member", http.StatusBadRequest)
	default:
		if err := api.service.SavePlan(req.Context(), plan); err != nil {
			writeServiceError(w, err)
			return
		}
		writeJSON(w, plan)
	}
}

// rentersHandlerGET handles the GET /renters calls.
func (api *API) rentersHandlerGET(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	renters, err := rs.Renters()
	if err != nil {
		writeServiceError(w, err)
		return
	}
	summaries := make([]RenterSummary, 0, len(renters))
	for _, r := range renters {
		s := RenterSummary{Renter: r}
		wgs, err := rs.RenterWorkgroups(r.ID)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		s.Workgroups = len(wgs)
		if s.Members, err = rs.RenterMemberCount(r.ID); err != nil {
			writeServiceError(w, err)
			return
		}
		invoices, err := rs.Invoices(r.ID)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		if s.Open, err = openAmount(api.service, invoices); err != nil {
			writeServiceError(w, err)
			return
		}
		summaries = append(summaries, s)
	}
	writeJSON(w, summaries)
}

// openAmount is what the renter still owes on the invoices, what was paid
// towards them in Siacoin taken off.
func openAmount(svc RenterService, invoices []stores.Invoice) (open int64, err error) {
	for _, inv := range invoices {
		if inv.Status != stores.InvoiceOpen && inv.Status != stores.InvoiceOverdue {
			continue
		}
		received, err := svc.Received(inv)
		if err != nil {
			return 0, err
		}
		open += inv.Total - received
	}
	return open, nil
}

// renterRequest is the body of POST /renter and PUT /renter/:id. The password
// is only taken on creation, for a renter the operator sets up by hand.
type renterRequest struct {
	Email          string `json:"email"`
	Handle         string `json:"handle"`
	Plan           string `json:"plan"`
	BillingName    string `json:"billingName"`
	BillingAddress string `json:"billingAddress"`
	Country        string `json:"country"`
	TaxID          string `json:"taxID"`
	Notes          string `json:"notes"`
	Password       string `json:"password,omitempty"`
}

// apply copies the request onto the renter, checking what the store would only
// refuse with a database error.
func (b renterRequest) apply(r *stores.Renter) (msg string) {
	r.Email = stores.NormalizeEmail(b.Email)
	r.BillingName = strings.TrimSpace(b.BillingName)
	r.BillingAddress = strings.TrimSpace(b.BillingAddress)
	r.Country = strings.ToUpper(strings.TrimSpace(b.Country))
	r.TaxID = strings.TrimSpace(b.TaxID)
	r.Notes = strings.TrimSpace(b.Notes)
	switch {
	case !strings.Contains(r.Email, "@"):
		return "the renter needs an e-mail address"
	case r.Country != "" && !countryPattern.MatchString(r.Country):
		return "the country is a two-letter ISO 3166-1 code"
	}
	return ""
}

// renterHandlerPOST handles the POST /renter calls, which create a pending renter.
func (api *API) renterHandlerPOST(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	var body renterRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeError(w, "invalid renter structure", http.StatusBadRequest)
		return
	}
	r := stores.Renter{Handle: strings.TrimSpace(body.Handle), Plan: body.Plan}
	if msg := body.apply(&r); msg != "" {
		writeError(w, msg, http.StatusBadRequest)
		return
	}
	if _, err := rs.Plan(r.Plan); errors.Is(err, stores.ErrNotFound) {
		writeError(w, "no such plan", http.StatusBadRequest)
		return
	} else if err != nil {
		writeServiceError(w, err)
		return
	}
	r, err := rs.CreateRenter(r, body.Password)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, r)
}

// resolveRenter looks a renter up by the ID in the path.
func (api *API) resolveRenter(w http.ResponseWriter, rs Renting, param string) (stores.Renter, bool) {
	id, err := strconv.Atoi(param)
	if err != nil || id <= 0 {
		writeError(w, "invalid renter ID", http.StatusBadRequest)
		return stores.Renter{}, false
	}
	r, err := rs.Renter(id)
	if errors.Is(err, stores.ErrNotFound) {
		writeError(w, "renter not found", http.StatusNotFound)
		return stores.Renter{}, false
	} else if err != nil {
		writeServiceError(w, err)
		return stores.Renter{}, false
	}
	return r, true
}

// renterHandlerGET handles the GET /renter/:id calls.
func (api *API) renterHandlerGET(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	r, ok := api.resolveRenter(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	detail := RenterDetail{Renter: r, Workgroups: []RenterWorkgroup{}, Invoices: []stores.Invoice{}}
	plan, err := rs.Plan(r.Plan)
	if err != nil && !errors.Is(err, stores.ErrNotFound) {
		writeServiceError(w, err)
		return
	}
	detail.PlanDetails = plan
	wgs, err := rs.RenterWorkgroups(r.ID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	share, err := api.store.GetShare(api.cfg.Service.Share)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	for _, wg := range wgs {
		rw := RenterWorkgroup{Workgroup: wg, Members: []string{}}
		accs, err := api.store.FindAccounts(wg.UUID.String())
		if err != nil {
			writeServiceError(w, err)
			return
		}
		for _, acc := range accs {
			rw.Members = append(rw.Members, acc.Username)
		}
		rw.Storage = api.workgroupStorage(req.Context(), share, wg)
		detail.Workgroups = append(detail.Workgroups, rw)
	}
	if detail.Invoices, err = rs.Invoices(r.ID); err != nil {
		writeServiceError(w, err)
		return
	}
	if detail.Invoices == nil {
		detail.Invoices = []stores.Invoice{}
	}
	writeJSON(w, detail)
}

// workgroupStorage asks the workgroup's connection to the share what it holds,
// or returns nil where there is no answer: the detail is complete without it.
func (api *API) workgroupStorage(ctx context.Context, share stores.Share, wg stores.Workgroup) *WorkgroupStorage {
	srv, ok := api.server.(shareClients)
	if !ok || share.Name == "" {
		return nil
	}
	c, _, err := srv.ShareClient(share, wg.UUID.String())
	if err != nil {
		log.Printf("failed to reach the connection of %s: %v", wg.Name, err)
		return nil
	}
	info, err := c.Storage(ctx)
	if err != nil {
		log.Printf("failed to read the storage of %s: %v", wg.Name, err)
		return nil
	}
	return &WorkgroupStorage{Used: info.UsedStorage, Remaining: info.RemainingStorage}
}

// renterHandlerPUT handles the PUT /renter/:id calls, which change the renter's
// details and, where the plan differs, move them to it.
func (api *API) renterHandlerPUT(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	r, ok := api.resolveRenter(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	var body renterRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeError(w, "invalid renter structure", http.StatusBadRequest)
		return
	}
	if msg := body.apply(&r); msg != "" {
		writeError(w, msg, http.StatusBadRequest)
		return
	}
	var err error
	if body.Plan != "" && body.Plan != r.Plan {
		r, err = api.service.ChangePlan(req.Context(), r, body.Plan)
	} else {
		err = rs.UpdateRenter(r)
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, r)
}

// renterStatusHandlerPUT handles the PUT /renter/:id/status calls. Closing goes
// through the service, which deletes the renter's accounts at the indexer first.
func (api *API) renterStatusHandlerPUT(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	r, ok := api.resolveRenter(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	var body struct {
		Status stores.RenterStatus `json:"status"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeError(w, "invalid status structure", http.StatusBadRequest)
		return
	}
	switch body.Status {
	case stores.RenterActive, stores.RenterPastDue, stores.RenterRestricted, stores.RenterSuspended, stores.RenterClosed:
	default:
		writeError(w, "the status is one of active, past_due, restricted, suspended and closed", http.StatusBadRequest)
		return
	}
	if r.Status == stores.RenterClosed {
		writeError(w, "a closed renter cannot be reopened", http.StatusConflict)
		return
	}
	var err error
	if body.Status == stores.RenterClosed {
		err = api.service.CloseRenter(req.Context(), r)
	} else {
		err = api.service.SetRenterStatus(req.Context(), r, body.Status)
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeSuccess(w)
}

// memberRequest is the body of the calls that make an account for a renter.
type memberRequest struct {
	Suffix    string `json:"suffix"`
	Workgroup string `json:"workgroup"`
	Username  string `json:"username"`
	Password  string `json:"password"`
}

// check refuses an account without a name or a password: a renter's accounts
// are never open to guests.
func (b *memberRequest) check(w http.ResponseWriter) bool {
	b.Username = strings.ToLower(strings.TrimSpace(b.Username))
	switch {
	case b.Username == "":
		writeError(w, "the member needs a username", http.StatusBadRequest)
	case b.Password == "":
		writeError(w, "the member needs a password", http.StatusBadRequest)
	default:
		return true
	}
	return false
}

// renterWorkgroupHandlerPOST handles the POST /renter/:id/workgroup calls, which
// make the renter a workgroup with its first member, connected to the share.
func (api *API) renterWorkgroupHandlerPOST(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	r, ok := api.resolveRenter(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	var body memberRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeError(w, "invalid workgroup structure", http.StatusBadRequest)
		return
	}
	if !body.check(w) {
		return
	}
	if r.Status == stores.RenterClosed {
		writeError(w, "the renter is closed", http.StatusConflict)
		return
	}
	wg, err := api.service.CreateWorkgroup(req.Context(), r, strings.TrimSpace(body.Suffix), body.Username, body.Password)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, WorkgroupResponse{UUID: wg.UUID, Name: wg.Name})
}

// renterMemberHandlerPOST handles the POST /renter/:id/member calls, which add
// an account to one of the renter's workgroups.
func (api *API) renterMemberHandlerPOST(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	r, ok := api.resolveRenter(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	var body memberRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeError(w, "invalid member structure", http.StatusBadRequest)
		return
	}
	if !body.check(w) {
		return
	}
	wg, ok := api.resolveWorkgroup(w, body.Workgroup)
	if !ok {
		return
	}
	if wg.Renter != r.ID {
		writeError(w, "the workgroup is not the renter's", http.StatusBadRequest)
		return
	}
	if err := api.service.AddMember(r, wg, body.Username, body.Password); err != nil {
		writeServiceError(w, err)
		return
	}
	writeSuccess(w)
}

// renterInvoiceHandlerPOST handles the POST /renter/:id/invoice calls, which issue
// the renter's next invoice ahead of its time.
func (api *API) renterInvoiceHandlerPOST(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	r, ok := api.resolveRenter(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	inv, err := api.service.IssueNextInvoice(req.Context(), r, time.Now())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, inv)
}

// renterCreditHandlerPUT handles the PUT /renter/:id/credit calls, which add an
// amount, negative to take some away, to the renter's credit.
func (api *API) renterCreditHandlerPUT(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	r, ok := api.resolveRenter(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	var body struct {
		Amount int64 `json:"amount"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Amount == 0 {
		writeError(w, "the body names a non-zero amount", http.StatusBadRequest)
		return
	}
	if err := rs.AddCredit(r.ID, body.Amount); err != nil {
		writeServiceError(w, err)
		return
	}
	if r, err := rs.Renter(r.ID); err != nil {
		writeServiceError(w, err)
	} else {
		writeJSON(w, r)
	}
}

// resolveInvoice looks an invoice up by the ID in the path.
func (api *API) resolveInvoice(w http.ResponseWriter, rs Renting, param string) (stores.Invoice, bool) {
	id, err := strconv.Atoi(param)
	if err != nil || id <= 0 {
		writeError(w, "invalid invoice ID", http.StatusBadRequest)
		return stores.Invoice{}, false
	}
	inv, err := rs.Invoice(id)
	if errors.Is(err, stores.ErrNotFound) {
		writeError(w, "invoice not found", http.StatusNotFound)
		return stores.Invoice{}, false
	} else if err != nil {
		writeServiceError(w, err)
		return stores.Invoice{}, false
	}
	return inv, true
}

// invoicePDFHandlerGET handles the GET /invoice/:id/pdf calls.
func (api *API) invoicePDFHandlerGET(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	inv, ok := api.resolveInvoice(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	pdf, err := rs.InvoicePDF(inv.ID)
	if errors.Is(err, stores.ErrNotFound) {
		writeError(w, "the invoice has no document yet", http.StatusNotFound)
		return
	} else if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", inv.Number+".pdf"))
	http.ServeContent(w, req, inv.Number+".pdf", inv.IssuedAt, bytes.NewReader(pdf))
}

// invoicePaidHandlerPUT handles the PUT /invoice/:id/paid calls, which record a
// payment received outside the service, with the operator's reference.
func (api *API) invoicePaidHandlerPUT(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	inv, ok := api.resolveInvoice(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	var body struct {
		Reference string `json:"reference"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeError(w, "invalid payment structure", http.StatusBadRequest)
		return
	}
	inv, err := api.service.PayInvoice(req.Context(), inv.ID, stores.PaidManual, strings.TrimSpace(body.Reference), time.Now())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, inv)
}

// invoiceVoidHandlerPUT handles the PUT /invoice/:id/void calls.
func (api *API) invoiceVoidHandlerPUT(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	rs, ok := api.renting(w)
	if !ok {
		return
	}
	inv, ok := api.resolveInvoice(w, rs, ps.ByName("id"))
	if !ok {
		return
	}
	if err := api.service.VoidInvoice(req.Context(), inv.ID, time.Now()); err != nil {
		writeServiceError(w, err)
		return
	}
	writeSuccess(w)
}

// billingExportHandlerGET handles the GET /billing/export calls: the invoices or
// the ledger of the month, as CSV for the books.
func (api *API) billingExportHandlerGET(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	if _, ok := api.renting(w); !ok {
		return
	}
	from, err := time.Parse("2006-01", req.FormValue("month"))
	if err != nil {
		writeError(w, "month is a year and a month, such as 2026-03", http.StatusBadRequest)
		return
	}
	to := from.AddDate(0, 1, 0)
	kind := req.FormValue("kind")
	var buf bytes.Buffer
	switch kind {
	case "invoices":
		err = api.service.ExportInvoices(&buf, from, to)
	case "ledger":
		err = api.service.ExportLedger(&buf, from, to)
	default:
		writeError(w, "kind is invoices or ledger", http.StatusBadRequest)
		return
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", kind+"-"+from.Format("2006-01")+".csv"))
	w.Write(buf.Bytes())
}
