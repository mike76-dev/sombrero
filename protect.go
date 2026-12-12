package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/mike76-dev/sombrero/ntlm"
	"github.com/mike76-dev/sombrero/stores"
)

// blockHost adds a remote host to the bans store together with the provided reason.
func (s *server) blockHost(host, reason string) {
	log.Printf("Banning %s: %s", host, reason)

	if err := s.store.BanHost(host, reason); err != nil {
		log.Printf("Error banning host %s: %v", host, err)
	}

	var conns []*connection
	s.mu.Lock()
	for addr, c := range s.connectionList {
		h, _, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		if h == host {
			conns = append(conns, c)
		}
	}
	s.mu.Unlock()

	for _, c := range conns {
		s.closeConnection(c)
	}
}

// hostTracker counts events per host within a sliding window: connections accepted, or
// logins failed. A host whose events have all left the window is dropped by prune.
type hostTracker struct {
	window time.Duration

	mu     sync.Mutex
	events map[string][]time.Time
}

func newHostTracker(window time.Duration) *hostTracker {
	return &hostTracker{window: window, events: make(map[string][]time.Time)}
}

// add records an event of the host at now and returns how many of its events fall within
// the window, the new one included.
func (t *hostTracker) add(host string, now time.Time) int {
	t.mu.Lock()
	defer t.mu.Unlock()

	cutoff := now.Add(-t.window)
	events := t.events[host]
	i := 0
	for i < len(events) && !events[i].After(cutoff) {
		i++
	}
	events = append(events[i:], now)
	t.events[host] = events

	return len(events)
}

// forget drops what is held against the host, as once it has been banned for it.
func (t *hostTracker) forget(host string) {
	t.mu.Lock()
	delete(t.events, host)
	t.mu.Unlock()
}

// prune drops the hosts whose events have all left the window as of now.
func (t *hostTracker) prune(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	cutoff := now.Add(-t.window)
	for host, events := range t.events {
		if !events[len(events)-1].After(cutoff) {
			delete(t.events, host)
		}
	}
}

// windowReason words a ban reason over the protection window, so the text follows the constant.
func windowReason(what string) string {
	return fmt.Sprintf("%s in %d minutes", what, int(stores.ProtectionWindow/time.Minute))
}

// connectionAccepted counts a connection from the host and reports whether it may be served:
// one past the rate is turned away and the host is banned.
func (s *server) connectionAccepted(host string) bool {
	limit := s.cfg.ConnectionRate()
	if limit < 0 || s.connections.add(host, time.Now()) <= limit {
		return true
	}

	s.connections.forget(host)
	s.blockHost(host, windowReason("too many connections"))

	return false
}

// loginFailed counts a failed login against the host and bans it past the limit. No credential,
// anonymous or guest where neither is admitted, is not counted: clients try it before asking.
func (s *server) loginFailed(host string, err error) {
	limit := s.cfg.LoginFailures()
	if limit < 0 || errors.Is(err, ntlm.ErrNoCredential) || errors.Is(err, ntlm.ErrSuspended) {
		return
	}
	if s.logins.add(host, time.Now()) <= limit {
		return
	}

	s.logins.forget(host)
	s.blockHost(host, windowReason("too many failed logins"))
}

// remoteHost is the address of the peer without the port, which is what the bans go by.
func (c *connection) remoteHost() string {
	if host, _, err := net.SplitHostPort(c.clientName); err == nil {
		return host
	}
	return c.clientName
}

// pruneTrackers drops the hosts nothing is held against any more, once per window.
func (s *server) pruneTrackers() {
	ticker := time.NewTicker(stores.ProtectionWindow)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-ticker.C:
			s.connections.prune(now)
			s.logins.prune(now)
		}
	}
}
