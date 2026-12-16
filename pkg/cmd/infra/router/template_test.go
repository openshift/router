package router

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"k8s.io/utils/ptr"

	"github.com/google/go-cmp/cmp"
	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	templateplugin "github.com/openshift/router/pkg/router/template"
	haproxyutil "github.com/openshift/router/pkg/router/template/util/haproxy"
)

func TestParseHeadersToBeSetOrDeleted(t *testing.T) {
	testCases := []struct {
		description        string
		inputValue         string
		expectedValue      []templateplugin.HTTPHeader
		expectErrorMessage string
	}{
		{
			description: "should percent decode the single header value",
			inputValue:  "Accept:text%2Fplain%2C+text%2Fhtml:Set",
			expectedValue: []templateplugin.HTTPHeader{
				{Name: "'Accept'", Value: "'text/plain, text/html'", Action: routev1.Set},
			},
			expectErrorMessage: "",
		},
		{
			description:        "should not percent decode the invalid double encoded single header value as it can't be split either in 2 or 3 parts",
			inputValue:         "Content-Location%3A%252Fmy-first-blog-post%3ASet",
			expectedValue:      nil,
			expectErrorMessage: "invalid HTTP header input specification: Content-Location%3A%252Fmy-first-blog-post%3ASet",
		},
		{
			description: "should percent decode the multiple response header values",
			inputValue:  "X-Frame-Options:DENY:Set,X-XSS-Protection:1%3Bmode%3Dblock:Set,x-forwarded-client-cert:%25%7B%2BQ%7D%5Bssl_c_der%2Cbase64%5D:Set",
			expectedValue: []templateplugin.HTTPHeader{
				{Name: "'X-Frame-Options'", Value: "'DENY'", Action: routev1.Set},
				{Name: "'X-XSS-Protection'", Value: "'1;mode=block'", Action: routev1.Set},
				{Name: "'x-forwarded-client-cert'", Value: "'%{+Q}[ssl_c_der,base64]'", Action: routev1.Set},
			},
			expectErrorMessage: "",
		},
		{

			description: "should percent decode the multiple request header values",
			inputValue:  "Accept:text%2Fplain%2C+text%2Fhtml:Set,Accept-Encoding:Delete",
			expectedValue: []templateplugin.HTTPHeader{
				{Name: "'Accept'", Value: "'text/plain, text/html'", Action: routev1.Set},
				{Name: "'Accept-Encoding'", Action: routev1.Delete},
			},
			expectErrorMessage: "",
		},
		{
			description: "should percent decode the multiple header values with simple non encoded strings",
			inputValue:  "X-Frame-Options:DENY:Set",
			expectedValue: []templateplugin.HTTPHeader{
				{Name: "'X-Frame-Options'", Value: "'DENY'", Action: routev1.Set},
			},
			expectErrorMessage: "",
		},
		{
			description:        "when Action is `Set` it should not percent decode the incorrectly encoded value part Eg: percent is not followed by two hexadecimal digits",
			inputValue:         "x-forwarded-client-cert:%25%7B%2BQ%7D%5Bssl_c_der%2Cbase64%5:Set",
			expectedValue:      nil,
			expectErrorMessage: "failed to decode percent encoding: %25%7B%2BQ%7D%5Bssl_c_der%2Cbase64%5",
		},
		{
			description:        "invalid incorrectly encoded Action when header input spec has 2 parts",
			inputValue:         "Accept-Encoding:Delete%2",
			expectedValue:      nil,
			expectErrorMessage: "failed to decode percent encoding: Delete%2",
		},
		{
			description:        "invalid incorrectly encoded Action when header input spec has 3 parts",
			inputValue:         "X-Frame-Options:DENY:Delete%2",
			expectedValue:      nil,
			expectErrorMessage: "failed to decode percent encoding: Delete%2",
		},
		{
			description:        "invalid Action when header input spec has 3 parts",
			inputValue:         "X-Frame-Options:DENY:Bad",
			expectedValue:      nil,
			expectErrorMessage: "invalid action: Bad",
		},
		{
			description:        "invalid Action when header input spec has 2 parts",
			inputValue:         "X-Frame-Options:Bad",
			expectedValue:      nil,
			expectErrorMessage: "invalid action: Bad",
		},
		{
			description:        "should not allow specifying headers with no action or value",
			inputValue:         "X-Frame-Options",
			expectErrorMessage: "invalid HTTP header input specification: X-Frame-Options",
		},
		{
			description:        "should not allow blank values for headers",
			inputValue:         "",
			expectedValue:      nil,
			expectErrorMessage: "encoded header string not present",
		},
		{
			description:        "should fail with incorrect header name when HTTP header input specification has 3 parts",
			inputValue:         "X-Frame-Options**!=:DENY:Set",
			expectedValue:      nil,
			expectErrorMessage: "invalid HTTP header name: X-Frame-Options**!=",
		},
		{
			description:        "should fail with incorrect header name when HTTP header input specification has 2 parts",
			inputValue:         "X-Frame-Options**!=:Delete",
			expectedValue:      nil,
			expectErrorMessage: "invalid HTTP header name: X-Frame-Options**!=",
		},
		{
			description:        "should fail when header spec consists of more than 3 parts than Name:Value:Action",
			inputValue:         "X-Frame-Options:DENY:Set:Invalid",
			expectedValue:      nil,
			expectErrorMessage: "invalid HTTP header input specification: X-Frame-Options:DENY:Set:Invalid",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			switch actualValue, actualErrorMessage := parseHeadersToBeSetOrDeleted(tc.inputValue); {
			case !cmp.Equal(actualValue, tc.expectedValue):
				t.Errorf(" expected %s, got %s", tc.expectedValue, actualValue)
			case tc.expectErrorMessage == "" && actualErrorMessage != nil && actualErrorMessage.Error() != "":
				t.Fatalf("unexpected error: %v", actualErrorMessage)
			case tc.expectErrorMessage != "" && (actualErrorMessage == nil || actualErrorMessage.Error() == ""):
				t.Fatalf("got nil, expected %v", tc.expectErrorMessage)
			case actualErrorMessage != nil && tc.expectErrorMessage != actualErrorMessage.Error():
				t.Fatalf("unexpected error: %v, expected: %v", actualErrorMessage, tc.expectErrorMessage)
			}
		})
	}
}

