package ownership_test

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"

	"github.com/bharathvbcr/gosree/internal/sharedstd"
	"github.com/bharathvbcr/gosree/passes/ownership"
)

// The tests share one loaded and analysed standard library (package sharedstd), and with that the whole
// package peaks at 1.6 GB on Linux, whether one or two tests run at a time (GOMAXPROCS=3). A hosted
// macOS runner has 3 CPUs and 7 GB. More than two at a time was not measured there, so two is the limit.
func TestMain(m *testing.M) {
	flag.Parse()
	if cpus := runtime.GOMAXPROCS(0); cpus < 4 {
		if err := flag.Set("test.parallel", strconv.Itoa(min(cpus, 2))); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	if err := sharedstd.CheckKept(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	for _, s := range ownership.AloneFaults() {
		fmt.Fprintln(os.Stderr, s)
		code = 1
	}
	os.Exit(code)
}
