package logging

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestFileBodySourceSnapshotIgnoresLaterSpill(t *testing.T) {
	source, err := NewFileBodySourceInDir(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	appendBytes := func(data []byte) {
		t.Helper()
		if errAppend := source.AppendBytes(data); errAppend != nil {
			t.Fatal(errAppend)
		}
	}
	first := bytes.Repeat([]byte("a"), maxBufferedPartBytes+1)
	appendBytes(first)
	appendBytes([]byte("tail"))
	part := source.snapshot()[0]
	if part.path == "" || len(part.segments) == 0 {
		t.Fatal("want a part with a file and buffered bytes")
	}
	appendBytes(bytes.Repeat([]byte("b"), maxBufferedPartBytes+1))

	file, err := os.Open(part.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	var got bytes.Buffer
	if _, err = part.writeTo(&got, file, false); err != nil {
		t.Fatal(err)
	}
	if want := string(first) + "tail"; got.String() != want {
		t.Fatalf("got %d bytes, want %d", got.Len(), len(want))
	}
}

func TestFileBodySourceRetriesFailedSpill(t *testing.T) {
	base := filepath.Join(t.TempDir(), "logs")
	if err := os.WriteFile(base, nil, 0o600); err != nil { // a file blocks the directory
		t.Fatal(err)
	}
	source, err := NewFileBodySourceInDir(base, "test")
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("x"), maxBufferedPartBytes+1)
	if err = source.AppendBytes(chunk); err != nil {
		t.Fatal(err)
	}
	if len(source.Paths()) != 0 {
		t.Fatal("spill should have failed")
	}
	if err = os.Remove(base); err != nil {
		t.Fatal(err)
	}
	if err = source.AppendBytes(chunk); err != nil {
		t.Fatal(err)
	}
	if len(source.Paths()) != 1 || len(source.parts[0].segments) != 0 {
		t.Fatal("the part was not written after the disk recovered")
	}
	got, err := source.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, append(bytes.Clone(chunk), chunk...)) {
		t.Fatalf("got %d bytes, want %d", len(got), 2*len(chunk))
	}
}
