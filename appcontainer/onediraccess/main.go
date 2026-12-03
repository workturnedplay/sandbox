//go:build windows && amd64

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"unsafe"
  "runtime"

	"golang.org/x/sys/windows"
)

const (
	// PROC_THREAD_ATTRIBUTE_SECURITY_CAPABILITIES = ProcThreadAttributeValue(9, FALSE, TRUE, FALSE)
	// = 9 | 0x00020000
	procThreadAttributeSecurityCapabilities = 0x00020009

	// TokenIsAppContainer info class for GetTokenInformation
	tokenIsAppContainer = 29

	// HRESULT returned by CreateAppContainerProfile when profile already exists (0x800700B7)
	hresultAlreadyExists = 0x800700b7
)
const (
	// Inheritance flags for directory ACEs so child files and subdirectories inherit access
	containerInheritAce = 0x2
	objectInheritAce    = 0x1

	// Standard/generic rights for read + write + delete/traverse on a workspace folder
	genericAll = 0x10000000
)

//var procLocalFree = modKernel32.NewProc("LocalFree")
type securityCapabilities struct {
	AppContainerSid *windows.SID
	Capabilities    uintptr
	CapabilityCount uint32
	Reserved        uint32
}

type startupInfoEx struct {
	StartupInfo   windows.StartupInfo
	AttributeList uintptr
}

var (
	modUserenv  = windows.NewLazySystemDLL("userenv.dll")
	modKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	modAdvapi32 = windows.NewLazySystemDLL("advapi32.dll")

	procCreateAppContainerProfile        = modUserenv.NewProc("CreateAppContainerProfile")
	procDeleteAppContainerProfile        = modUserenv.NewProc("DeleteAppContainerProfile")
	procDeriveAppContainerSidFromName    = modUserenv.NewProc("DeriveAppContainerSidFromAppContainerName")
	procInitializeProcThreadAttributeLst = modKernel32.NewProc("InitializeProcThreadAttributeList")
	procUpdateProcThreadAttribute        = modKernel32.NewProc("UpdateProcThreadAttribute")
	procDeleteProcThreadAttributeLst     = modKernel32.NewProc("DeleteProcThreadAttributeList")
	procCreateProcessW                   = modKernel32.NewProc("CreateProcessW")
	procGetTokenInformation              = modAdvapi32.NewProc("GetTokenInformation")
  
  procGetNamedSecurityInfoW = modAdvapi32.NewProc("GetNamedSecurityInfoW")
	procSetEntriesInAclW      = modAdvapi32.NewProc("SetEntriesInAclW")
	procSetNamedSecurityInfoW = modAdvapi32.NewProc("SetNamedSecurityInfoW")
	procLocalFree             = modKernel32.NewProc("LocalFree")
)

type explicitAccessW struct {
	AccessPermissions uint32
	AccessMode        uint32
	Inheritance       uint32
	Trustee           trusteeW
}

