package main

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/mike76-dev/sombrero/ntlm"
	"github.com/mike76-dev/sombrero/smb2"
)

// errGuess stands for a login that failed on the password.
var errGuess = errors.New("login failure")

func TestHostTrackerCountsWithinTheWindow(t *testing.T) {
	tr := newHostTracker(time.Minute)
	start := time.Unix(1_700_000_000, 0)

	for i := range 3 {
		if n := tr.add("a", start.Add(time.Duration(i)*time.Second)); n != i+1 {
			t.Fatalf("event %d counted as %d", i+1, n)
		}
	}
	if n := tr.add("b", start); n != 1 {
		t.Fatalf("another host counted as %d, want the hosts counted apart", n)
	}

	// Past the window, the earlier events no longer count.
	if n := tr.add("a", start.Add(70*time.Second)); n != 1 {
		t.Fatalf("counted %d after the window, want only the new event", n)
	}
}

func TestHostTrackerForgetsAndPrunes(t *testing.T) {
	tr := newHostTracker(time.Minute)
	start := time.Unix(1_700_000_000, 0)
	tr.add("a", start)
	tr.add("b", start.Add(30*time.Second))

	tr.forget("a")
	if _, held := tr.events["a"]; held {
		t.Fatal("a forgotten host is still held")
	}

	tr.prune(start.Add(61 * time.Second))
	if _, held := tr.events["b"]; !held {
		t.Fatal("a host still within the window was pruned")
	}
	tr.prune(start.Add(91 * time.Second))
	if len(tr.events) != 0 {
		t.Fatalf("%d hosts held after everything left the window", len(tr.events))
	}
}

// bannedWith reports whether the host is banned and the reason it was banned for.
func (h *smbTest) bannedWith(host string) (bool, string) {
	h.t.Helper()

	b, reason, err := h.srv.store.IsBanned(host)
	if err != nil {
		h.t.Fatalf("IsBanned: %v", err)
	}
	return b, reason
}

func TestLoginFailedBansPastTheLimit(t *testing.T) {
	h := newSMBTest(t)
	h.srv.cfg.MaxLoginFailures = 2

	for range 2 {
		h.srv.loginFailed("203.0.113.5", errGuess)
	}
	if b, _ := h.bannedWith("203.0.113.5"); b {
		t.Fatal("the host was banned at the limit rather than past it")
	}

	h.srv.loginFailed("203.0.113.5", errGuess)
	b, reason := h.bannedWith("203.0.113.5")
	if !b {
		t.Fatal("the host was not banned past the limit")
	}
	if reason != "too many failed logins in 10 minutes" {
		t.Fatalf("the ban says %q, want it to name the failed logins", reason)
	}
}

// TestLoginFailedIgnoresNoCredential: a client asking for anonymous or guest access where the
// server admits neither is not guessing a password, however often it asks.
func TestLoginFailedIgnoresNoCredential(t *testing.T) {
	h := newSMBTest(t)
	h.srv.cfg.MaxLoginFailures = 1

	for range 5 {
		h.srv.loginFailed("203.0.113.6", ntlm.ErrNoCredential)
	}
	if b, _ := h.bannedWith("203.0.113.6"); b {
		t.Fatal("a host presenting no credential was banned")
	}
}

func TestLoginFailedRuleCanBeTurnedOff(t *testing.T) {
	h := newSMBTest(t)
	h.srv.cfg.MaxLoginFailures = -1

	for range 5 {
		h.srv.loginFailed("203.0.113.7", errGuess)
	}
	if b, _ := h.bannedWith("203.0.113.7"); b {
		t.Fatal("a host was banned with the rule off")
	}
}

// TestBindSessionBansTheGuessingHost runs real exchanges with the wrong password from one host
// over fresh connections, which is how a password guesser arrives, and expects the ban.
func TestBindSessionBansTheGuessingHost(t *testing.T) {
	h := newSMBTest(t)
	h.srv.cfg.MaxLoginFailures = 2
	nc := h.withPassword("carol", "hunter2")
	nc.ntHash = ntHashOf("hunter3")

	cl := h.dial("carol").signing()
	for i := range 3 {
		c := h.joining(cl)
		c.clientName = "203.0.113.8:" + strconv.Itoa(40000+i)
		c.ntlmServer = ntlm.NewServer("SERVER", "", h.srv.store, false)

		_, resp, bound := h.bindOver(c, cl.ss, nc, smb2.SMB_DIALECT_311)
		if bound != nil {
			t.Fatalf("attempt %d: the server handed back a session to the wrong password", i+1)
		}
		if status := resp.Header().Status(); status != smb2.STATUS_NO_SUCH_USER {
			t.Fatalf("attempt %d: the response carries %#x, want the client turned away", i+1, status)
		}
	}

	b, reason := h.bannedWith("203.0.113.8")
	if !b {
		t.Fatal("the guessing host was not banned")
	}
	if reason != "too many failed logins in 10 minutes" {
		t.Fatalf("the ban says %q, want it to name the failed logins", reason)
	}
}
