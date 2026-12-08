package crl

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// resetCRLsUpdated sets the package-level CRL state back to its initial (unset) value for the duration of a test and
// restores the previous value when the test finishes. The package API intentionally provides no way to reset the
// state, so tests that need a known starting state must reset it directly.
func resetCRLsUpdated(t *testing.T) {
	t.Helper()
	crlsMutex.Lock()
	original := crlsUpdated
	crlsUpdated = false
	crlsMutex.Unlock()
	t.Cleanup(func() {
		crlsMutex.Lock()
		defer crlsMutex.Unlock()
		crlsUpdated = original
	})
}

// TestSetCRLsUpdated verifies that GetCRLsUpdated returns false until SetCRLsUpdated is called, and that the state then
// remains true, including when SetCRLsUpdated is called again.
func TestSetCRLsUpdated(t *testing.T) {
	resetCRLsUpdated(t)

	if GetCRLsUpdated() {
		t.Fatal("expected GetCRLsUpdated to return false before SetCRLsUpdated is called")
	}

	SetCRLsUpdated()
	if !GetCRLsUpdated() {
		t.Fatal("expected GetCRLsUpdated to return true after SetCRLsUpdated is called")
	}

	SetCRLsUpdated()
	if !GetCRLsUpdated() {
		t.Fatal("expected GetCRLsUpdated to still return true after SetCRLsUpdated is called again")
	}
}

// TestSetCRLsUpdatedConcurrent verifies that SetCRLsUpdated and GetCRLsUpdated are safe to call concurrently (the race
// detector reports any unsynchronized access when tests run with -race), and that the state is true once all calls to
// SetCRLsUpdated have returned.
func TestSetCRLsUpdatedConcurrent(t *testing.T) {
	resetCRLsUpdated(t)

	const goroutines = 10
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(2)
		go func() {
			defer wg.Done()
			SetCRLsUpdated()
		}()
		go func() {
			defer wg.Done()
			GetCRLsUpdated()
		}()
	}
	wg.Wait()

	if !GetCRLsUpdated() {
		t.Fatal("expected GetCRLsUpdated to return true after concurrent calls to SetCRLsUpdated")
	}
}

// newTestCRLDistributionPoint starts a local HTTP server that serves a CRL, and writes a CA bundle whose certificate
// specifies that server as its CRL distribution point. The CA key is generated for the test and is never written to
// disk. Returns the CA bundle filename, the CA certificate, and a counter of the CRL downloads from the server.
func newTestCRLDistributionPoint(t *testing.T) (string, *x509.Certificate, *atomic.Int32) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate CA key: %v", err)
	}
	// Create the server without starting it, so that the CA certificate can refer to the server's address and the
	// handler can serve the CRL without any synchronization.
	server := httptest.NewUnstartedServer(nil)
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test CRL CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		SubjectKeyId:          []byte{1, 2, 3, 4},
		CRLDistributionPoints: []string{"http://" + server.Listener.Addr().String() + "/ca.crl"},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create CA certificate: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("failed to parse CA certificate: %v", err)
	}
	crlDER, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: now.Add(-time.Minute),
		NextUpdate: now.Add(time.Hour),
	}, caCert, key)
	if err != nil {
		t.Fatalf("failed to create CRL: %v", err)
	}
	downloads := &atomic.Int32{}
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if _, err := w.Write(crlDER); err != nil {
			t.Errorf("failed to serve CRL: %v", err)
		}
	})
	server.Start()
	t.Cleanup(server.Close)

	caBundleFilename := filepath.Join(t.TempDir(), caBundleBasename)
	if err := os.WriteFile(caBundleFilename, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0644); err != nil {
		t.Fatalf("failed to write CA bundle: %v", err)
	}
	return caBundleFilename, caCert, downloads
}

