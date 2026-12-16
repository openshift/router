package router

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MakeNowJust/heredoc"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/apis/apiserver"
	"k8s.io/apiserver/pkg/authentication/authenticatorfactory"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/authorization/authorizerfactory"
	"k8s.io/apiserver/pkg/server/healthz"
	authoptions "k8s.io/apiserver/pkg/server/options"
	authenticationclient "k8s.io/client-go/kubernetes/typed/authentication/v1"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"

	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	projectclient "github.com/openshift/client-go/project/clientset/versioned"
	routeclientset "github.com/openshift/client-go/route/clientset/versioned"
	routelisters "github.com/openshift/client-go/route/listers/route/v1"
	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/proc"

	"github.com/openshift/router/pkg/router"
	"github.com/openshift/router/pkg/router/client"
	"github.com/openshift/router/pkg/router/controller"
	"github.com/openshift/router/pkg/router/metrics"
	"github.com/openshift/router/pkg/router/metrics/haproxy"

	"github.com/openshift/router/pkg/router/shutdown"
	templateplugin "github.com/openshift/router/pkg/router/template"
	haproxyconfigmanager "github.com/openshift/router/pkg/router/template/configmanager/haproxy"
	haproxyutil "github.com/openshift/router/pkg/router/template/util/haproxy"
	"github.com/openshift/router/pkg/router/writerlease"
	"github.com/openshift/router/pkg/version"
)

// defaultReloadInterval is how often to do reloads in seconds.
const defaultReloadInterval = 5

// defaultCommitInterval is how often (in seconds) to commit the "in-memory"
// router changes made using the dynamic configuration manager.
const defaultCommitInterval = 60 * 60

const (
	// haproxyVersionDetectionInterval is how long to wait before trying again
	// to read the HAProxy version, after a failure to talk to HAProxy.
	haproxyVersionDetectionInterval = time.Second

	// haproxyVersionDetectionTimeout is the overall time, including all the
	// attempts, given to read the HAProxy version when the router starts. The
	// router does not start if the version cannot be read within this time,
	// and its container is restarted.
	haproxyVersionDetectionTimeout = 30 * time.Second
)

var routerLong = heredoc.Doc(`
	Start a router

	This command launches a router connected to your cluster master. The router listens for routes and endpoints
	created by users and keeps a local router configuration up to date with those changes.

	You may customize the router by providing your own --template and --reload scripts.

	The router must have a default certificate in pem format. You may provide it via --default-cert otherwise
	one is automatically created.

	You may restrict the set of routes exposed to a single project (with --namespace), projects your client has
	access to with a set of labels (--project-labels), namespaces matching a label (--namespace-labels), or all
	namespaces (no argument). You can limit the routes to those matching a --labels or --fields selector. Note
	that you must have a cluster-wide administrative role to view all namespaces.

	For certain template routers, you can specify if a dynamic configuration
	manager should be used.  Certain template routers like haproxy and
	its associated haproxy config manager, allow route and endpoint changes
	to be propogated to the underlying router via a dynamic API.
	In the case of haproxy, the haproxy-manager uses this dynamic config
	API to modify the operational state of haproxy backends.
	Any endpoint changes (scaling, node evictions, etc) are handled by
	provisioning each backend with a pool of dynamic servers, which can
	then be used as needed. The max-dynamic-servers option (and/or
	ROUTER_MAX_DYNAMIC_SERVERS environment variable) controls the size
	of this pool.`)

type TemplateRouterOptions struct {
	Config *Config

	TemplateRouter
	RouterStats
	RouterSelection
}

type TemplateRouter struct {
	WorkingDir                          string
	TemplateFile                        string
	ReloadScript                        string
	HAProxyAdminUnixSocket              string
	ReloadInterval                      time.Duration
	DefaultCertificate                  string
	DefaultCertificatePath              string
	DefaultCertificateDir               string
	DefaultDestinationCAPath            string
	BindPortsAfterSync                  bool
	MaxConnections                      string
	Ciphers                             string
	StrictSNI                           bool
	MetricsType                         string
	CaptureHTTPRequestHeadersString     string
	CaptureHTTPResponseHeadersString    string
	CaptureHTTPCookieString             string
	CaptureHTTPRequestHeaders           []templateplugin.CaptureHTTPHeader
	CaptureHTTPResponseHeaders          []templateplugin.CaptureHTTPHeader
	CaptureHTTPCookie                   *templateplugin.CaptureHTTPCookie
	HTTPHeaderNameCaseAdjustmentsString string
	HTTPHeaderNameCaseAdjustments       []templateplugin.HTTPHeaderNameCaseAdjustment
	HTTPResponseHeadersString           string
	HTTPResponseHeaders                 []templateplugin.HTTPHeader
	HTTPRequestHeadersString            string
	HTTPRequestHeaders                  []templateplugin.HTTPHeader
	EnableQAT                           bool

	TemplateRouterConfigManager
}

type TemplateRouterConfigManager struct {
	UseHAProxyConfigManager bool
	CommitInterval          time.Duration
}

// isTrue here has the same logic as the function within package pkg/router/template
func isTrue(s string) bool {
	v, _ := strconv.ParseBool(s)
	return v
}

func isTrueOrDefault(s string, defaultValue bool) bool {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return defaultValue
	}
	return v
}

// getIntervalFromEnv returns a interval value based on an environment
// variable or the default.
func getIntervalFromEnv(name string, defaultValSecs int) time.Duration {
	interval := env(name, fmt.Sprintf("%vs", defaultValSecs))

	value, err := time.ParseDuration(interval)
	if err != nil {
		log.V(0).Info("invalid interval, using default", "name", name, "interval", interval, "default", defaultValSecs)
		value = time.Duration(time.Duration(defaultValSecs) * time.Second)
	}
	return value
}

