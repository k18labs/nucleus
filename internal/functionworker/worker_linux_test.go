//go:build linux && (amd64 || arm64)

package functionworker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/functionabi"
	"golang.org/x/sys/unix"
)

func TestIsolatedWorkerRoundTripAndTimeout(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	worker := buildWorker(t)
	input := []byte(`{"message":"isolated"}`)
	out, err := invokeWithPath(context.Background(), worker, echoModule, invocationManifest(512, 1000), input)
	if err != nil || string(out) != string(input) {
		t.Fatalf("isolated echo = %q, %v", out, err)
	}
	if _, err := invokeWithPath(context.Background(), worker, loopModule, invocationManifest(512, 1000), []byte(`{}`)); !errors.Is(err, ErrInvocation) {
		t.Fatalf("isolated timeout = %v", err)
	}
}

func TestWorkerCgroupRequiresDelegatedMemoryController(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu pids"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte("cpu memory pids"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := createWorkerCgroupWithName(root, DefaultWorkerMemoryLimit, func() (string, error) { return "worker-test", nil }); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing memory controller error=%v, want unavailable", err)
	}
}

func TestWorkerCgroupConfiguresAndRemovesLimit(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory pids"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte("cpu memory pids"), 0o600); err != nil {
		t.Fatal(err)
	}
	group, err := createWorkerCgroupWithName(root, 128<<20, func() (string, error) { return "worker-test", nil })
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(group.Path, "memory.max")); err != nil || string(got) != "134217728" {
		t.Fatalf("memory.max=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(group.Path, "memory.oom.group")); err != nil || string(got) != "1" {
		t.Fatalf("memory.oom.group=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "cgroup.subtree_control")); err != nil || string(got) != "cpu memory pids" {
		t.Fatalf("parent controller state changed: %q err=%v", got, err)
	}
	if err := group.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(group.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cgroup remains after removal: %v", err)
	}
}

func TestWorkerCgroupVerifyProcess(t *testing.T) {
	group := &workerCgroup{Path: "/tmp/nucleus-worker-test", File: os.NewFile(uintptr(0), "fake")}
	if err := group.VerifyProcess(0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("invalid pid error=%v", err)
	}
	_ = group.File.Close()
}

func TestHasUnifiedCgroupPathRequiresExactWorkerPlacement(t *testing.T) {
	const expected = "/system.slice/nucleus/workers/nucleus-worker-a1b2"
	for _, tc := range []struct {
		name string
		data string
		want bool
	}{
		{name: "exact unified path", data: "0::" + expected, want: true},
		{name: "different hierarchy only", data: "2:memory:" + expected, want: false},
		{name: "same basename elsewhere", data: "0::/system.slice/other/nucleus-worker-a1b2", want: false},
		{name: "expected path is prefix", data: "0::" + expected + "/child", want: false},
		{name: "expected name is path component", data: "0::/system.slice/nucleus/workers/x-nucleus-worker-a1b2-y", want: false},
		{name: "no unified hierarchy", data: "1:name=systemd:/system.slice/nucleus/workers/nucleus-worker-a1b2", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasUnifiedCgroupPath(tc.data, expected); got != tc.want {
				t.Fatalf("hasUnifiedCgroupPath(%q) = %v, want %v", tc.data, got, tc.want)
			}
		})
	}
}

func TestWorkerProtocolWritersHandleShortWrites(t *testing.T) {
	var frame shortProgressWriter
	frame.max = 2
	if err := writeFrame(&frame, []byte("payload")); err != nil {
		t.Fatalf("writeFrame with short writes: %v", err)
	}
	wantFrame := []byte{7, 0, 0, 0, 'p', 'a', 'y', 'l', 'o', 'a', 'd'}
	if !bytes.Equal(frame.buffer.Bytes(), wantFrame) {
		t.Fatalf("writeFrame bytes = %x, want %x", frame.buffer.Bytes(), wantFrame)
	}
	var response shortProgressWriter
	response.max = 1
	if err := writeResponse(&response, 0, []byte("{}")); err != nil {
		t.Fatalf("writeResponse with short writes: %v", err)
	}
	if want := []byte{0, 2, 0, 0, 0, '{', '}'}; !bytes.Equal(response.buffer.Bytes(), want) {
		t.Fatalf("writeResponse bytes = %x, want %x", response.buffer.Bytes(), want)
	}
}

