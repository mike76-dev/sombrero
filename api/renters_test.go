package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mike76-dev/sombrero/service"
	"github.com/mike76-dev/sombrero/stores"
)

// rentingStore is a mockStore that keeps plans, renters and their workgroups in memory.
type rentingStore struct {
	*mockStore
	plans    map[string]stores.Plan
	renters  map[int]stores.Renter
	wgs      []stores.Workgroup
	invoices map[int][]stores.Invoice
	members  map[int]int
}

func newRentingStore() *rentingStore {
	rs := &rentingStore{
		mockStore: &mockStore{},
		plans:     map[string]stores.Plan{"small": {Key: "small", Name: "Small", QuotaBytes: 50e9, Price: 900, MaxMembers: 3, MaxWorkgroups: 2, Active: true}},
		renters:   map[int]stores.Renter{},
		invoices:  map[int][]stores.Invoice{},
		members:   map[int]int{},
	}
	rs.findWorkgroup = func(u uuid.UUID) (stores.Workgroup, error) {
		for _, wg := range rs.wgs {
			if wg.UUID == u {
				return wg, nil
			}
		}
		return stores.Workgroup{}, nil
	}
	rs.getShare = func(name string) (stores.Share, error) {
		return stores.Share{Name: name, Type: "indexd", ServerName: testIndexer}, nil
	}
	return rs
}

func (rs *rentingStore) Plan(key string) (stores.Plan, error) {
	p, ok := rs.plans[key]
	if !ok {
		return stores.Plan{}, stores.ErrNotFound
	}
	return p, nil
}

func (rs *rentingStore) Plans() ([]stores.Plan, error) {
	var plans []stores.Plan
	for _, p := range rs.plans {
		plans = append(plans, p)
	}
	return plans, nil
}

func (rs *rentingStore) CreateRenter(r stores.Renter, password string) (stores.Renter, error) {
	r.Handle = strings.ToLower(r.Handle)
	if !regexp.MustCompile(`^[a-z0-9]{3,20}$`).MatchString(r.Handle) {
		return stores.Renter{}, stores.ErrInvalidHandle
	}
	for _, have := range rs.renters {
		if have.Email == r.Email || have.Handle == r.Handle {
			return stores.Renter{}, stores.ErrRenterExists
		}
	}
	r.ID, r.Status, r.CreatedAt = len(rs.renters)+1, stores.RenterPending, time.Now()
	r.Notes += password
	rs.renters[r.ID] = r
	return r, nil
}

func (rs *rentingStore) Renter(id int) (stores.Renter, error) {
	r, ok := rs.renters[id]
	if !ok {
		return stores.Renter{}, stores.ErrNotFound
	}
	return r, nil
}

func (rs *rentingStore) Renters() ([]stores.Renter, error) {
	var renters []stores.Renter
	for id := 1; id <= len(rs.renters); id++ {
		renters = append(renters, rs.renters[id])
	}
	return renters, nil
}

func (rs *rentingStore) UpdateRenter(r stores.Renter) error {
	if _, ok := rs.renters[r.ID]; !ok {
		return stores.ErrNotFound
	}
	rs.renters[r.ID] = r
	return nil
}

func (rs *rentingStore) SetRenterStatus(id int, status stores.RenterStatus) error {
	r, ok := rs.renters[id]
	if !ok {
		return stores.ErrNotFound
	}
	r.Status = status
	rs.renters[id] = r
	return nil
}

func (rs *rentingStore) RenterWorkgroups(renter int) (wgs []stores.Workgroup, _ error) {
	for _, wg := range rs.wgs {
		if wg.Renter == renter {
			wgs = append(wgs, wg)
		}
	}
	return wgs, nil
}

func (rs *rentingStore) RenterMemberCount(id int) (int, error) { return rs.members[id], nil }

func (rs *rentingStore) Invoices(renter int) ([]stores.Invoice, error) {
	return rs.invoices[renter], nil
}

// fakeService records what the API asks of the service and answers from the store.
type fakeService struct {
	rs      *rentingStore
	saved   []stores.Plan
	closed  []int
	removed []string
	fail    error
}

