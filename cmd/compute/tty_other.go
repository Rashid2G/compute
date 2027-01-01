//go:build !unix

package main

import "context"

func makeRawTerminal(fd int) (func(), bool) {
	return func() {}, false
}

func getTerminalSize(fd int) (rows, cols int, ok bool) {
	return 0, 0, false
}

func watchTerminalResize(ctx context.Context, fd int, onResize func(rows, cols int)) {}