// useTestMTLSDirectory points the mTLS directory variables at a temporary directory, clears existingCRLs, and restores
// the original values when the test finishes. Like InitMTLSDirectory, it installs the placeholder CRL and a copy of the
// CA bundle, but in a directory with a fixed name: a staging directory that makeStagingDirectory creates in the same
// second as InitMTLSDirectory has the same name as the installed directory, which would hide whether an update was
// committed.
func useTestMTLSDirectory(t *testing.T, caBundleFilename string) {
	t.Helper()
	originalBaseDirectory, originalLatestSymlink, originalNextSymlink := mtlsBaseDirectory, mtlsLatestSymlink, mtlsNextSymlink
	originalCRLFilename, originalCABundleFilename, originalCRLs := CRLFilename, CABundleFilename, existingCRLs
	t.Cleanup(func() {
		mtlsBaseDirectory, mtlsLatestSymlink, mtlsNextSymlink = originalBaseDirectory, originalLatestSymlink, originalNextSymlink
		CRLFilename, CABundleFilename, existingCRLs = originalCRLFilename, originalCABundleFilename, originalCRLs
	})

	mtlsBaseDirectory = t.TempDir()
	mtlsLatestSymlink = filepath.Join(mtlsBaseDirectory, "latest")
	mtlsNextSymlink = filepath.Join(mtlsBaseDirectory, "next")
	CRLFilename = filepath.Join(mtlsLatestSymlink, crlBasename)
	CABundleFilename = filepath.Join(mtlsLatestSymlink, caBundleBasename)
	existingCRLs = nil

	initialDirectory := filepath.Join(mtlsBaseDirectory, "mtls-initial")
	if err := os.Mkdir(initialDirectory, stagingDirPermissions); err != nil {
		t.Fatalf("failed to create initial mTLS directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(initialDirectory, crlBasename), []byte(dummyCRL), crlFilePermissions); err != nil {
		t.Fatalf("failed to write placeholder CRL: %v", err)
	}
	caBundle, err := os.ReadFile(caBundleFilename)
	if err != nil {
		t.Fatalf("failed to read CA bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(initialDirectory, caBundleBasename), caBundle, crlFilePermissions); err != nil {
		t.Fatalf("failed to copy CA bundle: %v", err)
	}
	if err := os.Symlink(initialDirectory, mtlsLatestSymlink); err != nil {
		t.Fatalf("failed to create %s symlink: %v", mtlsLatestSymlink, err)
	}
}

// readInstalledCRL returns the installed CRL file's contents, and the issuer of its first CRL.
func readInstalledCRL(t *testing.T) (string, pkix.Name) {
	t.Helper()
	data, err := os.ReadFile(CRLFilename)
	if err != nil {
		t.Fatalf("failed to read installed CRL file: %v", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "X509 CRL" {
		t.Fatalf("installed CRL file does not contain a PEM-encoded CRL:\n%s", data)
	}
	crl, err := x509.ParseRevocationList(block.Bytes)
	if err != nil {
		t.Fatalf("failed to parse installed CRL: %v", err)
	}
	return string(data), crl.Issuer
}

// TestUpdateCRLFileRetriesFailedCommit verifies that when committing downloaded CRLs fails, the CRL cache still
// describes the installed CRL file, so that the next updateCRLFile call downloads, installs, and reports the CRL instead
// of finding it in the cache and leaving the placeholder CRL installed, whether or not the CA bundle was updated. It
// also verifies that a later call that finds nothing to update uses the cache without downloading the CRL again.
func TestUpdateCRLFileRetriesFailedCommit(t *testing.T) {
	testCases := []struct {
		name string
		// caUpdated is passed to updateCRLFile for the failed attempt and the retry. If the CA bundle was updated,
		// updateCRLFile commits even if no CRLs changed, by copying the installed CRL file.
		caUpdated bool
	}{
		{name: "CA bundle unchanged", caUpdated: false},
		{name: "CA bundle updated", caUpdated: true},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			caBundleFilename, caCert, downloads := newTestCRLDistributionPoint(t)
			useTestMTLSDirectory(t, caBundleFilename)

			// A non-empty directory where commitCACRLUpdate creates the staging symlink makes the commit fail.
			if err := os.MkdirAll(filepath.Join(mtlsNextSymlink, "blocker"), stagingDirPermissions); err != nil {
				t.Fatalf("failed to create directory to block the commit: %v", err)
			}
			if _, _, err := updateCRLFile(caBundleFilename, tc.caUpdated); !errors.Is(err, syscall.ENOTEMPTY) {
				t.Fatalf("expected the first update to fail to commit with %v, got: %v", syscall.ENOTEMPTY, err)
			}
			if got := downloads.Load(); got != 1 {
				t.Fatalf("expected the first update to download the CRL once, got %d downloads", got)
			}
			if existingCRLs != nil {
				t.Errorf("expected the failed commit to leave the CRL cache empty, got %d cached CRLs", len(existingCRLs))
			}
			installed, err := os.ReadFile(CRLFilename)
			if err != nil {
				t.Fatalf("failed to read installed CRL file: %v", err)
			}
			if string(installed) != dummyCRL {
				t.Fatalf("expected the failed commit to leave the placeholder CRL installed, got:\n%s", installed)
			}

			// reapStaleDirectories normally removes the directory that blocked the commit, but remove it explicitly
			// so that the test does not depend on that.
			if err := os.RemoveAll(mtlsNextSymlink); err != nil {
				t.Fatalf("failed to remove directory that blocked the commit: %v", err)
			}
			_, updated, err := updateCRLFile(caBundleFilename, tc.caUpdated)
			if err != nil {
				t.Fatalf("expected the retry to succeed, got: %v", err)
			}
			if !updated {
				t.Error("expected the retry to report that the CRL file was updated")
			}
			if got := downloads.Load(); got != 2 {
				t.Errorf("expected the retry to download the CRL again, got %d downloads in total", got)
			}
			installedCRL, issuer := readInstalledCRL(t)
			if installedCRL == dummyCRL {
				t.Fatal("expected the retry to install the downloaded CRL, but the placeholder CRL is still installed")
			}
			if issuer.String() != caCert.Subject.String() {
				t.Errorf("expected the installed CRL to be issued by %q, got %q", caCert.Subject, issuer)
			}
			if len(existingCRLs) != 1 {
				t.Errorf("expected the CRL cache to contain the installed CRL, got %d cached CRLs", len(existingCRLs))
			}

			_, updated, err = updateCRLFile(caBundleFilename, false)
			if err != nil {
				t.Fatalf("expected the update with nothing to change to succeed, got: %v", err)
			}
			if updated {
				t.Error("expected the update with nothing to change to report no update")
			}
			if got := downloads.Load(); got != 2 {
				t.Errorf("expected the update with nothing to change to use the cached CRL, got %d downloads in total", got)
			}
			if len(existingCRLs) != 1 {
				t.Errorf("expected the CRL cache to still contain the installed CRL, got %d cached CRLs", len(existingCRLs))
			}
		})
	}
}

// TestWriteCRLFileFailedWriteKeepsCache verifies that when writeCRLFile downloads a CRL but fails to write the staging
// CRL file, existingCRLs is not modified.
func TestWriteCRLFileFailedWriteKeepsCache(t *testing.T) {
	caBundleFilename, _, downloads := newTestCRLDistributionPoint(t)

	originalCRLs := existingCRLs
	t.Cleanup(func() { existingCRLs = originalCRLs })
	installedCRL := &pkix.CertificateList{}
	existingCRLs = map[string]*pkix.CertificateList{"installed": installedCRL}

	// Writing into a directory that does not exist fails after the CRL has been downloaded.
	stagingCRLFilename := filepath.Join(t.TempDir(), "missing", crlBasename)
	if _, _, _, err := writeCRLFile(caBundleFilename, "", stagingCRLFilename); err == nil {
		t.Fatal("expected writing the staging CRL file to fail")
	}
	if got := downloads.Load(); got != 1 {
		t.Fatalf("expected the CRL to be downloaded before the write failed, got %d downloads", got)
	}
	if len(existingCRLs) != 1 || existingCRLs["installed"] != installedCRL {
		t.Errorf("expected the failed write to leave the CRL cache unchanged, got %v", existingCRLs)
	}
}
