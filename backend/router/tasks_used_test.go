package router

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every task the backend calls must be in tasks.yaml: a missing one fails every call at run time
// ("unknown task"), which once stopped every mailbox from being read (email_triage).
func TestEveryCalledTaskIsConfigured(t *testing.T) {
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`Task:\s*"([a-z_]+)"`)
	root := filepath.Join("..")
	seen := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			seen++
			if _, ok := cfg.Tasks[m[1]]; !ok {
				t.Errorf("%s calls task %q, which tasks.yaml doesn't define", path, m[1])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 4 {
		t.Fatalf("found only %d task calls: the scan is broken", seen)
	}
}
