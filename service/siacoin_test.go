package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/wallet"
)

// fakeWallet is a walletd holding the addresses registered and the events to report.
type fakeWallet struct {
	addresses   []types.Address
	events      []wallet.Event // confirmed, newest first
	unconfirmed []wallet.Event
	fail        error
}

func (f *fakeWallet) AddAddress(_ context.Context, address types.Address, _ string) error {
	if f.fail != nil {
		return f.fail
	}
	f.addresses = append(f.addresses, address)
	return nil
}

func (f *fakeWallet) Tip(context.Context) (types.ChainIndex, error) {
	return types.ChainIndex{Height: 100, ID: types.BlockID{100}}, nil
}

func (f *fakeWallet) Events(_ context.Context, offset, limit int) ([]wallet.Event, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	if offset >= len(f.events) {
		return nil, nil
	}
	return f.events[offset:min(offset+limit, len(f.events))], nil
}

func (f *fakeWallet) UnconfirmedEvents(context.Context) ([]wallet.Event, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	return f.unconfirmed, nil
}

var nonce int

// payment is an event of a v2 transaction paying the value to the address, as
// walletd reports it at the confirmations in the block.
func payment(address types.Address, value types.Currency, height uint64, block types.BlockID, confirmations uint64) wallet.Event {
	nonce++
	txn := types.V2Transaction{SiacoinOutputs: []types.SiacoinOutput{{Address: address, Value: value}}, ArbitraryData: []byte(fmt.Sprint(nonce))}
	return wallet.Event{ID: types.Hash256(txn.ID()), Index: types.ChainIndex{Height: height, ID: block}, Confirmations: confirmations, Type: wallet.EventTypeV2Transaction, Data: wallet.EventV2Transaction(txn)}
}

// confirm is the event again, seen at the confirmations in the block.
func confirm(ev wallet.Event, height uint64, block types.BlockID, confirmations uint64) wallet.Event {
	ev.Index, ev.Confirmations = types.ChainIndex{Height: height, ID: block}, confirmations
	return ev
}

// outputOf is the ID of the one output of the payment event.
func outputOf(ev wallet.Event) types.Hash256 { return eventOutputs(ev)[0].ID }

// siacoinService is a service with a fake wallet and an active renter with an open invoice.
func siacoinService(t *testing.T) (*Service, *stores.Database, *fakeAdmin, *fakeWallet, stores.Renter, stores.Invoice) {
	t.Helper()
	s, db, admin, _, r := newService(t)
	fw := &fakeWallet{}
	if err := s.SetWallet(fw, wallet.NewSeedPhrase()); err != nil {
		t.Fatalf("SetWallet: %v", err)
	}
	ctx := context.Background()
	if err := db.SetRenterStatus(r.ID, stores.RenterActive); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	r, _ = db.Renter(r.ID)
	inv, err := s.IssueNextInvoice(ctx, r, at("2026-03-10T12:00:00Z"))
	if err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	return s, db, admin, fw, r, inv
}

