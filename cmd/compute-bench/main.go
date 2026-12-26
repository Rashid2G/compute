// Command compute-bench measures Compute API sandbox lifecycle latency and
// concurrent submission throughput using pkg/client.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/client"
	"github.com/Rashid2G/compute/pkg/model"
)

type result struct {
	Server      string  `json:"server"`
	Count       int     `json:"count"`
	Concurrency int     `json:"concurrency"`
	Succeeded   int     `json:"succeeded"`
	Failed      int     `json:"failed"`
	TotalMS     float64 `json:"total_ms"`
	P50MS       float64 `json:"p50_ms"`
	P95MS       float64 `json:"p95_ms"`
	P99MS       float64 `json:"p99_ms"`
}

func main() {
	server := flag.String("server", "http://127.0.0.1:8080", "Compute API server URL")
	token := flag.String("token", os.Getenv("COMPUTE_TOKEN"), "Bearer token or API key")
	count := flag.Int("count", 10, "number of sandbox create/delete cycles")
	concurrency := flag.Int("concurrency", 2, "concurrent workers")
	runtimeKind := flag.String("runtime", string(model.RuntimeFirecracker), "runtime kind (firecracker|qemu|podman)")
	imageRef := flag.String("image", "", "image reference (empty uses auto-bootstrapped default)")
	cleanup := flag.Bool("cleanup", true, "delete created sandboxes after benchmark")
	flag.Parse()

	if *count <= 0 {
		*count = 1
	}
	if *concurrency <= 0 {
		*concurrency = 1
	}

	c := client.New(*server, client.WithToken(*token))
	ctx := context.Background()

	jobs := make(chan int, *count)
	for i := 0; i < *count; i++ {
		jobs <- i
	}
	close(jobs)

	var (
		mu        sync.Mutex
		latencies []float64
		succeeded int
		failed    int
	)

	startAll := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < *concurrency; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := range jobs {
				t0 := time.Now()
				sbx, err := c.CreateSandbox(ctx, api.CreateSandboxRequest{
					Name: fmt.Sprintf("bench-%d-%d-%d", workerID, i, t0.UnixNano()%100000),
					Spec: model.SandboxSpec{
						DesiredState: model.DesiredStateRunning,
						Runtime:      model.RuntimeKind(*runtimeKind),
						ImageRef:     *imageRef,
						Resources: model.ResourceRequirements{
							Requests: model.ResourceVector{
								MilliVCPU: 1000,
								MemoryMB:  512,
								DiskMB:    1024,
							},
						},
					},
				})
				latMS := float64(time.Since(t0).Microseconds()) / 1000.0
				if err != nil {
					mu.Lock()
					failed++
					mu.Unlock()
					continue
				}
				if *cleanup {
					_, _ = c.DeleteSandbox(ctx, sbx.ID)
				}
				mu.Lock()
				succeeded++
				latencies = append(latencies, latMS)
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	totalMS := float64(time.Since(startAll).Microseconds()) / 1000.0

	sort.Float64s(latencies)
	res := result{
		Server:      *server,
		Count:       *count,
		Concurrency: *concurrency,
		Succeeded:   succeeded,
		Failed:      failed,
		TotalMS:     totalMS,
		P50MS:       percentile(latencies, 0.50),
		P95MS:       percentile(latencies, 0.95),
		P99MS:       percentile(latencies, 0.99),
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(res)
	if failed > 0 && succeeded == 0 {
		os.Exit(1)
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}
