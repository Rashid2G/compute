package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
)

func TestIngressURL(t *testing.T) {
	client := NewDaemonClient("http://127.0.0.1:18080")
	cases := map[string]string{
		"/preview/@alice/web/8080/": "http://127.0.0.1:18080/preview/@alice/web/8080/",
		"https://web.compute.dev/":  "https://web.compute.dev/",
		"":                          "",
		"relative/path":             "http://127.0.0.1:18080/relative/path",
	}
	for in, want := range cases {
		if got := ingressURL(client, in); got != want {
			t.Errorf("ingressURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitPortArgs(t *testing.T) {
	flags, positional := splitPortArgs([]string{"web", "8080", "--private", "--subdomain", "app"})
	if len(positional) != 2 || positional[0] != "web" || positional[1] != "8080" {
		t.Fatalf("positional = %v", positional)
	}
	if strings.Join(flags, " ") != "--private --subdomain app" {
		t.Fatalf("flags = %v", flags)
	}

	negFlags, negPositional := splitPortArgs([]string{"v08", "-1"})
	if len(negFlags) != 0 {
		t.Fatalf("expected no flags for negative port, got %v", negFlags)
	}
	if len(negPositional) != 2 || negPositional[0] != "v08" || negPositional[1] != "-1" {
		t.Fatalf("expected negative port as positional arg, got %v", negPositional)
	}
}

func TestExposeInvalidPortSingleUsageBlock(t *testing.T) {
	runExpose := func(args ...string) (string, error) {
		t.Helper()
		cmdArgs := append([]string{"-test.run=TestCLIHelperProcess", "--"}, args...)
		cmd := exec.Command(os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(), "COMPUTE_TEST_HELPER=1", "COMPUTE_DAEMON=http://127.0.0.1:1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stderr.String(), err
	}

	stderr, err := runExpose("expose", "v08", "-1")
	if err == nil {
		t.Fatalf("expected non-zero exit for negative port")
	}
	if !strings.Contains(stderr, "invalid guest port") {
		t.Fatalf("expected invalid guest port error, got:\n%s", stderr)
	}
	if count := strings.Count(stderr, "Usage:"); count != 1 {
		t.Fatalf("expected exactly 1 Usage: block on stderr, got %d:\n%s", count, stderr)
	}

	stderrFlag, errFlag := runExpose("expose", "v08", "--not-a-real-flag")
	if errFlag == nil {
		t.Fatalf("expected non-zero exit for unknown flag")
	}
	if count := strings.Count(stderrFlag, "Usage:"); count != 1 {
		t.Fatalf("expected exactly 1 Usage: block on stderr for bad flag, got %d:\n%s", count, stderrFlag)
	}
}

func TestDaemonClientExposePort(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]interface{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/sandboxes/vm-1/expose", func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&db.PortForward{
			ID:        "pf_1",
			VMID:      "vm-1",
			VMName:    "web",
			GuestPort: 8080,
			Public:    true,
			PublicURL: "/preview/@alice/web/8080/",
		})
	})
	mux.HandleFunc("/api/v1/sandboxes/vm-1/unexpose", func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/api/v1/network/port-forwards", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("vm_id") != "vm-1" {
			t.Errorf("missing vm_id filter: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]*db.PortForward{{ID: "pf_1", VMID: "vm-1", GuestPort: 8080}})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	client := NewDaemonClient(strings.TrimPrefix(ts.URL, "http://"))

	pf, err := client.ExposePort(context.Background(), "vm-1", 8080, true, "")
	if err != nil {
		t.Fatalf("ExposePort: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/sandboxes/vm-1/expose" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	if gotBody["guest_port"].(float64) != 8080 || gotBody["public"] != true {
		t.Fatalf("body = %+v", gotBody)
	}
	if pf.PublicURL != "/preview/@alice/web/8080/" {
		t.Fatalf("public url = %q", pf.PublicURL)
	}

	pfs, err := client.ListPortForwards(context.Background(), "vm-1")
	if err != nil || len(pfs) != 1 {
		t.Fatalf("ListPortForwards = %+v, %v", pfs, err)
	}

	if err := client.UnexposePort(context.Background(), "vm-1", 8080); err != nil {
		t.Fatalf("UnexposePort: %v", err)
	}
	if gotBody["guest_port"].(float64) != 8080 {
		t.Fatalf("unexpose body = %+v", gotBody)
	}
}

func TestIngressURLUsesAdvertisedPublicURL(t *testing.T) {
	client := NewDaemonClient("http://127.0.0.1:18080")
	client.SetPublicURL("https://compute-lab.tailb1be99.ts.net")
	if got, want := ingressURL(client, "/preview/web/8080/"), "https://compute-lab.tailb1be99.ts.net/preview/web/8080/"; got != want {
		t.Fatalf("ingressURL = %q, want %q", got, want)
	}
	if got, want := ingressURL(client, "https://web.compute.dev/"), "https://web.compute.dev/"; got != want {
		t.Fatalf("absolute url = %q, want %q", got, want)
	}
}

func TestDiscoverPublicURLFromDaemon(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"public_url": "https://compute-lab.tailb1be99.ts.net/"})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	client := NewDaemonClient(strings.TrimPrefix(ts.URL, "http://"))
	client.DiscoverPublicURL(context.Background())
	if got, want := ingressURL(client, "/preview/web/8080/"), "https://compute-lab.tailb1be99.ts.net/preview/web/8080/"; got != want {
		t.Fatalf("ingressURL = %q, want %q", got, want)
	}

	// Discovery is one-shot; a failing daemon must not clear the cached value.
	client.DiscoverPublicURL(context.Background())
	if got := ingressURL(client, "/preview/web/8080/"); got == "" {
		t.Fatal("cached public url was lost")
	}
}
