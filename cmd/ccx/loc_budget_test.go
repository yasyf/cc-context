package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const maxGoSourceLines = 109235

func TestSourceLineBudget(t *testing.T) {
	dirs := []string{
		filepath.Join("..", "..", "anchor"),
		filepath.Join("..", "..", "cmd"),
		filepath.Join("..", "..", "internal"),
	}
	total := 0
	for _, dir := range dirs {
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot(%s): %v", dir, err)
		}
		fsys := root.FS()
		walkErr := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if name := d.Name(); path != "." && (name == "testdata" || strings.HasPrefix(name, ".")) {
					return fs.SkipDir
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			data, err := fs.ReadFile(fsys, path)
			if err != nil {
				return err
			}
			lines := bytes.Count(data, []byte{'\n'})
			if len(data) > 0 && data[len(data)-1] != '\n' {
				lines++
			}
			total += lines
			return nil
		})
		closeErr := root.Close()
		if walkErr != nil {
			t.Fatalf("WalkDir(%s): %v", dir, walkErr)
		}
		if closeErr != nil {
			t.Fatalf("Close(%s): %v", dir, closeErr)
		}
	}
	if total > maxGoSourceLines {
		over := total - maxGoSourceLines
		t.Fatalf(`Go source lines = %d, exceeds cap %d (+%d); justify any raise with a "LOC cap +%d: why" line`, total, maxGoSourceLines, over, over)
	}
}