func TestTLSGroupsToCurveIDs(t *testing.T) {
	testCases := []struct {
		description       string
		groups            []configv1.TLSGroup
		expectedCurves    []tls.CurveID
		expectedUnsupport []string
	}{
		{
			description:       "empty input",
			groups:            []configv1.TLSGroup{},
			expectedCurves:    nil,
			expectedUnsupport: nil,
		},
		{
			description:       "valid standard curves",
			groups:            []configv1.TLSGroup{configv1.TLSGroupX25519, configv1.TLSGroupSecP256r1, configv1.TLSGroupSecP384r1},
			expectedCurves:    []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384},
			expectedUnsupport: nil,
		},
		{
			description:       "mixed valid and invalid curves",
			groups:            []configv1.TLSGroup{configv1.TLSGroupSecP521r1, "invalidCurve", configv1.TLSGroupX25519MLKEM768},
			expectedCurves:    []tls.CurveID{tls.CurveP521, tls.X25519MLKEM768},
			expectedUnsupport: []string{"invalidCurve"},
		},
		{
			description:       "all unsupported curves",
			groups:            []configv1.TLSGroup{"invalidGroupA", "invalidGroupB"},
			expectedCurves:    nil,
			expectedUnsupport: []string{"invalidGroupA", "invalidGroupB"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			actualCurves, actualUnsupport := tlsGroupsToCurveIDs(tc.groups)
			if !cmp.Equal(actualCurves, tc.expectedCurves) {
				t.Errorf("expected curves %v, got %v", tc.expectedCurves, actualCurves)
			}
			if !cmp.Equal(actualUnsupport, tc.expectedUnsupport) {
				t.Errorf("expected unsupported %v, got %v", tc.expectedUnsupport, actualUnsupport)
			}
		})
	}
}

