package main

import (
	"testing"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/worker"
)

func TestResolveRemotePodmanImage(t *testing.T) {
	modernWorker := &db.WorkerNode{
		ID:           "nod_modern",
		FeaturesJSON: `["multi_runtime","virtual_networks","node_dns","` + worker.FeaturePodmanDefaultBaseImage + `"]`,
	}
	legacyWorker := &db.WorkerNode{
		ID:           "nod_legacy",
		FeaturesJSON: `["multi_runtime","virtual_networks","node_dns"]`,
	}
	emptyFeaturesWorker := &db.WorkerNode{
		ID:           "nod_old",
		FeaturesJSON: "",
	}

	tests := []struct {
		name        string
		image       string
		runtimeName string
		node        *db.WorkerNode
		want        string
	}{
		{
			name:        "modern worker keeps default local base image",
			image:       config.DefaultPodmanImageName,
			runtimeName: "podman",
			node:        modernWorker,
			want:        config.DefaultPodmanImageName,
		},
		{
			name:        "legacy worker falls back to docker.io ubuntu",
			image:       config.DefaultPodmanImageName,
			runtimeName: "podman",
			node:        legacyWorker,
			want:        legacyPodmanFallbackImage,
		},
		{
			name:        "worker with empty features falls back to docker.io ubuntu",
			image:       config.DefaultPodmanImageName,
			runtimeName: "podman",
			node:        emptyFeaturesWorker,
			want:        legacyPodmanFallbackImage,
		},
		{
			name:        "explicit custom image is untouched on legacy worker",
			image:       "alpine:3.20",
			runtimeName: "podman",
			node:        legacyWorker,
			want:        "alpine:3.20",
		},
		{
			name:        "non-podman runtime is untouched",
			image:       config.DefaultPodmanImageName,
			runtimeName: "firecracker",
			node:        legacyWorker,
			want:        config.DefaultPodmanImageName,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveRemotePodmanImage(tc.image, tc.runtimeName, tc.node); got != tc.want {
				t.Fatalf("resolveRemotePodmanImage(%q, %q, %v) = %q, want %q", tc.image, tc.runtimeName, tc.node.ID, got, tc.want)
			}
		})
	}
}