func (o *TemplateRouter) Bind(flag *pflag.FlagSet) {
	flag.StringVar(&o.WorkingDir, "working-dir", "/var/lib/haproxy", "The working directory for the router plugin")
	flag.StringVar(&o.DefaultCertificate, "default-certificate", env("DEFAULT_CERTIFICATE", ""), "The contents of a default certificate to use for routes that don't expose a TLS server cert; in PEM format")
	flag.StringVar(&o.DefaultCertificatePath, "default-certificate-path", env("DEFAULT_CERTIFICATE_PATH", ""), "A path to default certificate to use for routes that don't expose a TLS server cert; in PEM format")
	flag.StringVar(&o.DefaultCertificateDir, "default-certificate-dir", env("DEFAULT_CERTIFICATE_DIR", ""), "A path to a directory that contains a file named tls.crt. If tls.crt is not a PEM file which also contains a private key, it is first combined with a file named tls.key in the same directory. The PEM-format contents are then used as the default certificate. Only used if default-certificate and default-certificate-path are not specified.")
	flag.StringVar(&o.DefaultDestinationCAPath, "default-destination-ca-path", env("DEFAULT_DESTINATION_CA_PATH", ""), "A path to a PEM file containing the default CA bundle to use with re-encrypt routes. This CA should sign for certificates in the Kubernetes DNS space (service.namespace.svc).")
	flag.StringVar(&o.TemplateFile, "template", env("TEMPLATE_FILE", ""), "The path to the template file to use")
	flag.StringVar(&o.ReloadScript, "reload", env("RELOAD_SCRIPT", ""), "The path to the reload script to use")
	flag.StringVar(&o.HAProxyAdminUnixSocket, "haproxy-admin-unix-socket", env("ROUTER_HAPROXY_ADMIN_UNIX_SOCKET", ""), "The path to the HAProxy admin unix socket")
	flag.DurationVar(&o.ReloadInterval, "interval", getIntervalFromEnv("RELOAD_INTERVAL", defaultReloadInterval), "Controls how often router reloads are invoked. Mutiple router reload requests are coalesced for the duration of this interval since the last reload time.")
	flag.BoolVar(&o.BindPortsAfterSync, "bind-ports-after-sync", env("ROUTER_BIND_PORTS_AFTER_SYNC", "") == "true", "Bind ports only after route state has been synchronized")
	flag.StringVar(&o.MaxConnections, "max-connections", env("ROUTER_MAX_CONNECTIONS", ""), "Specifies the maximum number of concurrent connections.")
	flag.StringVar(&o.Ciphers, "ciphers", env("ROUTER_CIPHERS", ""), "Specifies the cipher suites to use. You can choose a predefined cipher set ('modern', 'intermediate', or 'old') or specify exact cipher suites by passing a : separated list.")
	flag.BoolVar(&o.StrictSNI, "strict-sni", isTrue(env("ROUTER_STRICT_SNI", "")), "Use strict-sni bind processing (do not use default cert).")
	flag.StringVar(&o.MetricsType, "metrics-type", env("ROUTER_METRICS_TYPE", ""), "Specifies the type of metrics to gather. Supports 'haproxy'.")
	flag.BoolVar(&o.UseHAProxyConfigManager, "haproxy-config-manager", isTrue(env("ROUTER_HAPROXY_CONFIG_MANAGER", "")), "Use the the haproxy config manager (and dynamic configuration API) to configure route and endpoint changes. Reduces the number of haproxy reloads needed on configuration changes.")
	flag.DurationVar(&o.CommitInterval, "commit-interval", getIntervalFromEnv("COMMIT_INTERVAL", defaultCommitInterval), "Controls how often to commit (to the actual config) all the changes made using the router specific dynamic configuration manager.")
	flag.StringVar(&o.CaptureHTTPRequestHeadersString, "capture-http-request-headers", env("ROUTER_CAPTURE_HTTP_REQUEST_HEADERS", ""), "A comma-delimited list of HTTP request header names and maximum header value lengths that should be captured for logging. Each item must have the following form: name:maxLength")
	flag.StringVar(&o.CaptureHTTPResponseHeadersString, "capture-http-response-headers", env("ROUTER_CAPTURE_HTTP_RESPONSE_HEADERS", ""), "A comma-delimited list of HTTP response header names and maximum header value lengths that should be captured for logging. Each item must have the following form: name:maxLength")
	flag.StringVar(&o.CaptureHTTPCookieString, "capture-http-cookie", env("ROUTER_CAPTURE_HTTP_COOKIE", ""), "Name and maximum length of HTTP cookie that should be captured for logging.  The argument must have the following form: name:maxLength. Append '=' to the name to indicate that an exact match should be performed; otherwise a prefix match will be performed.  The value of first cookie that matches the name is captured.")
	flag.StringVar(&o.HTTPHeaderNameCaseAdjustmentsString, "http-header-name-case-adjustments", env("ROUTER_H1_CASE_ADJUST", ""), "A comma-delimited list of HTTP header names that should have their case adjusted. Each item must be a valid HTTP header name and should have the desired capitalization.")
	flag.StringVar(&o.HTTPResponseHeadersString, "set-delete-http-response-header", env("ROUTER_HTTP_RESPONSE_HEADERS", ""), "A comma-delimited list of HTTP response header names and values that should be set/deleted.")
	flag.BoolVar(&o.EnableQAT, "enable-qat", isTrue(env("ROUTER_QAT", "")), "Configure HAProxy to offload TLS operations to Intel QuickAssist Technology (QAT) devices.  Ignored if FIPS mode is enabled or cannot be determined.")
	flag.StringVar(&o.HTTPRequestHeadersString, "set-delete-http-request-header", env("ROUTER_HTTP_REQUEST_HEADERS", ""), "A comma-delimited list of HTTP request header names and values that should be set/deleted.")

	// deprecated flags
	_ = flag.String("blueprint-route-namespace", env("ROUTER_BLUEPRINT_ROUTE_NAMESPACE", ""), "Specifies the namespace which contains the routes that serve as blueprints for the dynamic configuration manager. DEPRECATED: Blueprint routes are no longer supported.")
	_ = flag.String("blueprint-route-labels", env("ROUTER_BLUEPRINT_ROUTE_LABELS", ""), "A label selector to apply to the routes in the blueprint route namespace. These selected routes will serve as blueprints for the dynamic configuration manager. DEPRECATED: Blueprint routes are no longer supported.")
	_ = flag.Int("blueprint-route-pool-size", int(envInt("ROUTER_BLUEPRINT_ROUTE_POOL_SIZE", 10, 0)), "Specifies the size of the pre-allocated pool for each route blueprint managed by the router specific dynamic configuration manager. DEPRECATED: Blueprint routes are no longer supported.")
	_ = flag.Int("max-dynamic-servers", int(envInt("ROUTER_MAX_DYNAMIC_SERVERS", 5, 1)), "Specifies the maximum number of dynamic servers added to a route for use by the router specific dynamic configuration manager. DEPRECATED: router now created backend servers dynamically.")
}

type RouterStats struct {
	StatsPortString   string
	StatsPasswordFile string
	StatsUsernameFile string
	StatsPassword     string
	StatsUsername     string

	StatsPort int
}

func (o *RouterStats) Bind(flag *pflag.FlagSet) {
	flag.StringVar(&o.StatsPortString, "stats-port", env("STATS_PORT", ""), "If the underlying router implementation can provide statistics this is a hint to expose it on this port. Ignored if listen-addr is specified.")
	flag.StringVar(&o.StatsPasswordFile, "stats-password-file", env("STATS_PASSWORD_FILE", ""), "If the underlying router implementation can provide statistics this is the requested password file for auth.")
	flag.StringVar(&o.StatsUsernameFile, "stats-user-file", env("STATS_USERNAME_FILE", ""), "If the underlying router implementation can provide statistics this is the requested username file for auth.")
	flag.StringVar(&o.StatsPassword, "stats-password", env("STATS_PASSWORD", ""), "If the underlying router implementation can provide statistics this is the requested password for auth.")
	flag.StringVar(&o.StatsUsername, "stats-user", env("STATS_USERNAME", ""), "If the underlying router implementation can provide statistics this is the requested username for auth.")
}