func TestParseCurvePreferences(t *testing.T) {
	testCases := []struct {
		description  string
		inputValue   string
		expected     []tls.CurveID
		expectErr    bool
		errSubstring string
	}{
		{
			description: "comma-separated valid curves",
			inputValue:  string(configv1.TLSGroupX25519) + "," + string(configv1.TLSGroupSecP256r1),
			expected:    []tls.CurveID{tls.X25519, tls.CurveP256},
			expectErr:   false,
		},
		{
			description: "colon-separated valid curves",
			inputValue:  string(configv1.TLSGroupSecP384r1) + ":" + string(configv1.TLSGroupSecP521r1),
			expected:    []tls.CurveID{tls.CurveP384, tls.CurveP521},
			expectErr:   false,
		},
		{
			description: "mixed delimiters with whitespace",
			inputValue:  "  " + string(configv1.TLSGroupX25519) + " , " + string(configv1.TLSGroupSecP256r1) + " : " + string(configv1.TLSGroupSecP384r1) + "  ",
			expected:    []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384},
			expectErr:   false,
		},
		{
			description:  "unsupported curve in list causes error",
			inputValue:   string(configv1.TLSGroupX25519) + ",InvalidCurve",
			expected:     nil,
			expectErr:    true,
			errSubstring: "are not supported: [InvalidCurve]",
		},
		{
			description:  "empty or whitespace only causes error",
			inputValue:   "  ,  :  ",
			expected:     nil,
			expectErr:    true,
			errSubstring: "no valid curves found",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			actual, err := parseCurvePreferences(tc.inputValue)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.errSubstring)
				}
				if tc.errSubstring != "" && !strings.Contains(err.Error(), tc.errSubstring) {
					t.Errorf("expected error containing %q, got %q", tc.errSubstring, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !cmp.Equal(actual, tc.expected) {
					t.Errorf("expected %v, got %v", tc.expected, actual)
				}
			}
		})
	}
}

// TestValidate verifies the checks performed by TemplateRouterOptions.Validate.
// Each test case starts from a set of options that pass validation and mutates
// only the fields relevant to the check being exercised.  Checks that need
// heavy setup or that have a large number of cases of their own should get a
// dedicated test function instead.
func TestValidate(t *testing.T) {
	const reloadScript = "/var/lib/haproxy/reload-haproxy"

	// validOptions returns options that pass Validate.
	validOptions := func() *TemplateRouterOptions {
		return &TemplateRouterOptions{
			TemplateRouter: TemplateRouter{
				TemplateFile: "/var/lib/haproxy/conf/haproxy-config.template",
				ReloadScript: reloadScript,
			},
		}
	}

	testCases := []struct {
		description string
		// mutate modifies the valid options to exercise a specific check.
		mutate func(t *testing.T, o *TemplateRouterOptions)
		// expectedError is a substring of the expected error message, or
		// empty if Validate is expected to succeed.
		expectedError string
	}{
		{
			description: "valid options",
			mutate:      func(t *testing.T, o *TemplateRouterOptions) {},
		},
		{
			description: "supported metrics type",
			mutate:      func(t *testing.T, o *TemplateRouterOptions) { o.MetricsType = "haproxy" },
		},
		{
			description:   "unsupported metrics type",
			mutate:        func(t *testing.T, o *TemplateRouterOptions) { o.MetricsType = "foo" },
			expectedError: "supported metrics types are: haproxy",
		},
		{
			description: "update status with router name",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				o.UpdateStatus = true
				o.RouterName = "default"
			},
		},
		{
			description:   "update status without router name",
			mutate:        func(t *testing.T, o *TemplateRouterOptions) { o.UpdateStatus = true },
			expectedError: "router must have a name to identify itself in route status",
		},
		{
			description:   "missing template file",
			mutate:        func(t *testing.T, o *TemplateRouterOptions) { o.TemplateFile = "" },
			expectedError: "template file must be specified",
		},
		{
			description: "existing default destination CA",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				path := filepath.Join(t.TempDir(), "ca.crt")
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatalf("failed to create CA file: %v", err)
				}
				o.DefaultDestinationCAPath = path
			},
		},
		{
			description: "missing default destination CA",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				o.DefaultDestinationCAPath = filepath.Join(t.TempDir(), "missing.crt")
			},
			expectedError: "unable to load default destination CA certificate",
		},
		{
			description: "neither reload script nor admin socket",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				o.ReloadScript = ""
				o.HAProxyAdminUnixSocket = ""
			},
			expectedError: "either the reload script or the HAProxy admin unix socket must be specified",
		},
		{
			description: "reload script only",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				o.ReloadScript = reloadScript
				o.HAProxyAdminUnixSocket = ""
			},
		},
		{
			description: "admin socket only",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				o.ReloadScript = ""
				o.HAProxyAdminUnixSocket = newUnixSocket(t)
			},
		},
		{
			description: "missing admin socket",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				o.HAProxyAdminUnixSocket = filepath.Join(t.TempDir(), "missing.sock")
			},
			expectedError: "unable to find the HAProxy admin unix socket",
		},
		{
			description: "admin socket is not a unix socket",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				path := filepath.Join(t.TempDir(), "admin.sock")
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatalf("failed to create file: %v", err)
				}
				o.HAProxyAdminUnixSocket = path
			},
			expectedError: "is not a unix socket",
		},
		{
			description: "both reload script and admin socket",
			mutate: func(t *testing.T, o *TemplateRouterOptions) {
				o.ReloadScript = reloadScript
				o.HAProxyAdminUnixSocket = newUnixSocket(t)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			o := validOptions()
			tc.mutate(t, o)
			err := o.Validate()
			switch {
			case tc.expectedError == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.expectedError != "" && err == nil:
				t.Fatalf("expected error containing %q, got nil", tc.expectedError)
			case err != nil && !strings.Contains(err.Error(), tc.expectedError):
				t.Fatalf("expected error containing %q, got %q", tc.expectedError, err.Error())
			}
		})
	}
}

