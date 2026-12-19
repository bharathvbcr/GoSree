// Command concurrentcontracts runs the concurrentcontracts analyzer via
// unitchecker, suitable for invocation with `go vet -vettool`.
package main

import (
	"golang.org/x/tools/go/analysis/unitchecker"

	"github.com/bharathvbcr/gosree/passes/concurrentcontracts"
)

func main() {
	unitchecker.Main(concurrentcontracts.Analyzer)
}
