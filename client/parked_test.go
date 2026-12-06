package client

import (
	"errors"
	"testing"
)

// TestPermanentRefusal verifies which upload errors park a slab rather than retry it.
func TestPermanentRefusal(t *testing.T) {
	for msg, want := range map[string]bool{
		"account storage limit exceeded":                               true,
		"upload failed: app storage limit exceeded":                    true,
		"not enough redundancy 10-of-20: recovery probability too low": true,
		"redundancy of 1.00 is too low":                                true,
		"not enough shards":                                            false,
		"context deadline exceeded":                                    false,
		"dial tcp: connection refused":                                 false,
	} {
		if got := permanentRefusal(errors.New(msg)); got != want {
			t.Errorf("permanentRefusal(%q) = %v, want %v", msg, got, want)
		}
	}
}