// newUnixSocket creates a listening unix socket in a temporary directory and
// returns its path. The socket is closed when the test finishes.
func newUnixSocket(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "admin.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("failed to create unix socket: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return path
}

// TestFIPSEnabled verifies that fipsEnabled correctly interprets the content
// of the kernel's fips_enabled file.
func TestFIPSEnabled(t *testing.T) {
	testCases := []struct {
		name        string
		content     *string
		expected    bool
		expectError bool
	}{
		{name: "FIPS enabled", content: ptr.To("1\n"), expected: true},
		{name: "FIPS enabled without newline", content: ptr.To("1"), expected: true},
		{name: "FIPS disabled", content: ptr.To("0\n"), expected: false},
		{name: "missing file", content: nil, expected: false},
		{name: "empty file", content: ptr.To(""), expectError: true},
		{name: "unexpected number", content: ptr.To("2\n"), expectError: true},
		{name: "non-numeric content", content: ptr.To("yes\n"), expectError: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fips_enabled")
			if tc.content != nil {
				if err := os.WriteFile(path, []byte(*tc.content), 0644); err != nil {
					t.Fatal(err)
				}
			}
			defer func(orig string) { fipsEnabledPath = orig }(fipsEnabledPath)
			fipsEnabledPath = path

			actual, err := fipsEnabled()
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if actual != tc.expected {
				t.Errorf("expected %v, got %v", tc.expected, actual)
			}
		})
	}

	t.Run("unreadable path", func(t *testing.T) {
		// Reading a directory fails with an error other than "not exist".
		defer func(orig string) { fipsEnabledPath = orig }(fipsEnabledPath)
		fipsEnabledPath = t.TempDir()

		if _, err := fipsEnabled(); err == nil {
			t.Fatal("expected an error, got nil")
		}
	})
}

// TestResolveQAT verifies that QAT is enabled only if it is requested and
// FIPS mode is known to be disabled.
func TestResolveQAT(t *testing.T) {
	testCases := []struct {
		name      string
		requested bool
		fips      bool
		fipsErr   error
		expected  bool
	}{
		{
			name:      "not requested",
			requested: false,
			expected:  false,
		},
		{
			name:      "not requested, FIPS enabled",
			requested: false,
			fips:      true,
			expected:  false,
		},
		{
			name:      "requested, FIPS disabled",
			requested: true,
			fips:      false,
			expected:  true,
		},
		{
			name:      "requested, FIPS enabled",
			requested: true,
			fips:      true,
			expected:  false,
		},
		{
			name:      "requested, FIPS unknown",
			requested: true,
			fipsErr:   errors.New("permission denied"),
			expected:  false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			isFIPSEnabled := func() (bool, error) { return tc.fips, tc.fipsErr }
			if actual := resolveQAT(tc.requested, isFIPSEnabled); actual != tc.expected {
				t.Errorf("expected %v, got %v", tc.expected, actual)
			}
		})
	}
}

// haproxy34Reply is the "show version" reply of a packaged HAProxy 3.4.
const haproxy34Reply = "3.4.8-1b15b69\n"

