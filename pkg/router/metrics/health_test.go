package metrics

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCRLsUpdated verifies that the crls-updated readiness check fails until
// CRLs have been downloaded, and passes afterward.
func TestCRLsUpdated(t *testing.T) {
	const expectedName = "crls-updated"

	assert.Equal(t, expectedName, CRLsUpdated().Name(), "CRLsUpdated check name")

	testCases := []struct {
		name          string
		crlsUpdated   bool
		expectedError error
	}{
		{
			name:          "CRLs not yet downloaded",
			crlsUpdated:   false,
			expectedError: errCRLsNotDownloaded,
		},
		{
			name:          "CRLs downloaded",
			crlsUpdated:   true,
			expectedError: nil,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			check := crlsUpdatedCheck(func() bool { return tc.crlsUpdated })
			assert.Equal(t, expectedName, check.Name(), "check name")
			req := httptest.NewRequest(http.MethodGet, "/healthz/ready", nil)
			err := check.Check(req)
			if tc.expectedError == nil {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, tc.expectedError)
			}
		})
	}
}
