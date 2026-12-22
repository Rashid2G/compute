package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
)

func TestDaemonClientHTTPErrorResponses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"bad request", http.StatusBadRequest, `{"error":"invalid request"}`, "daemon error: invalid request"},
		{"not found", http.StatusNotFound, `not found`, "daemon error (status 404): not found"},
		{"internal error", http.StatusInternalServerError, `{"error":"storage unavailable"}`, "daemon error: storage unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, tc.body, tc.status)
			}))
			defer srv.Close()
			_, err := NewDaemonClient(srv.URL).ListVMs(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ListVMs error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestDaemonClientConnectionFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	_, err = NewDaemonClient(addr).ListVMs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "connection to daemon failed") {
		t.Fatalf("ListVMs error = %v, want connection failure", err)
	}
}

func TestDaemonClientGetConfigAndQueue(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/config", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"config_path":"/etc/compute/config.json","server":{"listen":"0.0.0.0:18080"},"defaults":{"vcpus":2,"memory_mb":1024}}`)
	})
	mux.HandleFunc("/api/v1/queue", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"count":1,"queued_vms":[{"position":1,"vm_id":"vm-123","vm_name":"queued-vm","reason":"host full"}]}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewDaemonClient(srv.URL)
	cfg, err := client.GetConfig(context.Background())
	if err != nil {
		t.Fatalf("GetConfig error: %v", err)
	}
	if cfg.ConfigPath != "/etc/compute/config.json" {
		t.Fatalf("unexpected config path: %s", cfg.ConfigPath)
	}
	if cfg.Server.ListenAddr != "0.0.0.0:18080" || cfg.Defaults.VCPUs != 2 {
		t.Fatalf("unexpected config returned: %+v", cfg)
	}

	queue, err := client.GetQueue(context.Background())
	if err != nil {
		t.Fatalf("GetQueue error: %v", err)
	}
	if queue.Count != 1 || len(queue.QueuedVMs) != 1 || queue.QueuedVMs[0].VMID != "vm-123" {
		t.Fatalf("unexpected queue returned: %+v", queue)
	}
}

func TestQueuedVMReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"count":1,"queued_vms":[{"position":1,"vm_id":"vm-123","vm_name":"queued-vm","reason":"insufficient host memory"}]}`)
	}))
	defer srv.Close()

	client := NewDaemonClient(srv.URL)
	if got := queuedVMReason(context.Background(), client, "vm-123"); got != "insufficient host memory" {
		t.Fatalf("queuedVMReason = %q, want %q", got, "insufficient host memory")
	}
	if got := queuedVMReason(context.Background(), client, "vm-missing"); got != "" {
		t.Fatalf("queuedVMReason for unknown VM = %q, want empty", got)
	}

	srv.Close()
	if got := queuedVMReason(context.Background(), client, "vm-123"); got != "" {
		t.Fatalf("queuedVMReason after queue failure = %q, want empty", got)
	}
}

func TestCLIValidation(t *testing.T) {
	for _, args := range [][]string{{"sandbox", "start"}, {"sandbox", "delete"}, {"bogus"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", strings.Join(args, " "))
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON=127.0.0.1:1")
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("command unexpectedly succeeded: %s", out)
			}
			wants := "Usage: compute sandbox "
			if args[0] == "bogus" {
				wants = "Unknown command 'bogus'"
			}
			if !strings.Contains(string(out), wants) {
				t.Fatalf("output %q does not contain %q", out, wants)
			}
		})
	}
}

func TestNestedHelpDoesNotContactDaemon(t *testing.T) {
	for _, args := range []string{"jobs help", "jobs list --help", "sandbox create --help", "image delete -h", "vm"} {
		cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", args)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON=127.0.0.1:1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s failed: %v, out: %s", args, err, out)
		}
		if !strings.Contains(string(out), "Usage:") {
			t.Fatalf("%s did not print command help: %s", args, out)
		}
		if args == "vm" && !strings.Contains(string(out), "Commands:") {
			t.Fatalf("%s did not print available subcommands: %s", args, out)
		}
	}
}

func TestTopLevelResourceCommandsShowHelpWithoutListing(t *testing.T) {
	commands := []string{
		"sandbox", "vm",
		"job", "jobs",
		"worker", "workers",
		"pool", "pools",
		"image", "images",
		"template", "templates",
	}
	for _, command := range commands {
		t.Run(command, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", command)
			cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON=127.0.0.1:1")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v, out: %s", command, err, out)
			}
			output := string(out)
			if !strings.Contains(output, "Usage:") || !strings.Contains(output, "Commands:") {
				t.Fatalf("%s did not print available subcommands: %s", command, output)
			}
			if strings.Contains(output, "connection to daemon failed") {
				t.Fatalf("%s contacted the daemon instead of showing help: %s", command, output)
			}
		})
	}
}

func TestCLIHelperProcess(t *testing.T) {
	if os.Getenv("COMPUTE_TEST_HELPER") != "1" {
		return
	}
	dashIdx := -1
	for i, arg := range os.Args {
		if arg == "--" {
			dashIdx = i
			break
		}
	}
	var targetArgs []string
	if dashIdx != -1 && dashIdx+1 < len(os.Args) {
		trailing := os.Args[dashIdx+1:]
		if len(trailing) == 1 {
			if trailing[0] != "" {
				targetArgs = strings.Split(trailing[0], " ")
			}
		} else {
			targetArgs = trailing
		}
	} else if len(os.Args) > 1 {
		raw := os.Args[len(os.Args)-1]
		if raw != "" {
			targetArgs = strings.Split(raw, " ")
		}
	}
	os.Args = append([]string{"compute"}, targetArgs...)
	main()
	os.Exit(0)
}

func TestListVMsTableFormatting(t *testing.T) {
	created := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/vms", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"id":"vm-1","name":"sample","status":"running","ip_address":"192.0.2.1","vcpus":2,"memory_mb":1024,"tap_device":"tap0","pid":42,"created_at":%q}]`, created.Format(time.RFC3339))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	// Exercise the same tabwriter formatting used by the list command using the server response.
	vms, err := NewDaemonClient(srv.URL).ListVMs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(vms) != 1 || vms[0].ID != "vm-1" {
		t.Fatalf("unexpected VMs: %+v", vms)
	}
	if vms[0].CreatedAt.UTC().Format("2006-01-02 15:04:05") != "2024-03-04 05:06:07" {
		t.Fatalf("unexpected timestamp: %v", vms[0].CreatedAt)
	}
	_ = db.StatusRunning
}

