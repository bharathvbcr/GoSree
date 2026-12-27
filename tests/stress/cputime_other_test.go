//go:build !unix

package stress_test

import "time"

var processStart = time.Now()

// processTime is the time since the process started: the CPU time is not available here.
func processTime() time.Duration { return time.Since(processStart) }
