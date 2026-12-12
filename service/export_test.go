package service

import (
	"context"
	"time"

	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/coreutils/wallet"
)

// The test doubles of this package, exported for the end-to-end test in the
// service_test package, which drives the real renter area over them.
type (
	FakeAdmin    = fakeAdmin
	FakeWallet   = fakeWallet
	FakeStripe   = fakeStripe
	MailRecorder = recordingMailer
)

func NewFakeAdmin() *FakeAdmin                    { return newFakeAdmin() }
func NewFakeConnector() Connector                 { return &fakeConnector{} }
func ConfigFor(share string) stores.ServiceConfig { return testConfig(share) }

// Sent is every mail recorded so far, oldest first.
func (m *recordingMailer) Sent() []Message { return m.sent }

// Report sets what the wallet reports: the confirmed events, newest first, and the unconfirmed ones.
func (f *fakeWallet) Report(confirmed, unconfirmed []wallet.Event) {
	f.events, f.unconfirmed = confirmed, unconfirmed
}

// Answer sets the status every charge comes back with; empty means succeeded.
func (f *fakeStripe) Answer(status string) { f.status = status }

// Charges is every off-session charge asked for so far.
func (f *fakeStripe) Charges() []IntentParams { return f.intents }

// WatchOnce runs one pass of the wallet watcher at the time.
func (s *Service) WatchOnce(ctx context.Context, now time.Time) error { return s.watch(ctx, now) }

var (
	Payment  = payment
	Confirm  = confirm
	OutputOf = outputOf
)