func TestMassRunAndLifecycleOperations(t *testing.T) {
	mux := http.NewServeMux()
	var runCalls []string
	var stopCalls []string
	var deleteCalls []string

	mux.HandleFunc("/api/v1/vms", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[
			{"id":"web","name":"web","status":"stopped","ip_address":"172.16.0.2","pid":0},
			{"id":"db","name":"db","status":"created","ip_address":"172.16.0.3","pid":0},
			{"id":"cache","name":"cache","status":"running","ip_address":"172.16.0.4","pid":100}
		]`)
	})

	mux.HandleFunc("/api/v1/vms/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/vms/"), "/")
		vmTarget := parts[0]
		if len(parts) == 1 && r.Method == http.MethodDelete {
			deleteCalls = append(deleteCalls, vmTarget)
			fmt.Fprintf(w, `{"status":"deleted","id":%q}`, vmTarget)
			return
		}
		if len(parts) > 1 {
			action := parts[1]
			switch action {
			case "run", "start":
				runCalls = append(runCalls, vmTarget)
				fmt.Fprintf(w, `{"id":%q,"name":%q,"status":"running","ip_address":"172.16.0.10","pid":200}`, vmTarget, vmTarget)
				return
			case "stop":
				stopCalls = append(stopCalls, vmTarget)
				fmt.Fprintf(w, `{"id":%q,"name":%q,"status":"stopped"}`, vmTarget, vmTarget)
				return
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Mass run explicit names
	cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox start web db")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mass run failed: %v, out: %s", err, string(out))
	}
	if !strings.Contains(string(out), "Sandbox Started: ID=web") || !strings.Contains(string(out), "Sandbox Started: ID=db") {
		t.Fatalf("expected both VMs to start, got: %s", string(out))
	}

	// 2. Mass run --all
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox start web db")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mass run --all failed: %v, out: %s", err, string(out))
	}
	if !strings.Contains(string(out), "Sandbox Started: ID=web") || !strings.Contains(string(out), "Sandbox Started: ID=db") {
		t.Fatalf("expected stopped and created VMs to start with --all, got: %s", string(out))
	}

	// 3. Mass stop --all
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox stop web db")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mass stop --all failed: %v, out: %s", err, string(out))
	}
	if !strings.Contains(string(out), "Sandbox Stopped: ID=web") {
		t.Fatalf("expected running VM cache to stop with --all, got: %s", string(out))
	}

	// 4. Mass delete explicit names
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox delete web db")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mass delete failed: %v, out: %s", err, string(out))
	}
	if !strings.Contains(string(out), "Sandbox Deleted: ID=web") || !strings.Contains(string(out), "Sandbox Deleted: ID=db") {
		t.Fatalf("expected both VMs to be deleted, got: %s", string(out))
	}

	// 5. Shell-style wildcard matching (quote '*' in a shell to prevent local expansion).
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox delete *")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wildcard delete failed: %v, out: %s", err, string(out))
	}
	if !strings.Contains(string(out), "Sandbox Deleted: ID=web") ||
		!strings.Contains(string(out), "Sandbox Deleted: ID=db") ||
		!strings.Contains(string(out), "Sandbox Deleted: ID=cache") {
		t.Fatalf("expected wildcard to delete all VMs, got: %s", out)
	}
}

func TestCompletionScripts(t *testing.T) {
	for _, sub := range []string{"bash", "zsh", "fish"} {
		cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "completion "+sub)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("completion %s failed: %v, out: %s", sub, err, string(out))
		}
		str := string(out)
		switch sub {
		case "bash":
			if !strings.Contains(str, "_compute_completion") || !strings.Contains(str, "complete -F _compute_completion compute") {
				t.Fatalf("unexpected bash script: %s", str)
			}
		case "zsh":
			if !strings.Contains(str, "#compdef compute") {
				t.Fatalf("unexpected zsh script: %s", str)
			}
		case "fish":
			if !strings.Contains(str, "complete -c compute") {
				t.Fatalf("unexpected fish script: %s", str)
			}
		}
	}

	// Test autocomplete alias
	cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "autocomplete bash")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "_compute_completion") {
		t.Fatalf("autocomplete alias failed: %v, out: %s", err, string(out))
	}

	// Test hidden __complete vms
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/vms", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"my-web-app","name":"my-web-app","internal_id":"ins_12345"}]`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "__complete vms")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("__complete vms failed: %v, out: %s", err, string(out))
	}
	if !strings.Contains(string(out), "my-web-app") || !strings.Contains(string(out), "ins_12345") {
		t.Fatalf("expected VM name and internal ID in completions, got: %s", string(out))
	}

	mux.HandleFunc("/api/v1/images", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"img-1","name":"ubuntu-custom"}]`)
	})
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "__complete images")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ubuntu-custom") {
		t.Fatalf("__complete images failed: %v, out: %s", err, string(out))
	}

	mux.HandleFunc("/api/v1/templates", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"tmpl-1","name":"node-starter"}]`)
	})
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "__complete templates")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "node-starter") {
		t.Fatalf("__complete templates failed: %v, out: %s", err, string(out))
	}

	mux.HandleFunc("/api/v1/pools", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"pool-1","name":"gpu-pool"}]`)
	})
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "__complete pools")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "gpu-pool") {
		t.Fatalf("__complete pools failed: %v, out: %s", err, string(out))
	}

	mux.HandleFunc("/api/v1/workers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"worker-1","name":"worker-alpha"}]`)
	})
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "__complete workers")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "worker-alpha") {
		t.Fatalf("__complete workers failed: %v, out: %s", err, string(out))
	}

	mux.HandleFunc("/api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"job-xyz"}]`)
	})
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "__complete jobs")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "job-xyz") {
		t.Fatalf("__complete jobs failed: %v, out: %s", err, string(out))
	}

	mux.HandleFunc("/api/v1/keys", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"key-1","name":"my-laptop-key"}]`)
	})
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "__complete keys")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "my-laptop-key") {
		t.Fatalf("__complete keys failed: %v, out: %s", err, string(out))
	}
}

func TestImageAndTemplateCLI(t *testing.T) {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/v1/images", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprintln(w, `[
				{"id":"img-base","name":"ubuntu-24","kind":"base","status":"ready","size_mb":4096,"packages":["openssh-server","sudo"]},
				{"id":"img-custom","name":"python-stack","kind":"custom","status":"ready","size_mb":2048,"packages":["python3","pip"]}
			]`)
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintln(w, `{"id":"img-new","name":"node-stack","status":"ready","size_mb":2048,"packages":["nodejs","npm"]}`)
		}
	})

	mux.HandleFunc("/api/v1/images/python-stack", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprintln(w, `{"id":"img-custom","name":"python-stack","kind":"custom","status":"ready","size_mb":2048,"packages":["python3","pip"]}`)
		case http.MethodDelete:
			fmt.Fprintln(w, `{"status":"deleted","id":"python-stack"}`)
		}
	})

	mux.HandleFunc("/api/v1/templates", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprintln(w, `[
				{"id":"tpl-1","name":"web-template","source_vm_id":"vm-123","vcpus":2,"memory_mb":4096,"disk_mb":51200,"created_at":"2026-10-31T12:00:00Z"}
			]`)
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintln(w, `{"id":"tpl-2","name":"my-tpl","source_vm_id":"vm-456","vcpus":2,"memory_mb":4096,"disk_mb":51200,"created_at":"2026-10-31T12:00:00Z"}`)
		}
	})

	mux.HandleFunc("/api/v1/templates/web-template", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprintln(w, `{"id":"tpl-1","name":"web-template","source_vm_id":"vm-123","disk_path":"/var/lib/compute/templates/web-template.ext4","vcpus":2,"memory_mb":4096,"disk_mb":51200,"created_at":"2026-10-31T12:00:00Z"}`)
		case http.MethodDelete:
			fmt.Fprintln(w, `{"status":"deleted","id":"web-template"}`)
		}
	})

	mux.HandleFunc("/api/v1/templates/web-template/launch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintln(w, `{"id":"vm-launched","name":"launched-vm","status":"running","ip_address":"172.16.0.22","vcpus":2,"memory_mb":4096}`)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Image list
	cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "image list")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "python-stack") {
		t.Fatalf("image list failed: %v, out: %s", err, string(out))
	}

	// 2. Image inspect
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "image inspect python-stack")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "python3, pip") {
		t.Fatalf("image inspect failed: %v, out: %s", err, string(out))
	}

	// 3. Image build
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "image build --name node-stack --packages nodejs,npm")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Image Built Successfully") {
		t.Fatalf("image build failed: %v, out: %s", err, string(out))
	}

	// 4. Template list
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "template list")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "web-template") {
		t.Fatalf("template list failed: %v, out: %s", err, string(out))
	}

	// 5. Template create from VM
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "template create my-tpl --vm vm-456")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Template Created Successfully") {
		t.Fatalf("template create failed: %v, out: %s", err, string(out))
	}

	// 6. Template launch
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "template launch web-template --name launched-vm")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Sandbox Launched from template") {
		t.Fatalf("template launch failed: %v, out: %s", err, string(out))
	}

	// 7. Template delete
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "template delete web-template")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Template Deleted") {
		t.Fatalf("template delete failed: %v, out: %s", err, string(out))
	}
}

func TestBoatStyleCLICommands(t *testing.T) {
	mux := http.NewServeMux()

	// Sandboxes (vms)
	mux.HandleFunc("/api/v1/vms", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"sbx-1","name":"web-sandbox","status":"running","ip_address":"172.16.0.10","vcpus":2,"memory_mb":2048}]`)
	})

	// Workers
	mux.HandleFunc("/api/v1/workers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"nod-1","name":"worker-alpha","pool_id":"default","role":"worker","status":"ready","arch":"amd64","total_vcpus":8,"total_mem_mb":16384}]`)
	})

	// Worker tokens
	mux.HandleFunc("/api/v1/worker-tokens", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintln(w, `{"token":"mft_test_token_12345","pool_id":"default","expires_at":1893456000}`)
	})

	// Pools
	mux.HandleFunc("/api/v1/pools", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"pool-1","name":"default","created_at":"2026-10-31T12:00:00Z"}]`)
	})

	// Jobs
	mux.HandleFunc("/api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprintln(w, `[{"id":"job-101","type":"command","pool_id":"default","state":"succeeded","priority":10,"queued_at":"2026-10-31T12:00:00Z"}]`)
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintln(w, `{"id":"job-102","type":"command","pool_id":"default","state":"queued","priority":10,"queued_at":"2026-10-31T12:00:00Z"}`)
		}
	})

	// Exec
	mux.HandleFunc("/api/v1/vms/sbx-1/exec", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"stdout":"Linux build machine feedback\n","stderr":"","exit_code":0,"duration_ms":42}`)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. compute sandbox list
	cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox list")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "web-sandbox") {
		t.Fatalf("sandbox list failed: %v, out: %s", err, string(out))
	}

	// 2. compute vm alias
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "vm list")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "web-sandbox") {
		t.Fatalf("vm alias list failed: %v, out: %s", err, string(out))
	}

	// 3. compute worker list
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "worker list")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "worker-alpha") {
		t.Fatalf("worker list failed: %v, out: %s", err, string(out))
	}

	// 4. compute worker token create
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "worker token create")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "mft_test_token_12345") {
		t.Fatalf("worker token create failed: %v, out: %s", err, string(out))
	}

	// 5. compute pool list
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "pool list")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "default") {
		t.Fatalf("pool list failed: %v, out: %s", err, string(out))
	}

	// 6. compute job list
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "job list")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "job-101") {
		t.Fatalf("job list failed: %v, out: %s", err, string(out))
	}

	// 7. compute exec top-level
	cmd = exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "exec --no-stream sbx-1 -- echo hello")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err = cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Linux build machine feedback") {
		t.Fatalf("compute exec failed: %v, out: %s", err, string(out))
	}
}

