package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// macAppBundleRoot reports whether exe is the inner Mach-O of a macOS .app
// bundle (…/Name.app/Contents/MacOS/binary) and, if so, returns the bundle root
// (…/Name.app). This is pure path logic: on other platforms a real executable
// path never has this shape, so callers fall through to the plain in-place
// binary replacement.
func macAppBundleRoot(exe string) (root string, ok bool) {
	macOS := filepath.Dir(exe)      // …/Name.app/Contents/MacOS
	contents := filepath.Dir(macOS) // …/Name.app/Contents
	root = filepath.Dir(contents)   // …/Name.app
	if filepath.Base(macOS) == "MacOS" && filepath.Base(contents) == "Contents" && strings.HasSuffix(root, ".app") {
		return root, true
	}
	return "", false
}

// isAppTranslocated reports whether bundleRoot sits inside macOS Gatekeeper's
// read-only App Translocation mount (quarantined app launched in-place without
// moving it in Finder). Auto-update cannot write next to a translocated bundle.
func isAppTranslocated(bundleRoot string) bool {
	return strings.Contains(filepath.ToSlash(bundleRoot), "/AppTranslocation/")
}

// replaceMacAppBundle swaps the running .app bundle at bundleRoot with the one
// packaged in the (already SHA-256-verified) archive. Replacing the whole bundle
// rather than just the inner executable keeps the Mach-O, Info.plist and code
// signature consistent, so a signed/notarized bundle stays launchable after the
// update. The new bundle is staged as a sibling of the old one (same filesystem)
// so the final swap is an atomic rename.
func replaceMacAppBundle(archive []byte, bundleRoot, exeName string) error {
	if isAppTranslocated(bundleRoot) {
		return errors.New("selfupdate: 앱이 macOS 격리(읽기 전용) 경로에서 실행 중이라 자동 업데이트할 수 없어요. psdns.app 을 응용 프로그램 폴더 등으로 옮긴 뒤 다시 실행하거나 릴리즈 페이지에서 직접 받아 주세요")
	}
	parent := filepath.Dir(bundleRoot)
	staging, err := os.MkdirTemp(parent, ".psdns-update-*")
	if err != nil {
		return wrapBundleWriteErr("임시 폴더를 만들지 못했어요", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	newBundle := filepath.Join(staging, "bundle.app")
	if err := extractAppBundleTarGz(archive, newBundle, exeName); err != nil {
		return err
	}
	return swapDir(bundleRoot, newBundle)
}

func wrapBundleWriteErr(action string, err error) error {
	if isReadOnlyFS(err) {
		return errors.New("selfupdate: 앱이 읽기 전용 위치에 있어 자동 업데이트할 수 없어요. psdns.app 을 쓰기 가능한 폴더(예: 응용 프로그램)로 옮긴 뒤 다시 시도하거나 릴리즈 페이지에서 직접 받아 주세요")
	}
	if errors.Is(err, os.ErrPermission) {
		return errors.New("selfupdate: 앱 폴더에 쓰기 권한이 없어 자동 업데이트할 수 없어요. 쓰기 가능한 폴더로 옮기거나 릴리즈 페이지에서 직접 받아 주세요")
	}
	return fmt.Errorf("selfupdate: %s: %w", action, err)
}

// extractAppBundleTarGz extracts the *.app subtree from a tar.gz archive into
// dest, so dest becomes the new bundle root (dest/Contents/…). Release archives
// wrap their contents in a top-level folder (psdns_<ver>_darwin_<arch>/psdns.app/…),
// while flat archives start directly with psdns.app/… — both are accepted.
// Entries outside the matched .app (e.g. the sibling CLI binary) are ignored.
// Paths and symlinks are checked to stay within dest (zip-slip guard), file
// modes are preserved, and when exeName is non-empty the extracted bundle must
// contain Contents/MacOS/<exeName> as a regular file before replacing the app.
func extractAppBundleTarGz(data []byte, dest, exeName string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	found := false
	var bundlePrefix string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		prefix, rel, ok := insideAppBundle(h.Name)
		if !ok {
			continue
		}
		if bundlePrefix == "" {
			bundlePrefix = prefix
		} else if prefix != bundlePrefix {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if !withinDir(dest, target) {
			return fmt.Errorf("selfupdate: 아카이브에 비정상 경로가 있어요: %q", h.Name)
		}
		found = true
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := writeBundleFile(tr, target, h.FileInfo().Mode()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if !safeSymlinkTarget(dest, target, h.Linkname) {
				return fmt.Errorf("selfupdate: 아카이브에 비정상 심볼릭 링크가 있어요: %q -> %q", h.Name, h.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(h.Linkname, target); err != nil {
				return err
			}
		default:
			// Skip anything else (fifos, devices): an .app never contains them.
		}
	}
	if !found {
		return ErrBinaryNotFound
	}
	if exeName != "" {
		exePath := filepath.Join(dest, "Contents", "MacOS", exeName)
		fi, err := os.Stat(exePath)
		if err != nil || !fi.Mode().IsRegular() {
			return ErrBinaryNotFound
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm()&0o100 == 0 {
			if err := os.Chmod(exePath, fi.Mode().Perm()|0o755); err != nil {
				return err
			}
		}
	}
	return nil
}

// insideAppBundle finds the first *.app directory segment in a tar entry path
// and returns (bundlePrefix, relPath, true) — supporting both the release
// archive layout ("psdns_v0.10.0_darwin_arm64/psdns.app/Contents/MacOS/psdns-gui"
// → "psdns_v0.10.0_darwin_arm64/psdns.app", "Contents/MacOS/psdns-gui") and a
// flat bundle archive ("psdns.app/Contents/MacOS/psdns-gui" → "psdns.app",
// "Contents/MacOS/psdns-gui").
//
// Entries outside any .app bundle, bare .app directory entries without a
// subpath, AppleDouble metadata ("._*"), absolute paths, and parent-traversal
// paths return ("", "", false).
func insideAppBundle(name string) (prefix, rel string, ok bool) {
	if name == "" || strings.HasPrefix(name, "/") {
		return "", "", false
	}
	clean := strings.TrimPrefix(path.Clean(name), "./")
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", "", false
	}
	parts := strings.Split(clean, "/")
	for i, part := range parts {
		if len(part) <= len(".app") || !strings.HasSuffix(part, ".app") || strings.HasPrefix(part, "._") {
			continue
		}
		if i+1 >= len(parts) {
			return "", "", false
		}
		return strings.Join(parts[:i+1], "/"), strings.Join(parts[i+1:], "/"), true
	}
	return "", "", false
}

// safeSymlinkTarget reports whether a symlink placed at target pointing to
// linkname stays within dest (rejecting absolute links and ".." escapes).
func safeSymlinkTarget(dest, target, linkname string) bool {
	if linkname == "" || filepath.IsAbs(linkname) || strings.HasPrefix(linkname, "/") {
		return false
	}
	resolved := filepath.Join(filepath.Dir(target), filepath.FromSlash(linkname))
	return withinDir(dest, resolved)
}

// withinDir reports whether target lies inside dir (not equal to, and not
// escaping via "..").
func withinDir(dir, target string) bool {
	rel, err := filepath.Rel(dir, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func writeBundleFile(r io.Reader, target string, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode.Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(f, io.LimitReader(r, maxDownload))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// swapDir atomically replaces the directory oldPath with newPath (both must be
// on the same filesystem). The old directory is moved aside first so a failure
// to move the new one into place can be rolled back; the moved-aside copy is
// removed only once the swap succeeds.
func swapDir(oldPath, newPath string) error {
	backup := oldPath + ".psdns-old"
	_ = os.RemoveAll(backup)
	if err := os.Rename(oldPath, backup); err != nil {
		return wrapBundleWriteErr("기존 앱을 옮기지 못했어요", err)
	}
	if err := os.Rename(newPath, oldPath); err != nil {
		_ = os.Rename(backup, oldPath) // roll back
		return wrapBundleWriteErr("새 앱을 설치하지 못했어요", err)
	}
	_ = os.RemoveAll(backup)
	return nil
}