// captureLogs replaces the package logger, for the duration of the test, with
// one that records every log line, including the verbosity 2 ones, and returns
// a function that reports the lines logged so far.
func captureLogs(t *testing.T) func() []string {
	t.Helper()
	var lock sync.Mutex
	var lines []string
	original := log
	log = funcr.New(func(_, args string) {
		lock.Lock()
		defer lock.Unlock()
		lines = append(lines, args)
	}, funcr.Options{Verbosity: 2})
	t.Cleanup(func() { log = original })
	return func() []string {
		lock.Lock()
		defer lock.Unlock()
		return append([]string(nil), lines...)
	}
}

// countLogs returns how many lines contain all the given substrings.
func countLogs(lines []string, substrings ...string) int {
	count := 0
	for _, line := range lines {
		matches := true
		for _, s := range substrings {
			matches = matches && strings.Contains(line, s)
		}
		if matches {
			count++
		}
	}
	return count
}

// hangHAProxy emulates an unresponsive HAProxy on unixSocket, accepting
// connections but never replying to them.
func hangHAProxy(t *testing.T, unixSocket string) {
	t.Helper()
	listener, err := net.Listen("unix", unixSocket)
	if err != nil {
		t.Fatal(err)
	}
	var lock sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		listener.Close()
		lock.Lock()
		defer lock.Unlock()
		for _, conn := range conns {
			conn.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			lock.Lock()
			conns = append(conns, conn)
			lock.Unlock()
		}
	}()
}

// haproxyVersionSocket returns the path of a unix socket, not created, in a
// short temporary directory, keeping it under the unix socket path limit.
func haproxyVersionSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "haproxy-version-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "admin.sock")
}

// serveHAProxyVersion emulates the HAProxy master socket on unixSocket,
// replying to "show version" with reply, and returns the number of "show
// version" requests received so far.
func serveHAProxyVersion(t *testing.T, unixSocket, reply string) *atomic.Int32 {
	t.Helper()
	listener, err := net.Listen("unix", unixSocket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	requests := &atomic.Int32{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 1024)
			n, _ := conn.Read(buf)
			if strings.TrimSpace(string(buf[:n])) == "show version" {
				requests.Add(1)
				_, _ = conn.Write([]byte(reply))
			}
			conn.Close()
		}
	}()
	return requests
}

// TestDetectHAProxyVersion verifies that a reply from a responsive HAProxy is
// parsed, and that a reply that cannot be parsed is an error straight away,
// without retrying. The parser itself is covered by the haproxy util tests.
func TestDetectHAProxyVersion(t *testing.T) {
	testCases := []struct {
		name          string
		reply         string
		expectedCore  haproxyutil.Version
		expectedFull  string
		expectedError string
	}{
		{
			name:         "valid version",
			reply:        haproxy34Reply,
			expectedCore: haproxyutil.Version{Major: 3, Minor: 4, Patch: 8},
			expectedFull: "3.4.8-1b15b69",
		},
		{
			name:          "unparseable version",
			reply:         "3.4-dev6\n",
			expectedError: `returned an unparseable version: "3.4-dev6" is not a valid HAProxy version`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			socket := haproxyVersionSocket(t)
			requests := serveHAProxyVersion(t, socket, tc.reply)

			// The interval is shorter than the timeout, so a retry would be
			// counted as a second request.
			version, err := detectHAProxyVersion(context.Background(), socket, 100*time.Millisecond, 10*time.Second)

			if got := requests.Load(); got != 1 {
				t.Errorf("expected exactly 1 show version request, got %d", got)
			}
			if tc.expectedError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.expectedError) {
					t.Fatalf("expected error containing %q, got %v", tc.expectedError, err)
				}
				if version.Known() {
					t.Errorf("expected an unknown version on error, got %s", version)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			core, known := version.Core()
			if !known || core != tc.expectedCore {
				t.Errorf("expected core %s, got %s (known=%v)", tc.expectedCore, core, known)
			}
			if version.Full() != tc.expectedFull {
				t.Errorf("expected full version %q, got %q", tc.expectedFull, version.Full())
			}
		})
	}
}

