//go:build windows

package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	kernel32         = windows.NewLazySystemDLL("kernel32.dll")
	procOpenClip     = user32.NewProc("OpenClipboard")
	procCloseClip    = user32.NewProc("CloseClipboard")
	procEmptyClip    = user32.NewProc("EmptyClipboard")
	procSetClipData  = user32.NewProc("SetClipboardData")
	procGlobalAlloc  = kernel32.NewProc("GlobalAlloc")
	procGlobalLock   = kernel32.NewProc("GlobalLock")
	procGlobalUnlock = kernel32.NewProc("GlobalUnlock")
	procGlobalFree   = kernel32.NewProc("GlobalFree")
	procMoveMemory   = kernel32.NewProc("RtlMoveMemory")
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
)

func setSystemClipboard(text string) error {
	utf16, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}
	var opened uintptr
	for range 10 {
		r, _, _ := procOpenClip.Call(0)
		if r != 0 {
			opened = r
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if opened == 0 {
		return fmt.Errorf("не удалось открыть системный буфер обмена")
	}
	defer procCloseClip.Call()

	procEmptyClip.Call()
	sizeBytes := uintptr(len(utf16) * 2)
	hMem, _, err := procGlobalAlloc.Call(gmemMoveable, sizeBytes)
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("GlobalLock: %w", err)
	}
	procMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&utf16[0])), sizeBytes)
	procGlobalUnlock.Call(hMem)

	r, _, err := procSetClipData.Call(cfUnicodeText, hMem)
	if r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("SetClipboardData: %w", err)
	}
	return nil
}

func openSystemTarget(target string) error {
	return exec.Command("explorer.exe", target).Start()
}

// LaunchGUI starts <cloud>.exe detached from any parent console or Job Object and waits
// briefly for its loopback control bridge (<cloud>.control.json) to come online.
func LaunchGUI(dir string, cloud Cloud, args ...string) (int, error) {
	guiExe := filepath.Join(dir, string(cloud)+".exe")
	if _, err := os.Stat(guiExe); err != nil {
		return 0, fmt.Errorf("бинарник %s не найден в %s", string(cloud)+".exe", dir)
	}

	// 1. Prefer WMI Win32_Process.Create so the GUI runs in the interactive desktop session
	// completely outside any nested Job Object (such as agent or terminal sandboxes with KILL_ON_JOB_CLOSE).
	pid := 0
	cmdLine := `"` + guiExe + `"`
	if len(args) > 0 {
		cmdLine += " " + strings.Join(args, " ")
	}
	psScript := fmt.Sprintf(
		`$r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{CommandLine='%s'; CurrentDirectory='%s'}; if ($r.ReturnValue -ne 0) { exit 1 }; Write-Output $r.ProcessId`,
		strings.ReplaceAll(cmdLine, `'`, `''`),
		strings.ReplaceAll(dir, `'`, `''`),
	)
	if out, wmiErr := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", psScript).Output(); wmiErr == nil {
		_, _ = fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &pid)
	} else {
		// 2. Fallback: direct process creation with breakaway flags.
		cmd := exec.Command(guiExe, args...)
		cmd.Dir = dir
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB | windows.CREATE_NEW_PROCESS_GROUP,
		}
		if err := cmd.Start(); err != nil {
			plain := exec.Command(guiExe, args...)
			plain.Dir = dir
			if err := plain.Start(); err != nil {
				return 0, err
			}
			pid = plain.Process.Pid
			_ = plain.Process.Release()
		} else {
			pid = cmd.Process.Pid
			_ = cmd.Process.Release()
		}
	}

	// Wait up to 3 seconds for the GUI's control server to initialize.
	for range 30 {
		if cc := ProbeControl(dir, cloud); cc != nil {
			return cc.PID(), nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return pid, nil
}

// LaunchDaemon starts llmsd.exe detached from the current console/Job Object and waits briefly for llms.control.json.
func LaunchDaemon(rootDir, addr string) (int, error) {
	exe := filepath.Join(rootDir, "llmsd.exe")
	if _, err := os.Stat(exe); err != nil {
		return 0, fmt.Errorf("бинарник llmsd.exe не найден в %s", rootDir)
	}
	var args []string
	args = append(args, "--dir", rootDir)
	if addr != "" {
		args = append(args, "--addr", addr)
	}
	pid := 0
	cmdLine := `"` + exe + `"`
	for _, a := range args {
		cmdLine += ` "` + a + `"`
	}
	psScript := fmt.Sprintf(
		`$r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{CommandLine='%s'; CurrentDirectory='%s'}; if ($r.ReturnValue -ne 0) { exit 1 }; Write-Output $r.ProcessId`,
		strings.ReplaceAll(cmdLine, `'`, `''`),
		strings.ReplaceAll(rootDir, `'`, `''`),
	)
	if out, wmiErr := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", psScript).Output(); wmiErr == nil {
		_, _ = fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &pid)
	} else {
		cmd := exec.Command(exe, args...)
		cmd.Dir = rootDir
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB | windows.CREATE_NEW_PROCESS_GROUP,
		}
		if err := cmd.Start(); err != nil {
			plain := exec.Command(exe, args...)
			plain.Dir = rootDir
			if err := plain.Start(); err != nil {
				return 0, err
			}
			pid = plain.Process.Pid
			_ = plain.Process.Release()
		} else {
			pid = cmd.Process.Pid
			_ = cmd.Process.Release()
		}
	}
	for range 40 {
		if info := ProbeDaemon(rootDir); info != nil {
			return info.PID, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return pid, nil
}