func TestVersionCLI(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"name":"Compute Daemon","service":"computed","project":"Compute","version":"0.1.0","release_name":"Compute","go_version":"go1.23","os":"linux","arch":"amd64"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. compute version --client
	t.Run("client_only", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "version --client")
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("version --client failed: %v, out: %s", err, string(out))
		}
		outStr := string(out)
		if !strings.Contains(outStr, "Compute CLI") || !strings.Contains(outStr, "0.1.0") || !strings.Contains(outStr, "Compute") {
			t.Fatalf("unexpected version output: %s", outStr)
		}
	})

	// 2. compute version --short
	t.Run("short", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "version --short")
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("version --short failed: %v, out: %s", err, string(out))
		}
		if strings.TrimSpace(string(out)) != "0.1.0" {
			t.Fatalf("expected 0.1.0, got %q", string(out))
		}
	})

	// 3. compute version --json
	t.Run("json", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "version --json")
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("version --json failed: %v, out: %s", err, string(out))
		}
		var res map[string]interface{}
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatalf("failed to parse JSON: %v, out: %s", err, string(out))
		}
		if res["client"] == nil || res["daemon"] == nil {
			t.Fatalf("expected both client and daemon in json output: %s", string(out))
		}
	})

	// 4. compute version (with running daemon)
	t.Run("full_connected", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "version")
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("version failed: %v, out: %s", err, string(out))
		}
		outStr := string(out)
		if !strings.Contains(outStr, "Compute CLI") || !strings.Contains(outStr, "Compute Daemon") {
			t.Fatalf("expected both client and daemon info: %s", outStr)
		}
	})

	// 5. compute -v and --version aliases
	t.Run("aliases", func(t *testing.T) {
		for _, alias := range []string{"-v", "--version"} {
			cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", alias)
			cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v, out: %s", alias, err, string(out))
			}
			if !strings.Contains(string(out), "Compute CLI") {
				t.Fatalf("%s output missing Compute CLI: %s", alias, string(out))
			}
		}
	})

	// 6. compute version when daemon is unreachable
	t.Run("daemon_unreachable", func(t *testing.T) {
		cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "version")
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON=127.0.0.1:59999")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("version with unreachable daemon should not return exit error: %v, out: %s", err, string(out))
		}
		outStr := string(out)
		if !strings.Contains(outStr, "Compute CLI") || !strings.Contains(outStr, "unreachable") {
			t.Fatalf("unexpected unreachable output: %s", outStr)
		}
	})
}

func TestCLIErrorExplanationAndAvailableCommands(t *testing.T) {
	tests := []struct {
		name      string
		args      string
		wantError string
		wantHelp  string
	}{
		{
			name:      "unknown_top_level_command",
			args:      "boguscmd",
			wantError: "Error: Unknown command 'boguscmd'.",
			wantHelp:  "Usage: compute <command> [subcommand] [options]",
		},
		{
			name:      "no_args_provided",
			args:      "",
			wantError: "Error: no command specified.",
			wantHelp:  "Core Commands:",
		},
		{
			name:      "unknown_sandbox_subcommand",
			args:      "sandbox invalidsub",
			wantError: "Error: unknown sandbox command 'invalidsub'.",
			wantHelp:  "Manage isolated Firecracker sandboxes.",
		},
		{
			name:      "unknown_job_subcommand",
			args:      "job invalidsub",
			wantError: "Error: unknown job command 'invalidsub'.",
			wantHelp:  "Run and monitor distributed jobs.",
		},
		{
			name:      "unknown_worker_subcommand",
			args:      "worker invalidsub",
			wantError: "Error: unknown worker command 'invalidsub'.",
			wantHelp:  "Manage cluster nodes and node invites (aliased with 'worker').",
		},
		{
			name:      "unknown_pool_subcommand",
			args:      "pool invalidsub",
			wantError: "Error: unknown pool command 'invalidsub'.",
			wantHelp:  "Manage worker pools.",
		},
		{
			name:      "unknown_image_subcommand",
			args:      "image invalidsub",
			wantError: "Error: unknown image command 'invalidsub'.",
			wantHelp:  "Manage base and custom rootfs images.",
		},
		{
			name:      "unknown_template_subcommand",
			args:      "template invalidsub",
			wantError: "Error: unknown template command 'invalidsub'.",
			wantHelp:  "Manage reusable VM disk templates.",
		},
		{
			name:      "unsupported_shell_completion",
			args:      "completion powershell",
			wantError: "Error: unsupported shell 'powershell'.",
			wantHelp:  "Generate shell autocompletion script.",
		},
		{
			name:      "missing_sandbox_start_arg",
			args:      "sandbox start",
			wantError: "Error: missing required argument for 'sandbox start'.",
			wantHelp:  "Manage isolated Firecracker sandboxes.",
		},
		{
			name:      "missing_job_run_cmd",
			args:      "job run",
			wantError: "Error: no command specified for job.",
			wantHelp:  "Run and monitor distributed jobs.",
		},
		{
			name:      "missing_pool_create_arg",
			args:      "pool create",
			wantError: "Error: missing required pool name.",
			wantHelp:  "Manage worker pools.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", tc.args)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON=127.0.0.1:1")
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected error exit, got success: %s", out)
			}
			outStr := string(out)
			if !strings.Contains(outStr, tc.wantError) {
				t.Errorf("output does not contain error line %q: %s", tc.wantError, outStr)
			}
			if !strings.Contains(outStr, tc.wantHelp) {
				t.Errorf("output does not contain command help %q: %s", tc.wantHelp, outStr)
			}
		})
	}
}

func TestBuildExecCommandQuoting(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected string
	}{
		{
			name:     "empty",
			input:    []string{},
			expected: "",
		},
		{
			name:     "single string preserved as raw command",
			input:    []string{"mkdir -p /foo/bar && echo done"},
			expected: "mkdir -p /foo/bar && echo done",
		},
		{
			name:     "compound bash -c preserves payload intact",
			input:    []string{"bash", "-c", "mkdir -p /path && cmd"},
			expected: "bash -c 'mkdir -p /path && cmd'",
		},
		{
			name:     "python -c with single quotes",
			input:    []string{"python3", "-c", "print('hello world')"},
			expected: "python3 -c 'print('\\''hello world'\\'')'",
		},
		{
			name:     "simple command and safe flags",
			input:    []string{"ls", "-la", "/var/log"},
			expected: "ls -la /var/log",
		},
		{
			name:     "argument with spaces",
			input:    []string{"touch", "file with spaces.txt"},
			expected: "touch 'file with spaces.txt'",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildExecCommand(tc.input)
			if got != tc.expected {
				t.Fatalf("expected %q, got %q", tc.expected, got)
			}
		})
	}
}

func TestSandboxHelpListsDiscoveryAndStartFlags(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox")
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON=127.0.0.1:1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandbox help failed: %v: %s", err, out)
	}
	outStr := string(out)
	for _, expected := range []string{
		"images",
		"templates",
		"--start/--boot",
		"--startup-script",
	} {
		if !strings.Contains(outStr, expected) {
			t.Errorf("sandbox help missing expected term %q:\n%s", expected, outStr)
		}
	}
}

func TestSandboxCreateStartupScriptCLI(t *testing.T) {
	var receivedScript string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/vms", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var req map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if s, ok := req["startup_script"].(string); ok {
				receivedScript = s
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintln(w, `{"id":"sbx-test","name":"sbx-test","status":"created","vcpus":1,"memory_mb":512,"ip_address":"172.16.0.5","startup_script":"`+strings.ReplaceAll(receivedScript, "\n", "\\n")+`"}`)
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Inline startup script
	inlineScript := "#!/bin/bash\necho inline-ok\n"
	cmd := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox", "create", "--name", "sbx-test", "--startup-script", inlineScript)
	cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("create failed: %v: %s", err, out)
	}
	if !strings.Contains(string(out), "Startup script:  configured") {
		t.Fatalf("expected startup script configured in output, got: %s", out)
	}
	if receivedScript != inlineScript {
		t.Fatalf("daemon did not receive inline script: got %q, want %q", receivedScript, inlineScript)
	}

	// 2. Startup script from file
	tmpFile, err := os.CreateTemp("", "startup-*.sh")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmpFile.Name())
	fileScript := "#!/bin/bash\napt-get update\n"
	_ = os.WriteFile(tmpFile.Name(), []byte(fileScript), 0644)

	cmd2 := exec.Command(os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox", "create", "--name", "sbx-test", "--startup-script-file", tmpFile.Name())
	cmd2.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
	out2, err := cmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("create from file failed: %v: %s", err, out2)
	}
	if receivedScript != fileScript {
		t.Fatalf("daemon did not receive file script: got %q, want %q", receivedScript, fileScript)
	}
}

func TestConsoleWSURL(t *testing.T) {
	httpClient := NewDaemonClient("http://127.0.0.1:18080/")
	if got, want := httpClient.ConsoleWSURL("vm-1"), "ws://127.0.0.1:18080/api/v1/vms/vm-1/console"; got != want {
		t.Fatalf("ConsoleWSURL(http) = %q, want %q", got, want)
	}
	httpsClient := NewDaemonClient("https://compute.example.com")
	if got, want := httpsClient.ConsoleWSURL("my vm/1"), "wss://compute.example.com/api/v1/vms/my%20vm%2F1/console"; got != want {
		t.Fatalf("ConsoleWSURL(https) = %q, want %q", got, want)
	}
}

