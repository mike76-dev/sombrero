// Package service runs the hosted service on top of a Normal-mode server: plans
// as indexd quotas, renters as connect keys, and their workgroups' connections.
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
	"strings"
	"time"

	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/indexd/accounts"
)

var (
	// ErrNotFound is returned when indexd has no record of what was asked for.
	ErrNotFound = errors.New("not found on the indexer")
	// ErrIndexd is in every error of a request the indexd admin API did not answer well.
	ErrIndexd = errors.New("indexd admin API")
	// ErrKeyInUse is returned when a connect key cannot be deleted yet: an account
	// of it, deleted but not pruned by the indexer, remains.
	ErrKeyInUse = errors.New("the connect key is still in use at the indexer")
)

// Admin is what the service asks of the operator's indexd; Indexd is the real one.
type Admin interface {
	Quota(ctx context.Context, key string) (accounts.Quota, error)
	PutQuota(ctx context.Context, key string, req accounts.PutQuotaRequest) error
	CreateConnectKey(ctx context.Context, req accounts.AppConnectKeyRequest) (accounts.ConnectKey, error)
	ConnectKey(ctx context.Context, key string) (accounts.ConnectKey, error)
	UpdateConnectKey(ctx context.Context, req accounts.AppConnectKeyRequest) error
	DeleteConnectKey(ctx context.Context, key string) error
	AddPreAuthorizedKey(ctx context.Context, req accounts.PreAuthorizedKeyRequest) (accounts.PreAuthorizedKey, error)
	DeleteAccount(ctx context.Context, account proto.Account) error
	ExchangeRate(ctx context.Context, currency string) (float64, error)
}

// Indexd is a client of indexd's admin API, authenticated with its password.
type Indexd struct {
	address  string
	password string
	http     *http.Client
}

// NewIndexd returns a client of the admin API at the address, which is where
// indexd serves its UI: the API itself answers under /api, added here if absent.
func NewIndexd(address, password string) *Indexd {
	address = strings.TrimRight(address, "/")
	if !strings.HasSuffix(address, "/api") {
		address += "/api"
	}
	return &Indexd{
		address:  address,
		password: password,
		http:     &http.Client{Timeout: 30 * time.Second},
	}
}

// call sends the body, if any, and decodes the response into out, if any. A
// 404 is ErrNotFound; any other failure carries indexd's message.
func (c *Indexd) call(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to encode the request: %w", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.address+path, reader)
	if err != nil {
		return fmt.Errorf("failed to build the request: %w", err)
	}
	req.SetBasicAuth("", c.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrIndexd, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("failed to read the response: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, strings.TrimSpace(string(data)))
	case resp.StatusCode == http.StatusInternalServerError && bytes.Contains(data, []byte("key in use")):
		return fmt.Errorf("%w: %s", ErrKeyInUse, strings.TrimSpace(string(data)))
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return fmt.Errorf("%w: %s: %s", ErrIndexd, resp.Status, strings.TrimSpace(string(data)))
	case out != nil && len(bytes.TrimSpace(data)) > 0:
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("failed to decode the response: %w", err)
		}
	}
	return nil
}

// Quota is the quota with the key.
func (c *Indexd) Quota(ctx context.Context, key string) (q accounts.Quota, err error) {
	err = c.call(ctx, http.MethodGet, "/quotas/"+url.PathEscape(key), nil, &q)
	return
}

// PutQuota creates the quota or replaces its settings.
func (c *Indexd) PutQuota(ctx context.Context, key string, req accounts.PutQuotaRequest) error {
	return c.call(ctx, http.MethodPut, "/quotas/"+url.PathEscape(key), req, nil)
}

// CreateConnectKey makes a connect key under the request's quota; an empty
// key in the request lets indexd generate one.
func (c *Indexd) CreateConnectKey(ctx context.Context, req accounts.AppConnectKeyRequest) (k accounts.ConnectKey, err error) {
	err = c.call(ctx, http.MethodPost, "/apps/connect/keys", req, &k)
	return
}

// ConnectKey is the connect key with its pinned totals and remaining uses.
func (c *Indexd) ConnectKey(ctx context.Context, key string) (k accounts.ConnectKey, err error) {
	err = c.call(ctx, http.MethodGet, "/apps/connect/keys/"+url.PathEscape(key), nil, &k)
	return
}

// UpdateConnectKey moves the connect key to the request's quota and description.
func (c *Indexd) UpdateConnectKey(ctx context.Context, req accounts.AppConnectKeyRequest) error {
	return c.call(ctx, http.MethodPut, "/apps/connect/keys", req, nil)
}

// DeleteConnectKey deletes the connect key.
func (c *Indexd) DeleteConnectKey(ctx context.Context, key string) error {
	return c.call(ctx, http.MethodDelete, "/apps/connect/keys/"+url.PathEscape(key), nil, nil)
}

// AddPreAuthorizedKey registers a signed pre-authorized key request.
func (c *Indexd) AddPreAuthorizedKey(ctx context.Context, req accounts.PreAuthorizedKeyRequest) (k accounts.PreAuthorizedKey, err error) {
	err = c.call(ctx, http.MethodPost, "/apps/preauthorized/keys", req, &k)
	return
}

// DeleteAccount marks the account deleted, which releases its pinned data.
func (c *Indexd) DeleteAccount(ctx context.Context, account proto.Account) error {
	return c.call(ctx, http.MethodDelete, "/account/"+url.PathEscape(account.String()), nil, nil)
}

// ExchangeRate is the price of one siacoin in the currency, from indexd's explorer.
func (c *Indexd) ExchangeRate(ctx context.Context, currency string) (rate float64, err error) {
	err = c.call(ctx, http.MethodGet, "/explorer/exchange-rate/siacoin/"+url.PathEscape(strings.ToLower(currency)), nil, &rate)
	return
}

// AccountOf is the indexd account a connection's app key authenticates as.
func AccountOf(appKey types.PrivateKey) proto.Account {
	return proto.Account(appKey.PublicKey())
}