type trusteeW struct {
	MultipleTrustee  uintptr
	MultipleTrusteeOp uint32
	TrusteeForm      uint32
	TrusteeType      uint32
	TrusteeValue     uintptr
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	profileName, err := windows.UTF16PtrFromString("workturnedplay.appcontainer.probe")
	if err != nil {
		return err
	}
	displayName, err := windows.UTF16PtrFromString("AppContainer Probe")
	if err != nil {
		return err
	}

	// Ensure clean slate if a prior run crashed before cleanup.
	_, _, _ = procDeleteAppContainerProfile.Call(uintptr(unsafe.Pointer(profileName)))

	var acSid *windows.SID
	hr, _, _ := procCreateAppContainerProfile.Call(
		uintptr(unsafe.Pointer(profileName)),
		uintptr(unsafe.Pointer(displayName)),
		uintptr(unsafe.Pointer(displayName)),
		0, // pCapabilities = NULL (zero capabilities: no network, no user profile access)
		0, // dwCapabilityCount = 0
		uintptr(unsafe.Pointer(&acSid)),
	)
	if int32(hr) < 0 {
		if uint32(hr) == hresultAlreadyExists {
			hr2, _, _ := procDeriveAppContainerSidFromName.Call(
				uintptr(unsafe.Pointer(profileName)),
				uintptr(unsafe.Pointer(&acSid)),
			)
			if int32(hr2) < 0 {
				return fmt.Errorf("DeriveAppContainerSidFromAppContainerName failed: HRESULT 0x%08x", uint32(hr2))
			}
		} else {
			return fmt.Errorf("CreateAppContainerProfile failed: HRESULT 0x%08x", uint32(hr))
		}
	}
	defer func() {
		if acSid != nil {
			_ = windows.FreeSid(acSid)
		}
		_, _, _ = procDeleteAppContainerProfile.Call(uintptr(unsafe.Pointer(profileName)))
	}()

	sidStr := acSid.String()
	fmt.Printf("Created AppContainer profile SID: %s\n", sidStr)
  
  sandboxDir := `C:\Temp\ac_probe_work` // or a folder on your drive
restoreACL, err := grantFolderAccessToAppContainer(sandboxDir, acSid)
if err != nil {
    return err
}
defer restoreACL()

curDir, err := windows.UTF16PtrFromString(sandboxDir)
if err != nil {
    return err
}

	// Query required byte size for a 1-attribute PROC_THREAD_ATTRIBUTE_LIST.
	var attrListSize uintptr
	_, _, err = procInitializeProcThreadAttributeLst.Call(
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&attrListSize)),
	)
	if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return fmt.Errorf("InitializeProcThreadAttributeList size query failed: %w", err)
	}

	attrListBuf := make([]byte, attrListSize)
	attrListPtr := uintptr(unsafe.Pointer(&attrListBuf[0]))

	r1, _, err := procInitializeProcThreadAttributeLst.Call(
		attrListPtr,
		1,
		0,
		uintptr(unsafe.Pointer(&attrListSize)),
	)
	if r1 == 0 {
		return fmt.Errorf("InitializeProcThreadAttributeList failed: %w", err)
	}
	defer procDeleteProcThreadAttributeLst.Call(attrListPtr)

	secCaps := securityCapabilities{
		AppContainerSid: acSid,
		Capabilities:    0,
		CapabilityCount: 0,
	}

	r1, _, err = procUpdateProcThreadAttribute.Call(
		attrListPtr,
		0,
		procThreadAttributeSecurityCapabilities,
		uintptr(unsafe.Pointer(&secCaps)),
		unsafe.Sizeof(secCaps),
		0,
		0,
	)
	if r1 == 0 {
		return fmt.Errorf("UpdateProcThreadAttribute failed: %w", err)
	}

	// Inheritable pipe to capture child stdout/stderr.
	var readPipe, writePipe windows.Handle
	sa := windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	if err := windows.CreatePipe(&readPipe, &writePipe, &sa, 0); err != nil {
		return fmt.Errorf("CreatePipe failed: %w", err)
	}
	defer windows.CloseHandle(readPipe)

	// Prevent child from inheriting the read end.
	if err := windows.SetHandleInformation(readPipe, windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		windows.CloseHandle(writePipe)
		return fmt.Errorf("SetHandleInformation failed: %w", err)
	}

	var siEx startupInfoEx
	siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	siEx.StartupInfo.StdOutput = writePipe
	siEx.StartupInfo.StdErr = writePipe
	siEx.AttributeList = attrListPtr

	//cmdLine, err := windows.UTF16PtrFromString(`C:\Windows\System32\cmd.exe /c "whoami /groups & echo --- & dir "%USERPROFILE%" 2>&1"`)
  cmdLine, err := windows.UTF16PtrFromString(`C:\Windows\System32\cmd.exe /c "cd & echo hello > probe.txt & type probe.txt & echo --- & dir "%USERPROFILE%" 2>&1"`)
	if err != nil {
		windows.CloseHandle(writePipe)
		return err
	}

	// Spawn suspended so we can fail-closed verify TokenIsAppContainer before executing a single instruction.
	creationFlags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED)
	var pi windows.ProcessInformation

	r1, _, err = procCreateProcessW.Call(
		0,
		uintptr(unsafe.Pointer(cmdLine)),
		0,
		0,
		1, // bInheritHandles = TRUE (for stdout/stderr pipe)
		uintptr(creationFlags),
		0,
		//0,
    uintptr(unsafe.Pointer(curDir)), // lpCurrentDirectory
		uintptr(unsafe.Pointer(&siEx)),
		uintptr(unsafe.Pointer(&pi)),
	)
	// Close parent's copy of writePipe immediately so ReadFile sees EOF when child exits.
	windows.CloseHandle(writePipe)
	if r1 == 0 {
		return fmt.Errorf("CreateProcessW failed: %w", err)
	}
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)

	isAC, err := verifyAppContainerToken(pi.Process)
	if err != nil || !isAC {
		_ = windows.TerminateProcess(pi.Process, 1)
		return fmt.Errorf("fail-closed: child process is not running in AppContainer (isAC=%v, err=%v)", isAC, err)
	}
	fmt.Printf("Verified child PID %d primary token: TokenIsAppContainer = 1\n\n", pi.ProcessId)

	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		return fmt.Errorf("ResumeThread failed: %w", err)
	}

	var out bytes.Buffer
	buf := make([]byte, 4096)
	for {
		var n uint32
		readErr := windows.ReadFile(readPipe, buf, &n, nil)
		if n > 0 {
			out.Write(buf[:n])
		}
		if readErr != nil {
			break
		}
	}

	_, _ = windows.WaitForSingleObject(pi.Process, windows.INFINITE)
	fmt.Println(out.String())
	return nil
}

