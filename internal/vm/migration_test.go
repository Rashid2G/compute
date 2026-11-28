package vm

import (
	"bytes"
	"crypto/sha256"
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