func (f *fakeService) SavePlan(_ context.Context, plan stores.Plan) error {
	if f.fail != nil {
		return f.fail
	}
	f.saved = append(f.saved, plan)
	f.rs.plans[plan.Key] = plan
	return nil
}

func (f *fakeService) ChangePlan(_ context.Context, r stores.Renter, plan string) (stores.Renter, error) {
	if _, ok := f.rs.plans[plan]; !ok {
		return r, stores.ErrNotFound
	}
	if f.fail != nil {
		return r, f.fail
	}
	r.Plan = plan
	return r, f.rs.UpdateRenter(r)
}

func (f *fakeService) CreateWorkgroup(_ context.Context, r stores.Renter, suffix, username, _ string) (stores.Workgroup, error) {
	if f.fail != nil {
		return stores.Workgroup{}, f.fail
	}
	name, err := service.WorkgroupName(r.Handle, suffix)
	if err != nil {
		return stores.Workgroup{}, err
	}
	wg := stores.Workgroup{ID: len(f.rs.wgs) + 1, UUID: uuid.New(), Name: name, Renter: r.ID}
	f.rs.wgs = append(f.rs.wgs, wg)
	f.rs.members[r.ID]++
	return wg, nil
}

func (f *fakeService) AddMember(r stores.Renter, _ stores.Workgroup, _, _ string) error {
	if f.fail != nil {
		return f.fail
	}
	f.rs.members[r.ID]++
	return nil
}

func (f *fakeService) RemoveWorkgroup(_ context.Context, wg stores.Workgroup) error {
	f.removed = append(f.removed, wg.Name)
	return nil
}

func (f *fakeService) CloseRenter(_ context.Context, r stores.Renter) error {
	f.closed = append(f.closed, r.ID)
	return f.rs.SetRenterStatus(r.ID, stores.RenterClosed)
}

// newServiceAPI is an API on a renting store with the service set.
func newServiceAPI() (*API, *rentingStore, *fakeService) {
	rs := newRentingStore()
	svc := &fakeService{rs: rs}
	cfg := stores.Config{Mode: stores.ModeNormal, Service: stores.ServiceConfig{Enabled: true, Currency: "EUR", Share: "shared"}}
	api := NewAPI(context.Background(), rs, nil, cfg, testVersion)
	api.SetService(svc)
	return api, rs, svc
}

// TestServiceDisabled verifies that the renter endpoints refuse a server without
// the service, and that the settings say nothing of it.
func TestServiceDisabled(t *testing.T) {
	api := newTestAPI(&mockStore{})
	for _, c := range []struct{ method, path string }{{"GET", "/plans"}, {"PUT", "/plan/small"}, {"GET", "/renters"}, {"POST", "/renter"}, {"GET", "/renter/1"}} {
		w := doRequest(api, c.method, c.path, map[string]string{})
		checkStatus(t, w, http.StatusBadRequest)
	}
	if s := decodeJSON[SettingsResponse](t, doRequest(api, "GET", "/settings", nil)); s.Service != nil {
		t.Errorf("want no service in the settings, got %+v", s.Service)
	}

	// A renting store without a service is no service either.
	withStore := NewAPI(context.Background(), newRentingStore(), nil, stores.Config{Mode: stores.ModeNormal}, testVersion)
	checkStatus(t, doRequest(withStore, "GET", "/plans", nil), http.StatusBadRequest)
}

