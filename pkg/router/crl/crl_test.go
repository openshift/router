package crl

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// resetCRLsDownloaded restores crlsDownloaded to its initial value for the
// duration of the calling test.  Production code has no way to do this because
// SetCRLsUpdated can only set crlsDownloaded to true.
func resetCRLsDownloaded(t *testing.T) {
	t.Helper()
	reset := func() {
		crlsMutex.Lock()
		defer crlsMutex.Unlock()
		crlsDownloaded = false
	}
	reset()
	t.Cleanup(reset)
}

// TestSetCRLsUpdated verifies that GetCRLsUpdated reports false until
// SetCRLsUpdated is called, and that it keeps reporting true afterward.
func TestSetCRLsUpdated(t *testing.T) {
	resetCRLsDownloaded(t)

	require.False(t, GetCRLsUpdated(), "GetCRLsUpdated before SetCRLsUpdated is called")

	SetCRLsUpdated()
	require.True(t, GetCRLsUpdated(), "GetCRLsUpdated after SetCRLsUpdated is called")

	// Calling SetCRLsUpdated again (as ManageCRLs does after every
	// successful CRL update) must not change the result.
	SetCRLsUpdated()
	require.True(t, GetCRLsUpdated(), "GetCRLsUpdated after SetCRLsUpdated is called again")
}

// TestCRLsUpdatedConcurrentAccess verifies that GetCRLsUpdated and
// SetCRLsUpdated can be called concurrently.  The race detector, which "make
// check" enables, reports unsynchronized access to crlsDownloaded.
func TestCRLsUpdatedConcurrentAccess(t *testing.T) {
	resetCRLsDownloaded(t)

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(SetCRLsUpdated)
		wg.Go(func() { GetCRLsUpdated() })
	}
	wg.Wait()

	require.True(t, GetCRLsUpdated(), "GetCRLsUpdated after concurrent calls to SetCRLsUpdated")
}
