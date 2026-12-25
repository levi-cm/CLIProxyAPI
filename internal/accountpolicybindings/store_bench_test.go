package accountpolicybindings

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var benchOwner = Owner{CredentialID: "codex-generated@example.invalid-plus.json", AccountID: "00000000-0000-4000-8000-000000000001", WorkspaceID: "00000000-0000-4000-8000-000000000002"}

func benchKey(i int) Key {
	return NewKey("generated-caller", "codex", fmt.Sprintf("codex:generated-%d", i), "gpt-5")
}

// generatedState writes about 8 MB of synthetic records.
func generatedState(b *testing.B) string {
	b.Helper()
	disk := diskState{Version: 1}
	for i := 0; i < 19000; i++ {
		disk.Records = append(disk.Records, record{Key: benchKey(i), Owner: benchOwner, CompletedAt: time.Unix(1800000000, int64(i)).UTC()})
	}
	data, err := json.Marshal(disk)
	if err != nil {
		b.Fatal(err)
	}
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateName), data, 0600); err != nil {
		b.Fatal(err)
	}
	b.Logf("generated %.1f MB", float64(len(data))/1e6)
	return dir
}

func BenchmarkLookup(b *testing.B) {
	s := New(generatedState(b))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, found, err := s.Lookup(benchKey(i % 19000)); err != nil || !found {
			b.Fatal(found, err)
		}
	}
}

func BenchmarkLookupParallel(b *testing.B) {
	s := New(generatedState(b))
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			if _, found, err := s.Lookup(benchKey(i % 19000)); err != nil || !found {
				b.Error(found, err)
				return
			}
		}
	})
}

func BenchmarkLookupSessionOwner(b *testing.B) {
	s := New(generatedState(b))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if owner, err := s.LookupSessionOwner("generated-caller", "codex", "codex:generated-7", ""); err != nil || owner != benchOwner {
			b.Fatal(owner, err)
		}
	}
}

func BenchmarkPut(b *testing.B) {
	s := New(generatedState(b))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Put(benchKey(i%19000), benchOwner, &benchOwner); err != nil {
			b.Fatal(err)
		}
	}
}
