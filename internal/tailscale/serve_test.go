package tailscale

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type fakeRunner struct {
	binPath string
	lookErr error
	calls   [][]string
	handler func(args []string) ([]byte, error)
}

func (f *fakeRunner) LookPath(file string) (string, error) {
	if f.lookErr != nil {
		return "", f.lookErr
	}
	if f.binPath == "" {
		return "/usr/bin/tailscale", nil
	}
	return f.binPath, nil
}

func (f *fakeRunner) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	copied := append([]string(nil), args...)
	f.calls = append(f.calls, copied)
	if f.handler != nil {
		return f.handler(copied)
	}
	return nil, nil
}

func TestInspect_NotInstalled(t *testing.T) {
	mgr := NewManagerWithRunner(&fakeRunner{lookErr: errors.New("not found")})
	st := mgr.Inspect(context.Background(), "127.0.0.1:18080", false, 443)
	if st.Available || st.Running || st.ServeActive {
		t.Fatalf("expected unavailable status, got %+v", st)
	}
	if st.ServeTarget != "http://127.0.0.1:18080" {
		t.Fatalf("unexpected serve_target: %q", st.ServeTarget)
	}
}

func TestInspect_RunningAndServeActive(t *testing.T) {
	r := &fakeRunner{
		handler: func(args []string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "status" {
				return []byte(`{
					"BackendState": "Running",
					"Self": {
						"DNSName": "compute-host.tail1234.ts.net.",
						"TailscaleIPs": ["fd7a:115c:a1e0::1", "100.64.9.10"]
					}
				}`), nil
			}
			if len(args) >= 3 && args[0] == "serve" && args[1] == "status" {
				return []byte(`{
					"TCP": {"443": {"HTTPS": true}},
					"Web": {
						"compute-host.tail1234.ts.net:443": {
							"Handlers": {
								"/": {"Proxy": "http://localhost:18080"}
							}
						}
					}
				}`), nil
			}
			return nil, errors.New("unexpected command")
		},
	}

	mgr := NewManagerWithRunner(r)
	st := mgr.Inspect(context.Background(), "127.0.0.1:18080", false, 443)
	if !st.Available || !st.Running || !st.ServeActive {
		t.Fatalf("expected available/running/serve_active, got %+v", st)
	}
	if st.DNSName != "compute-host.tail1234.ts.net" {
		t.Fatalf("unexpected dns_name: %q", st.DNSName)
	}
	if st.TailscaleIP != "100.64.9.10" {
		t.Fatalf("expected IPv4 first, got %q (%v)", st.TailscaleIP, st.TailscaleIPs)
	}
	if st.ServeURL != "https://compute-host.tail1234.ts.net" {
		t.Fatalf("unexpected serve_url: %q", st.ServeURL)
	}
	if st.ServeConflict != "" {
		t.Fatalf("expected no conflict, got %q", st.ServeConflict)
	}
}

func TestEnableAndDisableServe_RespectsConflictsAndUsesServeOnly(t *testing.T) {
	serveJSON := `{}`
	r := &fakeRunner{
		handler: func(args []string) ([]byte, error) {
			for _, a := range args {
				if a == "funnel" || a == "reset" {
					t.Fatalf("forbidden tailscale subcommand %q in args %v", a, args)
				}
			}
			if len(args) >= 2 && args[0] == "status" {
				return []byte(`{
					"BackendState": "Running",
					"Self": {
						"DNSName": "lab.tail9999.ts.net.",
						"TailscaleIPs": ["100.100.1.2"]
					}
				}`), nil
			}
			if len(args) >= 3 && args[0] == "serve" && args[1] == "status" {
				return []byte(serveJSON), nil
			}
			if len(args) == 5 && args[0] == "serve" && args[1] == "--bg" && args[2] == "--yes" && args[3] == "--https=8443" {
				serveJSON = `{
					"Web": {
						"lab.tail9999.ts.net:8443": {
							"Handlers": {
								"/": {"Proxy": "http://127.0.0.1:18080"}
							}
						}
					}
				}`
				return []byte("Available within your tailnet:\nhttps://lab.tail9999.ts.net:8443\n"), nil
			}
			if len(args) == 3 && args[0] == "serve" && args[1] == "--https=8443" && args[2] == "off" {
				serveJSON = `{}`
				return nil, nil
			}
			return nil, errors.New("unexpected args: " + strings.Join(args, " "))
		},
	}

	mgr := NewManagerWithRunner(r)

	// 1. Enable on port 8443
	st, err := mgr.EnableServe(context.Background(), "127.0.0.1:18080", false, 8443)
	if err != nil {
		t.Fatalf("EnableServe failed: %v", err)
	}
	if !st.ServeActive || st.ServePort != 8443 || st.ServeURL != "https://lab.tail9999.ts.net:8443" {
		t.Fatalf("unexpected enabled status: %+v", st)
	}

	// Verify exact enable command arguments
	wantEnable := []string{"serve", "--bg", "--yes", "--https=8443", "http://127.0.0.1:18080"}
	foundEnable := false
	for _, call := range r.calls {
		if reflect.DeepEqual(call, wantEnable) {
			foundEnable = true
			break
		}
	}
	if !foundEnable {
		t.Fatalf("expected call %v, got calls %v", wantEnable, r.calls)
	}

	// 2. Disable on port 8443
	st, err = mgr.DisableServe(context.Background(), "127.0.0.1:18080", false, 8443)
	if err != nil {
		t.Fatalf("DisableServe failed: %v", err)
	}
	if st.ServeActive {
		t.Fatalf("expected ServeActive=false after disable, got %+v", st)
	}
}

func TestServeConflict_RefusesToClobberOtherService(t *testing.T) {
	r := &fakeRunner{
		handler: func(args []string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "status" {
				return []byte(`{
					"BackendState": "Running",
					"Self": {
						"DNSName": "lab.tail9999.ts.net.",
						"TailscaleIPs": ["100.100.1.2"]
					}
				}`), nil
			}
			if len(args) >= 3 && args[0] == "serve" && args[1] == "status" {
				return []byte(`{
					"Web": {
						"lab.tail9999.ts.net:443": {
							"Handlers": {
								"/": {"Proxy": "http://localhost:3773"}
							}
						}
					}
				}`), nil
			}
			t.Fatalf("should not mutate serve config on conflict, got %v", args)
			return nil, nil
		},
	}

	mgr := NewManagerWithRunner(r)
	if _, err := mgr.EnableServe(context.Background(), "127.0.0.1:18080", false, 443); !errors.Is(err, ErrServePortConflict) {
		t.Fatalf("expected ErrServePortConflict on EnableServe, got %v", err)
	}
	if _, err := mgr.DisableServe(context.Background(), "127.0.0.1:18080", false, 443); !errors.Is(err, ErrServePortConflict) {
		t.Fatalf("expected ErrServePortConflict on DisableServe, got %v", err)
	}
}

func TestValidatePort(t *testing.T) {
	if p, err := ValidatePort(0); err != nil || p != 443 {
		t.Fatalf("expected 443 for 0, got %d, %v", p, err)
	}
	if _, err := ValidatePort(-1); !errors.Is(err, ErrInvalidPort) {
		t.Fatalf("expected ErrInvalidPort for -1, got %v", err)
	}
	if _, err := ValidatePort(70000); !errors.Is(err, ErrInvalidPort) {
		t.Fatalf("expected ErrInvalidPort for 70000, got %v", err)
	}
}