// NewCommndTemplateRouter provides CLI handler for the template router backend
func NewCommandTemplateRouter(name string) *cobra.Command {
	options := &TemplateRouterOptions{
		Config: NewConfig(),
	}

	cmd := &cobra.Command{
		Use:   name,
		Short: "Start a router",
		Long:  routerLong,
		RunE: func(c *cobra.Command, args []string) error {
			options.RouterSelection.Namespace = c.Flags().Lookup("namespace").Value.String()
			// if the user did not specify a destination ca path, and the file does not exist, disable the default in order
			// to preserve backwards compatibility with older clusters
			if !c.Flags().Lookup("default-destination-ca-path").Changed && env("DEFAULT_DESTINATION_CA_PATH", "") == "" {
				if _, err := os.Stat(options.TemplateRouter.DefaultDestinationCAPath); err != nil {
					options.TemplateRouter.DefaultDestinationCAPath = ""
				}
			}
			if err := options.Complete(); err != nil {
				return err
			}
			if err := options.Validate(); err != nil {
				return err
			}
			return options.Run(shutdown.SetupSignalHandler())
		},
	}

	cmd.AddCommand(newCmdVersion(name, version.String(), os.Stdout))

	flag := cmd.Flags()
	options.Config.Bind(flag)
	options.TemplateRouter.Bind(flag)
	options.RouterStats.Bind(flag)
	options.RouterSelection.Bind(flag)

	return cmd
}

// validTokenRE matches valid tokens as defined in section 2.2 of RFC 2616.
// A token comprises 1 or more non-control and non-separator characters:
//
//	token          = 1*<any CHAR except CTLs or separators>
//	CHAR           = <any US-ASCII character (octets 0 - 127)>
//	CTL            = <any US-ASCII control character
//	                 (octets 0 - 31) and DEL (127)>
//	separators     = "(" | ")" | "<" | ">" | "@"
//	               | "," | ";" | ":" | "\" | <">
//	               | "/" | "[" | "]" | "?" | "="
//	               | "{" | "}" | SP | HT
//	SP             = <US-ASCII SP, space (32)>
//	HT             = <US-ASCII HT, horizontal-tab (9)>
var validTokenRE *regexp.Regexp = regexp.MustCompile(`^[\x21\x23-\x27\x2a\x2b\x2d\x2e\x30-\x39\x41-\x5a\x5e-\x7a\x7c\x7e]+$`)

func parseCaptureHeaders(in string) ([]templateplugin.CaptureHTTPHeader, error) {
	var captureHeaders []templateplugin.CaptureHTTPHeader

	if len(in) > 0 {
		for _, header := range strings.Split(in, ",") {
			parts := strings.Split(header, ":")
			if len(parts) != 2 {
				return captureHeaders, fmt.Errorf("invalid HTTP header capture specification: %v", header)
			}
			headerName := parts[0]
			// RFC 2616, section 4.2, states that the header name
			// must be a valid token.
			if !validTokenRE.MatchString(headerName) {
				return captureHeaders, fmt.Errorf("invalid HTTP header name: %v", headerName)
			}
			maxLength, err := strconv.Atoi(parts[1])
			if err != nil {
				return captureHeaders, err
			}
			capture := templateplugin.CaptureHTTPHeader{
				Name:      headerName,
				MaxLength: maxLength,
			}
			captureHeaders = append(captureHeaders, capture)
		}
	}

	return captureHeaders, nil
}

func parseHeadersToBeSetOrDeleted(in string) ([]templateplugin.HTTPHeader, error) {
	var captureHeaders []templateplugin.HTTPHeader
	var capture templateplugin.HTTPHeader
	var err error
	if len(in) == 0 {
		return captureHeaders, fmt.Errorf("encoded header string not present")
	}
	if len(in) > 0 {
		for _, header := range strings.Split(in, ",") {
			parts := strings.Split(header, ":")
			num := len(parts)
			switch num {
			default:
				return captureHeaders, fmt.Errorf("invalid HTTP header input specification: %v", header)
			case 3:
				{
					headerName, err := url.QueryUnescape(parts[0])
					if err != nil {
						return captureHeaders, fmt.Errorf("failed to decode percent encoding: %v", parts[0])
					}
					err = checkValidHeaderName(headerName)
					if err != nil {
						return captureHeaders, err
					}
					sanitizedHeaderName := templateplugin.SanitizeHeaderValue(headerName)
					headerValue, err := url.QueryUnescape(parts[1])
					if err != nil {
						return captureHeaders, fmt.Errorf("failed to decode percent encoding: %v", parts[1])
					}
					sanitizedHeaderValue := templateplugin.SanitizeHeaderValue(headerValue)
					action, err := url.QueryUnescape(parts[2])
					if err != nil {
						return captureHeaders, fmt.Errorf("failed to decode percent encoding: %v", parts[2])
					}
					err = checkValidAction(action)
					if err != nil {
						return captureHeaders, err
					}
					capture = templateplugin.HTTPHeader{
						Name:   sanitizedHeaderName,
						Value:  sanitizedHeaderValue,
						Action: routev1.RouteHTTPHeaderActionType(action),
					}
					captureHeaders = append(captureHeaders, capture)
				}
			case 2:
				{
					headerName, err := url.QueryUnescape(parts[0])
					if err != nil {
						return captureHeaders, fmt.Errorf("failed to decode percent encoding: %v", parts[0])
					}
					err = checkValidHeaderName(headerName)
					if err != nil {
						return captureHeaders, err
					}
					sanitizedHeaderName := templateplugin.SanitizeHeaderValue(headerName)
					action, err := url.QueryUnescape(parts[1])
					if err != nil {
						return captureHeaders, fmt.Errorf("failed to decode percent encoding: %v", parts[1])
					}
					err = checkValidAction(action)
					if err != nil {
						return captureHeaders, err
					}
					capture = templateplugin.HTTPHeader{
						Name:   sanitizedHeaderName,
						Action: routev1.RouteHTTPHeaderActionType(action),
					}
					captureHeaders = append(captureHeaders, capture)
				}
			}
		}
	}

	return captureHeaders, err
}

func checkValidAction(action string) error {
	if action != string(routev1.Set) && action != string(routev1.Delete) {
		return fmt.Errorf("invalid action: %s", action)
	} else {
		return nil
	}
}

// permittedHeaderNameRE is a compiled regexp to match an HTTP header name
// as specified in RFC 2616, section 4.2.
// Any changes made to regex of header name in route type in openshift/api and `validation.go` file in library-go must be reflected here and
// vice versa.
var permittedHeaderNameRE = regexp.MustCompile("^[-!#$%&'*+.0-9A-Z^_`a-z|~]+$")

// checkValidHeaderName verifies that the given HTTP header name is valid.
func checkValidHeaderName(headerName string) error {
	if !permittedHeaderNameRE.MatchString(headerName) {
		return fmt.Errorf("invalid HTTP header name: %s", headerName)
	} else {
		return nil
	}
}

func parseCaptureCookie(in string) (*templateplugin.CaptureHTTPCookie, error) {
	if len(in) == 0 {
		return nil, nil
	}

	parts := strings.Split(in, ":")
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid HTTP cookie capture specification: %v", in)
	}
	cookieName := parts[0]
	matchType := templateplugin.CookieMatchTypePrefix
	if strings.HasSuffix(cookieName, "=") {
		cookieName = cookieName[:len(cookieName)-1]
		matchType = templateplugin.CookieMatchTypeExact
	}
	// RFC 6265 section 4.1 states that the cookie name must be a
	// valid token.
	if !validTokenRE.MatchString(cookieName) {
		return nil, fmt.Errorf("invalid HTTP cookie name: %v", cookieName)
	}
	maxLength, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, err
	}

	return &templateplugin.CaptureHTTPCookie{
		Name:      cookieName,
		MaxLength: maxLength,
		MatchType: matchType,
	}, nil
}

