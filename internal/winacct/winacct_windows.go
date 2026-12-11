//go:build windows

// Package winacct manages the hidden local Windows accounts a node uses: the
// account the node service runs as, and one account per game server.
package winacct

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	netapi32                    = windows.NewLazySystemDLL("netapi32.dll")
	procNetUserAdd              = netapi32.NewProc("NetUserAdd")
	procNetUserSetInfo          = netapi32.NewProc("NetUserSetInfo")
	procNetUserDel              = netapi32.NewProc("NetUserDel")
	procNetLocalGroupAddMembers = netapi32.NewProc("NetLocalGroupAddMembers")

	advapi32                  = windows.NewLazySystemDLL("advapi32.dll")
	procLsaOpenPolicy         = advapi32.NewProc("LsaOpenPolicy")
	procLsaAddAccountRights   = advapi32.NewProc("LsaAddAccountRights")
	procLsaClose              = advapi32.NewProc("LsaClose")
	procLsaNtStatusToWinError = advapi32.NewProc("LsaNtStatusToWinError")
	procLogonUserW            = advapi32.NewProc("LogonUserW")

	userenv           = windows.NewLazySystemDLL("userenv.dll")
	procDeleteProfile = userenv.NewProc("DeleteProfileW")
)

const (
	nerrSuccess         = 0
	nerrUserExists      = 2224
	nerrUserNotFound    = 2221
	errorMemberInAlias  = 1378
	userPrivUser        = 1
	ufScript            = 0x0001
	ufPasswdCantChange  = 0x0040
	ufDontExpirePasswd  = 0x10000
	policyCreateAccount = 0x00000010
	policyLookupNames   = 0x00000800

	logon32LogonBatch      = 4
	logon32ProviderDefault = 0
)

type userInfo1 struct {
	Name        *uint16
	Password    *uint16
	PasswordAge uint32
	Priv        uint32
	HomeDir     *uint16
	Comment     *uint16
	Flags       uint32
	ScriptPath  *uint16
}

type userInfo1003 struct{ Password *uint16 }

type localGroupMembersInfo3 struct{ DomainAndName *uint16 }

type lsaUnicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

type lsaObjectAttributes struct {
	Length                   uint32
	RootDirectory            uintptr
	ObjectName               uintptr
	Attributes               uint32
	SecurityDescriptor       uintptr
	SecurityQualityOfService uintptr
}

func netErr(op string, r uintptr) error {
	if r == nerrSuccess {
		return nil
	}
	return fmt.Errorf("%s: %w", op, windows.Errno(r))
}

// Account describes a hidden local account.
type Account struct {
	Name    string
	Comment string
	// Admin adds the account to the local Administrators group.
	Admin bool
	// Rights are logon rights to grant, such as SeServiceLogonRight.
	Rights []string
}

// DenyLogonRights keep an account from signing in on the console, over
// Remote Desktop or from the network.
var DenyLogonRights = []string{"SeDenyInteractiveLogonRight", "SeDenyRemoteInteractiveLogonRight", "SeDenyNetworkLogonRight"}

// Ensure creates the account with password, or sets the password if it
// already exists, then applies its group, rights and hides it from the
// sign-in screen.
func Ensure(a Account, password string) error {
	name, err := windows.UTF16PtrFromString(a.Name)
	if err != nil {
		return err
	}
	pw, err := windows.UTF16PtrFromString(password)
	if err != nil {
		return err
	}
	comment, _ := windows.UTF16PtrFromString(a.Comment)
	info := userInfo1{Name: name, Password: pw, Priv: userPrivUser, Comment: comment,
		Flags: ufScript | ufPasswdCantChange | ufDontExpirePasswd}
	r, _, _ := procNetUserAdd.Call(0, 1, uintptr(unsafe.Pointer(&info)), 0)
	if r == nerrUserExists {
		set := userInfo1003{Password: pw}
		r, _, _ = procNetUserSetInfo.Call(0, uintptr(unsafe.Pointer(name)), 1003, uintptr(unsafe.Pointer(&set)), 0)
		if err := netErr("resetting the password of "+a.Name, r); err != nil {
			return err
		}
	} else if err := netErr("creating the account "+a.Name, r); err != nil {
		return err
	}

	if a.Admin {
		admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return err
		}
		group, _, _, err := admins.LookupAccount("")
		if err != nil {
			return err
		}
		groupPtr, _ := windows.UTF16PtrFromString(group)
		member := localGroupMembersInfo3{DomainAndName: name}
		r, _, _ = procNetLocalGroupAddMembers.Call(0, uintptr(unsafe.Pointer(groupPtr)), 3, uintptr(unsafe.Pointer(&member)), 1)
		if r != errorMemberInAlias {
			if err := netErr("adding "+a.Name+" to "+group, r); err != nil {
				return err
			}
		}
	}

	if len(a.Rights) > 0 {
		sid, err := SID(a.Name)
		if err != nil {
			return err
		}
		if err := addAccountRights(sid, a.Rights...); err != nil {
			return err
		}
	}
	return Hide(a.Name, true)
}

