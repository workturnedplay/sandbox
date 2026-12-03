//go:build windows && amd64

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"unsafe"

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
)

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

	cmdLine, err := windows.UTF16PtrFromString(`C:\Windows\System32\cmd.exe /c "whoami /groups & echo --- & dir "%USERPROFILE%" 2>&1"`)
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
		0,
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