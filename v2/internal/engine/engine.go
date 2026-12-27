// Package engine runs the operator's local FFmpeg and FFprobe in restricted
// processes. Filesystem discovery, path ownership and publication remain with
// the caller. Media tools only see the handles for their current attempt.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/media"
)

const (
	sourceName          = "/proc/self/fd/3"
	scratchName         = "/proc/self/fd/4"
	probeLimit          = 8 << 20
	probeTimeout        = 30 * time.Second
	verificationTimeout = 6 * time.Hour
	encodeTimeout       = 72 * time.Hour
)

var (
	ErrIsolation        = errors.New("media isolation unavailable (requires non-root Linux, Landlock ABI 3+, /proc and seccomp)")
	ErrUnavailable      = errors.New("media tool unavailable")
	ErrInvalidSource    = errors.New("expected a read-only regular source")
	ErrInvalidScratch   = errors.New("expected empty private write-only scratch")
	ErrInvalidPlan      = errors.New("invalid media plan")
	ErrInvalidMedia     = errors.New("media verification failed")
	ErrEncode           = errors.New("encode failed")
	errHardwareInit     = fmt.Errorf("%w: hardware initialization", ErrEncode)
	errDevicePermission = fmt.Errorf("%w: device permission", ErrUnavailable)
	ErrOutputLimit      = errors.New("media output limit reached")
	ErrStorage          = errors.New("media storage unavailable")
)

// Engine accepts operator configuration only. The zero value uses the binaries
// installed by the container image. No job can choose an executable.
type Engine struct {
	FFmpeg  string
	FFprobe string
}

// Plan contains only the output options from media.BuildPlan and the local
// storage budget. Reaching the budget is treated as a partial write.
type Plan struct {
	Flags    []string
	Format   string
	MaxBytes int64
	DeviceID string
}

