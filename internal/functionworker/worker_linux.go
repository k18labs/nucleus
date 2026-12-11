//go:build linux && (amd64 || arm64)

package functionworker

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"github.com/landlock-lsm/go-landlock/landlock"
	"golang.org/x/sys/unix"
)

const protocolMagic = "K18WKR1\x00"

// Run is the sole worker entrypoint. It applies kernel restrictions before
// accepting artifact or manifest bytes, then speaks a bounded framed protocol.
func Run(stdin io.Reader, stdout io.Writer) error {
	if stdin == nil || stdout == nil {
		return ErrUnavailable
	}
	if err := setResourceLimits(); err != nil {
		return fmt.Errorf("resource limits: %w", err)
	}
	var nonce [32]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		return fmt.Errorf("worker nonce: %w", err)
	}
	if err := applyRestrictions(); err != nil {
		return fmt.Errorf("kernel restrictions: %w", err)
	}
	if err := sandboxAttestation(); err != nil {
		return fmt.Errorf("sandbox attestation: %w", err)
	}
	if err := runtimeProbe(); err != nil {
		return fmt.Errorf("runtime probe: %w", err)
	}
	if err := writeFull(stdout, []byte(protocolMagic)); err != nil {
		return ErrUnavailable
	}
	if err := writeFull(stdout, nonce[:]); err != nil {
		return ErrUnavailable
	}
	var echo [32]byte
	if _, err := io.ReadFull(stdin, echo[:]); err != nil || echo != nonce {
		return ErrUnavailable
	}
	artifact, err := readFrame(stdin, uint32(700<<10))
	if err != nil {
		return ErrUnavailable
	}
	manifest, err := readFrame(stdin, 8192)
	if err != nil {
		return ErrUnavailable
	}
	if err := Validate(context.Background(), artifact, manifest); err != nil {
		_ = writeResponse(stdout, 1, nil)
		return ErrInvocation
	}
	input, err := readFrame(stdin, MaxInputBytes)
	if err != nil {
		return ErrUnavailable
	}
	output, err := Execute(context.Background(), artifact, manifest, input)
	if err != nil {
		_ = writeResponse(stdout, 1, nil)
		return ErrInvocation
	}
	if err := writeResponse(stdout, 0, output); err != nil {
		return ErrUnavailable
	}
	return nil
}

// runtimeProbe executes a fixed, capability-free Core v1 module only after
// kernel restrictions and deny probes are active. The launcher sends no
// uploaded artifact until Run has completed this probe and emitted its nonce
// handshake, so incompatibility fails closed before untrusted code arrives.
func runtimeProbe() error {
	manifest := []byte(`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":2,"timeout_ms":100,"max_output_bytes":32,"max_host_calls":0}`)
	input := []byte(`{}`)
	output, err := Execute(context.Background(), probeModule, manifest, input)
	if err != nil || string(output) != string(input) {
		return ErrUnavailable
	}
	return nil
}

func sandboxAttestation() error {
	if len(os.Environ()) != 0 {
		return ErrUnavailable
	}
	fd, err := unix.Open("/etc/passwd", unix.O_RDONLY, 0)
	if err == nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	fd, err = unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err == nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err == nil {
		_ = unix.Close(pair[0])
		_ = unix.Close(pair[1])
		return ErrUnavailable
	}
	if err := unix.Exec("/bin/true", []string{"true"}, []string{}); err == nil {
		return ErrUnavailable
	}
	// The seccomp policy permits clone only for Go runtime threads. A child
	// process must be denied before the worker accepts the artifact protocol.
	pid, _, errno := unix.RawSyscall(unix.SYS_CLONE, 0, 0, 0)
	if errno == 0 {
		if pid == 0 {
			unix.RawSyscall(unix.SYS_EXIT, 127, 0, 0)
		} else {
			_, _ = unix.Wait4(int(pid), nil, 0, nil)
		}
		return ErrUnavailable
	}
	if errno != unix.EPERM && errno != unix.EACCES {
		return ErrUnavailable
	}
	return nil
}

func setResourceLimits() error {
	for _, item := range []struct {
		resource int
		value    uint64
	}{
		{unix.RLIMIT_CORE, 0}, {unix.RLIMIT_FSIZE, 0}, {unix.RLIMIT_NOFILE, 16}, {unix.RLIMIT_CPU, 7},
	} {
		r := unix.Rlimit{Cur: item.value, Max: item.value}
		if err := unix.Setrlimit(item.resource, &r); err != nil {
			return err
		}
	}
	return nil
}

func applyRestrictions() error {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return ErrUnavailable
	}
	runtime.GOMAXPROCS(1)
	if err := landlock.V7.Restrict(); err != nil {
		return err
	}
	if !seccomp.Supported() {
		return ErrUnavailable
	}
	return seccomp.LoadFilter(seccomp.Filter{NoNewPrivs: true, Flag: seccomp.FilterFlagTSync, Policy: workerPolicy()})
}

func readFrame(r io.Reader, max uint32) ([]byte, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	n := uint32(size[0]) | uint32(size[1])<<8 | uint32(size[2])<<16 | uint32(size[3])<<24
	if n > max {
		return nil, errors.New("frame too large")
	}
	data := make([]byte, n)
	_, err := io.ReadFull(r, data)
	return data, err
}

func writeResponse(w io.Writer, status byte, payload []byte) error {
	if len(payload) > int(MaxOutputLimit) {
		return ErrInvocation
	}
	var n uint32 = uint32(len(payload))
	frame := []byte{status, byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}
	if err := writeFull(w, frame); err != nil {
		return err
	}
	return writeFull(w, payload)
}

// writeFull completes protocol fields across legal short writes and treats a
// zero-progress write as io.ErrShortWrite, preventing truncated frames from
// being mistaken for valid protocol data.
func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if n < 0 || n > len(data) {
			return errors.New("invalid writer byte count")
		}
		data = data[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

const MaxOutputLimit = 1 << 20
