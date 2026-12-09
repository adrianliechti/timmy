package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func dialPipe(ctx context.Context, path string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, strings.ReplaceAll(path, "/", `\`))
}

// fileAllAccess is FILE_ALL_ACCESS, the access that SDDL calls FA.
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff

// pipePrivate checks that only the user who runs the daemon may open its
// pipe: a protected DACL with one entry, the user's. It compares the SIDs,
// not their text: the text of a well-known account, such as the built-in
// administrator that runs CI, is an alias like LA.
func pipePrivate(conn net.Conn) error {
	f, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return fmt.Errorf("the pipe's connection %T has no handle", conn)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if control&windows.SE_DACL_PROTECTED == 0 || acl == nil || acl.AceCount != 1 {
		return fmt.Errorf("DACL of the pipe: %s; want only the user's, protected", sd)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, 0, &ace); err != nil {
		return err
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	// The pipe keeps the generic right it was given, or the full access
	// Windows maps it to.
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !sid.Equals(user.User.Sid) ||
		ace.Mask != windows.GENERIC_ALL && ace.Mask != fileAllAccess {
		return errors.New("DACL of the pipe: " + sd.String() + "; want only the access of " + user.User.Sid.String() + ", protected")
	}
	return nil
}
