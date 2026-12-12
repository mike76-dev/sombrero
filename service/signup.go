package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/mike76-dev/sombrero/stores"
)

var (
	// ErrSignupClosed is returned when the service takes no new renters.
	ErrSignupClosed = errors.New("the signup is closed")
	// ErrHandleTaken is returned for a handle that is reserved or in use.
	ErrHandleTaken = errors.New("this handle is taken")
	// ErrSignupTaken is what a signup is told when the handle or the address is in
	// use, without saying which, so that the addresses registered stay unknown.
	ErrSignupTaken = errors.New("the handle or the e-mail address is already in use")
)

// ValidationError says what is wrong with a signup or a password; its text is for the renter.
type ValidationError string

func (e ValidationError) Error() string { return string(e) }

// The lives of the mailed tokens.
const (
	verifyTokenLife = 24 * time.Hour
	resetTokenLife  = time.Hour
)

// minPasswordLength is the least a renter's password may have.
const minPasswordLength = 8

// reservedHandles are the handles no renter may take, since they name something
// else on the server or would in a mail address.
var reservedHandles = map[string]bool{
	"admin": true, "api": true, "dav": true, "files": true, "mail": true, "renter": true,
	"root": true, "sombrero": true, "support": true, "www": true,
}

// countryPattern is a two-letter country code, as the signup form sends it.
var countryPattern = regexp.MustCompile(`^[A-Za-z]{2}$`)

// SignupRequest is what a renter gives to sign up.
type SignupRequest struct {
	Email          string `json:"email"`
	Password       string `json:"password"`
	Plan           string `json:"plan"`
	Handle         string `json:"handle"`
	BillingName    string `json:"billingName"`
	BillingAddress string `json:"billingAddress"`
	Country        string `json:"country"`
	TaxID          string `json:"taxID"`
	AcceptTerms    bool   `json:"acceptTerms"`
}

// Plans lists the plans, cheapest first, the retired ones marked as such: a
// renter on one of those still has to see it, though nobody may move to it.
func (s *Service) Plans() ([]stores.Plan, error) {
	return s.store.Plans()
}

// Signup creates the renter as pending and mails them the link that verifies
// the address. What is wrong with the request is a ValidationError.
func (s *Service) Signup(ctx context.Context, req SignupRequest) (stores.Renter, error) {
	if !s.cfg.Signup {
		return stores.Renter{}, ErrSignupClosed
	}
	req.Email = stores.NormalizeEmail(req.Email)
	req.Handle = strings.ToLower(strings.TrimSpace(req.Handle))
	req.Country = strings.ToUpper(strings.TrimSpace(req.Country))
	req.BillingName = strings.TrimSpace(req.BillingName)
	req.BillingAddress = strings.TrimSpace(req.BillingAddress)
	req.TaxID = strings.TrimSpace(req.TaxID)

	if a, err := mail.ParseAddress(req.Email); err != nil || a.Address != req.Email {
		return stores.Renter{}, ValidationError("the e-mail address is not valid")
	}
	if err := checkPassword(req.Password); err != nil {
		return stores.Renter{}, err
	}
	if plan, err := s.store.Plan(req.Plan); err != nil || !plan.Active {
		return stores.Renter{}, ValidationError("the plan is not offered")
	}
	if req.BillingName == "" || req.BillingAddress == "" {
		return stores.Renter{}, ValidationError("the billing name and address are required")
	}
	if !countryPattern.MatchString(req.Country) {
		return stores.Renter{}, ValidationError("the country is required")
	}
	if !req.AcceptTerms {
		return stores.Renter{}, ValidationError("the terms have to be accepted")
	}
	if err := s.checkHandle(req.Handle); errors.Is(err, ErrHandleTaken) {
		return stores.Renter{}, ErrSignupTaken
	} else if err != nil {
		return stores.Renter{}, err
	}

	r, err := s.store.CreateRenter(stores.Renter{
		Email: req.Email, Handle: req.Handle, Plan: req.Plan,
		BillingName: req.BillingName, BillingAddress: req.BillingAddress, Country: req.Country, TaxID: req.TaxID,
		TermsVersion: s.cfg.TermsVersion, TermsAcceptedAt: time.Now(),
	}, req.Password)
	if errors.Is(err, stores.ErrRenterExists) {
		return stores.Renter{}, ErrSignupTaken
	} else if err != nil {
		return stores.Renter{}, err
	}
	log.Printf("Service: renter %s signed up for the plan %s", r.Handle, r.Plan)
	if err := s.sendVerification(ctx, r); err != nil {
		return r, err
	}
	return r, nil
}

// checkHandle refuses a handle that is malformed, reserved or already a name on the server.
func (s *Service) checkHandle(handle string) error {
	if !handlePattern.MatchString(handle) {
		return stores.ErrInvalidHandle
	}
	if reservedHandles[handle] || handle == s.cfg.Share {
		return ErrHandleTaken
	}
	if _, err := s.store.RenterByHandle(handle); err == nil {
		return ErrHandleTaken
	} else if !errors.Is(err, stores.ErrNotFound) {
		return err
	}
	if wg, err := s.store.FindWorkgroupByName(handle); err != nil {
		return err
	} else if wg.ID != 0 {
		return ErrHandleTaken
	}
	return nil
}

