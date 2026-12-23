package templaterouter

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"text/template"

	haproxyconfparser "github.com/haproxytech/config-parser/v4"
	haproxyconfparsererrors "github.com/haproxytech/config-parser/v4/errors"
	haproxyconfparseroptions "github.com/haproxytech/config-parser/v4/options"
	haproxyconfparseractions "github.com/haproxytech/config-parser/v4/parsers/http/actions"
	haproxyconfparsertypes "github.com/haproxytech/config-parser/v4/types"
	routev1 "github.com/openshift/api/route/v1"
	templateutil "github.com/openshift/router/pkg/router/template/util"
	haproxyutil "github.com/openshift/router/pkg/router/template/util/haproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Versions of HAProxy used by tests that depend on its capabilities.
var (
	testHAProxy32      = haproxyutil.NewDetectedHAProxyVersion(haproxyutil.Version{Major: 3, Minor: 2, Patch: 15}, "3.2.15-1a2b3c")
	testHAProxy34      = haproxyutil.NewDetectedHAProxyVersion(haproxyutil.Version{Major: 3, Minor: 4, Patch: 8}, "3.4.8-1b15b69")
	testHAProxyUnknown = haproxyutil.NewUnknownHAProxyVersion(haproxyutil.UnknownVersionReasonEmbedded)
)

func buildServiceAliasConfig(name, namespace, host, path string, termination routev1.TLSTerminationType, policy routev1.InsecureEdgeTerminationPolicyType, wildcard bool) ServiceAliasConfig {
	certs := make(map[string]Certificate)
	if termination != routev1.TLSTerminationPassthrough {
		certs[host] = Certificate{
			ID:       fmt.Sprintf("id_%s", host),
			Contents: "abcdefghijklmnopqrstuvwxyz",
		}
	}

	return ServiceAliasConfig{
		Name:         name,
		Namespace:    namespace,
		Host:         host,
		Path:         path,
		IsWildcard:   wildcard,
		Certificates: certs,

		TLSTermination:                termination,
		InsecureEdgeTerminationPolicy: policy,
	}
}

