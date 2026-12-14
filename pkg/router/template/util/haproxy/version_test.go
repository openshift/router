package haproxy

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseVersion(t *testing.T) {
	testCases := []struct {
		name     string
		reply    string
		expected Version
		errMsg   string
	}{
		{name: "bare version", reply: "3.4.0", expected: Version{3, 4, 0}},
		{name: "trailing line break", reply: "3.4.0\n", expected: Version{3, 4, 0}},
		{name: "release tarball with surrounding whitespace", reply: "  3.4.8-1b15b69 \r\n", expected: Version{3, 4, 8}},
		{name: "git build after a tag", reply: "3.2.15-1a2b3c-42", expected: Version{3, 2, 15}},
		{name: "multi-digit minor", reply: "3.10.2-abcdef1", expected: Version{3, 10, 2}},
		{name: "empty suffix", reply: "3.4.0-", expected: Version{3, 4, 0}},
		{name: "any suffix", reply: "3.4.0-anything-else", expected: Version{3, 4, 0}},
		{name: "empty", reply: "", errMsg: `"" is not a valid HAProxy version`},
		{name: "whitespace only", reply: " \r\n\t", errMsg: `"" is not a valid HAProxy version`},
		{name: "missing patch", reply: "3.4", errMsg: `"3.4" is not a valid HAProxy version`},
		{name: "development version", reply: "3.4-dev6", errMsg: `"3.4-dev6" is not a valid HAProxy version`},
		{name: "development version after a tag", reply: "3.4-dev6-abc123-12", errMsg: `"3.4-dev6-abc123-12" is not a valid HAProxy version`},
		{name: "v prefix", reply: "v3.4.0", errMsg: `"v3.4.0" is not a valid HAProxy version`},
		{name: "haproxy -v output", reply: "HAProxy version 3.4.0", errMsg: `"HAProxy version 3.4.0" is not a valid HAProxy version`},
		{name: "trailing text", reply: "3.4.0 extra", errMsg: `"3.4.0 extra" is not a valid HAProxy version`},
		{name: "non numeric patch", reply: "3.4.x", errMsg: `"3.4.x" is not a valid HAProxy version`},
		{name: "empty minor", reply: "3..0", errMsg: `"3..0" is not a valid HAProxy version`},
		{name: "signed major", reply: "+3.4.0", errMsg: `"+3.4.0" is not a valid HAProxy version`},
		{name: "four components", reply: "3.4.0.1", errMsg: `"3.4.0.1" is not a valid HAProxy version`},
		{name: "two lines", reply: "3.4.0\n3.2.0", errMsg: `"3.4.0\n3.2.0" is not a valid HAProxy version`},
		{name: "command error", reply: "Unknown command.", errMsg: `"Unknown command." is not a valid HAProxy version`},
		{name: "overflow", reply: "99999999999999999999.0.0", errMsg: `"99999999999999999999.0.0" is not a valid HAProxy version: strconv.Atoi`},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			version, err := ParseVersion(tc.reply)
			if tc.errMsg != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errMsg)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expected, version)
		})
	}
}

func TestVersionAtLeast(t *testing.T) {
	testCases := []struct {
		version, other Version
		expected       bool
	}{
		{Version{3, 4, 0}, Version{3, 4, 0}, true},
		{Version{3, 4, 1}, Version{3, 4, 0}, true},
		{Version{3, 3, 99}, Version{3, 4, 0}, false},
		{Version{3, 10, 0}, Version{3, 4, 0}, true},
		{Version{4, 0, 0}, Version{3, 4, 0}, true},
		{Version{2, 99, 99}, Version{3, 4, 0}, false},
		{Version{3, 4, 0}, Version{3, 4, 1}, false},
	}
	for _, tc := range testCases {
		t.Run(tc.version.String()+">="+tc.other.String(), func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.version.AtLeast(tc.other))
		})
	}
}