// handlePattern is what a handle may be, as the store has it.
var handlePattern = regexp.MustCompile(`^[a-z0-9]{3,20}$`)

// checkPassword refuses a password too short to be one.
func checkPassword(password string) error {
	if len(password) < minPasswordLength {
		return ValidationError(fmt.Sprintf("the password needs at least %d characters", minPasswordLength))
	}
	return nil
}

// sendVerification mails the renter the link that verifies their address.
func (s *Service) sendVerification(ctx context.Context, r stores.Renter) error {
	token, err := s.store.CreateRenterToken(r.ID, stores.TokenVerify, verifyTokenLife)
	if err != nil {
		return err
	}
	body := fmt.Sprintf("A subscription was requested with this e-mail address.\n\nPlease confirm the address by opening the following link within 24 hours:\n\n%s\n\nIf the subscription was not requested by you, no action is required.\n",
		s.link("/renter/verify/"+token))
	return s.mailer.Send(ctx, Message{To: r.Email, Subject: "Confirmation of your e-mail address", Body: body})
}

// ResendVerification mails a renter who has not verified their address a fresh
// link. An unknown or verified address is left alone, and not told apart.
func (s *Service) ResendVerification(ctx context.Context, email string) error {
	r, err := s.store.RenterByEmail(email)
	if errors.Is(err, stores.ErrNotFound) || (err == nil && !r.EmailVerifiedAt.IsZero()) {
		return nil
	} else if err != nil {
		return err
	}
	return s.sendVerification(ctx, r)
}

// VerifyEmail takes the token from the verification link. The first time it
// moves the renter on to awaiting payment and issues the first invoice.
func (s *Service) VerifyEmail(ctx context.Context, token string, now time.Time) (stores.Renter, error) {
	r, err := s.store.ConsumeRenterToken(token, stores.TokenVerify)
	if err != nil {
		return stores.Renter{}, err
	}
	if err := s.store.VerifyRenterEmail(r.ID); err != nil {
		return stores.Renter{}, err
	}
	if r.Status != stores.RenterPending {
		return s.store.Renter(r.ID)
	}
	if err := s.store.SetRenterStatus(r.ID, stores.RenterAwaitingPayment); err != nil {
		return stores.Renter{}, err
	}
	log.Printf("Service: renter %s verified their e-mail address", r.Handle)
	y, m, d := now.UTC().Date()
	inv, err := s.issueInvoice(ctx, r, time.Date(y, m, d, 0, 0, 0, 0, time.UTC), now)
	if err != nil {
		return stores.Renter{}, err
	}
	if err := s.sendInvoice(ctx, r, inv); err != nil {
		log.Printf("Service: failed to mail the invoice %s to %s: %v", inv.Number, r.Handle, err)
	}
	return s.store.Renter(r.ID)
}

// sendInvoice mails the renter where to pay the invoice.
func (s *Service) sendInvoice(ctx context.Context, r stores.Renter, inv stores.Invoice) error {
	body := fmt.Sprintf("Invoice %s over %s has been issued.\n\nIt can be viewed and paid at the following address:\n\n%s\n\nThe invoice is due on %s.\n",
		inv.Number, money(inv.Total, inv.Currency), s.link("/renter/invoices/"+inv.Number), inv.DueAt.UTC().Format("2 January 2006"))
	return s.mailer.Send(ctx, Message{To: r.Email, Subject: "Invoice " + inv.Number, Body: body})
}

// RequestPasswordReset mails the renter a link to set a new password. An
// unknown address is left alone, and not told apart.
func (s *Service) RequestPasswordReset(ctx context.Context, email string) error {
	r, err := s.store.RenterByEmail(email)
	if errors.Is(err, stores.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	token, err := s.store.CreateRenterToken(r.ID, stores.TokenReset, resetTokenLife)
	if err != nil {
		return err
	}
	body := fmt.Sprintf("A new password for the renter area was requested for this e-mail address.\n\nIt can be set by opening the following link within one hour:\n\n%s\n\nIf the request was not made by you, no action is required; the current password remains valid.\n",
		s.link("/renter/reset/"+token))
	return s.mailer.Send(ctx, Message{To: r.Email, Subject: "Set a new password", Body: body})
}

// ResetPassword takes the token from the reset link, sets the password and
// returns the renter, whose sessions the caller ends.
func (s *Service) ResetPassword(ctx context.Context, token, password string) (stores.Renter, error) {
	if err := checkPassword(password); err != nil {
		return stores.Renter{}, err
	}
	r, err := s.store.ConsumeRenterToken(token, stores.TokenReset)
	if err != nil {
		return stores.Renter{}, err
	}
	return r, s.store.SetRenterPassword(r.ID, password)
}

// Login returns the renter the credentials belong to, or stores.ErrRenterLogin.
func (s *Service) Login(email, password string) (stores.Renter, error) {
	return s.store.AuthenticateRenter(email, password)
}

// Renter is the renter with the ID, as the store has them now.
func (s *Service) Renter(id int) (stores.Renter, error) {
	return s.store.Renter(id)
}

// link is where a path of the renter area is reached from outside.
func (s *Service) link(path string) string {
	return strings.TrimSuffix(s.cfg.PublicURL, "/") + path
}
