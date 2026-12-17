package kiromon

import (
	"path/filepath"
	"testing"
)

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	tests := map[string]string{
		"~/kiromon.log":      filepath.Join(home, "kiromon.log"),
		"~/logs/kiromon.log": filepath.Join(home, "logs", "kiromon.log"),
		"~":                  home,
		"/var/log/k.log":     "/var/log/k.log",
		"kiromon.log":        "kiromon.log",
		"~other/k.log":       "~other/k.log",
		"logs/~/k.log":       "logs/~/k.log",
		"":                   "",
	}
	for in, want := range tests {
		if got := expandHome(in); got != want {
			t.Errorf("expandHome(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExpandHomeUnknownHome(t *testing.T) {
	t.Setenv("HOME", "")
	if got := expandHome("~/kiromon.log"); got != "~/kiromon.log" {
		t.Errorf("expandHome without HOME = %q, want it unchanged", got)
	}
}
