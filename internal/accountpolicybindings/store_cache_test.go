//go:build linux

package accountpolicybindings

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
)

var (
	ownerA = Owner{CredentialID: "a", AccountID: "account-a", WorkspaceID: "workspace-a"}
	ownerB = Owner{CredentialID: "b", AccountID: "account-b", WorkspaceID: "workspace-b"}
)

func testKey(thread string) Key { return NewKey("caller", "codex", thread, "gpt-5") }

func mustPut(t *testing.T, s *Store, key Key, owner Owner, expected *Owner) {
	t.Helper()
	if err := s.Put(key, owner, expected); err != nil {
		t.Fatal(err)
	}
}

func wantOwner(t *testing.T, s *Store, key Key, want Owner) {
	t.Helper()
	if got, found, err := s.Lookup(key); err != nil || !found || got != want {
		t.Fatalf("owner=%+v found=%v error=%v, want %+v", got, found, err, want)
	}
}

func TestStoreReusesSnapshotOfUnchangedFile(t *testing.T) {
	dir := t.TempDir()
	mustPut(t, New(dir), testKey("thread"), ownerA, nil)
	s := New(dir)
	wantOwner(t, s, testKey("thread"), ownerA)
	first := s.snap
	if first == nil {
		t.Fatal("first lookup kept no snapshot")
	}
	wantOwner(t, s, testKey("thread"), ownerA)
	if _, found, err := s.Lookup(testKey("other")); err != nil || found {
		t.Fatalf("found=%v error=%v", found, err)
	}
	if owner, err := s.LookupSessionOwner("caller", "codex", "thread", ""); err != nil || owner != ownerA {
		t.Fatalf("owner=%+v error=%v", owner, err)
	}
	if s.snap != first {
		t.Fatal("unchanged file was reloaded")
	}
}

func TestStorePutInstallsWhatAReloadWouldRead(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	mustPut(t, s, testKey("one"), ownerA, nil)
	old := s.snap.items
	mustPut(t, s, NewKey("caller", "codex", "two", "<model>&\u2028é"), ownerB, nil)
	if len(old) != 1 {
		t.Fatal("Put modified a published snapshot")
	}
	installed := s.snap
	wantOwner(t, s, testKey("one"), ownerA)
	if s.snap != installed {
		t.Fatal("lookup after Put reloaded the file")
	}
	fresh := New(dir)
	wantOwner(t, fresh, testKey("one"), ownerA)
	if !reflect.DeepEqual(fresh.snap.items, installed.items) {
		t.Fatalf("installed=%+v reloaded=%+v", installed.items, fresh.snap.items)
	}
	// Invalid UTF-8 changes when it is encoded, so it must be read back.
	mustPut(t, s, NewKey("caller", "codex", "three", "bad\xff"), ownerA, nil)
	if s.snap != nil {
		t.Fatal("installed a record that decodes differently")
	}
}

