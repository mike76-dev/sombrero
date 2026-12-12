package service

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mike76-dev/sombrero/stores"
)

// recordingMailer keeps the mails instead of sending them.
type recordingMailer struct {
	sent []Message
}

func (m *recordingMailer) Send(_ context.Context, msg Message) error {
	m.sent = append(m.sent, msg)
	return nil
}

// last is the newest mail, which the test expects to be there.
func (m *recordingMailer) last(t *testing.T) Message {
	t.Helper()
	if len(m.sent) == 0 {
		t.Fatal("want a mail, got none")
	}
	return m.sent[len(m.sent)-1]
}

var linkPattern = regexp.MustCompile(`https://storage\.example(/renter/[a-z]+/)([A-Za-z0-9_-]+)`)

// tokenOf is the token in the mail's link, which has to lead to the path.
func tokenOf(t *testing.T, m Message, path string) string {
	t.Helper()
	match := linkPattern.FindStringSubmatch(m.Body)
	if match == nil || match[1] != path {
		t.Fatalf("want a link to %s in the mail, got:\n%s", path, m.Body)
	}
	return match[2]
}

var signupRequest = SignupRequest{
	Email: "Bob@Example.com", Password: "secret123", Plan: "small", Handle: "Bobcorp",
	BillingName: "Bob Corp", BillingAddress: "2 Side Street\n12345 Town", Country: "de", TaxID: "DE123456789", AcceptTerms: true,
}

// TestSignup verifies the checks on a signup, the verification mail, and that
// the verification issues the first invoice and mails where to pay it.
func TestSignup(t *testing.T) {
	s, db, _, _, _ := newService(t)
	s.cfg.Signup = true
	mailer := &recordingMailer{}
	s.SetMailer(mailer)
	ctx := context.Background()

	if err := db.AddWorkgroup(stores.Workgroup{UUID: uuid.New(), Name: "taken"}); err != nil {
		t.Fatalf("AddWorkgroup: %v", err)
	}
	with := func(f func(r *SignupRequest)) SignupRequest {
		r := signupRequest
		f(&r)
		return r
	}
	var ve ValidationError
	for name, tt := range map[string]struct {
		req  SignupRequest
		want error
	}{
		"a bad address":      {with(func(r *SignupRequest) { r.Email = "bob at example" }), ve},
		"a short password":   {with(func(r *SignupRequest) { r.Password = "short" }), ve},
		"an unknown plan":    {with(func(r *SignupRequest) { r.Plan = "huge" }), ve},
		"no billing address": {with(func(r *SignupRequest) { r.BillingAddress = " " }), ve},
		"no country":         {with(func(r *SignupRequest) { r.Country = "" }), ve},
		"terms not accepted": {with(func(r *SignupRequest) { r.AcceptTerms = false }), ve},
		"a malformed handle": {with(func(r *SignupRequest) { r.Handle = "a b" }), stores.ErrInvalidHandle},
		"a reserved handle":  {with(func(r *SignupRequest) { r.Handle = "admin" }), ErrSignupTaken},
		"the share's name":   {with(func(r *SignupRequest) { r.Handle = "shared" }), ErrSignupTaken},
		"another renter's":   {with(func(r *SignupRequest) { r.Handle = "acme" }), ErrSignupTaken},
		"a workgroup's name": {with(func(r *SignupRequest) { r.Handle = "taken" }), ErrSignupTaken},
		"another's address":  {with(func(r *SignupRequest) { r.Email = "alice@example.com" }), ErrSignupTaken},
	} {
		_, err := s.Signup(ctx, tt.req)
		if _, isValidation := tt.want.(ValidationError); isValidation {
			if !errors.As(err, &ve) {
				t.Errorf("%s: want a validation error, got %v", name, err)
			}
		} else if !errors.Is(err, tt.want) {
			t.Errorf("%s: want %v, got %v", name, tt.want, err)
		}
	}
	if len(mailer.sent) != 0 {
		t.Fatalf("want no mail for a refused signup, got %d", len(mailer.sent))
	}

	r, err := s.Signup(ctx, signupRequest)
	if err != nil {
		t.Fatalf("Signup: %v", err)
	}
	if r.Email != "bob@example.com" || r.Handle != "bobcorp" || r.Country != "DE" || r.Status != stores.RenterPending || r.TermsVersion != "2027-01" || r.TermsAcceptedAt.IsZero() {
		t.Errorf("want the renter stored folded and pending, got %+v", r)
	}
	m := mailer.last(t)
	if m.To != "bob@example.com" || !strings.Contains(strings.ToLower(m.Subject), "confirm") {
		t.Errorf("want a verification mail to the renter, got %+v", m)
	}
	token := tokenOf(t, m, "/renter/verify/")

	if _, err := s.VerifyEmail(ctx, "bogus", time.Now()); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("a bad token: want ErrNotFound, got %v", err)
	}
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	verified, err := s.VerifyEmail(ctx, token, now)
	if err != nil {
		t.Fatalf("VerifyEmail: %v", err)
	}
	if verified.Status != stores.RenterAwaitingPayment || verified.EmailVerifiedAt.IsZero() {
		t.Errorf("want the renter verified and awaiting payment, got %+v", verified)
	}
	invoices, err := db.Invoices(r.ID)
	if err != nil || len(invoices) != 1 || invoices[0].Status != stores.InvoiceOpen || !invoices[0].PeriodStart.Equal(time.Date(2027, 3, 10, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("want one open invoice from the day of the verification, got %+v, %v", invoices, err)
	}
	m = mailer.last(t)
	if m.Subject != "Invoice "+invoices[0].Number || !strings.Contains(m.Body, "/renter/invoices/"+invoices[0].Number) || !strings.Contains(m.Body, "10.71 EUR") {
		t.Errorf("want the invoice mail with the payment link and the total, got %+v", m)
	}
	if _, err := s.VerifyEmail(ctx, token, now); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("a used token: want ErrNotFound, got %v", err)
	}

	// The renter sees their invoice by its number, and nobody else does.
	if own, err := s.Invoices(r.ID); err != nil || len(own) != 1 {
		t.Errorf("Invoices: want the one invoice, got %+v, %v", own, err)
	}
	if inv, err := s.InvoiceByNumber(r.ID, invoices[0].Number); err != nil || inv.ID != invoices[0].ID {
		t.Errorf("InvoiceByNumber: want the invoice, got %+v, %v", inv, err)
	}
	if _, err := s.InvoiceByNumber(r.ID+1, invoices[0].Number); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("another renter's invoice: want ErrNotFound, got %v", err)
	}
	if pdf, err := s.InvoicePDF(invoices[0].ID); err != nil || !strings.HasPrefix(string(pdf), "%PDF") {
		t.Errorf("InvoicePDF: want the document, got %d bytes, %v", len(pdf), err)
	}

	// Nobody is told whether an address is known or verified.
	sent := len(mailer.sent)
	for _, email := range []string{"nobody@example.com", "bob@example.com"} {
		if err := s.ResendVerification(ctx, email); err != nil {
			t.Errorf("ResendVerification(%s): %v", email, err)
		}
	}
	if len(mailer.sent) != sent {
		t.Errorf("want no mail for an unknown or verified address, got %d more", len(mailer.sent)-sent)
	}

	s.cfg.Signup = false
	if _, err := s.Signup(ctx, signupRequest); !errors.Is(err, ErrSignupClosed) {
		t.Errorf("a closed signup: want ErrSignupClosed, got %v", err)
	}
}