func verifyAppContainerToken(hProc windows.Handle) (bool, error) {
	var hTok windows.Token
	if err := windows.OpenProcessToken(hProc, windows.TOKEN_QUERY, &hTok); err != nil {
		return false, err
	}
	defer hTok.Close()

	var isAC uint32
	var retLen uint32
	r1, _, err := procGetTokenInformation.Call(
		uintptr(hTok),
		tokenIsAppContainer,
		uintptr(unsafe.Pointer(&isAC)),
		4,
		uintptr(unsafe.Pointer(&retLen)),
	)
	if r1 == 0 {
		return false, err
	}
	return isAC != 0, nil
}

func grantFolderAccessToAppContainer(folderPath string, acSid *windows.SID) (func(), error) {
	if err := os.MkdirAll(folderPath, 0o700); err != nil {
		return nil, fmt.Errorf("MkdirAll(%q): %w", folderPath, err)
	}

	pathPtr, err := windows.UTF16PtrFromString(folderPath)
	if err != nil {
		return nil, err
	}

	// SE_FILE_OBJECT = 1, DACL_SECURITY_INFORMATION = 4
	const (
		seFileObject          = uintptr(1)
		daclSecurityInfo      = uintptr(4)
		grantAccess           = uint32(1)
		trusteeIsSid          = uint32(0)
		trusteeIsWellKnownGrp = uint32(5)
	)

	var oldDACL uintptr
	var sd uintptr
	winErr, _, _ := procGetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		seFileObject,
		daclSecurityInfo,
		0,
		0,
		uintptr(unsafe.Pointer(&oldDACL)),
		0,
		uintptr(unsafe.Pointer(&sd)),
	)
	if winErr != 0 {
		return nil, fmt.Errorf("GetNamedSecurityInfoW(%q): win32 error %d", folderPath, winErr)
	}
	if sd != 0 {
		defer func(p uintptr) {
			_, _, _ = procLocalFree.Call(p)
		}(sd)
	}

	ea := explicitAccessW{
		AccessPermissions: genericAll,
		AccessMode:        grantAccess,
		Inheritance:       containerInheritAce | objectInheritAce,
		Trustee: trusteeW{
			TrusteeForm:  trusteeIsSid,
			TrusteeType:  trusteeIsWellKnownGrp,
			TrusteeValue: uintptr(unsafe.Pointer(acSid)),
		},
	}

	var newDACL uintptr
	winErr, _, _ = procSetEntriesInAclW.Call(
		1,
		uintptr(unsafe.Pointer(&ea)),
		oldDACL,
		uintptr(unsafe.Pointer(&newDACL)),
	)
	if winErr != 0 {
		return nil, fmt.Errorf("SetEntriesInAclW: win32 error %d", winErr)
	}
	if newDACL != 0 {
		defer func(p uintptr) {
			if p != 0 {
				_, _, _ = procLocalFree.Call(p)
			}
		}(newDACL)
	}

	// Keep acSid alive until after SetEntriesInAclW finishes reading TrusteeValue.
	runtime.KeepAlive(acSid)

	winErr, _, _ = procSetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		seFileObject,
		daclSecurityInfo,
		0,
		0,
		newDACL,
		0,
	)
	if winErr != 0 {
		return nil, fmt.Errorf("SetNamedSecurityInfoW(grant): win32 error %d", winErr)
	}

	cleanup := func() {
		_, _, _ = procSetNamedSecurityInfoW.Call(
			uintptr(unsafe.Pointer(pathPtr)),
			seFileObject,
			daclSecurityInfo,
			0,
			0,
			oldDACL,
			0,
		)
	}
	return cleanup, nil
}