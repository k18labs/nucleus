//go:build linux && (amd64 || arm64)

package functionworker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/k18labs/nucleus/internal/functionabi"
	"golang.org/x/sys/unix"
)

const MaxConcurrentWorkers = 4

const DefaultWorkerMemoryLimit = 512 << 20

var cgroupRoot = "/sys/fs/cgroup"

var workerSlots = make(chan struct{}, MaxConcurrentWorkers)

// Invoke starts the fixed sibling nucleus-worker binary. Authorization,
// active-revision lookup, and audit belong to the caller service layer.
func Invoke(ctx context.Context, artifact, manifest, input []byte) ([]byte, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, ErrUnavailable
	}
	return invokeWithPath(ctx, filepath.Join(filepath.Dir(executable), "nucleus-worker"), artifact, manifest, input)
}

func invokeWithPath(parent context.Context, workerPath string, artifact, manifestRaw, input []byte) ([]byte, error) {
	if parent == nil || workerPath == "" || uint64(len(input)) > uint64(MaxInputBytes) || !json.Valid(input) {
		return nil, ErrInvalidModule
	}
	if parent.Err() != nil {
		return nil, ErrInvocation
	}
	if err := functionabiValidate(artifact, manifestRaw); err != nil {
		return nil, err
	}
	manifest, err := parseInvocation(manifestRaw)
	if err != nil {
		return nil, err
	}
	select {
	case workerSlots <- struct{}{}:
		defer func() { <-workerSlots }()
	default:
		return nil, ErrCapacity
	}
	if parent.Err() != nil {
		return nil, ErrInvocation
	}
	workDir, err := os.MkdirTemp("", "nucleus-worker-")
	if err != nil {
		return nil, ErrUnavailable
	}
	defer os.RemoveAll(workDir)
	cmd := exec.Command(workerPath, "--launch")
	cmd.Dir = workDir
	cmd.Env = []string{}
	cmd.ExtraFiles = nil
	cmd.Stderr = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	group, err := createWorkerCgroup(configuredCgroupRoot(), DefaultWorkerMemoryLimit)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer group.Remove()
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(group.File.Fd())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, ErrUnavailable
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, ErrUnavailable
	}
	startupCtx, cancelStartup := context.WithTimeout(parent, 5*time.Second)
	defer cancelStartup()
	if err := cmd.Start(); err != nil {
		return nil, ErrUnavailable
	}
	if err := group.VerifyProcess(cmd.Process.Pid); err != nil {
		_ = unix.Kill(cmd.Process.Pid, unix.SIGKILL)
		_ = cmd.Wait()
		return nil, ErrUnavailable
	}
	process := &workerProcess{cmd: cmd}
	defer process.killAndWait()
	startupKillDone := make(chan struct{})
	stopStartup := context.AfterFunc(startupCtx, func() {
		process.kill()
		close(startupKillDone)
	})
	defer stopStartup()
	ready := make([]byte, len(protocolMagic)+32)
	if _, err := io.ReadFull(stdout, ready); err != nil || string(ready[:len(protocolMagic)]) != protocolMagic {
		process.killAndWait()
		if parent.Err() != nil {
			return nil, ErrInvocation
		}
		return nil, ErrUnavailable
	}
	if _, err := stdin.Write(ready[len(protocolMagic):]); err != nil {
		process.killAndWait()
		if parent.Err() != nil {
			return nil, ErrInvocation
		}
		return nil, ErrUnavailable
	}
	for _, frame := range [][]byte{artifact, manifestRaw, input} {
		if err := writeFrame(stdin, frame); err != nil {
			process.killAndWait()
			if parent.Err() != nil {
				return nil, ErrInvocation
			}
			return nil, ErrUnavailable
		}
	}
	if err := stdin.Close(); err != nil {
		process.killAndWait()
		if parent.Err() != nil {
			return nil, ErrInvocation
		}
		return nil, ErrUnavailable
	}
	if !stopStartup() {
		<-startupKillDone
	}
	cancelStartup()
	// The execution deadline starts after the sandbox handshake and input are sent.
	executionCtx, cancelExecution := context.WithTimeout(parent, time.Duration(manifest.TimeoutMS)*time.Millisecond)
	defer cancelExecution()
	stopExecution := context.AfterFunc(executionCtx, process.killSelf)
	defer stopExecution()
	var header [5]byte
	if _, err := io.ReadFull(stdout, header[:]); err != nil {
		process.killAndWait()
		if parent.Err() != nil || executionCtx.Err() != nil {
			return nil, ErrInvocation
		}
		return nil, ErrUnavailable
	}
	status := header[0]
	size := binary.LittleEndian.Uint32(header[1:])
	if size > manifest.MaxOutput || size > functionabi.MaxOutputBytes {
		process.killAndWait()
		return nil, ErrUnavailable
	}
	if status != 0 {
		process.killAndWait()
		return nil, ErrInvocation
	}
	output := make([]byte, size)
	if _, err := io.ReadFull(stdout, output); err != nil {
		process.killAndWait()
		if parent.Err() != nil || executionCtx.Err() != nil {
			return nil, ErrInvocation
		}
		return nil, ErrUnavailable
	}
	var trailing [1]byte
	if n, err := stdout.Read(trailing[:]); n != 0 || !errors.Is(err, io.EOF) {
		process.killAndWait()
		if parent.Err() != nil || executionCtx.Err() != nil {
			return nil, ErrInvocation
		}
		return nil, ErrUnavailable
	}
	if err := cmd.Wait(); err != nil {
		process.markWaited()
		if executionCtx.Err() != nil || parent.Err() != nil {
			return nil, ErrInvocation
		}
		return nil, ErrUnavailable
	}
	process.markWaited()
	if parent.Err() != nil || executionCtx.Err() != nil {
		return nil, ErrInvocation
	}
	if !json.Valid(output) {
		return nil, ErrInvocation
	}
	return output, nil
}