func TestHAProxyVersion(t *testing.T) {
	t.Run("zero value is unknown", func(t *testing.T) {
		var v HAProxyVersion
		assert.False(t, v.Known())
		core, known := v.Core()
		assert.False(t, known)
		assert.Equal(t, Version{}, core)
		assert.Empty(t, v.Full())
		assert.Empty(t, v.UnknownReason())
		assert.Equal(t, "unknown", v.String())
		assert.False(t, v.SupportsAutoSNIOptOut())
	})
	t.Run("unknown with a reason", func(t *testing.T) {
		v := NewUnknownHAProxyVersion(UnknownVersionReasonEmbedded)
		assert.False(t, v.Known())
		assert.Equal(t, UnknownVersionReasonEmbedded, v.UnknownReason())
		assert.Empty(t, v.Full())
		assert.Equal(t, "unknown (embedded)", v.String())
		assert.False(t, v.SupportsAutoSNIOptOut())
	})
	t.Run("detected", func(t *testing.T) {
		v := NewDetectedHAProxyVersion(Version{3, 4, 8}, "3.4.8-1b15b69")
		assert.True(t, v.Known())
		core, known := v.Core()
		assert.True(t, known)
		assert.Equal(t, Version{3, 4, 8}, core)
		assert.Equal(t, "3.4.8-1b15b69", v.Full())
		assert.Empty(t, v.UnknownReason())
		assert.Equal(t, `3.4.8 ("3.4.8-1b15b69")`, v.String())
	})
}

func TestHAProxyVersionSupportsAutoSNIOptOut(t *testing.T) {
	testCases := []struct {
		name     string
		version  HAProxyVersion
		expected bool
	}{
		{name: "unknown", version: HAProxyVersion{}, expected: false},
		{name: "embedded", version: NewUnknownHAProxyVersion(UnknownVersionReasonEmbedded), expected: false},
		{name: "2.8.18", version: NewDetectedHAProxyVersion(Version{2, 8, 18}, "2.8.18-ae90be6"), expected: false},
		{name: "3.2.0", version: NewDetectedHAProxyVersion(Version{3, 2, 0}, "3.2.0"), expected: false},
		{name: "3.3.0", version: NewDetectedHAProxyVersion(Version{3, 3, 0}, "3.3.0"), expected: false},
		{name: "3.3.19", version: NewDetectedHAProxyVersion(Version{3, 3, 19}, "3.3.19"), expected: false},
		{name: "3.4.0", version: NewDetectedHAProxyVersion(Version{3, 4, 0}, "3.4.0"), expected: true},
		{name: "3.4.7", version: NewDetectedHAProxyVersion(Version{3, 4, 7}, "3.4.7-1a2b3c-4"), expected: true},
		{name: "3.10.0", version: NewDetectedHAProxyVersion(Version{3, 10, 0}, "3.10.0"), expected: true},
		{name: "4.0.0", version: NewDetectedHAProxyVersion(Version{4, 0, 0}, "4.0.0"), expected: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.version.SupportsAutoSNIOptOut())
		})
	}
}

func TestHAProxyVersionAutoSNIWithoutOptOut(t *testing.T) {
	testCases := []struct {
		name     string
		version  HAProxyVersion
		expected bool
	}{
		{name: "unknown", version: HAProxyVersion{}, expected: false},
		{name: "embedded", version: NewUnknownHAProxyVersion(UnknownVersionReasonEmbedded), expected: false},
		{name: "3.2.99", version: NewDetectedHAProxyVersion(Version{3, 2, 99}, "3.2.99"), expected: false},
		{name: "3.3.0", version: NewDetectedHAProxyVersion(Version{3, 3, 0}, "3.3.0"), expected: true},
		{name: "3.3.19", version: NewDetectedHAProxyVersion(Version{3, 3, 19}, "3.3.19-0cd243e"), expected: true},
		{name: "3.4.0", version: NewDetectedHAProxyVersion(Version{3, 4, 0}, "3.4.0"), expected: false},
		{name: "4.0.0", version: NewDetectedHAProxyVersion(Version{4, 0, 0}, "4.0.0"), expected: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.version.AutoSNIWithoutOptOut())
		})
	}
}
