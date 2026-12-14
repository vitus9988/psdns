package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	minio "github.com/minio/selfupdate"
)

func TestMacAppBundleRoot(t *testing.T) {
	// filepath.Dir rebuilds the path with the OS separator, so on Windows the
	// returned root uses backslashes — normalize the expectation the same way.
	want := filepath.FromSlash("/Applications/psdns.app")
	root, ok := macAppBundleRoot("/Applications/psdns.app/Contents/MacOS/psdns-gui")
	if !ok || root != want {
		t.Fatalf("macAppBundleRoot = %q,%v; want %q,true", root, ok, want)
	}
	for _, p := range []string{
		"/usr/local/bin/psdns",              // bare CLI binary
		"/Applications/psdns.app/psdns-gui", // missing Contents/MacOS
		"/home/u/notanapp/Contents/MacOS/x", // parent dir is not *.app
	} {
		if r, ok := macAppBundleRoot(p); ok {
			t.Fatalf("macAppBundleRoot(%q) = %q,true; want _,false", p, r)
		}
	}
}

func TestInsideAppBundle(t *testing.T) {
	cases := []struct {
		name       string
		wantPrefix string
		wantRel    string
		wantOK     bool
	}{
		{
			name:       "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/MacOS/psdns-gui",
			wantPrefix: "psdns_v0.10.0_darwin_arm64/psdns.app",
			wantRel:    "Contents/MacOS/psdns-gui",
			wantOK:     true,
		},
		{
			name:       "./psdns_v0.10.0_darwin_arm64/psdns.app/Contents/Info.plist",
			wantPrefix: "psdns_v0.10.0_darwin_arm64/psdns.app",
			wantRel:    "Contents/Info.plist",
			wantOK:     true,
		},
		{
			name:       "psdns.app/Contents/MacOS/psdns-gui",
			wantPrefix: "psdns.app",
			wantRel:    "Contents/MacOS/psdns-gui",
			wantOK:     true,
		},
		{
			name:       "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/Helpers/sub.app/Contents/MacOS/sub",
			wantPrefix: "psdns_v0.10.0_darwin_arm64/psdns.app",
			wantRel:    "Contents/Helpers/sub.app/Contents/MacOS/sub",
			wantOK:     true,
		},
		{name: "psdns_v0.10.0_darwin_arm64/", wantOK: false},
		{name: "psdns_v0.10.0_darwin_arm64/psdns", wantOK: false},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/", wantOK: false},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app", wantOK: false},
		{name: "psdns_v0.10.0_darwin_arm64/._psdns.app", wantOK: false},
		{name: "psdns_v0.10.0_darwin_arm64/._psdns.app/Contents/x", wantOK: false},
		{name: "psdns_v0.10.0_darwin_arm64/.app/Contents/x", wantOK: false},
		{name: "/psdns.app/Contents/MacOS/psdns-gui", wantOK: false},
		{name: "../psdns.app/Contents/MacOS/psdns-gui", wantOK: false},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/../../evil", wantOK: false},
		{name: "", wantOK: false},
	}
	for _, tc := range cases {
		prefix, rel, ok := insideAppBundle(tc.name)
		if ok != tc.wantOK || prefix != tc.wantPrefix || rel != tc.wantRel {
			t.Errorf("insideAppBundle(%q) = (%q, %q, %v); want (%q, %q, %v)",
				tc.name, prefix, rel, ok, tc.wantPrefix, tc.wantRel, tc.wantOK)
		}
	}
}

