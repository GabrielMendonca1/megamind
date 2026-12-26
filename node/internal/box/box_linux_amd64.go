package box

import "syscall"

const (
	kcmp           = 312
	schedSetAttr   = 314
	auditArch      = 0xc000003e
	openByHandle   = 304
	setns          = 308
	processVMRead  = 310
	processVMWrite = 311
	bpf            = 321
	userfaultfd    = 323
)

var legacy = []uint32{syscall.SYS_CHOWN, syscall.SYS_LCHOWN, syscall.SYS_UTIME, syscall.SYS_UTIMES, syscall.SYS_FUTIMESAT}

var chmodCalls = []uint32{syscall.SYS_CHMOD, syscall.SYS_FCHMODAT, 452}