func TestStoreSeesChangesByAnotherProcess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateName)
	s, other := New(dir), New(dir)
	key := testKey("thread")
	mustPut(t, s, key, ownerA, nil)
	wantOwner(t, s, key, ownerA)
	mustPut(t, other, key, ownerB, &ownerA)
	wantOwner(t, s, key, ownerB)
	if owner, err := s.LookupSessionOwner("caller", "codex", "thread", ""); err != nil || owner != ownerB {
		t.Fatalf("owner=%+v error=%v", owner, err)
	}

	// Same size and mtime, but a new inode.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte(`"credential_id":"b"`), []byte(`"credential_id":"c"`))
	if err := os.WriteFile(path+".new", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path+".new", info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	ownerC := ownerB
	ownerC.CredentialID = "c"
	wantOwner(t, s, key, ownerC)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.Lookup(key); err != nil || found {
		t.Fatalf("removed file: found=%v error=%v", found, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.Lookup(key); err != nil || found {
		t.Fatalf("removed directory: found=%v error=%v", found, err)
	}
}

func TestStoreRejectsDamageAfterCaching(t *testing.T) {
	for name, damage := range map[string]func(path string) error{
		"public_mode": func(path string) error { return os.Chmod(path, 0644) },
		"truncated":   func(path string) error { return os.Truncate(path, 20) },
		"garbage_same_size_and_mtime": func(path string) error {
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			time.Sleep(20 * time.Millisecond) // past one kernel timestamp tick
			if err := os.WriteFile(path, bytes.Repeat([]byte("x"), int(info.Size())), 0600); err != nil {
				return err
			}
			return os.Chtimes(path, info.ModTime(), info.ModTime())
		},
		"trailing_data": func(path string) error {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = f.WriteString("{}")
			return errors.Join(err, f.Close())
		},
		"symlink_out_of_directory": func(path string) error {
			moved := filepath.Join(filepath.Dir(filepath.Dir(path)), "moved.json")
			return errors.Join(os.Rename(path, moved), os.Symlink(moved, path))
		},
		"directory": func(path string) error { return errors.Join(os.Remove(path), os.Mkdir(path, 0700)) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			path := filepath.Join(dir, stateName)
			s, key := New(dir), testKey("thread")
			mustPut(t, s, key, ownerA, nil)
			wantOwner(t, s, key, ownerA)
			good, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := damage(path); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if owner, found, err := s.Lookup(key); !errors.Is(err, ErrUnavailable) || found || owner != (Owner{}) {
					t.Fatalf("lookup owner=%+v found=%v error=%v", owner, found, err)
				}
				if owner, err := s.LookupSessionOwner("caller", "codex", "thread", ""); !errors.Is(err, ErrUnavailable) || owner != (Owner{}) {
					t.Fatalf("session owner=%+v error=%v", owner, err)
				}
				if err := s.Put(key, ownerA, &ownerA); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("put error=%v", err)
				}
			}
			if err := errors.Join(os.RemoveAll(path), os.WriteFile(path, good, 0600)); err != nil {
				t.Fatal(err)
			}
			wantOwner(t, s, key, ownerA)
		})
	}
}

func TestStoreCompareAndSwapUsesCurrentFile(t *testing.T) {
	dir := t.TempDir()
	s, other := New(dir), New(dir)
	key := testKey("thread")
	mustPut(t, s, key, ownerA, nil)
	mustPut(t, other, key, ownerB, &ownerA)
	// s still holds a snapshot with ownerA.
	if err := s.Put(key, ownerA, &ownerA); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale owner replaced a newer one: %v", err)
	}
	if err := s.Put(testKey("unknown"), ownerA, &ownerA); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing expected owner accepted: %v", err)
	}
	wantOwner(t, s, key, ownerB)
	wantOwner(t, New(dir), key, ownerB)

	// Exactly one of several racing completions with the same expectation wins.
	var wg sync.WaitGroup
	results := make([]error, 8)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next := Owner{CredentialID: fmt.Sprint(i), AccountID: "x", WorkspaceID: "y"}
			results[i] = []*Store{s, other}[i%2].Put(key, next, &ownerB)
		}()
	}
	wg.Wait()
	winner := -1
	for i, err := range results {
		if err == nil && winner < 0 {
			winner = i
		} else if !errors.Is(err, ErrConflict) {
			t.Fatalf("result %d: %v", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no completion won")
	}
	for _, store := range []*Store{s, other, New(dir)} {
		wantOwner(t, store, key, Owner{CredentialID: fmt.Sprint(winner), AccountID: "x", WorkspaceID: "y"})
	}
}

func TestStoreFailedWriteDropsSnapshot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	s, key := New(dir), testKey("thread")
	mustPut(t, s, key, ownerA, nil)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	err := s.Put(key, ownerB, &ownerA)
	if errChmod := os.Chmod(dir, 0700); errChmod != nil {
		t.Fatal(errChmod)
	}
	if !errors.Is(err, ErrUnavailable) || s.snap != nil {
		t.Fatalf("error=%v snapshot=%v", err, s.snap)
	}
	wantOwner(t, s, key, ownerA)
	mustPut(t, s, key, ownerB, &ownerA)
	wantOwner(t, s, key, ownerB)
}

