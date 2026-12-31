package vault

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func sshEntry(name string) Entry {
	return Entry{Name: name, Kind: KindSSHTarget, Metadata: Metadata{Host: "10.0.0.1", User: "deco"}}
}

func listNames(t *testing.T, v *Vault) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	for _, e := range mustList(t, v) {
		names[e.Name] = true
	}
	return names
}

// Two handles on one vault stand in for the CLI process and the broker
// process: neither may overwrite what the other wrote.
func TestTwoHandlesDoNotLoseUpdates(t *testing.T) {
	dir, a := newVaultWithEntry(t)
	b, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := a.Put(sshEntry("from-a")); err != nil {
		t.Fatalf("Put through a: %v", err)
	}
	if err := b.Put(sshEntry("from-b")); err != nil {
		t.Fatalf("Put through b: %v", err)
	}
	for handle, v := range map[string]*Vault{"a": a, "b": b} {
		names := listNames(t, v)
		for _, want := range []string{"prod-api", "from-a", "from-b"} {
			if !names[want] {
				t.Errorf("List through %s lacks %q: %v", handle, want, names)
			}
		}
	}
	reopened, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if names := listNames(t, reopened); len(names) != 3 {
		t.Fatalf("file holds %v, want 3 entries", names)
	}
}

func TestEntryAddedThroughOneHandleIsUsableThroughAnother(t *testing.T) {
	dir, a := newVaultWithEntry(t)
	b, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	added := validHTTPEntry()
	added.Name = "added-later"
	added.Secret = NewSecret([]byte("later-value"))
	if err := a.Put(added); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !listNames(t, b)["added-later"] {
		t.Fatal("List of the other handle does not show the new entry")
	}
	if got := useValue(t, b, "added-later"); got != "later-value" {
		t.Fatalf("Use through the other handle = %q", got)
	}
	if err := a.Remove("added-later"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := b.Use("added-later", func([]byte) error { return nil }); !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("Use of an entry removed by the other handle: err = %v, want ErrEntryNotFound", err)
	}
}

// A passphrase change by another process keeps the data key, so a handle
// opened before it keeps working.
func TestHandleSurvivesPassphraseChangeByAnother(t *testing.T) {
	dir, a := newVaultWithEntry(t)
	b, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := b.ChangePassphrase("another passphrase"); err != nil {
		t.Fatalf("ChangePassphrase: %v", err)
	}
	if err := a.Put(sshEntry("after-change")); err != nil {
		t.Fatalf("Put after the other handle changed the passphrase: %v", err)
	}
	reopened, err := Open(dir, "another passphrase")
	if err != nil {
		t.Fatalf("Open with the new passphrase: %v", err)
	}
	if !listNames(t, reopened)["after-change"] {
		t.Fatal("Put through the older handle was lost")
	}
}

func TestConcurrentCreateHasOneWinner(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vault")
	const n = 8
	errs := make([]error, n)
	vaults := make([]*Vault, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vaults[i], errs[i] = Create(dir, fmt.Sprintf("passphrase %d", i))
		}()
	}
	wg.Wait()
	winner := -1
	for i, err := range errs {
		switch {
		case err == nil:
			if winner >= 0 {
				t.Fatalf("Create succeeded twice (%d and %d)", winner, i)
			}
			winner = i
		case !errors.Is(err, ErrVaultExists):
			t.Fatalf("Create %d: err = %v, want ErrVaultExists", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no Create succeeded")
	}
	if _, err := Open(dir, fmt.Sprintf("passphrase %d", winner)); err != nil {
		t.Fatalf("the vault on disk is not the winner's: %v", err)
	}
}

func TestConcurrentPutsLoseNothing(t *testing.T) {
	dir, a := newVaultWithEntry(t)
	b, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const perHandle = 12
	var wg sync.WaitGroup
	errs := make(chan error, 2*perHandle)
	for h, v := range []*Vault{a, b} {
		for i := range perHandle {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- v.Put(sshEntry(fmt.Sprintf("h%d-e%d", h, i)))
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	reopened, err := Open(dir, testPass)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got, want := len(mustList(t, reopened)), 1+2*perHandle; got != want {
		t.Fatalf("vault holds %d entries, want %d", got, want)
	}
}

// Use must not hold any lock while its callback runs, so the callback can
// use the vault itself.
func TestUseCallbackCanUseTheVault(t *testing.T) {
	_, v := newVaultWithEntry(t)
	err := v.Use("prod-api", func([]byte) error {
		return v.Put(sshEntry("inside-use"))
	})
	if err != nil {
		t.Fatalf("Use: %v", err)
	}
	if !listNames(t, v)["inside-use"] {
		t.Fatal("Put inside the Use callback was lost")
	}
}
