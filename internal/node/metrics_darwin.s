// Trampolines for the libSystem calls in metrics_darwin.go, as
// golang.org/x/sys/unix generates them; the same for amd64 and arm64.

#include "textflag.h"

TEXT libc_mach_host_self_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_mach_host_self(SB)
GLOBL	·machHostSelfAddr(SB), RODATA, $8
DATA	·machHostSelfAddr(SB)/8, $libc_mach_host_self_trampoline<>(SB)

TEXT libc_host_statistics_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_host_statistics(SB)
GLOBL	·hostStatisticsAddr(SB), RODATA, $8
DATA	·hostStatisticsAddr(SB)/8, $libc_host_statistics_trampoline<>(SB)