func parseHTTPHeaderNameCaseAdjustments(in string) ([]templateplugin.HTTPHeaderNameCaseAdjustment, error) {
	var adjustments []templateplugin.HTTPHeaderNameCaseAdjustment

	if len(in) > 0 {
		for _, headerName := range strings.Split(in, ",") {
			// RFC 2616, section 4.2, states that the header name
			// must be a valid token.
			if !validTokenRE.MatchString(headerName) {
				return adjustments, fmt.Errorf("invalid HTTP header name: %v", headerName)
			}
			adjustment := templateplugin.HTTPHeaderNameCaseAdjustment{
				From: strings.ToLower(headerName),
				To:   headerName,
			}
			adjustments = append(adjustments, adjustment)
		}
	}

	return adjustments, nil
}

func (o *TemplateRouterOptions) Complete() error {
	routerSvcName := env("ROUTER_SERVICE_NAME", "")
	routerSvcNamespace := env("ROUTER_SERVICE_NAMESPACE", "")
	if len(routerSvcName) > 0 {
		if len(routerSvcNamespace) == 0 {
			return fmt.Errorf("ROUTER_SERVICE_NAMESPACE is required when ROUTER_SERVICE_NAME is specified")
		}
	}

	if len(o.StatsPortString) > 0 {
		statsPort, err := strconv.Atoi(o.StatsPortString)
		if err != nil {
			return fmt.Errorf("stat port is not valid: %v", err)
		}
		o.StatsPort = statsPort
	}
	if len(o.ListenAddr) > 0 {
		_, port, err := net.SplitHostPort(o.ListenAddr)
		if err != nil {
			return fmt.Errorf("listen-addr is not valid: %v", err)
		}
		// stats port on listen-addr overrides stats port argument
		statsPort, err := strconv.Atoi(port)
		if err != nil {
			return fmt.Errorf("listen-addr port is not valid: %v", err)
		}
		o.StatsPort = statsPort
	} else {
		if o.StatsPort != 0 {
			o.ListenAddr = fmt.Sprintf("0.0.0.0:%d", o.StatsPort)
		}
	}

	if nsecs := int(o.ReloadInterval.Seconds()); nsecs < 1 {
		return fmt.Errorf("invalid reload interval: %v - must be a positive duration", nsecs)
	}

	if nsecs := int(o.CommitInterval.Seconds()); nsecs < 1 {
		return fmt.Errorf("invalid dynamic configuration manager commit interval: %v - must be a positive duration", nsecs)
	}

	captureHTTPRequestHeaders, err := parseCaptureHeaders(o.CaptureHTTPRequestHeadersString)
	if err != nil {
		return err
	}
	o.CaptureHTTPRequestHeaders = captureHTTPRequestHeaders

	captureHTTPResponseHeaders, err := parseCaptureHeaders(o.CaptureHTTPResponseHeadersString)
	if err != nil {
		return err
	}
	o.CaptureHTTPResponseHeaders = captureHTTPResponseHeaders

	if len(o.HTTPResponseHeadersString) != 0 {
		httpResponseHeaders, err := parseHeadersToBeSetOrDeleted(o.HTTPResponseHeadersString)
		if err != nil {
			return err
		}
		o.HTTPResponseHeaders = httpResponseHeaders
	}

	if len(o.HTTPRequestHeadersString) != 0 {
		httpRequestHeaders, err := parseHeadersToBeSetOrDeleted(o.HTTPRequestHeadersString)
		if err != nil {
			return err
		}
		o.HTTPRequestHeaders = httpRequestHeaders
	}

	captureHTTPCookie, err := parseCaptureCookie(o.CaptureHTTPCookieString)
	if err != nil {
		return err
	}
	o.CaptureHTTPCookie = captureHTTPCookie

	httpHeaderNameCaseAdjustments, err := parseHTTPHeaderNameCaseAdjustments(o.HTTPHeaderNameCaseAdjustmentsString)
	if err != nil {
		return err
	}
	o.HTTPHeaderNameCaseAdjustments = httpHeaderNameCaseAdjustments

	o.EnableQAT = resolveQAT(o.EnableQAT, fipsEnabled)

	return o.RouterSelection.Complete()
}

// fipsEnabledPath is the kernel file that reports whether FIPS mode is
// enabled. It is a variable so that unit tests can override it.
var fipsEnabledPath = "/proc/sys/crypto/fips_enabled"

// fipsEnabled returns true if the kernel reports that FIPS mode is enabled.
// A missing file means that the kernel has no FIPS support, so FIPS mode is
// considered disabled. Any other failure to read the file, or any content
// other than "0" or "1", is returned as an error, given that FIPS mode cannot
// be safely determined.
func fipsEnabled() (bool, error) {
	data, err := os.ReadFile(fipsEnabledPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch value := strings.TrimSpace(string(data)); value {
	case "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("unexpected content in %s: %q", fipsEnabledPath, value)
	}
}

// resolveQAT returns whether Intel QAT offload should be enabled, given
// whether it was requested and a function that reports whether FIPS mode is
// enabled. QAT is enabled only if it was requested and FIPS mode is known to
// be disabled; if FIPS mode cannot be determined, QAT is disabled.
func resolveQAT(requested bool, isFIPSEnabled func() (bool, error)) bool {
	if !requested {
		return false
	}
	fips, err := isFIPSEnabled()
	if err != nil {
		log.Error(err, "disabling QAT: failed to determine whether FIPS mode is enabled")
		return false
	}
	if fips {
		log.Info("disabling QAT: FIPS mode is enabled")
		return false
	}
	log.Info("QAT offload is enabled")
	return true
}

// supportedMetricsTypes is the set of supported metrics arguments
var supportedMetricsTypes = sets.NewString("haproxy")

func (o *TemplateRouterOptions) Validate() error {
	if len(o.MetricsType) > 0 && !supportedMetricsTypes.Has(o.MetricsType) {
		return fmt.Errorf("supported metrics types are: %s", strings.Join(supportedMetricsTypes.List(), ", "))
	}
	if len(o.RouterName) == 0 && o.UpdateStatus {
		return errors.New("router must have a name to identify itself in route status")
	}
	if len(o.TemplateFile) == 0 {
		return errors.New("template file must be specified")
	}
	if len(o.TemplateRouter.DefaultDestinationCAPath) != 0 {
		if _, err := os.Stat(o.TemplateRouter.DefaultDestinationCAPath); err != nil {
			return fmt.Errorf("unable to load default destination CA certificate: %v", err)
		}
	}
	if len(o.ReloadScript) == 0 && len(o.HAProxyAdminUnixSocket) == 0 {
		return errors.New("either the reload script or the HAProxy admin unix socket must be specified")
	}
	if len(o.HAProxyAdminUnixSocket) > 0 {
		// HAProxy runs as a sidecar that is already up when the router
		// starts, so its admin socket must exist at this point. Failing
		// here avoids a router that starts but can never reload HAProxy.
		fi, err := os.Stat(o.HAProxyAdminUnixSocket)
		if err != nil {
			return fmt.Errorf("unable to find the HAProxy admin unix socket: %w", err)
		}
		if fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("HAProxy admin unix socket %q is not a unix socket", o.HAProxyAdminUnixSocket)
		}
	}
	return nil
}

