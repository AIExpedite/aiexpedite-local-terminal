//go:build !windows
// +build !windows

package main

import (
	"strings"
	"testing"
)

func TestEnsurePTYTerm(t *testing.T) {
	// Missing TERM is defaulted.
	got := ensurePTYTerm([]string{"PATH=/bin"})
	found := ""
	for _, e := range got {
		if strings.HasPrefix(e, "TERM=") {
			found = e
		}
	}
	if found != "TERM=xterm-256color" {
		t.Errorf("missing TERM should default to xterm-256color; got %q", found)
	}
	// A caller-supplied TERM (even dumb) is preserved untouched.
	got = ensurePTYTerm([]string{"PATH=/bin", "TERM=dumb"})
	count := 0
	for _, e := range got {
		if strings.HasPrefix(e, "TERM=") {
			count++
			if e != "TERM=dumb" {
				t.Errorf("caller TERM should be preserved; got %q", e)
			}
		}
	}
	if count != 1 {
		t.Errorf("expected exactly one TERM entry, got %d", count)
	}
}
