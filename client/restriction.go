package client

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrRestricted fails a write for a renter held to reading until an open invoice is settled.
var ErrRestricted = errors.New("the subscription is restricted to reading")

// Restricter is the part of a client that can refuse a write before any data is read.
type Restricter interface {
	// Restricted reports whether the writes of the connection's renter are refused right now.
	Restricted(ctx context.Context) (bool, error)
}

// How long a renter's standing is trusted before the store is asked again.
const restrictionTTL = time.Minute

// restriction remembers whether the renter may write, so that the store is not
// asked on every chunk. The zero value is ready to use and asks on the first call.
type restriction struct {
	mu         sync.Mutex
	checked    time.Time
	restricted bool
}

// get returns the remembered answer while it is fresh, and fetches it anew otherwise.
func (r *restriction) get(fetch func() (bool, error)) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.checked) < restrictionTTL {
		return r.restricted, nil
	}
	restricted, err := fetch()
	if err != nil {
		return false, err
	}
	r.restricted, r.checked = restricted, time.Now()
	return restricted, nil
}

// forget drops the remembered answer, so that the next call asks the store.
func (r *restriction) forget() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checked = time.Time{}
}
