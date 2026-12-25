//go:build integration

package app

import (
	"syscall"
	"unsafe"
)

// The Windows wall clock moves in steps of about half a millisecond, which is the size of the
// statements being measured. The performance counter does not.
var (
	p6QPC     = syscall.NewLazyDLL("kernel32.dll").NewProc("QueryPerformanceCounter")
	p6QPF     = syscall.NewLazyDLL("kernel32.dll").NewProc("QueryPerformanceFrequency")
	p6QPCFreq = func() int64 {
		var f int64
		p6QPF.Call(uintptr(unsafe.Pointer(&f)))
		return f
	}()
)

// p6Now is a monotonic reading in nanoseconds. Only differences mean anything.
func p6Now() int64 {
	var c int64
	p6QPC.Call(uintptr(unsafe.Pointer(&c)))
	return c/p6QPCFreq*1e9 + c%p6QPCFreq*1e9/p6QPCFreq
}
