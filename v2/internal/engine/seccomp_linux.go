package engine

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Landlock controls opening and moving files. Older supported ABIs do not
// cover network sockets or all metadata writes. Media tools need neither.
func restrictSyscalls(selected *selectedGPU, files int) error {
	deny := []uint32{
		unix.SYS_SOCKET, unix.SYS_SOCKETPAIR, unix.SYS_IO_URING_SETUP,
		unix.SYS_PTRACE, unix.SYS_PIDFD_GETFD, unix.SYS_PROCESS_VM_WRITEV, unix.SYS_PROCESS_VM_READV,
		unix.SYS_FCHMOD, unix.SYS_FCHMODAT, unix.SYS_FCHMODAT2,
		unix.SYS_FCHOWN, unix.SYS_FCHOWNAT, unix.SYS_UTIMENSAT,
		unix.SYS_SETXATTR, unix.SYS_LSETXATTR, unix.SYS_FSETXATTR,
		unix.SYS_REMOVEXATTR, unix.SYS_LREMOVEXATTR, unix.SYS_FREMOVEXATTR,
		unix.SYS_SETXATTRAT, unix.SYS_REMOVEXATTRAT,
	}
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
		// Legacy x86-64 syscalls absent from the arm64 ABI.
		deny = append(deny, 57, 58)                    // fork, vfork
		deny = append(deny, 90, 92, 94, 132, 235, 261) // chmod, chown, lchown, utime, utimes, futimesat
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return fmt.Errorf("unsupported sandbox architecture")
	}

	// seccomp_data starts with a 32-bit syscall number and a 32-bit arch.
	// Reject foreign ABIs, including the x32 syscall range, before comparing
	// syscall numbers. Each successful comparison returns EPERM.
	const load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const result = unix.BPF_RET | unix.BPF_K
	filter := []unix.SockFilter{
		{Code: load, K: 4},
		{Code: equal, K: arch, Jt: 1},
		{Code: result, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: load, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K, K: 1 << 30, Jf: 1},
		{Code: result, K: unix.SECCOMP_RET_KILL_PROCESS},

		// Permit encoder threads but never a child process which could
		// outlive cancellation with a writable scratch descriptor. glibc
		// falls back to clone if clone3 is reported as unavailable.
		{Code: equal, K: unix.SYS_CLONE3, Jf: 1},
		{Code: result, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: equal, K: unix.SYS_CLONE, Jf: 4},
		{Code: load, K: 16}, // low word of args[0] (clone flags)
		{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, K: unix.CLONE_THREAD, Jf: 1},
		{Code: result, K: unix.SECCOMP_RET_ALLOW},
		{Code: result, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
	}
	if selected == nil {
		deny = append(deny, unix.SYS_IOCTL)
	} else {
		check := gpuIOCTL(selected.backend, files)
		filter = append(filter, unix.SockFilter{Code: equal, K: unix.SYS_IOCTL, Jf: uint8(len(check))})
		filter = append(filter, check...)
	}
	for _, number := range deny {
		filter = append(filter,
			unix.SockFilter{Code: equal, K: number, Jf: 1},
			unix.SockFilter{Code: result, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)},
		)
	}
	filter = append(filter, unix.SockFilter{Code: result, K: unix.SECCOMP_RET_ALLOW})
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&program)), 0, 0)
	runtime.KeepAlive(filter)
	if err != nil {
		return fmt.Errorf("seccomp enforcement: %w", err)
	}
	return nil
}

// Landlock mediates the approved device inodes. Seccomp independently
// restricts ioctl families and excludes stdio and inherited media handles.
func gpuIOCTL(backend string, files int) []unix.SockFilter {
	const load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const result = unix.BPF_RET | unix.BPF_K
	const denied = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	allow := unix.SockFilter{Code: result, K: unix.SECCOMP_RET_ALLOW}
	deny := unix.SockFilter{Code: result, K: denied}
	check := []unix.SockFilter{
		{Code: load, K: 16},
		{Code: unix.BPF_JMP | unix.BPF_JGT | unix.BPF_K, K: uint32(files + 2), Jt: 1},
		deny,
		{Code: load, K: 24},
	}
	family := uint32('d' << 8)
	switch backend {
	case "qsv", "vaapi":
	case "nvenc":
		// NVIDIA RM uses type 'F'. UVM uses plain request numbers
		// and two initialization commands instead of Linux _IO macros.
		family = 'F' << 8
		// Initialization, GPU/channel registration and memory operations
		// from uvm_linux_ioctl.h and uvm_ioctl.h. No debugging, monitoring
		// or cross-process memory requests.
		for _, request := range []uint32{
			0x30000001, 0x30000002, 25, 26, 27, 28, 33, 34, 35, 37, 38, 39, 42, 43, 44, 45, 46, 47,
			51, 65, 66, 68, 69, 70, 71, 72, 73, 74, 75, 78, 82, 83, 84, 85,
		} {
			check = append(check, unix.SockFilter{Code: equal, K: request, Jf: 1}, allow)
		}
	default:
		return []unix.SockFilter{deny}
	}
	return append(check,
		unix.SockFilter{Code: unix.BPF_ALU | unix.BPF_AND | unix.BPF_K, K: 0xff00},
		unix.SockFilter{Code: equal, K: family, Jf: 1}, allow, deny)
}
