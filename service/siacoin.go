package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"
	"strconv"
	"time"

	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/wallet"
)

var (
	// ErrSiacoinOff is returned when no wallet is configured to receive Siacoin.
	ErrSiacoinOff = errors.New("Siacoin payments are not offered")
	// ErrRateStale is returned when no exchange rate young enough is known to quote at.
	ErrRateStale = errors.New("the exchange rate is not available at the moment")
)

// SiacoinQuote is what a renter pays in siacoins for the rest of an invoice:
// the address, the amount at the rate, and how long the quote holds. Open and
// Received are in the invoice's currency.
type SiacoinQuote struct {
	Address    string         `json:"address"`
	Hastings   types.Currency `json:"hastings"`
	Rate       float64        `json:"rate"`
	Open       int64          `json:"open"`
	Received   int64          `json:"received"`
	ValidUntil time.Time      `json:"validUntil"`
}

// SiacoinOffered says whether invoices can be paid in Siacoin.
func (s *Service) SiacoinOffered() bool { return s.wallet != nil }

// SetWallet replaces the walletd and the seed the deposit addresses derive from.
func (s *Service) SetWallet(w Wallet, seedPhrase string) error {
	if err := wallet.SeedFromPhrase(&s.seed, seedPhrase); err != nil {
		return err
	}
	s.wallet = w
	return nil
}

// depositAddress is the renter's deposit address, derived from the next index of
// the seed and registered with walletd the first time it is asked for.
func (s *Service) depositAddress(ctx context.Context, r stores.Renter) (stores.Renter, error) {
	if r.DepositAddress != "" {
		return r, nil
	}
	assigned, err := s.store.AssignDepositAddress(r.ID, func(index uint64) (string, error) {
		key := wallet.KeyFromSeed(&s.seed, index)
		address := types.StandardUnlockHash(key.PublicKey())
		if err := s.wallet.AddAddress(ctx, address, r.Handle); err != nil {
			return "", fmt.Errorf("failed to register the deposit address: %w", err)
		}
		return address.String(), nil
	})
	if errors.Is(err, stores.ErrDepositAssigned) {
		return s.store.Renter(r.ID)
	}
	return assigned, err
}

// exchangeRate is the price of a siacoin in the service's currency from the
// indexer's explorer, or the last one known while it is younger than the stale limit.
func (s *Service) exchangeRate(ctx context.Context) (float64, error) {
	currency := s.cfg.Billing.Currency
	rate, err := s.indexd.ExchangeRate(ctx, currency)
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	if err == nil && rate > 0 {
		s.rate, s.ratedAt = rate, time.Now()
		return rate, nil
	}
	if s.rate > 0 && time.Since(s.ratedAt) < s.cfg.Wallet.RateStaleAfter.Or(stores.DefaultRateStaleAfter) {
		return s.rate, nil
	}
	log.Printf("Service: no exchange rate for %s is available: %v", currency, err)
	return 0, fmt.Errorf("%w: %v", ErrRateStale, err)
}

// Received is what has been paid on the invoice so far, in its currency, by the
// outputs confirmed at least once, less what went to credit.
func (s *Service) Received(inv stores.Invoice) (int64, error) {
	outputs, err := s.store.InvoiceOutputs(inv.ID)
	if err != nil {
		return 0, err
	}
	var sum int64
	for _, o := range outputs {
		if o.State != stores.LedgerPending {
			sum += o.FiatValue - o.Credit
		}
	}
	return sum, nil
}

