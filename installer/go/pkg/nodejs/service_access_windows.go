//go:build windows

package nodejs

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The installer runs elevated, so running a candidate node.exe from it proves
// nothing about the LocalService account the agent service runs as. Instead of
// running anything, these checks ask Windows whether LocalService is granted
// read and execute on the files the service needs.

const (
	// authzRMFlagNoAudit skips audit generation, so no SeAuditPrivilege is needed.
	authzRMFlagNoAudit = 0x1
	// authzSkipTokenGroups builds the context from the SID alone, without asking
	// a domain controller or LSA for group membership. The groups a LocalService
	// token carries are added explicitly instead.
	authzSkipTokenGroups = 0x2

	fileGenericRead    = 0x00120089
	fileGenericExecute = 0x001200A0
)

var (
	modAuthz = windows.NewLazySystemDLL("authz.dll")

	procAuthzInitializeResourceManager = modAuthz.NewProc("AuthzInitializeResourceManager")
	procAuthzInitializeContextFromSid  = modAuthz.NewProc("AuthzInitializeContextFromSid")
	procAuthzAddSidsToContext          = modAuthz.NewProc("AuthzAddSidsToContext")
	procAuthzAccessCheck               = modAuthz.NewProc("AuthzAccessCheck")
	procAuthzFreeContext               = modAuthz.NewProc("AuthzFreeContext")
	procAuthzFreeResourceManager       = modAuthz.NewProc("AuthzFreeResourceManager")
)

// localServiceSID is the account the agent service runs as.
const localServiceSID = "S-1-5-19"

// localServiceGroupSIDs are the groups an NSSM service running as LocalService
// carries in its token: Everyone, LOCAL, CONSOLE LOGON, SERVICE, Authenticated
// Users, This Organization and BUILTIN\Users. The logon session SID and the
// integrity label are left out, no file ACL grants them access.
var localServiceGroupSIDs = []string{"S-1-1-0", "S-1-2-0", "S-1-2-1", "S-1-5-6", "S-1-5-11", "S-1-5-15", "S-1-5-32-545"}

// authzAccessRequest mirrors AUTHZ_ACCESS_REQUEST.
type authzAccessRequest struct {
	DesiredAccess        uint32
	PrincipalSelfSid     *windows.SID
	ObjectTypeList       uintptr
	ObjectTypeListLength uint32
	OptionalArguments    uintptr
}

// authzAccessReply mirrors AUTHZ_ACCESS_REPLY for a single result.
type authzAccessReply struct {
	ResultListLength      uint32
	GrantedAccessMask     *uint32
	SaclEvaluationResults *uint32
	Error                 *uint32
}

// isNetworkPath reports whether a path lives on a UNC share or a mapped network
// drive. LocalService has no network credentials of its own and cannot see
// drives mapped in another logon session, and an ACL check cannot tell that.
//
// Parameters:
//   - path: An absolute path
//
// Returns:
//   - bool: true when the path is on a network location
func isNetworkPath(path string) bool {
	switch {
	case hasPrefixFold(path, `\\?\UNC\`):
		return true
	case strings.HasPrefix(path, `\\?\`), strings.HasPrefix(path, `\\.\`):
		path = path[4:]
	case strings.HasPrefix(path, `\\`), strings.HasPrefix(path, `//`):
		return true
	}

	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' {
		return false
	}
	root, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return false
	}
	return windows.GetDriveType(root) == windows.DRIVE_REMOTE
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// localServiceContext is an Authz client context describing the LocalService
// account and the groups its token carries.
type localServiceContext struct {
	resourceManager uintptr
	context         uintptr
}

// newLocalServiceContext builds the Authz context used by canRead. Close it
// when done.
//
// Returns:
//   - *localServiceContext: The context
//   - error: An error if Authz refuses any step
func newLocalServiceContext() (*localServiceContext, error) {
	if err := modAuthz.Load(); err != nil {
		return nil, err
	}

	userSID, err := windows.StringToSid(localServiceSID)
	if err != nil {
		return nil, err
	}
	groups := make([]windows.SIDAndAttributes, 0, len(localServiceGroupSIDs))
	for _, s := range localServiceGroupSIDs {
		sid, err := windows.StringToSid(s)
		if err != nil {
			return nil, err
		}
		groups = append(groups, windows.SIDAndAttributes{
			Sid:        sid,
			Attributes: windows.SE_GROUP_MANDATORY | windows.SE_GROUP_ENABLED_BY_DEFAULT | windows.SE_GROUP_ENABLED,
		})
	}

	lsc := &localServiceContext{}
	r, _, e := procAuthzInitializeResourceManager.Call(authzRMFlagNoAudit, 0, 0, 0, 0, uintptr(unsafe.Pointer(&lsc.resourceManager)))
	if r == 0 {
		return nil, fmt.Errorf("AuthzInitializeResourceManager: %w", e)
	}

	// The LUID Identifier argument is passed by value: one register on 64-bit,
	// two stack slots on 32-bit.
	var baseContext uintptr
	args := []uintptr{authzSkipTokenGroups, uintptr(unsafe.Pointer(userSID)), lsc.resourceManager, 0, 0}
	if unsafe.Sizeof(uintptr(0)) == 4 {
		args = append(args, 0)
	}
	args = append(args, 0, uintptr(unsafe.Pointer(&baseContext)))
	r, _, e = procAuthzInitializeContextFromSid.Call(args...)
	if r == 0 {
		lsc.Close()
		return nil, fmt.Errorf("AuthzInitializeContextFromSid: %w", e)
	}

	r, _, e = procAuthzAddSidsToContext.Call(baseContext,
		uintptr(unsafe.Pointer(&groups[0])), uintptr(len(groups)), 0, 0,
		uintptr(unsafe.Pointer(&lsc.context)))
	procAuthzFreeContext.Call(baseContext)
	if r == 0 {
		lsc.Close()
		return nil, fmt.Errorf("AuthzAddSidsToContext: %w", e)
	}

	return lsc, nil
}

