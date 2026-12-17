//go:build linux || darwin

package nodejs

import "runtime"

// systemNodeCandidates returns the fixed locations a system-wide Node.js is
// accepted from, for the current operating system.
//
// Returns:
//   - []string: The absolute candidate paths, empty on an unsupported system
func systemNodeCandidates() []string {
	switch runtime.GOOS {
	case "linux":
		return []string{"/usr/bin/node", "/usr/local/bin/node"}
	case "darwin":
		return []string{"/usr/local/bin/node", "/opt/homebrew/bin/node"}
	}
	return nil
}

// serviceAccountAccessError always returns nil on Linux and macOS: there
// systemNodeVersion runs the candidate as the service user through sudo, which
// already proves the service account can run it.
//
// Parameters:
//   - nodePath: The candidate node binary path
//
// Returns:
//   - error: Always nil
func serviceAccountAccessError(nodePath string) error {
	return nil
}

// serviceAccessHint returns "": serviceAccountAccessError never fails here.
//
// Parameters:
//   - dir: The directory of the rejected Node.js
//   - err: The error serviceAccountAccessError returned for it
//
// Returns:
//   - string: Always ""
func serviceAccessHint(dir string, err error) string {
	return ""
}
