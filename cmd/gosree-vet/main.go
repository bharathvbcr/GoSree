// Command gosree-vet runs the standalone concurrentcontracts and forkjoin
// analyzers via multichecker. It works both standalone and as a go vet tool:
//
//	go vet -vettool=$(command -v gosree-vet) ./...
//	gosree-vet ./...
package main

import (
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/bharathvbcr/gosree/passes/concurrentcontracts"
	"github.com/bharathvbcr/gosree/passes/forkjoin"
)

func main() {
	multichecker.Main(
		concurrentcontracts.Analyzer,
		forkjoin.Analyzer,
	)
}
