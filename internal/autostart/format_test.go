package autostart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsAppTranslocated(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/Applications/psdns.app/Contents/MacOS/psdns-gui", false},
		{"/private/var/folders/xx/yy/T/AppTranslocation/1234-ABCD/d/psdns.app/Contents/MacOS/psdns-gui", true},
		{"/Users/vitus/Downloads/psdns.app/Contents/MacOS/psdns-gui", false},
	}
	for _, tc := range cases {
		if got := IsAppTranslocated(tc.path); got != tc.want {
			t.Errorf("IsAppTranslocated(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestIsGoBuildTemp(t *testing.T) {
	if !isGoBuildTemp("/var/folders/ab/cd/T/go-build12345/b001/exe/psdns-gui") {
		t.Fatal("expected go-build path to be detected")
	}
	if isGoBuildTemp("/Applications/psdns.app/Contents/MacOS/psdns-gui") {
		t.Fatal("real app path must not be flagged as go-build temp")
	}
}

func TestPathsEqualForOS(t *testing.T) {
	if !pathsEqualForOS(`C:\Apps\psdns-gui.exe`, `c:\apps\psdns-gui.exe`, "windows") {
		t.Error("Windows path comparison must be case-insensitive")
	}
	if pathsEqualForOS("/Applications/psdns", "/applications/psdns", "darwin") {
		t.Error("non-Windows path comparison must stay case-sensitive")
	}
	if pathsEqualForOS("", "/a", "linux") || pathsEqualForOS("/a", "", "linux") {
		t.Error("empty paths must never compare equal")
	}
}

func TestDarwinPlistRoundTripAndSecurity(t *testing.T) {
	const label = "io.github.vitus9988.psdns"
	exe := `/Applications/내 앱 & "테스트" <1>/psdns.app/Contents/MacOS/psdns-gui`
	data, err := renderDarwinPlist(label, exe)
	if err != nil {
		t.Fatalf("renderDarwinPlist: %v", err)
	}
	s := string(data)
	for _, want := range []string{
		"<key>RunAtLoad</key>",
		"<key>AbandonProcessGroup</key>",
		"<key>LimitLoadToSessionType</key>",
		"<string>Aqua</string>",
		"<key>AssociatedBundleIdentifiers</key>",
		"<string>--autostart</string>",
		"&amp;",
		"&lt;1&gt;",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("plist missing %q:\n%s", want, s)
		}
	}

	gotExe, ok := parseDarwinPlistExec(data)
	if !ok || gotExe != exe {
		t.Fatalf("parseDarwinPlistExec = (%q, %v), want (%q, true)", gotExe, ok, exe)
	}

	// Control characters or empty fields must be rejected.
	if _, err := renderDarwinPlist("", exe); err == nil {
		t.Error("empty label must fail")
	}
	if _, err := renderDarwinPlist(label, "/bad\npath"); err == nil {
		t.Error("newline in exePath must fail")
	}

	// Malformed or missing ProgramArguments must return ok=false.
	for _, bad := range []string{
		"",
		"<plist><dict><key>Label</key><string>x</string></dict></plist>",
		"<plist><dict><key>ProgramArguments</key><string>not-an-array</string></dict></plist>",
		"<plist><dict><key>ProgramArguments</key><array></array></dict></plist>",
		"<plist><dict><key>ProgramArguments</key><array><string>   </string></array></dict></plist>",
		"<plist><broken",
	} {
		if got, ok := parseDarwinPlistExec([]byte(bad)); ok || got != "" {
			t.Errorf("parseDarwinPlistExec(%q) = (%q, %v), want (\"\", false)", bad, got, ok)
		}
	}
}

func TestParseLaunchctlDisabled(t *testing.T) {
	sample := `disabled services = {
		"com.apple.Siri.agent" => disabled
		"io.github.vitus9988.psdns" => disabled
		"com.example.enabled" => enabled
		"com.example.old-true" => true
		"com.example.old-false" => false
		malformed line without arrow
	}`
	cases := []struct {
		label        string
		wantDisabled bool
		wantFound    bool
	}{
		{"io.github.vitus9988.psdns", true, true},
		{"com.example.enabled", false, true},
		{"com.example.old-true", true, true},
		{"com.example.old-false", false, true},
		{"com.example.missing", false, false},
	}
	for _, tc := range cases {
		dis, found := parseLaunchctlDisabled([]byte(sample), tc.label)
		if dis != tc.wantDisabled || found != tc.wantFound {
			t.Errorf("parseLaunchctlDisabled(%q) = (%v, %v), want (%v, %v)",
				tc.label, dis, found, tc.wantDisabled, tc.wantFound)
		}
	}
}

func TestWindowsRunFormattingAndParsing(t *testing.T) {
	exe := `C:\Users\Min Seong\Apps\psdns-gui.exe`
	val, err := formatWindowsRunValue(exe)
	if err != nil {
		t.Fatalf("formatWindowsRunValue: %v", err)
	}
	if want := `"C:\Users\Min Seong\Apps\psdns-gui.exe" --autostart`; val != want {
		t.Fatalf("val = %q, want %q", val, want)
	}
	if got := parseWindowsRunExec(val); got != exe {
		t.Fatalf("parseWindowsRunExec(%q) = %q, want %q", val, got, exe)
	}
	if got := parseWindowsRunExec(`C:\psdns-gui.exe --autostart`); got != `C:\psdns-gui.exe` {
		t.Fatalf("unquoted parseWindowsRunExec = %q", got)
	}
	if got := parseWindowsRunExec(`"unterminated`); got != "" {
		t.Fatalf("unterminated quote must return empty, got %q", got)
	}
	if got := parseWindowsRunExec("   "); got != "" {
		t.Fatalf("blank value must return empty, got %q", got)
	}
	if _, err := formatWindowsRunValue(`C:\bad"quote.exe`); err == nil {
		t.Error("quote in Windows exe path must be rejected")
	}
	if _, err := formatWindowsRunValue(""); err == nil {
		t.Error("empty Windows exe path must be rejected")
	}
}

func TestWindowsStartupApprovedDisabled(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"empty", nil, false},
		{"enabled 0x02", []byte{0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, false},
		{"enabled 0x06", []byte{0x06, 0, 0, 0}, false},
		{"disabled 0x03", []byte{0x03, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, true},
		{"disabled 0x05", []byte{0x05, 0, 0, 0}, true},
	}
	for _, tc := range cases {
		if got := isWindowsStartupApprovedDisabled(tc.data); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLinuxDesktopRoundTripAndFlags(t *testing.T) {
	exe := `/home/user/my app/$dir/100% "safe"\psdns-gui`
	data, err := renderLinuxDesktop(exe)
	if err != nil {
		t.Fatalf("renderLinuxDesktop: %v", err)
	}
	gotExe, enabled := parseLinuxDesktop(data)
	if !enabled || gotExe != exe {
		t.Fatalf("parseLinuxDesktop = (%q, %v), want (%q, true)", gotExe, enabled, exe)
	}

	// Hidden=true marks entry disabled even though Exec is present.
	hiddenEntry := []byte("[Desktop Entry]\nExec=/usr/bin/psdns-gui --autostart\nHidden=true\n")
	if e, on := parseLinuxDesktop(hiddenEntry); e != "/usr/bin/psdns-gui" || on {
		t.Fatalf("Hidden=true: got (%q, %v), want (/usr/bin/psdns-gui, false)", e, on)
	}

	// X-GNOME-Autostart-enabled=false marks entry disabled.
	gnomeOff := []byte("# comment\n[Other]\nExec=/ignore\n[Desktop Entry]\nExec=/opt/100%%app/psdns-gui --autostart\nX-GNOME-Autostart-enabled=false\n")
	if e, on := parseLinuxDesktop(gnomeOff); e != "/opt/100%app/psdns-gui" || on {
		t.Fatalf("gnomeOff: got (%q, %v), want (/opt/100%%app/psdns-gui, false)", e, on)
	}

	// Unterminated quote yields empty/disabled.
	if e, on := parseLinuxDesktop([]byte("[Desktop Entry]\nExec=\"/unterminated\n")); e != "" || on {
		t.Fatalf("unterminated quote: got (%q, %v), want (\"\", false)", e, on)
	}
	if _, err := renderLinuxDesktop(""); err == nil {
		t.Error("empty exe path must fail")
	}
	if _, err := renderLinuxDesktop("/bad\nexe"); err == nil {
		t.Error("control char in exe path must fail")
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nested", "test.plist")
	if err := writeFileAtomic(target, []byte("hello"), 0o644); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "hello" {
		t.Fatalf("ReadFile = (%q, %v), want (\"hello\", nil)", got, err)
	}
	if err := writeFileAtomic(target, []byte("updated"), 0o644); err != nil {
		t.Fatalf("writeFileAtomic overwrite: %v", err)
	}
	got, err = os.ReadFile(target)
	if err != nil || string(got) != "updated" {
		t.Fatalf("ReadFile after overwrite = (%q, %v), want (\"updated\", nil)", got, err)
	}
}
