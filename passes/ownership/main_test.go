package ownership_test

import (
	"flag"
	"os"
	"runtime"
	"testing"
)

// Four of the parallel tests together hold about 8 GB, since each loads and analyses net/http. A machine with
// fewer CPUs than that, such as a hosted macOS runner, has 7 GB: there they run one after the other.
func TestMain(m *testing.M) {
	flag.Parse()
	if runtime.GOMAXPROCS(0) < 4 {
		if err := flag.Set("test.parallel", "1"); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
