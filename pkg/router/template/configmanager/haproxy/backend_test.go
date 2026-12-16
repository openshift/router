package haproxy

import (
	"strings"
	"testing"

	routev1 "github.com/openshift/api/route/v1"
	templaterouter "github.com/openshift/router/pkg/router/template"
	haproxyutil "github.com/openshift/router/pkg/router/template/util/haproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

// Versions of HAProxy used by tests that depend on its capabilities.
var (
	testHAProxy32      = haproxyutil.NewDetectedHAProxyVersion(haproxyutil.Version{Major: 3, Minor: 2, Patch: 15}, "3.2.15-1a2b3c")
	testHAProxy34      = haproxyutil.NewDetectedHAProxyVersion(haproxyutil.Version{Major: 3, Minor: 4, Patch: 8}, "3.4.8-1b15b69")
	testHAProxyUnknown = haproxyutil.NewUnknownHAProxyVersion(haproxyutil.UnknownVersionReasonEmbedded)
)

func TestBackendDynamicUpdate(t *testing.T) {
	type cmd string
	const (
		cmdAdd           cmd = "add"
		cmdDel           cmd = "del"
		cmdUpdate        cmd = "update"
		cmdReplace       cmd = "replace"
		cmdEnableHealth  cmd = "enable-health"
		cmdDisableHealth cmd = "disable-health"
	)

	const defaultShowServersStateReply = "1\n#header\nserver1\nserver2\n\n"

	testCases := map[string]struct {
		cmd             cmd
		backendName     *templaterouter.ServiceAliasConfigKey // default: "route1"
		endpointID      *string                               // default: "server1"
		oldIP           *string                               // default: "10.0.1.11"
		ip              *string                               // default: "10.0.1.11"
		oldPort         *string                               // default: "9000"
		port            *string                               // default: "9000"
		oldWeight       *int32                                // default: 1
		weight          *int32                                // default: 1
		workingDir      *string                               // default: "/tmp"
		publicHostname  string
		serviceHostname string
		tlsTermination  routev1.TLSTerminationType
		oldVerifyHost   bool
		verifyHost      bool
		oldAppProto     string
		appProto        string
		certificates    map[string]templaterouter.Certificate
		annotations     map[string]string
		envvars         []string
		defaultCA       string
		haproxyVersion  haproxyutil.HAProxyVersion // default: unknown
		cmdCustomResp   []string                   // 1:1 to `cmdExpected`, trailing empty items can be omited.
		addedExpected   bool
		errExpected     string
		errTypeExpected error
		removedExpected bool
		cmdExpected     []string
	}{
		//
		// adding
		"should add insecure server": {
			cmd: cmdAdd,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add insecure server with zero weight": {
			cmd:    cmdAdd,
			weight: ptr.To[int32](0),
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 0 check inter 5000ms",
				"set server route1/server1 state drain",
			},
		},
		"should add insecure server with custom health check": {
			cmd: cmdAdd,
			annotations: map[string]string{
				"router.openshift.io/haproxy.health.check.interval": "10s",
			},
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 10s",
				"set server route1/server1 state ready",
			},
		},
		"should add insecure server with custom invalid health check": {
			cmd: cmdAdd,
			annotations: map[string]string{
				"router.openshift.io/haproxy.health.check.interval": "1z",
			},
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add insecure server with custom maxconn": {
			cmd: cmdAdd,
			annotations: map[string]string{
				"haproxy.router.openshift.io/pod-concurrent-connections": "100",
			},
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms maxconn 100",
				"set server route1/server1 state ready",
			},
		},
		"should add passthrough server": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationPassthrough,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add edge termination server": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationEdge,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add edge termination h2 server with h2c proto": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationEdge,
			appProto:       "h2c",
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 proto h2 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add edge termination h2 server with kubernetes.io/h2c proto": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationEdge,
			appProto:       "kubernetes.io/h2c",
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 proto h2 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationReencrypt,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verify none check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server with verify host": {
			cmd:             cmdAdd,
			tlsTermination:  routev1.TLSTerminationReencrypt,
			verifyHost:      true,
			serviceHostname: "route1.default.svc",
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verifyhost route1.default.svc verify none check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server with default ca": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationReencrypt,
			defaultCA:      "/tmp/default-ca.pem",
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verify required ca-file /tmp/default-ca.pem check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server with custom certificate": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationReencrypt,
			publicHostname: "route1.local",
			certificates: map[string]templaterouter.Certificate{
				"route1.local_pod": {
					ID:         "default:route1",
					Contents:   "-----BEGIN CERTIFICATE-----\nzzz\n-----END CERTIFICATE-----",
					PrivateKey: "-----BEGIN PRIVATE KEY-----\nzzz\n-----END PRIVATE KEY-----",
				},
			},
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verify required ca-file /tmp/router/cacerts/default:route1.pem check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server opting out of auto SNI on haproxy 3.4": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationReencrypt,
			haproxyVersion: testHAProxy34,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verify none no-sni-auto no-check-sni-auto check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server with verify host opting out of auto SNI on haproxy 3.4": {
			cmd:             cmdAdd,
			tlsTermination:  routev1.TLSTerminationReencrypt,
			verifyHost:      true,
			serviceHostname: "route1.default.svc",
			haproxyVersion:  testHAProxy34,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verifyhost route1.default.svc verify none no-sni-auto no-check-sni-auto check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server with default ca opting out of auto SNI on haproxy 3.4": {
			cmd:             cmdAdd,
			tlsTermination:  routev1.TLSTerminationReencrypt,
			verifyHost:      true,
			serviceHostname: "route1.default.svc",
			defaultCA:       "/tmp/default-ca.pem",
			haproxyVersion:  testHAProxy34,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verifyhost route1.default.svc verify required ca-file /tmp/default-ca.pem no-sni-auto no-check-sni-auto check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server with custom certificate opting out of auto SNI on haproxy 3.4": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationReencrypt,
			publicHostname: "route1.local",
			certificates: map[string]templaterouter.Certificate{
				"route1.local_pod": {
					ID:         "default:route1",
					Contents:   "-----BEGIN CERTIFICATE-----\nzzz\n-----END CERTIFICATE-----",
					PrivateKey: "-----BEGIN PRIVATE KEY-----\nzzz\n-----END PRIVATE KEY-----",
				},
			},
			haproxyVersion: testHAProxy34,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verify required ca-file /tmp/router/cacerts/default:route1.pem no-sni-auto no-check-sni-auto check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server without alpn opting out of auto SNI on haproxy 3.4": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationReencrypt,
			envvars:        []string{"ROUTER_DISABLE_HTTP2=true"},
			haproxyVersion: testHAProxy34,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl verify none no-sni-auto no-check-sni-auto check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server without opting out of auto SNI on haproxy 3.2": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationReencrypt,
			defaultCA:      "/tmp/default-ca.pem",
			haproxyVersion: testHAProxy32,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verify required ca-file /tmp/default-ca.pem check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add reencrypt termination server without opting out of auto SNI on embedded mode": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationReencrypt,
			haproxyVersion: testHAProxyUnknown,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verify none check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add insecure server without opting out of auto SNI on haproxy 3.4": {
			cmd:            cmdAdd,
			haproxyVersion: testHAProxy34,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add edge termination server without opting out of auto SNI on haproxy 3.4": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationEdge,
			appProto:       "h2c",
			haproxyVersion: testHAProxy34,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 proto h2 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should add passthrough termination server without opting out of auto SNI on haproxy 3.4": {
			cmd:            cmdAdd,
			tlsTermination: routev1.TLSTerminationPassthrough,
			haproxyVersion: testHAProxy34,
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should retry adding insecure server": {
			cmd:           cmdAdd,
			cmdCustomResp: []string{"Already exists a server ..."},
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"del server route1/server1",
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should fail if failing to add insecure server": {
			cmd:           cmdAdd,
			cmdCustomResp: []string{"Some unknown adding error."},
			errExpected:   "unexpected response from haproxy: Some unknown adding error.",
			cmdExpected: []string{
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
			},
		},

		//
		// updating
		"should update server": {
			cmd:    cmdUpdate,
			weight: ptr.To[int32](10),
			cmdExpected: []string{
				"set server route1/server1 weight 10",
			},
		},
		"should update passthrough server with weight 100%": {
			cmd:            cmdUpdate,
			tlsTermination: routev1.TLSTerminationPassthrough,
			weight:         ptr.To[int32](10),
			cmdExpected: []string{
				"set server route1/server1 weight 100%",
			},
		},
		"should update server changing port": {
			cmd:     cmdUpdate,
			oldPort: ptr.To("8000"),
			port:    ptr.To("9000"),
			cmdExpected: []string{
				"set server route1/server1 addr 10.0.1.11 port 9000",
			},
		},
		"should update server changing weight": {
			cmd:       cmdUpdate,
			oldWeight: ptr.To[int32](10),
			weight:    ptr.To[int32](20),
			cmdExpected: []string{
				"set server route1/server1 weight 20",
			},
		},
		"should change to drain state": {
			cmd:       cmdUpdate,
			oldWeight: ptr.To[int32](10),
			weight:    ptr.To[int32](0),
			cmdExpected: []string{
				"set server route1/server1 weight 0",
				"set server route1/server1 state drain",
			},
		},
		"should change to ready state": {
			cmd:       cmdUpdate,
			oldWeight: ptr.To[int32](0),
			weight:    ptr.To[int32](10),
			cmdExpected: []string{
				"set server route1/server1 weight 10",
				"set server route1/server1 state ready",
			},
		},
		"should update server changing backend proto": {
			cmd:           cmdUpdate,
			oldAppProto:   "",
			appProto:      "h2c",
			addedExpected: true,
			cmdCustomResp: []string{defaultShowServersStateReply},
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
				"del server route1/server1",
				"add server route1/server1 10.0.1.11:9000 weight 1 proto h2 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should have no api calls if no changes were detected": {
			cmd:         cmdUpdate,
			cmdExpected: nil,
		},
		"should fail if failing to update server": {
			cmd:           cmdUpdate,
			oldWeight:     ptr.To[int32](2),
			weight:        ptr.To[int32](1),
			cmdCustomResp: []string{"Some unknown updating error."},
			errExpected:   "unexpected response from haproxy: Some unknown updating error.",
			cmdExpected: []string{
				"set server route1/server1 weight 1",
			},
		},
		"should fail if failing to update server changing proto": {
			cmd:           cmdUpdate,
			oldAppProto:   "",
			appProto:      "h2c",
			addedExpected: true,
			cmdCustomResp: []string{
				defaultShowServersStateReply,   // first cmd
				"",                             // second cmd
				"Some unknown deleting error.", // third cmd
			},
			errExpected: "unexpected response from haproxy: Some unknown deleting error.",
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
				"del server route1/server1",
				"set server route1/server1 state ready",
			},
		},

		"should replace reencrypt server changing verify host opting out of auto SNI on haproxy 3.4": {
			cmd:             cmdUpdate,
			tlsTermination:  routev1.TLSTerminationReencrypt,
			oldVerifyHost:   false,
			verifyHost:      true,
			serviceHostname: "route1.default.svc",
			defaultCA:       "/tmp/default-ca.pem",
			haproxyVersion:  testHAProxy34,
			addedExpected:   true,
			cmdCustomResp:   []string{defaultShowServersStateReply},
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
				"del server route1/server1",
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verifyhost route1.default.svc verify required ca-file /tmp/default-ca.pem no-sni-auto no-check-sni-auto check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},

		//
		// replacing
		"should replace an existing server": {
			cmd: cmdReplace,
			cmdCustomResp: []string{
				defaultShowServersStateReply,
			},
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
				"del server route1/server1",
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should replace an existing reencrypt server opting out of auto SNI on haproxy 3.4": {
			cmd:            cmdReplace,
			tlsTermination: routev1.TLSTerminationReencrypt,
			haproxyVersion: testHAProxy34,
			cmdCustomResp: []string{
				defaultShowServersStateReply,
			},
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
				"del server route1/server1",
				"add server route1/server1 10.0.1.11:9000 weight 1 ssl alpn h2,http/1.1 verify none no-sni-auto no-check-sni-auto check-ssl check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should fail if failing to disable on replace server": {
			cmd: cmdReplace,
			cmdCustomResp: []string{
				defaultShowServersStateReply,
				"Some unknown set server error.",
			},
			errExpected: "unexpected response from haproxy: Some unknown set server error.",
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
			},
		},
		"should fail if failing to delete on replace server": {
			cmd: cmdReplace,
			cmdCustomResp: []string{
				defaultShowServersStateReply,   // first cmd
				"",                             // second cmd
				"Some unknown deleting error.", // third cmd
			},
			errExpected: "unexpected response from haproxy: Some unknown deleting error.",
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
				"del server route1/server1",
				"set server route1/server1 state ready",
			},
		},
		"should fail if failing to add on replace server": {
			cmd: cmdReplace,
			cmdCustomResp: []string{
				defaultShowServersStateReply,     // first cmd
				"",                               // second cmd
				"",                               // third cmd
				"Some unknown add server error.", // fourth cmd
			},
			errExpected: "unexpected response from haproxy: Some unknown add server error.",
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
				"del server route1/server1",
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
			},
		},
		"should fail if failing to set server state on replace server": {
			cmd: cmdReplace,
			cmdCustomResp: []string{
				defaultShowServersStateReply,           // first cmd
				"",                                     // second cmd
				"",                                     // third cmd
				"",                                     // forth cmd
				"Some unknown set server state error.", // fifth cmd
			},
			errExpected: "unexpected response from haproxy: Some unknown set server state error.",
			cmdExpected: []string{
				"show servers state route1",
				"set server route1/server1 state maint",
				"del server route1/server1",
				"add server route1/server1 10.0.1.11:9000 weight 1 check inter 5000ms",
				"set server route1/server1 state ready",
			},
		},
		"should fail if having one server": {
			cmd:           cmdReplace,
			cmdCustomResp: []string{"1\n#header\nserver1\n\n"},
			errExpected:   `cannot replace server: backend "route1" has only one server`,
			cmdExpected: []string{
				"show servers state route1",
			},
		},
		"should fail if server count returned an invalid response": {
			cmd:           cmdReplace,
			cmdCustomResp: []string{"zz\n\n"},
			errExpected:   "invalid HAProxy response for 'show servers state': zz",
			cmdExpected: []string{
				"show servers state route1",
			},
		},
		"should fail if server count returned an unsupported format version": {
			cmd:           cmdReplace,
			cmdCustomResp: []string{"42\n#header\nserver1\n\n"},
			errExpected:   "unsupported format version for 'show servers state': 42",
			cmdExpected: []string{
				"show servers state route1",
			},
		},

		//
		// health check
		"should enable health check": {
			cmd: cmdEnableHealth,
			cmdExpected: []string{
				"enable health route1/server1",
			},
		},
		"should fail if failing to enable health check": {
			cmd:           cmdEnableHealth,
			cmdCustomResp: []string{"Some unknown set health error."},
			errExpected:   "unexpected response from haproxy: Some unknown set health error.",
			cmdExpected: []string{
				"enable health route1/server1",
			},
		},
		"should fail if health check was not configured": {
			cmd:             cmdEnableHealth,
			cmdCustomResp:   []string{"Health check was not configured ..."},
			errExpected:     "Health check was not configured ...",
			errTypeExpected: ErrHealthCheckNotConfigured,
			cmdExpected: []string{
				"enable health route1/server1",
			},
		},
		"should disable health check": {
			cmd: cmdDisableHealth,
			cmdExpected: []string{
				"disable health route1/server1",
				"set server route1/server1 health up",
			},
		},
		"should fail if failing to disable health check": {
			cmd:           cmdDisableHealth,
			cmdCustomResp: []string{"Some unknown set health error."},
			errExpected:   "unexpected response from haproxy: Some unknown set health error.",
			cmdExpected: []string{
				"disable health route1/server1",
			},
		},

		//
		// Deleting
		"should delete server": {
			cmd: cmdDel,
			cmdExpected: []string{
				"set server route1/server1 state maint",
				"del server route1/server1",
			},
			removedExpected: true,
		},
		"should fail to delete if failing to disable server": {
			cmd:             cmdDel,
			cmdCustomResp:   []string{"Some unknown set server error."},
			errExpected:     "unexpected response from haproxy: Some unknown set server error.",
			removedExpected: false,
			cmdExpected: []string{
				"set server route1/server1 state maint",
			},
		},
		"should succeed delete if failing to remove and succeeding to disable": {
			cmd: cmdDel,
			cmdCustomResp: []string{
				"",                               // first cmd
				"Some unknown del server error.", // second cmd
			},
			removedExpected: false,
			cmdExpected: []string{
				"set server route1/server1 state maint",
				"del server route1/server1",
			},
		},
	}

	for name, test := range testCases {
		t.Run(name, func(t *testing.T) {
			for _, envvar := range test.envvars {
				key, value, _ := strings.Cut(envvar, "=")
				t.Setenv(key, value)
			}
			backendName := ptr.Deref(test.backendName, "route1")
			endpointID := ptr.Deref(test.endpointID, "server1")
			oldIP := ptr.Deref(test.oldIP, "10.0.1.11")
			ip := ptr.Deref(test.ip, "10.0.1.11")
			oldPort := ptr.Deref(test.oldPort, "9000")
			port := ptr.Deref(test.port, "9000")
			oldWeight := ptr.Deref(test.oldWeight, 1)
			newWeight := ptr.Deref(test.weight, 1)
			opts := serverOptions{
				workingDir:           ptr.Deref(test.workingDir, "/tmp"),
				defaultDestinationCA: test.defaultCA,
				haproxyVersion:       test.haproxyVersion,
			}

			cfg := &templaterouter.ServiceAliasConfig{
				TLSTermination:        test.tlsTermination,
				VerifyServiceHostname: test.verifyHost,
				Host:                  test.publicHostname,
				Certificates:          test.certificates,
				Annotations:           test.annotations,
			}
			svc := &templaterouter.ServiceUnit{
				Hostname: test.serviceHostname,
			}
			oldEP := templaterouter.Endpoint{
				ID:             endpointID,
				IP:             oldIP,
				Port:           oldPort,
				AppProtocol:    test.oldAppProto,
				Weight:         oldWeight,
				VerifyHostname: test.oldVerifyHost,
			}
			newEP := templaterouter.Endpoint{
				ID:             endpointID,
				IP:             ip,
				Port:           port,
				AppProtocol:    test.appProto,
				Weight:         newWeight,
				VerifyHostname: test.verifyHost,
			}
			isPassthrough := test.tlsTermination == routev1.TLSTerminationPassthrough
			client := &fakeClient{cmdCustomResp: test.cmdCustomResp}

			b := newBackend(backendName, client)

			var removed bool
			var addedFromUpdate bool
			var err error
			switch test.cmd {
			case cmdAdd:
				err = b.AddServer(cfg, svc, newEP, opts)
			case cmdDel:
				removed, err = b.DeleteServer(newEP)
			case cmdUpdate:
				addedFromUpdate, err = b.UpdateServer(cfg, svc, oldEP, newEP, isPassthrough, opts)
			case cmdReplace:
				err = b.ReplaceServer(cfg, svc, oldEP, newEP, opts)
			case cmdEnableHealth:
				err = b.EnableHealthCheck(newEP)
			case cmdDisableHealth:
				err = b.DisableHealthCheck(newEP)
			default:
				t.Errorf("invalid cmd: %s", test.cmd)
			}

			if test.errTypeExpected != nil {
				require.ErrorIs(t, err, test.errTypeExpected)
			}
			if test.errExpected != "" {
				require.EqualError(t, err, test.errExpected)
			}
			if test.errExpected == "" && test.errTypeExpected == nil {
				require.NoError(t, err)
			}
			assert.Equal(t, test.addedExpected, addedFromUpdate)
			assert.Equal(t, test.removedExpected, removed)
			assert.Equal(t, test.cmdExpected, client.executedCmds)
		})
	}
}

type fakeClient struct {
	cmdCustomResp []string
	executedCmds  []string
	respCount     int
}

func (c *fakeClient) RunCommand(cmd string, _ Converter) ([]byte, error) {
	return c.Execute(cmd)
}

func (c *fakeClient) Execute(cmd string) ([]byte, error) {
	c.executedCmds = append(c.executedCmds, cmd)

	var response string
	if len(c.cmdCustomResp) > c.respCount {
		response = c.cmdCustomResp[c.respCount] + "\n"
		c.respCount++
	}
	response += "\n"

	return []byte(response), nil
}
