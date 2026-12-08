package templaterouter

import "testing"

// TestWatchMutualTLSCertNoClientCA verifies that when no client CA is configured, watchMutualTLSCert marks the initial
// CRL processing as complete, because there are no CRLs to download, and does not enable client CA handling.
func TestWatchMutualTLSCertNoClientCA(t *testing.T) {
	// t.Setenv also prevents this test from running in parallel with other tests, which is required because the test
	// replaces the package-level setCRLsUpdated variable.
	t.Setenv("ROUTER_MUTUAL_TLS_AUTH_CA", "")

	// Count calls instead of calling crl.SetCRLsUpdated so that the test does not change the crl package's one-way
	// state.
	calls := 0
	originalSetCRLsUpdated := setCRLsUpdated
	setCRLsUpdated = func() { calls++ }
	t.Cleanup(func() { setCRLsUpdated = originalSetCRLsUpdated })

	r := &templateRouter{}
	if err := r.watchMutualTLSCert(); err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	if r.haveClientCA {
		t.Error("expected haveClientCA to remain false when no client CA is configured")
	}
	if calls != 1 {
		t.Errorf("expected setCRLsUpdated to be called exactly once, got %d calls", calls)
	}
}
