package typegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGeneratedTSTypesUpToDate(t *testing.T) {
	generated, err := GenerateFromDirs([]string{"../../pkg/model", "../../pkg/api"})
	if err != nil {
		t.Fatalf("GenerateFromDirs failed: %v", err)
	}

	outPath := "../../web/src/lib/types.generated.ts"
	onDisk, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read %s: %v (run: go run ./cmd/compute-typegen -in pkg/model,pkg/api -out web/src/lib/types.generated.ts)", outPath, err)
	}

	// Normalize relative source header prefix used in tests vs repo root invocation.
	normalizedGen := strings.ReplaceAll(generated, "../../pkg/", "pkg/")
	if normalizedGen != string(onDisk) {
		t.Fatalf("%s is out of date with pkg/model,pkg/api; run: go run ./cmd/compute-typegen -in pkg/model,pkg/api -out web/src/lib/types.generated.ts", outPath)
	}

	requiredTypes := []string{
		"export interface ObjectMeta ",
		"export interface ResourceVector ",
		"export interface Sandbox extends ObjectMeta ",
		"export interface Node extends ObjectMeta ",
		"export interface Job extends ObjectMeta ",
		"export interface Network extends ObjectMeta ",
		"export interface Volume extends ObjectMeta ",
		"export interface Artifact extends ObjectMeta ",
		"export interface Migration extends ObjectMeta ",
		"export interface IngressRoute extends ObjectMeta ",
		"export interface PortForward extends ObjectMeta ",
		"export interface APIError ",
		"export interface SandboxList ",
		"export interface CreateSandboxRequest ",
		"export interface ExecRequest ",
		"export interface WatchFrame ",
		"export interface ClusterOverview ",
		"export interface HealthResponse ",
		"export interface ReadyResponse ",
		"export interface VersionInfo ",
		"export interface ClusterCapabilitiesResponse ",
	}
	for _, marker := range requiredTypes {
		if !strings.Contains(string(onDisk), marker) {
			t.Errorf("expected generated output to contain %q", marker)
		}
	}
}

func TestGenerateFromDirs_MultiPackageSelectorsAndEmbedding(t *testing.T) {
	root := t.TempDir()
	modelDir := filepath.Join(root, "model")
	apiDir := filepath.Join(root, "api")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatalf("mkdir model: %v", err)
	}
	if err := os.MkdirAll(apiDir, 0o755); err != nil {
		t.Fatalf("mkdir api: %v", err)
	}

	modelSrc := `package model

import "time"

type State string

const (
	StateRunning State = "Running"
	StateStopped State = "Stopped"
)

type ObjectMeta struct {
	ID        string    ` + "`json:\"id\"`" + `
	CreatedAt time.Time ` + "`json:\"created_at\"`" + `
}

type Widget struct {
	ObjectMeta
	State State ` + "`json:\"state\"`" + `
}
`
	apiSrc := `package api

import (
	"encoding/json"
	"example.com/model"
)

type WidgetList struct {
	Items []model.Widget ` + "`json:\"items\"`" + `
	Total int            ` + "`json:\"total\"`" + `
}

type ExtendedWidget struct {
	model.ObjectMeta
	Extra json.RawMessage ` + "`json:\"extra,omitempty\"`" + `
	Count *int            ` + "`json:\"count,omitempty\"`" + `
}
`
	if err := os.WriteFile(filepath.Join(modelDir, "widget.go"), []byte(modelSrc), 0o644); err != nil {
		t.Fatalf("write model/widget.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "widget.go"), []byte(apiSrc), 0o644); err != nil {
		t.Fatalf("write api/widget.go: %v", err)
	}

	got, err := GenerateFromDirs([]string{modelDir, apiDir})
	if err != nil {
		t.Fatalf("GenerateFromDirs: %v", err)
	}

	expects := []string{
		`export type State = "Running" | "Stopped";`,
		"export interface ObjectMeta {",
		"  created_at: string;",
		"export interface Widget extends ObjectMeta {",
		"  state: State;",
		"export interface WidgetList {",
		"  items: Widget[];",
		"export interface ExtendedWidget extends ObjectMeta {",
		"  extra?: unknown;",
		"  count?: number | null;",
	}
	for _, want := range expects {
		if !strings.Contains(got, want) {
			t.Errorf("missing expected snippet %q in output:\n%s", want, got)
		}
	}
}

func TestGenerateFromDir_TypeMappingAndTags(t *testing.T) {
	dir := t.TempDir()

	src := `package sample

import "encoding/json"

// Base carries shared metadata.
type Base struct {
	ID string ` + "`json:\"id\"`" + `
}

// Item tests field mapping, tags, and embedding.
type Item struct {
	Base
	Title      string                 ` + "`json:\"title\"`" + `
	Optional   string                 ` + "`json:\"optional,omitempty\"`" + `
	Skipped    string                 ` + "`json:\"-\"`" + `
	LiteralHyp string                 ` + "`json:\"-,\"" + "`" + `
	Count      int64                  ` + "`json:\"count\"`" + `
	Ratio      float64                ` + "`json:\"ratio\"`" + `
	Active     bool                   ` + "`json:\"active\"`" + `
	Tags       []string               ` + "`json:\"tags,omitempty\"`" + `
	Labels     map[string]string      ` + "`json:\"labels\"`" + `
	Extra      map[string]any         ` + "`json:\"extra,omitempty\"`" + `
	Legacy     interface{}            ` + "`json:\"legacy\"`" + `
	Raw        json.RawMessage        ` + "`json:\"raw,omitempty\"`" + `
	PtrVal     *uint32                ` + "`json:\"ptr_val\"`" + `
	PtrOpt     *bool                  ` + "`json:\"ptr_opt,omitempty\"`" + `
	PtrSlice   []*Base                ` + "`json:\"ptr_slice,omitempty\"`" + `
	unexported string
	NoTag      int
}

type unexportedStruct struct {
	Hidden string ` + "`json:\"hidden\"`" + `
}
`
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte(src), 0o644); err != nil {
		t.Fatalf("write sample.go: %v", err)
	}

	// Test files must be ignored.
	testSrc := `package sample
type IgnoredFromTest struct {
	X string ` + "`json:\"x\"`" + `
}
`
	if err := os.WriteFile(filepath.Join(dir, "sample_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatalf("write sample_test.go: %v", err)
	}

	got, err := GenerateFromDir(dir)
	if err != nil {
		t.Fatalf("GenerateFromDir: %v", err)
	}

	expects := []string{
		"export interface Base {",
		"  id: string;",
		"export interface Item extends Base {",
		"  title: string;",
		"  optional?: string;",
		"  \"-\": string;",
		"  count: number;",
		"  ratio: number;",
		"  active: boolean;",
		"  tags?: string[];",
		"  labels: Record<string, string>;",
		"  extra?: Record<string, unknown>;",
		"  legacy: unknown;",
		"  raw?: unknown;",
		"  ptr_val: number | null;",
		"  ptr_opt?: boolean | null;",
		"  ptr_slice?: (Base | null)[];",
		"  NoTag: number;",
	}
	for _, want := range expects {
		if !strings.Contains(got, want) {
			t.Errorf("missing expected line %q in output:\n%s", want, got)
		}
	}

	forbids := []string{
		"Skipped",
		"unexportedStruct",
		"unexported",
		"IgnoredFromTest",
	}
	for _, bad := range forbids {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q in output:\n%s", bad, got)
		}
	}
}