func TestWorkerProtocolWritersRejectZeroProgress(t *testing.T) {
	writer := shortProgressWriter{zero: true}
	if err := writeFull(&writer, []byte("x")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("writeFull zero-progress error = %v, want io.ErrShortWrite", err)
	}
	if err := writeFrame(&writer, []byte("payload")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("writeFrame zero-progress error = %v, want io.ErrShortWrite", err)
	}
	if err := writeResponse(&writer, 0, []byte("{}")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("writeResponse zero-progress error = %v, want io.ErrShortWrite", err)
	}
}

type shortProgressWriter struct {
	buffer bytes.Buffer
	max    int
	zero   bool
}

func (w *shortProgressWriter) Write(p []byte) (int, error) {
	if w.zero {
		return 0, nil
	}
	if w.max > 0 && len(p) > w.max {
		p = p[:w.max]
	}
	return w.buffer.Write(p)
}

func TestWorkerCgroupKernelPlacement(t *testing.T) {
	root := os.Getenv("NUCLEUS_TEST_CGROUP_ROOT")
	if root == "" {
		t.Skip("set NUCLEUS_TEST_CGROUP_ROOT to an isolated delegated cgroup parent")
	}
	if got := configuredCgroupRoot(); got != root {
		t.Fatalf("configured cgroup root=%q, want %q", got, root)
	}
	group, err := createWorkerCgroupWithName(root, 128<<20, randomCgroupName)
	if err != nil {
		t.Fatalf("create delegated worker cgroup: %+v root=%q configured=%q", err, root, configuredCgroupRoot())
	}
	defer group.Remove()
	cmd := exec.Command("/bin/sleep", "1")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(group.File.Fd())}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := group.VerifyProcess(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestIsolatedWorkerWithDelegatedCgroup(t *testing.T) {
	root := os.Getenv("NUCLEUS_TEST_CGROUP_ROOT")
	if root == "" {
		t.Skip("set NUCLEUS_TEST_CGROUP_ROOT to a service-owned delegated cgroup directory")
	}
	if got := configuredCgroupRoot(); got != root {
		t.Fatalf("configured cgroup root=%q, want %q", got, root)
	}
	worker := buildWorker(t)
	input := []byte(`{"message":"delegated"}`)
	output, err := invokeWithPath(context.Background(), worker, echoModule, invocationManifest(512, 1000), input)
	if err != nil {
		t.Fatalf("invoke through delegated worker cgroup: %v", err)
	}
	if !bytes.Equal(output, input) {
		t.Fatalf("delegated worker output=%q, want %q", output, input)
	}
}

func TestIsolatedWorkerMemoryLimitUnderDelegatedCgroup(t *testing.T) {
	root := os.Getenv("NUCLEUS_TEST_CGROUP_ROOT")
	if root == "" {
		t.Skip("set NUCLEUS_TEST_CGROUP_ROOT to an isolated delegated cgroup parent")
	}
	if got := configuredCgroupRoot(); got != root {
		t.Fatalf("configured cgroup root=%q, want %q", got, root)
	}
	group, err := createWorkerCgroup(root, 64<<20)
	if err != nil {
		t.Fatalf("create delegated memory-limit cgroup: %v", err)
	}
	defer group.Remove()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWorkerCgroupAllocationProbe$", "--", "allocation-probe")
	cmd.Env = append(os.Environ(), "NUCLEUS_CGROUP_ALLOCATION_PROBE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL, UseCgroupFD: true, CgroupFD: int(group.File.Fd())}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := group.VerifyProcess(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("allocation probe placement: %v", err)
	}
	waitErr := cmd.Wait()
	if waitErr == nil {
		t.Fatal("allocation probe survived beyond the 64 MiB cgroup limit")
	}
	if got, err := os.ReadFile(filepath.Join(group.Path, "memory.events")); err == nil {
		fields := strings.Fields(string(got))
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i] == "oom_kill" && fields[i+1] != "0" {
				return
			}
		}
	}
	t.Fatalf("worker exited after oversized allocation without an observed cgroup oom_kill (exit error %v)", waitErr)
}

func TestWorkerCgroupAllocationProbe(t *testing.T) {
	if os.Getenv("NUCLEUS_CGROUP_ALLOCATION_PROBE") != "1" {
		t.Skip("internal cgroup allocation probe")
	}
	// Keep touching each page so the kernel must charge the allocations to
	// this process's cgroup. Allocation stays bounded to 128 MiB.
	const allocation = 128 << 20
	data := make([]byte, allocation)
	for i := 0; i < len(data); i += 4096 {
		data[i] = byte(i)
	}
	time.Sleep(250 * time.Millisecond)
	runtime.KeepAlive(data)
}

