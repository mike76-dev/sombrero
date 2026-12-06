package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/accounts"
)

// adminServer fakes indexd's admin API for the routes the client calls, checking
// the password on every request.
func adminServer(t *testing.T, quotas map[string]accounts.Quota) (*httptest.Server, *[]string) {
	t.Helper()
	var calls []string
	mux := http.NewServeMux()
	// As indexd does, the UI answers at the root and the API under /api.
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("<html>")) })
	mux.Handle("/api/", http.StripPrefix("/api", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if _, pw, ok := r.BasicAuth(); !ok || pw != "adminpw" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/quotas/"):
			q, ok := quotas[strings.TrimPrefix(r.URL.Path, "/quotas/")]
			if !ok {
				http.Error(w, "quota not found", http.StatusNotFound)
				return
			}
			json.NewEncoder(w).Encode(q)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/quotas/"):
			var req accounts.PutQuotaRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.FundTargetBytes == nil {
				http.Error(w, "fundTargetBytes is required", http.StatusBadRequest)
				return
			}
			key := strings.TrimPrefix(r.URL.Path, "/quotas/")
			quotas[key] = accounts.Quota{Key: key, Description: req.Description, MaxPinnedData: req.MaxPinnedData, TotalUses: req.TotalUses, FundTargetBytes: *req.FundTargetBytes}
		case r.Method == http.MethodPost && r.URL.Path == "/apps/preauthorized/keys":
			var req accounts.PreAuthorizedKeyRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if !req.PublicKey.VerifyHash(req.SigHash(), req.Signature) {
				http.Error(w, "invalid signature", http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(accounts.PreAuthorizedKey{PublicKey: req.PublicKey, ConnectKey: req.ConnectKey, TotalUses: req.TotalUses, RemainingUses: req.TotalUses, AllowedAppID: req.AllowedAppID})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/account/"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/explorer/exchange-rate/siacoin/eur":
			json.NewEncoder(w).Encode(0.0042)
		default:
			http.Error(w, "no such route", http.StatusTeapot)
		}
	})))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &calls
}

// TestIndexdClient verifies that the client authenticates, encodes the paths and
// bodies indexd expects, decodes what comes back, and maps a 404 to ErrNotFound.
func TestIndexdClient(t *testing.T) {
	ctx := context.Background()
	quotas := map[string]accounts.Quota{"default": {Key: "default", MaxPinnedData: 1e12, TotalUses: 5, FundTargetBytes: 4e9}}
	srv, calls := adminServer(t, quotas)

	if _, err := NewIndexd(srv.URL+"/", "wrong").Quota(ctx, "default"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a wrong password: want a 401 error, got %v", err)
	}
	if _, err := NewIndexd(srv.URL+"/api/", "adminpw").Quota(ctx, "default"); err != nil {
		t.Errorf("an address that names /api already: %v", err)
	}
	c := NewIndexd(srv.URL+"/", "adminpw")

	q, err := c.Quota(ctx, "default")
	if err != nil || q.FundTargetBytes != 4e9 || q.TotalUses != 5 {
		t.Errorf("Quota: want the default quota, got %+v, %v", q, err)
	}
	if _, err := c.Quota(ctx, "small"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing quota: want ErrNotFound, got %v", err)
	}
	fund := uint64(4e9)
	if err := c.PutQuota(ctx, "small", accounts.PutQuotaRequest{Description: "Small", MaxPinnedData: 50e9, TotalUses: 2, FundTargetBytes: &fund}); err != nil {
		t.Fatalf("PutQuota: %v", err)
	}
	if got := quotas["small"]; got.MaxPinnedData != 50e9 || got.TotalUses != 2 || got.Description != "Small" {
		t.Errorf("want the quota stored as sent, got %+v", got)
	}

	key := types.GeneratePrivateKey()
	appID := types.HashBytes([]byte("app"))
	req := accounts.PreAuthorizedKeyRequest{ConnectKey: "ck_1", Expiration: time.Now().Add(time.Hour), TotalUses: 1, AllowedAppID: &appID}
	req.Sign(key)
	pk, err := c.AddPreAuthorizedKey(ctx, req)
	if err != nil || pk.PublicKey != key.PublicKey() || pk.ConnectKey != "ck_1" || pk.AllowedAppID == nil || *pk.AllowedAppID != appID {
		t.Errorf("AddPreAuthorizedKey: want the key back, got %+v, %v", pk, err)
	}
	req.Signature[0] ^= 1
	if _, err := c.AddPreAuthorizedKey(ctx, req); err == nil || !strings.Contains(err.Error(), "invalid signature") {
		t.Errorf("a bad signature: want indexd's message, got %v", err)
	}

	appKey := types.GeneratePrivateKey()
	if err := c.DeleteAccount(ctx, AccountOf(appKey)); err != nil {
		t.Errorf("DeleteAccount: %v", err)
	}
	if want := "DELETE /account/" + AccountOf(appKey).String(); (*calls)[len(*calls)-1] != want {
		t.Errorf("want the account addressed as %s, got %s", want, (*calls)[len(*calls)-1])
	}

	if rate, err := c.ExchangeRate(ctx, "EUR"); err != nil || rate != 0.0042 {
		t.Errorf("ExchangeRate: want 0.0042, got %v, %v", rate, err)
	}
	if err := c.DeleteConnectKey(ctx, "ck_1"); err == nil || !strings.Contains(err.Error(), "418") {
		t.Errorf("an unexpected status: want it reported, got %v", err)
	}
}
