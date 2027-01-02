package main

import "testing"

func TestWindowsReservesName(t *testing.T) {
	for name, want := range map[string]bool{
		"nul": true, "NUL.txt": true, "con": true, "aux.tar.gz": true, "com1": true, "LPT9.log": true, "nul .txt": true,
		"conout$": true, "dot.": true, "space ": true,
		"null": false, "com": false, "com10": false, "console.log": false, "a.nul": false, ".env": false, "README.md": false,
	} {
		if got := windowsReservesName(name); got != want {
			t.Errorf("windowsReservesName(%q) = %v, want %v", name, got, want)
		}
	}
}
