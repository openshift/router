package main

import (
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestObserverOnlyExposesFixedPublicObservations(t *testing.T) {
	root := t.TempDir()
	for name, contents := range map[string]string{
		"conf/os_http_be.map": "probe\\.test backend",
		"router/certs/test:r-000000.pem": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("private material")})) +
			string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("public material")})),
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	o := observer{root: root, namespace: "test"}
	for _, test := range []struct {
		kind, value string
		want        bool
	}{
		{"host", "probe\\.test", true}, {"host", "missing", false}, {"endpoint", "missing", false},
		{"certificate", "CERTIFICATE", true}, {"certificate", "PRIVATE KEY", false},
	} {
		got, err := o.check(test.kind, test.value)
		if err != nil || got != test.want {
			t.Fatalf("%s: got %v, %v", test.kind, got, err)
		}
	}
	for _, kind := range []string{"/etc/passwd", "../conf/os_http_be.map", ""} {
		if _, err := o.check(kind, "x"); err == nil {
			t.Fatalf("accepted arbitrary kind %q", kind)
		}
	}
	o.namespace = "../../etc"
	if _, err := o.check("certificate", "x"); err == nil {
		t.Fatal("accepted path traversal")
	}
	for _, test := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/check?kind=host&value=probe", 200}, {"POST", "/check?kind=host&value=probe", 405},
		{"GET", "/check?kind=unknown&value=x", 400}, {"GET", "/files", 404},
	} {
		response := httptest.NewRecorder()
		o.ServeHTTP(response, httptest.NewRequest(test.method, test.path, nil))
		if response.Code != test.code {
			t.Fatalf("%s: status %d", test.path, response.Code)
		}
		if strings.Contains(response.Body.String(), "PRIVATE KEY") {
			t.Fatal("returned key material")
		}
	}
}

func TestCertificateFixturesHaveBothSANsAndPrivatePermissions(t *testing.T) {
	stem := filepath.Join(t.TempDir(), "tls")
	if err := createCertificate(stem, []string{"first", "second"}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(stem + ".crt")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(contents)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"r-000000.first.example.test", "r-000000.second.example.test"} {
		if err := cert.VerifyHostname(host); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(stem + ".key")
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private fixture permissions: %v, %v", info, err)
	}
	if err := createCertificate(stem, []string{"../invalid"}); err == nil {
		t.Fatal("accepted invalid namespace")
	}
}