// TestProvisionOnPayment verifies that paying the first invoice gives the renter
// their connect key and an empty first workgroup and makes them active, that a
// provisioning the indexer refuses leaves them awaiting payment to be retried,
// and that a later payment provisions nothing anew.
func TestProvisionOnPayment(t *testing.T) {
	s, db, admin, conn, _ := newService(t)
	s.cfg.Signup = true
	s.SetMailer(&recordingMailer{})
	ctx := context.Background()
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)

	r, err := s.Signup(ctx, signupRequest)
	if err != nil {
		t.Fatalf("Signup: %v", err)
	}
	token, _ := db.CreateRenterToken(r.ID, stores.TokenVerify, time.Hour)
	if _, err := s.VerifyEmail(ctx, token, now); err != nil {
		t.Fatalf("VerifyEmail: %v", err)
	}
	invoices, _ := db.Invoices(r.ID)

	conn.fail = errors.New("indexer unreachable")
	if _, err := s.PayInvoice(ctx, invoices[0].ID, stores.PaidManual, "wire 1", now); err == nil {
		t.Fatal("PayInvoice with the indexer down: want the provisioning error")
	}
	if got, _ := db.Renter(r.ID); got.Status != stores.RenterAwaitingPayment {
		t.Errorf("want the renter still awaiting payment, got %s", got.Status)
	}
	if inv, _ := db.Invoice(invoices[0].ID); inv.Status != stores.InvoicePaid {
		t.Errorf("want the payment kept, got %s", inv.Status)
	}

	// The next run finds the indexer back.
	conn.fail = nil
	if err := s.Bill(ctx, now.Add(time.Hour)); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	got, _ := db.Renter(r.ID)
	if got.Status != stores.RenterActive || got.ConnectKey == "" {
		t.Fatalf("want the renter active with a connect key, got %+v", got)
	}
	wgs, _ := db.RenterWorkgroups(r.ID)
	if len(wgs) != 1 || wgs[0].Name != "bobcorp" {
		t.Fatalf("want one workgroup named after the handle, got %+v", wgs)
	}
	if members, err := s.Members(wgs[0]); err != nil || len(members) != 0 {
		t.Errorf("want the workgroup empty, got %v, %v", members, err)
	}
	share, _ := db.GetShare("shared")
	if connected, _, err := db.IsConnected(wgs[0], share); err != nil || !connected {
		t.Errorf("want the workgroup connected, got %v, %v", connected, err)
	}
	if len(admin.connectKeys) != 1 {
		t.Errorf("want one connect key, got %d", len(admin.connectKeys))
	}

	// A workgroup of their own stands; a later payment adds none.
	if err := s.Bill(ctx, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("Bill again: %v", err)
	}
	if wgs, _ := db.RenterWorkgroups(r.ID); len(wgs) != 1 {
		t.Errorf("want still one workgroup, got %d", len(wgs))
	}
}

