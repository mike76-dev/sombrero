package stores

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// TestSetAccountPassword verifies that a password is replaced in place, keeping
// the account, and that nobody else's is touched.
func TestSetAccountPassword(t *testing.T) {
	db := NewTestStore(t, context.Background())
	defer db.Close()

	wg := Workgroup{UUID: uuid.New(), Name: "acme"}
	if err := db.AddWorkgroup(wg); err != nil {
		t.Fatalf("AddWorkgroup: %v", err)
	}
	for _, name := range []string{"alice", "bob"} {
		if err := db.AddAccount(Account{Username: name, Password: "old-secret", Workgroup: wg.UUID.String()}); err != nil {
			t.Fatalf("AddAccount(%s): %v", name, err)
		}
	}
	before, _ := db.FindAccount("alice", wg.UUID.String())

	if err := db.SetAccountPassword("alice", wg.UUID.String(), "new-secret"); err != nil {
		t.Fatalf("SetAccountPassword: %v", err)
	}
	alice, err := db.FindAccount("alice", wg.UUID.String())
	if err != nil || alice.ID != before.ID || !alice.CheckPassword("new-secret") || alice.CheckPassword("old-secret") {
		t.Errorf("want the same account with the new password, got %+v, %v", alice, err)
	}
	if bob, err := db.FindAccount("bob", wg.UUID.String()); err != nil || !bob.CheckPassword("old-secret") {
		t.Errorf("want bob's password untouched, got %+v, %v", bob, err)
	}
	if err := db.SetAccountPassword("carol", wg.UUID.String(), "whatever"); !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("an unknown account: want ErrAccountNotFound, got %v", err)
	}
}
