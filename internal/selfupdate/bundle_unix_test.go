//go:build unix

package selfupdate

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestWrapBundleWriteErrEROFS(t *testing.T) {
	err := wrapBundleWriteErr("테스트", syscall.EROFS)
	if !strings.Contains(err.Error(), "읽기 전용") {
		t.Fatalf("EROFS = %v; want read-only guidance", err)
	}
}

func TestExtractAppBundleTarGzPreservesSafeSymlink(t *testing.T) {
	archive := makeTarGz(t, []tarEntry{
		{name: "psdns_v0.10.1_darwin_arm64/psdns.app/Contents/MacOS/psdns-gui", body: "bin", mode: 0o644}, // missing +x bit: must be restored
		{name: "psdns_v0.10.1_darwin_arm64/psdns.app/Contents/Resources/real.txt", body: "ok"},
		{name: "psdns_v0.10.1_darwin_arm64/psdns.app/Contents/Resources/alias.txt", link: "real.txt"},
	})

	dest := filepath.Join(t.TempDir(), "out.app")
	if err := extractAppBundleTarGz(archive, dest, "psdns-gui"); err != nil {
		t.Fatalf("extract: %v", err)
	}

	fi, err := os.Stat(filepath.Join(dest, "Contents", "MacOS", "psdns-gui"))
	if err != nil {
		t.Fatalf("stat exe: %v", err)
	}
	if fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("executable bit must be restored, got %v", fi.Mode())
	}

	gotLink, err := os.Readlink(filepath.Join(dest, "Contents", "Resources", "alias.txt"))
	if err != nil || gotLink != "real.txt" {
		t.Fatalf("symlink = %q, err %v; want real.txt", gotLink, err)
	}
}
