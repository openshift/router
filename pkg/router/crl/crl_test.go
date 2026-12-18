package crl

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// useTempMTLSBaseDirectory points mtlsBaseDirectory and the paths derived from it at a temporary directory for the
// duration of the test, restoring the original values afterwards.
func useTempMTLSBaseDirectory(t *testing.T) string {
	t.Helper()
	origBase, origLatest, origNext := mtlsBaseDirectory, mtlsLatestSymlink, mtlsNextSymlink
	origCRL, origCABundle := CRLFilename, CABundleFilename
	t.Cleanup(func() {
		mtlsBaseDirectory, mtlsLatestSymlink, mtlsNextSymlink = origBase, origLatest, origNext
		CRLFilename, CABundleFilename = origCRL, origCABundle
	})
	base := t.TempDir()
	mtlsBaseDirectory = base
	mtlsLatestSymlink = filepath.Join(base, "latest")
	mtlsNextSymlink = filepath.Join(base, "next")
	CRLFilename = filepath.Join(mtlsLatestSymlink, crlBasename)
	CABundleFilename = filepath.Join(mtlsLatestSymlink, caBundleBasename)
	return base
}

// TestInitMTLSDirectoryExistingSymlink verifies that InitMTLSDirectory succeeds when mtlsLatestSymlink already
// exists, as happens when mtlsBaseDirectory is on a volume (such as an emptyDir) that survives a container restart.
func TestInitMTLSDirectoryExistingSymlink(t *testing.T) {
	useTempMTLSBaseDirectory(t)

	caBundle := filepath.Join(t.TempDir(), "ca-bundle.pem")
	if err := os.WriteFile(caBundle, []byte("dummy CA bundle"), 0644); err != nil {
		t.Fatal(err)
	}

	// Simulate the first container start.
	if err := InitMTLSDirectory(caBundle); err != nil {
		t.Fatalf("first InitMTLSDirectory failed: %v", err)
	}
	firstTarget, err := os.Readlink(mtlsLatestSymlink)
	if err != nil {
		t.Fatalf("failed to read %s after first init: %v", mtlsLatestSymlink, err)
	}

	// Staging directory names have a resolution of one second, so make sure the restart gets a distinct directory.
	time.Sleep(1100 * time.Millisecond)

	// Simulate a container restart that preserves mtlsBaseDirectory.
	if err := InitMTLSDirectory(caBundle); err != nil {
		t.Fatalf("InitMTLSDirectory failed with existing %s: %v", mtlsLatestSymlink, err)
	}
	secondTarget, err := os.Readlink(mtlsLatestSymlink)
	if err != nil {
		t.Fatalf("failed to read %s after second init: %v", mtlsLatestSymlink, err)
	}
	if secondTarget == firstTarget {
		t.Errorf("expected %s to point to a new staging directory, still points to %s", mtlsLatestSymlink, firstTarget)
	}

	for _, name := range []string{CRLFilename, CABundleFilename} {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("expected %s to exist: %v", name, err)
		}
	}
	if _, err := os.Lstat(mtlsNextSymlink); !os.IsNotExist(err) {
		t.Errorf("expected %s to not exist, got err=%v", mtlsNextSymlink, err)
	}
}
