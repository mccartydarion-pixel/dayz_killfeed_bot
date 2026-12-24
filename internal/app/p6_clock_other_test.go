//go:build integration && !windows

package app

import "time"

var p6ClockStart = time.Now()

// p6Now is a monotonic reading in nanoseconds. Only differences mean anything.
func p6Now() int64 { return int64(time.Since(p6ClockStart)) }
