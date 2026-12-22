package scheduler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
)

func waitForTestWorker(t *testing.T, reg *WorkerRegistry, workerID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := reg.Get(workerID); ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("worker %s did not register in time", workerID)
}

func TestWorkerRegistry_ConsoleBidirectionalAndResize(t *testing.T) {
	reg := NewWorkerRegistry()
	srv, _ := startRegistryTestServer(t, reg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	waitForTestWorker(t, reg, "wrk-rpc-1")

	var mu sync.Mutex
	var gotOpen api.WorkerConsoleOpen
	var gotResize api.WorkerConsoleResize
	resizeCh := make(chan struct{}, 1)

	// Fake worker handling worker.console.* frames.
	go func() {
		for {
			_, raw, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var head api.WorkerMessage
			if json.Unmarshal(raw, &head) != nil {
				continue
			}
			switch head.Type {
			case "worker.console.open":
				var open api.WorkerConsoleOpen
				if err := json.Unmarshal(raw, &open); err != nil {
					continue
				}
				mu.Lock()
				gotOpen = open
				mu.Unlock()
				// Send initial empty ready frame.
				ready, _ := json.Marshal(api.WorkerConsoleData{
					WorkerMessage: api.WorkerMessage{Version: 2, Type: "worker.console.data", WorkerID: "wrk-rpc-1"},
					SessionID:     open.SessionID,
				})
				_ = conn.Write(ctx, websocket.MessageText, ready)
			case "worker.console.data":
				var frame api.WorkerConsoleData
				if err := json.Unmarshal(raw, &frame); err != nil {
					continue
				}
				if frame.EOF {
					continue
				}
				payload, err := base64.StdEncoding.DecodeString(frame.Data)
				if err != nil {
					continue
				}
				echo, _ := json.Marshal(api.WorkerConsoleData{
					WorkerMessage: api.WorkerMessage{Version: 2, Type: "worker.console.data", WorkerID: "wrk-rpc-1"},
					SessionID:     frame.SessionID,
					Data:          base64.StdEncoding.EncodeToString(append([]byte("echo:"), payload...)),
				})
				_ = conn.Write(ctx, websocket.MessageText, echo)
			case "worker.console.resize":
				var r api.WorkerConsoleResize
				if err := json.Unmarshal(raw, &r); err != nil {
					continue
				}
				mu.Lock()
				gotResize = r
				mu.Unlock()
				select {
				case resizeCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	sess, err := reg.OpenConsole(ctx, "wrk-rpc-1", WorkerConsoleOptions{
		VMID:        "sbx-123",
		Rows:        30,
		Cols:        100,
		Term:        "xterm-256color",
		AttachStdin: true,
	})
	if err != nil {
		t.Fatalf("OpenConsole failed: %v", err)
	}
	defer sess.Close()

	mu.Lock()
	openCopy := gotOpen
	mu.Unlock()
	if openCopy.Type != "worker.console.open" || openCopy.VMID != "sbx-123" || openCopy.Rows != 30 || openCopy.Cols != 100 || !openCopy.AttachStdin || openCopy.Term != "xterm-256color" {
		t.Fatalf("unexpected open frame: %+v", openCopy)
	}

	if _, err := sess.Write([]byte("ls -la\n")); err != nil {
		t.Fatalf("sess.Write failed: %v", err)
	}
	buf := make([]byte, 64)
	n, err := sess.Read(buf)
	if err != nil {
		t.Fatalf("sess.Read failed: %v", err)
	}
	if got := string(buf[:n]); got != "echo:ls -la\n" {
		t.Fatalf("expected echo:ls -la\\n, got %q", got)
	}

	if err := sess.Resize(55, 140); err != nil {
		t.Fatalf("sess.Resize failed: %v", err)
	}
	select {
	case <-resizeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker.console.resize frame")
	}
	mu.Lock()
	resizeCopy := gotResize
	mu.Unlock()
	if resizeCopy.Rows != 55 || resizeCopy.Cols != 140 {
		t.Fatalf("expected resize 55x140, got %+v", resizeCopy)
	}
}

func TestWorkerRegistry_ConsoleErrorBeforeReady(t *testing.T) {
	reg := NewWorkerRegistry()
	srv, _ := startRegistryTestServer(t, reg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	waitForTestWorker(t, reg, "wrk-rpc-1")

	go func() {
		_, raw, rErr := conn.Read(ctx)
		if rErr != nil {
			return
		}
		var open api.WorkerConsoleOpen
		if json.Unmarshal(raw, &open) != nil {
			return
		}
		closeMsg, _ := json.Marshal(api.WorkerConsoleClose{
			WorkerMessage: api.WorkerMessage{Version: 2, Type: "worker.console.close", WorkerID: "wrk-rpc-1"},
			SessionID:     open.SessionID,
			ExitCode:      1,
			Error:         "sandbox is not running",
		})
		_ = conn.Write(ctx, websocket.MessageText, closeMsg)
	}()

	_, err = reg.OpenConsole(ctx, "wrk-rpc-1", WorkerConsoleOptions{VMID: "sbx-stopped"})
	if err == nil || !strings.Contains(err.Error(), "sandbox is not running") {
		t.Fatalf("expected error containing 'sandbox is not running', got %v", err)
	}
}

func TestWorkerRegistry_ConsoleDisconnectClosesSession(t *testing.T) {
	reg := NewWorkerRegistry()
	srv, disconnected := startRegistryTestServer(t, reg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	waitForTestWorker(t, reg, "wrk-rpc-1")

	go func() {
		_, raw, rErr := conn.Read(ctx)
		if rErr != nil {
			return
		}
		var open api.WorkerConsoleOpen
		if json.Unmarshal(raw, &open) != nil {
			return
		}
		ready, _ := json.Marshal(api.WorkerConsoleData{
			WorkerMessage: api.WorkerMessage{Version: 2, Type: "worker.console.data", WorkerID: "wrk-rpc-1"},
			SessionID:     open.SessionID,
		})
		_ = conn.Write(ctx, websocket.MessageText, ready)
	}()

	sess, err := reg.OpenConsole(ctx, "wrk-rpc-1", WorkerConsoleOptions{VMID: "sbx-live"})
	if err != nil {
		t.Fatalf("OpenConsole failed: %v", err)
	}
	defer sess.Close()

	_ = conn.Close(websocket.StatusGoingAway, "worker down")
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not disconnect")
	}

	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 32)
		_, rErr := sess.Read(buf)
		readDone <- rErr
	}()

	select {
	case rErr := <-readDone:
		if rErr == nil {
			t.Fatal("expected read error/EOF after worker disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sess.Read did not unblock after worker disconnect")
	}
}
