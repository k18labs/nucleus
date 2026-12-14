//go:build linux && (amd64 || arm64)

package functionworker

import (
	"math/bits"
	"os"
	"os/exec"
	"runtime"
	"testing"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"golang.org/x/sys/unix"
)

func TestWorkerPolicyAllowsOnlyGoThreadCloneFlags(t *testing.T) {
	policy := workerPolicy()
	threadFlags := uint64(unix.CLONE_VM | unix.CLONE_FS | unix.CLONE_FILES | unix.CLONE_SIGHAND | unix.CLONE_SYSVSEM | unix.CLONE_THREAD)
	allowedFlags := threadFlags
	if runtime.GOARCH == "amd64" {
		allowedFlags |= uint64(unix.CLONE_SETTLS)
	}
	cloneRules := 0
	for _, group := range policy.Syscalls {
		for _, name := range group.Names {
			if name == "clone" {
				t.Fatal("clone unexpectedly has an unconditional allow rule")
			}
		}
		for _, rule := range group.NamesWithCondtions {
			if rule.Name != "clone" {
				continue
			}
			cloneRules++
			want := make(seccomp.ArgumentConditions, 0, 1+bits.OnesCount64(threadFlags))
			for bit := uint(0); bit < 64; bit++ {
				mask := uint64(1) << bit
				if threadFlags&mask != 0 {
					want = append(want, seccomp.Condition{Argument: 0, Operation: seccomp.BitsSet, Value: mask})
				}
			}
			want = append(want, seccomp.Condition{Argument: 0, Operation: seccomp.BitsNotSet, Value: ^allowedFlags})
			if len(rule.Conditions) != len(want) {
				t.Fatalf("clone rule has %d conditions, want %d", len(rule.Conditions), len(want))
			}
			for i := range want {
				if rule.Conditions[i] != want[i] {
					t.Fatalf("clone rule condition %d = %#v, want %#v", i, rule.Conditions[i], want[i])
				}
			}
		}
	}
	if cloneRules != 1 {
		t.Fatalf("found %d conditional clone rules, want exactly one", cloneRules)
	}
}

func TestGoThreadCloneConditionSemantics(t *testing.T) {
	threadFlags := uint64(unix.CLONE_VM | unix.CLONE_FS | unix.CLONE_FILES | unix.CLONE_SIGHAND | unix.CLONE_SYSVSEM | unix.CLONE_THREAD)
	allowed := threadFlags
	if runtime.GOARCH == "amd64" {
		allowed |= uint64(unix.CLONE_SETTLS)
	}
	conditions := goThreadCloneConditions()
	for _, tc := range []struct {
		name  string
		flags uint64
		want  bool
	}{
		{name: "required thread flags", flags: threadFlags, want: true},
		{name: "thread flags with TLS", flags: allowed, want: true},
		{name: "missing CLONE_THREAD", flags: threadFlags &^ uint64(unix.CLONE_THREAD)},
		{name: "missing CLONE_VM", flags: threadFlags &^ uint64(unix.CLONE_VM)},
		{name: "new user namespace", flags: allowed | uint64(unix.CLONE_NEWUSER)},
		{name: "vfork", flags: allowed | uint64(unix.CLONE_VFORK)},
		{name: "exit signal", flags: allowed | uint64(unix.SIGCHLD)},
		{name: "unknown high bit", flags: allowed | uint64(1)<<63},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesAllCloneConditions(conditions, tc.flags); got != tc.want {
				t.Fatalf("condition match = %v, want %v", got, tc.want)
			}
		})
	}
	if runtime.GOARCH == "arm64" {
		t.Run("amd64-only CLONE_SETTLS", func(t *testing.T) {
			if matchesAllCloneConditions(conditions, threadFlags|uint64(unix.CLONE_SETTLS)) {
				t.Fatal("arm64 clone rule allowed amd64-only CLONE_SETTLS")
			}
		})
	}
}

func matchesAllCloneConditions(conditions seccomp.ArgumentConditions, flags uint64) bool {
	for _, condition := range conditions {
		matched := false
		switch condition.Operation {
		case seccomp.BitsSet:
			matched = flags&condition.Value != 0
		case seccomp.BitsNotSet:
			matched = flags&condition.Value == 0
		default:
			return false
		}
		if !matched {
			return false
		}
	}
	return true
}

func TestKernelWorkerSeccompBehavior(t *testing.T) {
	if os.Getenv("NUCLEUS_SECCOMP_PROBE") == "1" {
		if err := seccomp.LoadFilter(seccomp.Filter{NoNewPrivs: true, Flag: seccomp.FilterFlagTSync, Policy: workerPolicy()}); err != nil {
			os.Exit(10)
		}
		// Dangerous and forbidden operations must be denied. Raw clone with no
		// thread flags must fail without creating a process.
		if _, _, errno := unix.RawSyscall(unix.SYS_CLONE, 0, 0, 0); errno != unix.EPERM && errno != unix.EACCES {
			os.Exit(11)
		}
		if _, _, errno := unix.RawSyscall(unix.SYS_SOCKET, unix.AF_INET, unix.SOCK_STREAM, 0); errno != unix.EPERM && errno != unix.EACCES {
			os.Exit(12)
		}
		if _, _, errno := unix.RawSyscall(unix.SYS_CLONE3, 0, 0, 0); errno != unix.EPERM && errno != unix.EACCES {
			os.Exit(13)
		}
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestKernelWorkerSeccompBehavior$")
	cmd.Env = append(os.Environ(), "NUCLEUS_SECCOMP_PROBE=1")
	output, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok {
		switch exit.ExitCode() {
		case 10:
			t.Skip("host does not allow this test process to install seccomp filter")
		case 11:
			t.Fatal("kernel seccomp filter allowed process-style clone")
		case 12:
			t.Fatal("kernel seccomp filter allowed socket creation")
		case 13:
			t.Fatal("kernel seccomp filter allowed clone3")
		default:
			t.Fatalf("seccomp probe subprocess exited %d: %v\n%s", exit.ExitCode(), err, output)
		}
	}
	if err != nil {
		t.Fatalf("seccomp probe subprocess failed: %v\n%s", err, output)
	}
}
