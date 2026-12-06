package main

import (
	"path/filepath"
	"testing"
)

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cases := map[string]string{
		"~":         home,
		"~/dev/x":   filepath.Join(home, "dev", "x"),
		"/abs/path": "/abs/path",
		"~other/x":  "~other/x",
		"a/~/b":     "a/~/b",
	}
	for in, want := range cases {
		if got := expandHome(in); got != want {
			t.Errorf("expandHome(%q) = %q, want %q", in, got, want)
		}
	}
}
