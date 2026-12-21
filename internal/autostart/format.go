package autostart

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// IsAppTranslocated reports whether exePath lies inside macOS Gatekeeper's
// randomized read-only App Translocation mount, which disappears on reboot.
func IsAppTranslocated(exePath string) bool {
	return strings.Contains(filepath.ToSlash(exePath), "/AppTranslocation/")
}

// isGoBuildTemp reports whether exePath looks like an ephemeral `go run` or
// `go test` build artifact so Sync never clobbers a real installed login item.
func isGoBuildTemp(exePath string) bool {
	return strings.Contains(filepath.ToSlash(exePath), "/go-build")
}

func pathsEqualForOS(a, b, goos string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if goos == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// ---- macOS LaunchAgent plist helpers ---------------------------------------

// renderDarwinPlist builds the LaunchAgent XML property list for label and
// exePath. All dynamic values are XML-escaped via encoding/xml.
//
// AbandonProcessGroup=true is mandatory: when a LaunchAgent-started psdns-gui
// self-updates and spawns its relaunch helper child before exiting, launchd
// would otherwise SIGKILL the child process group on parent exit.
func renderDarwinPlist(label, exePath string) ([]byte, error) {
	if label == "" || exePath == "" || containsControlChar(label) || containsControlChar(exePath) {
		return nil, errors.New("잘못된 자동 실행 경로예요")
	}
	esc := func(s string) string {
		var buf bytes.Buffer
		_ = xml.EscapeText(&buf, []byte(s))
		return buf.String()
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	b.WriteString("  <key>Label</key>\n")
	b.WriteString("  <string>" + esc(label) + "</string>\n")
	b.WriteString("  <key>ProgramArguments</key>\n")
	b.WriteString("  <array>\n")
	b.WriteString("    <string>" + esc(exePath) + "</string>\n")
	b.WriteString("    <string>" + esc(LaunchFlag) + "</string>\n")
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n")
	b.WriteString("  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n")
	b.WriteString("  <false/>\n")
	b.WriteString("  <key>ProcessType</key>\n")
	b.WriteString("  <string>Interactive</string>\n")
	b.WriteString("  <key>LimitLoadToSessionType</key>\n")
	b.WriteString("  <string>Aqua</string>\n")
	b.WriteString("  <key>AbandonProcessGroup</key>\n")
	b.WriteString("  <true/>\n")
	b.WriteString("  <key>AssociatedBundleIdentifiers</key>\n")
	b.WriteString("  <array>\n")
	b.WriteString("    <string>" + esc(label) + "</string>\n")
	b.WriteString("  </array>\n")
	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return []byte(b.String()), nil
}

// parseDarwinPlistExec extracts ProgramArguments[0] from a LaunchAgent plist.
func parseDarwinPlistExec(data []byte) (string, bool) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var (
		expectProgramArgs bool
		inProgramArgs     bool
		inKey             bool
		inString          bool
		curText           strings.Builder
	)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "key":
				inKey = true
				curText.Reset()
			case "array":
				if expectProgramArgs {
					inProgramArgs = true
					expectProgramArgs = false
				}
			case "string":
				if inProgramArgs {
					inString = true
					curText.Reset()
				}
			default:
				// Another value type immediately after ProgramArguments key resets it.
				if expectProgramArgs {
					expectProgramArgs = false
				}
			}
		case xml.CharData:
			if inKey || inString {
				curText.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "key":
				inKey = false
				expectProgramArgs = strings.TrimSpace(curText.String()) == "ProgramArguments"
			case "string":
				if inString {
					if exe := strings.TrimSpace(curText.String()); exe != "" {
						return exe, true
					}
					return "", false
				}
			case "array":
				if inProgramArgs {
					return "", false
				}
			}
		}
	}
	return "", false
}

// parseLaunchctlDisabled inspects `launchctl print-disabled gui/<uid>` output
// for label. macOS 13+ prints `"label" => disabled` / `enabled`; older macOS
// printed `true` (disabled) / `false` (enabled).
func parseLaunchctlDisabled(out []byte, label string) (disabled bool, found bool) {
	wantKey := `"` + label + `"`
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, ok := strings.Cut(line, "=>")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) != wantKey {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "disabled", "true":
			return true, true
		case "enabled", "false":
			return false, true
		}
	}
	return false, false
}

