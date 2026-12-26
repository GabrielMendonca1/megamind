package box

import "syscall"

const (
	kcmp           = 272
	schedSetAttr   = 274
	auditArch      = 0xc00000b7
	openByHandle   = 265
	setns          = 268
	processVMRead  = 270
	processVMWrite = 271
	bpf            = 280
	userfaultfd    = 282
)

var legacy []uint32

var chmodCalls = []uint32{syscall.SYS_FCHMODAT, 452}
