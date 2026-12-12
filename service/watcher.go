package service

import (
	"context"
	"errors"
	"log"
	"math"
	"time"

	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/wallet"
)

const (
	// watchInterval is how often the receiving wallet is read.
	watchInterval = time.Minute
	// eventPage is how many events are read from walletd at a time.
	eventPage = 100
)

// Watch keeps the ledger in step with the receiving wallet, now and every
// interval, until the context ends.
func (s *Service) Watch(ctx context.Context) {
	if s.wallet == nil {
		return
	}
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	for {
		if err := s.watch(ctx, time.Now()); err != nil {
			log.Printf("Watcher: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// output is a siacoin output an event created, with the ID it has on the chain.
type output struct {
	ID      types.Hash256
	Address types.Address
	Value   types.Currency
}

// watch records the outputs on deposit addresses walletd reports, pending,
// seen or final by their confirmations, and forgets the pending ones it no
// longer reports. Confirmed events are read newest first, down to one recorded final.
func (s *Service) watch(ctx context.Context, now time.Time) error {
	deposits, err := s.store.DepositAddresses()
	if err != nil || len(deposits) == 0 {
		return err
	}
	unlock, final := s.cfg.Wallet.Confirmations()
	reported := map[types.Hash256]bool{}
	handle := func(ev wallet.Event) (known bool, err error) {
		for _, o := range eventOutputs(ev) {
			renter, ok := deposits[o.Address.String()]
			if !ok {
				continue
			}
			reported[o.ID] = true
			settled, err := s.recordOutput(ctx, ev, o, renter, unlock, final, now)
			if err != nil {
				return false, err
			}
			known = known || settled
		}
		return known, nil
	}

	unconfirmed, err := s.wallet.UnconfirmedEvents(ctx)
	if err != nil {
		return err
	}
	for _, ev := range unconfirmed {
		if _, err := handle(ev); err != nil {
			return err
		}
	}
	for offset := 0; ; offset += eventPage {
		events, err := s.wallet.Events(ctx, offset, eventPage)
		if err != nil {
			return err
		}
		done := false
		for _, ev := range events {
			known, err := handle(ev)
			if err != nil {
				return err
			}
			done = done || known
		}
		if done || len(events) < eventPage {
			break
		}
	}

	// A pending output walletd no longer reports has left the transaction pool.
	pending, err := s.store.PendingOutputs()
	if err != nil {
		return err
	}
	for _, p := range pending {
		if !reported[p.OutputID] {
			log.Printf("Watcher: the pending output %s of renter %d is gone", p.OutputID, p.Renter)
			if err := s.store.DeleteOutput(p.OutputID); err != nil {
				return err
			}
		}
	}
	return nil
}

// eventOutputs lists the siacoin outputs a transaction event created; other events create none for a renter.
func eventOutputs(ev wallet.Event) []output {
	var outputs []output
	switch data := ev.Data.(type) {
	case wallet.EventV1Transaction:
		for i, sco := range data.Transaction.SiacoinOutputs {
			outputs = append(outputs, output{ID: types.Hash256(data.Transaction.SiacoinOutputID(i)), Address: sco.Address, Value: sco.Value})
		}
	case wallet.EventV2Transaction:
		txn := types.V2Transaction(data)
		for i, sco := range txn.SiacoinOutputs {
			outputs = append(outputs, output{ID: types.Hash256(txn.SiacoinOutputID(types.TransactionID(ev.ID), i)), Address: sco.Address, Value: sco.Value})
		}
	}
	return outputs
}

// recordOutput brings the ledger entry of the output in line with the event
// that carries it, and reports whether the entry was final already.
func (s *Service) recordOutput(ctx context.Context, ev wallet.Event, o output, renter int, unlock, final uint64, now time.Time) (bool, error) {
	state := stores.LedgerPending
	switch {
	case ev.Confirmations >= final:
		state = stores.LedgerFinal
	case ev.Confirmations >= unlock:
		state = stores.LedgerSeen
	}
	e, err := s.store.Output(o.ID)
	switch {
	case errors.Is(err, stores.ErrNotFound):
		rate, err := s.exchangeRate(ctx)
		if err != nil {
			// Valued at first sight; without a rate the output waits for the next run.
			return false, nil
		}
		currency := s.cfg.Billing.Currency
		e = stores.LedgerEntry{OutputID: o.ID, TxnID: ev.ID, Renter: renter, Value: o.Value, Currency: currency, Rate: rate, FiatValue: fiatFor(o.Value, currency, rate), SeenAt: now}
		log.Printf("Watcher: renter %d received %s on %s", renter, o.Value, o.Address)
	case err != nil:
		return false, err
	case e.State == stores.LedgerFinal && state == stores.LedgerFinal && e.BlockID == ev.Index.ID:
		return true, nil
	case e.State != stores.LedgerPending && (state == stores.LedgerPending || e.BlockID != ev.Index.ID):
		// The block the output was seen in is gone: back to pending, undoing what it paid.
		if err := s.revert(ctx, &e, now); err != nil {
			return false, err
		}
	}
	e.State, e.Height, e.BlockID = state, ev.Index.Height, ev.Index.ID
	if state == stores.LedgerPending {
		e.Height, e.BlockID = 0, types.BlockID{}
	}
	if state == stores.LedgerFinal && e.FinalAt.IsZero() {
		e.FinalAt = now
	}
	if state != stores.LedgerPending && e.Invoice == 0 && e.Credit == 0 {
		if err := s.settle(ctx, &e, now); err != nil {
			return false, err
		}
	}
	return false, s.store.SaveOutput(e)
}

// settle matches a confirmed output to the renter's invoice a live quote names,
// or else to their oldest open invoice, paying it where the output covers it, with
// the surplus as credit; with no open invoice the whole value is credit.
func (s *Service) settle(ctx context.Context, e *stores.LedgerEntry, now time.Time) error {
	invoices, err := s.store.Invoices(e.Renter)
	if err != nil {
		return err
	}
	var target *stores.Invoice
	var quote stores.Quote
	for i := range invoices {
		inv := &invoices[i]
		if inv.Status != stores.InvoiceOpen && inv.Status != stores.InvoiceOverdue {
			continue
		}
		if q, err := s.store.LiveQuote(inv.ID, e.SeenAt); err == nil {
			target, quote = inv, q
			break
		} else if !errors.Is(err, stores.ErrNotFound) {
			return err
		}
		target = inv // the list is newest first, so the last open one is the oldest
	}
	if target == nil {
		e.Credit = e.FiatValue
		return s.store.AddCredit(e.Renter, e.FiatValue)
	}
	received, err := s.Received(*target)
	if err != nil {
		return err
	}
	open := target.Total - received
	e.Invoice = target.ID
	paid := e.FiatValue >= open
	if quote.ID != 0 {
		e.Quote = quote.ID
		factor := uint64(math.Round((100 - s.cfg.Wallet.ToleranceOrDefault()) * 10000))
		paid = paid || e.Value.Cmp(quote.Hastings.Mul64(factor).Div64(1000000)) >= 0
	}
	if !paid {
		return nil
	}
	if surplus := e.FiatValue - open; surplus > 0 {
		e.Credit = surplus
		if err := s.store.AddCredit(e.Renter, surplus); err != nil {
			return err
		}
	}
	if err := s.store.MarkInvoicePaid(target.ID, stores.PaidSiacoin, e.OutputID.String(), now); err != nil {
		return err
	}
	log.Printf("Watcher: the invoice %s is paid in Siacoin by the output %s", target.Number, e.OutputID)
	// The payment stands; a provisioning that fails here is tried again by the billing run.
	if err := s.reconcileRenter(ctx, e.Renter, now); err != nil {
		log.Printf("Watcher: the renter %d is not moved along yet: %v", e.Renter, err)
	}
	return nil
}

// revert undoes what a reorganised output paid for: its credit is taken back
// and the invoice it settled is opened again.
func (s *Service) revert(ctx context.Context, e *stores.LedgerEntry, now time.Time) error {
	log.Printf("Watcher: the output %s of renter %d was reorganised away", e.OutputID, e.Renter)
	if e.Credit > 0 {
		if err := s.store.AddCredit(e.Renter, -e.Credit); errors.Is(err, stores.ErrInsufficientCredit) {
			log.Printf("Watcher: the credit of the output %s is spent already and stays", e.OutputID)
		} else if err != nil {
			return err
		}
	}
	if e.Invoice != 0 {
		inv, err := s.store.Invoice(e.Invoice)
		if err != nil {
			return err
		}
		if inv.Status == stores.InvoicePaid && inv.PaidVia == stores.PaidSiacoin && inv.PaidReference == e.OutputID.String() {
			if err := s.store.ReopenInvoice(inv.ID); err != nil {
				return err
			}
			if err := s.reconcileRenter(ctx, inv.Renter, now); err != nil {
				return err
			}
		}
	}
	e.Invoice, e.Quote, e.Credit, e.FinalAt = 0, 0, 0, time.Time{}
	return nil
}
