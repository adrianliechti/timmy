package cli

import (
	"context"
	"net"
	"strings"
	"testing"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func dialPipe(ctx context.Context, path string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, strings.ReplaceAll(path, "/", `\`))
}

// checkPipePrivate checks that only the user who runs the daemon may open
// its pipe: a protected DACL with one entry, the user's. It compares the
// SIDs, not their text: the text of a well-known account, such as the
// built-in administrator that runs CI, is an alias like LA.
// fileAllAccess is FILE_ALL_ACCESS, the access that SDDL calls FA.
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff

func checkPipePrivate(t *testing.T, path string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	// A pipe is named as a file: GetNamedSecurityInfo knows no pipes among
	// its kernel objects.
	sd, err := windows.GetNamedSecurityInfo(strings.ReplaceAll(path, "/", `\`), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 || acl == nil || acl.AceCount != 1 {
		t.Fatalf("DACL of the pipe: %s; want only the user's, protected", sd)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	// The pipe keeps the generic right it was given, or the full access
	// Windows maps it to.
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !sid.Equals(user.User.Sid) ||
		ace.Mask != windows.GENERIC_ALL && ace.Mask != fileAllAccess {
		t.Errorf("DACL of the pipe: %s; want only the access of %s, protected", sd, user.User.Sid)
	}
}
