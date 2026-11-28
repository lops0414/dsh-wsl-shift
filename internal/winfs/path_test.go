package winfs

import (
	"strings"
	"testing"

	"github.com/xiaoy/dsh-wsl-shift/internal/proto"
)

func TestValidateDrive(t *testing.T) {
	cases := map[string]byte{"c": 'C', "C": 'C', "d": 'D'}
	for in, want := range cases {
		got, err := ValidateDrive(in)
		if err != nil || got != want {
			t.Fatalf("ValidateDrive(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "CC", "1", ":", "\\", "中"} {
		if _, err := ValidateDrive(bad); err == nil {
			t.Fatalf("ValidateDrive(%q) should fail", bad)
		}
	}
}

func TestValidateSlashPath(t *testing.T) {
	ok := []string{"/", "/Users/foo", "/a/b/c", "/中文/目录", "/a-b_c.d", "/x y"}
	for _, p := range ok {
		if err := ValidateSlashPath(p); err != nil {
			t.Fatalf("ValidateSlashPath(%q) = %v", p, err)
		}
	}
	bad := []string{
		"", "relative", "/..", "/a/../b", "/a/./b", "/a//b",
		"/a\\b", "/a:b", "/a*", "/a?", "/a|b", "/a\x00b", "/a/..", "//",
	}
	for _, p := range bad {
		if err := ValidateSlashPath(p); err == nil {
			t.Fatalf("ValidateSlashPath(%q) should fail", p)
		}
	}
}

func TestWindowsPath(t *testing.T) {
	cases := []struct {
		drive    byte
		in, want string
	}{
		{'C', "/", `\\?\C:\`},
		{'D', "/Users/foo/proj", `\\?\D:\Users\foo\proj`},
		{'E', "/a/b/", `\\?\E:\a\b`},
	}
	for _, c := range cases {
		got, err := WindowsPath(c.drive, c.in)
		if err != nil {
			t.Fatalf("WindowsPath(%q,%q): %v", c.drive, c.in, err)
		}
		if got != c.want {
			t.Fatalf("WindowsPath(%q,%q) = %q want %q", c.drive, c.in, got, c.want)
		}
	}
	if _, err := WindowsPath('C', "/../etc"); err == nil {
		t.Fatal("escape should fail")
	}
}

func TestInoStableAndCaseInsensitive(t *testing.T) {
	a := Ino('D', "/Users/Foo/a.txt")
	b := Ino('d', "/users/foo/A.TXT")
	if a != b {
		t.Fatalf("ino should be case-insensitive: %x vs %x", a, b)
	}
	if a == Ino('C', "/Users/Foo/a.txt") {
		t.Fatal("different drives must differ")
	}
	if a == Ino('D', "/Users/Foo/b.txt") {
		t.Fatal("different paths must differ")
	}
}

func TestModeMapping(t *testing.T) {
	if m := ModeFromAttrs(AttrDirectory, "x"); !proto.IsDirMode(m) {
		t.Fatalf("dir mode = %o", m)
	}
	if m := ModeFromAttrs(0, "main.go"); m&0o777 != 0o644 {
		t.Fatalf("file mode = %o", m)
	}
	if m := ModeFromAttrs(0, "run.sh"); m&0o777 != 0o755 {
		t.Fatalf("script mode = %o", m)
	}
	if m := ModeFromAttrs(AttrReadOnly, "main.go"); m&0o222 != 0 {
		t.Fatalf("readonly mode = %o", m)
	}
	if m := ModeFromFileInfo(false, true, "link", false); !proto.IsLinkMode(m) {
		t.Fatalf("link mode = %o", m)
	}
}

func TestParentSlashPath(t *testing.T) {
	cases := map[string]string{
		"/":      "/",
		"/a":     "/",
		"/a/b":   "/a",
		"/a/b/c": "/a/b",
	}
	for in, want := range cases {
		if got := ParentSlashPath(in); got != want {
			t.Fatalf("ParentSlashPath(%q) = %q want %q", in, got, want)
		}
	}
}

func TestExecutableNames(t *testing.T) {
	for _, n := range []string{"a.exe", "B.CMD", "x.ps1", "run.sh"} {
		if !IsExecutableName(n) {
			t.Fatalf("%q should be executable", n)
		}
	}
	for _, n := range []string{"a.txt", "Makefile", "a.exe.bak", "go.mod"} {
		if IsExecutableName(n) {
			t.Fatalf("%q should not be executable", n)
		}
	}
}

func TestNoDrivePrefixLeak(t *testing.T) {
	if _, err := WindowsPath('C', "/C:/Windows"); err == nil {
		t.Fatal("colon inside path must be rejected")
	}
	if strings.Contains(`\\?\C:\a`, "//") {
		t.Fatal("sanity")
	}
}