func TestWorkerParentDeathProbe(t *testing.T) {
	if os.Getenv("NUCLEUS_PARENT_DEATH_PROBE") != "1" {
		t.Skip("internal parent-death probe")
	}
	marker := os.Getenv("NUCLEUS_PARENT_DEATH_MARKER")
	if marker == "" {
		t.Fatal("missing parent-death marker path")
	}
	worker := writeFakeWorker(t, "#!/bin/sh\necho $$ > "+strconv.Quote(marker)+"\nexec /bin/sleep 30\n")
	_, _ = invokeWithPath(context.Background(), worker, echoModule, invocationManifest(512, 5000), []byte(`{}`))
	select {}
}

func TestIsolatedWorkerBoundsInfiniteStartFunction(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	worker := buildWorker(t)
	started := time.Now()
	if _, err := invokeWithPath(context.Background(), worker, startLoopModule, invocationManifest(512, 1000), []byte(`{}`)); !errors.Is(err, ErrInvocation) {
		t.Fatalf("isolated looping start function error = %v, want bounded invocation failure", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("isolated start function did not stop promptly: %s", time.Since(started))
	}
}

func TestLauncherReturnsWhenWorkerCrashes(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	marker := filepath.Join(t.TempDir(), "worker-pid")
	worker := writeFakeWorker(t, "#!/bin/sh\nprintf 'K18WKR1\\000'\nhead -c 32 /dev/zero\ndd bs=32 count=1 of=/dev/null 2>/dev/null\necho $$ > "+strconv.Quote(marker)+"\nkill -SEGV $$\n")
	started := time.Now()
	if _, err := invokeWithPath(context.Background(), worker, echoModule, invocationManifest(512, 1000), []byte(`{}`)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("crashed worker error = %v, want unavailable", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("launcher did not return promptly after worker crash")
	}
	data := waitForFile(t, marker)
	var pid int
	if _, err := fmt.Sscanf(string(data), "%d", &pid); err != nil || pid <= 0 {
		t.Fatalf("invalid crashed worker PID %q: %v", data, err)
	}
	if !processExited(pid) {
		t.Fatalf("crashed worker process %d remains unreaped or running", pid)
	}
}

func TestLauncherKillsWorkerThatHangsAfterSuccessFrame(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	marker := filepath.Join(t.TempDir(), "worker-pid")
	script := "#!/usr/bin/python3\n" +
		"import os, struct, sys, time\n" +
		"r, w = sys.stdin.buffer, sys.stdout.buffer\n" +
		"w.write(b'K18WKR1\\0' + b'N' * 32); w.flush()\n" +
		"if r.read(32) != b'N' * 32: sys.exit(2)\n" +
		"def frame():\n" +
		" n = struct.unpack('<I', r.read(4))[0]\n" +
		" return r.read(n)\n" +
		"frame(); frame(); frame()\n" +
		"w.write(bytes([0]) + struct.pack('<I', 2) + b'{}'); w.flush()\n" +
		"open(" + strconv.Quote(marker) + ", 'w').write(str(os.getpid()))\n" +
		"time.sleep(30)\n"
	worker := writeFakeWorker(t, script)
	started := time.Now()
	if _, err := invokeWithPath(context.Background(), worker, echoModule, invocationManifest(512, 100), []byte(`{}`)); !errors.Is(err, ErrInvocation) {
		t.Fatalf("worker hanging after success frame error = %v, want bounded invocation failure", err)
	}
	if time.Since(started) > time.Second {
		t.Fatalf("launcher exceeded worker deadline while waiting for EOF: %s", time.Since(started))
	}
	data := waitForFile(t, marker)
	var pid int
	if _, err := fmt.Sscanf(string(data), "%d", &pid); err != nil || pid <= 0 {
		t.Fatalf("invalid hanging worker PID %q: %v", data, err)
	}
	if !processExited(pid) {
		t.Fatalf("hanging worker process %d remains running after deadline", pid)
	}
}

func TestWorkerHandshakeRequiresSandboxAttestation(t *testing.T) {
	worker := buildWorker(t)
	cmd := exec.Command(worker, "--launch")
	cmd.Env = []string{}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stdin = strings.NewReader("\x00\x00\x00\x00") // Worker must not reach the protocol before isolation attestation.
	if err := cmd.Run(); err == nil {
		t.Fatal("worker unexpectedly accepted an incomplete invocation")
	}
	if !bytes.HasPrefix(stdout.Bytes(), []byte(protocolMagic)) {
		t.Fatalf("worker did not pass filesystem/network/exec isolation attestation before handshake: %x", stdout.Bytes())
	}
}

func TestIsolatedWorkerParentCancellation(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	worker := buildWorker(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := invokeWithPath(ctx, worker, loopModule, invocationManifest(512, 5000), []byte(`{}`))
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrInvocation) {
			t.Fatalf("cancelled invocation error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled worker did not stop and reap promptly")
	}
}

func TestLauncherCancellationDuringStartupAndFraming(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	t.Run("never handshakes", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "started")
		worker := writeFakeWorker(t, "#!/bin/sh\n/bin/sleep 30 &\necho started > "+strconv.Quote(marker)+"\nwait\n")
		assertCancelledLauncherReturns(t, worker, marker, echoModule)
	})
	t.Run("stops reading frames", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "reading-stopped")
		script := "#!/bin/sh\nprintf 'K18WKR1\\000'\n/usr/bin/head -c 32 /dev/zero\n/usr/bin/dd bs=32 count=1 of=/dev/null 2>/dev/null\necho stopped > " + strconv.Quote(marker) + "\n/bin/sleep 30 &\nwait\n"
		worker := writeFakeWorker(t, script)
		artifact := make([]byte, functionabi.MaxArtifactBytes)
		copy(artifact, []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0})
		assertCancelledLauncherReturns(t, worker, marker, artifact)
	})
}

