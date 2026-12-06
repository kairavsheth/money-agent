package config

import (
	"fmt"
	"os"
	"strings"
)

// BundleVar is the environment variable that may hold many settings at once, as KEY=value lines.
// Cloud Run maps one Secret Manager secret to it, so all the keys share a single secret version
// (Secret Manager's free tier allows only six active versions).
const BundleVar = "BACKEND_ENV"

// LoadBundle copies each KEY=value line of $BACKEND_ENV into the process environment. A variable
// that is already set keeps its value, so a separately mapped secret or env var wins over the
// bundle. Blank lines and lines starting with # are skipped; one pair of matching quotes around a
// value is removed. It returns the keys it set. Errors never include values.
func LoadBundle() ([]string, error) {
	raw, ok := os.LookupEnv(BundleVar)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	pairs, err := ParseBundle(raw)
	if err != nil {
		return nil, err
	}
	var set []string
	for _, p := range pairs {
		if _, exists := os.LookupEnv(p[0]); exists {
			continue
		}
		if err := os.Setenv(p[0], p[1]); err != nil {
			return set, fmt.Errorf("%s: set %s: %w", BundleVar, p[0], err)
		}
		set = append(set, p[0])
	}
	return set, nil
}

// ParseBundle splits KEY=value lines into pairs, in order.
func ParseBundle(raw string) ([][2]string, error) {
	var out [][2]string
	seen := map[string]bool{}
	for i, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		t = strings.TrimPrefix(t, "export ")
		k, v, ok := strings.Cut(t, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || strings.ContainsAny(k, " \t") {
			return nil, fmt.Errorf("%s line %d: want KEY=value", BundleVar, i+1)
		}
		if seen[k] {
			return nil, fmt.Errorf("%s line %d: %s given twice", BundleVar, i+1, k)
		}
		seen[k] = true
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out = append(out, [2]string{k, v})
	}
	return out, nil
}
