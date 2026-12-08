package crl

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
// disk. Each call creates a distinct CA: its subject includes the server's address, and its subject key ID is derived
// from its key. Returns the CA bundle filename, the CA certificate, and a counter of the CRL downloads from the server.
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
		Subject:               pkix.Name{CommonName: "Test CRL CA " + server.Listener.Addr().String()},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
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

// testStagingDirectoryTime is the time that tests use for all staging directory names, so that every staging directory
// is created in the same second.
var testStagingDirectoryTime = time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)

// useTestMTLSBaseDirectory points the mTLS directory variables at a base directory that does not exist yet, clears
// existingCRLs, makes makeStagingDirectory use testStagingDirectoryTime, and restores the original values when the test
// finishes.
func useTestMTLSBaseDirectory(t *testing.T) {
	t.Helper()
	originalBaseDirectory, originalLatestSymlink, originalNextSymlink := mtlsBaseDirectory, mtlsLatestSymlink, mtlsNextSymlink
	originalCRLFilename, originalCABundleFilename, originalCRLs := CRLFilename, CABundleFilename, existingCRLs
	originalStagingDirectoryTime := stagingDirectoryTime
	t.Cleanup(func() {
		mtlsBaseDirectory, mtlsLatestSymlink, mtlsNextSymlink = originalBaseDirectory, originalLatestSymlink, originalNextSymlink
		CRLFilename, CABundleFilename, existingCRLs = originalCRLFilename, originalCABundleFilename, originalCRLs
		stagingDirectoryTime = originalStagingDirectoryTime
	})

	mtlsBaseDirectory = filepath.Join(t.TempDir(), "mtls")
	mtlsLatestSymlink = filepath.Join(mtlsBaseDirectory, "latest")
	mtlsNextSymlink = filepath.Join(mtlsBaseDirectory, "next")
	CRLFilename = filepath.Join(mtlsLatestSymlink, crlBasename)
	CABundleFilename = filepath.Join(mtlsLatestSymlink, caBundleBasename)
	existingCRLs = nil
	stagingDirectoryTime = func() time.Time { return testStagingDirectoryTime }
}

// useTestMTLSDirectory sets up a temporary mTLS base directory as useTestMTLSBaseDirectory does, and installs the
// placeholder CRL and a copy of the CA bundle using InitMTLSDirectory. Because all staging directories use the same
// timestamp, later updates exercise staging directories that are created in the same second as the installed
// directory.
func useTestMTLSDirectory(t *testing.T, caBundleFilename string) {
	t.Helper()
	useTestMTLSBaseDirectory(t)
	if err := InitMTLSDirectory(caBundleFilename); err != nil {
		t.Fatalf("failed to initialize mTLS directory: %v", err)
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

// TestMakeStagingDirectoryCreatesUniqueDirectories verifies that makeStagingDirectory creates the base directory if it
// does not exist, and creates a new directory with stagingDirPermissions on each call, even when the calls use the same
// timestamp.
func TestMakeStagingDirectoryCreatesUniqueDirectories(t *testing.T) {
	useTestMTLSBaseDirectory(t)
	if _, err := os.Stat(mtlsBaseDirectory); !os.IsNotExist(err) {
		t.Fatalf("expected base directory %s not to exist yet, got: %v", mtlsBaseDirectory, err)
	}

	first, err := makeStagingDirectory()
	if err != nil {
		t.Fatalf("failed to create the first staging directory: %v", err)
	}
	second, err := makeStagingDirectory()
	if err != nil {
		t.Fatalf("failed to create the second staging directory: %v", err)
	}
	if first == second {
		t.Fatalf("expected two staging directories with the same timestamp to be different, got %s twice", first)
	}

	if info, err := os.Stat(mtlsBaseDirectory); err != nil || !info.IsDir() {
		t.Fatalf("expected makeStagingDirectory to create base directory %s: %v", mtlsBaseDirectory, err)
	}
	prefix := "mtls-" + testStagingDirectoryTime.Format("20060102-150405") + "-"
	for _, dir := range []string{first, second} {
		if filepath.Dir(dir) != mtlsBaseDirectory || !strings.HasPrefix(filepath.Base(dir), prefix) {
			t.Errorf("expected staging directory %s to be in %s and to have the prefix %s", dir, mtlsBaseDirectory, prefix)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("failed to stat staging directory: %v", err)
		}
		if !info.IsDir() || info.Mode().Perm() != stagingDirPermissions {
			t.Errorf("expected staging directory %s to be a directory with permissions %o, got mode %v", dir, stagingDirPermissions, info.Mode())
		}
	}
}

// TestUpdateCRLFileFailedCommitThenCARollback verifies that when a commit fails after the CA bundle changes, and the CA
// bundle then returns to its previous version, the installed CRL and existingCRLs both still describe the previous CA's
// CRL after the retry. All staging directories are created in the same second as the installed directory.
func TestUpdateCRLFileFailedCommitThenCARollback(t *testing.T) {
	caFileA, caCertA, downloadsA := newTestCRLDistributionPoint(t)
	caFileB, caCertB, downloadsB := newTestCRLDistributionPoint(t)
	if caCertA.Subject.String() == caCertB.Subject.String() || slices.Equal(caCertA.SubjectKeyId, caCertB.SubjectKeyId) {
		t.Fatal("expected the test CAs to have different subjects and subject key IDs")
	}
	caBundleA, err := os.ReadFile(caFileA)
	if err != nil {
		t.Fatalf("failed to read CA bundle A: %v", err)
	}
	caBundleB, err := os.ReadFile(caFileB)
	if err != nil {
		t.Fatalf("failed to read CA bundle B: %v", err)
	}
	// caBundleFilename stands in for the mounted CA bundle, whose content changes from A to B and back to A.
	caBundleFilename := filepath.Join(t.TempDir(), caBundleBasename)
	writeCABundle := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(caBundleFilename, data, 0644); err != nil {
			t.Fatalf("failed to write CA bundle: %v", err)
		}
	}
	// installedCRLForA is the CRL file that is installed for CA A.
	var installedCRLForA string
	// checkInstalledCRL verifies that the installed CRL file is the CRL file for CA A, and that existingCRLs contains
	// only CA A's CRL.
	checkInstalledCRL := func(when string) {
		t.Helper()
		installed, issuer := readInstalledCRL(t)
		if issuer.String() != caCertA.Subject.String() {
			t.Errorf("%s: expected the installed CRL to be issued by %q, got %q", when, caCertA.Subject, issuer)
		}
		if installed != installedCRLForA {
			t.Errorf("%s: expected the installed CRL file to be unchanged, got:\n%s", when, installed)
		}
		if _, ok := existingCRLs[hex.EncodeToString(caCertA.SubjectKeyId)]; !ok || len(existingCRLs) != 1 {
			t.Errorf("%s: expected the CRL cache to contain only the CRL for %q, got %d cached CRLs", when, caCertA.Subject, len(existingCRLs))
		}
	}

	writeCABundle(caBundleA)
	useTestMTLSDirectory(t, caBundleFilename)
	if _, _, err := updateCRLFile(caBundleFilename, false); err != nil {
		t.Fatalf("failed to install the CRL for CA A: %v", err)
	}
	installedCRLForA, _ = readInstalledCRL(t)
	checkInstalledCRL("after installing the CRL for CA A")

	// The CA bundle changes to B, and committing the update fails.
	writeCABundle(caBundleB)
	if err := os.MkdirAll(filepath.Join(mtlsNextSymlink, "blocker"), stagingDirPermissions); err != nil {
		t.Fatalf("failed to create directory to block the commit: %v", err)
	}
	if _, _, err := updateCRLFile(caBundleFilename, true); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("expected the update for CA B to fail to commit with %v, got: %v", syscall.ENOTEMPTY, err)
	}
	if got := downloadsB.Load(); got != 1 {
		t.Fatalf("expected the update for CA B to download its CRL once, got %d downloads", got)
	}
	checkInstalledCRL("after the failed commit")
	if installed, err := os.ReadFile(CABundleFilename); err != nil || string(installed) != string(caBundleA) {
		t.Errorf("expected the failed commit to leave CA bundle A installed (read error: %v)", err)
	}

	// The CA bundle returns to A before the retry.
	writeCABundle(caBundleA)
	if err := os.RemoveAll(mtlsNextSymlink); err != nil {
		t.Fatalf("failed to remove directory that blocked the commit: %v", err)
	}
	if _, _, err := updateCRLFile(caBundleFilename, true); err != nil {
		t.Fatalf("expected the retry to succeed, got: %v", err)
	}
	checkInstalledCRL("after the retry")
	if got := downloadsA.Load(); got != 1 {
		t.Errorf("expected the retry to use the cached CRL for CA A, got %d downloads in total", got)
	}
}

