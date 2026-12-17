//go:build windows

package nodejs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// SDDL fragments. OW keeps the test owner in control so the temp dir can be
// cleaned up; 0x1200a9 is FILE_GENERIC_READ | FILE_GENERIC_EXECUTE.
const (
	ownerFull = "(A;;FA;;;OW)"
	usersRX   = "(A;;0x1200a9;;;BU)"
)

// setProtectedDACL replaces the DACL of a file with the one in sddl, dropping
// inherited entries.
func setProtectedDACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("parse %q: %v", sddl, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("DACL of %q: %v", sddl, err)
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
	if err != nil {
		t.Fatalf("set DACL on %s: %v", path, err)
	}
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLocalServiceCanReadAndExecute(t *testing.T) {
	lsc, err := newLocalServiceContext()
	if err != nil {
		t.Fatal(err)
	}
	defer lsc.Close()

	tests := []struct {
		name  string
		dacl  string
		allow bool
	}{
		{"Users read and execute", "D:P" + ownerFull + usersRX, true},
		{"Users removed", "D:P" + ownerFull + "(A;;FA;;;SY)(A;;FA;;;BA)", false},
		{"LocalService granted directly", "D:P" + ownerFull + "(A;;0x1200a9;;;LS)", true},
		{"SERVICE group", "D:P" + ownerFull + "(A;;0x1200a9;;;SU)", true},
		{"Authenticated Users", "D:P" + ownerFull + "(A;;0x1200a9;;;AU)", true},
		{"Everyone", "D:P" + ownerFull + "(A;;0x1200a9;;;WD)", true},
		{"This Organization", "D:P" + ownerFull + "(A;;0x1200a9;;;S-1-5-15)", true},
		{"LOCAL", "D:P" + ownerFull + "(A;;0x1200a9;;;S-1-2-0)", true},
		{"CONSOLE LOGON", "D:P" + ownerFull + "(A;;0x1200a9;;;S-1-2-1)", true},
		{"Users read without execute", "D:P" + ownerFull + "(A;;FR;;;BU)", false},
		{"Interactive users only", "D:P" + ownerFull + "(A;;0x1200a9;;;IU)", false},
		{"LocalService denied", "D:P" + ownerFull + "(D;;FX;;;LS)" + usersRX, false},
	}

	dir := t.TempDir()
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, string(rune('a'+i))+".exe")
			writeFile(t, path)
			setProtectedDACL(t, path, tt.dacl)

			err := lsc.canReadAndExecute(path)
			if tt.allow && err != nil {
				t.Errorf("want access, got %v", err)
			}
			if !tt.allow && err == nil {
				t.Error("want access denied, got access")
			}
		})
	}
}

// fakeNodeInstall lays out the files serviceAccountAccessError checks and
// returns the node.exe path and all three files.
func fakeNodeInstall(t *testing.T, dir string) (string, []string) {
	t.Helper()
	files := []string{
		filepath.Join(dir, "node.exe"),
		filepath.Join(dir, "npm.cmd"),
		filepath.Join(dir, "node_modules", "npm", "bin", "npm-cli.js"),
	}
	for _, f := range files {
		writeFile(t, f)
	}
	return files[0], files
}

func TestServiceAccountAccessError(t *testing.T) {
	t.Run("all files readable by Users", func(t *testing.T) {
		nodePath, files := fakeNodeInstall(t, t.TempDir())
		for _, f := range files {
			setProtectedDACL(t, f, "D:P"+ownerFull+usersRX)
		}
		if err := serviceAccountAccessError(nodePath); err != nil {
			t.Fatalf("want accepted, got %v", err)
		}
	})

	// t.TempDir() is inside the user profile, so files left with inherited
	// permissions get the profile ACL: the user, SYSTEM and Administrators only.
	// That is what a registry InstallPath pointing into a profile on any drive
	// looks like.
	t.Run("inherited user profile permissions", func(t *testing.T) {
		home, err := os.UserHomeDir()
		if err != nil || !strings.HasPrefix(strings.ToLower(os.TempDir()), strings.ToLower(home)) {
			t.Skip("temp dir is not inside the user profile")
		}
		nodePath, _ := fakeNodeInstall(t, t.TempDir())
		if err := serviceAccountAccessError(nodePath); err == nil {
			t.Fatal("want rejected, got accepted")
		}
	})

	for i, name := range []string{"node.exe", "npm.cmd", "npm-cli.js"} {
		t.Run("Users removed from "+name, func(t *testing.T) {
			nodePath, files := fakeNodeInstall(t, t.TempDir())
			for j, f := range files {
				dacl := "D:P" + ownerFull + usersRX
				if j == i {
					dacl = "D:P" + ownerFull + "(A;;FA;;;SY)(A;;FA;;;BA)"
				}
				setProtectedDACL(t, f, dacl)
			}
			err := serviceAccountAccessError(nodePath)
			if err == nil {
				t.Fatal("want rejected, got accepted")
			}
			if !strings.Contains(err.Error(), files[i]) {
				t.Errorf("error should name %s: %v", files[i], err)
			}
		})
	}

	t.Run("npm missing", func(t *testing.T) {
		nodePath, files := fakeNodeInstall(t, t.TempDir())
		for _, f := range files {
			setProtectedDACL(t, f, "D:P"+ownerFull+usersRX)
		}
		if err := os.Remove(files[2]); err != nil {
			t.Fatal(err)
		}
		if err := serviceAccountAccessError(nodePath); err == nil {
			t.Fatal("want rejected, got accepted")
		}
	})
}

func TestIsNetworkPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{`\\server\share\nodejs\node.exe`, true},
		{`//server/share/nodejs/node.exe`, true},
		{`\\?\UNC\server\share\nodejs\node.exe`, true},
		{`\\?\unc\server\share\nodejs\node.exe`, true},
		{`C:\Program Files\nodejs\node.exe`, false},
		{`\\?\C:\Program Files\nodejs\node.exe`, false},
		{`relative\node.exe`, false},
	}
	for _, tt := range tests {
		if got := isNetworkPath(tt.path); got != tt.want {
			t.Errorf("isNetworkPath(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestServiceAccessHint(t *testing.T) {
	dir := t.TempDir()
	nodePath, files := fakeNodeInstall(t, dir)
	for _, f := range files {
		setProtectedDACL(t, f, "D:P"+ownerFull+"(A;;FA;;;SY)(A;;FA;;;BA)")
	}
	err := serviceAccountAccessError(nodePath)
	want := `icacls "` + dir + `" /grant *S-1-5-19:(OI)(CI)RX /T`
	if hint := serviceAccessHint(dir, err); !strings.Contains(hint, want) {
		t.Errorf("permission hint = %q, want it to contain %q", hint, want)
	}

	err = serviceAccountAccessError(`\\server\share\nodejs\node.exe`)
	if err == nil || !strings.Contains(err.Error(), "network location") {
		t.Errorf("want a network location error, got %v", err)
	}
	if hint := serviceAccessHint(`\\server\share\nodejs`, err); hint != "" {
		t.Errorf("network path should get no hint, got %q", hint)
	}
}