// TestFirstInvoiceRetry verifies that a renter awaiting payment without an
// invoice, which a failed issue at the verification leaves, gets one from the billing run.
func TestFirstInvoiceRetry(t *testing.T) {
	s, db, _, _, r := newService(t)
	mailer := &recordingMailer{}
	s.SetMailer(mailer)
	ctx := context.Background()
	if err := db.SetRenterStatus(r.ID, stores.RenterAwaitingPayment); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	for range 2 {
		if err := s.Bill(ctx, at("2026-03-10T12:00:00Z")); err != nil {
			t.Fatalf("Bill: %v", err)
		}
	}
	invoices, _ := db.Invoices(r.ID)
	if len(invoices) != 1 || invoices[0].Status != stores.InvoiceOpen || !invoices[0].PeriodStart.Equal(at("2026-03-10T00:00:00Z")) {
		t.Fatalf("want the first invoice issued once, got %+v", invoices)
	}
	if len(mailer.sent) != 1 || !strings.Contains(mailer.sent[0].Subject, invoices[0].Number) {
		t.Errorf("want the invoice mailed, got %+v", mailer.sent)
	}
}

// TestHeldStatus verifies that a restriction or suspension by the operator's hand
// outlasts the billing run and a payment, until the operator activates the renter.
func TestHeldStatus(t *testing.T) {
	s, db, _, _, r := newService(t)
	s.SetMailer(&recordingMailer{})
	ctx := context.Background()
	r = activeRenter(t, s, db, r, at("2026-03-10T12:00:00Z"))
	if err := s.SetRenterStatus(ctx, r, stores.RenterSuspended); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	if err := s.Bill(ctx, at("2026-03-10T13:00:00Z")); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if got, _ := db.Renter(r.ID); got.Status != stores.RenterSuspended || !got.Held {
		t.Fatalf("want the suspension held through the billing run, got %+v", got)
	}
	inv, err := s.IssueNextInvoice(ctx, r, at("2026-03-10T13:00:00Z"))
	if err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	if _, err := s.PayInvoice(ctx, inv.ID, stores.PaidManual, "wire", at("2026-03-10T14:00:00Z")); err != nil {
		t.Fatalf("PayInvoice: %v", err)
	}
	if got, _ := db.Renter(r.ID); got.Status != stores.RenterSuspended {
		t.Errorf("want the suspension held through a payment, got %s", got.Status)
	}
	r, _ = db.Renter(r.ID)
	if err := s.SetRenterStatus(ctx, r, stores.RenterActive); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	if got, _ := db.Renter(r.ID); got.Status != stores.RenterActive || got.Held {
		t.Errorf("want the renter active and released, got %+v", got)
	}
}

func TestActivateByOperator(t *testing.T) {
	s, db, _, _, _ := newService(t)
	s.cfg.Signup = true
	s.SetMailer(&recordingMailer{})
	ctx := context.Background()

	r, err := s.Signup(ctx, signupRequest)
	if err != nil {
		t.Fatalf("Signup: %v", err)
	}
	if err := s.SetRenterStatus(ctx, r, stores.RenterActive); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	got, _ := db.Renter(r.ID)
	if got.Status != stores.RenterActive || got.ConnectKey == "" {
		t.Fatalf("want the renter active with a connect key, got %+v", got)
	}
	if wgs, _ := db.RenterWorkgroups(r.ID); len(wgs) != 1 || wgs[0].Name != "bobcorp" {
		t.Fatalf("want the first workgroup provisioned, got %+v", wgs)
	}
}

