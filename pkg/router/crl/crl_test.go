package crl

import (
	"sync"
	"testing"
)

// resetCRLsUpdated sets the package-level CRL state back to its initial (unset) value for the duration of a test and
// restores the previous value when the test finishes. The package API intentionally provides no way to reset the
// state, so tests that need a known starting state must reset it directly.
func resetCRLsUpdated(t *testing.T) {
	t.Helper()
	crlsMutex.Lock()
	original := crlsUpdated
	crlsUpdated = false
	crlsMutex.Unlock()
	t.Cleanup(func() {
		crlsMutex.Lock()
		defer crlsMutex.Unlock()
		crlsUpdated = original
	})
}

// TestSetCRLsUpdated verifies that GetCRLsUpdated returns false until SetCRLsUpdated is called, and that the state then
// remains true, including when SetCRLsUpdated is called again.
func TestSetCRLsUpdated(t *testing.T) {
	resetCRLsUpdated(t)

	if GetCRLsUpdated() {
		t.Fatal("expected GetCRLsUpdated to return false before SetCRLsUpdated is called")
	}

	SetCRLsUpdated()
	if !GetCRLsUpdated() {
		t.Fatal("expected GetCRLsUpdated to return true after SetCRLsUpdated is called")
	}

	SetCRLsUpdated()
	if !GetCRLsUpdated() {
		t.Fatal("expected GetCRLsUpdated to still return true after SetCRLsUpdated is called again")
	}
}

// TestSetCRLsUpdatedConcurrent verifies that SetCRLsUpdated and GetCRLsUpdated are safe to call concurrently (the race
// detector reports any unsynchronized access when tests run with -race), and that the state is true once all calls to
// SetCRLsUpdated have returned.
func TestSetCRLsUpdatedConcurrent(t *testing.T) {
	resetCRLsUpdated(t)

	const goroutines = 10
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(2)
		go func() {
			defer wg.Done()
			SetCRLsUpdated()
		}()
		go func() {
			defer wg.Done()
			GetCRLsUpdated()
		}()
	}
	wg.Wait()

	if !GetCRLsUpdated() {
		t.Fatal("expected GetCRLsUpdated to return true after concurrent calls to SetCRLsUpdated")
	}
}
