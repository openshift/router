package crl

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/util/wait"
)

// resetCRLsDownloaded restores crlsDownloaded to its initial value for the
// duration of the calling test.  Production code has no way to do this because
// SetCRLsUpdated can only set crlsDownloaded to true.
func resetCRLsDownloaded(t *testing.T) {
	t.Helper()
	reset := func() {
		crlsMutex.Lock()
		defer crlsMutex.Unlock()
		crlsDownloaded = false
	}
	reset()
	t.Cleanup(reset)
}

// TestSetCRLsUpdated verifies that GetCRLsUpdated reports false until
// SetCRLsUpdated is called, and that it keeps reporting true afterward.
func TestSetCRLsUpdated(t *testing.T) {
	resetCRLsDownloaded(t)

	require.False(t, GetCRLsUpdated(), "GetCRLsUpdated before SetCRLsUpdated is called")

	SetCRLsUpdated()
	require.True(t, GetCRLsUpdated(), "GetCRLsUpdated after SetCRLsUpdated is called")

	// Calling SetCRLsUpdated again (as ManageCRLs does after every
	// successful CRL update) must not change the result.
	SetCRLsUpdated()
	require.True(t, GetCRLsUpdated(), "GetCRLsUpdated after SetCRLsUpdated is called again")
}

// TestCRLsUpdatedConcurrentAccess verifies that GetCRLsUpdated and
// SetCRLsUpdated can be called concurrently.  The race detector, which "make
// check" enables, reports unsynchronized access to crlsDownloaded.
func TestCRLsUpdatedConcurrentAccess(t *testing.T) {
	resetCRLsDownloaded(t)

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(SetCRLsUpdated)
		wg.Go(func() { GetCRLsUpdated() })
	}
	wg.Wait()

	require.True(t, GetCRLsUpdated(), "GetCRLsUpdated after concurrent calls to SetCRLsUpdated")
}

// crlTestServer is a local HTTP server that serves a CRL for a test CA,
// along with a CA bundle containing the test CA's certificate, which
// specifies the server as its CRL distribution point.
type crlTestServer struct {
	// caBundleFilename is the path to the CA bundle.
	caBundleFilename string
	// url is the URL of the CRL, which is the test CA's CRL distribution
	// point.
	url string
	// crlDER is the DER encoding of the CRL that the server serves.
	crlDER []byte
	// requests is the number of CRL requests that the server has received.
	requests atomic.Int32
}

// newCRLTestServer starts a crlTestServer that is stopped when the calling
// test finishes.  The CRL that it serves expires in a day, so that the
// goroutine started by ManageCRLs, which cannot be stopped, does not try to
// refresh it while tests are running.
func newCRLTestServer(t *testing.T) *crlTestServer {
	t.Helper()

	srv := &crlTestServer{}
	// Create the server without starting it so that its URL can be put in
	// the CA certificate, and the CRL can be created, before the server
	// handles any requests.
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.requests.Add(1)
		_, err := w.Write(srv.crlDER)
		assert.NoError(t, err, "writing CRL response")
	}))
	srv.url = "http://" + server.Listener.Addr().String() + "/ca.crl"

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "CRL test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		SubjectKeyId:          []byte{1, 2, 3, 4},
		CRLDistributionPoints: []string{srv.url},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(certDER)
	require.NoError(t, err)
	srv.crlDER, err = x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: now.Add(-time.Minute),
		NextUpdate: now.Add(24 * time.Hour),
	}, cert, key)
	require.NoError(t, err)

	srv.caBundleFilename = filepath.Join(t.TempDir(), caBundleBasename)
	caBundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	require.NoError(t, os.WriteFile(srv.caBundleFilename, caBundle, 0600))

	server.Start()
	t.Cleanup(server.Close)
	return srv
}

// useTemporaryMTLSDirectory points mtlsBaseDirectory, the paths derived from
// it, and existingCRLs at new state for the duration of the calling test.
// Like InitMTLSDirectory, it then creates an mTLS directory containing the CA
// bundle at caBundleFilename and dummyCRL, and points mtlsLatestSymlink at it.
//
// The mTLS directory gets a fixed name rather than one from
// makeStagingDirectory so that it cannot have the same name as a staging
// directory created by the test in the same second.
func useTemporaryMTLSDirectory(t *testing.T, caBundleFilename string) {
	t.Helper()

	savedBaseDirectory, savedLatestSymlink, savedNextSymlink := mtlsBaseDirectory, mtlsLatestSymlink, mtlsNextSymlink
	savedCRLFilename, savedCABundleFilename, savedExistingCRLs := CRLFilename, CABundleFilename, existingCRLs
	t.Cleanup(func() {
		mtlsBaseDirectory, mtlsLatestSymlink, mtlsNextSymlink = savedBaseDirectory, savedLatestSymlink, savedNextSymlink
		CRLFilename, CABundleFilename, existingCRLs = savedCRLFilename, savedCABundleFilename, savedExistingCRLs
	})

	mtlsBaseDirectory = t.TempDir()
	mtlsLatestSymlink = filepath.Join(mtlsBaseDirectory, "latest")
	mtlsNextSymlink = filepath.Join(mtlsBaseDirectory, "next")
	CRLFilename = filepath.Join(mtlsLatestSymlink, crlBasename)
	CABundleFilename = filepath.Join(mtlsLatestSymlink, caBundleBasename)
	existingCRLs = nil

	initialDirectory := filepath.Join(mtlsBaseDirectory, "mtls-initial")
	require.NoError(t, os.Mkdir(initialDirectory, stagingDirPermissions))
	caBundle, err := os.ReadFile(caBundleFilename)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(initialDirectory, caBundleBasename), caBundle, crlFilePermissions))
	require.NoError(t, os.WriteFile(filepath.Join(initialDirectory, crlBasename), []byte(dummyCRL), crlFilePermissions))
	require.NoError(t, os.Symlink(initialDirectory, mtlsLatestSymlink))
}