// TestPlans verifies the listing, the checks on a plan and that saving goes
// through the service, which writes the quota.
func TestPlans(t *testing.T) {
	api, _, svc := newServiceAPI()

	if s := decodeJSON[SettingsResponse](t, doRequest(api, "GET", "/settings", nil)); s.Service == nil || s.Service.Currency != "EUR" || s.Service.Share != "shared" {
		t.Errorf("want the service in the settings, got %+v", s.Service)
	}
	if plans := decodeJSON[[]stores.Plan](t, doRequest(api, "GET", "/plans", nil)); len(plans) != 1 || plans[0].Key != "small" {
		t.Errorf("want the one plan, got %+v", plans)
	}

	good := stores.Plan{Name: "Team", QuotaBytes: 500e9, Price: 2900, MaxMembers: 10, MaxWorkgroups: 5, Active: true}
	for _, c := range []struct {
		key  string
		plan stores.Plan
	}{
		{"bad_key", good},
		{"team", stores.Plan{QuotaBytes: 1, MaxMembers: 1, MaxWorkgroups: 1}},
		{"team", stores.Plan{Name: "x", MaxMembers: 1, MaxWorkgroups: 1}},
		{"team", stores.Plan{Name: "x", QuotaBytes: 1, Price: -1, MaxMembers: 1, MaxWorkgroups: 1}},
		{"team", stores.Plan{Name: "x", QuotaBytes: 1, MaxMembers: 0, MaxWorkgroups: 1}},
	} {
		checkStatus(t, doRequest(api, "PUT", "/plan/"+c.key, c.plan), http.StatusBadRequest)
	}
	if len(svc.saved) != 0 {
		t.Fatalf("want nothing saved for a refused plan, got %+v", svc.saved)
	}

	w := doRequest(api, "PUT", "/plan/Team", good)
	checkStatus(t, w, http.StatusOK)
	if p := decodeJSON[stores.Plan](t, w); p.Key != "team" || p.Name != "Team" {
		t.Errorf("want the plan back with its key folded, got %+v", p)
	}
	if len(svc.saved) != 1 || svc.saved[0].Key != "team" || svc.saved[0].MaxWorkgroups != 5 {
		t.Errorf("want the plan saved through the service, got %+v", svc.saved)
	}
	if plans := decodeJSON[[]stores.Plan](t, doRequest(api, "GET", "/plans", nil)); len(plans) != 2 {
		t.Errorf("want two plans, got %+v", plans)
	}

	svc.fail = errors.New("indexd down")
	checkStatus(t, doRequest(api, "PUT", "/plan/big", good), http.StatusInternalServerError)
	svc.fail = fmt.Errorf("%w: 401 Unauthorized", service.ErrIndexd)
	w = doRequest(api, "PUT", "/plan/big", good)
	checkStatus(t, w, http.StatusBadGateway)
	if msg := decodeJSON[string](t, w); !strings.Contains(msg, "401") {
		t.Errorf("want the indexer's answer passed on, got %q", msg)
	}
}

