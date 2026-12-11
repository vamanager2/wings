//go:build windows

package winnode

import (
	"errors"
	"fmt"
	"os"
	"strings"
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

	userenv           = windows.NewLazySystemDLL("userenv.dll")
	procDeleteProfile = userenv.NewProc("DeleteProfileW")
)

const (
	nerrSuccess         = 0
	nerrUserExists      = 2224
	errorMemberInAlias  = 1378
	userPrivUser        = 1
	ufScript            = 0x0001
	ufPasswdCantChange  = 0x0040
	ufDontExpirePasswd  = 0x10000
	policyCreateAccount = 0x00000010
	policyLookupNames   = 0x00000800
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

// EnsureServiceAccount creates the hidden local account the service runs as (or resets
// its password), makes it a local administrator (it manages firewall and port rules),
// lets it log on as a service and denies every interactive and network logon.
func EnsureServiceAccount(password string) error {
	name, _ := windows.UTF16PtrFromString(ServiceAccount)
	pw, _ := windows.UTF16PtrFromString(password)
	comment, _ := windows.UTF16PtrFromString("Runs the VAManager 2.0 Node service")
	info := userInfo1{Name: name, Password: pw, Priv: userPrivUser, Comment: comment,
		Flags: ufScript | ufPasswdCantChange | ufDontExpirePasswd}
	r, _, _ := procNetUserAdd.Call(0, 1, uintptr(unsafe.Pointer(&info)), 0)
	if r == nerrUserExists {
		set := userInfo1003{Password: pw}
		r, _, _ = procNetUserSetInfo.Call(0, uintptr(unsafe.Pointer(name)), 1003, uintptr(unsafe.Pointer(&set)), 0)
		if err := netErr("resetting the service account password", r); err != nil {
			return err
		}
	} else if err := netErr("creating the service account", r); err != nil {
		return err
	}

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
		if err := netErr("adding the service account to "+group, r); err != nil {
			return err
		}
	}

	sid, _, _, err := windows.LookupSID("", ServiceAccount)
	if err != nil {
		return err
	}
	if err := addAccountRights(sid, "SeServiceLogonRight", "SeDenyInteractiveLogonRight",
		"SeDenyRemoteInteractiveLogonRight", "SeDenyNetworkLogonRight"); err != nil {
		return err
	}
	return hideAccount(true)
}

func addAccountRights(sid *windows.SID, rights ...string) error {
	var attrs lsaObjectAttributes
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var policy uintptr
	st, _, _ := procLsaOpenPolicy.Call(0, uintptr(unsafe.Pointer(&attrs)), policyCreateAccount|policyLookupNames, uintptr(unsafe.Pointer(&policy)))
	if err := lsaErr("opening the local security policy", st); err != nil {
		return err
	}
	defer procLsaClose.Call(policy)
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

// hideAccount keeps the account off the sign-in screen.
func hideAccount(hide bool) error {
	const path = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon\SpecialAccounts\UserList`
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, path, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !hide {
		err := k.DeleteValue(ServiceAccount)
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil
		}
		return err
	}
	return k.SetDWordValue(ServiceAccount, 0)
}

// DeleteServiceAccount removes the account and its profile (where WSL registered the
// distro). Windows cannot delete a profile that is still loaded, as it is for a while
// after WSL last ran as the account; if pending is not empty, the profile's SID is
// then written there and CleanupProfiles deletes it later. The account goes either way.
func DeleteServiceAccount(pending string) error {
	var errs []error
	if sid, _, _, err := windows.LookupSID("", ServiceAccount); err == nil {
		if err := deleteProfile(sid.String()); err != nil {
			if pending != "" && os.WriteFile(pending, []byte(sid.String()), 0o600) == nil {
				errs = append(errs, fmt.Errorf("the service account profile is still in use; it is deleted later: %w", err))
			} else {
				errs = append(errs, fmt.Errorf("deleting the service account profile: %w", err))
			}
		}
	}
	name, _ := windows.UTF16PtrFromString(ServiceAccount)
	if r, _, _ := procNetUserDel.Call(0, uintptr(unsafe.Pointer(name))); r != nerrSuccess && r != 2221 /* NERR_UserNotFound */ {
		errs = append(errs, netErr("deleting the service account", r))
	}
	errs = append(errs, hideAccount(false))
	return errors.Join(errs...)
}

// deleteProfile deletes a profile by SID; one that does not exist is not an error.
func deleteProfile(sid string) error {
	s, err := windows.UTF16PtrFromString(sid)
	if err != nil {
		return err
	}
	if r, _, e := procDeleteProfile.Call(uintptr(unsafe.Pointer(s)), 0, 0); r == 0 && !errors.Is(e, windows.ERROR_FILE_NOT_FOUND) {
		return e
	}
	return nil
}

// CleanupProfiles deletes the profile DeleteServiceAccount could not, once Windows
// has unloaded it (after WSL stops, or at the latest after a restart). It returns an
// error while the profile is still there, so that the service tries again later.
func CleanupProfiles(p Paths) error {
	b, err := os.ReadFile(p.PendingProfile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	sid := strings.TrimSpace(string(b))
	if _, err := windows.StringToSid(sid); err != nil {
		return os.Remove(p.PendingProfile()) // not a SID: nothing to clean up
	}
	if err := deleteProfile(sid); err != nil {
		return fmt.Errorf("deleting the old service account profile: %w", err)
	}
	return os.Remove(p.PendingProfile())
}