// logReloadMode logs how the router is going to reload HAProxy, warning when
// the reload script is ignored because the HAProxy admin unix socket takes
// precedence over it.
func (o *TemplateRouterOptions) logReloadMode() {
	if len(o.HAProxyAdminUnixSocket) == 0 {
		log.Info("router reload mode", "mode", "embedded", "reloadScript", o.ReloadScript)
		return
	}
	log.Info("router reload mode", "mode", "sidecar", "haproxyAdminUnixSocket", o.HAProxyAdminUnixSocket)
	if len(o.ReloadScript) > 0 {
		log.Info("WARNING: both the reload script and the HAProxy admin unix socket were specified; the reload script is ignored", "reloadScript", o.ReloadScript)
	}
}

// usesManagedCRLs returns true if the HAProxy configuration can use the CRL
// file that the router downloads and manages. This mirrors the conditions in
// haproxy-config.template: ROUTER_MUTUAL_TLS_AUTH is non-empty (any value,
// including "none"), ROUTER_MUTUAL_TLS_AUTH_CA is non-empty, and
// ROUTER_MUTUAL_TLS_AUTH_CRL is empty. Otherwise, HAProxy does not use the
// managed CRL file, so readiness must not wait for the managed CRLs to be
// downloaded. The template also requires that the client CA bundle specifies
// CRL distribution points; when it does not, crl.ManageCRLs marks the CRLs as
// updated immediately, so the readiness check does not delay readiness.
func usesManagedCRLs() bool {
	return len(os.Getenv("ROUTER_MUTUAL_TLS_AUTH")) != 0 &&
		len(os.Getenv("ROUTER_MUTUAL_TLS_AUTH_CA")) != 0 &&
		len(os.Getenv("ROUTER_MUTUAL_TLS_AUTH_CRL")) == 0
}

