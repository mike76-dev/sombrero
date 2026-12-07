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
		"a reserved handle":  {with(func(r *SignupRequest) { r.Handle = "admin" }), ErrHandleTaken},
		"the share's name":   {with(func(r *SignupRequest) { r.Handle = "shared" }), ErrHandleTaken},
		"another renter's":   {with(func(r *SignupRequest) { r.Handle = "acme" }), ErrHandleTaken},
		"a workgroup's name": {with(func(r *SignupRequest) { r.Handle = "taken" }), ErrHandleTaken},
		"another's address":  {with(func(r *SignupRequest) { r.Email = "alice@example.com" }), stores.ErrRenterExists},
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
	if m.To != "bob@example.com" || !strings.Contains(m.Subject, "confirm") {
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

	if err := s.ResetPassword(ctx, token, "short"); err == nil {
		t.Error("a short password: want an error")
	}
	if err := s.ResetPassword(ctx, token, "newsecret"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if err := s.ResetPassword(ctx, token, "another1"); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("a used token: want ErrNotFound, got %v", err)
	}
	if _, err := s.Login(r.Email, "secret123"); !errors.Is(err, stores.ErrRenterLogin) {
		t.Errorf("the old password: want ErrRenterLogin, got %v", err)
	}
	if got, err := s.Login(r.Email, "newsecret"); err != nil || got.ID != r.ID {
		t.Errorf("the new password: want the renter, got %+v, %v", got, err)
	}
}