// TestSiacoinPayment verifies the quote with the deposit address and the way of
// an output from pending through seen, which pays the invoice, to final.
func TestSiacoinPayment(t *testing.T) {
	s, db, _, fw, r, inv := siacoinService(t)
	ctx := context.Background()
	now := at("2026-03-10T12:30:00Z")

	q, err := s.QuoteSiacoin(ctx, r, inv, now)
	if err != nil {
		t.Fatalf("QuoteSiacoin: %v", err)
	}
	want := types.StandardUnlockHash(wallet.KeyFromSeed(&s.seed, 0).PublicKey())
	if q.Address != want.String() || len(fw.addresses) != 1 || fw.addresses[0] != want {
		t.Fatalf("want the first address of the seed registered, got %s, %v", q.Address, fw.addresses)
	}
	// 1071 cents at 0.004 per siacoin are 2,677.5 siacoins.
	if !q.Hastings.Equals(types.Siacoins(26775).Div64(10)) || q.Open != 1071 || q.Received != 0 || q.Rate != 0.004 || !q.ValidUntil.Equal(now.Add(30*time.Minute)) {
		t.Errorf("want the open amount quoted for 30 minutes, got %+v", q)
	}
	if again, err := s.QuoteSiacoin(ctx, r, inv, now.Add(10*time.Minute)); err != nil || !again.Hastings.Equals(q.Hastings) || !again.ValidUntil.Equal(q.ValidUntil) {
		t.Errorf("want the live quote repeated, got %+v, %v", again, err)
	}
	if stored, _ := db.Renter(r.ID); stored.DepositAddress != q.Address || stored.DepositIndex != 0 {
		t.Errorf("want the address on the renter, got %+v", stored)
	}

	// In the transaction pool: recorded, valued, nothing paid yet.
	ev := payment(want, q.Hastings, 0, types.BlockID{}, 0)
	fw.unconfirmed = []wallet.Event{ev}
	if err := s.watch(ctx, now.Add(time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	e, err := db.Output(outputOf(ev))
	if err != nil || e.State != stores.LedgerPending || e.FiatValue != 1071 || e.Rate != 0.004 || e.Renter != r.ID || e.Invoice != 0 {
		t.Fatalf("want the output pending at its value, got %+v, %v", e, err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoiceOpen {
		t.Errorf("want the invoice still open, got %s", got.Status)
	}

	// One confirmation: the invoice is paid and the renter unlocked.
	fw.unconfirmed, fw.events = nil, []wallet.Event{confirm(ev, 10, types.BlockID{10}, 1)}
	if err := s.watch(ctx, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	e, _ = db.Output(outputOf(ev))
	if e.State != stores.LedgerSeen || e.Invoice != inv.ID || e.Quote == 0 || e.Credit != 0 || e.Height != 10 {
		t.Errorf("want the output seen and matched to the invoice by the quote, got %+v", e)
	}
	got, _ := db.Invoice(inv.ID)
	if got.Status != stores.InvoicePaid || got.PaidVia != stores.PaidSiacoin || got.PaidReference != outputOf(ev).String() {
		t.Errorf("want the invoice paid in Siacoin by the output, got %+v", got)
	}

	// Six confirmations: final; a further run changes nothing.
	fw.events = []wallet.Event{confirm(ev, 10, types.BlockID{10}, 6)}
	for range 2 {
		if err := s.watch(ctx, now.Add(3*time.Minute)); err != nil {
			t.Fatalf("watch: %v", err)
		}
	}
	if e, _ = db.Output(outputOf(ev)); e.State != stores.LedgerFinal || e.FinalAt.IsZero() {
		t.Errorf("want the output final, got %+v", e)
	}
	if received, _ := s.Received(inv); received != 1071 {
		t.Errorf("want the whole amount received, got %d", received)
	}
}

// TestSiacoinMatching verifies a payment short of the invoice, the quote for the
// rest, a surplus as credit, and a payment with no invoice open at all.
func TestSiacoinMatching(t *testing.T) {
	s, db, _, fw, r, inv := siacoinService(t)
	ctx := context.Background()
	now := at("2026-03-10T12:30:00Z")
	q, err := s.QuoteSiacoin(ctx, r, inv, now)
	if err != nil {
		t.Fatalf("QuoteSiacoin: %v", err)
	}
	address, _ := types.ParseAddress(q.Address)

	// 1,000 siacoins are 400 cents: short of 1071, so the invoice stays open.
	short := payment(address, types.Siacoins(1000), 10, types.BlockID{10}, 1)
	fw.events = []wallet.Event{short}
	if err := s.watch(ctx, now.Add(time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if e, _ := db.Output(outputOf(short)); e.State != stores.LedgerSeen || e.Invoice != inv.ID || e.Credit != 0 || e.FiatValue != 400 {
		t.Errorf("want the short payment matched to the invoice, got %+v", e)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoiceOpen {
		t.Errorf("want the invoice open after a short payment, got %s", got.Status)
	}
	// The first quote is still within its window, but no longer for the amount open.
	rest, err := s.QuoteSiacoin(ctx, r, inv, now.Add(10*time.Minute))
	if err != nil || rest.Open != 671 || rest.Received != 400 || !rest.Hastings.Equals(types.Siacoins(16775).Div64(10)) || !rest.ValidUntil.Equal(now.Add(40*time.Minute)) {
		t.Fatalf("want the rest quoted anew, got %+v, %v", rest, err)
	}

	// Paying the rest, within the tolerance of one percent, settles it.
	almost := rest.Hastings.Mul64(995).Div64(1000)
	final := payment(address, almost, 11, types.BlockID{11}, 1)
	fw.events = []wallet.Event{final, short}
	if err := s.watch(ctx, now.Add(20*time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoicePaid || got.PaidReference != outputOf(final).String() {
		t.Errorf("want the invoice paid by the second output, got %+v", got)
	}

	// The next invoice, overpaid: the surplus is credit.
	next, err := s.IssueNextInvoice(ctx, r, now)
	if err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	over := payment(address, types.Siacoins(3000), 12, types.BlockID{12}, 1) // 1200 cents
	fw.events = []wallet.Event{over, final, short}
	if err := s.watch(ctx, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if e, _ := db.Output(outputOf(over)); e.Invoice != next.ID || e.Credit != 129 {
		t.Errorf("want the surplus of 129 as credit, got %+v", e)
	}
	if got, _ := db.Renter(r.ID); got.Credit != 129 {
		t.Errorf("want 129 of credit on the renter, got %d", got.Credit)
	}
	if got, _ := db.Invoice(next.ID); got.Status != stores.InvoicePaid {
		t.Errorf("want the next invoice paid, got %s", got.Status)
	}

	// Nothing open: the whole payment is credit.
	gift := payment(address, types.Siacoins(10), 13, types.BlockID{13}, 1) // 4 cents
	fw.events = []wallet.Event{gift, over, final, short}
	if err := s.watch(ctx, now.Add(3*time.Hour)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if e, _ := db.Output(outputOf(gift)); e.Invoice != 0 || e.Credit != 4 {
		t.Errorf("want the payment as credit, got %+v", e)
	}
	if got, _ := db.Renter(r.ID); got.Credit != 133 {
		t.Errorf("want 133 of credit on the renter, got %d", got.Credit)
	}
}

// TestSiacoinReorg verifies that an output whose block is gone undoes its
// payment, pays again once confirmed anew, and that a vanished pending output is forgotten.
func TestSiacoinReorg(t *testing.T) {
	s, db, _, fw, r, inv := siacoinService(t)
	ctx := context.Background()
	now := at("2026-03-10T12:30:00Z")
	q, err := s.QuoteSiacoin(ctx, r, inv, now)
	if err != nil {
		t.Fatalf("QuoteSiacoin: %v", err)
	}
	address, _ := types.ParseAddress(q.Address)

	over := payment(address, types.Siacoins(3000), 10, types.BlockID{10}, 1)
	fw.events = []wallet.Event{over}
	if err := s.watch(ctx, now.Add(time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoicePaid {
		t.Fatalf("want the invoice paid, got %s", got.Status)
	}

	// Back in the pool: the invoice reopens and the credit goes.
	fw.events, fw.unconfirmed = nil, []wallet.Event{confirm(over, 0, types.BlockID{}, 0)}
	if err := s.watch(ctx, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if e, _ := db.Output(outputOf(over)); e.State != stores.LedgerPending || e.Invoice != 0 || e.Credit != 0 {
		t.Errorf("want the output pending again and unmatched, got %+v", e)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoiceOpen || got.PaidVia != "" {
		t.Errorf("want the invoice open again, got %+v", got)
	}
	if got, _ := db.Renter(r.ID); got.Credit != 0 {
		t.Errorf("want the credit taken back, got %d", got.Credit)
	}

	// Confirmed in another block: paid again.
	fw.events, fw.unconfirmed = []wallet.Event{confirm(over, 11, types.BlockID{11}, 1)}, nil
	if err := s.watch(ctx, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoicePaid {
		t.Errorf("want the invoice paid again, got %s", got.Status)
	}
	if got, _ := db.Renter(r.ID); got.Credit != 129 {
		t.Errorf("want the credit back, got %d", got.Credit)
	}

	// A pending output walletd stops reporting is forgotten.
	lost := payment(address, types.Siacoins(10), 0, types.BlockID{}, 0)
	fw.unconfirmed = []wallet.Event{lost}
	if err := s.watch(ctx, now.Add(4*time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if _, err := db.Output(outputOf(lost)); err != nil {
		t.Fatalf("want the lost output recorded first, got %v", err)
	}
	fw.unconfirmed = nil
	if err := s.watch(ctx, now.Add(5*time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if _, err := db.Output(outputOf(lost)); !errors.Is(err, stores.ErrNotFound) {
		t.Errorf("want the lost output forgotten, got %v", err)
	}
}

// TestSiacoinRate verifies that quoting stops without a rate, and goes on with
// the last one known while it is young.
func TestSiacoinRate(t *testing.T) {
	s, db, admin, _, r, inv := siacoinService(t)
	ctx := context.Background()
	now := at("2026-03-10T12:30:00Z")

	admin.rateErr = errors.New("explorer down")
	if _, err := s.QuoteSiacoin(ctx, r, inv, now); !errors.Is(err, ErrRateStale) {
		t.Fatalf("no rate ever: want ErrRateStale, got %v", err)
	}
	admin.rateErr = nil
	if _, err := s.QuoteSiacoin(ctx, r, inv, now); err != nil {
		t.Fatalf("QuoteSiacoin: %v", err)
	}
	admin.rateErr = errors.New("explorer down")
	next, err := s.IssueNextInvoice(ctx, r, now)
	if err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	if q, err := s.QuoteSiacoin(ctx, r, next, now); err != nil || q.Rate != 0.004 {
		t.Errorf("want the last rate used while young, got %+v, %v", q, err)
	}
	s.ratedAt = time.Now().Add(-2 * time.Hour)
	third, _ := s.IssueNextInvoice(ctx, r, now)
	if _, err := s.QuoteSiacoin(ctx, r, third, now); !errors.Is(err, ErrRateStale) {
		t.Errorf("a stale rate: want ErrRateStale, got %v", err)
	}
	if _, err := db.Renter(r.ID); err != nil {
		t.Fatal(err)
	}
}

// TestHastings verifies the conversions between hastings and the currency.
func TestHastings(t *testing.T) {
	if got := hastingsFor(1071, "EUR", 0.004); !got.Equals(types.Siacoins(26775).Div64(10)) {
		t.Errorf("hastingsFor(10.71 EUR at 0.004): want 2677.5 SC, got %s", got)
	}
	if got := hastingsFor(1, "EUR", 0.003); got.Cmp(types.Siacoins(3)) <= 0 || got.Cmp(types.Siacoins(4)) >= 0 {
		t.Errorf("hastingsFor(0.01 EUR at 0.003): want a third of ten siacoins, got %s", got)
	}
	if got := fiatFor(types.Siacoins(3000), "EUR", 0.004); got != 1200 {
		t.Errorf("fiatFor(3000 SC at 0.004): want 1200 cents, got %d", got)
	}
	if got := fiatFor(types.Siacoins(1), "JPY", 0.6); got != 1 {
		t.Errorf("fiatFor(1 SC at 0.6 JPY): want 1 yen, got %d", got)
	}
	if got := fiatFor(hastingsFor(1071, "EUR", 0.0031415926), "EUR", 0.0031415926); got != 1071 {
		t.Errorf("want the conversions to round-trip, got %d", got)
	}
}

// TestSiacoinProvisioningFailure verifies that a payment stands when the indexer
// refuses the provisioning it triggers: the output is matched, nothing is credited
// twice, and the billing run activates the renter later.
func TestSiacoinProvisioningFailure(t *testing.T) {
	s, db, admin, _, r := newService(t)
	fw := &fakeWallet{}
	if err := s.SetWallet(fw, wallet.NewSeedPhrase()); err != nil {
		t.Fatalf("SetWallet: %v", err)
	}
	ctx := context.Background()
	now := at("2026-03-10T12:30:00Z")
	if err := db.SetRenterStatus(r.ID, stores.RenterAwaitingPayment); err != nil {
		t.Fatalf("SetRenterStatus: %v", err)
	}
	r, _ = db.Renter(r.ID)
	inv, err := s.IssueNextInvoice(ctx, r, now)
	if err != nil {
		t.Fatalf("IssueNextInvoice: %v", err)
	}
	q, err := s.QuoteSiacoin(ctx, r, inv, now)
	if err != nil {
		t.Fatalf("QuoteSiacoin: %v", err)
	}
	address, _ := types.ParseAddress(q.Address)

	admin.fail = errors.New("indexd is down")
	ev := payment(address, q.Hastings, 10, types.BlockID{10}, 1)
	fw.events = []wallet.Event{ev}
	for range 2 {
		if err := s.watch(ctx, now.Add(time.Minute)); err != nil {
			t.Fatalf("watch: %v", err)
		}
	}
	if got, _ := db.Invoice(inv.ID); got.Status != stores.InvoicePaid {
		t.Errorf("want the invoice paid regardless, got %s", got.Status)
	}
	if e, _ := db.Output(outputOf(ev)); e.Invoice != inv.ID || e.Credit != 0 {
		t.Errorf("want the output matched to the invoice without credit, got %+v", e)
	}
	if got, _ := db.Renter(r.ID); got.Status != stores.RenterAwaitingPayment || got.Credit != 0 {
		t.Errorf("want the renter still awaiting the provisioning with no credit, got %+v", got)
	}

	admin.fail = nil
	if err := s.Bill(ctx, now.Add(time.Hour)); err != nil {
		t.Fatalf("Bill: %v", err)
	}
	if got, _ := db.Renter(r.ID); got.Status != stores.RenterActive {
		t.Errorf("want the renter active once the indexer answers, got %s", got.Status)
	}
}

// TestVoidPartialPayment verifies that what was paid in Siacoin towards a voided
// invoice becomes credit, once, and is not matched again.
func TestVoidPartialPayment(t *testing.T) {
	s, db, _, fw, r, inv := siacoinService(t)
	ctx := context.Background()
	now := at("2026-03-10T12:30:00Z")
	q, err := s.QuoteSiacoin(ctx, r, inv, now)
	if err != nil {
		t.Fatalf("QuoteSiacoin: %v", err)
	}
	address, _ := types.ParseAddress(q.Address)
	short := payment(address, types.Siacoins(1000), 10, types.BlockID{10}, 1) // 400 cents
	fw.events = []wallet.Event{short}
	if err := s.watch(ctx, now.Add(time.Minute)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if err := s.VoidInvoice(ctx, inv.ID, now.Add(time.Hour)); err != nil {
		t.Fatalf("VoidInvoice: %v", err)
	}
	if e, _ := db.Output(outputOf(short)); e.Invoice != 0 || e.Credit != 400 {
		t.Errorf("want the short payment turned into credit, got %+v", e)
	}
	if got, _ := db.Renter(r.ID); got.Credit != 400 {
		t.Errorf("want 400 of credit on the renter, got %d", got.Credit)
	}
	if err := s.watch(ctx, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("watch: %v", err)
	}
	if got, _ := db.Renter(r.ID); got.Credit != 400 {
		t.Errorf("want the credit given once, got %d", got.Credit)
	}
}
