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
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if name := d.Name(); name == "testdata" || strings.HasPrefix(name, ".") {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			data, err := os.ReadFile(path)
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
		if err != nil {
			t.Fatalf("WalkDir(%s): %v", dir, err)
		}
	}
	if total > maxGoSourceLines {
		over := total - maxGoSourceLines
		t.Fatalf(`Go source lines = %d, exceeds cap %d (+%d); justify any raise with a "LOC cap +%d: why" line`, total, maxGoSourceLines, over, over)
	}
}