// TestDetectHAProxyVersionTransportFailures verifies that failures to talk to
// HAProxy are retried until the overall timeout expires, or the context is
// cancelled.
func TestDetectHAProxyVersionTransportFailures(t *testing.T) {
	t.Run("missing socket fails after the timeout", func(t *testing.T) {
		logs := captureLogs(t)
		socket := haproxyVersionSocket(t)
		const timeout = 300 * time.Millisecond

		start := time.Now()
		version, err := detectHAProxyVersion(context.Background(), socket, 20*time.Millisecond, timeout)
		elapsed := time.Since(start)

		expectedError := `cannot read the HAProxy version from "` + socket + `": timed out after 300ms; last error: `
		if err == nil || !strings.Contains(err.Error(), expectedError) {
			t.Fatalf("expected error containing %q, got %v", expectedError, err)
		}
		if retries := countLogs(logs(), "failed to read the HAProxy version, trying again"); retries < 2 {
			t.Errorf("expected more than one attempt, got %d failed attempts logged", retries)
		}
		if version.Known() {
			t.Errorf("expected an unknown version on error, got %s", version)
		}
		if elapsed < timeout {
			t.Errorf("expected to retry until the %s timeout, took %s", timeout, elapsed)
		}
	})

	t.Run("unresponsive haproxy fails after the timeout", func(t *testing.T) {
		socket := haproxyVersionSocket(t)
		hangHAProxy(t, socket)
		const timeout = 300 * time.Millisecond

		// The timeout should interrupt the ongoing attempt, which would
		// otherwise wait for the default timeout of the HAProxy client.
		const clientTimeout = 5 * time.Second
		start := time.Now()
		_, err := detectHAProxyVersion(context.Background(), socket, 20*time.Millisecond, timeout)
		elapsed := time.Since(start)

		if err == nil || !strings.Contains(err.Error(), "timed out after 300ms") {
			t.Fatalf("expected a timeout error, got %v", err)
		}
		if elapsed < timeout || elapsed >= clientTimeout {
			t.Errorf("expected the %s timeout to interrupt the attempt, took %s", timeout, elapsed)
		}
	})

	t.Run("socket available after some attempts succeeds", func(t *testing.T) {
		logs := captureLogs(t)
		socket := haproxyVersionSocket(t)
		type result struct {
			version haproxyutil.HAProxyVersion
			err     error
		}
		done := make(chan result, 1)
		go func() {
			version, err := detectHAProxyVersion(context.Background(), socket, 20*time.Millisecond, 10*time.Second)
			done <- result{version: version, err: err}
		}()

		// HAProxy starts listening only after some failed attempts
		time.Sleep(200 * time.Millisecond)
		requests := serveHAProxyVersion(t, socket, haproxy34Reply)
		r := <-done
		version, err := r.version, r.err
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if core, _ := version.Core(); core != (haproxyutil.Version{Major: 3, Minor: 4, Patch: 8}) {
			t.Errorf("unexpected version: %s", version)
		}
		if got := requests.Load(); got != 1 {
			t.Errorf("expected exactly 1 show version request, got %d", got)
		}
		if failures := countLogs(logs(), "failed to read the HAProxy version, trying again"); failures < 1 {
			t.Errorf("expected failed attempts before the socket was available, got %d", failures)
		}
	})

	t.Run("cancelled context stops retrying", func(t *testing.T) {
		socket := haproxyVersionSocket(t)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)

		start := time.Now()
		_, err := detectHAProxyVersion(ctx, socket, 20*time.Millisecond, time.Minute)
		elapsed := time.Since(start)

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected a context cancelled error, got %v", err)
		}
		if !strings.Contains(err.Error(), socket) {
			t.Errorf("expected the error to name the socket %q, got %v", socket, err)
		}
		if elapsed < 100*time.Millisecond || elapsed > 5*time.Second {
			t.Errorf("expected to stop right after the context is cancelled, took %s", elapsed)
		}
	})
}

