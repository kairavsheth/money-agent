package config

import (
	"os"
	"testing"
)

func TestParseBundle(t *testing.T) {
	got, err := ParseBundle("# comment\r\nA=1\n\n export B = \"x=y\" \nC=\nD='q'\n")
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{{"A", "1"}, {"B", "x=y"}, {"C", ""}, {"D", "q"}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pair %d: got %v want %v", i, got[i], want[i])
		}
	}
	for _, bad := range []string{"novalue", "=x", "A B=1", "A=1\nA=2"} {
		if _, err := ParseBundle(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestLoadBundleKeepsExisting(t *testing.T) {
	t.Setenv("BUNDLE_T_KEEP", "outer")
	os.Unsetenv("BUNDLE_T_NEW")
	t.Cleanup(func() { os.Unsetenv("BUNDLE_T_NEW") })
	t.Setenv(BundleVar, "BUNDLE_T_KEEP=inner\nBUNDLE_T_NEW=fresh")
	set, err := LoadBundle()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("BUNDLE_T_KEEP") != "outer" || os.Getenv("BUNDLE_T_NEW") != "fresh" {
		t.Fatalf("env: keep=%q new=%q", os.Getenv("BUNDLE_T_KEEP"), os.Getenv("BUNDLE_T_NEW"))
	}
	if len(set) != 1 || set[0] != "BUNDLE_T_NEW" {
		t.Fatalf("set = %v", set)
	}
}
