//go:build linux

package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestResolveUserCredential(t *testing.T) {
	// Empty spec returns nil, nil.
	ru, err := ResolveUserCredential("")
	if err != nil || ru != nil {
		t.Fatalf("expected (nil, nil) for empty spec, got (%+v, %v)", ru, err)
	}

	// Numeric uid:gid.
	ru, err = ResolveUserCredential("12345:23456")
	if err != nil {
		t.Fatalf("ResolveUserCredential(12345:23456) failed: %v", err)
	}
	if ru.Uid != 12345 || ru.Gid != 23456 || ru.Credential == nil || ru.Credential.Uid != 12345 || ru.Credential.Gid != 23456 {
		t.Fatalf("unexpected resolved numeric uid:gid: %+v", ru)
	}

	// Numeric uid alone defaults gid to uid when user not found in passwd.
	ru, err = ResolveUserCredential("54321")
	if err != nil {
		t.Fatalf("ResolveUserCredential(54321) failed: %v", err)
	}
	if ru.Uid != 54321 || ru.Gid != 54321 {
		t.Fatalf("unexpected resolved numeric uid: %+v", ru)
	}

	// Current user by username.
	cur, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current failed: %v", err)
	}
	wantUID, _ := strconv.ParseUint(cur.Uid, 10, 32)
	wantGID, _ := strconv.ParseUint(cur.Gid, 10, 32)

	ru, err = ResolveUserCredential(cur.Username)
	if err != nil {
		t.Fatalf("ResolveUserCredential(%q) failed: %v", cur.Username, err)
	}
	if ru.Uid != uint32(wantUID) || ru.Gid != uint32(wantGID) {
		t.Fatalf("current user uid:gid mismatch: got %d:%d want %d:%d", ru.Uid, ru.Gid, wantUID, wantGID)
	}
	if ru.Username != cur.Username || ru.HomeDir != cur.HomeDir {
		t.Fatalf("current user metadata mismatch: got (%q, %q) want (%q, %q)", ru.Username, ru.HomeDir, cur.Username, cur.HomeDir)
	}

	// Nonexistent user must be rejected cleanly (never silently fall back to root).
	for _, bad := range []string{
		"compute_nonexistent_user_987654",
		"compute_nonexistent_user_987654:0",
		fmt.Sprintf("%s:compute_nonexistent_group_987654", cur.Username),
		":1000",
		"1000:",
	} {
		if got, err := ResolveUserCredential(bad); err == nil {
			t.Errorf("expected error for %q, got %+v", bad, got)
		}
	}
}

func TestExecRejectsUnknownUserAndSetsEnvForCurrentUser(t *testing.T) {
	srv := NewServer()
	sockPath, cleanup := setupMockVsock(t, srv)
	defer cleanup()

	client := NewClient(sockPath, DefaultVsockPort)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Unknown user must fail cleanly with error status.
	_, err := client.Exec(ctx, Request{
		Cmd:  []string{"id"},
		User: "compute_nonexistent_user_987654",
	})
	if err == nil {
		t.Fatalf("expected error for unknown user in Exec, got nil")
	}

	// Unknown user in streaming binary exec must emit BinFrameError and non-zero exit code.
	var sawErr bool
	res, err := client.ExecBinaryStream(ctx, Request{
		Cmd:  []string{"id"},
		User: "compute_nonexistent_user_987654",
	}, func(f BinStreamFrame) error {
		if f.Type == BinFrameError {
			sawErr = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ExecBinaryStream failed unexpectedly: %v", err)
	}
	if !sawErr || res.ExitCode == 0 {
		t.Fatalf("expected error frame and non-zero exit code for unknown user, got sawErr=%v exit=%d err=%q", sawErr, res.ExitCode, res.Error)
	}

	// Current user succeeds and gets USER/HOME set.
	cur, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current failed: %v", err)
	}
	execRes, err := client.Exec(ctx, Request{
		Cmd:  []string{"sh", "-c", "printf '%s|%s' \"$USER\" \"$HOME\""},
		User: cur.Username,
		Env:  map[string]string{"UNRELATED": "1"},
	})
	if err != nil {
		t.Fatalf("Exec as current user failed: %v", err)
	}
	want := fmt.Sprintf("%s|%s", cur.Username, cur.HomeDir)
	if execRes.Stdout != want {
		t.Fatalf("unexpected USER|HOME output: got %q want %q", execRes.Stdout, want)
	}
}

func TestBinarySafeExecAndStreamRoundTrip(t *testing.T) {
	// Include NUL, control bytes, ASCII, invalid UTF-8 bytes (0xfe, 0xff), and high bytes.
	payload := []byte{0x00, 0x01, 0x0a, 0x7f, 0x80, 0xc3, 0xfe, 0xff, 0x00, 'o', 'k', 0xff}

	srv := NewServer()
	sockPath, cleanup := setupMockVsock(t, srv)
	defer cleanup()

	client := NewClient(sockPath, DefaultVsockPort)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Non-streaming Exec with StdinBytes + Binary response.
	res, err := client.Exec(ctx, Request{
		Cmd:        []string{"cat"},
		StdinBytes: payload,
		Binary:     true,
	})
	if err != nil {
		t.Fatalf("binary Exec failed: %v", err)
	}
	if !bytes.Equal(res.StdoutBytes, payload) {
		t.Fatalf("binary Exec stdout mismatch:\ngot:  %x\nwant: %x", res.StdoutBytes, payload)
	}

	// 2. Streaming BinaryStreamSession with raw stdin -> stdout and stderr + EOF.
	sess, err := client.StartBinaryStreamSession(ctx, Request{
		Cmd: []string{"sh", "-c", "tee /dev/stderr"},
	})
	if err != nil {
		t.Fatalf("StartBinaryStreamSession failed: %v", err)
	}
	defer sess.Close()

	// Send in two chunks to prove streaming framing handles splits cleanly.
	if err := sess.SendStdin(payload[:5]); err != nil {
		t.Fatalf("SendStdin chunk 1 failed: %v", err)
	}
	if err := sess.SendStdin(payload[5:]); err != nil {
		t.Fatalf("SendStdin chunk 2 failed: %v", err)
	}
	if err := sess.SendEOF(); err != nil {
		t.Fatalf("SendEOF failed: %v", err)
	}

	var gotOut, gotErr []byte
	gotExit := false
	exitCode := -1
	for {
		frame, rErr := sess.ReadFrame()
		if rErr != nil {
			t.Fatalf("ReadFrame failed: %v", rErr)
		}
		switch frame.Type {
		case BinFrameStdout:
			gotOut = append(gotOut, frame.Data...)
		case BinFrameStderr:
			gotErr = append(gotErr, frame.Data...)
		case BinFrameExit:
			gotExit = true
			var decErr error
			exitCode, decErr = DecodeExitPayload(frame.Data)
			if decErr != nil {
				t.Fatalf("DecodeExitPayload failed: %v", decErr)
			}
		default:
			t.Fatalf("unexpected frame type %d", frame.Type)
		}
		if gotExit {
			break
		}
	}
	if exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d", exitCode)
	}
	if !bytes.Equal(gotOut, payload) {
		t.Fatalf("binary stream stdout mismatch:\ngot:  %x\nwant: %x", gotOut, payload)
	}
	if !bytes.Equal(gotErr, payload) {
		t.Fatalf("binary stream stderr mismatch:\ngot:  %x\nwant: %x", gotErr, payload)
	}
}