// QuoteSiacoin quotes the rest of the invoice in siacoins at the current rate,
// good for the quote window; a quote still live is repeated.
func (s *Service) QuoteSiacoin(ctx context.Context, r stores.Renter, inv stores.Invoice, now time.Time) (SiacoinQuote, error) {
	if s.wallet == nil {
		return SiacoinQuote{}, ErrSiacoinOff
	}
	if inv.Status != stores.InvoiceOpen && inv.Status != stores.InvoiceOverdue {
		return SiacoinQuote{}, ValidationError("the invoice is not open")
	}
	r, err := s.depositAddress(ctx, r)
	if err != nil {
		return SiacoinQuote{}, err
	}
	received, err := s.Received(inv)
	if err != nil {
		return SiacoinQuote{}, err
	}
	q := SiacoinQuote{Address: r.DepositAddress, Open: inv.Total - received, Received: received}
	if q.Open <= 0 {
		return SiacoinQuote{}, ValidationError("the invoice is covered by the payments received")
	}
	// A live quote stands while it is for the amount still open; a payment in
	// between leaves a remainder that is quoted anew.
	live, err := s.store.LiveQuote(inv.ID, now)
	if err == nil && live.Hastings.Equals(hastingsFor(q.Open, inv.Currency, live.Rate)) {
		q.Hastings, q.Rate, q.ValidUntil = live.Hastings, live.Rate, live.ValidUntil
		return q, nil
	} else if err != nil && !errors.Is(err, stores.ErrNotFound) {
		return SiacoinQuote{}, err
	}
	rate, err := s.exchangeRate(ctx)
	if err != nil {
		return SiacoinQuote{}, err
	}
	stored, err := s.store.AddQuote(inv.ID, hastingsFor(q.Open, inv.Currency, rate), rate, now.Add(s.cfg.Wallet.QuoteWindow.Or(stores.DefaultQuoteWindow)))
	if err != nil {
		return SiacoinQuote{}, err
	}
	q.Hastings, q.Rate, q.ValidUntil = stored.Hastings, stored.Rate, stored.ValidUntil
	return q, nil
}

// hastingsFor converts an amount in the smallest unit of the currency to
// hastings at the rate, a siacoin's price in the currency, rounded up.
func hastingsFor(amount int64, code string, rate float64) types.Currency {
	if amount <= 0 || rate <= 0 {
		return types.ZeroCurrency
	}
	h := new(big.Rat).SetFrac(big.NewInt(amount), pow10(scale(code)))
	h.Quo(h, ratOf(rate))
	h.Mul(h, new(big.Rat).SetInt(types.HastingsPerSiacoin.Big()))
	n, rem := new(big.Int).QuoRem(h.Num(), h.Denom(), new(big.Int))
	if rem.Sign() > 0 {
		n.Add(n, big.NewInt(1))
	}
	return currencyOf(n)
}

// fiatFor values hastings in the smallest unit of the currency at the rate, rounded half up.
func fiatFor(h types.Currency, code string, rate float64) int64 {
	v := new(big.Rat).SetFrac(h.Big(), types.HastingsPerSiacoin.Big())
	v.Mul(v, ratOf(rate))
	v.Mul(v, new(big.Rat).SetInt(pow10(scale(code))))
	n, rem := new(big.Int).QuoRem(v.Num(), v.Denom(), new(big.Int))
	if rem.Mul(rem, big.NewInt(2)).Cmp(v.Denom()) >= 0 {
		n.Add(n, big.NewInt(1))
	}
	return n.Int64()
}

// ratOf is the rate as the exact decimal it prints as, not the binary float it is held as.
func ratOf(rate float64) *big.Rat {
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(rate, 'f', -1, 64))
	if !ok {
		return new(big.Rat).SetFloat64(rate)
	}
	return r
}

// pow10 is ten to the power of n as a big integer.
func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// currencyOf is the non-negative big integer as a currency, capped at the largest one.
func currencyOf(n *big.Int) types.Currency {
	if n.Sign() <= 0 {
		return types.ZeroCurrency
	}
	if n.BitLen() > 128 {
		return types.MaxCurrency
	}
	mask := new(big.Int).SetUint64(^uint64(0))
	lo := new(big.Int).And(n, mask).Uint64()
	hi := new(big.Int).Rsh(n, 64).Uint64()
	return types.NewCurrency(lo, hi)
}
