package nodelink

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

// wsNetConn adapts a coder/websocket.Conn to a binary net.Conn suitable for
// yamux.Server and yamux.Client.
func wsNetConn(ctx context.Context, c *websocket.Conn) net.Conn {
	return websocket.NetConn(ctx, c, websocket.MessageBinary)
}

// PipeTransport returns an in-memory bidirectional net.Conn pair backed by net.Pipe().
// --mode all-in-one uses this transport so the embedded nodeagent exercises the exact
// same Hub and Client yamux session code path as remote workers over WebSocket.
func PipeTransport() (hubConn net.Conn, nodeConn net.Conn) {
	return net.Pipe()
}

// defaultYamuxConfig returns a tuned yamux configuration for nodelink sessions.
func defaultYamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.ConnectionWriteTimeout = 10 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}

// HashToken returns the lowercase hex-encoded SHA-256 hash of a plaintext node token.
func HashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// GenerateToken generates a random node bearer token and its SHA-256 hash.
func GenerateToken() (plaintext string, hash string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("generate node token: %w", err)
	}
	plaintext = "ntk_" + hex.EncodeToString(raw[:])
	return plaintext, HashToken(plaintext), nil
}
