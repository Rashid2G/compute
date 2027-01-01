package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/Rashid2G/compute/pkg/client"
	"github.com/Rashid2G/compute/pkg/model"
)

func (a *app) cmdArtifactPush(ctx context.Context, args []string) error {
	fs := a.newFlagSet("artifact push")
	name := fs.String("name", "", "Artifact name (defaults to file basename)")
	kind := fs.String("kind", string(model.ArtifactKindRootFSExt4), "Artifact kind (rootfs-ext4, kernel, oci-tar, snapshot-mem, snapshot-disk)")
	arch := fs.String("arch", "amd64", "Target architecture")
	visibility := fs.String("visibility", "private", "Visibility (private|public)")
	chunkMB := fs.Int64("chunk-mb", 16, "Upload chunk size in MiB")
	var labels stringSliceFlag
	fs.Var(&labels, "label", "Label key=value (repeatable)")

	// Support both `compute artifact push <file> --name ...` and `compute artifact push --name ... <file>`.
	var filePath string
	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		filePath = args[0]
		parseArgs = args[1:]
	}
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	if filePath == "" {
		rest := fs.Args()
		if len(rest) == 0 || strings.TrimSpace(rest[0]) == "" {
			return errUsage("usage: compute artifact push <file> --name <name> [--kind rootfs-ext4] [--arch amd64] [--visibility private]")
		}
		filePath = rest[0]
	}
	if *chunkMB <= 0 {
		return errUsage("--chunk-mb must be positive")
	}
	lm, err := parseKeyValuePairs(labels)
	if err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}

	var progressFn func(uploadedBytes, totalBytes int64, chunkIndex, totalChunks int, skipped bool)
	if !a.jsonOut {
		progressFn = func(uploaded, total int64, idx, totalChunks int, skipped bool) {
			action := "uploaded"
			if skipped {
				action = "cached"
			}
			fmt.Fprintf(a.stderr, "chunk %d/%d %s (%d/%d bytes)\n", idx, totalChunks, action, uploaded, total)
		}
	}

	art, err := c.PushArtifact(ctx, client.PushArtifactOptions{
		FilePath:   filePath,
		Name:       strings.TrimSpace(*name),
		Kind:       model.ArtifactKind(strings.TrimSpace(*kind)),
		Arch:       strings.TrimSpace(*arch),
		Visibility: strings.TrimSpace(*visibility),
		ChunkSize:  *chunkMB << 20,
		Labels:     lm,
		OnProgress: progressFn,
	})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(art)
	}
	fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\t%d\n", art.ID, art.Name, art.Spec.Kind, art.Spec.Digest, art.Spec.SizeBytes)
	return nil
}