// blockNextCommit makes the next commitCACRLUpdate call fail by putting a
// non-empty directory where it creates mtlsNextSymlink, which it cannot
// remove.  When the failed update finishes, reapStaleDirectories removes the
// directory, so later commits can succeed.
func blockNextCommit(t *testing.T) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(mtlsNextSymlink, "block-commit"), stagingDirPermissions))
}

// requireActiveCRL fails the calling test unless the CRL file in use
// contains exactly the CRL with DER encoding wantDER.
func requireActiveCRL(t *testing.T, wantDER []byte) {
	t.Helper()
	data, err := os.ReadFile(CRLFilename)
	require.NoError(t, err)
	block, rest := pem.Decode(data)
	require.NotNil(t, block, "PEM block in %s", CRLFilename)
	require.Equal(t, "X509 CRL", block.Type, "PEM block type in %s", CRLFilename)
	require.Equal(t, wantDER, block.Bytes, "CRL in %s", CRLFilename)
	require.Empty(t, bytes.TrimSpace(rest), "data after the CRL in %s", CRLFilename)
}

// requireActiveDummyCRL fails the calling test unless the CRL file in use
// still contains dummyCRL.
func requireActiveDummyCRL(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(CRLFilename)
	require.NoError(t, err)
	require.Equal(t, dummyCRL, string(data), "CRL file %s", CRLFilename)
}

// TestUpdateCRLFileRetriesAfterFailedCommit verifies that if updateCRLFile
// downloads a CRL but fails to commit the new CRL file, the dummy CRL stays
// in use and existingCRLs is not updated, and that the next updateCRLFile
// call (as made when the error backoff expires, without a CA bundle update)
// writes and commits the downloaded CRL instead of reporting that nothing
// changed.
func TestUpdateCRLFileRetriesAfterFailedCommit(t *testing.T) {
	srv := newCRLTestServer(t)
	useTemporaryMTLSDirectory(t, srv.caBundleFilename)
	blockNextCommit(t)

	_, _, err := updateCRLFile(srv.caBundleFilename, false)
	require.Error(t, err, "updateCRLFile with a failing commit")
	require.Nil(t, existingCRLs, "existingCRLs after a failed commit")
	requireActiveDummyCRL(t)

	// When the failed update finished, reapStaleDirectories removed the
	// directory blocking the commit, so the retry can commit.
	require.NoDirExists(t, mtlsNextSymlink, "directory blocking the commit after the failed update")

	nextUpdate, updated, err := updateCRLFile(srv.caBundleFilename, false)
	require.NoError(t, err, "retried updateCRLFile")
	assert.True(t, updated, "retried updateCRLFile reports that the CRL file was updated")
	assert.False(t, nextUpdate.IsZero(), "next update time from retried updateCRLFile")
	assert.Len(t, existingCRLs, 1, "existingCRLs after a successful commit")
	requireActiveCRL(t, srv.crlDER)
	assert.Equal(t, int32(2), srv.requests.Load(), "CRL requests, including the retry")
}

// TestManageCRLsNotReadyUntilCRLFileCommitted verifies that ManageCRLs does
// not report that CRLs have been downloaded when the first commit of the CRL
// file fails, and that when ManageCRLs retries, it commits the downloaded CRL
// before reporting that CRLs have been downloaded, rather than leaving the
// dummy CRL in use.
func TestManageCRLsNotReadyUntilCRLFileCommitted(t *testing.T) {
	resetCRLsDownloaded(t)
	srv := newCRLTestServer(t)
	useTemporaryMTLSDirectory(t, srv.caBundleFilename)
	blockNextCommit(t)

	caUpdates := make(chan struct{})
	callbacks := make(chan bool, 1)
	// ManageCRLs provides no way to stop its goroutine.  After the test, the
	// goroutine waits for a CA bundle update on caUpdates, which is never
	// sent, or for the CRL to expire, which takes a day.
	ManageCRLs(srv.caBundleFilename, caUpdates, func(haveCRLs bool) {
		callbacks <- haveCRLs
	})

	// The first update attempt starts immediately.  When it fails,
	// reapStaleDirectories removes the directory blocking the commit, and
	// ManageCRLs then waits for errorBackoffTime or a CA bundle update.
	require.Eventually(t, func() bool {
		_, err := os.Lstat(mtlsNextSymlink)
		return os.IsNotExist(err)
	}, wait.ForeverTestTimeout, 10*time.Millisecond, "waiting for the first CRL update attempt to fail")
	require.False(t, GetCRLsUpdated(), "GetCRLsUpdated after the first commit failed")
	requireActiveDummyCRL(t)

	// Trigger a retry with a CA bundle update notification rather than
	// waiting for errorBackoffTime.
	select {
	case caUpdates <- struct{}{}:
	case <-time.After(wait.ForeverTestTimeout):
		require.FailNow(t, "timed out sending CA bundle update notification")
	}
	select {
	case haveCRLs := <-callbacks:
		require.True(t, haveCRLs, "haveCRLs passed to the update callback")
	case <-time.After(wait.ForeverTestTimeout):
		require.FailNow(t, "timed out waiting for the CRL update to be committed")
	}
	require.True(t, GetCRLsUpdated(), "GetCRLsUpdated after the CRL file was committed")
	requireActiveCRL(t, srv.crlDER)
	assert.Equal(t, int32(2), srv.requests.Load(), "CRL requests, including the retry")
}
