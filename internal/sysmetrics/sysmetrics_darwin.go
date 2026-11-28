package sysmetrics

import (
	"encoding/binary"
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// x/sys/unix has no Mach host calls, so host_statistics is reached from
// libSystem the way x/sys/unix reaches libc: a trampoline in
// sysmetrics_darwin.s and the runtime's libc call, with no cgo.

//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

var libc_mach_host_self_trampoline_addr, libc_host_statistics_trampoline_addr uintptr

//go:cgo_import_dynamic libc_mach_host_self mach_host_self "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_host_statistics host_statistics "/usr/lib/libSystem.B.dylib"

// hostPort is taken once: each mach_host_self call adds a reference to it.
var hostPort = sync.OnceValue(func() uintptr {
	r, _, _ := syscall_syscall6(libc_mach_host_self_trampoline_addr, 0, 0, 0, 0, 0, 0)
	return r
})

const hostCPULoadInfo = 3 // HOST_CPU_LOAD_INFO: ticks [user, system, idle, nice]

func readCPU() (cpuTicks, error) {
	var ticks [4]uint32
	count := uint32(len(ticks))
	kr, _, _ := syscall_syscall6(libc_host_statistics_trampoline_addr, hostPort(), hostCPULoadInfo,
		uintptr(unsafe.Pointer(&ticks)), uintptr(unsafe.Pointer(&count)), 0, 0)
	if int32(kr) != 0 {
		return cpuTicks{}, fmt.Errorf("host_statistics: kern_return %d", int32(kr))
	}
	var t cpuTicks
	for _, n := range ticks {
		t.total += uint64(n)
	}
	t.idle = uint64(ticks[2])
	return t, nil
}

// readMem counts as used what Activity Monitor's "Memory Used" does: all
// pages but free, speculative, file-backed and purgeable ones.
func readMem() (used, total uint64, err error) {
	if total, err = unix.SysctlUint64("hw.memsize"); err != nil {
		return 0, 0, err
	}
	page, err := unix.SysctlUint32("vm.pagesize")
	if err != nil {
		return 0, 0, err
	}
	var free uint64
	for _, name := range []string{"vm.page_free_count", "vm.page_speculative_count", "vm.page_pageable_external_count", "vm.page_purgeable_count"} {
		n, err := sysctlCount(name)
		if err != nil {
			return 0, 0, err
		}
		free += n
	}
	return usedOf(total, free*uint64(page)), total, nil
}

// sysctlCount reads a page count, which macOS keeps in 4 or 8 bytes by name.
func sysctlCount(name string) (uint64, error) {
	b, err := unix.SysctlRaw(name)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	switch len(b) {
	case 4:
		return uint64(binary.LittleEndian.Uint32(b)), nil
	case 8:
		return binary.LittleEndian.Uint64(b), nil
	}
	return 0, fmt.Errorf("%s: %d bytes", name, len(b))
}