// TestMembers verifies adding, listing, renaming the password of and removing
// members, and the checks on their names and passwords.
func TestMembers(t *testing.T) {
	s, db, _, _, r := newService(t)
	ctx := context.Background()
	wg, err := s.CreateWorkgroup(ctx, r, "", "", "")
	if err != nil {
		t.Fatalf("CreateWorkgroup without a member: %v", err)
	}
	if members, err := s.Members(wg); err != nil || len(members) != 0 {
		t.Fatalf("want no members, got %v, %v", members, err)
	}

	var ve ValidationError
	for name, m := range map[string][2]string{
		"a space":          {"al ice", "pw123456"},
		"a backslash":      {`al\ice`, "pw123456"},
		"a short password": {"alice", "short"},
	} {
		if err := s.AddMember(r, wg, m[0], m[1]); !errors.As(err, &ve) {
			t.Errorf("%s: want a validation error, got %v", name, err)
		}
	}
	if err := s.AddMember(r, wg, " Alice ", "pw123456"); err != nil {
		t.Fatalf("AddMember: %v", err)
	}
	if err := s.AddMember(r, wg, "alice", "pw123456"); !errors.Is(err, stores.ErrAccountExists) {
		t.Errorf("the same name again: want ErrAccountExists, got %v", err)
	}
	if err := s.AddMember(r, wg, "bob.2", "pw123456"); err != nil {
		t.Fatalf("AddMember(bob.2): %v", err)
	}
	if members, _ := s.Members(wg); len(members) != 2 || members[0] != "alice" || members[1] != "bob.2" {
		t.Errorf("want alice and bob.2, got %v", members)
	}

	if err := s.SetMemberPassword(wg, "alice", "short"); !errors.As(err, &ve) {
		t.Errorf("a short new password: want a validation error, got %v", err)
	}
	if err := s.SetMemberPassword(wg, "alice", "newpass123"); err != nil {
		t.Fatalf("SetMemberPassword: %v", err)
	}
	if acc, err := db.FindAccount("alice", wg.UUID.String()); err != nil || !acc.CheckPassword("newpass123") {
		t.Errorf("want the new password, got %v", err)
	}
	if err := s.SetMemberPassword(wg, "nobody", "newpass123"); !errors.Is(err, stores.ErrAccountNotFound) {
		t.Errorf("an unknown member: want ErrAccountNotFound, got %v", err)
	}

	if err := s.RemoveMember(wg, "alice"); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	if members, _ := s.Members(wg); len(members) != 1 || members[0] != "bob.2" {
		t.Errorf("want bob.2 alone, got %v", members)
	}
	if _, err := s.WorkgroupOf(r.ID, wg.UUID.String()); err != nil {
		t.Errorf("WorkgroupOf: %v", err)
	}
	if _, err := s.WorkgroupOf(r.ID+1, wg.UUID.String()); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("another renter's workgroup: want ErrNotFound, got %v", err)
	}
	if _, err := s.WorkgroupOf(r.ID, "not-a-uuid"); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("not a UUID: want ErrNotFound, got %v", err)
	}
}

// TestPasswordReset verifies the reset by mailed token, once and in time.
func TestPasswordReset(t *testing.T) {
	s, _, _, _, r := newService(t)
	mailer := &recordingMailer{}
	s.SetMailer(mailer)
	ctx := context.Background()

	if err := s.RequestPasswordReset(ctx, "nobody@example.com"); err != nil || len(mailer.sent) != 0 {
		t.Fatalf("an unknown address: want nothing, got %v, %d mails", err, len(mailer.sent))
	}
	if err := s.RequestPasswordReset(ctx, "Alice@example.com"); err != nil {
		t.Fatalf("RequestPasswordReset: %v", err)
	}
	token := tokenOf(t, mailer.last(t), "/renter/reset/")

	if _, err := s.ResetPassword(ctx, token, "short"); err == nil {
		t.Error("a short password: want an error")
	}
	if _, err := s.ResetPassword(ctx, token, "newsecret"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if _, err := s.ResetPassword(ctx, token, "another1"); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("a used token: want ErrNotFound, got %v", err)
	}
	if _, err := s.Login(r.Email, "secret123"); !errors.Is(err, stores.ErrRenterLogin) {
		t.Errorf("the old password: want ErrRenterLogin, got %v", err)
	}
	if got, err := s.Login(r.Email, "newsecret"); err != nil || got.ID != r.ID {
		t.Errorf("the new password: want the renter, got %+v, %v", got, err)
	}
}