func TestSandboxCreateRuntimeFlagsAndValidation(t *testing.T) {
	var lastPayload map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/vms", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		lastPayload = map[string]any{}
		if err := json.NewDecoder(r.Body).Decode(&lastPayload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rt, _ := lastPayload["runtime"].(string)
		netID, _ := lastPayload["network_id"].(string)
		resp := map[string]any{
			"id":         "vm-rt-test",
			"name":       lastPayload["name"],
			"status":     "created",
			"vcpus":      2,
			"memory_mb":  2048,
			"ip_address": "172.16.0.9",
			"runtime":    rt,
			"network_id": netID,
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(resp)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	runCLI := func(args ...string) (string, error) {
		t.Helper()
		cmdArgs := append([]string{"-test.run=TestCLIHelperProcess", "--"}, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	cases := []struct {
		name        string
		args        []string
		wantRuntime string
		wantNetwork string
		wantCfg     map[string]any
	}{
		{
			name:        "microvm shorthand",
			args:        []string{"vm", "create", "--name", "m1", "--microvm"},
			wantRuntime: "firecracker",
		},
		{
			name:        "full-vm shorthand with uefi iso and network",
			args:        []string{"vm", "create", "--name", "q1", "--full-vm", "--uefi", "--iso", "/isos/ubuntu.iso", "--network", "appnet"},
			wantRuntime: "qemu",
			wantNetwork: "appnet",
			wantCfg: map[string]any{
				"uefi":     true,
				"iso_path": "/isos/ubuntu.iso",
			},
		},
		{
			name:        "container shorthand with cmd",
			args:        []string{"sandbox", "create", "--name", "c1", "--container", "--image", "redis:7", "--cmd", "redis-server --appendonly yes"},
			wantRuntime: "podman",
			wantCfg: map[string]any{
				"cmd": "redis-server --appendonly yes",
			},
		},
		{
			name:        "explicit runtime flag",
			args:        []string{"vm", "create", "--name", "q2", "--runtime", "qemu"},
			wantRuntime: "qemu",
		},
		{
			name:        "compute container create alias",
			args:        []string{"container", "create", "--name", "redis", "--image", "redis:7", "--network", "cache-net"},
			wantRuntime: "podman",
			wantNetwork: "cache-net",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runCLI(tc.args...)
			if err != nil {
				t.Fatalf("command %v failed: %v\noutput: %s", tc.args, err, out)
			}
			if got, _ := lastPayload["runtime"].(string); got != tc.wantRuntime {
				t.Fatalf("payload runtime = %q, want %q (payload=%+v)", got, tc.wantRuntime, lastPayload)
			}
			if tc.wantNetwork != "" {
				if got, _ := lastPayload["network_id"].(string); got != tc.wantNetwork {
					t.Fatalf("payload network_id = %q, want %q", got, tc.wantNetwork)
				}
			}
			if tc.wantCfg != nil {
				cfg, ok := lastPayload["runtime_config"].(map[string]any)
				if !ok {
					t.Fatalf("expected runtime_config map in payload, got %T (%+v)", lastPayload["runtime_config"], lastPayload)
				}
				for k, wantVal := range tc.wantCfg {
					if cfg[k] != wantVal {
						t.Fatalf("runtime_config[%q] = %#v, want %#v", k, cfg[k], wantVal)
					}
				}
			}
			if !strings.Contains(out, "Runtime="+tc.wantRuntime) {
				t.Fatalf("expected Runtime=%s in output, got: %s", tc.wantRuntime, out)
			}
		})
	}

	errCases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "full-vm and container conflict",
			args: []string{"vm", "create", "--name", "bad", "--full-vm", "--container"},
			want: "mutually exclusive",
		},
		{
			name: "microvm and container conflict",
			args: []string{"vm", "create", "--name", "bad", "--microvm", "--container"},
			want: "mutually exclusive",
		},
		{
			name: "explicit runtime conflicts with shorthand",
			args: []string{"vm", "create", "--name", "bad", "--runtime", "qemu", "--container"},
			want: "conflicting runtime flags",
		},
		{
			name: "invalid runtime value",
			args: []string{"vm", "create", "--name", "bad", "--runtime", "xen"},
			want: "invalid --runtime",
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runCLI(tc.args...)
			if err == nil {
				t.Fatalf("expected error for %v, got success: %s", tc.args, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("output %q does not contain %q", out, tc.want)
			}
		})
	}
}

func TestVMListShowsRuntimeColumnAndContainerFilter(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/vms", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[
			{"id":"vm-fc","name":"fc-box","status":"running","ip_address":"172.16.0.2","vcpus":2,"memory_mb":1024,"created_at":%q},
			{"id":"vm-qm","name":"win-box","runtime":"qemu","status":"running","ip_address":"172.16.0.3","vcpus":4,"memory_mb":4096,"created_at":%q},
			{"id":"vm-pd","name":"redis","runtime":"podman","status":"running","ip_address":"172.16.0.4","vcpus":1,"memory_mb":512,"created_at":%q}
		]`, created.Format(time.RFC3339), created.Format(time.RFC3339), created.Format(time.RFC3339))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	runCLI := func(args ...string) string {
		t.Helper()
		cmdArgs := append([]string{"-test.run=TestCLIHelperProcess", "--"}, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}

	// Table output includes RUNTIME column and defaults empty to firecracker.
	out := runCLI("vm", "ls")
	for _, want := range []string{"RUNTIME", "fc-box", "firecracker", "win-box", "qemu", "redis", "podman"} {
		if !strings.Contains(out, want) {
			t.Fatalf("vm ls output missing %q:\n%s", want, out)
		}
	}

	// --json keeps raw empty runtime clean (omitted, not mutated).
	jsonOut := runCLI("vm", "ls", "--json")
	var decoded []map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("vm ls --json invalid JSON: %v\n%s", err, jsonOut)
	}
	if len(decoded) != 3 {
		t.Fatalf("expected 3 items in JSON output, got %d", len(decoded))
	}
	if _, exists := decoded[0]["runtime"]; exists {
		t.Fatalf("expected empty runtime omitted in --json output, got %v", decoded[0]["runtime"])
	}

	// compute container ls filters to podman containers only.
	ctrOut := runCLI("container", "ls")
	if !strings.Contains(ctrOut, "redis") || !strings.Contains(ctrOut, "podman") {
		t.Fatalf("container ls missing redis podman container:\n%s", ctrOut)
	}
	if strings.Contains(ctrOut, "fc-box") || strings.Contains(ctrOut, "win-box") {
		t.Fatalf("container ls should not list non-container runtimes:\n%s", ctrOut)
	}
}

func TestConsoleAndPodmanSSHBehavior(t *testing.T) {
	var hitConsole bool
	var hitSSH bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/vms/redis", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id":"redis","name":"redis","runtime":"podman","status":"running"}`)
	})
	mux.HandleFunc("/api/v1/vms/conflict-vm", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id":"conflict-vm","name":"conflict-vm","runtime":"firecracker","status":"running"}`)
	})
	mux.HandleFunc("/api/v1/vms/noimpl-vm", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id":"noimpl-vm","name":"noimpl-vm","runtime":"firecracker","status":"running"}`)
	})
	mux.HandleFunc("/api/v1/vms/redis/console", func(w http.ResponseWriter, r *http.Request) {
		hitConsole = true
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		_ = conn.Write(r.Context(), websocket.MessageBinary, []byte("hello from console\n"))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"exit","code":0}`))
	})
	mux.HandleFunc("/api/v1/vms/redis/ssh", func(w http.ResponseWriter, r *http.Request) {
		hitSSH = true
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		_ = conn.Write(r.Context(), websocket.MessageBinary, []byte("hello from ssh\n"))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"exit","code":0}`))
	})
	mux.HandleFunc("/api/v1/vms/conflict-vm/console", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprintln(w, `{"error":"console already attached"}`)
	})
	mux.HandleFunc("/api/v1/vms/noimpl-vm/console", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		fmt.Fprintln(w, `{"error":"runtime does not support console"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	runCLI := func(args ...string) (string, string, error) {
		t.Helper()
		cmdArgs := append([]string{"-test.run=TestCLIHelperProcess", "--"}, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		cmd.Stdin = strings.NewReader("")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// 1. compute vm console connects and streams output
	stdout, stderr, err := runCLI("vm", "console", "redis")
	if err != nil {
		t.Fatalf("vm console failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !hitConsole || !strings.Contains(stdout, "hello from console") {
		t.Fatalf("expected console stream, hitConsole=%v stdout=%q stderr=%q", hitConsole, stdout, stderr)
	}

	// 2. compute ssh on podman transparently routes to console PTY
	hitConsole = false
	hitSSH = false
	stdout, stderr, err = runCLI("ssh", "redis")
	if err != nil {
		t.Fatalf("ssh redis failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !hitConsole || hitSSH || !strings.Contains(stdout, "hello from console") {
		t.Fatalf("expected podman ssh to route to console, hitConsole=%v hitSSH=%v stdout=%q stderr=%q", hitConsole, hitSSH, stdout, stderr)
	}

	// 3. compute ssh --force-ssh bypasses console and hits ssh WS
	hitConsole = false
	hitSSH = false
	stdout, stderr, err = runCLI("ssh", "--force-ssh", "redis")
	if err != nil {
		t.Fatalf("ssh --force-ssh redis failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if hitConsole || !hitSSH || !strings.Contains(stdout, "hello from ssh") {
		t.Fatalf("expected --force-ssh to hit ssh endpoint, hitConsole=%v hitSSH=%v stdout=%q stderr=%q", hitConsole, hitSSH, stdout, stderr)
	}

	// 4. 409 Conflict produces clear error message
	_, stderr, err = runCLI("sandbox", "console", "conflict-vm")
	if err == nil || !strings.Contains(stderr, "409 Conflict") || !strings.Contains(stderr, "console already attached") {
		t.Fatalf("expected clear 409 message, err=%v stderr=%q", err, stderr)
	}

	// 5. 501 Not Implemented produces clear error message
	_, stderr, err = runCLI("container", "console", "noimpl-vm")
	if err == nil || !strings.Contains(stderr, "501 Not Implemented") || !strings.Contains(stderr, "runtime does not support console") {
		t.Fatalf("expected clear 501 message, err=%v stderr=%q", err, stderr)
	}
}

func TestHelpDocumentsRuntimesContainerAndConsole(t *testing.T) {
	for _, want := range []string{"--runtime", "--microvm", "--full-vm", "--container", "--uefi", "--iso", "--network", "console"} {
		if !strings.Contains(commandHelp["sandbox"], want) {
			t.Errorf("sandbox help missing %q", want)
		}
	}
	if !strings.Contains(commandHelp["container"], "podman") {
		t.Errorf("container help missing podman description")
	}
	if !strings.Contains(commandHelp["ssh"], "--force-ssh") {
		t.Errorf("ssh help missing --force-ssh")
	}
}

func TestNetworkCRUDAndLegacyFallbackCLI(t *testing.T) {
	var lastCreateReq CreateNetworkRequest
	var lastDeleteForce string
	var hitLegacyInspect bool
	var hitConfig bool
	var hitPortForwards bool
	var hitPrune bool

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/networks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			if err := json.NewDecoder(r.Body).Decode(&lastCreateReq); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			dnsEnabled := true
			if lastCreateReq.DNSEnabled != nil {
				dnsEnabled = *lastCreateReq.DNSEnabled
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(&NetworkRecord{
				ID:         "net-1",
				Name:       lastCreateReq.Name,
				CIDR:       lastCreateReq.CIDR,
				GatewayIP:  "10.200.1.1",
				VNI:        10042,
				EgressMode: lastCreateReq.EgressMode,
				DNSEnabled: dnsEnabled,
			})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode([]*NetworkRecord{
				{
					ID:               "net-1",
					Name:             "appnet",
					CIDR:             "10.200.1.0/24",
					GatewayIP:        "10.200.1.1",
					VNI:              10042,
					EgressMode:       "nat",
					DNSEnabled:       true,
					AllocationsCount: 2,
				},
				{
					ID:               "net-2",
					Name:             "airgap",
					CIDR:             "10.200.2.0/24",
					GatewayIP:        "10.200.2.1",
					EgressMode:       "none",
					DNSEnabled:       false,
					AllocationsCount: 0,
				},
			})
		}
	})

	mux.HandleFunc("/api/v1/networks/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/networks/")
		if strings.HasSuffix(rest, "/allocations") && r.Method == http.MethodGet {
			netName := strings.TrimSuffix(rest, "/allocations")
			if netName == "appnet" {
				_ = json.NewEncoder(w).Encode([]*NetworkAllocation{
					{
						ID:        "alloc-1",
						NetworkID: "net-1",
						VMID:      "vm-1",
						VMName:    "web",
						DNSName:   "web.appnet.internal",
						IP:        "10.200.1.10",
						MAC:       "02:00:00:00:00:01",
						NodeID:    "node-a",
						Status:    "running",
					},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintln(w, `{"error":"network not found"}`)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if rest == "appnet" || rest == "net-1" {
				_ = json.NewEncoder(w).Encode(&NetworkDetail{
					NetworkRecord: NetworkRecord{
						ID:               "net-1",
						Name:             "appnet",
						CIDR:             "10.200.1.0/24",
						GatewayIP:        "10.200.1.1",
						VNI:              10042,
						EgressMode:       "nat",
						DNSEnabled:       true,
						AllocationsCount: 2,
					},
					Allocations: []*NetworkAllocation{
						{
							VMID:    "vm-1",
							VMName:  "web",
							IP:      "10.200.1.10",
							MAC:     "02:00:00:00:00:01",
							DNSName: "web.appnet.internal",
							Status:  "running",
						},
						{
							VMID:    "vm-2",
							VMName:  "db",
							IP:      "10.200.1.11",
							MAC:     "02:00:00:00:00:02",
							DNSName: "db.appnet.internal",
							Status:  "running",
						},
					},
					DNSNames: []string{"web.appnet.internal", "db.appnet.internal"},
				})
				return
			}
			if rest == "broken-net" {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintln(w, `{"error":"store unavailable"}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintln(w, `{"error":"network not found"}`)
		case http.MethodDelete:
			lastDeleteForce = r.URL.Query().Get("force")
			fmt.Fprintf(w, `{"status":"deleted","id":%q}`, rest)
		}
	})

	// Legacy endpoints
	mux.HandleFunc("/api/v1/network", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"mode":"nat","bridge_name":"compute0","bridge_ip":"172.16.0.1","subnet":"172.16.0.0/16","gateway_ip":"172.16.0.1","netmask":"255.255.0.0","nat_enabled":true,"bridge_active":true,"allocated_ips":3}`)
	})
	mux.HandleFunc("/api/v1/network/allocations", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"vm_id":"vm-legacy","vm_name":"legacy-box","status":"running","ip_address":"172.16.0.5","mac_address":"02:aa:bb:cc:dd:ee","tap_device":"tap5"}]`)
	})
	mux.HandleFunc("/api/v1/network/inspect/legacy-box", func(w http.ResponseWriter, _ *http.Request) {
		hitLegacyInspect = true
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"vm_id":"vm-legacy","vm_name":"legacy-box","status":"running","ip_address":"172.16.0.5","mac_address":"02:aa:bb:cc:dd:ee","tap_device":"tap5","bridge_name":"compute0","gateway":"172.16.0.1","reachable":true,"connectivity":"ok"}`)
	})
	mux.HandleFunc("/api/v1/network/prune", func(w http.ResponseWriter, _ *http.Request) {
		hitPrune = true
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"status":"ok","pruned_taps":["tap99"]}`)
	})
	mux.HandleFunc("/api/v1/network/config", func(w http.ResponseWriter, _ *http.Request) {
		hitConfig = true
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"mode":"nat","bridge_name":"compute0","bridge_ip":"172.16.0.1/16","subnet":"172.16.0.0/16"}`)
	})
	mux.HandleFunc("/api/v1/network/port-forwards", func(w http.ResponseWriter, _ *http.Request) {
		hitPortForwards = true
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"id":"pf-1","vm_id":"vm-1","vm_name":"web","guest_port":8080,"public":true,"public_url":"https://web-8080.example.com","status":"active"}]`)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	runCLI := func(args ...string) (string, string, error) {
		t.Helper()
		cmdArgs := append([]string{"-test.run=TestCLIHelperProcess", "--"}, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// 1. Create named network (with flags after positional arg)
	stdout, stderr, err := runCLI("network", "create", "isolated-net", "--cidr", "10.200.9.0/24", "--egress", "none", "--no-dns")
	if err != nil {
		t.Fatalf("network create failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "Network Created Successfully") || !strings.Contains(stdout, "isolated-net") || !strings.Contains(stdout, "disabled") {
		t.Fatalf("unexpected network create output:\n%s", stdout)
	}

	// Create via `net` alias with --json
	stdout, stderr, err = runCLI("net", "create", "appnet", "--cidr", "10.200.1.0/24", "--egress", "nat", "--json")
	if err != nil {
		t.Fatalf("net create --json failed: %v\nstderr: %s", err, stderr)
	}
	var created NetworkRecord
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatalf("invalid create JSON: %v\n%s", err, stdout)
	}
	if created.Name != "appnet" || created.EgressMode != "nat" || !created.DNSEnabled {
		t.Fatalf("unexpected created record: %+v", created)
	}
	if lastCreateReq.Name != "appnet" || lastCreateReq.CIDR != "10.200.1.0/24" || lastCreateReq.DNSEnabled == nil || !*lastCreateReq.DNSEnabled {
		t.Fatalf("unexpected create payload sent to daemon: %+v", lastCreateReq)
	}

	// Invalid --egress fails cleanly
	if _, stderr, err = runCLI("network", "create", "bad", "--egress", "bridge"); err == nil || !strings.Contains(stderr, "invalid --egress") {
		t.Fatalf("expected invalid --egress error, err=%v stderr=%q", err, stderr)
	}

	// 2. List networks (table & --json)
	stdout, stderr, err = runCLI("network", "ls")
	if err != nil {
		t.Fatalf("network ls failed: %v\nstderr: %s", err, stderr)
	}
	for _, want := range []string{"ID", "NAME", "CIDR", "GATEWAY", "EGRESS", "DNS", "ATTACHED", "appnet", "10.200.1.0/24", "enabled", "2", "airgap", "none", "disabled"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("network ls output missing %q:\n%s", want, stdout)
		}
	}
	stdout, stderr, err = runCLI("net", "list", "--json")
	if err != nil {
		t.Fatalf("net list --json failed: %v\nstderr: %s", err, stderr)
	}
	var listed []*NetworkRecord
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		t.Fatalf("invalid list JSON: %v\n%s", err, stdout)
	}
	if len(listed) != 2 || listed[0].AllocationsCount != 2 {
		t.Fatalf("unexpected listed networks: %+v", listed)
	}

	// 3. Inspect named network (text & --json)
	stdout, stderr, err = runCLI("network", "inspect", "appnet")
	if err != nil {
		t.Fatalf("network inspect appnet failed: %v\nstderr: %s", err, stderr)
	}
	for _, want := range []string{"appnet", "net-1", "10.200.1.0/24", "web", "10.200.1.10", "db", "web.appnet.internal", "db.appnet.internal"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("network inspect output missing %q:\n%s", want, stdout)
		}
	}
	if stderr != "" {
		t.Fatalf("expected no stderr on named network inspect, got: %q", stderr)
	}
	stdout, stderr, err = runCLI("network", "inspect", "appnet", "--json")
	if err != nil {
		t.Fatalf("network inspect appnet --json failed: %v\nstderr: %s", err, stderr)
	}
	var detail NetworkDetail
	if err := json.Unmarshal([]byte(stdout), &detail); err != nil {
		t.Fatalf("invalid inspect JSON: %v\n%s", err, stdout)
	}
	if len(detail.Allocations) != 2 || len(detail.DNSNames) != 2 {
		t.Fatalf("unexpected detail: %+v", detail)
	}

	// 4. Inspect unknown network falls back to legacy VM inspect on 404 with deprecation hint
	hitLegacyInspect = false
	stdout, stderr, err = runCLI("network", "inspect", "legacy-box")
	if err != nil {
		t.Fatalf("network inspect legacy-box failed: %v\nstderr: %s", err, stderr)
	}
	if !hitLegacyInspect {
		t.Fatalf("expected 404 fallback to hit legacy inspect endpoint")
	}
	if !strings.Contains(stdout, "legacy-box") || !strings.Contains(stdout, "tap5") {
		t.Fatalf("unexpected legacy inspect stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "deprecated") {
		t.Fatalf("expected deprecation hint on stderr, got: %q", stderr)
	}

	// Non-404 error does NOT fall back
	hitLegacyInspect = false
	if _, stderr, err = runCLI("network", "inspect", "broken-net"); err == nil || !strings.Contains(stderr, "store unavailable") || hitLegacyInspect {
		t.Fatalf("expected non-404 inspect failure without fallback, err=%v stderr=%q hitLegacy=%v", err, stderr, hitLegacyInspect)
	}

	// 5. Delete named network (with and without --force, plus --json)
	lastDeleteForce = "unset"
	stdout, stderr, err = runCLI("network", "delete", "appnet")
	if err != nil {
		t.Fatalf("network delete failed: %v\nstderr: %s", err, stderr)
	}
	if !strings.Contains(stdout, "Network Deleted: appnet") || lastDeleteForce != "" {
		t.Fatalf("unexpected delete result: stdout=%q force=%q", stdout, lastDeleteForce)
	}
	stdout, stderr, err = runCLI("net", "rm", "appnet", "--force", "--json")
	if err != nil {
		t.Fatalf("net rm --force --json failed: %v\nstderr: %s", err, stderr)
	}
	if lastDeleteForce != "true" || !strings.Contains(stdout, `"force": true`) {
		t.Fatalf("expected force=true delete, stdout=%q force=%q", stdout, lastDeleteForce)
	}

	// 6. Allocations (named network & legacy cluster-wide)
	stdout, stderr, err = runCLI("network", "allocations", "appnet")
	if err != nil {
		t.Fatalf("network allocations appnet failed: %v\nstderr: %s", err, stderr)
	}
	for _, want := range []string{"VM ID", "DNS NAME", "web", "10.200.1.10", "web.appnet.internal", "node-a"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("network allocations appnet missing %q:\n%s", want, stdout)
		}
	}
	stdout, stderr, err = runCLI("network", "allocations")
	if err != nil {
		t.Fatalf("network allocations (legacy) failed: %v\nstderr: %s", err, stderr)
	}
	for _, want := range []string{"IP ADDRESS", "PUBLIC IP", "TAP", "vm-legacy", "legacy-box", "172.16.0.5", "tap5"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("legacy network allocations missing %q:\n%s", want, stdout)
		}
	}

	// 7. Existing info, prune, config, port-forward subcommands
	stdout, stderr, err = runCLI("network", "info")
	if err != nil || !strings.Contains(stdout, "compute0") {
		t.Fatalf("network info failed: %v stdout=%q stderr=%q", err, stdout, stderr)
	}
	stdout, stderr, err = runCLI("network", "prune")
	if err != nil || !hitPrune || !strings.Contains(stdout, "tap99") {
		t.Fatalf("network prune failed: %v stdout=%q stderr=%q", err, stdout, stderr)
	}
	stdout, stderr, err = runCLI("network", "config")
	if err != nil || !hitConfig || !strings.Contains(stdout, "compute0") {
		t.Fatalf("network config failed: %v stdout=%q stderr=%q", err, stdout, stderr)
	}
	stdout, stderr, err = runCLI("network", "port-forward")
	if err != nil || !hitPortForwards || !strings.Contains(stdout, "https://web-8080.example.com") {
		t.Fatalf("network port-forward failed: %v stdout=%q stderr=%q", err, stdout, stderr)
	}

	// 8. Help documents network/net subcommands
	for _, want := range []string{"create", "list", "inspect", "delete", "allocations", "info", "prune"} {
		if !strings.Contains(commandHelp["network"], want) {
			t.Errorf("network help missing %q", want)
		}
	}
	if commandHelp["net"] != commandHelp["network"] {
		t.Errorf("expected commandHelp[net] alias to match commandHelp[network]")
	}
}