// TestRenters verifies creating a renter, the summary list, the detail and the
// changes to details and plan.
func TestRenters(t *testing.T) {
	api, rs, _ := newServiceAPI()

	create := renterRequest{Email: "Alice@Example.com", Handle: "Acme", Plan: "small", BillingName: "Acme Ltd", Country: "de", Password: "pw"}
	for _, bad := range []func(r *renterRequest){
		func(r *renterRequest) { r.Email = "nobody" },
		func(r *renterRequest) { r.Handle = "a" },
		func(r *renterRequest) { r.Plan = "none" },
		func(r *renterRequest) { r.Country = "Germany" },
	} {
		b := create
		bad(&b)
		checkStatus(t, doRequest(api, "POST", "/renter", b), http.StatusBadRequest)
	}
	if len(rs.renters) != 0 {
		t.Fatalf("want no renter after the refusals, got %+v", rs.renters)
	}

	w := doRequest(api, "POST", "/renter", create)
	checkStatus(t, w, http.StatusOK)
	r := decodeJSON[stores.Renter](t, w)
	if r.ID != 1 || r.Email != "alice@example.com" || r.Handle != "acme" || r.Country != "DE" || r.Status != stores.RenterPending || r.Notes != "pw" {
		t.Errorf("want the renter folded and pending with the password passed on, got %+v", r)
	}
	checkStatus(t, doRequest(api, "POST", "/renter", create), http.StatusConflict)

	rs.invoices[1] = []stores.Invoice{{Total: 1071, Status: stores.InvoiceOpen}, {Total: 500, Status: stores.InvoiceOverdue}, {Total: 999, Status: stores.InvoicePaid}}
	rs.members[1] = 2
	rs.wgs = append(rs.wgs, stores.Workgroup{ID: 1, UUID: testUUID, Name: "acme", Renter: 1})
	list := decodeJSON[[]RenterSummary](t, doRequest(api, "GET", "/renters", nil))
	if len(list) != 1 || list[0].Workgroups != 1 || list[0].Members != 2 || list[0].Open != 1571 {
		t.Errorf("want one renter with a workgroup, two members and 1571 open, got %+v", list)
	}

	rs.findAccounts = func(wg string) ([]stores.Account, error) {
		return []stores.Account{{Username: "alice", Workgroup: wg}, {Username: "bob", Workgroup: wg}}, nil
	}
	detail := decodeJSON[RenterDetail](t, doRequest(api, "GET", "/renter/1", nil))
	if detail.PlanDetails.Name != "Small" || len(detail.Workgroups) != 1 || len(detail.Workgroups[0].Members) != 2 || detail.Workgroups[0].Storage != nil || len(detail.Invoices) != 3 {
		t.Errorf("want the plan, the workgroup with two members and no storage, and the invoices, got %+v", detail)
	}
	checkStatus(t, doRequest(api, "GET", "/renter/2", nil), http.StatusNotFound)
	checkStatus(t, doRequest(api, "GET", "/renter/x", nil), http.StatusBadRequest)

	update := renterRequest{Email: "alice@example.com", BillingName: "Acme GmbH", Country: "DE", TaxID: "DE123", Notes: "by hand"}
	w = doRequest(api, "PUT", "/renter/1", update)
	checkStatus(t, w, http.StatusOK)
	if r := rs.renters[1]; r.BillingName != "Acme GmbH" || r.TaxID != "DE123" || r.Notes != "by hand" || r.Plan != "small" {
		t.Errorf("want the details changed and the plan kept, got %+v", r)
	}
	update.Plan = "none"
	checkStatus(t, doRequest(api, "PUT", "/renter/1", update), http.StatusNotFound)
	rs.plans["team"] = stores.Plan{Key: "team", Name: "Team", MaxMembers: 10, MaxWorkgroups: 5}
	update.Plan = "team"
	checkStatus(t, doRequest(api, "PUT", "/renter/1", update), http.StatusOK)
	if r := rs.renters[1]; r.Plan != "team" {
		t.Errorf("want the plan changed through the service, got %+v", r)
	}
}

// TestRenterStatus verifies the status changes, that closing goes through the
// service and that a closed renter stays closed.
func TestRenterStatus(t *testing.T) {
	api, rs, svc := newServiceAPI()
	rs.renters[1] = stores.Renter{ID: 1, Email: "a@example.com", Handle: "acme", Plan: "small", Status: stores.RenterPending}

	status := func(s string) int {
		return doRequest(api, "PUT", "/renter/1/status", map[string]string{"status": s}).Code
	}
	if code := status("pending"); code != http.StatusBadRequest {
		t.Errorf("pending by hand: want 400, got %d", code)
	}
	if code := status("active"); code != http.StatusNoContent || rs.renters[1].Status != stores.RenterActive {
		t.Errorf("activate: want 204 and active, got %d, %s", code, rs.renters[1].Status)
	}
	if code := status("suspended"); code != http.StatusNoContent || rs.renters[1].Status != stores.RenterSuspended {
		t.Errorf("suspend: want 204 and suspended, got %d, %s", code, rs.renters[1].Status)
	}
	if code := status("closed"); code != http.StatusNoContent || len(svc.closed) != 1 || rs.renters[1].Status != stores.RenterClosed {
		t.Errorf("close: want 204 through the service, got %d, %v, %s", code, svc.closed, rs.renters[1].Status)
	}
	if code := status("active"); code != http.StatusConflict {
		t.Errorf("reopen: want 409, got %d", code)
	}
	checkStatus(t, doRequest(api, "POST", "/renter/1/workgroup", memberRequest{Username: "x", Password: "y"}), http.StatusConflict)
}

