package vm

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func fileSHA256(t *testing.T, path string) ([sha256.Size]byte, int64) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return sha256.Sum256(data), int64(len(data))
}

func TestExportImportFileChunk_SparseZeroSkipping(t *testing.T) {
	const chunkSize = 4 * 1024 * 1024
	const totalSize = 12 * 1024 * 1024

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.ext4")
	dstPath := filepath.Join(dir, "dst.ext4")

	srcFile, err := os.OpenFile(srcPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatalf("create src: %v", err)
	}
	if err := srcFile.Truncate(totalSize); err != nil {
		_ = srcFile.Close()
		t.Fatalf("truncate src: %v", err)
	}
	if _, err := srcFile.WriteAt([]byte("PREFIX-NONZERO"), 0); err != nil {
		_ = srcFile.Close()
		t.Fatalf("write prefix: %v", err)
	}
	if _, err := srcFile.WriteAt([]byte("TAIL-NONZERO"), 8*1024*1024+17); err != nil {
		_ = srcFile.Close()
		t.Fatalf("write tail: %v", err)
	}
	if err := srcFile.Close(); err != nil {
		t.Fatalf("close src: %v", err)
	}

	// Pre-populate dstPath with stale non-zero bytes across all offsets (including the 4 MiB hole)
	// to verify offset 0 O_TRUNC prevents stale bytes from surviving skipped middle zero chunks.
	stale := bytes.Repeat([]byte("S"), totalSize)
	if err := os.WriteFile(dstPath, stale, 0644); err != nil {
		t.Fatalf("write stale dst: %v", err)
	}

	var offset int64
	sawZeroMiddleChunk := false
	for {
		chunk, err := ExportFileChunk(srcPath, offset, chunkSize)
		if err != nil {
			t.Fatalf("ExportFileChunk(offset=%d): %v", offset, err)
		}
		if chunk.Offset == 4*1024*1024 {
			sawZeroMiddleChunk = true
			if chunk.Data != "" || chunk.Gzipped || chunk.RawLength != chunkSize || chunk.EOF {
				t.Fatalf("unexpected zero middle chunk metadata: dataLen=%d gzipped=%v rawLen=%d eof=%v", len(chunk.Data), chunk.Gzipped, chunk.RawLength, chunk.EOF)
			}
		}
		if !(chunk.Data == "" && chunk.Offset > 0) {
			if err := ImportFileChunk(dstPath, chunk.Offset, chunk.TotalSize, chunk.Data, chunk.Gzipped); err != nil {
				t.Fatalf("ImportFileChunk(offset=%d): %v", chunk.Offset, err)
			}
		}
		if chunk.EOF {
			break
		}
		offset += int64(chunk.RawLength)
		if chunk.RawLength <= 0 {
			break
		}
	}

	if !sawZeroMiddleChunk {
		t.Fatalf("expected to observe empty 4 MiB middle chunk")
	}

	wantSum, wantSize := fileSHA256(t, srcPath)
	gotSum, gotSize := fileSHA256(t, dstPath)
	if gotSize != wantSize {
		t.Fatalf("size mismatch: got %d, want %d", gotSize, wantSize)
	}
	if gotSum != wantSum {
		t.Fatalf("checksum mismatch after sparse export/import")
	}
}

func TestExportImportFileChunk_AllZeroFile(t *testing.T) {
	const chunkSize = 4 * 1024 * 1024
	const totalSize = 8 * 1024 * 1024

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "zero-src.ext4")
	dstPath := filepath.Join(dir, "zero-dst.ext4")

	f, err := os.OpenFile(srcPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatalf("create zero src: %v", err)
	}
	if err := f.Truncate(totalSize); err != nil {
		_ = f.Close()
		t.Fatalf("truncate zero src: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zero src: %v", err)
	}

	var offset int64
	chunkCount := 0
	for {
		chunk, err := ExportFileChunk(srcPath, offset, chunkSize)
		if err != nil {
			t.Fatalf("ExportFileChunk(offset=%d): %v", offset, err)
		}
		chunkCount++
		if chunk.Data != "" || chunk.Gzipped {
			t.Fatalf("expected all-zero chunk to skip gzip/base64, got dataLen=%d gzipped=%v", len(chunk.Data), chunk.Gzipped)
		}
		if err := ImportFileChunk(dstPath, chunk.Offset, chunk.TotalSize, chunk.Data, chunk.Gzipped); err != nil {
			t.Fatalf("ImportFileChunk(offset=%d): %v", chunk.Offset, err)
		}
		if chunk.EOF {
			break
		}
		offset += int64(chunk.RawLength)
		if chunk.RawLength <= 0 {
			break
		}
	}

	if chunkCount != 2 {
		t.Fatalf("expected 2 chunks for 8 MiB file, got %d", chunkCount)
	}

	wantSum, wantSize := fileSHA256(t, srcPath)
	gotSum, gotSize := fileSHA256(t, dstPath)
	if gotSize != wantSize {
		t.Fatalf("size mismatch: got %d, want %d", gotSize, wantSize)
	}
	if gotSum != wantSum {
		t.Fatalf("checksum mismatch for all-zero sparse file")
	}
}

