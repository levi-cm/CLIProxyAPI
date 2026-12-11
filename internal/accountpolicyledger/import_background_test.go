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
	if locks < 4 {
		t.Fatalf("lock taken %d times, want at least 4 (one per batch)", locks)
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

// Files are opened before the import runs, so a rotation during it never
// moves an unread file under a name already imported.
func TestLegacyImportSurvivesRotationDuringImport(t *testing.T) {
	dir := t.TempDir()
	var all []string
	for _, name := range []string{"usage.2.jsonl", "usage.1.jsonl", "usage.jsonl"} {
		raw, ids := legacyUUIDLines(importBatch + 3)
		all = append(all, ids...)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	files, err := openLegacy(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Rotate: drop usage.2, shift the others and start a new usage.jsonl.
	for _, step := range [][2]string{{"usage.1.jsonl", "usage.2.jsonl"}, {"usage.jsonl", "usage.1.jsonl"}} {
		if err := os.Rename(filepath.Join(dir, step[0]), filepath.Join(dir, step[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "usage.jsonl"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.importLegacy(files, false); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if got := countArchivedRequests(t, dir); got != len(all) {
		t.Fatalf("archived %d records, want all %d", got, len(all))
	}
}

// A failed background import waits for the next start; appends never retry
// it inline under the lock.
func TestFailedBackgroundImportIsNotRetriedInline(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "usage.jsonl"), 0700); err != nil {
		t.Fatal(err)
	}
	a, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	done := make(chan error, 1)
	a.StartLegacyImport(dir, func(err error) { done <- err })
	if err := <-done; err == nil {
		t.Fatal("import of an unsafe segment succeeded")
	}
	a.HandleUsage(context.Background(), usage.Record{RequestID: uuid.NewString(), Provider: "codex", AuthID: "fixture", Model: "m", RequestedAt: time.Now()})
	if s := a.Status(); s.WriteErrors != 0 || !s.Healthy {
		t.Fatalf("append retried the failed import inline: %+v", s)
	}
}

func pendingLinks(t *testing.T, dir string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "history", legacyPending, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// A file the rotating writer deletes while its import is interrupted is still
// imported at the next start, from its pending link; finished links go.
func TestLegacyImportResumesFromLinkAfterRotationAndShutdown(t *testing.T) {
	dir := t.TempDir()
	raw, ids := legacyUUIDLines(importBatch + 5)
	if err := os.WriteFile(filepath.Join(dir, "usage.2.jsonl"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	files, err := openLegacy(dir)
	if err != nil {
		t.Fatal(err)
	}
	closeLegacy(files)
	// Rotation drops usage.2 and the process stops before importing it.
	if err := os.Remove(filepath.Join(dir, "usage.2.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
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
	if links := pendingLinks(t, dir); len(links) != 0 {
		t.Fatalf("pending links left after import: %v", links)
	}
}

// Linking the same file twice, as two starts before it is imported do, keeps
// one link.
func TestLegacyImportLinksEachFileOnce(t *testing.T) {
	dir := t.TempDir()
	raw, _ := legacyUUIDLines(3)
	if err := os.WriteFile(filepath.Join(dir, "usage.jsonl"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		files, err := openLegacy(dir)
		if err != nil {
			t.Fatal(err)
		}
		closeLegacy(files)
	}
	if links := pendingLinks(t, dir); len(links) != 1 {
		t.Fatalf("links = %v, want one", links)
	}
}

// After a failed attempt, the import is retried in the background once the
// retry time has passed, without blocking the append that triggers it.
func TestFailedBackgroundImportRetriesLater(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "usage.jsonl")
	if err := os.Mkdir(bad, 0700); err != nil {
		t.Fatal(err)
	}
	a, err := New(dir, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	a.StartLegacyImport(dir, func(err error) { done <- err })
	if err := <-done; err == nil {
		t.Fatal("import of an unsafe segment succeeded")
	}
	raw, ids := legacyUUIDLines(5)
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.importRetryAt = time.Now().Add(-time.Second)
	a.mu.Unlock()
	a.HandleUsage(context.Background(), usage.Record{RequestID: uuid.NewString(), Provider: "codex", AuthID: "fixture", Model: "m", RequestedAt: time.Now()})
	deadline := time.Now().Add(30 * time.Second)
	for {
		a.mu.Lock()
		complete := a.importComplete
		a.mu.Unlock()
		if complete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("retry did not complete")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if got := countArchivedRequests(t, dir); got != len(ids)+1 {
		t.Fatalf("archived %d records, want %d", got, len(ids)+1)
	}
}
