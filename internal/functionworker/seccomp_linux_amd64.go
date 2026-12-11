//go:build linux && amd64

package functionworker

import (
	"math/bits"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"golang.org/x/sys/unix"
)

const goThreadCloneFlags = uint64(unix.CLONE_VM | unix.CLONE_FS | unix.CLONE_FILES | unix.CLONE_SIGHAND | unix.CLONE_SYSVSEM | unix.CLONE_THREAD)
const allowedGoCloneFlags = goThreadCloneFlags | uint64(unix.CLONE_SETTLS)

func workerPolicy() seccomp.Policy {
	return seccomp.Policy{DefaultAction: seccomp.ActionErrno, Syscalls: []seccomp.SyscallGroup{
		{Action: seccomp.ActionAllow, Names: []string{"arch_prctl", "brk", "clock_gettime", "close", "epoll_create1", "epoll_ctl", "epoll_pwait", "epoll_wait", "exit", "exit_group", "fstat", "futex", "getpid", "getrandom", "gettid", "madvise", "mincore", "mmap", "mprotect", "munmap", "nanosleep", "read", "rt_sigaction", "rt_sigprocmask", "rt_sigreturn", "sched_getaffinity", "sched_yield", "sigaltstack", "tgkill", "write"}},
		{Action: seccomp.ActionAllow, NamesWithCondtions: []seccomp.NameWithConditions{{Name: "clone", Conditions: goThreadCloneConditions()}}},
	}}
}

func goThreadCloneConditions() seccomp.ArgumentConditions {
	conditions := make(seccomp.ArgumentConditions, 0, 1+bits.OnesCount64(goThreadCloneFlags))
	for bit := uint(0); bit < 64; bit++ {
		mask := uint64(1) << bit
		if goThreadCloneFlags&mask != 0 {
			conditions = append(conditions, seccomp.Condition{Argument: 0, Operation: seccomp.BitsSet, Value: mask})
		}
	}
	conditions = append(conditions, seccomp.Condition{Argument: 0, Operation: seccomp.BitsNotSet, Value: ^allowedGoCloneFlags})
	return conditions
}
