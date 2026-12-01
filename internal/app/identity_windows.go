//go:build windows

package app

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"

	"wagramdesklite/assets"
)

const appUserModelID = "WaGramDeskLite.Desktop"

var (
	advapi32              = windows.NewLazySystemDLL("advapi32.dll")
	procRegCreateKeyEx    = advapi32.NewProc("RegCreateKeyExW")
	procRegSetValueEx     = advapi32.NewProc("RegSetValueExW")
	procSetAppUserModelID = shell32.NewProc("SetCurrentProcessExplicitAppUserModelID")
)

// Give Windows a stable sender name and icon, including for portable launches.
func initAppIdentity() {
	iconPath := filepath.Join(getConfigDir(), "notification-icon.png")
	if err := os.WriteFile(iconPath, assets.IconPNG, 0644); err != nil {
		return
	}
	keyPath, _ := windows.UTF16PtrFromString(`Software\Classes\AppUserModelId\` + appUserModelID)
	var key windows.Handle
	r, _, _ := procRegCreateKeyEx.Call(windows.HKEY_CURRENT_USER,
		uintptr(unsafe.Pointer(keyPath)), 0, 0, 0,
		windows.KEY_SET_VALUE, 0, uintptr(unsafe.Pointer(&key)), 0)
	if r != 0 {
		return
	}
	defer windows.RegCloseKey(key)
	for _, entry := range [][2]string{{"DisplayName", windowTitle}, {"IconUri", iconPath}} {
		name, _ := windows.UTF16PtrFromString(entry[0])
		value, _ := windows.UTF16FromString(entry[1])
		r, _, _ = procRegSetValueEx.Call(uintptr(key), uintptr(unsafe.Pointer(name)), 0,
			windows.REG_SZ, uintptr(unsafe.Pointer(&value[0])), uintptr(len(value)*2))
		if r != 0 {
			return
		}
	}
	id, _ := windows.UTF16PtrFromString(appUserModelID)
	procSetAppUserModelID.Call(uintptr(unsafe.Pointer(id)))
}
