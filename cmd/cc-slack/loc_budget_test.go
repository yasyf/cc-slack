package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sourceLineBudget = 34911

func TestSourceStaysWithinLineBudget(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var total int
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		total += bytes.Count(raw, []byte("\n"))
	}
	if total > sourceLineBudget {
		t.Fatalf("source lines = %d, exceeds budget %d", total, sourceLineBudget)
	}
}