// Probe reads only an already-open file. Frame counting runs a full decode and
// uses a separate timeout. Never accept an incomplete JSON report on failure.
func (e Engine) Probe(ctx context.Context, source *os.File, countFrames bool) (json.RawMessage, error) {
	args := []string{"-v", "error", "-protocol_whitelist", "file", "-show_format",
		"-show_streams", "-show_chapters", "-show_data_hash", "sha256", "-of", "json"}
	if countFrames {
		return e.probeDecoded(ctx, source, args)
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	output := &boundedBuffer{remaining: probeLimit}
	if err := e.probeCommand().run(ctx, []*os.File{source}, 0, append(args, sourceName), output); err != nil {
		return nil, err
	}
	if !json.Valid(output.buf.Bytes()) {
		return nil, ErrInvalidMedia
	}
	return output.buf.Bytes(), nil
}

// Encode never publishes anything. The caller must create scratch with
// O_WRONLY|O_CREATE|O_EXCL in a private staging directory and retire it on
// failure. Both descriptors remain owned by the caller. Progress runs on a
// reader goroutine and must return promptly.
func (e Engine) Encode(ctx context.Context, source, scratch *os.File, plan Plan, progress func(Progress)) error {
	muxers := []string{"matroska", "mp4", "mov", "mpegts", "avi", "asf", "flv", "webm"}
	if !slices.Contains(muxers, plan.Format) || plan.MaxBytes <= 0 {
		return ErrInvalidPlan
	}
	flags, gpu, err := media.EncoderArgs(plan.Flags)
	if err != nil || !slices.Contains(flags, "-map") || !slices.Contains(flags, "-c") {
		return ErrInvalidPlan
	}
	var device hardware
	for _, encoder := range media.RequiredEncoders(plan.Flags) {
		if _, allowed := sampleFor(encoder); !allowed {
			return ErrInvalidPlan
		}
		if backend := media.Backend(encoder); backend != "cpu" {
			if !gpu || device.id != "" || !media.ValidDeviceID(plan.DeviceID) {
				return ErrInvalidPlan
			}
			device = hardware{id: plan.DeviceID, backend: backend}
		}
	}
	if gpu != (device.id != "") || plan.DeviceID != device.id {
		return ErrInvalidPlan
	}
	ctx, cancel := context.WithTimeout(ctx, encodeTimeout)
	defer cancel()
	parser := progressParser{notify: progress}
	lines := lineWriter{consume: parser.accept}
	err = e.encodeVideo(ctx, source, scratch, plan, device, flags, nil, &lines)
	if err != nil {
		return err
	}
	info, err := scratch.Stat()
	if err != nil {
		return fmt.Errorf("%w: scratch stat", ErrStorage)
	}
	if !parser.ended || info.Size() == 0 {
		return ErrEncode
	}
	if info.Size() >= plan.MaxBytes {
		// An exact limit may signify a partial write even after a clean exit.
		return ErrOutputLimit
	}
	if err := scratch.Sync(); err != nil {
		return fmt.Errorf("%w: scratch flush", ErrStorage)
	}
	return nil
}

type command struct {
	binary          string
	probe           bool
	pipeIn, pipeOut *os.File
}

func (e Engine) probeCommand() command {
	return command{binary: resolve(e.FFprobe, "ffprobe"), probe: true}
}

func (e Engine) encodeCommand() command {
	return command{binary: resolve(e.FFmpeg, "ffmpeg")}
}

func resolve(configured, name string) string {
	if configured == "" || configured == name {
		return "/usr/bin/" + name
	}
	return configured
}

func validateHandles(files []*os.File) error {
	var source unix.Stat_t
	for i, file := range files {
		failure, access := ErrInvalidSource, unix.O_RDONLY
		if i == 1 {
			failure, access = ErrInvalidScratch, unix.O_WRONLY
		}
		if file == nil {
			return failure
		}
		flags, err := unix.FcntlInt(file.Fd(), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_ACCMODE != access || flags&(unix.O_PATH|unix.O_APPEND) != 0 {
			return failure
		}
		var info unix.Stat_t
		if err := unix.Fstat(int(file.Fd()), &info); err != nil {
			return fmt.Errorf("%w: media descriptor stat", ErrStorage)
		}
		if info.Mode&unix.S_IFMT != unix.S_IFREG {
			return failure
		}
		if i == 0 {
			source = info
			continue
		}
		// Local scratch may be a private, unnamed O_TMPFILE. Remote spools
		// have exactly one name. Neither may alias another existing path.
		if info.Nlink > 1 || info.Size != 0 || info.Mode&0o022 != 0 || (source.Dev == info.Dev && source.Ino == info.Ino) {
			return failure
		}
	}
	return nil
}

func (c command) encode(ctx context.Context, source, scratch *os.File, limit int64, args []string, stdout io.Writer, device hardware) error {
	if device.id != "" {
		args = append([]string{gpuLauncher, device.id, device.backend}, args...)
	}
	return c.run(ctx, []*os.File{source, scratch}, limit, args, stdout)
}

func (c command) run(ctx context.Context, files []*os.File, limit int64, args []string, stdout io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(c.binary) {
		return ErrUnavailable
	}
	if len(files) == 3 && limit == 0 {
		if err := validateComparison(files); err != nil {
			return err
		}
	} else if err := validateHandles(files); err != nil {
		return err
	}
	if unix.Access(c.binary, unix.X_OK) != nil {
		return ErrUnavailable
	}
	self, err := os.Executable()
	if err != nil {
		return ErrIsolation
	}
	dir, err := os.MkdirTemp("", "squeezarr-media-")
	if err != nil {
		return ErrStorage
	}
	defer os.Remove(dir)

	launch := []string{launcher, c.binary, strconv.Itoa(len(files)), strconv.FormatInt(limit, 10)}
	cmd := exec.CommandContext(ctx, self, append(launch, args...)...)
	cmd.Dir = dir
	cmd.Env = childEnv()
	cmd.ExtraFiles = files
	output := checkedWriter{writer: stdout}
	cmd.Stdout = &output
	if c.pipeIn != nil {
		cmd.Stdin = c.pipeIn
	}
	if c.pipeOut != nil {
		cmd.Stdout = c.pipeOut
	}
	var diagnostic stderrSummary
	cmd.Stderr = &diagnostic
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 3 * time.Second
	err = cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cmd.ProcessState == nil {
		return ErrUnavailable
	}
	switch cmd.ProcessState.ExitCode() {
	case isolationFailure:
		return ErrIsolation
	case execFailure:
		return ErrUnavailable
	}
	// A rejected report closes the pipe and may also cause a child exit
	// failure. Preserve the parser error even when os/exec prefers ExitError.
	if output.err != nil {
		return output.err
	}
	if err != nil || (c.probe && diagnostic.n != 0) {
		diagnostic.gpu = len(args) > 0 && args[0] == gpuLauncher
		return diagnostic.classify(c.probe, cmd.ProcessState.Sys().(syscall.WaitStatus))
	}
	return nil
}

// stderr can contain private filenames and arbitrary metadata. Keep only a
// short prefix for classification, and never forward raw tool text.
type stderrSummary struct {
	gpu  bool
	data [8192]byte
	n    int
}

func (s *stderrSummary) Write(p []byte) (int, error) {
	s.n += copy(s.data[s.n:], p)
	return len(p), nil
}

func (s *stderrSummary) classify(probe bool, status syscall.WaitStatus) error {
	// A killed or crashed tool cannot establish that its input is invalid.
	// Context cancellation and parser failures already took priority above.
	if status.Signaled() {
		if status.Signal() == syscall.SIGXFSZ {
			return ErrOutputLimit
		}
		return ErrUnavailable
	}
	message := strings.ToLower(string(s.data[:s.n]))
	if s.gpu {
		// Mesa's optional CPU and DRM metadata probes can both fail under
		// Landlock, even on successful encodes. Keep real storage errors.
		message = strings.ReplaceAll(message, "permission denied\namdgpu: drmgetdevice2 failed.\n", "")
		if strings.Contains(message, "permission denied") && (strings.Contains(message, "/dev/dri/") || strings.Contains(message, "/dev/nvidia") || strings.Contains(message, "device creation failed")) {
			return errDevicePermission
		}
		for _, text := range []string{"device creation failed", "no usable encoding entrypoint", "no usable encoding profile", "failed to initialise vaapi", "failed to initialize", "error while opening encoder", "cannot load libcuda", "no va display"} {
			if strings.Contains(message, text) {
				return errHardwareInit
			}
		}
	}
	if strings.Contains(message, "file too large") {
		return ErrOutputLimit
	}
	for _, text := range []string{"input/output error", "host is down", "no space left", "read-only file system",
		"permission denied", "stale file handle", "no such file", "timed out", "network is unreachable"} {
		if strings.Contains(message, text) {
			return ErrStorage
		}
	}
	if probe {
		return ErrInvalidMedia
	}
	return ErrEncode
}

type checkedWriter struct {
	writer io.Writer
	err    error
}

func (w *checkedWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.err = err
	return n, err
}

type boundedBuffer struct {
	buf       bytes.Buffer
	remaining int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.remaining {
		return 0, ErrOutputLimit
	}
	b.remaining -= len(p)
	return b.buf.Write(p)
}
