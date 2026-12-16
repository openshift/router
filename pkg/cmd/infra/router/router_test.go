package router

import (
	"strings"
	"testing"

	routev1 "github.com/openshift/api/route/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRouteAdmissionFuncPathLength(t *testing.T) {
	newRoute := func(path string) *routev1.Route {
		return &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "route"},
			Spec: routev1.RouteSpec{
				Host:           "www.example.com",
				Path:           path,
				WildcardPolicy: routev1.WildcardPolicyNone,
				To:             routev1.RouteTargetReference{Kind: "Service", Name: "service"},
			},
		}
	}

	testCases := []struct {
		name       string
		pathLength int
		wantErr    bool
	}{
		{"empty path", 0, false},
		{"normal path", 16, false},
		{"path at limit", maxRoutePathLength, false},
		{"path one over limit", maxRoutePathLength + 1, true},
		{"path twice the limit", maxRoutePathLength * 2, true},
		{"path long enough to split haproxy map lines", 16383, true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			selection := &RouterSelection{}
			fn := selection.RouteAdmissionFunc()
			path := ""
			if tc.pathLength > 0 {
				path = "/" + strings.Repeat("a", tc.pathLength-1)
			}
			route := newRoute(path)
			if len(route.Spec.Path) != tc.pathLength {
				t.Fatalf("failed to construct route with path length %d (got %d)", tc.pathLength, len(route.Spec.Path))
			}
			err := fn(route)
			if tc.wantErr && err == nil {
				t.Errorf("expected route with path length %d to be rejected, but it was admitted", tc.pathLength)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("expected route with path length %d to be admitted, but got error: %v", tc.pathLength, err)
			}
			if tc.wantErr && err != nil && !strings.Contains(err.Error(), "maximum length") {
				t.Errorf("expected rejection to mention the maximum length, got: %v", err)
			}
		})
	}
}

func TestRouteAdmissionFuncHostlessLongPath(t *testing.T) {
	// Hostless routes receive a generated host, so an over-long path must
	// be rejected even when spec.host is unset.
	selection := &RouterSelection{}
	fn := selection.RouteAdmissionFunc()
	route := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "route"},
		Spec: routev1.RouteSpec{
			Path: "/" + strings.Repeat("a", maxRoutePathLength),
			To:   routev1.RouteTargetReference{Kind: "Service", Name: "service"},
		},
	}
	if err := fn(route); err == nil {
		t.Error("expected hostless route with over-long path to be rejected, but it was admitted")
	}
}

func TestRouteAdmissionFuncWildcardPolicy(t *testing.T) {
	newRoute := func(policy routev1.WildcardPolicyType) *routev1.Route {
		return &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "route"},
			Spec: routev1.RouteSpec{
				Host:           "www.example.com",
				WildcardPolicy: policy,
				To:             routev1.RouteTargetReference{Kind: "Service", Name: "service"},
			},
		}
	}

	testCases := []struct {
		name          string
		allowWildcard bool
		policy        routev1.WildcardPolicyType
		wantErr       bool
	}{
		{"none policy", true, routev1.WildcardPolicyNone, false},
		{"subdomain allowed", true, routev1.WildcardPolicySubdomain, false},
		{"subdomain not allowed", false, routev1.WildcardPolicySubdomain, true},
		{"unknown policy", true, routev1.WildcardPolicyType("bogus"), true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			selection := &RouterSelection{AllowWildcardRoutes: tc.allowWildcard}
			fn := selection.RouteAdmissionFunc()
			err := fn(newRoute(tc.policy))
			if tc.wantErr && err == nil {
				t.Errorf("expected route with wildcard policy %q to be rejected, but it was admitted", tc.policy)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("expected route with wildcard policy %q to be admitted, but got error: %v", tc.policy, err)
			}
		})
	}
}