// Run launches a template router using the provided options. It never exits.
func (o *TemplateRouterOptions) Run(stopCh <-chan struct{}) error {
	log.V(0).Info("starting router", "version", version.String())
	o.logReloadMode()
	var ptrTemplatePlugin *templateplugin.TemplatePlugin

	var reloadCallbacks []func()

	// The context is cancelled as soon as a stop is requested, also while the
	// router is still starting, e.g. while it waits for the HAProxy version.
	ctx, cancel := context.WithCancel(wait.ContextForChannel(stopCh))
	defer cancel()

	adminSocketURL := &url.URL{Scheme: "unix", Path: "/var/lib/haproxy/run/haproxy.sock"}
	statsPort := o.StatsPort
	switch {
	case o.MetricsType == "haproxy" && statsPort != 0:
		// Exposed to allow tuning in production if this becomes an issue
		var timeout time.Duration
		if t := env("ROUTER_METRICS_HAPROXY_TIMEOUT", ""); len(t) > 0 {
			d, err := time.ParseDuration(t)
			if err != nil {
				return fmt.Errorf("ROUTER_METRICS_HAPROXY_TIMEOUT is not a valid duration: %v", err)
			}
			timeout = d
		}
		// Exposed to allow tuning in production if this becomes an issue
		var baseScrapeInterval time.Duration
		if t := env("ROUTER_METRICS_HAPROXY_BASE_SCRAPE_INTERVAL", ""); len(t) > 0 {
			d, err := time.ParseDuration(t)
			if err != nil {
				return fmt.Errorf("ROUTER_METRICS_HAPROXY_BASE_SCRAPE_INTERVAL is not a valid duration: %v", err)
			}
			baseScrapeInterval = d
		}
		// Exposed to allow tuning in production if this becomes an issue
		var serverThreshold int
		if t := env("ROUTER_METRICS_HAPROXY_SERVER_THRESHOLD", ""); len(t) > 0 {
			i, err := strconv.Atoi(t)
			if err != nil {
				return fmt.Errorf("ROUTER_METRICS_HAPROXY_SERVER_THRESHOLD is not a valid integer: %v", err)
			}
			serverThreshold = i
		}
		// Exposed to allow tuning in production if this becomes an issue
		var exported []int
		if t := env("ROUTER_METRICS_HAPROXY_EXPORTED", ""); len(t) > 0 {
			for _, s := range strings.Split(t, ",") {
				i, err := strconv.Atoi(s)
				if err != nil {
					return errors.New("ROUTER_METRICS_HAPROXY_EXPORTED must be a comma delimited list of column numbers to extract from the HAProxy configuration")
				}
				exported = append(exported, i)
			}
		}

		hasHAProxySidecar := len(o.HAProxyAdminUnixSocket) > 0

		pidFn := haproxyPidEmbedded
		if hasHAProxySidecar {
			pidFn = haproxyPidSidecar(ctx, o.HAProxyAdminUnixSocket)
		}
		collector, err := haproxy.NewPrometheusCollector(haproxy.PrometheusOptions{
			// Only template router customizers who alter the image should need this
			ScrapeURI:          env("ROUTER_METRICS_HAPROXY_SCRAPE_URI", adminSocketURL.String()),
			PidFn:              pidFn,
			Timeout:            timeout,
			ServerThreshold:    serverThreshold,
			BaseScrapeInterval: baseScrapeInterval,
			ExportedMetrics:    exported,
		})
		if err != nil {
			return err
		}

		// Metrics will handle healthz on the stats port, and instruct the template router to disable stats completely.
		// The underlying router must provide a custom health check if customized which will be called into.
		statsPort = -1
		httpURL := env("ROUTER_METRICS_READY_HTTP_URL", fmt.Sprintf("http://%s:%s/_______internal_router_healthz", "localhost", env("ROUTER_SERVICE_HTTP_PORT", "80")))
		u, err := url.Parse(httpURL)
		if err != nil {
			return fmt.Errorf("ROUTER_METRICS_READY_HTTP_URL must be a valid URL or empty: %v", err)
		}
		checkBackend := metrics.HTTPBackendAvailable(u)
		if isTrue(env("ROUTER_USE_PROXY_PROTOCOL", "")) {
			checkBackend = metrics.ProxyProtocolHTTPBackendAvailable(u)
		}
		checkSync, err := metrics.HasSynced(&ptrTemplatePlugin)
		if err != nil {
			return err
		}
		checkController := metrics.ControllerLive()
		checkSocket := metrics.AdminSocketAvailable(adminSocketURL)
		liveChecks := []healthz.HealthChecker{checkController}
		if !hasHAProxySidecar && !(isTrue(env("ROUTER_BIND_PORTS_BEFORE_SYNC", ""))) {
			// Do not configure checkSocket if HAProxy is running on a sidecar,
			// since its container already has liveness probe.
			liveChecks = append(liveChecks, checkSocket)
		}

		kubeconfig, _, err := o.Config.KubeConfig()
		if err != nil {
			return err
		}
		client, err := authorizationclient.NewForConfig(kubeconfig)
		if err != nil {
			return err
		}
		authz, err := authorizerfactory.DelegatingAuthorizerConfig{
			SubjectAccessReviewClient: client,
			AllowCacheTTL:             2 * time.Minute,
			DenyCacheTTL:              5 * time.Second,
			WebhookRetryBackoff:       authoptions.DefaultAuthWebhookRetryBackoff(),
		}.New()
		if err != nil {
			return err
		}
		tokenClient, err := authenticationclient.NewForConfig(kubeconfig)
		if err != nil {
			return err
		}
		authn, _, err := authenticatorfactory.DelegatingAuthenticatorConfig{
			Anonymous: &apiserver.AnonymousAuthConfig{
				Enabled: true,
			},
			TokenAccessReviewClient: tokenClient,
			CacheTTL:                10 * time.Second,
			WebhookRetryBackoff:     authoptions.DefaultAuthWebhookRetryBackoff(),
		}.New()
		if err != nil {
			return err
		}

		statsUsername, statsPassword, err := getStatsAuth(o.StatsUsernameFile, o.StatsPasswordFile, o.StatsUsername, o.StatsPassword)
		if err != nil {
			return err
		}
		readyChecks := []healthz.HealthChecker{checkBackend, checkSync, metrics.ProcessRunning(stopCh)}
		if usesManagedCRLs() {
			readyChecks = append(readyChecks, metrics.CRLsUpdated())
		}
		l := metrics.Listener{
			Addr:          o.ListenAddr,
			Username:      statsUsername,
			Password:      statsPassword,
			Authenticator: authn,
			Authorizer:    authz,
			Record: authorizer.AttributesRecord{
				ResourceRequest: true,
				APIGroup:        "route.openshift.io",
				Resource:        "routers",
				Name:            o.RouterName,
			},
			LiveChecks:  liveChecks,
			ReadyChecks: readyChecks,
		}

		if tlsConfig, err := makeTLSConfig(30 * time.Second); err != nil {
			return err
		} else {
			l.TLSConfig = tlsConfig
		}

		l.Listen()

		// on reload, invoke the collector to preserve whatever metrics we can
		reloadCallbacks = append(reloadCallbacks, collector.CollectNow)
	}

	kc, err := o.Config.Clients()
	if err != nil {
		return err
	}
	config, _, err := o.Config.KubeConfig()
	if err != nil {
		return err
	}
	routeclient, err := routeclientset.NewForConfig(config)
	if err != nil {
		return err
	}
	projectclient, err := projectclient.NewForConfig(config)
	if err != nil {
		return err
	}
	authorizationClient, err := authorizationclient.NewForConfig(config)
	if err != nil {
		return err
	}

	// The HAProxy version is detected only once, and before the first
	// configuration is rendered and the first server is added via the
	// Runtime API, so both share the same version and capabilities.
	haproxyVersion, err := resolveHAProxyVersion(ctx, o.HAProxyAdminUnixSocket, haproxyVersionDetectionInterval, haproxyVersionDetectionTimeout)
	if err != nil {
		return err
	}

	var cfgManager templateplugin.ConfigManager
	if o.UseHAProxyConfigManager {
		cfgManager = haproxyconfigmanager.NewHAProxyConfigManager(o.configManagerOptions(adminSocketURL.String(), haproxyVersion))
	}

	statsUsername, statsPassword, err := getStatsAuth(o.StatsUsernameFile, o.StatsPasswordFile, o.StatsUsername, o.StatsPassword)
	if err != nil {
		return err
	}

	secretManager := controller.NewSharedSecretManager(kc, nil)

	pluginCfg := o.templatePluginConfig(ctx, reloadCallbacks, statsPort, statsUsername, statsPassword, cfgManager, haproxyVersion)

	svcFetcher := templateplugin.NewListWatchServiceLookup(kc.CoreV1(), o.ResyncInterval, o.Namespace)
	templatePlugin, err := templateplugin.NewTemplatePlugin(pluginCfg, svcFetcher)
	if err != nil {
		return err
	}
	ptrTemplatePlugin = templatePlugin

	factory := o.RouterSelection.NewFactory(routeclient, projectclient.ProjectV1().Projects(), kc)
	factory.RouteModifierFn = o.RouteUpdate

	var plugin router.Plugin = templatePlugin
	var recorder controller.RouteStatusRecorder = controller.LogRejections
	informer := factory.CreateRoutesSharedInformer()
	routeLister := routelisters.NewRouteLister(informer.GetIndexer())
	if o.UpdateStatus {
		lease := writerlease.New(time.Minute, 3*time.Second, 1)
		go lease.Run(stopCh)
		tracker := controller.NewSimpleContentionTracker(informer, o.RouterName, o.ResyncInterval/10)
		tracker.SetConflictMessage(fmt.Sprintf("The router detected another process is writing conflicting updates to route status with name %q. Please ensure that the configuration of all routers is consistent. Route status will not be updated as long as conflicts are detected.", o.RouterName))
		go tracker.Run(stopCh)
		status := controller.NewStatusAdmitter(plugin, routeclient.RouteV1(), routeLister, o.RouterName, o.RouterCanonicalHostname, lease, tracker)
		recorder = status
		plugin = status
	}
	if o.UpgradeValidation {
		plugin = controller.NewUpgradeValidation(plugin, recorder, o.UpgradeValidationForceAddCondition, o.UpgradeValidationForceRemoveCondition)
	}
	plugin = controller.NewExtendedValidator(plugin, recorder, o.ExtendedValidation, o.EndpointAddressValidation)
	if o.AllowExternalCertificates {
		routeSecretManager := controller.NewRouteSecretManager(plugin, recorder, secretManager, o.RouterName, kc.CoreV1(), routeLister, authorizationClient.SubjectAccessReviews())
		routeSecretManager.Start(stopCh)
		plugin = routeSecretManager
	}
	plugin = controller.NewUniqueHost(plugin, o.RouterSelection.DisableNamespaceOwnershipCheck, recorder)
	plugin = controller.NewHostAdmitter(plugin, o.RouteAdmissionFunc(), o.AllowWildcardRoutes, o.RouterSelection.DisableNamespaceOwnershipCheck, recorder)

	controller := factory.Create(plugin, false, o.EndpointAddressValidation, stopCh)
	controller.Run()

	proc.StartReaper(6 * time.Second)

	<-stopCh
	cancel()
	// 45s is the default interval that almost all cloud load balancers require to take an unhealthy
	// endpoint out of rotation.
	delay := getIntervalFromEnv("ROUTER_GRACEFUL_SHUTDOWN_DELAY", 45)
	log.Info(fmt.Sprintf("Shutdown requested, waiting %s for new connections to cease", delay))
	time.Sleep(delay)
	log.Info("Instructing the template router to terminate")
	if err := templatePlugin.Stop(); err != nil {
		log.Error(err, "Router did not shut down cleanly")
	} else {
		log.Info("Shutdown complete, exiting")
	}
	// wait one second to let any remaining actions settle
	time.Sleep(time.Second)
	return nil
}