type tarEntry struct {
	name string
	body string
	mode int64  // 0 -> 0o644 (or 0o755 for dir)
	dir  bool   // true -> tar.TypeDir
	link string // non-empty -> a symlink to this target
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if e.dir {
			mode := e.mode
			if mode == 0 {
				mode = 0o755
			}
			if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeDir, Mode: mode}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if e.link != "" {
			if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeSymlink, Linkname: e.link, Mode: 0o777}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(e.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func mustWriteDir(t *testing.T, dir, file, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestExtractAppBundleTarGzReleaseLayout mirrors the exact archive structure
// built by scripts/build-release.sh (top-level psdns_<ver>_darwin_<arch>/ dir
// wrapping psdns, README, LICENSE, and psdns.app/) and verifies only the first
// bundle subtree is extracted with executable bits and _CodeSignature intact.
func TestExtractAppBundleTarGzReleaseLayout(t *testing.T) {
	archive := makeTarGz(t, []tarEntry{
		{name: "psdns_v0.10.0_darwin_arm64/", dir: true},
		{name: "psdns_v0.10.0_darwin_arm64/psdns", body: "cli", mode: 0o755},
		{name: "psdns_v0.10.0_darwin_arm64/README.md", body: "readme"},
		{name: "psdns_v0.10.0_darwin_arm64/LICENSE", body: "mit"},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/", dir: true},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/", dir: true},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/_CodeSignature/", dir: true},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/MacOS/", dir: true},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/Resources/", dir: true},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/Info.plist", body: "<plist/>"},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/Resources/iconfile.icns", body: "icon"},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/MacOS/psdns-gui", body: "gui-bin", mode: 0o755},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/_CodeSignature/CodeResources", body: "sig"},
		// Unrelated second bundle in the same archive must not bleed into dest.
		{name: "psdns_v0.10.0_darwin_arm64/other.app/Contents/Info.plist", body: "other"},
	})

	dest := filepath.Join(t.TempDir(), "out.app")
	if err := extractAppBundleTarGz(archive, dest, "psdns-gui"); err != nil {
		t.Fatalf("extract: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dest, "psdns")); !os.IsNotExist(err) {
		t.Fatal("sibling CLI binary leaked into the bundle")
	}
	binPath := filepath.Join(dest, "Contents", "MacOS", "psdns-gui")
	if b, err := os.ReadFile(binPath); err != nil || string(b) != "gui-bin" {
		t.Fatalf("inner binary = %q, err %v; want gui-bin", b, err)
	}
	if runtime.GOOS != "windows" { // Windows has no executable bit
		if fi, _ := os.Stat(binPath); fi.Mode().Perm()&0o100 == 0 {
			t.Fatalf("inner binary not executable: mode %v", fi.Mode())
		}
	}
	if b, err := os.ReadFile(filepath.Join(dest, "Contents", "Info.plist")); err != nil || string(b) != "<plist/>" {
		t.Fatalf("Info.plist = %q, err %v; want <plist/> (second bundle must not overwrite)", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "Contents", "_CodeSignature", "CodeResources")); err != nil || string(b) != "sig" {
		t.Fatalf("CodeResources = %q, err %v; want sig", b, err)
	}
}