func configuredCgroupRoot() string {
	root := os.Getenv("NUCLEUS_WORKER_CGROUP_ROOT")
	if root == "" {
		if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				parts := strings.SplitN(line, ":", 3)
				if len(parts) == 3 && parts[0] == "0" && parts[1] == "" {
					current := filepath.Join(cgroupRoot, filepath.Clean(parts[2]))
					if info, statErr := os.Stat(current); statErr == nil && info.Mode()&os.ModeDir != 0 {
						root = filepath.Join(filepath.Dir(current), "workers")
					}
					break
				}
			}
		}
		if root == "" {
			return filepath.Join(cgroupRoot, "__missing_delegated_worker_cgroup__")
		}
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || !strings.HasPrefix(root, cgroupRoot+string(os.PathSeparator)) {
		return filepath.Join(cgroupRoot, "__invalid_worker_cgroup_root__")
	}
	relative, err := filepath.Rel(cgroupRoot, root)
	if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) || relative == ".." {
		return filepath.Join(cgroupRoot, "__invalid_worker_cgroup_root__")
	}
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err != nil {
		return filepath.Join(cgroupRoot, "__invalid_worker_cgroup_root__")
	}
	info, err := os.Stat(root)
	if err != nil || info.Mode()&os.ModeDir == 0 {
		return filepath.Join(cgroupRoot, "__invalid_worker_cgroup_root__")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) {
		return filepath.Join(cgroupRoot, "__invalid_worker_cgroup_root__")
	}
	return root
}

type workerCgroup struct {
	Path    string
	File    *os.File
	virtual bool
}

func createWorkerCgroup(root string, limit uint64) (*workerCgroup, error) {
	return createWorkerCgroupWithName(root, limit, randomCgroupName)
}

func createWorkerCgroupWithName(root string, limit uint64, nameSource func() (string, error)) (*workerCgroup, error) {
	if limit < 64<<20 || limit > 4<<30 {
		return nil, fmt.Errorf("worker cgroup limit: %w", ErrUnavailable)
	}
	controllers, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil || !hasController(string(controllers), "memory") {
		return nil, fmt.Errorf("worker cgroup controller at %q: %w (%v)", root, ErrUnavailable, err)
	}
	for attempt := 0; attempt < 4; attempt++ {
		name, err := nameSource()
		if err != nil {
			return nil, ErrUnavailable
		}
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			continue
		}
		cleanup := func() { _ = os.Remove(path) }
		if err := os.WriteFile(filepath.Join(path, "memory.max"), []byte(strconv.FormatUint(limit, 10)), 0); err != nil {
			cleanup()
			return nil, fmt.Errorf("write memory.max: %w", err)
		}
		if err := os.WriteFile(filepath.Join(path, "memory.oom.group"), []byte("1"), 0); err != nil {
			cleanup()
			return nil, fmt.Errorf("write memory.oom.group: %w", err)
		}
		file, err := os.Open(path)
		if err != nil {
			cleanup()
			return nil, ErrUnavailable
		}
		return &workerCgroup{Path: path, File: file, virtual: root != cgroupRoot}, nil
	}
	return nil, ErrUnavailable
}

