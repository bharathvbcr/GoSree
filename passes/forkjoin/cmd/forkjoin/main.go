// Command forkjoin runs the forkjoin analyzer via unitchecker, suitable for
// invocation with `go vet -vettool`.
package main

import (
	"golang.org/x/tools/go/analysis/unitchecker"

	"github.com/bharathvbcr/gosree/passes/forkjoin"
)

func main() {
	unitchecker.Main(forkjoin.Analyzer)
}
