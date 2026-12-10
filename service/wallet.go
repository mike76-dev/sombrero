package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mike76-dev/sombrero/stores"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/wallet"
)

// ErrWalletd is in every error of a request walletd did not answer well.
var ErrWalletd = errors.New("walletd API")

// Wallet is what the service asks of walletd about the receiving wallet; Walletd is the real one.
type Wallet interface {
	AddAddress(ctx context.Context, address types.Address, description string) error
	Tip(ctx context.Context) (types.ChainIndex, error)
	Events(ctx context.Context, offset, limit int) ([]wallet.Event, error)
	UnconfirmedEvents(ctx context.Context) ([]wallet.Event, error)
}

// Walletd is a client of walletd's API for one wallet there.
type Walletd struct {
	address  string
	password string
	walletID string
	http     *http.Client
}

// NewWalletd returns a client of the walletd the config names.
func NewWalletd(cfg stores.WalletConfig) *Walletd {
	address := strings.TrimRight(cfg.Address, "/")
	if !strings.HasSuffix(address, "/api") {
		address += "/api"
	}
	return &Walletd{address: address, password: cfg.Password, walletID: cfg.WalletID, http: &http.Client{Timeout: 30 * time.Second}}
}

// AddAddress registers the address with the wallet, so that walletd reports what it receives.
func (w *Walletd) AddAddress(ctx context.Context, address types.Address, description string) error {
	body := struct {
		Address     types.Address `json:"address"`
		Description string        `json:"description"`
	}{address, description}
	return w.call(ctx, http.MethodPut, "/wallets/"+url.PathEscape(w.walletID)+"/addresses", body, nil)
}

// Tip is the chain index walletd is at.
func (w *Walletd) Tip(ctx context.Context) (tip types.ChainIndex, err error) {
	err = w.call(ctx, http.MethodGet, "/consensus/tip", nil, &tip)
	return
}

// Events lists the wallet's confirmed events, newest first, from the offset.
func (w *Walletd) Events(ctx context.Context, offset, limit int) (events []wallet.Event, err error) {
	path := "/wallets/" + url.PathEscape(w.walletID) + "/events?offset=" + strconv.Itoa(offset) + "&limit=" + strconv.Itoa(limit)
	err = w.call(ctx, http.MethodGet, path, nil, &events)
	return
}

// UnconfirmedEvents lists the wallet's events still in the transaction pool.
func (w *Walletd) UnconfirmedEvents(ctx context.Context) (events []wallet.Event, err error) {
	err = w.call(ctx, http.MethodGet, "/wallets/"+url.PathEscape(w.walletID)+"/events/unconfirmed", nil, &events)
	return
}

// call makes the request with the body, if any, and decodes the answer into out, if given.
func (w *Walletd) call(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to encode the request: %w", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, w.address+path, reader)
	if err != nil {
		return fmt.Errorf("failed to build the request: %w", err)
	}
	req.SetBasicAuth("", w.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := w.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWalletd, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("failed to read the response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w: %s: %s", ErrWalletd, resp.Status, strings.TrimSpace(string(data)))
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("failed to decode the response: %w", err)
		}
	}
	return nil
}