// TestRenterWorkgroups verifies creating a workgroup and adding a member through the
// service, the refusals mapped, and that a renter's workgroup is removed through it too.
func TestRenterWorkgroups(t *testing.T) {
	api, rs, svc := newServiceAPI()
	rs.renters[1] = stores.Renter{ID: 1, Email: "a@example.com", Handle: "acme", Plan: "small", Status: stores.RenterActive}
	rs.renters[2] = stores.Renter{ID: 2, Email: "b@example.com", Handle: "other", Plan: "small", Status: stores.RenterActive}

	for _, body := range []memberRequest{{Username: "", Password: "pw"}, {Username: "alice", Password: ""}} {
		checkStatus(t, doRequest(api, "POST", "/renter/1/workgroup", body), http.StatusBadRequest)
	}
	checkStatus(t, doRequest(api, "POST", "/renter/1/workgroup", memberRequest{Suffix: "no spaces", Username: "alice", Password: "pw"}), http.StatusBadRequest)

	w := doRequest(api, "POST", "/renter/1/workgroup", memberRequest{Username: "Alice", Password: "pw"})
	checkStatus(t, w, http.StatusOK)
	wg := decodeJSON[WorkgroupResponse](t, w)
	if wg.Name != "acme" || len(rs.wgs) != 1 || rs.wgs[0].Renter != 1 {
		t.Errorf("want the workgroup named after the handle, got %+v, %+v", wg, rs.wgs)
	}
	w = doRequest(api, "POST", "/renter/1/workgroup", memberRequest{Suffix: "sales", Username: "bob", Password: "pw"})
	checkStatus(t, w, http.StatusOK)
	if got := decodeJSON[WorkgroupResponse](t, w); got.Name != "acme-sales" {
		t.Errorf("want acme-sales, got %+v", got)
	}

	for _, c := range []struct {
		err  error
		code int
	}{
		{service.ErrWorkgroupLimit, http.StatusConflict},
		{service.ErrMemberLimit, http.StatusConflict},
		{stores.ErrWorkgroupExists, http.StatusConflict},
		{service.ErrShareUnavailable, http.StatusConflict},
		{errors.New("indexer down"), http.StatusInternalServerError},
	} {
		svc.fail = c.err
		checkStatus(t, doRequest(api, "POST", "/renter/1/workgroup", memberRequest{Suffix: "x", Username: "c", Password: "pw"}), c.code)
	}
	svc.fail = nil

	member := memberRequest{Workgroup: wg.UUID.String(), Username: "carol", Password: "pw"}
	checkStatus(t, doRequest(api, "POST", "/renter/1/member", member), http.StatusNoContent)
	if rs.members[1] != 3 {
		t.Errorf("want three members, got %d", rs.members[1])
	}
	checkStatus(t, doRequest(api, "POST", "/renter/2/member", member), http.StatusBadRequest)
	member.Workgroup = uuid.New().String()
	checkStatus(t, doRequest(api, "POST", "/renter/1/member", member), http.StatusNotFound)
	svc.fail = stores.ErrAccountExists
	member.Workgroup = wg.UUID.String()
	checkStatus(t, doRequest(api, "POST", "/renter/1/member", member), http.StatusConflict)
	svc.fail = nil

	var removed []string
	rs.removeWorkgroup = func(wg stores.Workgroup) error {
		removed = append(removed, wg.Name)
		return nil
	}
	checkStatus(t, doRequest(api, "DELETE", "/workgroup/"+wg.UUID.String(), nil), http.StatusNoContent)
	if len(svc.removed) != 1 || svc.removed[0] != "acme" || len(removed) != 0 {
		t.Errorf("want the renter's workgroup removed through the service, got %v by the service, %v by the store", svc.removed, removed)
	}
	plain := stores.Workgroup{ID: 9, UUID: uuid.New(), Name: "own"}
	rs.wgs = append(rs.wgs, plain)
	checkStatus(t, doRequest(api, "DELETE", "/workgroup/"+plain.UUID.String(), nil), http.StatusNoContent)
	if len(removed) != 1 || removed[0] != "own" || len(svc.removed) != 1 {
		t.Errorf("want the operator's own workgroup removed by the store, got %v by the store, %v by the service", removed, svc.removed)
	}
}
