package main

// An original arrives byte for byte (session_attachments.go,
// session_attachment_store.go): whatever values its bytes have and however
// large it is, the file an agent opens at the printed path is the file the
// person sent. None of it passes through a command's output, where a shell
// can change it: Windows PowerShell 5.1 turned a 256-byte file printed to it
// into 519 bytes (session_attachments_powershell_windows_test.go asks through
// that very shell).

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// stagedOriginal reads the file an answer of `get` names, compares it with
// what was sent and checks the answer's own account of it.
func stagedOriginal(t *testing.T, answer map[string]any, want []byte) (path string) {
	t.Helper()
	path, _ = answer["path"].(string)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the staged file cannot be read: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the staged file holds %d bytes that are not the %d that were sent (they differ from byte %d on)",
			len(got), len(want), firstDifference(got, want))
	}
	if answer["bytes"] != float64(len(want)) || answer["sha256"] != sha256Hex(want) {
		t.Fatalf("the answer says %v bytes with the hash %v, want %d with %s", answer["bytes"], answer["sha256"], len(want), sha256Hex(want))
	}
	return path
}

func firstDifference(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// Every byte value, upwards and downwards, and then what a text channel
// changes: NUL, a byte order mark, line ends of each kind, Ctrl-Z and bytes
// that are no UTF-8. The command and the tool Codex calls both answer with the
// path of the very same bytes.
func TestSessionAttachments_EveryByteValueArrivesAsItWasSent(t *testing.T) {
	f := newAttachmentFixture(t)
	var data []byte
	for value := 0; value < 256; value++ {
		data = append(data, byte(value))
	}
	for value := 255; value >= 0; value-- {
		data = append(data, byte(value))
	}
	data = append(data, "\x00\x00\xef\xbb\xbf\xff\xfe\r\n\r\r\n\n\x1a\xc3\x28\xed\xa0\x80\xf8\x88\x80\x80\x00\n"...)
	file := testDocument()
	file.original, file.extension = data, ".bin"
	f.cloud.add(file)

	path := stagedOriginal(t, f.answer("get", file.id), data)
	if want := filepath.Join(f.sessionDir(), file.id+".bin"); path != want {
		t.Fatalf("the path is %q, want %q", path, want)
	}
	if outcome := f.cloud.outcome(); outcome["delivered"] != true || outcome["bytes"] != float64(len(data)) {
		t.Fatalf("the outcome is %v", outcome)
	}

	client := f.client()
	result, protocolError := callSessionTool(t, sessionMCPServer{attachments: &client}, sessionAttachmentToolGet,
		map[string]any{"attachmentId": file.id})
	if protocolError != nil || result.IsError || len(result.Content) != 1 || result.Content[0]["type"] != "text" {
		t.Fatalf("%s = %+v, %+v", sessionAttachmentToolGet, result, protocolError)
	}
	if byTool := stagedOriginal(t, decodeAttachmentJSON(t, result.Content[0]["text"]+"\n"), data); byTool != path {
		t.Fatalf("the tool names %q, the command %q", byTool, path)
	}
	if outcome := f.cloud.outcome(); outcome["delivered"] != true {
		t.Fatalf("the outcome of the tool's request is %v", outcome)
	}
	if pulls := f.cloud.pullCount(); pulls != 1 {
		t.Fatalf("one file was transferred %d times", pulls)
	}
}

// A file of one byte is that byte: nothing is trimmed, translated or taken
// for the end of the file. These are the bytes a text channel treats
// specially; each is a transfer of its own.
func TestSessionAttachments_AFileOfOneByteIsThatByte(t *testing.T) {
	f := newAttachmentFixture(t)
	paths := map[string]bool{}
	values := []byte{0x00, 0x04, 0x08, 0x09, 0x0a, 0x0d, 0x1a, 0x1b, 0x20, 0x22, 0x5c, 0x7f, 0x80, 0xc3, 0xef, 0xfe, 0xff}
	for _, value := range values {
		file := testDocument()
		file.id = fmt.Sprintf("sa_%032x", int(value)+1)
		file.original, file.extension = []byte{value}, ".bin"
		f.cloud.add(file)

		paths[stagedOriginal(t, f.answer("get", file.id), file.original)] = true
		if outcome := f.cloud.outcome(); outcome["delivered"] != true || outcome["attachmentId"] != file.id || outcome["bytes"] != float64(1) {
			t.Fatalf("byte %#02x: the outcome is %v", value, outcome)
		}
	}
	if len(paths) != len(values) {
		t.Fatalf("%d files were staged at %d paths", len(values), len(paths))
	}
}

// The largest file a chat accepts, of random bytes: all of it, in order, and
// only a path crossed the local socket.
func TestSessionAttachments_ATenMebibyteFileArrivesByteForByte(t *testing.T) {
	f := newAttachmentFixture(t)
	file := testDocument()
	file.original, file.extension = make([]byte, sessionAttachmentMaxFileBytes), ".bin"
	if _, err := rand.Read(file.original); err != nil {
		t.Fatal(err)
	}
	f.cloud.add(file)

	path := stagedOriginal(t, f.answer("get", file.id), file.original)
	if info, err := os.Stat(path); err != nil || info.Size() != sessionAttachmentMaxFileBytes {
		t.Fatalf("the staged file is not %d bytes on disk (%v)", sessionAttachmentMaxFileBytes, err)
	}
	if outcome := f.cloud.outcome(); outcome["delivered"] != true || outcome["bytes"] != float64(sessionAttachmentMaxFileBytes) {
		t.Fatalf("the outcome is %v", outcome)
	}
	if wire := f.tap.String(); len(wire) > 4096 {
		t.Fatalf("%d bytes crossed the local socket for one original", len(wire))
	}
	if names := listTestDir(t, f.sessionDir()); len(names) != 1 {
		t.Fatalf("the session's folder holds %v", names)
	}
	if pulls := f.cloud.pullCount(); pulls != 1 {
		t.Fatalf("the file was transferred %d times", pulls)
	}
}