// A lookup must see the owner that a running Put is writing for the same
// conversation, and must not wait for a Put of any other conversation.
func TestStoreLookupWaitsOnlyForItsOwnPut(t *testing.T) {
	dir := t.TempDir()
	s, moving, other := New(dir), testKey("moving"), testKey("other")
	mustPut(t, s, moving, ownerA, nil)
	mustPut(t, s, other, ownerA, nil)

	// Another process holds the file lock, so the Put below cannot finish.
	root, err := New(dir).open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	unlock, err := lock(root)
	if err != nil {
		t.Fatal(err)
	}
	put := make(chan error, 1)
	go func() { put <- s.Put(moving, ownerB, &ownerA) }()
	for running := 0; running == 0; runtime.Gosched() {
		s.pendMu.Lock()
		running = len(s.pending)
		s.pendMu.Unlock()
	}

	wantOwner(t, s, other, ownerA)
	if owner, errOwner := s.LookupSessionOwner("caller", "codex", "other", ""); errOwner != nil || owner != ownerA {
		t.Fatalf("owner=%+v error=%v", owner, errOwner)
	}
	type answer struct {
		owner Owner
		err   error
	}
	answers := make(chan answer, 3)
	go func() {
		owner, _, errLookup := s.Lookup(moving)
		answers <- answer{owner, errLookup}
	}()
	for _, sessions := range [][2]string{{"moving", ""}, {"child", "moving"}} {
		go func() {
			owner, errLookup := s.LookupSessionOwner("caller", "codex", sessions[0], sessions[1])
			answers <- answer{owner, errLookup}
		}()
	}
	select {
	case got := <-answers:
		t.Fatalf("lookup did not wait for the running Put: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	if errPut := <-put; errPut != nil {
		t.Fatal(errPut)
	}
	for range 3 {
		if got := <-answers; got.err != nil || got.owner != ownerB {
			t.Fatalf("owner=%+v error=%v, want the new owner", got.owner, got.err)
		}
	}
	if len(s.pending) != 0 {
		t.Fatalf("%d finished Puts still announced", len(s.pending))
	}
}

// Readers never see a conversation go back to an earlier owner.
func TestStoreOwnerNeverGoesBack(t *testing.T) {
	dir := t.TempDir()
	stores, key := []*Store{New(dir), New(dir)}, testKey("thread")
	owner := func(n int) Owner {
		return Owner{CredentialID: fmt.Sprintf("%03d", n), AccountID: "x", WorkspaceID: "y"}
	}
	mustPut(t, stores[0], key, owner(0), nil)
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for i := range 6 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			last := ""
			for {
				select {
				case <-stop:
					return
				default:
				}
				got, found, err := stores[i%2].Lookup(key)
				if err != nil || !found || got.CredentialID < last {
					t.Errorf("owner=%+v after %q, found=%v error=%v", got, last, found, err)
					return
				}
				last = got.CredentialID
			}
		}()
	}
	for n := range 60 {
		previous := owner(n)
		mustPut(t, stores[n%2], key, owner(n+1), &previous)
	}
	close(stop)
	readers.Wait()
}

func TestStoreConcurrentLookupAndPut(t *testing.T) {
	dir := t.TempDir()
	stores := []*Store{New(dir), New(dir)}
	fixed := testKey("fixed")
	mustPut(t, stores[0], fixed, ownerA, nil)
	stop := make(chan struct{})
	var readers, writers sync.WaitGroup
	for i := range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s := stores[i%2]
				if got, found, err := s.Lookup(fixed); err != nil || !found || got != ownerA {
					t.Errorf("owner=%+v found=%v error=%v", got, found, err)
					return
				}
				if owner, err := s.LookupSessionOwner("caller", "codex", "fixed", ""); err != nil || owner != ownerA {
					t.Errorf("owner=%+v error=%v", owner, err)
					return
				}
			}
		}()
	}
	for i := range 4 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for n := range 25 {
				key := testKey(fmt.Sprintf("thread-%d-%d", i, n))
				if err := stores[i%2].Put(key, ownerB, nil); err != nil {
					t.Error(err)
					return
				}
				// A completed Put is visible at once in both processes.
				for _, s := range stores {
					if got, found, err := s.Lookup(key); err != nil || !found || got != ownerB {
						t.Errorf("owner=%+v found=%v error=%v", got, found, err)
						return
					}
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	fresh := New(dir)
	wantOwner(t, fresh, fixed, ownerA)
	if len(fresh.snap.items) != 101 {
		t.Fatalf("%d records survived, want 101", len(fresh.snap.items))
	}
}