// TestUpdateCRLFileCAOnlyUpdateKeepsInstalledCRL verifies that an update after a CA bundle change notification, when no
// CRLs need to be downloaded, installs a copy of the previously installed CRL file, even when the staging directory is
// created in the same second as the installed directory, and that only the installed directory remains afterwards.
func TestUpdateCRLFileCAOnlyUpdateKeepsInstalledCRL(t *testing.T) {
	caBundleFilename, caCert, downloads := newTestCRLDistributionPoint(t)
	useTestMTLSDirectory(t, caBundleFilename)
	if _, _, err := updateCRLFile(caBundleFilename, false); err != nil {
		t.Fatalf("failed to install the CRL: %v", err)
	}
	installedBefore, _ := readInstalledCRL(t)
	directoryBefore, err := os.Readlink(mtlsLatestSymlink)
	if err != nil {
		t.Fatalf("failed to read %s: %v", mtlsLatestSymlink, err)
	}

	_, updated, err := updateCRLFile(caBundleFilename, true)
	if err != nil {
		t.Fatalf("expected the CA-only update to succeed, got: %v", err)
	}
	if !updated {
		t.Error("expected the CA-only update to report an update")
	}
	if got := downloads.Load(); got != 1 {
		t.Errorf("expected the CA-only update to use the cached CRL, got %d downloads in total", got)
	}
	installedAfter, issuer := readInstalledCRL(t)
	if installedAfter != installedBefore {
		t.Errorf("expected the CA-only update to preserve the installed CRL file, got:\n%s", installedAfter)
	}
	if issuer.String() != caCert.Subject.String() {
		t.Errorf("expected the installed CRL to be issued by %q, got %q", caCert.Subject, issuer)
	}

	// The update is committed to a new directory, and reapStaleDirectories removes the previous one.
	directoryAfter, err := os.Readlink(mtlsLatestSymlink)
	if err != nil {
		t.Fatalf("failed to read %s: %v", mtlsLatestSymlink, err)
	}
	if directoryAfter == directoryBefore {
		t.Errorf("expected the CA-only update to be committed to a new directory, got %s again", directoryAfter)
	}
	entries, err := os.ReadDir(mtlsBaseDirectory)
	if err != nil {
		t.Fatalf("failed to read %s: %v", mtlsBaseDirectory, err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if len(names) != 2 || !slices.Contains(names, filepath.Base(mtlsLatestSymlink)) || !slices.Contains(names, filepath.Base(directoryAfter)) {
		t.Errorf("expected %s to contain only %s and %s, got %v", mtlsBaseDirectory, filepath.Base(mtlsLatestSymlink), filepath.Base(directoryAfter), names)
	}
}