func TestScanFileDataChunks_SparseAndHashes(t *testing.T) {
	const chunkSize = 4 * 1024 * 1024
	const totalSize = 12 * 1024 * 1024

	dir := t.TempDir()
	path := filepath.Join(dir, "sparse-scan.ext4")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatalf("create sparse file: %v", err)
	}
	if err := f.Truncate(totalSize); err != nil {
		_ = f.Close()
		t.Fatalf("truncate: %v", err)
	}
	if _, err := f.WriteAt([]byte("HEAD-NONZERO"), 0); err != nil {
		_ = f.Close()
		t.Fatalf("write head: %v", err)
	}
	// Leave [4 MiB .. 8 MiB) untouched as a sparse zero hole.
	if _, err := f.WriteAt([]byte("TAIL-NONZERO"), 8*1024*1024+5); err != nil {
		_ = f.Close()
		t.Fatalf("write tail: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	m, err := ScanFileDataChunks(path, chunkSize, true)
	if err != nil {
		t.Fatalf("ScanFileDataChunks: %v", err)
	}
	if m.TotalSize != totalSize || m.ChunkSize != chunkSize {
		t.Fatalf("unexpected artifact metadata: total_size=%d chunk_size=%d", m.TotalSize, m.ChunkSize)
	}
	if len(m.Chunks) != 2 {
		t.Fatalf("expected 2 non-zero chunks (skipping 4 MiB hole), got %d (%+v)", len(m.Chunks), m.Chunks)
	}
	if m.Chunks[0].Offset != 0 || m.Chunks[1].Offset != 8*1024*1024 {
		t.Fatalf("unexpected chunk offsets: %+v", m.Chunks)
	}
	for i, ch := range m.Chunks {
		if ch.Length != chunkSize {
			t.Fatalf("chunk %d length=%d, want %d", i, ch.Length, chunkSize)
		}
		if len(ch.SHA256) != 64 {
			t.Fatalf("chunk %d missing sha256: %q", i, ch.SHA256)
		}
	}
}

func TestImportFileChunkWithOptions_DeltaNoTruncateAndZeroPunch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "delta.ext4")
	const initialSize = 64 * 1024

	initData := bytes.Repeat([]byte("A"), initialSize)
	copy(initData[32*1024:], bytes.Repeat([]byte("B"), 32*1024))
	if err := os.WriteFile(path, initData, 0644); err != nil {
		t.Fatalf("write base: %v", err)
	}

	// Delta update middle 4 KiB without truncating surrounding bytes.
	patch := bytes.Repeat([]byte("C"), 4096)
	patchB64 := base64.StdEncoding.EncodeToString(patch)
	if err := ImportFileChunkWithOptions(path, 32*1024, initialSize, patchB64, false, false, false, false, len(patch)); err != nil {
		t.Fatalf("delta import: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after delta: %v", err)
	}
	if len(got) != initialSize {
		t.Fatalf("size=%d, want %d", len(got), initialSize)
	}
	if !bytes.Equal(got[:32*1024], bytes.Repeat([]byte("A"), 32*1024)) {
		t.Fatalf("prefix corrupted by non-truncating delta import")
	}
	if !bytes.Equal(got[32*1024:36*1024], patch) {
		t.Fatalf("patched slice mismatch")
	}
	if !bytes.Equal(got[36*1024:], bytes.Repeat([]byte("B"), initialSize-36*1024)) {
		t.Fatalf("suffix corrupted by non-truncating delta import")
	}

	// Zero-out [0..1024) without touching rest of file.
	if err := ImportFileChunkWithOptions(path, 0, initialSize, "", false, false, false, true, 1024); err != nil {
		t.Fatalf("write-zero import: %v", err)
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after zero punch: %v", err)
	}
	if !bytes.Equal(got[:1024], make([]byte, 1024)) {
		t.Fatalf("expected [0..1024) zeroed")
	}
	if !bytes.Equal(got[1024:2048], bytes.Repeat([]byte("A"), 1024)) {
		t.Fatalf("bytes after zero range mutated unexpectedly")
	}

	// Resize cleanly to 32 KiB.
	if err := ImportFileChunkWithOptions(path, 0, 32*1024, "", false, false, true, true, 0); err != nil {
		t.Fatalf("resize import: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after resize: %v", err)
	}
	if fi.Size() != 32*1024 {
		t.Fatalf("resized size=%d, want %d", fi.Size(), 32*1024)
	}
}

func TestExportFileChunk_IncompressibleSkipsGzip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "random.bin")
	raw := make([]byte, 256*1024)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatalf("write random file: %v", err)
	}

	chunk, err := ExportFileChunk(path, 0, len(raw))
	if err != nil {
		t.Fatalf("ExportFileChunk: %v", err)
	}
	if chunk.Gzipped {
		t.Fatalf("expected incompressible random chunk to skip gzip")
	}
	if chunk.RawLength != len(raw) {
		t.Fatalf("raw_length=%d, want %d", chunk.RawLength, len(raw))
	}
	sum := sha256.Sum256(raw)
	wantHex := hex.EncodeToString(sum[:])
	if chunk.SHA256 != wantHex {
		t.Fatalf("sha256=%s, want %s", chunk.SHA256, wantHex)
	}
	decoded, err := base64.StdEncoding.DecodeString(chunk.Data)
	if err != nil {
		t.Fatalf("decode raw base64: %v", err)
	}
	if !bytes.Equal(decoded, raw) {
		t.Fatalf("decoded raw payload mismatch")
	}
}
