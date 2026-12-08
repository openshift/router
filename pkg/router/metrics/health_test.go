package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openshift/router/pkg/router/crl"
)

// TestCRLsUpdatedCheck verifies that the crls-updated health check fails while the initial CRL processing is
// incomplete and passes once it has completed.
func TestCRLsUpdatedCheck(t *testing.T) {
	testCases := []struct {
		name        string
		crlsUpdated bool
		expectError bool
	}{
		{
			name:        "initial CRL processing incomplete",
			crlsUpdated: false,
			expectError: true,
		},
		{
			name:        "initial CRL processing complete",
			crlsUpdated: true,
			expectError: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			check := crlsUpdatedCheck(func() bool { return tc.crlsUpdated })
			if got, want := check.Name(), "crls-updated"; got != want {
				t.Errorf("expected health check name %q, got %q", want, got)
			}
			err := check.Check(httptest.NewRequest(http.MethodGet, "/healthz/ready", nil))
			switch {
			case tc.expectError && err == nil:
				t.Error("expected the health check to fail, but it passed")
			case !tc.expectError && err != nil:
				t.Errorf("expected the health check to pass, got: %v", err)
			}
		})
	}
}

// TestCRLsUpdated verifies that the health check returned by CRLsUpdated is named crls-updated and reflects the CRL
// state that the crl package reports. It does not modify that state, which the crl package intentionally provides no
// way to reset.
func TestCRLsUpdated(t *testing.T) {
	check := CRLsUpdated()
	if got, want := check.Name(), "crls-updated"; got != want {
		t.Errorf("expected health check name %q, got %q", want, got)
	}
	updated := crl.GetCRLsUpdated()
	err := check.Check(httptest.NewRequest(http.MethodGet, "/healthz/ready", nil))
	if passed := err == nil; passed != updated {
		t.Errorf("expected the health check to pass only when the CRLs are marked as updated (updated=%t), got: %v",
			updated, err)
	}
}