// ---- Windows Registry Run / StartupApproved helpers ------------------------

// formatWindowsRunValue quotes exePath and appends LaunchFlag for HKCU\...\Run.
func formatWindowsRunValue(exePath string) (string, error) {
	if exePath == "" || strings.ContainsAny(exePath, "\"\r\n\x00") {
		return "", errors.New("잘못된 자동 실행 경로예요")
	}
	return fmt.Sprintf(`"%s" %s`, exePath, LaunchFlag), nil
}

// parseWindowsRunExec extracts the executable path from a Windows Run command
// string, supporting both quoted (`"C:\path\psdns-gui.exe" --autostart`) and
// unquoted (`C:\psdns-gui.exe --autostart`) values.
func parseWindowsRunExec(val string) string {
	s := strings.TrimSpace(val)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, `"`) {
		s = s[1:]
		exe, _, ok := strings.Cut(s, `"`)
		if !ok {
			return ""
		}
		return strings.TrimSpace(exe)
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// isWindowsStartupApprovedDisabled reports whether a StartupApproved\Run binary
// record marks the startup item as disabled in Windows Task Manager / Settings.
// Per Windows convention, an odd first byte (e.g. 0x03, 0x05) is disabled and
// an even first byte (e.g. 0x02, 0x06) is enabled.
func isWindowsStartupApprovedDisabled(data []byte) bool {
	return len(data) > 0 && (data[0]&1) == 1
}

// ---- Linux XDG Desktop Autostart helpers -----------------------------------

// escapeDesktopExecArg quotes and escapes a single Exec argument according to
// the Freedesktop Desktop Entry Specification.
func escapeDesktopExecArg(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\', '"', '`', '$':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '%':
			b.WriteString("%%")
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// renderLinuxDesktop builds an XDG autostart .desktop entry for exePath.
func renderLinuxDesktop(exePath string) ([]byte, error) {
	if exePath == "" || containsControlChar(exePath) {
		return nil, errors.New("잘못된 자동 실행 경로예요")
	}
	var b strings.Builder
	b.WriteString("[Desktop Entry]\n")
	b.WriteString("Type=Application\n")
	b.WriteString("Version=1.0\n")
	b.WriteString("Name=psdns\n")
	b.WriteString("Comment=개인용 DNS/SNI 차단 우회 도구\n")
	b.WriteString("Exec=" + escapeDesktopExecArg(exePath) + " " + LaunchFlag + "\n")
	b.WriteString("Terminal=false\n")
	b.WriteString("X-GNOME-Autostart-enabled=true\n")
	return []byte(b.String()), nil
}

// parseLinuxDesktop extracts the first executable argument and active state
// from an XDG autostart .desktop file.
func parseLinuxDesktop(data []byte) (exe string, enabled bool) {
	inEntry := false
	hidden := false
	gnomeDisabled := false

	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inEntry = line == "[Desktop Entry]"
			continue
		}
		if !inEntry {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch key {
		case "Exec":
			exe = parseDesktopExecFirstArg(val)
		case "Hidden":
			if strings.EqualFold(val, "true") {
				hidden = true
			}
		case "X-GNOME-Autostart-enabled":
			if strings.EqualFold(val, "false") {
				gnomeDisabled = true
			}
		}
	}
	return exe, exe != "" && !hidden && !gnomeDisabled
}

func parseDesktopExecFirstArg(val string) string {
	s := strings.TrimSpace(val)
	if s == "" {
		return ""
	}
	var b strings.Builder
	if s[0] == '"' {
		for i := 1; i < len(s); i++ {
			c := s[i]
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				continue
			}
			if c == '%' && i+1 < len(s) && s[i+1] == '%' {
				i++
				b.WriteByte('%')
				continue
			}
			if c == '"' {
				return b.String()
			}
			b.WriteByte(c)
		}
		return "" // unterminated quote
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' {
			break
		}
		if c == '%' && i+1 < len(s) && s[i+1] == '%' {
			i++
			b.WriteByte('%')
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func containsControlChar(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

// writeFileAtomic creates parent directories and atomically replaces path via a
// temp file in the same directory so a crash or concurrent reader never sees a
// truncated plist or .desktop file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".psdns-autostart-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
