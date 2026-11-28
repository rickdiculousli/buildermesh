package sysmetrics

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// x/sys/windows wraps neither call, so they come from kernel32 directly.
var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
)

func ft(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }

// readCPU counts in 100 ns units; kernel time already includes idle time.
func readCPU() (cpuTicks, error) {
	var idle, kernel, user windows.Filetime
	r, _, err := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	if r == 0 {
		return cpuTicks{}, err
	}
	return cpuTicks{idle: ft(idle), total: ft(kernel) + ft(user)}, nil
}

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	Length, MemoryLoad                  uint32
	TotalPhys, AvailPhys                uint64
	TotalPageFile, AvailPageFile        uint64
	TotalVirtual, AvailVirtual, AvailEx uint64
}

func readMem() (used, total uint64, err error) {
	m := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, 0, err
	}
	return usedOf(m.TotalPhys, m.AvailPhys), m.TotalPhys, nil
}

func readDisk(path string) (used, total uint64, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	var avail, free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &total, &free); err != nil {
		return 0, 0, err
	}
	return usedOf(total, free), total, nil
}