func (g *workerCgroup) VerifyProcess(pid int) error {
	if g == nil || g.File == nil || pid <= 0 {
		return ErrUnavailable
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if err != nil {
		return ErrUnavailable
	}
	relative, err := filepath.Rel(cgroupRoot, g.Path)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return ErrUnavailable
	}
	expected := "/" + filepath.ToSlash(relative)
	if !hasUnifiedCgroupPath(string(data), expected) {
		return ErrUnavailable
	}
	return nil
}

func hasUnifiedCgroupPath(procCgroup, expected string) bool {
	for _, line := range strings.Split(strings.TrimSpace(procCgroup), "\n") {
		controller, path, ok := strings.Cut(line, ":")
		if !ok || controller != "0" {
			continue
		}
		controllers, path, ok := strings.Cut(path, ":")
		if !ok || controllers != "" {
			continue
		}
		if filepath.ToSlash(filepath.Clean(path)) == expected {
			return true
		}
	}
	return false
}

func (g *workerCgroup) Remove() error {
	if g == nil {
		return nil
	}
	if g.File != nil {
		_ = g.File.Close()
	}
	if err := os.Remove(g.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		if !g.virtual || !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := removeFakeCgroupFiles(g.Path); err != nil {
			return err
		}
	}
	return nil
}

func removeFakeCgroupFiles(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return ErrUnavailable
		}
		if err := os.Remove(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

func hasController(list, target string) bool {
	for _, item := range strings.Fields(list) {
		if item == target {
			return true
		}
	}
	return false
}

func randomCgroupName() (string, error) {
	var random [16]byte
	if _, err := unix.Getrandom(random[:], 0); err != nil {
		return "", err
	}
	return "nucleus-worker-" + fmt.Sprintf("%x", random[:]), nil
}

type workerProcess struct {
	cmd      *exec.Cmd
	mu       sync.Mutex
	finished bool
	waited   bool
}

func (p *workerProcess) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.finished && p.cmd != nil && p.cmd.Process != nil {
		p.finished = true
		_ = unix.Kill(-p.cmd.Process.Pid, unix.SIGKILL)
	}
}

func (p *workerProcess) killSelf() {
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (p *workerProcess) markWaited() {
	p.mu.Lock()
	p.finished = true
	p.waited = true
	p.mu.Unlock()
}

func (p *workerProcess) killAndWait() {
	p.mu.Lock()
	if p.waited {
		p.mu.Unlock()
		return
	}
	if !p.finished && p.cmd != nil && p.cmd.Process != nil {
		p.finished = true
		_ = unix.Kill(-p.cmd.Process.Pid, unix.SIGKILL)
	}
	p.mu.Unlock()
	_ = p.cmd.Wait()
	p.markWaited()
}

func writeFrame(w io.Writer, data []byte) error {
	if uint64(len(data)) > uint64(^uint32(0)) {
		return ErrInvalidModule
	}
	var h [4]byte
	binary.LittleEndian.PutUint32(h[:], uint32(len(data)))
	if err := writeFull(w, h[:]); err != nil {
		return err
	}
	return writeFull(w, data)
}

func functionabiValidate(artifact, manifest []byte) error {
	if functionabi.ValidateArtifact(artifact) != nil {
		return ErrInvalidModule
	}
	_, err := functionabi.ParseInvocationManifest(manifest)
	if err != nil {
		return ErrInvalidModule
	}
	return nil
}
func parseInvocation(raw []byte) (functionabi.InvocationManifest, error) {
	return functionabi.ParseInvocationManifest(raw)
}