// Close releases the Authz handles.
func (lsc *localServiceContext) Close() {
	if lsc.context != 0 {
		procAuthzFreeContext.Call(lsc.context)
		lsc.context = 0
	}
	if lsc.resourceManager != 0 {
		procAuthzFreeResourceManager.Call(lsc.resourceManager)
		lsc.resourceManager = 0
	}
}

// canReadAndExecute reports whether LocalService is granted read and execute on
// a file. Parent folders are not checked: LocalService holds
// SeChangeNotifyPrivilege, which bypasses traverse checks.
//
// Parameters:
//   - path: The file to check
//
// Returns:
//   - error: nil when access is granted, otherwise why it is not
func (lsc *localServiceContext) canReadAndExecute(path string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.GROUP_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("cannot read the permissions of %s: %w", path, err)
	}

	var granted, accessErr uint32
	request := authzAccessRequest{DesiredAccess: fileGenericRead | fileGenericExecute}
	reply := authzAccessReply{ResultListLength: 1, GrantedAccessMask: &granted, Error: &accessErr}
	r, _, e := procAuthzAccessCheck.Call(0, lsc.context,
		uintptr(unsafe.Pointer(&request)), 0,
		uintptr(unsafe.Pointer(sd)), 0, 0,
		uintptr(unsafe.Pointer(&reply)), 0)
	if r == 0 {
		return fmt.Errorf("AuthzAccessCheck on %s: %w", path, e)
	}
	if accessErr != 0 {
		return &noServiceAccessError{path: path}
	}
	return nil
}

// noServiceAccessError reports a file whose permissions do not grant LocalService
// read and execute.
type noServiceAccessError struct {
	path string
}

func (e *noServiceAccessError) Error() string {
	return fmt.Sprintf("LocalService cannot read and execute %s", e.path)
}

// serviceAccessHint tells the user how to make a rejected Node.js usable, when
// granting permissions would fix it.
//
// Parameters:
//   - dir: The directory of the rejected Node.js
//   - err: The error serviceAccountAccessError returned for it
//
// Returns:
//   - string: The hint, "" when permissions are not the problem
func serviceAccessHint(dir string, err error) string {
	var noAccess *noServiceAccessError
	if !errors.As(err, &noAccess) {
		return ""
	}
	return fmt.Sprintf(`To use it, grant access and run the installer again: icacls "%s" /grant *S-1-5-19:(OI)(CI)RX /T`, dir)
}

// serviceAccountAccessError reports why the LocalService account could not run
// the Node.js installation at nodePath, or nil when it can. It rejects network
// locations, then checks read and execute on node.exe, npm.cmd and the npm CLI
// script npm.cmd starts.
//
// Parameters:
//   - nodePath: The candidate node.exe path
//
// Returns:
//   - error: nil when LocalService can use the installation
func serviceAccountAccessError(nodePath string) error {
	dir := filepath.Dir(nodePath)
	files := []string{
		nodePath,
		filepath.Join(dir, npmExecutableName()),
		filepath.Join(dir, "node_modules", "npm", "bin", "npm-cli.js"),
	}

	lsc, err := newLocalServiceContext()
	if err != nil {
		return fmt.Errorf("cannot check LocalService access: %w", err)
	}
	defer lsc.Close()

	for _, file := range files {
		// Checked before resolving, which would otherwise wait on the network.
		if isNetworkPath(file) {
			return fmt.Errorf("%s is on a network location, which LocalService cannot reach", file)
		}
		realPath, err := filepath.EvalSymlinks(file)
		if err != nil {
			return fmt.Errorf("cannot resolve %s: %w", file, err)
		}
		if isNetworkPath(realPath) {
			return fmt.Errorf("%s resolves to %s, a network location LocalService cannot reach", file, realPath)
		}
		if err := lsc.canReadAndExecute(realPath); err != nil {
			return err
		}
	}
	return nil
}
