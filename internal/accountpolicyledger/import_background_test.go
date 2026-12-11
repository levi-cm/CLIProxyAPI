package accountpolicyledger

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func legacyUUIDLines(n int) (string, []string) {
	var b strings.Builder
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.NewString()
		fmt.Fprintf(&b, `{"request_id":%q,"provider":"codex","credential_id":"fixture","model":"m","requested_at":"2026-11-01T00:00:00Z","input_tokens":1,"total_tokens":1}`+"\n", ids[i])
	}
	return b.String(), ids
}

func waitImport(t *testing.T, a *Archive, dir string) {
	t.Helper()
	done := make(chan error, 1)
	a.StartLegacyImport(dir, func(err error) { done <- err })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("background import did not finish")
	}
}

func TestBackgroundLegacyImportCompletesAndIsNotRepeated(t *testing.T) {
	dir := t.TempDir()
	raw, _ := legacyUUIDLines(2*importBatch + 7)
	if err := os.WriteFile(filepath.Join(dir, "usage.1.jsonl"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	waitImport(t, a, dir)
	waitImport(t, a, dir)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if got := countArchivedRequests(t, dir); got != 2*importBatch+7 {
		t.Fatalf("archived %d records, want %d", got, 2*importBatch+7)
	}
	markers, _ := filepath.Glob(filepath.Join(dir, "history", "import-*.json"))
	if len(markers) != 1 {
		t.Fatalf("markers = %v, want one", markers)
	}
}

// Each batch takes the lock on its own, so other archive users wait at most
// one batch during a long import.
func TestBackgroundLegacyImportReleasesTheLockBetweenBatches(t *testing.T) {
	dir := t.TempDir()
	raw, _ := legacyUUIDLines(3*importBatch + 1)
	a, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	held, locks := false, 0
	lock := func() {
		a.mu.Lock()
		if held {
			t.Error("lock taken twice")
		}
		held = true
		locks++
	}
	unlock := func() { held = false; a.mu.Unlock() }
	if err := a.importLines(bufio.NewReader(strings.NewReader(raw)), "usage.jsonl", lock, unlock); err != nil {
		t.Fatal(err)
	}
	if locks != 4 {
		t.Fatalf("lock taken %d times, want 4 (one per batch)", locks)
	}
}

// Live appends during the import never duplicate a record, and status reads
// return while the import runs.
func TestBackgroundLegacyImportRunsAlongsideLiveAppends(t *testing.T) {
	dir := t.TempDir()
	raw, ids := legacyUUIDLines(4 * importBatch)
	if err := os.WriteFile(filepath.Join(dir, "usage.jsonl"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	a.StartLegacyImport(dir, func(err error) { done <- err })
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < len(ids); i += 7 {
			a.HandleUsage(context.Background(), usage.Record{RequestID: ids[i], Provider: "codex", AuthID: "fixture", Model: "m", RequestedAt: time.Now()})
			_ = a.Status()
		}
	}()
	wg.Wait()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !a.Status().Healthy {
		t.Fatalf("status = %+v", a.Status())
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if got := countArchivedRequests(t, dir); got != len(ids) {
		t.Fatalf("archived %d records, want %d unique", got, len(ids))
	}
}

// Closing during a background import stops it; the next start finishes the
// file without duplicating what was already imported.
func TestBackgroundLegacyImportResumesAfterClose(t *testing.T) {
	dir := t.TempDir()
	raw, ids := legacyUUIDLines(3 * importBatch)
	if err := os.WriteFile(filepath.Join(dir, "usage.jsonl"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	a.StartLegacyImport(dir, func(err error) { done <- err })
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("import after close: %v, want nil", err)
	}
	b, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	waitImport(t, b, dir)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if got := countArchivedRequests(t, dir); got != len(ids) {
		t.Fatalf("archived %d records, want %d", got, len(ids))
	}
}