// configManagerOptions returns the options of the HAProxy dynamic config
// manager, which talks to HAProxy via connectionInfo. haproxyVersion must be
// the same version given to the template plugin.
func (o *TemplateRouterOptions) configManagerOptions(connectionInfo string, haproxyVersion haproxyutil.HAProxyVersion) templateplugin.ConfigManagerOptions {
	return templateplugin.ConfigManagerOptions{
		ConnectionInfo:        connectionInfo,
		CommitInterval:        o.CommitInterval,
		WildcardRoutesAllowed: o.AllowWildcardRoutes,
		ExtendedValidation:    o.ExtendedValidation,
		WorkingDir:            o.WorkingDir,
		DefaultDestinationCA:  o.DefaultDestinationCAPath,
		HAProxyVersion:        haproxyVersion,
	}
}

// templatePluginConfig returns the configuration of the template plugin.
// haproxyVersion must be the same version given to the dynamic config manager.
func (o *TemplateRouterOptions) templatePluginConfig(ctx context.Context, reloadCallbacks []func(), statsPort int, statsUsername, statsPassword string, cfgManager templateplugin.ConfigManager, haproxyVersion haproxyutil.HAProxyVersion) templateplugin.TemplatePluginConfig {
	return templateplugin.TemplatePluginConfig{
		AppCtx:                        ctx,
		WorkingDir:                    o.WorkingDir,
		TemplatePath:                  o.TemplateFile,
		ReloadScriptPath:              o.ReloadScript,
		HAProxyAdminUnixSocketPath:    o.HAProxyAdminUnixSocket,
		ReloadInterval:                o.ReloadInterval,
		ReloadCallbacks:               reloadCallbacks,
		DefaultCertificate:            o.DefaultCertificate,
		DefaultCertificatePath:        o.DefaultCertificatePath,
		DefaultCertificateDir:         o.DefaultCertificateDir,
		DefaultDestinationCAPath:      o.DefaultDestinationCAPath,
		StatsPort:                     statsPort,
		StatsUsername:                 statsUsername,
		StatsPassword:                 statsPassword,
		BindPortsAfterSync:            o.BindPortsAfterSync,
		IncludeUDP:                    o.RouterSelection.IncludeUDP,
		AllowWildcardRoutes:           o.RouterSelection.AllowWildcardRoutes,
		MaxConnections:                o.MaxConnections,
		Ciphers:                       o.Ciphers,
		StrictSNI:                     o.StrictSNI,
		DynamicConfigManager:          cfgManager,
		CaptureHTTPRequestHeaders:     o.CaptureHTTPRequestHeaders,
		CaptureHTTPResponseHeaders:    o.CaptureHTTPResponseHeaders,
		CaptureHTTPCookie:             o.CaptureHTTPCookie,
		HTTPHeaderNameCaseAdjustments: o.HTTPHeaderNameCaseAdjustments,
		HTTPResponseHeaders:           o.HTTPResponseHeaders,
		HTTPRequestHeaders:            o.HTTPRequestHeaders,
		EnableQAT:                     o.EnableQAT,
		HAProxyVersion:                haproxyVersion,
	}
}

// makeTLSConfig checks whether metrics TLS is configured and
// if so returns a tls.Config whose certificate is automatically
// reloaded on the given period.
func makeTLSConfig(reloadPeriod time.Duration) (*tls.Config, error) {
	certFile := env("ROUTER_METRICS_TLS_CERT_FILE", "")
	if len(certFile) == 0 {
		return nil, nil
	}
	keyFile := env("ROUTER_METRICS_TLS_KEY_FILE", "")

	// Load the initial certificate contents.
	certBytes, err := os.ReadFile(certFile)
	if err != nil {
		return nil, err
	}
	keyBytes, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	certificate, err := tls.X509KeyPair(certBytes, keyBytes)
	if err != nil {
		return nil, err
	}

	// Safely reload the certificate on a fixed period for simplicity.
	ticker := time.NewTicker(reloadPeriod)
	var lock sync.Mutex
	go func() {
		for {
			select {
			case <-ticker.C:
				latestCertBytes, err := os.ReadFile(certFile)
				if err != nil {
					log.Error(err, "failed to read certificate file", "cert", certFile, "key", keyFile)
					break
				}
				latestKeyBytes, err := os.ReadFile(keyFile)
				if err != nil {
					log.Error(err, "failed to read key file", "cert", certFile, "key", keyFile)
					break
				}

				if bytes.Equal(latestCertBytes, certBytes) && bytes.Equal(latestKeyBytes, keyBytes) {
					// Nothing changed, try later.
					break
				}

				// Something changed, reload the certificate.
				latest, err := tls.X509KeyPair(latestCertBytes, latestKeyBytes)
				if err != nil {
					log.Error(err, "failed to reload certificate", "cert", certFile, "key", keyFile)
					break
				}
				certBytes = latestCertBytes
				keyBytes = latestKeyBytes

				lock.Lock()
				certificate = latest
				lock.Unlock()

				log.V(0).Info("reloaded metrics certificate", "cert", certFile, "key", keyFile)
			}
		}
	}()

	secureTLSConfig := crypto.SecureTLSConfig(&tls.Config{
		GetCertificate: func(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
			lock.Lock()
			defer lock.Unlock()
			return &certificate, nil
		},
		ClientAuth: tls.RequestClientCert,
	})
	if cipherNames := env("ROUTER_METRICS_TLS_CIPHERS", ""); len(cipherNames) > 0 {
		secureTLSConfig.CipherSuites = crypto.CipherSuitesOrDie(strings.Split(cipherNames, ":"))
	}
	if versionName := env("ROUTER_METRICS_TLS_MIN_VERSION", ""); len(versionName) > 0 {
		secureTLSConfig.MinVersion = crypto.TLSVersionOrDie(versionName)
	}
	if curvesStr := env("ROUTER_METRICS_TLS_CURVES", ""); len(curvesStr) > 0 {
		curvePrefs, err := parseCurvePreferences(curvesStr)
		if err != nil {
			return nil, err
		}
		secureTLSConfig.CurvePreferences = curvePrefs
	}

	return secureTLSConfig, nil
}

// parseCurvePreferences parses a string of comma- or colon-separated TLS group names
// and maps them to standard Go crypto/tls CurveIDs.
func parseCurvePreferences(curvesStr string) ([]tls.CurveID, error) {
	curveNames := strings.FieldsFunc(curvesStr, func(c rune) bool {
		return c == ',' || c == ':'
	})

	var groups []configv1.TLSGroup
	for _, name := range curveNames {
		trimmed := strings.TrimSpace(name)
		if len(trimmed) > 0 {
			groups = append(groups, configv1.TLSGroup(trimmed))
		}
	}

	curvePrefs, unsupportedGroups := tlsGroupsToCurveIDs(groups)
	if len(unsupportedGroups) > 0 {
		return nil, fmt.Errorf("some curves from ROUTER_METRICS_TLS_CURVES are not supported: %v", unsupportedGroups)
	}
	if len(curvePrefs) == 0 {
		return nil, errors.New("no valid curves found in ROUTER_METRICS_TLS_CURVES")
	}
	return curvePrefs, nil
}

