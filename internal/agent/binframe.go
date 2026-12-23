package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Binary stream frame types for zero-overhead length-prefixed exec_stream.
// Wire format: [type:1][length:4 big-endian][payload:length].
const (
	BinFrameStdin  byte = 1 // raw stdin bytes
	BinFrameStdout byte = 2 // raw stdout bytes
	BinFrameStderr byte = 3 // raw stderr bytes
	BinFrameResize byte = 4 // 4 bytes: rows (uint16 BE), cols (uint16 BE)
	BinFrameSignal byte = 5 // signal name UTF-8 bytes
	BinFrameEOF    byte = 6 // 0 bytes: client stdin EOF
	BinFrameExit   byte = 7 // 4 bytes: exit code (int32 BE)
	BinFrameError  byte = 8 // error message UTF-8 bytes
)

// MaxBinFrameSize bounds single binary frame payloads to prevent unbounded allocations.
const MaxBinFrameSize = 16 * 1024 * 1024

var errInvalidBinFrame = errors.New("invalid binary stream frame")

// BinStreamFrame represents one decoded binary-safe streaming frame.
type BinStreamFrame struct {
	Type byte
	Data []byte
}

// WriteBinFrame writes a single length-prefixed binary frame to w.
func WriteBinFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > MaxBinFrameSize {
		return fmt.Errorf("%w: payload size %d exceeds max %d", errInvalidBinFrame, len(payload), MaxBinFrameSize)
	}
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// ReadBinFrame reads a single length-prefixed binary frame from r.
func ReadBinFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	typ := hdr[0]
	length := binary.BigEndian.Uint32(hdr[1:5])
	if length > MaxBinFrameSize {
		return 0, nil, fmt.Errorf("%w: frame length %d exceeds max %d", errInvalidBinFrame, length, MaxBinFrameSize)
	}
	var payload []byte
	if length > 0 {
		payload = make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return typ, payload, nil
}

// EncodeResizePayload encodes PTY dimensions into a 4-byte payload.
func EncodeResizePayload(rows, cols uint16) []byte {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint16(buf[0:2], rows)
	binary.BigEndian.PutUint16(buf[2:4], cols)
	return buf
}

// DecodeResizePayload decodes PTY dimensions from a 4-byte payload.
func DecodeResizePayload(p []byte) (rows, cols uint16, err error) {
	if len(p) != 4 {
		return 0, 0, fmt.Errorf("%w: resize payload length %d != 4", errInvalidBinFrame, len(p))
	}
	return binary.BigEndian.Uint16(p[0:2]), binary.BigEndian.Uint16(p[2:4]), nil
}

// EncodeExitPayload encodes a process exit code into a 4-byte payload.
func EncodeExitPayload(code int) []byte {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, uint32(int32(code)))
	return buf
}

// DecodeExitPayload decodes a process exit code from a 4-byte payload.
func DecodeExitPayload(p []byte) (int, error) {
	if len(p) != 4 {
		return 0, fmt.Errorf("%w: exit payload length %d != 4", errInvalidBinFrame, len(p))
	}
	return int(int32(binary.BigEndian.Uint32(p))), nil
}
