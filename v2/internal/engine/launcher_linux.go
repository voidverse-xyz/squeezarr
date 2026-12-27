package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The monitor and the worker enter the same launcher before server startup.
// The arguments are constructed locally by run. No RPC accepts this interface.
const (
	launcher         = "--squeezarr-media-child"
	isolationFailure = 125
	execFailure      = 126
	sourceFD         = 3
	scratchFD        = 4
	gpuLauncher      = "--squeezarr-gpu"
)

func IsLauncher() bool {
	return len(os.Args) > 1 && os.Args[1] == launcher
}

// Launch confines just the calling thread, then replaces the whole process.
// A successful exec never returns. Call os.Exit immediately on failure so the
// Go scheduler cannot reuse a partially restricted thread.
func Launch() int {
	runtime.LockOSThread()
	if !IsLauncher() || len(os.Args) < 6 || !filepath.IsAbs(os.Args[2]) {
		return execFailure
	}
	tool := os.Args[2]
	count, err := strconv.Atoi(os.Args[3])
	if err != nil || count < 0 || count > 3 {
		return execFailure
	}
	limit, err := strconv.ParseUint(os.Args[4], 10, 63)
	if err != nil || (count == 2) != (limit > 0) {
		return execFailure
	}
	args := os.Args[5:]
	var selected *selectedGPU
	env := childEnv()
	if tool == nvidiaSMI {
		if count != 0 || len(args) != 1 {
			return execFailure
		}
		selected, err = (hardware{id: args[0], backend: "nvenc"}).selectGPU()
		if err != nil {
			return execFailure
		}
		args = []string{"-q", "-x", "-i", selected.uuid}
	} else if args[0] == gpuLauncher {
		if (count != 2 && count != 1) || len(args) < 4 {
			return execFailure
		}
		selected, err = (hardware{id: args[1], backend: args[2]}).selectGPU()
		if err != nil {
			return execFailure
		}
		args, env = selected.configure(args[3:], env)
	}
	if err := confine(tool, count, limit, selected); err != nil {
		// Setup diagnostics only contain operation names and kernel errors.
		fmt.Fprintln(os.Stderr, err)
		return isolationFailure
	}
	unix.Exec(tool, append([]string{tool}, args...), env)
	return execFailure
}

func childEnv() []string {
	return []string{"LANG=C", "LC_ALL=C", "OMP_NUM_THREADS=1", "OPENBLAS_NUM_THREADS=1"}
}

func landlockVersion() (int, error) {
	version, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0, fmt.Errorf("Landlock ABI check: %w", errno)
	}
	// ABI 3 added truncate mediation. Older kernels cannot protect the input.
	if version < 3 {
		return int(version), fmt.Errorf("Landlock ABI %d requires upgrade to 3 or later", version)
	}
	return int(version), nil
}

func confine(tool string, files int, limit uint64, selected *selectedGPU) error {
	if unix.Geteuid() == 0 {
		return fmt.Errorf("non-root execution required")
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no new privileges: %w", err)
	}
	// Landlock does not revoke open descriptors. Only stdin, the two pipes
	// and the explicitly supplied file handles may survive the exec.
	if err := unix.CloseRange(uint(3+files), ^uint(0), unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return fmt.Errorf("close inherited handles: %w", err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: limit, Max: limit}); err != nil {
		return fmt.Errorf("file size limit: %w", err)
	}
	if err := restrictFiles(tool, files, selected); err != nil {
		return err
	}
	return restrictSyscalls(selected, files)
}

const filesystemRights = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
	unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR |
	unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
	unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
	unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
	unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
	unix.LANDLOCK_ACCESS_FS_MAKE_SYM | unix.LANDLOCK_ACCESS_FS_REFER |
	unix.LANDLOCK_ACCESS_FS_TRUNCATE

func restrictFiles(tool string, files int, selected *selectedGPU) error {
	abi, err := landlockVersion()
	if err != nil {
		return err
	}
	rights := uint64(filesystemRights)
	if selected != nil {
		pipe := files == 1 && selected.pipeOutput()
		if abi < 5 || files != 2 && !pipe && !(files == 0 && tool == nvidiaSMI && selected.backend == "nvenc") {
			return ErrIsolation
		}
		rights |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	rules, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&rights)), unsafe.Sizeof(rights), 0)
	if errno != 0 {
		return fmt.Errorf("Landlock ruleset: %w", errno)
	}
	defer unix.Close(int(rules))

	const read = unix.LANDLOCK_ACCESS_FS_READ_FILE
	const execute = read | unix.LANDLOCK_ACCESS_FS_EXECUTE
	// Debian runtime dependencies. The selected tool and dynamic loader are
	// the only executable files. Configuration and media directories are absent.
	if err := allowPath(rules, tool, execute); err != nil {
		return fmt.Errorf("media executable: %w", err)
	}
	for _, path := range []string{"/usr/lib", "/lib", "/etc/ld.so.cache"} {
		if err := allowPath(rules, path, read); err != nil && err != unix.ENOENT {
			return fmt.Errorf("runtime libraries: %w", err)
		}
	}
	for _, path := range []string{"/lib64/ld-linux-x86-64.so.2", "/lib/ld-linux-aarch64.so.1"} {
		if err := allowPath(rules, path, execute); err != nil && err != unix.ENOENT {
			return fmt.Errorf("runtime loader: %w", err)
		}
	}
	if selected != nil {
		if err := selected.allow(rules); err != nil {
			return err
		}
	}
	if files >= 1 {
		if err := allowFile(rules, sourceFD, read); err != nil {
			return fmt.Errorf("read source: %w", err)
		}
	}
	if files == 3 {
		// A comparison has two read-only inputs and an anonymous stats pipe.
		if err := allowFile(rules, scratchFD, read); err != nil {
			return err
		}
	}
	if files == 2 {
		// MP4 faststart reopens the same output for reading to move its
		// header. No operation on a different inode is permitted here.
		scratch := uint64(read | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE)
		if err := allowFile(rules, scratchFD, scratch); err != nil {
			return fmt.Errorf("write scratch: %w", err)
		}
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, rules, 0, 0); errno != 0 {
		return fmt.Errorf("Landlock enforcement: %w", errno)
	}
	return nil
}

func allowPath(rules uintptr, name string, access uint64) error {
	fd, err := unix.Open(name, unix.O_CLOEXEC|unix.O_PATH, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return allowFile(rules, fd, access)
}

func allowFile(rules uintptr, fd int, access uint64) error {
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
	_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, rules, unix.LANDLOCK_RULE_PATH_BENEATH,
		uintptr(unsafe.Pointer(&attr)), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
