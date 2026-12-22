package main

import (
	"strings"
	"testing"
)

func TestFormatConsoleNotImplementedMessage(t *testing.T) {
	t.Run("from console command suggests compute ssh", func(t *testing.T) {
		got := formatConsoleNotImplementedMessage("sbx-123", "podman", "unsupported runtime", false)
		if !strings.Contains(got, "Tip: use 'compute ssh sbx-123' to connect instead.") {
			t.Fatalf("unexpected message for fromSSH=false: %q", got)
		}
		if strings.Contains(got, "--force-ssh") {
			t.Fatalf("did not expect --force-ssh tip for fromSSH=false: %q", got)
		}
	})

	t.Run("from ssh command avoids recursive tip", func(t *testing.T) {
		got := formatConsoleNotImplementedMessage("sbx-92dd3bf3", "podman", "unsupported runtime", true)
		if !strings.Contains(got, "Tip: try 'compute ssh --force-ssh sbx-92dd3bf3' or 'compute exec sbx-92dd3bf3 -- /bin/sh' instead.") {
			t.Fatalf("unexpected message for fromSSH=true: %q", got)
		}
		if strings.Contains(got, "use 'compute ssh sbx-92dd3bf3' to connect instead") {
			t.Fatalf("recursive tip must not appear when fromSSH=true: %q", got)
		}
	})
}

func TestFormatConsoleConflictMessage(t *testing.T) {
	t.Run("from console command suggests compute ssh", func(t *testing.T) {
		got := formatConsoleConflictMessage("sbx-123", "worker is offline", false)
		if !strings.Contains(got, "or try 'compute ssh sbx-123'") {
			t.Fatalf("unexpected message for fromSSH=false: %q", got)
		}
		if strings.Contains(got, "--force-ssh") {
			t.Fatalf("did not expect --force-ssh tip for fromSSH=false: %q", got)
		}
	})

	t.Run("from ssh command avoids recursive tip", func(t *testing.T) {
		got := formatConsoleConflictMessage("sbx-123", "worker is offline", true)
		if !strings.Contains(got, "compute ssh --force-ssh sbx-123") || !strings.Contains(got, "compute exec sbx-123 -- /bin/sh") {
			t.Fatalf("unexpected message for fromSSH=true: %q", got)
		}
		if strings.Contains(got, "or try 'compute ssh sbx-123'") {
			t.Fatalf("recursive tip must not appear when fromSSH=true: %q", got)
		}
	})
}