func TestBinFrameHelpers(t *testing.T) {
	var buf bytes.Buffer
	resizePayload := EncodeResizePayload(42, 132)
	if err := WriteBinFrame(&buf, BinFrameResize, resizePayload); err != nil {
		t.Fatalf("WriteBinFrame resize failed: %v", err)
	}
	typ, payload, err := ReadBinFrame(&buf)
	if err != nil {
		t.Fatalf("ReadBinFrame resize failed: %v", err)
	}
	if typ != BinFrameResize {
		t.Fatalf("got type %d want %d", typ, BinFrameResize)
	}
	rows, cols, err := DecodeResizePayload(payload)
	if err != nil {
		t.Fatalf("DecodeResizePayload failed: %v", err)
	}
	if rows != 42 || cols != 132 {
		t.Fatalf("got (%d, %d) want (42, 132)", rows, cols)
	}

	if _, _, err := DecodeResizePayload([]byte{1, 2}); err == nil {
		t.Errorf("expected error for short resize payload")
	}
	if _, err := DecodeExitPayload([]byte{1}); err == nil {
		t.Errorf("expected error for short exit payload")
	}
	if err := ResizePTY(nil, 24, 80); err == nil {
		t.Errorf("expected error for nil PTY file")
	}
}

func TestPTYResizeHelperAndStreamFraming(t *testing.T) {
	// 1. Direct PTY helper test (TIOCSWINSZ / TIOCGWINSZ).
	master, slave, err := openPTY(24, 80)
	if err != nil {
		if errors.Is(err, os.ErrPermission) || os.IsNotExist(err) {
			t.Skipf("PTY not available in environment: %v", err)
		}
		t.Fatalf("openPTY failed: %v", err)
	}
	defer master.Close()
	defer slave.Close()

	rows, cols, err := getPTYSize(int(master.Fd()))
	if err != nil {
		t.Fatalf("getPTYSize initial failed: %v", err)
	}
	if rows != 24 || cols != 80 {
		t.Fatalf("initial pty size mismatch: got %dx%d want 24x80", rows, cols)
	}

	if err := ResizePTY(master, 50, 120); err != nil {
		t.Fatalf("ResizePTY failed: %v", err)
	}
	rows, cols, err = getPTYSize(int(master.Fd()))
	if err != nil {
		t.Fatalf("getPTYSize after resize failed: %v", err)
	}
	if rows != 50 || cols != 120 {
		t.Fatalf("resized pty size mismatch: got %dx%d want 50x120", rows, cols)
	}

	// 2. End-to-end binary stream PTY session with SendResize.
	srv := NewServer()
	sockPath, cleanup := setupMockVsock(t, srv)
	defer cleanup()

	client := NewClient(sockPath, DefaultVsockPort)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := client.StartBinaryStreamSession(ctx, Request{
		Cmd:  []string{"sh", "-c", "read _; stty size"},
		PTY:  true,
		Rows: 24,
		Cols: 80,
	})
	if err != nil {
		t.Fatalf("StartBinaryStreamSession PTY failed: %v", err)
	}
	defer sess.Close()

	// Resize before letting `read _` proceed to `stty size`.
	if err := sess.SendResize(40, 111); err != nil {
		t.Fatalf("SendResize failed: %v", err)
	}
	// Give the agent goroutine a moment to apply the ioctl before child runs stty size.
	time.Sleep(50 * time.Millisecond)
	if err := sess.SendStdin([]byte("\n")); err != nil {
		t.Fatalf("SendStdin newline failed: %v", err)
	}

	var out strings.Builder
	for {
		frame, rErr := sess.ReadFrame()
		if rErr != nil {
			t.Fatalf("ReadFrame PTY failed: %v", rErr)
		}
		if frame.Type == BinFrameStdout {
			out.Write(frame.Data)
		}
		if frame.Type == BinFrameExit {
			break
		}
	}
	if !strings.Contains(out.String(), "40 111") {
		t.Fatalf("expected PTY `stty size` to report '40 111', got %q", out.String())
	}
}
