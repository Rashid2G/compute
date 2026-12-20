package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Rashid2G/compute/internal/typegen"
)

func main() {
	inDir := flag.String("in", "pkg/api", "input Go package directory")
	outFile := flag.String("out", "web/src/lib/types.generated.ts", "output TypeScript file path")
	flag.Parse()

	content, err := typegen.GenerateFromDir(*inDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "compute-typegen: %v\n", err)
		os.Exit(1)
	}

	if err := os.MkdirAll(filepath.Dir(*outFile), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "compute-typegen: create output dir: %v\n", err)
		os.Exit(1)
	}

	if err := os.WriteFile(*outFile, []byte(content), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "compute-typegen: write %q: %v\n", *outFile, err)
		os.Exit(1)
	}
}