// SID returns the security identifier of a local account.
func SID(name string) (*windows.SID, error) {
	sid, _, _, err := windows.LookupSID("", name)
	return sid, err
}

// Logon signs in to a local account for running batch work (no profile is
// loaded) and returns its token. The caller must close it.
func Logon(name, password string) (windows.Token, error) {
	u, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	d, _ := windows.UTF16PtrFromString(".")
	p, err := windows.UTF16PtrFromString(password)
	if err != nil {
		return 0, err
	}
	var token windows.Token
	r, _, e := procLogonUserW.Call(uintptr(unsafe.Pointer(u)), uintptr(unsafe.Pointer(d)), uintptr(unsafe.Pointer(p)),
		logon32LogonBatch, logon32ProviderDefault, uintptr(unsafe.Pointer(&token)))
	if r == 0 {
		return 0, fmt.Errorf("signing in as %s: %w", name, e)
	}
	return token, nil
}

func addAccountRights(sid *windows.SID, rights ...string) error {
	var attrs lsaObjectAttributes
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var policy uintptr
	st, _, _ := procLsaOpenPolicy.Call(0, uintptr(unsafe.Pointer(&attrs)), policyCreateAccount|policyLookupNames, uintptr(unsafe.Pointer(&policy)))
	if err := lsaErr("opening the local security policy", st); err != nil {
		return err
	}
	defer procLsaClose.Call(policy) //nolint:errcheck
	list := make([]lsaUnicodeString, len(rights))
	for i, r := range rights {
		u, _ := windows.UTF16FromString(r)
		list[i] = lsaUnicodeString{Length: uint16(2 * (len(u) - 1)), MaximumLength: uint16(2 * len(u)), Buffer: &u[0]}
	}
	st, _, _ = procLsaAddAccountRights.Call(policy, uintptr(unsafe.Pointer(sid)), uintptr(unsafe.Pointer(&list[0])), uintptr(len(list)))
	return lsaErr("granting logon rights", st)
}

func lsaErr(op string, status uintptr) error {
	if status == 0 {
		return nil
	}
	code, _, _ := procLsaNtStatusToWinError.Call(status)
	return fmt.Errorf("%s: %w", op, windows.Errno(code))
}

// Hide keeps an account off the sign-in screen (or shows it again).
func Hide(name string, hide bool) error {
	const path = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon\SpecialAccounts\UserList`
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, path, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !hide {
		err := k.DeleteValue(name)
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil
		}
		return err
	}
	return k.SetDWordValue(name, 0)
}

// Delete removes an account, its profile if one was created, and its
// sign-in screen entry. A missing account is not an error.
func Delete(name string) error {
	var errs []error
	if sid, err := SID(name); err == nil {
		s, _ := windows.UTF16PtrFromString(sid.String())
		if r, _, e := procDeleteProfile.Call(uintptr(unsafe.Pointer(s)), 0, 0); r == 0 &&
			!errors.Is(e, windows.ERROR_FILE_NOT_FOUND) && !errors.Is(e, windows.ERROR_PATH_NOT_FOUND) {
			errs = append(errs, fmt.Errorf("deleting the profile of %s: %w", name, e))
		}
	}
	n, _ := windows.UTF16PtrFromString(name)
	if r, _, _ := procNetUserDel.Call(0, uintptr(unsafe.Pointer(n))); r != nerrSuccess && r != nerrUserNotFound {
		errs = append(errs, netErr("deleting the account "+name, r))
	}
	errs = append(errs, Hide(name, false))
	return errors.Join(errs...)
}
