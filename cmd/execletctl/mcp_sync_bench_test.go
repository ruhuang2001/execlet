package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkMCPWorkspaceScan(b *testing.B) {
	for _, fileCount := range []int{256, 2048} {
		workspacePath := b.TempDir()
		prepareWorkspace(b, workspacePath, fileCount)
		workspace, err := os.OpenRoot(workspacePath)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = workspace.Close() })
		tools := sandboxTools{workspace: workspace}
		spool := b.TempDir()
		initial, err := tools.scan(b.Context(), nil, false, spool)
		if err != nil {
			b.Fatal(err)
		}
		removeScanBatches(b, initial)

		b.Run(fmt.Sprintf("%dFiles/Initial", fileCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				delta, err := tools.scan(b.Context(), nil, false, spool)
				if err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				removeScanBatches(b, delta)
				b.StartTimer()
			}
		})
		b.Run(fmt.Sprintf("%dFiles/Unchanged", fileCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				delta, err := tools.scan(b.Context(), initial.hashes, false, spool)
				if err != nil {
					b.Fatal(err)
				}
				if delta.uploaded != 0 || delta.skipped != fileCount+2 {
					b.Fatalf("unchanged scan uploaded %d and skipped %d of %d files", delta.uploaded, delta.skipped, fileCount)
				}
			}
		})
	}
}

func prepareWorkspace(b *testing.B, root string, fileCount int) {
	b.Helper()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ignored/\n*.tmp\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	for index := range fileCount {
		name := filepath.Join(root, "src", fmt.Sprintf("pkg-%02d", index%16), fmt.Sprintf("file-%04d.go", index))
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(fmt.Sprintf("package sample\nconst Value%d = %d\n", index, index)), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	ignored := filepath.Join(root, "ignored", "vendor")
	if err := os.MkdirAll(ignored, 0o700); err != nil {
		b.Fatal(err)
	}
	for index := range 64 {
		name := filepath.Join(ignored, fmt.Sprintf("ignored-%03d.tmp", index))
		if err := os.WriteFile(name, []byte("ignored"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
}

func removeScanBatches(b *testing.B, delta *workspaceDelta) {
	b.Helper()
	for _, name := range delta.batches {
		if err := os.Remove(name); err != nil {
			b.Fatal(err)
		}
	}
}
