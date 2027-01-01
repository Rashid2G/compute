package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
)

func main() {
	portFlag := flag.Int("port", agent.DefaultVsockPort, "vsock port to listen on")
	tcpFallback := flag.Int("tcp-port", 0, "fallback TCP port if vsock is unavailable (0 to disable)")
	flag.Parse()

	isPID1 := os.Getpid() == 1 || filepath.Base(os.Args[0]) == "compute-init"

	if isPID1 {
		setupGuestEnvironment()
		go reapZombies()
	}

	vsockPort := uint32(*portFlag)
	ln, desc, err := openAgentListener(vsockPort, *tcpFallback, listenVsock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "compute-agent: %v\n", err)
		if isPID1 {
			select {} // Keep PID 1 alive so kernel does not panic
		}
		os.Exit(1)
	}
	fmt.Printf("compute-agent: listening on %s (PID 1: %v)\n", desc, isPID1)
	defer ln.Close()

	srv := agent.NewServer()

	for {
		conn, err := ln.Accept()
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go srv.HandleConn(conn)
	}
}

func openAgentListener(vsockPort uint32, tcpFallbackPort int, vsockFn func(uint32) (net.Listener, error)) (net.Listener, string, error) {
	ln, err := vsockFn(vsockPort)
	if err == nil {
		return ln, fmt.Sprintf("vsock port %d", vsockPort), nil
	}
	fmt.Fprintf(os.Stderr, "compute-agent: failed to listen on vsock port %d: %v\n", vsockPort, err)
	if tcpFallbackPort <= 0 {
		return nil, "", fmt.Errorf("vsock unavailable (%w) and TCP fallback is disabled (-tcp-port=0)", err)
	}
	ln, tcpErr := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", tcpFallbackPort))
	if tcpErr != nil {
		return nil, "", fmt.Errorf("failed to listen on fallback tcp %d: %w", tcpFallbackPort, tcpErr)
	}
	return ln, fmt.Sprintf("fallback tcp 0.0.0.0:%d", tcpFallbackPort), nil
}