func buildTestTemplateState() map[ServiceAliasConfigKey]ServiceAliasConfig {
	state := make(map[ServiceAliasConfigKey]ServiceAliasConfig)

	state["stg:api-route"] = buildServiceAliasConfig("api-route", "stg", "api-stg.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyRedirect, false)
	state["prod:api-route"] = buildServiceAliasConfig("api-route", "prod", "api-prod.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyRedirect, false)
	state["test:api-route"] = buildServiceAliasConfig("api-route", "test", "zzz-production.wildcard.test", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyRedirect, false)
	state["dev:api-route"] = buildServiceAliasConfig("api-route", "dev", "3dev.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyAllow, false)
	state["prod:api-path-route"] = buildServiceAliasConfig("api-path-route", "prod", "api-prod.127.0.0.1.nip.io", "/x/y/z", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyNone, false)

	state["prod:pt-route"] = buildServiceAliasConfig("pt-route", "prod", "passthrough-prod.127.0.0.1.nip.io", "", routev1.TLSTerminationPassthrough, routev1.InsecureEdgeTerminationPolicyNone, false)

	state["prod:wildcard-route"] = buildServiceAliasConfig("wildcard-route", "prod", "api-stg.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyNone, true)
	state["devel2:foo-wildcard-route"] = buildServiceAliasConfig("foo-wildcard-route", "devel2", "devel1.foo.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyAllow, true)
	state["devel2:foo-wildcard-test"] = buildServiceAliasConfig("foo-wildcard-test", "devel2", "something.foo.wildcard.test", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyAllow, true)
	state["dev:pt-route"] = buildServiceAliasConfig("pt-route", "dev", "passthrough-dev.127.0.0.1.nip.io", "", routev1.TLSTerminationPassthrough, routev1.InsecureEdgeTerminationPolicyNone, false)
	state["dev:reencrypt-route"] = buildServiceAliasConfig("reencrypt-route", "dev", "reencrypt-dev.127.0.0.1.nip.io", "", routev1.TLSTerminationReencrypt, routev1.InsecureEdgeTerminationPolicyRedirect, false)

	state["dev:admin-route"] = buildServiceAliasConfig("admin-route", "dev", "3app-admin.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyNone, false)

	state["prod:backend-route"] = buildServiceAliasConfig("backend-route", "prod", "backend-app.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyRedirect, false)
	state["zzz:zed-route"] = buildServiceAliasConfig("zed-route", "zzz", "zed.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyAllow, false)

	return state
}

func checkExpectedOrderPrefixes(lines, expectedOrder []string) error {
	if len(lines) != len(expectedOrder) {
		return fmt.Errorf("sorted data length %d did not match expected length %d", len(lines), len(expectedOrder))
	}

	for idx, prefix := range expectedOrder {
		if !strings.HasPrefix(lines[idx], prefix) {
			return fmt.Errorf("sorted data %s at index %d did not match prefix expectation %s", lines[idx], idx, prefix)
		}
	}

	return nil
}

func checkExpectedOrderSuffixes(lines, expectedOrder []string) error {
	if len(lines) != len(expectedOrder) {
		return fmt.Errorf("sorted data length %d did not match expected length %d", len(lines), len(expectedOrder))
	}

	for idx, suffix := range expectedOrder {
		if !strings.HasSuffix(lines[idx], suffix) {
			return fmt.Errorf("sorted data %s at index %d did not match suffix expectation %s", lines[idx], idx, suffix)
		}
	}

	return nil
}

func TestFirstMatch(t *testing.T) {
	testCases := []struct {
		name    string
		pattern string
		inputs  []string
		match   string
	}{
		// Make sure we are anchoring the regex at the start and end
		{
			name:    "exact match no-substring",
			pattern: `asd`,
			inputs:  []string{"123asd123", "asd456", "123asd", "asd"},
			match:   "asd",
		},
		// Test that basic regex stuff works
		{
			name:    "don't match newline",
			pattern: `.*asd.*`,
			inputs:  []string{"123\nasd123", "123asd123", "asd"},
			match:   "123asd123",
		},
		{
			name:    "match newline",
			pattern: `(?s).*asd.*`,
			inputs:  []string{"123\nasd123", "123asd123"},
			match:   "123\nasd123",
		},
		{
			name:    "match multiline",
			pattern: `(?m)(^asd\d$\n?)+`,
			inputs:  []string{"asd1\nasd2\nasd3\n", "asd1"},
			match:   "asd1\nasd2\nasd3\n",
		},
		{
			name:    "don't match multiline",
			pattern: `(^asd\d$\n?)+`,
			inputs:  []string{"asd1\nasd2\nasd3\n", "asd1", "asd2"},
			match:   "asd1",
		},
		// Make sure that we group their pattern separately from the anchors
		{
			name:    "prefix alternation",
			pattern: `|asd`,
			inputs:  []string{"anything"},
			match:   "",
		},
		{
			name:    "postfix alternation",
			pattern: `asd|`,
			inputs:  []string{"anything"},
			match:   "",
		},
		// Make sure that a change in anchor behaviors doesn't break us
		{
			name:    "substring behavior",
			pattern: `(?m)asd`,
			inputs:  []string{"asd\n123"},
			match:   "",
		},
	}

	for _, tt := range testCases {
		match := firstMatch(tt.pattern, tt.inputs...)
		if match != tt.match {
			t.Errorf("%s: expected match of %v to %s is '%s', but didn't", tt.name, tt.inputs, tt.pattern, tt.match)
		}
	}
}

// Test_isPositiveInteger verifies that only integers greater than zero are valid.
func Test_isPositiveInteger(t *testing.T) {
	testCases := []struct {
		name  string
		value string
		want  bool
	}{
		{
			name:  "positive integer",
			value: "1",
			want:  true,
		},
		{
			name:  "zero",
			value: "0",
			want:  false,
		},
		{
			name:  "negative integer",
			value: "-1",
			want:  false,
		},
		{
			name:  "non-integer",
			value: "one",
			want:  false,
		},
		{
			name:  "empty",
			value: "",
			want:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isPositiveInteger(tc.value), "isPositiveInteger(%q)", tc.value)
		})
	}
}

// TestHAProxyRateLimitAnnotationsRequirePositiveIntegers verifies that rate
// limits render only for positive integer annotation values.
func TestHAProxyRateLimitAnnotationsRequirePositiveIntegers(t *testing.T) {
	testCases := []struct {
		name        string
		termination routev1.TLSTerminationType
		value       string
		expected    []string
		unexpected  []string
	}{
		{
			name:        "positive edge rate limits are rendered",
			termination: routev1.TLSTerminationEdge,
			value:       "1",
			expected: []string{
				"src_conn_cur ge  1",
				"src_conn_rate ge 1",
				"src_http_req_rate ge 1",
			},
		},
		{
			name:        "positive passthrough rate limits are rendered",
			termination: routev1.TLSTerminationPassthrough,
			value:       "1",
			expected: []string{
				"src_conn_cur ge  1",
				"src_conn_rate ge 1",
			},
		},
		{
			name:        "zero edge rate limits are not rendered",
			termination: routev1.TLSTerminationEdge,
			value:       "0",
			unexpected: []string{
				"src_conn_cur ge  0",
				"src_conn_rate ge 0",
				"src_http_req_rate ge 0",
			},
		},
		{
			name:        "negative passthrough rate limits are not rendered",
			termination: routev1.TLSTerminationPassthrough,
			value:       "-1",
			unexpected: []string{
				"src_conn_cur ge  -1",
				"src_conn_rate ge -1",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := buildServiceAliasConfig("rate-limited", "test", "example.com", "", tc.termination, routev1.InsecureEdgeTerminationPolicyNone, false)
			config.Annotations = map[string]string{
				"haproxy.router.openshift.io/rate-limit-connections":                "true",
				"haproxy.router.openshift.io/rate-limit-connections.concurrent-tcp": tc.value,
				"haproxy.router.openshift.io/rate-limit-connections.rate-tcp":       tc.value,
				"haproxy.router.openshift.io/rate-limit-connections.rate-http":      tc.value,
			}

			rendered := renderHAProxyConfig(t, templateData{
				BindPorts:    true,
				State:        map[ServiceAliasConfigKey]ServiceAliasConfig{"test:rate-limited": config},
				ServiceUnits: map[ServiceUnitKey]ServiceUnit{},
			})

			for _, expected := range tc.expected {
				assert.Contains(t, rendered, expected)
			}
			for _, unexpected := range tc.unexpected {
				assert.NotContains(t, rendered, unexpected)
			}
		})
	}
}

// TestHAProxyMaxConnectionsVariableRequiresInteger verifies that the special
// value -1 is allowed for ROUTER_MAX_CONNECTIONS.
func TestHAProxyMaxConnectionsVariableRequiresInteger(t *testing.T) {
	t.Setenv("ROUTER_MAX_CONNECTIONS", "-1")

	rendered := renderHAProxyConfig(t, templateData{BindPorts: true})
	assert.Equal(t, 2, strings.Count(rendered, "maxconn -1"))
}

// TestHAProxyQATConfig verifies that the QAT directives are added to the
// global section only if QAT is enabled.
func TestHAProxyQATConfig(t *testing.T) {
	qatDirectives := "\n  ssl-provider default\n  ssl-provider qatprovider\n  ssl-mode-async\n"
	testCases := []struct {
		name      string
		enableQAT bool
	}{
		{name: "QAT disabled", enableQAT: false},
		{name: "QAT enabled", enableQAT: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rendered := renderHAProxyConfig(t, templateData{BindPorts: true, EnableQAT: tc.enableQAT})
			global, _, found := strings.Cut(rendered, "\ndefaults\n")
			require.True(t, found, "missing defaults section")
			if tc.enableQAT {
				// the whole config should have one copy of the directives
				assert.Equal(t, 1, strings.Count(rendered, "ssl-provider default"))
				assert.Equal(t, 1, strings.Count(rendered, "ssl-provider qatprovider"))
				assert.Equal(t, 1, strings.Count(rendered, "ssl-mode-async"))
				// ensure the directives are in the global section
				assert.Contains(t, global, qatDirectives)
			} else {
				assert.NotContains(t, rendered, "ssl-provider")
				assert.NotContains(t, rendered, "ssl-mode-async")
			}
		})
	}
}

// TestHAProxyDisableH2UpgradeConfig verifies that the implicit HTTP/2 upgrade
// is disabled on the HTTP frontends that receive client traffic only if
// ROUTER_DISABLE_H2_UPGRADE is true, regardless of ROUTER_DISABLE_HTTP2, and
// that TCP frontends never disable it, since the option requires HTTP mode.
func TestHAProxyDisableH2UpgradeConfig(t *testing.T) {
	const directive = "option disable-h2-upgrade"
	frontends := []struct {
		http bool
		name string
	}{
		{http: true, name: "listen stats"},
		{http: true, name: "frontend public"},
		{http: true, name: "frontend fe_sni"},
		{http: true, name: "frontend fe_no_sni"},
		{http: false, name: "frontend public_ssl"},
	}

	testCases := []struct {
		name             string
		disableHTTP2     string
		disableH2Upgrade string
		expected         bool
	}{
		{name: "both unset", expected: false},
		{name: "h2 upgrade disable false", disableH2Upgrade: "false", expected: false},
		{name: "h2 upgrade disable true", disableH2Upgrade: "true", expected: true},
		{name: "only http2 disabled", disableHTTP2: "true", expected: false},
		{name: "http2 and h2 upgrade disabled", disableHTTP2: "true", disableH2Upgrade: "true", expected: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROUTER_DISABLE_HTTP2", tc.disableHTTP2)
			t.Setenv("ROUTER_DISABLE_H2_UPGRADE", tc.disableH2Upgrade)

			rendered := renderHAProxyConfig(t, templateData{BindPorts: true})
			sections := configSections(rendered)

			for _, f := range frontends {
				section, found := sections[f.name]
				require.True(t, found, "missing %s", f.name)
				if f.http && tc.expected {
					assert.True(t, sectionHasDirective(section, directive), "missing %s: %s", directive, section)
				} else {
					assert.False(t, sectionHasDirective(section, directive), "have %s: %s", directive, section)
				}
			}
		})
	}
}

// configSections returns the content of each section of a rendered HAProxy
// configuration, indexed by the section header, for example "frontend public".
func configSections(rendered string) map[string]string {
	sections := make(map[string]string)
	var header string
	var content strings.Builder
	flush := func() {
		if header != "" {
			sections[header] = content.String()
		}
		content.Reset()
	}
	for line := range strings.SplitSeq(rendered, "\n") {
		// The template always renders the config having section headers unindented.
		// A valid HAProxy keyword starting a new section has [a..z] as its prefix.
		if line != "" && line[0] >= 'a' && line[0] <= 'z' {
			flush()
			header = strings.Join(strings.Fields(line), " ")
		}
		content.WriteString(line)
		content.WriteString("\n")
	}
	flush()
	return sections
}

// sectionHasDirective reports whether a section contains the given directive,
// ignoring indentation.
func sectionHasDirective(section, directive string) bool {
	for line := range strings.SplitSeq(section, "\n") {
		if strings.Join(strings.Fields(line), " ") == directive {
			return true
		}
	}
	return false
}

// TestHAProxyAutoSNIOptOutConfig verifies that re-encrypt servers opt out of
// the automatic SNI selection only if the HAProxy version supports it, right
// after the existing TLS options, which are kept untouched, and that servers
// of other route types never opt out.
func TestHAProxyAutoSNIOptOutConfig(t *testing.T) {
	t.Setenv("ROUTER_DISABLE_HTTP2", "")
	t.Setenv("ROUTER_BACKEND_CHECK_INTERVAL", "")
	t.Setenv("ROUTER_BACKEND_PROCESS_ENDPOINTS", "")

	const optOut = " no-sni-auto no-check-sni-auto"
	const workingDir = "/var/lib/haproxy"
	const defaultCA = "/var/run/configmaps/service-ca/service-ca.crt"

	svcKey := ServiceUnitKey("dev/app")
	serviceUnits := map[ServiceUnitKey]ServiceUnit{
		svcKey: {
			Name:     "dev/app",
			Hostname: "app.dev.svc",
			EndpointTable: []Endpoint{
				{ID: "ept1", IP: "10.0.1.11", Port: "8443", IdHash: "hash1"},
				{ID: "ept2", IP: "10.0.1.12", Port: "8443", IdHash: "hash2"},
			},
		},
	}
	newRoute := func(name string, termination routev1.TLSTerminationType) ServiceAliasConfig {
		cfg := buildServiceAliasConfig(name, "dev", name+".apps.example.com", "", termination, routev1.InsecureEdgeTerminationPolicyNone, false)
		cfg.ServiceUnitNames = map[ServiceUnitKey]int32{svcKey: 1}
		cfg.ActiveServiceUnits = 1
		cfg.ActiveEndpoints = 2
		return cfg
	}

	testCases := []struct {
		name string
		// configure customizes the re-encrypt route
		configure func(cfg *ServiceAliasConfig)
		defaultCA string
		// disableHTTP2 disables HTTP/2, which removes ALPN from the servers
		disableHTTP2 bool
		// tlsOptions are the expected options of the re-encrypt servers,
		// excluding the auto SNI opt-out
		tlsOptions string
	}{
		{
			name: "re-encrypt with route destination CA",
			configure: func(cfg *ServiceAliasConfig) {
				cfg.Certificates[cfg.Host+destCertPostfix] = Certificate{ID: "dev:reencrypt_pod", Contents: "destination-ca"}
			},
			tlsOptions: " ssl alpn h2,http/1.1 verify required ca-file " + workingDir + "/router/cacerts/dev:reencrypt.pem",
		},
		{
			name: "re-encrypt with default destination CA and service hostname verification",
			configure: func(cfg *ServiceAliasConfig) {
				cfg.VerifyServiceHostname = true
			},
			defaultCA:  defaultCA,
			tlsOptions: " ssl alpn h2,http/1.1 verifyhost app.dev.svc verify required ca-file " + defaultCA,
		},
		{
			name:       "re-encrypt without destination CA",
			configure:  func(cfg *ServiceAliasConfig) {},
			tlsOptions: " ssl alpn h2,http/1.1 verify none",
		},
		{
			name:         "re-encrypt without destination CA and HTTP/2 disabled",
			configure:    func(cfg *ServiceAliasConfig) {},
			disableHTTP2: true,
			tlsOptions:   " ssl verify none",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.disableHTTP2 {
				t.Setenv("ROUTER_DISABLE_HTTP2", "true")
			}
			reencrypt := newRoute("reencrypt", routev1.TLSTerminationReencrypt)
			tc.configure(&reencrypt)
			state := map[ServiceAliasConfigKey]ServiceAliasConfig{
				"dev:reencrypt":   reencrypt,
				"dev:insecure":    newRoute("insecure", ""),
				"dev:edge":        newRoute("edge", routev1.TLSTerminationEdge),
				"dev:passthrough": newRoute("passthrough", routev1.TLSTerminationPassthrough),
			}
			render := func(version haproxyutil.HAProxyVersion) (string, map[string][]string) {
				rendered := renderHAProxyConfig(t, templateData{
					WorkingDir:           workingDir,
					State:                state,
					ServiceUnits:         serviceUnits,
					DefaultDestinationCA: tc.defaultCA,
					BindPorts:            true,
					HAProxyVersion:       version,
				})
				return rendered, serverLinesByBackend(rendered)
			}

			rendered34, servers34 := render(testHAProxy34)
			rendered32, servers32 := render(testHAProxy32)
			renderedUnknown, _ := render(testHAProxyUnknown)

			// re-encrypt servers opt out on 3.4, right after the TLS options
			require.Len(t, servers34["be_secure:dev:reencrypt"], 2)
			for _, line := range servers34["be_secure:dev:reencrypt"] {
				assert.Contains(t, line, tc.tlsOptions+optOut+" check inter 5000ms")
			}
			assert.Equal(t, 2, strings.Count(rendered34, optOut))

			// servers of other route types never opt out
			for _, backend := range []string{"be_http:dev:insecure", "be_edge_http:dev:edge", "be_tcp:dev:passthrough"} {
				require.Len(t, servers34[backend], 2, backend)
				for _, line := range servers34[backend] {
					assert.NotContains(t, line, "sni-auto", backend)
				}
			}

			// no server opts out on 3.2 or with an unknown version
			for _, line := range servers32["be_secure:dev:reencrypt"] {
				assert.Contains(t, line, tc.tlsOptions+" check inter 5000ms")
			}
			assert.NotContains(t, rendered32, "sni-auto")
			assert.NotContains(t, renderedUnknown, "sni-auto")
			assert.Equal(t, rendered32, renderedUnknown)

			// nothing else changes, including TLS verification and health check options
			assert.Equal(t, rendered32, strings.ReplaceAll(rendered34, optOut, ""))
		})
	}
}

// serverLinesByBackend returns the server lines of each backend of a rendered
// HAProxy configuration, indexed by the backend name.
func serverLinesByBackend(rendered string) map[string][]string {
	servers := make(map[string][]string)
	var backend string
	for _, line := range strings.Split(rendered, "\n") {
		if name, found := strings.CutPrefix(line, "backend "); found {
			backend = strings.TrimSpace(name)
			continue
		}
		if strings.HasPrefix(line, "  server ") {
			servers[backend] = append(servers[backend], line)
		}
	}
	return servers
}

// TestHAProxyHSTSHeaderAnnotation verifies that the HSTS route annotation is
// rendered unchanged when the whole value matches the supported grammar, and
// that any other value is rejected as a whole: no Strict-Transport-Security
// header is rendered, and the generated configuration is identical to the
// configuration for the same routes without the annotation.
func TestHAProxyHSTSHeaderAnnotation(t *testing.T) {
	const (
		hstsAnnotation   = "haproxy.router.openshift.io/hsts_header"
		cookieAnnotation = "router.openshift.io/cookie_name"
		hstsHeaderName   = "Strict-Transport-Security"
		namespace        = "hsts"
	)

	validValues := []string{
		"max-age=31536000",
		"max-age=31536000;includeSubDomains;preload",
		"includeSubDomains;preload;max-age=31536000",
		"max-age=99999 ;  includesubdomains;  PREload",
		`max-age  =  "99999"`,
	}
	invalidValues := map[string]string{
		"empty value":                        "",
		"only spaces":                        "   ",
		"missing max-age directive":          "includeSubDomains;preload",
		"missing max-age value":              "max-age=",
		"trailing semicolon":                 "max-age=31536000;",
		"unknown directive after valid ones": "max-age=31536000;includeSubDomains;preload;unknown",
		"misspelled directive":               "max-age=31536000;includeSubDomain",
	}
	hstsTerminations := []routev1.TLSTerminationType{routev1.TLSTerminationEdge, routev1.TLSTerminationReencrypt}

	// route builds the configuration for a route with the given annotations.
	route := func(name string, termination routev1.TLSTerminationType, annotations map[string]string) ServiceAliasConfig {
		config := buildServiceAliasConfig(name, namespace, name+".example.com", "", termination, routev1.InsecureEdgeTerminationPolicyNone, false)
		config.Annotations = annotations
		return config
	}
	// backendName returns the name of the HAProxy backend for a route.
	backendName := func(config ServiceAliasConfig) string {
		return templateutil.GenerateBackendNamePrefix(config.TLSTermination) + ":" + config.Namespace + ":" + config.Name
	}
	// render renders the HAProxy configuration for the given routes.
	render := func(t *testing.T, routes ...ServiceAliasConfig) string {
		t.Helper()
		state := make(map[ServiceAliasConfigKey]ServiceAliasConfig, len(routes))
		for _, config := range routes {
			state[ServiceAliasConfigKey(config.Namespace+":"+config.Name)] = config
		}
		return renderHAProxyConfig(t, templateData{
			BindPorts:    true,
			State:        state,
			ServiceUnits: map[ServiceUnitKey]ServiceUnit{},
		})
	}
	// parse parses the generated configuration and verifies that it has a
	// backend for each of the given routes.
	parse := func(t *testing.T, rendered string, routes ...ServiceAliasConfig) haproxyconfparser.Parser {
		t.Helper()
		parser, err := haproxyconfparser.New(haproxyconfparseroptions.Reader(strings.NewReader(rendered)))
		require.NoError(t, err, "the generated configuration must parse")
		backends, err := parser.SectionsGet(haproxyconfparser.Backends)
		require.NoError(t, err)
		for _, config := range routes {
			assert.Contains(t, backends, backendName(config))
		}
		return parser
	}
	// hstsHeaders returns the values of the Strict-Transport-Security
	// headers that a backend sets, matching the header by name only.
	hstsHeaders := func(t *testing.T, parser haproxyconfparser.Parser, backend string) []string {
		t.Helper()
		data, err := parser.Get(haproxyconfparser.Backends, backend, "http-response")
		if errors.Is(err, haproxyconfparsererrors.ErrFetch) {
			return nil
		}
		require.NoError(t, err, "backend %s must exist", backend)
		var values []string
		for _, action := range data.([]haproxyconfparsertypes.HTTPAction) {
			if header, ok := action.(*haproxyconfparseractions.SetHeader); ok && strings.EqualFold(header.Name, hstsHeaderName) {
				values = append(values, header.Fmt)
			}
		}
		return values
	}
	// countHSTS returns how many times the generated configuration mentions
	// the Strict-Transport-Security header, ignoring case.
	countHSTS := func(rendered string) int {
		return strings.Count(strings.ToLower(rendered), strings.ToLower(hstsHeaderName))
	}
	// countLines returns how many lines of the generated configuration are
	// equal to line, ignoring indentation.
	countLines := func(rendered, line string) int {
		count := 0
		for _, l := range strings.Split(rendered, "\n") {
			if strings.TrimSpace(l) == line {
				count++
			}
		}
		return count
	}

	t.Run("valid values are rendered unchanged", func(t *testing.T) {
		for _, termination := range hstsTerminations {
			for i, value := range validValues {
				t.Run(fmt.Sprintf("%s/value-%d", termination, i), func(t *testing.T) {
					config := route("valid", termination, map[string]string{hstsAnnotation: value})
					rendered := render(t, config)

					assert.Equal(t, 1, countLines(rendered, "http-response set-header "+hstsHeaderName+" '"+value+"'"))
					assert.Equal(t, 1, countHSTS(rendered))
					parser := parse(t, rendered, config)
					assert.Equal(t, []string{"'" + value + "'"}, hstsHeaders(t, parser, backendName(config)))
				})
			}
		}
	})

	t.Run("annotation is ignored for passthrough and plain HTTP routes", func(t *testing.T) {
		for name, termination := range map[string]routev1.TLSTerminationType{
			"passthrough": routev1.TLSTerminationPassthrough,
			"plain":       "",
		} {
			t.Run(name, func(t *testing.T) {
				config := route("ignored", termination, map[string]string{hstsAnnotation: validValues[1]})
				rendered := render(t, config)

				assert.Zero(t, countHSTS(rendered))
				parse(t, rendered, config)
			})
		}
	})

	t.Run("invalid values are rejected as a whole", func(t *testing.T) {
		for _, termination := range hstsTerminations {
			baseline := render(t, route("rejected", termination, nil))
			for name, value := range invalidValues {
				t.Run(fmt.Sprintf("%s/%s", termination, name), func(t *testing.T) {
					config := route("rejected", termination, map[string]string{hstsAnnotation: value})
					rendered := render(t, config)

					assert.Zero(t, countHSTS(rendered))
					assert.Equal(t, baseline, rendered, "a rejected value must not change the generated configuration")
					parser := parse(t, rendered, config)
					assert.Empty(t, hstsHeaders(t, parser, backendName(config)))
				})
			}
		}
	})

	t.Run("rejected values do not affect other configuration", func(t *testing.T) {
		accepted := []ServiceAliasConfig{
			route("accepted-edge", routev1.TLSTerminationEdge, map[string]string{hstsAnnotation: validValues[0]}),
			route("accepted-reencrypt", routev1.TLSTerminationReencrypt, map[string]string{hstsAnnotation: validValues[1]}),
		}
		others := []ServiceAliasConfig{
			route("passthrough", routev1.TLSTerminationPassthrough, map[string]string{hstsAnnotation: validValues[1]}),
			route("plain", "", nil),
			route("unannotated", routev1.TLSTerminationEdge, nil),
		}
		withoutHSTS := route("rejected", routev1.TLSTerminationEdge, map[string]string{cookieAnnotation: "hstscookie"})
		baselineRoutes := append(append([]ServiceAliasConfig{withoutHSTS}, accepted...), others...)
		baseline := render(t, baselineRoutes...)

		for name, value := range invalidValues {
			t.Run(name, func(t *testing.T) {
				rejected := route("rejected", routev1.TLSTerminationEdge, map[string]string{hstsAnnotation: value, cookieAnnotation: "hstscookie"})
				routes := append(append([]ServiceAliasConfig{rejected}, accepted...), others...)
				rendered := render(t, routes...)

				assert.Equal(t, baseline, rendered, "a rejected value must not change the generated configuration")
				assert.Equal(t, len(accepted), countHSTS(rendered))

				parser := parse(t, rendered, routes...)
				for _, config := range accepted {
					assert.Equal(t, []string{"'" + config.Annotations[hstsAnnotation] + "'"}, hstsHeaders(t, parser, backendName(config)))
				}
				for _, config := range append([]ServiceAliasConfig{rejected}, others...) {
					assert.Empty(t, hstsHeaders(t, parser, backendName(config)))
				}
				cookie, err := parser.Get(haproxyconfparser.Backends, backendName(rejected), "cookie")
				require.NoError(t, err)
				assert.Equal(t, "hstscookie", cookie.(*haproxyconfparsertypes.Cookie).Name)
			})
		}
	})
}

// renderHAProxyConfig renders the HAProxy configuration template with data.
func renderHAProxyConfig(t *testing.T, data templateData) string {
	t.Helper()

	templatePath := filepath.Join("..", "..", "..", "images", "router", "haproxy", "conf", "haproxy-config.template")
	masterTemplate, err := template.New("config").Funcs(helperFunctions).ParseFiles(templatePath)
	require.NoError(t, err)
	require.NotNil(t, masterTemplate)

	configTemplate := masterTemplate.Lookup("conf/haproxy.config")
	require.NotNil(t, configTemplate)
	configTemplate, err = createTemplateWithHelper(configTemplate)
	require.NoError(t, err)
	require.NotNil(t, configTemplate)

	var rendered bytes.Buffer
	require.NoError(t, configTemplate.Execute(&rendered, data))

	return rendered.String()
}

func TestGenerateRouteRegexp(t *testing.T) {
	tests := []struct {
		name     string
		hostname string
		path     string
		wildcard bool

		match   []string
		nomatch []string
	}{
		{
			name:     "no path",
			hostname: "example.com",
			path:     "",
			wildcard: false,
			match: []string{
				"example.com",
				"example.com:80",
				"example.com/",
				"example.com/sub",
				"example.com/sub/",
			},
			nomatch: []string{"other.com"},
		},
		{
			name:     "root path with trailing slash",
			hostname: "example.com",
			path:     "/",
			wildcard: false,
			match: []string{
				"example.com",
				"example.com:80",
				"example.com/",
				"example.com/sub",
				"example.com/sub/",
			},
			nomatch: []string{"other.com"},
		},
		{
			name:     "subpath with trailing slash",
			hostname: "example.com",
			path:     "/sub/",
			wildcard: false,
			match: []string{
				"example.com/sub/",
				"example.com/sub/subsub",
			},
			nomatch: []string{
				"other.com",
				"example.com",
				"example.com:80",
				"example.com/",
				"example.com/sub",    // path with trailing slash doesn't match URL without
				"example.com/subpar", // path segment boundary match required
			},
		},
		{
			name:     "subpath without trailing slash",
			hostname: "example.com",
			path:     "/sub",
			wildcard: false,
			match: []string{
				"example.com/sub",
				"example.com/sub/",
				"example.com/sub/subsub",
			},
			nomatch: []string{
				"other.com",
				"example.com",
				"example.com:80",
				"example.com/",
				"example.com/subpar", // path segment boundary match required
			},
		},
		{
			name:     "wildcard",
			hostname: "www.example.com",
			path:     "/",
			wildcard: true,
			match: []string{
				"www.example.com",
				"www.example.com/",
				"www.example.com/sub",
				"www.example.com/sub/",
				"www.example.com:80",
				"www.example.com:80/",
				"www.example.com:80/sub",
				"www.example.com:80/sub/",
				"foo.example.com",
				"foo.example.com/",
				"foo.example.com/sub",
				"foo.example.com/sub/",
			},
			nomatch: []string{
				"wwwexample.com",
				"foo.bar.example.com",
			},
		},
		{
			name:     "non-wildcard",
			hostname: "www.example.com",
			path:     "/",
			wildcard: false,
			match: []string{
				"www.example.com",
				"www.example.com/",
				"www.example.com/sub",
				"www.example.com/sub/",
				"www.example.com:80",
				"www.example.com:80/",
				"www.example.com:80/sub",
				"www.example.com:80/sub/",
			},
			nomatch: []string{
				"foo.example.com",
				"foo.example.com/",
				"foo.example.com/sub",
				"foo.example.com/sub/",
				"wwwexample.com",
				"foo.bar.example.com",
			},
		},
	}

	for _, tt := range tests {
		r := regexp.MustCompile(generateRouteRegexp(tt.hostname, tt.path, tt.wildcard))
		for _, s := range tt.match {
			if !r.Match([]byte(s)) {
				t.Errorf("%s: expected %s to match %s, but didn't", tt.name, r, s)
			}
		}
		for _, s := range tt.nomatch {
			if r.Match([]byte(s)) {
				t.Errorf("%s: expected %s not to match %s, but did", tt.name, r, s)
			}
		}
	}
}

func TestMatchPattern(t *testing.T) {
	testMatches := []struct {
		name    string
		pattern string
		input   string
	}{
		// Test that basic regex stuff works
		{
			name:    "exact match",
			pattern: `asd`,
			input:   "asd",
		},
		{
			name:    "basic regex",
			pattern: `.*asd.*`,
			input:   "123asd123",
		},
		{
			name:    "match newline",
			pattern: `(?s).*asd.*`,
			input:   "123\nasd123",
		},
		{
			name:    "match multiline",
			pattern: `(?m)(^asd\d$\n?)+`,
			input:   "asd1\nasd2\nasd3\n",
		},
	}

	testNoMatches := []struct {
		name    string
		pattern string
		input   string
	}{
		// Make sure we are anchoring the regex at the start and end
		{
			name:    "no-substring",
			pattern: `asd`,
			input:   "123asd123",
		},
		// Make sure that we group their pattern separately from the anchors
		{
			name:    "prefix alternation",
			pattern: `|asd`,
			input:   "anything",
		},
		{
			name:    "postfix alternation",
			pattern: `asd|`,
			input:   "anything",
		},
		// Make sure that a change in anchor behaviors doesn't break us
		{
			name:    "substring behavior",
			pattern: `(?m)asd`,
			input:   "asd\n123",
		},
		// Check some other regex things that should fail
		{
			name:    "don't match newline",
			pattern: `.*asd.*`,
			input:   "123\nasd123",
		},
		{
			name:    "don't match multiline",
			pattern: `(^asd\d$\n?)+`,
			input:   "asd1\nasd2\nasd3\n",
		},
	}

	for _, tt := range testMatches {
		match := matchPattern(tt.pattern, tt.input)
		if !match {
			t.Errorf("%s: expected %s to match %s, but didn't", tt.name, tt.input, tt.pattern)
		}
	}

	for _, tt := range testNoMatches {
		match := matchPattern(tt.pattern, tt.input)
		if match {
			t.Errorf("%s: expected %s not to match %s, but did", tt.name, tt.input, tt.pattern)
		}
	}
}

func createTempMapFile(prefix string, data []string) (string, error) {
	name := ""
	tempFile, err := os.CreateTemp("", prefix)
	if err != nil {
		return "", fmt.Errorf("unexpected error creating temp file: %v", err)
	}

	name = tempFile.Name()
	if err = tempFile.Close(); err != nil {
		return name, fmt.Errorf("unexpected error creating temp file: %v", err)
	}

	if err := os.WriteFile(name, []byte(strings.Join(data, "\n")), 0664); err != nil {
		return name, fmt.Errorf("unexpected error writing temp file %s: %v", name, err)
	}

	return name, nil
}

func TestGenerateHAProxyCertConfigMap(t *testing.T) {
	td := templateData{
		WorkingDir:   "/path/to",
		State:        buildTestTemplateState(),
		ServiceUnits: make(map[ServiceUnitKey]ServiceUnit),
	}

	expectedOrder := []string{
		"/path/to/router/certs/zzz:zed-route.pem",
		"/path/to/router/certs/test:api-route.pem",
		"/path/to/router/certs/stg:api-route.pem",
		"/path/to/router/certs/prod:wildcard-route.pem",
		"/path/to/router/certs/prod:backend-route.pem",
		"/path/to/router/certs/prod:api-route.pem",
		"/path/to/router/certs/prod:api-path-route.pem",
		"/path/to/router/certs/devel2:foo-wildcard-test.pem",
		"/path/to/router/certs/devel2:foo-wildcard-route.pem",
		"/path/to/router/certs/dev:reencrypt-route.pem",
		"/path/to/router/certs/dev:api-route.pem",
		"/path/to/router/certs/dev:admin-route.pem",
	}

	lines := generateHAProxyCertConfigMap(td)
	if err := checkExpectedOrderPrefixes(lines, expectedOrder); err != nil {
		t.Errorf("TestGenerateHAProxyCertConfigMap error: %v", err)
	}
}

func TestGenerateHAProxyMap(t *testing.T) {
	td := templateData{
		WorkingDir:   "/path/to",
		State:        buildTestTemplateState(),
		ServiceUnits: make(map[ServiceUnitKey]ServiceUnit),
	}

	httpBackendOrder := []string{
		"be_edge_http:zzz:zed-route",
		"be_edge_http:dev:api-route",
		"be_edge_http:devel2:foo-wildcard-test",
		"be_edge_http:devel2:foo-wildcard-route",
	}

	lines := generateHAProxyMap("os_http_be.map", td)
	if err := checkExpectedOrderSuffixes(lines, httpBackendOrder); err != nil {
		t.Errorf("TestGenerateHAProxyMap os_http_be.map error: %v", err)
	}

	edgeReencryptOrder := []string{
		"be_edge_http:test:api-route",
		"be_edge_http:zzz:zed-route",
		"be_secure:dev:reencrypt-route",
		"be_edge_http:prod:backend-route",
		"be_edge_http:stg:api-route",
		"be_edge_http:prod:api-path-route",
		"be_edge_http:prod:api-route",
		"be_edge_http:dev:api-route",
		"be_edge_http:dev:admin-route",
		"be_edge_http:devel2:foo-wildcard-test",
		"be_edge_http:devel2:foo-wildcard-route",
		"be_edge_http:prod:wildcard-route",
	}

	lines = generateHAProxyMap("os_edge_reencrypt_be.map", td)
	if err := checkExpectedOrderSuffixes(lines, edgeReencryptOrder); err != nil {
		t.Errorf("TestGenerateHAProxyMap os_edge_reencrypt_be.map error: %v", err)
	}

	// Need to add these as now we add all the routes in the redirect map which don't have Redirect policy
	// but we differentiate them based on  values 1 and 0 where 1 means Redirect Policy is enabled.
	httpRedirectOrder := []string{
		`^zzz-production\.wildcard\.test\.?(:[0-9]+)?(/.*)?$ 1`,
		`^zed\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 0`,
		`^reencrypt-dev\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 1`,
		`^passthrough-prod\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 0`,
		`^passthrough-dev\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 0`,
		`^backend-app\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 1`,
		`^api-stg\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 1`,
		`^api-prod\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?/x/y/z(/.*)?$ 0`,
		`^api-prod\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 1`,
		`^3dev\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 0`,
		`^3app-admin\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 0`,
		`^[^\.]*\.foo\.wildcard\.test\.?(:[0-9]+)?(/.*)?$ 0`,
		`^[^\.]*\.foo\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 0`,
		`^[^\.]*\.127\.0\.0\.1\.nip\.io\.?(:[0-9]+)?(/.*)?$ 0`,
	}

	lines = generateHAProxyMap("os_route_http_redirect.map", td)
	if err := checkExpectedOrderSuffixes(lines, httpRedirectOrder); err != nil {
		t.Errorf("TestGenerateHAProxyMap os_route_http_redirect.map error: %v", err)
	}

	passthroughOrder := []string{
		"dev:reencrypt-route",
		"prod:pt-route",
		"dev:pt-route",
	}

	lines = generateHAProxyMap("os_tcp_be.map", td)
	if err := checkExpectedOrderSuffixes(lines, passthroughOrder); err != nil {
		t.Errorf("TestGenerateHAProxyMap os_tcp_be.map error: %v", err)
	}

	sniPassthroughOrder := []string{
		`^passthrough-prod\.127\.0\.0\.1\.nip\.io$`,
		`^passthrough-dev\.127\.0\.0\.1\.nip\.io$`,
	}

	lines = generateHAProxyMap("os_sni_passthrough.map", td)
	if err := checkExpectedOrderPrefixes(lines, sniPassthroughOrder); err != nil {
		t.Errorf("TestGenerateHAProxyMap os_sni_passthrough.map error: %v", err)
	}

	certBackendOrder := []string{
		"/path/to/router/certs/zzz:zed-route.pem",
		"/path/to/router/certs/test:api-route.pem",
		"/path/to/router/certs/stg:api-route.pem",
		"/path/to/router/certs/prod:wildcard-route.pem",
		"/path/to/router/certs/prod:backend-route.pem",
		"/path/to/router/certs/prod:api-route.pem",
		"/path/to/router/certs/prod:api-path-route.pem",
		"/path/to/router/certs/devel2:foo-wildcard-test.pem",
		"/path/to/router/certs/devel2:foo-wildcard-route.pem",
		"/path/to/router/certs/dev:reencrypt-route.pem",
		"/path/to/router/certs/dev:api-route.pem",
		"/path/to/router/certs/dev:admin-route.pem",
	}

	for _, tc := range []struct {
		DisableHTTP2       bool
		ExpectedSSLBinding string
	}{
		{
			DisableHTTP2: true,
		},
		{
			DisableHTTP2:       false,
			ExpectedSSLBinding: "[alpn h2,http/1.1]",
		},
	} {
		td.DisableHTTP2 = tc.DisableHTTP2
		lines := generateHAProxyMap("cert_config.map", td)
		if err := checkExpectedOrderPrefixes(lines, certBackendOrder); err != nil {
			t.Errorf("TestGenerateHAProxyMap cert_config.map error: %v", err)
		}
		if tc.ExpectedSSLBinding != "" {
			for _, line := range lines {
				if !strings.Contains(line, tc.ExpectedSSLBinding) {
					t.Errorf("line %q does not contain expected SSL binding %q", line, tc.ExpectedSSLBinding)
				}
			}
		}
	}
}

func TestGetHTTPAliasesGroupedByHost(t *testing.T) {
	aliases := map[ServiceAliasConfigKey]ServiceAliasConfig{
		"project1:route1": {
			Host: "example.com",
			Path: "/",
		},
		"project2:route1": {
			Host: "example.org",
			Path: "/v1",
		},
		"project2:route2": {
			Host: "example.org",
			Path: "/v2",
		},
		"project3.route3": {
			Host:           "example.net",
			TLSTermination: routev1.TLSTerminationPassthrough,
		},
	}

	expected := map[string]map[ServiceAliasConfigKey]ServiceAliasConfig{
		"example.com": {
			"project1:route1": {
				Host: "example.com",
				Path: "/",
			},
		},
		"example.org": {
			"project2:route1": {
				Host: "example.org",
				Path: "/v1",
			},
			"project2:route2": {
				Host: "example.org",
				Path: "/v2",
			},
		},
	}

	result := getHTTPAliasesGroupedByHost(aliases)

	if !reflect.DeepEqual(result, expected) {
		t.Errorf("TestGroupAliasesByHost failed. Got %v expected %v", result, expected)
	}
}

func TestGetPrimaryAliasKey(t *testing.T) {
	testCases := []struct {
		name     string
		input    map[string]ServiceAliasConfig
		expected string
	}{
		{
			name:     "zero input",
			input:    make(map[string]ServiceAliasConfig),
			expected: "",
		},
		{
			name: "Single alias",
			input: map[string]ServiceAliasConfig{
				"project2:route1": {
					Host: "example.org",
					Path: "/v1",
				},
			},
			expected: "project2:route1",
		},
		{
			name: "Aliases with Edge Termination",
			input: map[string]ServiceAliasConfig{
				"project1:route-3": {
					Host:           "example.com",
					Path:           "/",
					TLSTermination: routev1.TLSTerminationEdge,
				},
				"project1:route-1": {
					Host:           "example.com",
					Path:           "/path1",
					TLSTermination: routev1.TLSTerminationEdge,
				},
				"project1:route-2": {
					Host:           "example.com",
					Path:           "/path2",
					TLSTermination: routev1.TLSTerminationEdge,
				},
				"project1:route-4": {
					Host: "example.com",
					Path: "/path4",
				},
			},
			expected: "project1:route-3",
		},
		{
			name: "Aliases with Reencrypt Termination",
			input: map[string]ServiceAliasConfig{
				"project1:route-3": {
					Host:           "example.com",
					Path:           "/",
					TLSTermination: routev1.TLSTerminationReencrypt,
				},
				"project1:route-1": {
					Host:           "example.com",
					Path:           "/path1",
					TLSTermination: routev1.TLSTerminationReencrypt,
				},
				"project1:route-2": {
					Host:           "example.com",
					Path:           "/path2",
					TLSTermination: routev1.TLSTerminationReencrypt,
				},
				"project1:route-4": {
					Host: "example.com",
					Path: "/path4",
				},
			},
			expected: "project1:route-3",
		},
		{
			name: "Non-TLS aliases",
			input: map[string]ServiceAliasConfig{
				"project1:route-3": {
					Host: "example.com",
					Path: "/",
				},
				"project1:route-1": {
					Host: "example.com",
					Path: "/path1",
				},
				"project1:route-2": {
					Host: "example.com",
					Path: "/path2",
				},
				"project1:route-4": {
					Host: "example.com",
					Path: "/path4",
				},
			},
			expected: "project1:route-4",
		},
	}

	for _, test := range testCases {
		result := getPrimaryAliasKey(test.input)

		if result != test.expected {
			t.Errorf("getPrimaryAliasKey failed. When testing for %v got %v expected %v", test.name, result, test.expected)
		}
	}
}

func TestProcessEndpointsForAlias(t *testing.T) {
	router := NewFakeTemplateRouter()
	alias := buildServiceAliasConfig("api-route", "stg", "api-stg.127.0.0.1.nip.io", "", routev1.TLSTerminationEdge, routev1.InsecureEdgeTerminationPolicyRedirect, false)
	suKey := ServiceUnitKey("stg/svc")
	router.CreateServiceUnit(suKey)
	ep1 := Endpoint{
		ID:     "ep1",
		IP:     "ip",
		Port:   "foo",
		IdHash: fmt.Sprintf("%x", md5.Sum([]byte("ep1ipport"))),
	}
	ep2 := Endpoint{
		ID:     "ep2",
		IP:     "ip",
		Port:   "foo",
		IdHash: fmt.Sprintf("%x", md5.Sum([]byte("ep2ipport"))),
	}
	ep3 := Endpoint{
		ID:     "ep3",
		IP:     "ip",
		Port:   "bar",
		IdHash: fmt.Sprintf("%x", md5.Sum([]byte("ep3ipport"))),
	}

	testCases := []struct {
		name           string
		preferPort     string
		endpoints      []Endpoint
		expectedLength int
	}{
		{
			name:           "2 basic endpoints with same Port string",
			preferPort:     "foo",
			endpoints:      []Endpoint{ep1, ep2},
			expectedLength: 2,
		},
		{
			name:           "3 basic endpoints with different Port string",
			preferPort:     "foo",
			endpoints:      []Endpoint{ep1, ep2, ep3},
			expectedLength: 2,
		},
	}

	for _, tc := range testCases {
		alias.PreferPort = tc.preferPort
		endpointsCopy := make([]Endpoint, len(tc.endpoints))
		for i := range tc.endpoints {
			endpointsCopy[i] = tc.endpoints[i]
		}
		router.AddEndpoints(suKey, endpointsCopy)
		svc, _ := router.FindServiceUnit(suKey)
		endpoints := processEndpointsForAlias(alias, svc, "")
		if len(endpoints) != tc.expectedLength {
			t.Errorf("test %s: got wrong number of endpoints. Expected %d got %d", tc.name, tc.expectedLength, len(endpoints))
		}
		if len(tc.endpoints) == tc.expectedLength {
			if !reflect.DeepEqual(tc.endpoints, endpoints) {
				t.Errorf("test %s: endpoints out of order. Expected %v got %v", tc.name, tc.endpoints, endpoints)
			}
		}
		router.DeleteEndpoints(suKey)
	}
}

func TestClipHAProxyTimeoutValue(t *testing.T) {
	testCases := []struct {
		value    string
		expected string
	}{
		{
			value:    "",
			expected: "",
		},
		{
			value:    "s",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "0",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "01s",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "1.5.8.9",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "1.5s",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "+-+",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "24d1",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "1d12h",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "foo",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "2562047.99h",
			expected: "",
			// Invalid input produces blank output.
		},
		{
			value:    "10",
			expected: "10",
		},
		{
			value:    "10s",
			expected: "10s",
		},
		{
			value:    "10d",
			expected: "10d",
		},
		{
			value:    "24d",
			expected: "24d",
		},
		{
			value:    "2147483647ms",
			expected: "2147483647ms",
		},
		{
			value:    "100d",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the HAProxy maximum.
		},
		{
			value:    "1000h",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the HAProxy maximum.
		},
		{
			value:    "2147483648",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the HAProxy maximum and has no unit.
		},
		{
			value:    "9223372036855ms",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the haproxytime.ParseDuration maximum.
		},
		{
			value:    "9223372036854776us",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the haproxytime.ParseDuration maximum.
		},
		{
			value:    "100000000000s",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the haproxytime.ParseDuration maximum.
		},
		{
			value:    "922337203685477581ms",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the haproxytime.ParseDuration maximum.
		},
		{
			value:    "9223372036854775807",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the int64 maximum and has no unit.
		},
		{
			value:    "9999999999999999",
			expected: templateutil.HaproxyMaxTimeout,
			// Exceeds the haproxytime.ParseDuration maximum and has no unit.
		},
	}
	for _, tc := range testCases {
		actual := clipHAProxyTimeoutValue(tc.value)
		if actual != tc.expected {
			t.Errorf("clipHAProxyTimeoutValue yielded incorrect result: expected %s but got %s", tc.expected, actual)
		}
	}
}

func Test_generateHAProxyAllowlistFile(t *testing.T) {
	workDir := t.TempDir()

	err := os.MkdirAll(path.Join(workDir, allowlistDir), 0740)
	if err != nil {
		t.Fatal("Unable to create the allowlist directory")
	}

	testCases := []struct {
		name              string
		workDir           string
		id                ServiceAliasConfigKey
		expectedAllowlist []string
		failureExpected   bool
	}{
		{
			name:    "Nominal",
			workDir: workDir,
			id:      ServiceAliasConfigKey("test1"),
			expectedAllowlist: []string{
				"192.168.0.1",
				"192.168.0.2",
				"192.168.0.3",
			},
		},
		{
			name:    "Nominal failure",
			workDir: workDir + "-notexisting",
			id:      ServiceAliasConfigKey("test2"),
			expectedAllowlist: []string{
				"192.168.0.1",
				"192.168.0.2",
				"192.168.0.3",
			},
			failureExpected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			file := generateHAProxyAllowlistFile(tc.workDir, tc.id, strings.Join(tc.expectedAllowlist, " "))
			if tc.failureExpected {
				if file != "" {
					t.Fatal("Failure expected but didn't happen")
				}
				return
			} else {
				if file == "" {
					t.Fatal("Unexpected failure")
				}
			}

			contents, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("Unable to read from the generated file: %v", err)
			}
			gotAllowlist := strings.Fields(string(contents))
			if !reflect.DeepEqual(tc.expectedAllowlist, gotAllowlist) {
				t.Errorf("Wrong allowlist written: expected %q, got %q", tc.expectedAllowlist, gotAllowlist)
			}
		})
	}
}

func TestParseIPList(t *testing.T) {
	testCases := []struct {
		name           string
		input          string
		expectedEmpty  bool
		expectedReturn string
	}{
		{
			name:           "All mixed",
			input:          "192.168.1.0 2001:0db8:85a3:0000:0000:8a2e:0370:7334 172.16.14.10/24 2001:0db8:85a3::8a2e:370:10/64 64:ff9b::192.168.0.1 2600:14a0::/40",
			expectedReturn: "192.168.1.0 2001:0db8:85a3:0000:0000:8a2e:0370:7334 172.16.14.10/24 2001:0db8:85a3::8a2e:370:10/64 64:ff9b::192.168.0.1 2600:14a0::/40",
		},
		{
			name:           "IPs only",
			input:          "192.168.1.0 2001:0db8:85a3:0000:0000:8a2e:0370:7334 64:ff9b::192.168.0.1 172.16.14.10",
			expectedReturn: "192.168.1.0 2001:0db8:85a3:0000:0000:8a2e:0370:7334 64:ff9b::192.168.0.1 172.16.14.10",
		},
		{
			name:           "CIDRs only",
			input:          "192.168.1.0/16 2001:0db8:85a3:0000:0000:8a2e:0370:7334/48 172.16.14.10/24 2001:0db8:85a3::8a2e:0370:10/64 2600:14a0::/40",
			expectedReturn: "192.168.1.0/16 2001:0db8:85a3:0000:0000:8a2e:0370:7334/48 172.16.14.10/24 2001:0db8:85a3::8a2e:0370:10/64 2600:14a0::/40",
		},
		{
			name:           "IPv6 only",
			input:          "2001:0db8:85a3:0000:0000:8a2e:0370:7334 2001:0db8:85a3::8a2e:370:10/64 2001:db8::2:1 ::ffff:192.168.0.1 2600:14a0::/40",
			expectedReturn: "2001:0db8:85a3:0000:0000:8a2e:0370:7334 2001:0db8:85a3::8a2e:370:10/64 2001:db8::2:1 ::ffff:192.168.0.1 2600:14a0::/40",
		},
		{
			name:           "IPv4 only",
			input:          "192.168.10.10 10.168.12.10/8 8.8.8.8 172.16.0.0/24",
			expectedReturn: "192.168.10.10 10.168.12.10/8 8.8.8.8 172.16.0.0/24",
		},
		{
			name:           "Single IP",
			input:          "192.168.15.15",
			expectedReturn: "192.168.15.15",
		},
		{
			// as behavior as the previous (regexp) approach
			name:          "Leading and trailing spaces",
			input:         " 192.168.10.10  ",
			expectedEmpty: true,
		},
		{
			name:          "Only white spaces",
			input:         "   ",
			expectedEmpty: true,
		},
		{
			name:          "Empty",
			input:         "",
			expectedEmpty: true,
		},
		{
			name:          "Wrong IPv4",
			input:         "192.168.",
			expectedEmpty: true,
		},
		{
			name:          "Wrong IPv6",
			input:         "2001:0db8:",
			expectedEmpty: true,
		},
		{
			name:          "Wrong IPv4 CIDR",
			input:         "192.168.10.5/64",
			expectedEmpty: true,
		},
		{
			name:          "Wrong IPv6 CIDR",
			input:         "2600:14a0::/256",
			expectedEmpty: true,
		},
		{
			name:           "Wrong IPv4 in an IPs only list",
			input:          "192.168.1.0 2001:0db8:85a3:0000:0000:8a2e:0370:7334 172.16.14.10/24 2001:0db8:85a3::8a2e:370:10/64 64:ff9b::192.168.0.1 10.",
			expectedReturn: "192.168.1.0 2001:0db8:85a3:0000:0000:8a2e:0370:7334 172.16.14.10/24 2001:0db8:85a3::8a2e:370:10/64 64:ff9b::192.168.0.1",
		},
		{
			name:           "Wrong IPv6 in an IPs only list",
			input:          "192.168.1.0 2001:0db8:85a3:0000:0000:8a2e:0370 172.16.14.10/24 2001:0db8:85a3::8a2e:370:10/64 64:ff9b::192.168.0.1 10.",
			expectedReturn: "192.168.1.0 172.16.14.10/24 2001:0db8:85a3::8a2e:370:10/64 64:ff9b::192.168.0.1",
		},
		{
			name:           "Wrong IPv4 in an IPv4 list",
			input:          "192.168.1.0 10.10.0.1 192.168. 10.",
			expectedReturn: "192.168.1.0 10.10.0.1",
		},
		{
			name:           "Wrong IPv6 in an IPv6 list",
			input:          "2001:0db8:85a3:0000:8a2e:0370:7334 2001:0db8:85a3::8a2e:370:10/64 2001:db8::2:1 ::ffff:192.168.0.1 :/40",
			expectedReturn: "2001:0db8:85a3::8a2e:370:10/64 2001:db8::2:1 ::ffff:192.168.0.1",
		},
		{
			name:           "All mixed type with invalid IPv4",
			input:          "192.168.1 2001:0db8:85a3:0000:0000:8a2e:0370:7334 172.16.14.10/24 2001:0db8:85a3::8a2e:370:10/64 64:ff9b::192.168.0.1 2600:14a0::/40",
			expectedReturn: "2001:0db8:85a3:0000:0000:8a2e:0370:7334 172.16.14.10/24 2001:0db8:85a3::8a2e:370:10/64 64:ff9b::192.168.0.1 2600:14a0::/40",
		},
		{
			name:           "Wrong IPv4 CIDR in a CIDRs only list",
			input:          "192.168.1./16 2001:0db8:85a3:0000:0000:8a2e:0370:7334/48 172.16.14.10/24 2001:0db8:85a3::8a2e:0370:10/64 2600:14a0::/40",
			expectedReturn: "2001:0db8:85a3:0000:0000:8a2e:0370:7334/48 172.16.14.10/24 2001:0db8:85a3::8a2e:0370:10/64 2600:14a0::/40",
		},
		{
			name:           "Wrong IPv6 CIDR in a CIDRs only list",
			input:          "192.168.1.0/16 2001:0db8:85a3:0000:0000:8a2e:0370/48 172.16.14.10/24 2001:0db8:85a3::8a2e:0370:10/64 2600:14a0::/40",
			expectedReturn: "192.168.1.0/16 172.16.14.10/24 2001:0db8:85a3::8a2e:0370:10/64 2600:14a0::/40",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseIPList(tc.input)
			if tc.expectedEmpty {
				if got != "" {
					t.Errorf("Expected empty, but got %q", got)
				}
				return
			}
			if got != tc.expectedReturn {
				t.Errorf("Failure: expected %q, got %q", tc.expectedReturn, got)
			}
		})
	}
}