// TestExtractAppBundleTarGz verifies a flat archive (psdns.app at tar root)
// also extracts cleanly and ignores sibling top-level files.
func TestExtractAppBundleTarGz(t *testing.T) {
	archive := makeTarGz(t, []tarEntry{
		{name: "psdns", body: "cli", mode: 0o755}, // sibling CLI — must be ignored
		{name: "psdns.app/Contents/Info.plist", body: "<plist/>"},
		{name: "psdns.app/Contents/MacOS/psdns-gui", body: "gui-bin", mode: 0o755},
		{name: "psdns.app/Contents/Resources/icon.icns", body: "icon"},
	})

	dest := filepath.Join(t.TempDir(), "out.app")
	if err := extractAppBundleTarGz(archive, dest, "psdns-gui"); err != nil {
		t.Fatalf("extract: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dest, "psdns")); !os.IsNotExist(err) {
		t.Fatal("sibling CLI binary leaked into the bundle")
	}
	binPath := filepath.Join(dest, "Contents", "MacOS", "psdns-gui")
	if b, err := os.ReadFile(binPath); err != nil || string(b) != "gui-bin" {
		t.Fatalf("inner binary = %q, err %v; want gui-bin", b, err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(binPath); fi.Mode().Perm()&0o100 == 0 {
			t.Fatalf("inner binary not executable: mode %v", fi.Mode())
		}
	}
	if b, err := os.ReadFile(filepath.Join(dest, "Contents", "Info.plist")); err != nil || string(b) != "<plist/>" {
		t.Fatalf("Info.plist = %q, err %v", b, err)
	}
}

// TestExtractAppBundleTarGzMissingApp verifies an archive with no .app subtree
// (e.g. an ARM CLI-only build) is reported rather than silently producing an
// empty bundle.
func TestExtractAppBundleTarGzMissingApp(t *testing.T) {
	archive := makeTarGz(t, []tarEntry{{name: "psdns_v0.10.0_linux_arm64/psdns", body: "cli", mode: 0o755}})
	dest := filepath.Join(t.TempDir(), "out.app")
	if err := extractAppBundleTarGz(archive, dest, "psdns-gui"); !errors.Is(err, ErrBinaryNotFound) {
		t.Fatalf("want ErrBinaryNotFound, got %v", err)
	}
}

// TestExtractAppBundleTarGzMissingExecutable ensures a partial .app archive
// without Contents/MacOS/<exeName> is rejected before swapDir touches disk.
func TestExtractAppBundleTarGzMissingExecutable(t *testing.T) {
	archive := makeTarGz(t, []tarEntry{
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/Info.plist", body: "<plist/>"},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/MacOS/", dir: true},
	})
	dest := filepath.Join(t.TempDir(), "out.app")
	if err := extractAppBundleTarGz(archive, dest, "psdns-gui"); !errors.Is(err, ErrBinaryNotFound) {
		t.Fatalf("want ErrBinaryNotFound for bundle missing executable, got %v", err)
	}
}

func TestSafeSymlinkTarget(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "bundle.app")
	target := filepath.Join(dest, "Contents", "Frameworks", "Foo.framework", "Versions", "Current")

	if !safeSymlinkTarget(dest, target, "A") {
		t.Fatal("intra-bundle relative symlink must be allowed")
	}
	if !safeSymlinkTarget(dest, target, "../../Resources/icon.icns") {
		t.Fatal("intra-bundle upward relative symlink must be allowed")
	}
	for _, bad := range []string{"", "/etc/passwd", "../../../../../../etc/passwd"} {
		if safeSymlinkTarget(dest, target, bad) {
			t.Fatalf("symlink target %q must be rejected", bad)
		}
	}
}

func TestExtractAppBundleTarGzRejectsEscapingSymlink(t *testing.T) {
	archive := makeTarGz(t, []tarEntry{
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/MacOS/psdns-gui", body: "bin", mode: 0o755},
		{name: "psdns_v0.10.0_darwin_arm64/psdns.app/Contents/Resources/escape", link: "../../../../etc/passwd"},
	})
	dest := filepath.Join(t.TempDir(), "out.app")
	if err := extractAppBundleTarGz(archive, dest, "psdns-gui"); err == nil || !strings.Contains(err.Error(), "심볼릭 링크") {
		t.Fatalf("want symlink-escape error, got %v", err)
	}
}

func TestReplaceMacAppBundleRejectsAppTranslocation(t *testing.T) {
	translocated := "/private/var/folders/xx/yy/T/AppTranslocation/1234-ABCD/d/psdns.app"
	err := replaceMacAppBundle(nil, translocated, "psdns-gui")
	if err == nil || !strings.Contains(err.Error(), "격리") {
		t.Fatalf("want AppTranslocation error, got %v", err)
	}
}

func TestWrapBundleWriteErr(t *testing.T) {
	if err := wrapBundleWriteErr("테스트", os.ErrPermission); !strings.Contains(err.Error(), "쓰기 권한") {
		t.Fatalf("ErrPermission = %v; want permission guidance", err)
	}
	other := errors.New("boom")
	if err := wrapBundleWriteErr("테스트", other); !errors.Is(err, other) {
		t.Fatalf("generic error must stay wrapped, got %v", err)
	}
}