func TestLauncherEnforcesPerProcessWorkerCapacity(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	const capacity = MaxConcurrentWorkers
	var cancels []context.CancelFunc
	results := make([]chan error, capacity)
	for i := 0; i < capacity; i++ {
		marker := filepath.Join(t.TempDir(), "started")
		worker := writeFakeWorker(t, "#!/bin/sh\n/bin/sleep 30 &\necho started > "+strconv.Quote(marker)+"\nwait\n")
		ctx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		results[i] = make(chan error, 1)
		go func(result chan error, worker string) {
			_, err := invokeWithPath(ctx, worker, echoModule, invocationManifest(512, 5000), []byte(`{}`))
			result <- err
		}(results[i], worker)
		waitForMarker(t, marker)
	}
	worker := writeFakeWorker(t, "#!/bin/sh\nexit 1\n")
	if _, err := invokeWithPath(context.Background(), worker, echoModule, invocationManifest(512, 5000), []byte(`{}`)); !errors.Is(err, ErrCapacity) {
		t.Fatalf("over-capacity invocation error = %v", err)
	}
	for _, cancel := range cancels {
		cancel()
	}
	for _, result := range results {
		select {
		case err := <-result:
			if !errors.Is(err, ErrInvocation) {
				t.Errorf("cancelled worker error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("worker did not stop after capacity test cancellation")
		}
	}
}

func TestLauncherReleasesCapacityAfterCancelledWorkers(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	worker := buildWorker(t)
	cancels := make([]context.CancelFunc, MaxConcurrentWorkers)
	results := make([]chan error, MaxConcurrentWorkers)
	for i := range results {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		results[i] = make(chan error, 1)
		go func(result chan error) {
			_, err := invokeWithPath(ctx, worker, loopModule, invocationManifest(512, 5000), []byte(`{}`))
			result <- err
		}(results[i])
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(workerSlots) != MaxConcurrentWorkers && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(workerSlots) != MaxConcurrentWorkers {
		for _, cancel := range cancels {
			cancel()
		}
		t.Fatalf("only %d of %d worker slots became active", len(workerSlots), MaxConcurrentWorkers)
	}
	for _, cancel := range cancels {
		cancel()
	}
	for _, result := range results {
		select {
		case err := <-result:
			if !errors.Is(err, ErrInvocation) {
				t.Errorf("cancelled worker returned %v, want invocation cancellation", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("cancelled worker did not release its slot")
		}
	}
	if got := len(workerSlots); got != 0 {
		t.Fatalf("worker slots after cancellation = %d, want 0", got)
	}
	out, err := invokeWithPath(context.Background(), worker, echoModule, invocationManifest(512, 1000), []byte(`{}`))
	if err != nil || string(out) != `{}` {
		t.Fatalf("invocation after capacity release = %q, %v", out, err)
	}
}

func TestLauncherDoesNotStartForPreCancelledContext(t *testing.T) {
	if os.Getenv("NUCLEUS_TEST_CGROUP_ROOT") == "" {
		t.Skip("set NUCLEUS_TEST_CGROUP_ROOT to test launcher behavior under delegated cgroups")
	}
	requireDelegatedWorkerCgroup(t)
	marker := filepath.Join(t.TempDir(), "started")
	worker := writeFakeWorker(t, "#!/bin/sh\necho started > "+strconv.Quote(marker)+"\nexit 0\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := invokeWithPath(ctx, worker, echoModule, invocationManifest(512, 1000), []byte(`{}`)); !errors.Is(err, ErrInvocation) {
		t.Fatalf("pre-cancelled invocation error = %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("pre-cancelled invocation started a worker")
	}
}

func requireDelegatedWorkerCgroup(t *testing.T) {
	t.Helper()
	if os.Getenv("NUCLEUS_TEST_CGROUP_ROOT") == "" {
		t.Skip("set NUCLEUS_TEST_CGROUP_ROOT to run worker launch tests under delegated cgroups")
	}
	if got, want := configuredCgroupRoot(), os.Getenv("NUCLEUS_TEST_CGROUP_ROOT"); got != want {
		t.Fatalf("configured worker cgroup root=%q, want %q", got, want)
	}
}

func assertCancelledLauncherReturns(t *testing.T, worker, marker string, artifact []byte) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := invokeWithPath(ctx, worker, artifact, invocationManifest(512, 5000), []byte(`{}`))
		done <- err
	}()
	waitForMarker(t, marker)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrInvocation) {
			t.Fatalf("cancelled stalled worker error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled stalled worker did not stop and reap promptly")
	}
}

func waitForMarker(t *testing.T, marker string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("fake worker did not reach the stalled stage")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitForFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil {
			return data
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("worker did not produce expected probe file")
	return nil
}

func writeFakeWorker(t *testing.T, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stalled-worker")
	if err := os.WriteFile(path, []byte(source), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkerRejectsOversizedFrameBeforeWASMParsing(t *testing.T) {
	worker := buildWorker(t)
	cmd := exec.Command(worker, "--launch")
	cmd.Env = []string{}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, len(protocolMagic)+32)
	if _, err := io.ReadFull(stdout, ready); err != nil {
		t.Fatalf("worker did not complete sandbox handshake: %v", err)
	}
	if !bytes.Equal(ready[:len(protocolMagic)], []byte(protocolMagic)) {
		t.Fatalf("unexpected worker handshake %q", ready[:len(protocolMagic)])
	}
	if _, err := stdin.Write(ready[len(protocolMagic):]); err != nil {
		t.Fatal(err)
	}
	var oversized [4]byte
	binary.LittleEndian.PutUint32(oversized[:], uint32(functionabi.MaxArtifactBytes+1))
	if _, err := stdin.Write(oversized[:]); err != nil {
		t.Fatal(err)
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err == nil {
		t.Fatal("worker accepted an oversized artifact frame")
	}
}

func TestWorkerRejectsNonceMismatch(t *testing.T) {
	worker := buildWorker(t)
	cmd := exec.Command(worker, "--launch")
	cmd.Env = []string{}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, len(protocolMagic)+32)
	if _, err := io.ReadFull(stdout, ready); err != nil {
		t.Fatalf("worker did not complete sandbox handshake: %v", err)
	}
	if !bytes.Equal(ready[:len(protocolMagic)], []byte(protocolMagic)) {
		t.Fatalf("unexpected worker handshake %q", ready[:len(protocolMagic)])
	}
	ready[len(protocolMagic)] ^= 1
	if _, err := stdin.Write(ready[len(protocolMagic):]); err != nil {
		t.Fatal(err)
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err == nil {
		t.Fatal("worker accepted a mismatched handshake nonce")
	}
}

func TestWorkerReturnsGenericFailureForInvalidManifest(t *testing.T) {
	worker := buildWorker(t)
	response := invokeRawWorker(t, worker, echoModule, []byte(`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":9999}`), []byte(`{}`))
	if response[0] != 1 || binary.LittleEndian.Uint32(response[1:]) != 0 || len(response) != 5 {
		t.Fatalf("invalid-manifest response = %x, want generic empty failure frame", response)
	}
}

func TestWorkerReturnsGenericFailureForInvalidInputJSON(t *testing.T) {
	worker := buildWorker(t)
	response := invokeRawWorker(t, worker, echoModule, invocationManifest(512, 1000), []byte(`{"unterminated":`))
	if response[0] != 1 || binary.LittleEndian.Uint32(response[1:]) != 0 || len(response) != 5 {
		t.Fatalf("invalid-input response = %x, want generic empty failure frame", response)
	}
}

func invokeRawWorker(t *testing.T, worker string, artifact, manifest, input []byte) []byte {
	t.Helper()
	cmd := exec.Command(worker, "--launch")
	cmd.Env = []string{}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, len(protocolMagic)+32)
	if _, err := io.ReadFull(stdout, ready); err != nil || !bytes.Equal(ready[:len(protocolMagic)], []byte(protocolMagic)) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("invalid worker ready handshake: %x, %v", ready, err)
	}
	if _, err := stdin.Write(ready[len(protocolMagic):]); err != nil {
		t.Fatal(err)
	}
	for _, frame := range [][]byte{artifact, manifest, input} {
		if err := writeFrame(stdin, frame); err != nil {
			t.Fatal(err)
		}
	}
	_ = stdin.Close()
	var header [5]byte
	if _, err := io.ReadFull(stdout, header[:]); err != nil {
		t.Fatalf("read worker response header: %v", err)
	}
	length := binary.LittleEndian.Uint32(header[1:])
	if length > MaxOutputLimit {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("worker response length %d exceeds protocol cap", length)
	}
	response := append([]byte(nil), header[:]...)
	if length != 0 {
		payload := make([]byte, length)
		if _, err := io.ReadFull(stdout, payload); err != nil {
			t.Fatalf("read worker response payload: %v", err)
		}
		response = append(response, payload...)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("worker unexpectedly accepted invalid raw protocol input")
	}
	return response
}

func TestWorkerDiesWhenParentProcessDies(t *testing.T) {
	requireDelegatedWorkerCgroup(t)
	marker := filepath.Join(t.TempDir(), "worker-pid")
	parent := exec.Command(os.Args[0], "-test.run=^TestWorkerParentDeathProbe$")
	parent.Env = append(os.Environ(), "NUCLEUS_PARENT_DEATH_PROBE=1", "NUCLEUS_PARENT_DEATH_MARKER="+marker)
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var workerPID int
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(marker)
		if err == nil {
			_, _ = fmt.Sscanf(string(data), "%d", &workerPID)
			if workerPID > 0 {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if workerPID <= 0 {
		_ = parent.Process.Kill()
		_ = parent.Wait()
		t.Fatal("parent helper did not start its worker")
	}
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = parent.Wait()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if processExited(workerPID) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("worker process %d survived parent death", workerPID)
}

func TestWorkerLauncherClosesUnrelatedDescriptors(t *testing.T) {
	fd, err := unix.Open("/dev/null", unix.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	highFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD, 200)
	_ = unix.Close(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(highFD)
	if _, err := unix.FcntlInt(uintptr(highFD), unix.F_SETFD, 0); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "fd-check")
	worker := writeFakeWorker(t, "#!/bin/sh\nif [ -e /proc/self/fd/"+strconv.Itoa(highFD)+" ]; then echo leaked > "+strconv.Quote(marker)+"; else echo closed > "+strconv.Quote(marker)+"; fi\nexec /bin/sleep 30\n")
	parent := exec.Command(os.Args[0], "-test.run=^TestWorkerCloseDescriptorsHelper$")
	parent.Env = append(os.Environ(), "NUCLEUS_CLOSE_FD_HELPER=1", "NUCLEUS_CLOSE_FD_WORKER="+worker)
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	data := waitForFile(t, marker)
	if string(bytes.TrimSpace(data)) != "closed" {
		_ = parent.Process.Kill()
		_ = parent.Wait()
		t.Fatalf("unrelated fd %d reached worker: %q", highFD, data)
	}
	_ = parent.Process.Kill()
	_ = parent.Wait()
}

func TestWorkerCloseDescriptorsHelper(t *testing.T) {
	if os.Getenv("NUCLEUS_CLOSE_FD_HELPER") != "1" {
		return
	}
	worker := os.Getenv("NUCLEUS_CLOSE_FD_WORKER")
	if err := ExecWithClosedDescriptors(worker, []string{worker}); err != nil {
		os.Exit(1)
	}
}

func processExited(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	closeParen := bytes.LastIndex(data, []byte(")"))
	return closeParen >= 0 && closeParen+2 < len(data) && data[closeParen+2] == 'Z'
}

func buildWorker(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(t.TempDir(), "nucleus-worker")
	build := exec.Command("go", "build", "-o", worker, "./cmd/nucleus-worker")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build worker: %v: %s", err, output)
	}
	return worker
}
