package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Rashid2G/compute/internal/typegen"
)

func main() {
	inDir := flag.String("in", "pkg/model,pkg/api", "comma-separated input Go package directories")
	outFile := flag.String("out", "web/src/lib/types.generated.ts", "output TypeScript file path")
	flag.Parse()

	parts := strings.Split(*inDir, ",")
	dirs := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			dirs = append(dirs, trimmed)
		}
	}

	content, err := typegen.GenerateFromDirs(dirs)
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
