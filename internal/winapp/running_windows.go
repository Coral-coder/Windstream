//go:build windows

package winapp

import (
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// runningSection is a small piece of named shared memory that holds the
// version of the Windstream that is running and ready to show its window.
// The launcher reads it to tell "open the window" from "install or update".
// It belongs to the running process, so it cannot go stale, and unlike the
// registry value it can be published without administrator rights (a
// standard user's Windstream runs without them).
const (
	runningSection = `Local\WindstreamRunning`
	runningSize    = 64
)

var procOpenFileMappingW = kernel32.NewProc("OpenFileMappingW")

// publishRunning makes version readable by this user's launcher for as long
// as this process lives.
func publishRunning(sid, version string) error {
	if len(version) == 0 || len(version) >= runningSize || !plainVersion(version) {
		return fmt.Errorf("version %q cannot be published", version)
	}
	// The launcher runs unelevated: this user may read at medium integrity,
	// nobody else.
	sd, err := windows.SecurityDescriptorFromString("D:(A;;GA;;;SY)(A;;GA;;;BA)(A;;GR;;;" + sid + ")S:(ML;;NW;;;ME)")
	if err != nil {
		return err
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	name, _ := windows.UTF16PtrFromString(runningSection)
	// A Windstream that is just stopping may still hold the name for a
	// moment; wait for it to go rather than share its memory.
	var h windows.Handle
	for try := 0; ; try++ {
		h, err = windows.CreateFileMapping(windows.InvalidHandle, sa, windows.PAGE_READWRITE, 0, runningSize, name)
		if err == nil {
			break
		}
		if h != 0 {
			_ = windows.CloseHandle(h) // it exists already
		}
		if try == 20 {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
	addr, err := windows.MapViewOfFile(h, windows.FILE_MAP_WRITE, 0, 0, runningSize)
	if err != nil {
		_ = windows.CloseHandle(h)
		return err
	}
	buf := viewBytes(&addr)
	clear(buf)
	copy(buf, version)
	_ = windows.UnmapViewOfFile(addr)
	return nil // h stays open: the name lives as long as this process
}

// publishedVersion is the version a running Windstream published, or "".
func publishedVersion() string {
	name, _ := windows.UTF16PtrFromString(runningSection)
	h, _, _ := procOpenFileMappingW.Call(windows.FILE_MAP_READ, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return ""
	}
	defer windows.CloseHandle(windows.Handle(h))
	addr, err := windows.MapViewOfFile(windows.Handle(h), windows.FILE_MAP_READ, 0, 0, runningSize)
	if err != nil {
		return ""
	}
	defer windows.UnmapViewOfFile(addr)
	buf := viewBytes(&addr)
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	if v := string(buf[:n]); n < len(buf) && plainVersion(v) {
		return v
	}
	return ""
}

// viewBytes is the mapped memory at *addr (an address from MapViewOfFile,
// which is not Go memory).
func viewBytes(addr *uintptr) []byte {
	return unsafe.Slice(*(**byte)(unsafe.Pointer(addr)), runningSize)
}

// plainVersion accepts what a version string is made of and nothing else.
func plainVersion(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '.', r == '-', r == '+':
		default:
			return false
		}
	}
	return true
}