// TestResolveHAProxyVersion verifies that the version is read from the admin
// socket if configured, failing if it cannot be read, and that it is unknown
// otherwise, when HAProxy is managed via a reload script.
func TestResolveHAProxyVersion(t *testing.T) {
	t.Run("embedded mode does not query haproxy", func(t *testing.T) {
		logs := captureLogs(t)
		version, err := resolveHAProxyVersion(context.Background(), "", time.Millisecond, time.Millisecond)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if version.Known() || version.UnknownReason() != haproxyutil.UnknownVersionReasonEmbedded {
			t.Errorf("expected an unknown version on embedded mode, got %s", version)
		}
		if version.SupportsAutoSNIOptOut() {
			t.Error("expected SupportsAutoSNIOptOut() to be false on embedded mode")
		}
		if countLogs(logs(), `"msg"="HAProxy version is unknown"`, `"reason"="embedded"`) != 1 {
			t.Errorf("expected the unknown version to be logged, got %q", logs())
		}
	})

	t.Run("sidecar mode reads the version", func(t *testing.T) {
		socket := haproxyVersionSocket(t)
		requests := serveHAProxyVersion(t, socket, haproxy34Reply)

		version, err := resolveHAProxyVersion(context.Background(), socket, 20*time.Millisecond, 10*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if version.String() != `3.4.8 ("3.4.8-1b15b69")` || !version.SupportsAutoSNIOptOut() {
			t.Errorf("unexpected version: %s", version)
		}
		if got := requests.Load(); got != 1 {
			t.Errorf("expected exactly 1 show version request, got %d", got)
		}
	})

	t.Run("sidecar mode fails if the version cannot be read", func(t *testing.T) {
		socket := haproxyVersionSocket(t)
		serveHAProxyVersion(t, socket, "HAProxy version 3.4.8\n")

		_, err := resolveHAProxyVersion(context.Background(), socket, 20*time.Millisecond, 10*time.Second)
		if err == nil || !strings.Contains(err.Error(), "returned an unparseable version") {
			t.Fatalf("expected an unparseable version error, got %v", err)
		}
	})
}

// TestRouterConfigsHAProxyVersion verifies that the HAProxy version reaches
// both the dynamic config manager and the template plugin, which use it to
// decide whether re-encrypt servers opt out of the automatic SNI selection.
func TestRouterConfigsHAProxyVersion(t *testing.T) {
	version := haproxyutil.NewDetectedHAProxyVersion(haproxyutil.Version{Major: 3, Minor: 4, Patch: 8}, "3.4.8-1b15b69")
	o := &TemplateRouterOptions{}

	if got := o.configManagerOptions("unix:///var/lib/haproxy/run/haproxy.sock", version).HAProxyVersion; got != version {
		t.Errorf("expected the dynamic config manager to get HAProxy version %s, got %s", version, got)
	}
	if got := o.templatePluginConfig(context.Background(), nil, -1, "", "", nil, version).HAProxyVersion; got != version {
		t.Errorf("expected the template plugin to get HAProxy version %s, got %s", version, got)
	}
}

// TestUsesManagedCRLs verifies that usesManagedCRLs returns true only when the
// HAProxy configuration uses the CRL file that the router manages.
func TestUsesManagedCRLs(t *testing.T) {
	const (
		caFile  = "/etc/pki/tls/client-ca/ca-bundle.pem"
		crlFile = "/etc/pki/tls/client-crl/crls.pem"
	)
	testCases := []struct {
		name     string
		auth     string
		ca       string
		crl      string
		expected bool
	}{
		{name: "required verification with managed CRLs", auth: "required", ca: caFile, expected: true},
		{name: "optional verification with managed CRLs", auth: "optional", ca: caFile, expected: true},
		// The template specifies the managed CRL file for any non-empty
		// ROUTER_MUTUAL_TLS_AUTH value, including "none".
		{name: "verify none with managed CRLs", auth: "none", ca: caFile, expected: true},
		{name: "explicit CRL file", auth: "required", ca: caFile, crl: crlFile, expected: false},
		{name: "explicit CRL file without client CA", auth: "required", crl: crlFile, expected: false},
		{name: "verification without client CA", auth: "required", expected: false},
		{name: "verification disabled without ROUTER_MUTUAL_TLS_AUTH", ca: caFile, expected: false},
		{name: "no mutual TLS", expected: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROUTER_MUTUAL_TLS_AUTH", tc.auth)
			t.Setenv("ROUTER_MUTUAL_TLS_AUTH_CA", tc.ca)
			t.Setenv("ROUTER_MUTUAL_TLS_AUTH_CRL", tc.crl)
			if actual := usesManagedCRLs(); actual != tc.expected {
				t.Errorf("expected %v, got %v", tc.expected, actual)
			}
		})
	}
}