// TestSwapDir verifies the atomic directory swap replaces the old tree and
// leaves no staging or backup behind.
func TestSwapDir(t *testing.T) {
	base := t.TempDir()
	oldDir := filepath.Join(base, "cur")
	newDir := filepath.Join(base, "new")
	mustWriteDir(t, oldDir, "marker", "old")
	mustWriteDir(t, newDir, "marker", "new")

	if err := swapDir(oldDir, newDir); err != nil {
		t.Fatalf("swapDir: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(oldDir, "marker")); err != nil || string(b) != "new" {
		t.Fatalf("after swap marker = %q, err %v; want new", b, err)
	}
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Fatal("staging dir should have been renamed away")
	}
	if _, err := os.Stat(oldDir + ".psdns-old"); !os.IsNotExist(err) {
		t.Fatal("backup should have been removed after a successful swap")
	}
}

func swapExecutable(path string) func() {
	prev := osExecutable
	osExecutable = func() (string, error) { return path, nil }
	return func() { osExecutable = prev }
}

func swapMinio(fn func(io.Reader, minio.Options) error) func() {
	prev := minioApply
	minioApply = fn
	return func() { minioApply = prev }
}

// TestReplaceUpdatesMacAppBundle verifies that when the running executable is
// inside a .app bundle, replace swaps the whole bundle from a real release-style
// archive (with top-level psdns_<ver>_darwin_<arch>/ wrapper dir) and does NOT
// fall back to the in-place inner-binary replacement.
func TestReplaceUpdatesMacAppBundle(t *testing.T) {
	bundleRoot := filepath.Join(t.TempDir(), "psdns.app")
	mustWriteDir(t, filepath.Join(bundleRoot, "Contents", "MacOS"), "psdns-gui", "OLD")
	exe := filepath.Join(bundleRoot, "Contents", "MacOS", "psdns-gui")

	archive := makeTarGz(t, []tarEntry{
		{name: "psdns_v0.10.1_darwin_arm64/", dir: true},
		{name: "psdns_v0.10.1_darwin_arm64/psdns", body: "cli", mode: 0o755},
		{name: "psdns_v0.10.1_darwin_arm64/psdns.app/", dir: true},
		{name: "psdns_v0.10.1_darwin_arm64/psdns.app/Contents/Info.plist", body: "<plist/>"},
		{name: "psdns_v0.10.1_darwin_arm64/psdns.app/Contents/MacOS/psdns-gui", body: "NEW", mode: 0o755},
	})

	defer swapExecutable(exe)()
	minioCalled := false
	defer swapMinio(func(io.Reader, minio.Options) error { minioCalled = true; return nil })()

	c := &Checker{}
	if err := c.replace(archive, "psdns_v0.10.1_darwin_arm64.tar.gz"); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if minioCalled {
		t.Fatal("bundle path must not fall back to the in-place binary replace")
	}
	if b, err := os.ReadFile(exe); err != nil || string(b) != "NEW" {
		t.Fatalf("inner binary after update = %q, err %v; want NEW", b, err)
	}
}

// TestReplaceUsesBinaryPathOutsideBundle verifies the plain in-place binary
// replacement is used when the executable is not inside a .app bundle (the CLI,
// or Linux/Windows).
func TestReplaceUsesBinaryPathOutsideBundle(t *testing.T) {
	c := &Checker{}
	archive := makeTarGz(t, []tarEntry{{name: c.binaryFileName(), body: "BIN", mode: 0o755}})

	defer swapExecutable(filepath.Join(t.TempDir(), "bin", c.binaryFileName()))()
	var got []byte
	defer swapMinio(func(r io.Reader, _ minio.Options) error {
		got, _ = io.ReadAll(r)
		return nil
	})()

	if err := c.replace(archive, "psdns_v1_linux_amd64.tar.gz"); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if string(got) != "BIN" {
		t.Fatalf("in-place replace got %q, want BIN", got)
	}
}