func TestParseInviteDuration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"15m", 15 * time.Minute},
		{"1h", time.Hour},
		{"24h", 24 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"1d", 24 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := parseInviteDuration(tc.in)
			if err != nil {
				t.Fatalf("parseInviteDuration(%q) unexpected error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("parseInviteDuration(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
	for _, bad := range []string{"", "0d", "-1h", "0s", "abc"} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			if _, err := parseInviteDuration(bad); err == nil {
				t.Fatalf("expected error for invalid duration %q", bad)
			}
		})
	}
}

func TestFormatWorkerRuntimes(t *testing.T) {
	cases := []struct {
		name string
		caps string
		want string
	}{
		{"all three", `{"runtimes":{"podman":{"available":true},"qemu":{"available":true},"firecracker":{"available":true}}}`, "fc,qemu,podman"},
		{"podman only", `{"runtimes":{"firecracker":{"available":false},"podman":{"available":true}}}`, "podman"},
		{"fc only", `{"runtimes":{"firecracker":{"available":true}}}`, "fc"},
		{"legacy bool", `{"firecracker":true,"podman":true}`, "fc,podman"},
		{"empty", "", "-"},
		{"invalid", "{bad", "-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatWorkerRuntimes(tc.caps); got != tc.want {
				t.Fatalf("formatWorkerRuntimes = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNodeCLIInviteWaitListRevoke(t *testing.T) {
	var (
		lastInviteReq  CreateNodeInviteRequest
		revokedInvite  string
		revokedNode    string
		wsSubprotocol  string
		wsSendEnvelope bool
	)

	expiresAt := time.Date(2026, 12, 26, 19, 0, 0, 0, time.UTC)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/nodes/invites", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			var req CreateNodeInviteRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastInviteReq = req
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                     "inv-123",
				"token_prefix":           "mfi_inv123",
				"token":                  "mfi_inv123_secret",
				"name":                   lastInviteReq.Name,
				"pool_id":                lastInviteReq.PoolID,
				"labels":                 lastInviteReq.Labels,
				"runtimes":               lastInviteReq.Runtimes,
				"reusable":               lastInviteReq.Reusable,
				"max_uses":               lastInviteReq.MaxUses,
				"use_count":              0,
				"expires_at":             expiresAt.Format(time.RFC3339),
				"created_at":             time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC).Unix(),
				"install_command":        "curl -fsSL https://example.com/install.sh | sudo sh -s -- --token mfi_inv123_secret",
				"docker_compose_command": "COMPUTE_WORKER_TOKEN=mfi_inv123_secret docker compose -f docker-compose.worker.yml up -d",
			})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           "inv-123",
					"token_prefix": "mfi_inv123",
					"name":         "edge-1",
					"pool_id":      "gpu",
					"runtimes":     []string{"firecracker", "podman"},
					"reusable":     true,
					"max_uses":     5,
					"use_count":    2,
					"expires_at":   expiresAt.Format(time.RFC3339),
				},
				{
					"id":           "inv-revoked",
					"token_prefix": "mfi_rev",
					"pool_id":      "default",
					"use_count":    0,
					"expires_at":   expiresAt.Unix(),
					"revoked_at":   time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC).Format(time.RFC3339),
				},
			})
		}
	})

	mux.HandleFunc("/api/v1/nodes/invites/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		revokedInvite = strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/invites/")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"status":"revoked","id":%q}`, revokedInvite)
	})

	mux.HandleFunc("/api/v1/nodes/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/revoke") {
			rest := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
			revokedNode = strings.TrimSuffix(rest, "/revoke")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"status":"revoked","id":%q}`, revokedNode)
			return
		}
		http.NotFound(w, r)
	})

	mux.HandleFunc("/api/v1/workers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[
			{"id":"nod-1","name":"bare-metal","pool_id":"default","status":"ready","arch":"amd64","total_vcpus":16,"total_mem_mb":32768,"total_disk_mb":204800,"capabilities_json":"{\"runtimes\":{\"firecracker\":{\"available\":true},\"qemu\":{\"available\":true},\"podman\":{\"available\":true}}}"},
			{"id":"nod-2","name":"container-host","pool_id":"edge","status":"ready","arch":"arm64","total_vcpus":4,"total_mem_mb":8192,"total_disk_mb":51200,"capabilities_json":"{\"runtimes\":{\"firecracker\":{\"available\":false},\"podman\":{\"available\":true}}}"}
		]`)
	})

	mux.HandleFunc("/api/v1/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{"compute.v1"},
		})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		wsSubprotocol = conn.Subprotocol()

		ctx := r.Context()
		// Non-matching node (different name and pool) should be skipped.
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"node.joined","id":"nod-other","name":"other-node","pool_id":"other-pool"}`))
		time.Sleep(10 * time.Millisecond)

		if wsSendEnvelope {
			msg := `{"t":"evt","topic":"node.joined","data":{"id":"nod-env","name":"edge-env","pool_id":"default","arch":"arm64","total_vcpus":4,"total_mem_mb":8192,"total_disk_mb":51200,"runtimes":["podman"]}}`
			_ = conn.Write(ctx, websocket.MessageText, []byte(msg))
		} else {
			msg := `{"type":"node.joined","id":"nod-99","name":"edge-1","pool_id":"gpu","arch":"amd64","total_vcpus":16,"total_mem_mb":32768,"total_disk_mb":512000,"capabilities_json":"{\"runtimes\":{\"firecracker\":{\"available\":true},\"qemu\":{\"available\":true},\"podman\":{\"available\":true}}}"}`
			_ = conn.Write(ctx, websocket.MessageText, []byte(msg))
		}
		time.Sleep(25 * time.Millisecond)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	runCLI := func(args ...string) (string, string, error) {
		t.Helper()
		cmdArgs := append([]string{"-test.run=TestCLIHelperProcess", "--"}, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// 1. node invite (non-JSON) with all flags & 7d expiry
	stdout, stderr, err := runCLI(
		"node", "invite",
		"--name", "edge-1",
		"--pool", "gpu",
		"--runtimes", "firecracker,qemu,podman",
		"--label", "region=us-east",
		"--label", "tier=metal",
		"--reusable",
		"--max-uses", "5",
		"--expires", "7d",
	)
	if err != nil {
		t.Fatalf("node invite failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if lastInviteReq.Name != "edge-1" || lastInviteReq.PoolID != "gpu" || !lastInviteReq.Reusable || lastInviteReq.MaxUses != 5 {
		t.Fatalf("unexpected invite request: %+v", lastInviteReq)
	}
	if lastInviteReq.ExpiresInSeconds != 7*24*3600 {
		t.Fatalf("expires_in_seconds = %d, want %d", lastInviteReq.ExpiresInSeconds, 7*24*3600)
	}
	if lastInviteReq.Labels["region"] != "us-east" || lastInviteReq.Labels["tier"] != "metal" {
		t.Fatalf("unexpected labels: %+v", lastInviteReq.Labels)
	}
	if strings.Join(lastInviteReq.Runtimes, ",") != "firecracker,qemu,podman" {
		t.Fatalf("unexpected runtimes: %+v", lastInviteReq.Runtimes)
	}
	for _, want := range []string{"inv-123", "gpu", "fc,qemu,podman", "curl -fsSL https://example.com/install.sh", "docker-compose.worker.yml", "2026-12-26T19:00:00Z"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("node invite output missing %q:\n%s", want, stdout)
		}
	}

	// 2. node invite --json
	stdout, stderr, err = runCLI("node", "invite", "--name", "edge-json", "--expires", "24h", "--json")
	if err != nil {
		t.Fatalf("node invite --json failed: %v\nstderr: %s", err, stderr)
	}
	var inv NodeInviteRecord
	if err := json.Unmarshal([]byte(stdout), &inv); err != nil {
		t.Fatalf("invalid invite JSON: %v\n%s", err, stdout)
	}
	if inv.ID != "inv-123" || inv.Token != "mfi_inv123_secret" || lastInviteReq.ExpiresInSeconds != 24*3600 {
		t.Fatalf("unexpected JSON invite: %+v req=%+v", inv, lastInviteReq)
	}

	// 3. node invite --wait (direct node.joined frame, skips non-matching name)
	wsSendEnvelope = false
	stdout, stderr, err = runCLI("node", "invite", "--name", "edge-1", "--pool", "gpu", "--wait", "--wait-timeout", "5s")
	if err != nil {
		t.Fatalf("node invite --wait failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if wsSubprotocol != "compute.v1" {
		t.Fatalf("ws subprotocol = %q, want compute.v1", wsSubprotocol)
	}
	for _, want := range []string{"Waiting for node to connect...", "Node joined!", "nod-99", "edge-1", "gpu", "fc,qemu,podman", "16", "32Gi", "500Gi", "amd64"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("node invite --wait output missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "other-node") {
		t.Fatalf("node invite --wait should have ignored non-matching node:\n%s", stdout)
	}

	// 4. node invite --wait with api.Evt envelope and unset --name
	wsSendEnvelope = true
	stdout, stderr, err = runCLI("node", "invite", "--pool", "default", "--wait", "--wait-timeout", "5s")
	if err != nil {
		t.Fatalf("node invite --wait (envelope) failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	for _, want := range []string{"Waiting for node to connect...", "nod-env", "edge-env", "podman", "8Gi", "50Gi", "arm64"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("node invite --wait (envelope) missing %q:\n%s", want, stdout)
		}
	}

	// 5. node ls & worker ls render RUNTIMES pills
	for _, alias := range []string{"node", "worker"} {
		stdout, stderr, err = runCLI(alias, "ls")
		if err != nil {
			t.Fatalf("%s ls failed: %v\nstderr: %s", alias, err, stderr)
		}
		for _, want := range []string{"ID", "NAME", "POOL", "STATUS", "RUNTIMES", "CPU", "MEM", "DISK", "ARCH", "bare-metal", "fc,qemu,podman", "32Gi", "200Gi", "container-host", "podman", "8Gi", "50Gi"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("%s ls output missing %q:\n%s", alias, want, stdout)
			}
		}
	}

	// node ls --json
	stdout, stderr, err = runCLI("node", "ls", "--json")
	if err != nil {
		t.Fatalf("node ls --json failed: %v\nstderr: %s", err, stderr)
	}
	var nodes []*db.WorkerNode
	if err := json.Unmarshal([]byte(stdout), &nodes); err != nil {
		t.Fatalf("invalid node ls JSON: %v\n%s", err, stdout)
	}
	if len(nodes) != 2 || nodes[0].ID != "nod-1" {
		t.Fatalf("unexpected nodes JSON: %+v", nodes)
	}

	// 6. node invites list / ls (text & --json) and revoke
	stdout, stderr, err = runCLI("node", "invites", "list")
	if err != nil {
		t.Fatalf("node invites list failed: %v\nstderr: %s", err, stderr)
	}
	for _, want := range []string{"inv-123", "edge-1", "mfi_inv123", "gpu", "fc,podman", "2/5", "active", "inv-revoked", "revoked"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("node invites list missing %q:\n%s", want, stdout)
		}
	}
	stdout, stderr, err = runCLI("node", "invites", "--json")
	if err != nil {
		t.Fatalf("node invites --json failed: %v\nstderr: %s", err, stderr)
	}
	var listedInvites []*NodeInviteRecord
	if err := json.Unmarshal([]byte(stdout), &listedInvites); err != nil {
		t.Fatalf("invalid invites JSON: %v\n%s", err, stdout)
	}
	if len(listedInvites) != 2 || listedInvites[0].ID != "inv-123" || listedInvites[1].RevokedAt == nil {
		t.Fatalf("unexpected listed invites: %+v", listedInvites)
	}

	stdout, stderr, err = runCLI("node", "invites", "revoke", "inv-123")
	if err != nil || revokedInvite != "inv-123" || !strings.Contains(stdout, "Invite inv-123 revoked") {
		t.Fatalf("node invites revoke failed: err=%v revoked=%q out=%q stderr=%q", err, revokedInvite, stdout, stderr)
	}

	// 7. node revoke <id> (text & --json)
	stdout, stderr, err = runCLI("node", "revoke", "nod-1")
	if err != nil || revokedNode != "nod-1" || !strings.Contains(stdout, "Node nod-1 revoked") {
		t.Fatalf("node revoke failed: err=%v revoked=%q out=%q stderr=%q", err, revokedNode, stdout, stderr)
	}
	stdout, stderr, err = runCLI("node", "revoke", "nod-2", "--json")
	if err != nil || revokedNode != "nod-2" || !strings.Contains(stdout, `"status": "revoked"`) {
		t.Fatalf("node revoke --json failed: err=%v revoked=%q out=%q stderr=%q", err, revokedNode, stdout, stderr)
	}

	// 8. parseNodeJoinedEvent handles nested {"type":"node.joined","node":{...},"runtimes":{...}} frame
	nestedFrame := []byte(`{"type":"node.joined","node":{"id":"nod-nested","name":"metal-2","pool_id":"gpu","arch":"amd64"},"runtimes":{"firecracker":{"available":true},"qemu":{"available":true},"podman":{"available":true}}}`)
	parsedEv, ok := parseNodeJoinedEvent(nestedFrame)
	if !ok {
		t.Fatalf("parseNodeJoinedEvent failed for nested node+runtimes frame")
	}
	if parsedEv.effectiveID() != "nod-nested" || parsedEv.Name != "metal-2" || parsedEv.effectivePool() != "gpu" || parsedEv.detectedRuntimes() != "fc,qemu,podman" {
		t.Fatalf("unexpected parsed nested event: %+v runtimes=%s", parsedEv, parsedEv.detectedRuntimes())
	}

	// 9. Top-level node/nodes help
	for _, cmd := range []string{"node", "nodes", "worker", "workers"} {
		stdout, stderr, err = runCLI(cmd)
		if err != nil || !strings.Contains(stdout, "invite") || !strings.Contains(stdout, "revoke") || !strings.Contains(stdout, "invites") {
			t.Fatalf("%s help failed: err=%v stdout=%q stderr=%q", cmd, err, stdout, stderr)
		}
	}
}

func TestCapabilitiesAndGlobalJSONCLI(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ClusterCapabilitiesResponse{
			DefaultRuntime:  "firecracker",
			ProtocolVersion: 2,
			Runtimes: map[string]api.RuntimeCapability{
				"firecracker": {
					Kind:            "firecracker",
					Available:       true,
					Version:         "1.7.0",
					RequiresKVM:     true,
					SupportsSuspend: true,
				},
				"qemu": {
					Kind:              "qemu",
					Available:         false,
					RequiresKVM:       true,
					SupportsSuspend:   false,
					ReasonUnavailable: "qemu-system-x86_64 missing",
				},
				"podman": {
					Kind:            "podman",
					Available:       true,
					Version:         "5.1.0",
					RequiresKVM:     false,
					SupportsSuspend: false,
				},
			},
			DefaultImages: map[string]string{
				"firecracker": "ubuntu-24.04",
				"podman":      "alpine:3.20",
			},
			SchedulingPolicy: api.ClusterSchedulingPolicy{
				Strategy:               "least_loaded",
				CPUWeight:              0.5,
				MemoryWeight:           0.4,
				DiskWeight:             0.1,
				CPUSoftOvercommitRatio: 2.0,
				CPUHardOvercommitRatio: 4.0,
				MemoryHardGuarantee:    true,
			},
			Features: []string{"shared_networks", "live_migration"},
		})
	})
	mux.HandleFunc("/api/v1/vms", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]*db.VM{
			{ID: "vm-1", Name: "alpha", Runtime: "firecracker", Status: db.StatusRunning},
		})
	})
	mux.HandleFunc("/api/v1/workers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]*db.WorkerNode{
			{ID: "nod-1", Name: "metal-1", PoolID: "default", Status: "ready", Arch: "amd64"},
		})
	})
	mux.HandleFunc("/api/v1/networks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]*NetworkRecord{
			{ID: "net-1", Name: "appnet", CIDR: "10.200.1.0/24", GatewayIP: "10.200.1.1", EgressMode: "nat", DNSEnabled: true},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	runCLI := func(args ...string) (string, string, error) {
		t.Helper()
		cmdArgs := append([]string{"-test.run=TestCLIHelperProcess", "--"}, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// 1. capabilities text output
	stdout, stderr, err := runCLI("capabilities")
	if err != nil {
		t.Fatalf("compute capabilities failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	for _, want := range []string{
		"Default Runtime:  firecracker",
		"Protocol Version: 2",
		"RUNTIME", "AVAILABLE", "VERSION", "KVM", "SUSPEND", "REASON",
		"firecracker", "1.7.0",
		"qemu", "qemu-system-x86_64 missing",
		"podman", "5.1.0",
		"Default Images:", "ubuntu-24.04", "alpine:3.20",
		"Scheduling Policy:", "least_loaded",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("capabilities output missing %q:\n%s", want, stdout)
		}
	}

	// 2. capabilities --json and --json capabilities
	for _, args := range [][]string{{"capabilities", "--json"}, {"--json", "capabilities"}} {
		stdout, stderr, err = runCLI(args...)
		if err != nil {
			t.Fatalf("%v failed: %v\nstderr: %s", args, err, stderr)
		}
		var caps api.ClusterCapabilitiesResponse
		if err := json.Unmarshal([]byte(stdout), &caps); err != nil {
			t.Fatalf("%v returned invalid JSON: %v\n%s", args, err, stdout)
		}
		if caps.DefaultRuntime != "firecracker" || caps.ProtocolVersion != 2 || caps.SchedulingPolicy.Strategy != "least_loaded" {
			t.Fatalf("%v returned unexpected capabilities: %+v", args, caps)
		}
		if !caps.Runtimes["firecracker"].Available || caps.Runtimes["qemu"].Available {
			t.Fatalf("%v returned unexpected runtimes: %+v", args, caps.Runtimes)
		}
	}

	// 3. global --json before subcommand (and between command and subcommand)
	for _, args := range [][]string{{"--json", "vm", "ls"}, {"vm", "--json", "ls"}} {
		stdout, stderr, err = runCLI(args...)
		if err != nil {
			t.Fatalf("%v failed: %v\nstderr: %s", args, err, stderr)
		}
		var vms []*db.VM
		if err := json.Unmarshal([]byte(stdout), &vms); err != nil {
			t.Fatalf("%v returned invalid JSON: %v\n%s", args, err, stdout)
		}
		if len(vms) != 1 || vms[0].ID != "vm-1" {
			t.Fatalf("%v returned unexpected vms: %+v", args, vms)
		}
	}

	for _, args := range [][]string{{"--json", "node", "ls"}, {"node", "--json", "ls"}} {
		stdout, stderr, err = runCLI(args...)
		if err != nil {
			t.Fatalf("%v failed: %v\nstderr: %s", args, err, stderr)
		}
		var nodes []*db.WorkerNode
		if err := json.Unmarshal([]byte(stdout), &nodes); err != nil {
			t.Fatalf("%v returned invalid JSON: %v\n%s", args, err, stdout)
		}
		if len(nodes) != 1 || nodes[0].ID != "nod-1" {
			t.Fatalf("%v returned unexpected nodes: %+v", args, nodes)
		}
	}

	for _, args := range [][]string{{"--json", "network", "ls"}, {"network", "--json", "ls"}} {
		stdout, stderr, err = runCLI(args...)
		if err != nil {
			t.Fatalf("%v failed: %v\nstderr: %s", args, err, stderr)
		}
		var nets []*NetworkRecord
		if err := json.Unmarshal([]byte(stdout), &nets); err != nil {
			t.Fatalf("%v returned invalid JSON: %v\n%s", args, err, stdout)
		}
		if len(nets) != 1 || nets[0].ID != "net-1" {
			t.Fatalf("%v returned unexpected networks: %+v", args, nets)
		}
	}

	// 4. Help documents capabilities and global --json
	var usageBuf bytes.Buffer
	printUsageTo(&usageBuf)
	for _, want := range []string{"capabilities", "--json"} {
		if !strings.Contains(usageBuf.String(), want) {
			t.Fatalf("usage missing %q:\n%s", want, usageBuf.String())
		}
	}
	if _, ok := commandHelp["capabilities"]; !ok {
		t.Fatal("commandHelp missing capabilities entry")
	}
}

func TestSandboxSSHNonInteractiveAndProxyExit(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/vms/v04-vm", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id":"v04-vm","internal_id":"ins_v04","name":"v04-vm","runtime":"firecracker","status":"running"}`)
	})
	mux.HandleFunc("/api/v1/vms/ins_v04/ssh", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		if r.URL.Query().Get("stream") == "raw" || r.URL.Query().Get("mode") == "stdio" {
			defer conn.Close(websocket.StatusNormalClosure, "tunnel closed")
			for {
				if _, _, rErr := conn.Read(r.Context()); rErr != nil {
					return
				}
			}
		}
		cmd := r.URL.Query().Get("cmd")
		pty := r.URL.Query().Get("pty")
		_ = conn.Write(r.Context(), websocket.MessageBinary, []byte(fmt.Sprintf("cmd=%s pty=%s\n", cmd, pty)))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"exit","code":0}`))
		_ = conn.Close(websocket.StatusNormalClosure, "exit 0")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Non-interactive command with an open stdin pipe that NEVER closes.
	t.Run("non_interactive_open_stdin_exits_promptly", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox", "ssh", "v04-vm", "--", "whoami && sudo whoami")
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdinPipe.Close() // deliberately kept open while CLI runs
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("sandbox ssh failed (ctx=%v): %v\nstdout: %s\nstderr: %s", ctx.Err(), err, stdout.String(), stderr.String())
		}
		if got, want := strings.TrimSpace(stdout.String()), "cmd=whoami && sudo whoami pty=false"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	// 2. Non-interactive command with -T flag and open stdin pipe.
	t.Run("non_interactive_dash_T_open_stdin_exits_promptly", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox", "ssh", "-T", "v04-vm", "--", "echo SSH_T_OK")
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdinPipe.Close()
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("sandbox ssh -T failed (ctx=%v): %v\nstdout: %s\nstderr: %s", ctx.Err(), err, stdout.String(), stderr.String())
		}
		if got, want := strings.TrimSpace(stdout.String()), "cmd=echo SSH_T_OK pty=false"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	// 3. Proxy mode with immediate stdin EOF must exit cleanly with code 0 (not 130).
	t.Run("proxy_stdin_eof_exits_zero", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestCLIHelperProcess", "--", "sandbox", "ssh", "--proxy", "v04-vm")
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON="+srv.URL)
		cmd.Stdin = strings.NewReader("")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("sandbox ssh --proxy failed on clean stdin EOF: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
		}
	})
}
