package app

import (
	"errors"
	"golang.org/x/sys/windows"
	"strings"
	"unsafe"
)

func zcodeGuard() (func(), bool, error) {
	h, e := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr("LLMS-ZCode-config-writer"))
	if errors.Is(e, windows.ERROR_ALREADY_EXISTS) {
		windows.CloseHandle(h)
		return nil, true, nil
	}
	if e != nil {
		return nil, false, e
	}
	return func() { windows.CloseHandle(h) }, false, nil
}
func zcodeRunning() bool {
	h, e := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if e != nil {
		return true
	}
	defer windows.CloseHandle(h)
	var p windows.ProcessEntry32
	p.Size = uint32(unsafe.Sizeof(p))
	for e = windows.Process32First(h, &p); e == nil; e = windows.Process32Next(h, &p) {
		if strings.EqualFold(windows.UTF16ToString(p.ExeFile[:]), "ZCode.exe") {
			return true
		}
	}
	return !errors.Is(e, windows.ERROR_NO_MORE_FILES)
}
