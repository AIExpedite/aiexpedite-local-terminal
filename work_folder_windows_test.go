//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// While a turn holds its folder, neither the folder nor one above it can be moved
// out of the way. Afterwards both can.
func TestAHeldFolderStaysWhereItIs(t *testing.T) {
	work, _ := swappableFolder(t)
	letGo, err := startedIn(t, work).hold()
	if err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{work, filepath.Dir(work)} {
		if os.Rename(folder, folder+".moved") == nil {
			t.Errorf("%s was moved while it was held", folder)
		}
	}
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Errorf("writing in a held folder: %v", err)
	}
	letGo()
	for _, folder := range []string{work, filepath.Dir(work)} {
		mustRename(t, folder, folder+".moved")
	}
}

// A virus scanner opens a folder for deletion or renaming for an instant. A turn
// waits for it rather than failing.
func TestHoldingAFolderWaitsForAProgramThatIsAboutToLetGo(t *testing.T) {
	work, _ := swappableFolder(t)
	folder := startedIn(t, work)
	path, err := windows.UTF16PtrFromString(work)
	if err != nil {
		t.Fatal(err)
	}
	other, err := windows.CreateFile(path, windows.DELETE, strictShare, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(150*time.Millisecond, func() { _ = windows.CloseHandle(other) })

	letGo, err := folder.hold()

	if err != nil {
		t.Fatal(err)
	}
	letGo()
}