// TODO(davidesalerno): Replace this method with the library-go equivalent (CurveIDsForTLSGroups) once https://github.com/openshift/library-go/pull/2347/ is merged.
// tlsGroupsToCurveIDs converts openshift/api TLSGroup identifiers to Go crypto/tls CurveID values.
// Returns the mapped curve preferences and any group names not supported by this Go version.
func tlsGroupsToCurveIDs(groups []configv1.TLSGroup) ([]tls.CurveID, []string) {
	groupMap := map[configv1.TLSGroup]tls.CurveID{
		configv1.TLSGroupX25519:         tls.X25519,
		configv1.TLSGroupSecP256r1:      tls.CurveP256,
		configv1.TLSGroupSecP384r1:      tls.CurveP384,
		configv1.TLSGroupSecP521r1:      tls.CurveP521,
		configv1.TLSGroupX25519MLKEM768: tls.X25519MLKEM768,
	}
	var curves []tls.CurveID
	var unsupported []string
	for _, g := range groups {
		if id, ok := groupMap[g]; ok {
			curves = append(curves, id)
		} else {
			unsupported = append(unsupported, string(g))
		}
	}
	return curves, unsupported
}

// getStatsAuth returns the available stats username and password.
// If both statsUsernameFile and statsPasswordFile are non-empty, statsUsername
// and statsPassword are ignored.
// Returns the available stats username and password as strings, as well an error when appropriate.
func getStatsAuth(statsUsernameFile, statsPasswordFile, statsUsername, statsPassword string) (string, string, error) {
	if len(statsUsernameFile) > 0 && len(statsPasswordFile) > 0 {
		usernameBytes, err := os.ReadFile(statsUsernameFile)
		if err != nil {
			return "", "", err
		}
		passwordBytes, err := os.ReadFile(statsPasswordFile)
		if err != nil {
			return "", "", err
		}
		statsUsername = string(usernameBytes)
		statsPassword = string(passwordBytes)
	}

	return statsUsername, statsPassword, nil
}

func haproxyPidEmbedded() (int, error) {
	pidFile := env("ROUTER_METRICS_HAPROXY_PID_FILE", "/var/lib/haproxy/run/haproxy.pid")
	content, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, fmt.Errorf("can't read haproxy pid file: %s", err)
	}
	value, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		return 0, fmt.Errorf("can't parse haproxy pid file: %s", err)
	}
	return value, nil
}

// resolveHAProxyVersion returns the version of the HAProxy instance managed by
// the router. If the HAProxy admin unix socket of the sidecar is configured,
// the version is read from it via detectHAProxyVersion, and an error means
// that the router must not start: without the version, the router could only
// guess the HAProxy capabilities, rendering options that an older HAProxy
// refuses, or silently omitting the ones a newer HAProxy needs. The router
// container is restarted instead.
//
// Otherwise HAProxy is managed via a reload script, there is no Runtime API to
// query when the router starts, and the version is reported as unknown. In
// this case the router never opts out of the automatic SNI selection, so a
// custom setup running HAProxy 3.3 or newer via a reload script needs a
// configuration template that opts out by itself, or re-encrypt routes may
// fail the backend certificate verification.
func resolveHAProxyVersion(ctx context.Context, adminUnixSocket string, interval, timeout time.Duration) (haproxyutil.HAProxyVersion, error) {
	if len(adminUnixSocket) == 0 {
		version := haproxyutil.NewUnknownHAProxyVersion(haproxyutil.UnknownVersionReasonEmbedded)
		log.Info("HAProxy version is unknown", "reason", version.UnknownReason())
		return version, nil
	}
	version, err := detectHAProxyVersion(ctx, adminUnixSocket, interval, timeout)
	if err != nil {
		return haproxyutil.HAProxyVersion{}, err
	}
	core, _ := version.Core()
	log.Info("detected HAProxy version", "version", version.Full(), "core", core.String(), "autoSNIOptOut", version.SupportsAutoSNIOptOut())
	if version.AutoSNIWithoutOptOut() {
		log.Info("WARNING: this HAProxy version enables the automatic backend SNI selection by default, but the router only opts out of it starting with HAProxy 3.4.0; re-encrypt routes may fail the backend certificate verification", "version", version.Full())
	}
	return version, nil
}

// detectHAProxyVersion reads the HAProxy version via the "show version"
// Runtime API command sent to unixSocket, usually the master socket of the
// HAProxy sidecar. Failures to talk to HAProxy are retried every interval,
// until the overall timeout expires or ctx is cancelled; the timeout also
// interrupts an ongoing attempt. A reply that cannot be parsed is an error
// straight away, since a responsive HAProxy always replies the same.
func detectHAProxyVersion(ctx context.Context, unixSocket string, interval, timeout time.Duration) (haproxyutil.HAProxyVersion, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("timed out after %s", timeout))
	defer cancel()

	var version haproxyutil.HAProxyVersion
	var lastErr error
	err := wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		reply, err := client.RunCommand(ctx, "unix://"+unixSocket, "show version", client.ClientOpts{})
		if err != nil {
			lastErr = err
			log.V(2).Info("failed to read the HAProxy version, trying again", "socket", unixSocket, "error", err.Error())
			return false, nil
		}
		reply = strings.TrimSpace(reply)
		core, err := haproxyutil.ParseVersion(reply)
		if err != nil {
			// Failing on a version that cannot be parsed, e.g. a development
			// build, is intended: guessing its capabilities could either
			// render options it refuses, or silently bring back the re-encrypt
			// failures that the automatic SNI opt-out avoids.
			return false, fmt.Errorf("HAProxy at %q returned an unparseable version: %w", unixSocket, err)
		}
		version = haproxyutil.NewDetectedHAProxyVersion(core, reply)
		return true, nil
	})
	if wait.Interrupted(err) {
		return haproxyutil.HAProxyVersion{}, fmt.Errorf("cannot read the HAProxy version from %q: %w; last error: %w", unixSocket, context.Cause(ctx), lastErr)
	}
	return version, err
}

func haproxyPidSidecar(ctx context.Context, unixSocket string) func() (int, error) {

	// TODO: the `show proc` parsing should be part of the new HAProxy client instead.
	// https://redhat.atlassian.net/browse/NE-2746

	return func() (int, error) {
		// `show proc` layout on 2.8+:
		//
		// #<PID>          <type>          <reloads>       <uptime>        <version>
		// 420054          master          0 [failed: 0]   0d00h07m14s     2.8.18-ae90be6
		// # workers
		// 420056          worker          0               0d00h07m14s     2.8.18-ae90be6
		// # programs
		//
		output, err := client.RunCommand(ctx, "unix://"+unixSocket, "show proc", client.ClientOpts{})
		if err != nil {
			return 0, fmt.Errorf("error reading the current haproxy PID: %w", err)
		}
		lines := strings.Split(output, "\n")
		if len(lines) < 4 {
			return 0, fmt.Errorf("show proc command returned an unexpected response: %s", output)
		}
		workerFields := strings.Fields(lines[3])
		if len(workerFields) == 0 || strings.HasPrefix(workerFields[0], "#") {
			return 0, fmt.Errorf("show proc command returned no worker instance: %s", output)
		}
		pid, err := strconv.Atoi(workerFields[0])
		if err != nil {
			return 0, fmt.Errorf("show proc command returned an invalid PID number: %q: %w", workerFields[0], err)
		}
		return pid, nil
	}
}
