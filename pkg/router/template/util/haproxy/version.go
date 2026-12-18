package haproxy

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Version is the numeric core of an HAProxy version, i.e. the X.Y.Z part of
// version strings such as "3.4.8", "3.4.8-1b15b69" or "3.4.8-1b15b69-12".
type Version struct {
	Major int
	Minor int
	Patch int
}

// String returns the version in its X.Y.Z form.
func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// AtLeast reports whether v is the same as or newer than o, comparing each
// component numerically, so that 3.10.0 is newer than 3.4.0.
func (v Version) AtLeast(o Version) bool {
	if v.Major != o.Major {
		return v.Major > o.Major
	}
	if v.Minor != o.Minor {
		return v.Minor > o.Minor
	}
	return v.Patch >= o.Patch
}

// ParseVersion parses the reply of the HAProxy Runtime API "show version"
// command, as returned by either the master or the admin socket. Surrounding
// whitespace is ignored, the reply is split at its first dash, and only the
// part before it is parsed, strictly, as X.Y.Z. Anything after the first dash,
// like the commit hash and the commit count of "3.4.8-1b15b69-12", is ignored.
// An error is returned if the reply does not start with a valid X.Y.Z core,
// e.g. development versions like "3.4-dev6".
func ParseVersion(reply string) (Version, error) {
	trimmed := strings.TrimSpace(reply)
	invalid := func(reason error) (Version, error) {
		return Version{}, fmt.Errorf("%q is not a valid HAProxy version: %w", trimmed, reason)
	}
	errFormat := errors.New("expected X.Y.Z, optionally followed by a dash and a suffix")

	core, _, _ := strings.Cut(trimmed, "-")
	fields := strings.Split(core, ".")
	if len(fields) != 3 {
		return invalid(errFormat)
	}
	var numbers [3]int
	for i, field := range fields {
		if field == "" || strings.TrimLeft(field, "0123456789") != "" {
			return invalid(errFormat)
		}
		number, err := strconv.Atoi(field)
		if err != nil {
			return invalid(err)
		}
		numbers[i] = number
	}
	return Version{Major: numbers[0], Minor: numbers[1], Patch: numbers[2]}, nil
}

// UnknownVersionReason describes why the HAProxy version is unknown.
type UnknownVersionReason string

const (
	// UnknownVersionReasonEmbedded means that the router is not configured
	// with the HAProxy admin socket, so there is no Runtime API to query when
	// the router starts. This is the case when a reload script is used instead.
	UnknownVersionReasonEmbedded UnknownVersionReason = "embedded"

	// UnknownVersionReasonDetectionFailed means that the router is configured
	// with the HAProxy admin socket, but the version could not be read from
	// it when the router started: either HAProxy could not be reached within
	// the detection timeout, or it replied with a version that cannot be
	// parsed. The router then starts with an unknown version, which never
	// enables capabilities that depend on the HAProxy version.
	UnknownVersionReasonDetectionFailed UnknownVersionReason = "detection-failed"
)

// autoSNIOptOutMinVersion is the first HAProxy version where the router opts
// out of the automatic SNI selection on re-encrypt backend servers.
//
// HAProxy 3.3 introduced the automatic SNI selection, enabled by default, and
// the "no-sni-auto" and "no-check-sni-auto" server keywords to disable it.
// HAProxy 3.2 does not know these keywords and refuses a configuration using
// them. On 3.3.0 to 3.3.6, these keywords are accepted in the configuration
// file, but they are refused by the "add server" Runtime API command, which
// also does not apply the automatic SNI selection to the servers it adds.
// Upstream fixed that on 3.4-dev6 (commits de5fc2f and f71b2f4), and
// backported it to 3.3.7. Using 3.4.0 as the only minimum version keeps the
// servers of the configuration file and the ones added via the Runtime API
// configured the same way, without special cases for 3.3 patch releases.
// OpenShift ships HAProxy 3.2 and 3.4.
var autoSNIOptOutMinVersion = Version{Major: 3, Minor: 4, Patch: 0}

// autoSNIMinVersion is the first HAProxy version that enables the automatic
// SNI selection by default.
var autoSNIMinVersion = Version{Major: 3, Minor: 3, Patch: 0}

// HAProxyVersion is the version of the HAProxy instance managed by the router.
// It is detected once, when the router starts, and then shared by everything
// that depends on HAProxy capabilities, both when rendering the configuration
// file and when adding servers via the Runtime API, so they always agree.
//
// The zero value represents an unknown version. Capability gates must be added
// as methods of HAProxyVersion, consuming the version detected when the router
// started; they must never query HAProxy again.
type HAProxyVersion struct {
	known  bool
	core   Version
	full   string
	reason UnknownVersionReason
}

// NewDetectedHAProxyVersion returns an HAProxyVersion detected from HAProxy.
// core is the parsed X.Y.Z version, and full is the complete version string,
// as reported by HAProxy, which is used only for logging.
func NewDetectedHAProxyVersion(core Version, full string) HAProxyVersion {
	return HAProxyVersion{known: true, core: core, full: full}
}

// NewUnknownHAProxyVersion returns an HAProxyVersion whose version is unknown
// for the given reason.
func NewUnknownHAProxyVersion(reason UnknownVersionReason) HAProxyVersion {
	return HAProxyVersion{reason: reason}
}

// Known reports whether the HAProxy version was detected.
func (v HAProxyVersion) Known() bool {
	return v.known
}

// Core returns the X.Y.Z version, and false if the version is unknown.
func (v HAProxyVersion) Core() (Version, bool) {
	return v.core, v.known
}

// Full returns the complete version string as reported by HAProxy, or an
// empty string if the version is unknown.
func (v HAProxyVersion) Full() string {
	return v.full
}

// UnknownReason returns why the version is unknown, or an empty string if the
// version is known or the reason was not provided.
func (v HAProxyVersion) UnknownReason() UnknownVersionReason {
	return v.reason
}

// String returns a human readable representation of the version for logging.
func (v HAProxyVersion) String() string {
	if !v.known {
		if v.reason == "" {
			return "unknown"
		}
		return fmt.Sprintf("unknown (%s)", v.reason)
	}
	return fmt.Sprintf("%s (%q)", v.core, v.full)
}

// SupportsAutoSNIOptOut reports whether the router should add the
// "no-sni-auto" and "no-check-sni-auto" keywords to re-encrypt backend
// servers, both in the configuration file and when adding them via the
// Runtime API. This is the case starting with autoSNIOptOutMinVersion; it is
// never the case when the version is unknown.
//
// The automatic SNI selection uses the request Host header, i.e. the route
// hostname, as the SNI of the backend connection. HAProxy verifies the backend
// certificate against the SNI it presents, taking precedence over "verifyhost",
// and the backend certificate usually does not include the route hostname.
func (v HAProxyVersion) SupportsAutoSNIOptOut() bool {
	return v.known && v.core.AtLeast(autoSNIOptOutMinVersion)
}

// AutoSNIWithoutOptOut reports whether HAProxy enables the automatic SNI
// selection by default, which it does starting with autoSNIMinVersion, while
// the router does not opt out of it, which it only does starting with
// autoSNIOptOutMinVersion. Re-encrypt routes may then fail the backend
// certificate verification. It is never the case when the version is unknown.
func (v HAProxyVersion) AutoSNIWithoutOptOut() bool {
	return v.known && v.core.AtLeast(autoSNIMinVersion) && !v.SupportsAutoSNIOptOut()
}
