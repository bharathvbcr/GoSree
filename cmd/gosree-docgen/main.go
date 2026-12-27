// Command gosree-docgen checks or updates generated factual documentation blocks
// derived directly from live GoSree code.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/bharathvbcr/gosree/tools/docgen"
)

func main() {
	check := flag.Bool("check", false, "verify generated documentation blocks are in sync (exit non-zero on drift)")
	write := flag.Bool("write", false, "rewrite generated documentation blocks in place")
	root := flag.String("root", ".", "repository root directory")
	flag.Parse()

	if *check == *write {
		fmt.Fprintln(os.Stderr, "usage: gosree-docgen (-check | -write) [-root DIR]")
		os.Exit(2)
	}

	if *write {
		diffs, err := docgen.Sync(*root, true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gosree-docgen: %v\n", err)
			os.Exit(1)
		}
		if len(diffs) == 0 {
			fmt.Println("gosree-docgen: all generated documentation blocks already up to date")
			return
		}
		for _, d := range diffs {
			fmt.Printf("updated %s [%s]\n", d.RelPath, d.BlockID)
		}
		return
	}

	diffs, err := docgen.Check(*root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gosree-docgen: %v\n", err)
		os.Exit(1)
	}
	if len(diffs) > 0 {
		for _, d := range diffs {
			fmt.Fprintln(os.Stderr, d.String())
		}
		fmt.Fprintln(os.Stderr, "run `go run ./cmd/gosree-docgen -write` to synchronize generated documentation blocks")
		os.Exit(1)
	}
}
