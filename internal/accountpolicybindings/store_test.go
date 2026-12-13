package accountpolicybindings

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStoreRestartIsolationAndCompareAndSwap(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	key := NewKey("private-caller", "codex", "codex:thread", "gpt-5")
	a := Owner{CredentialID: "a", AccountID: "account-a", WorkspaceID: "workspace-a"}
	b := Owner{CredentialID: "b", AccountID: "account-b", WorkspaceID: "workspace-b"}
	if err := s.Put(key, a, nil); err != nil {
		t.Fatal(err)
	}
	got, found, err := New(dir).Lookup(key)
	if err != nil || !found || got != a {
		t.Fatalf("restored=%+v found=%v error=%v", got, found, err)
	}
	for _, other := range []Key{NewKey("other-caller", "codex", "codex:thread", "gpt-5"), NewKey("private-caller", "codex", "other-thread", "gpt-5"), NewKey("private-caller", "codex", "codex:thread", "other-model"), NewKey("private-caller", "other-provider", "codex:thread", "gpt-5")} {
		if _, found, err := s.Lookup(other); err != nil || found {
			t.Fatalf("cross-scope match=%v error=%v", found, err)
		}
	}
	if err := s.Put(key, b, &a); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(key, a, &a); err == nil {
		t.Fatal("late completion overwrote new owner")
	}
	got, _, _ = New(dir).Lookup(key)
	if got != b {
		t.Fatalf("owner=%+v want B", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, "conversation-bindings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "private-caller") || strings.Contains(string(data), "codex:thread") {
		t.Fatal("raw caller/session persisted")
	}
	info, err := os.Stat(filepath.Join(dir, "conversation-bindings.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private mode=%v error=%v", info, err)
	}
}

func TestStoreConcurrentInstancesRetainEveryCompletedOwner(t *testing.T) {
	dir := t.TempDir()
	stores := []*Store{New(dir), New(dir)}
	owner := Owner{CredentialID: "a", AccountID: "account-a", WorkspaceID: "workspace-a"}
	var wg sync.WaitGroup
	errors := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errors <- stores[i%2].Put(NewKey("caller", "codex", fmt.Sprintf("thread-%d", i), "gpt-5"), owner, nil)
		}(i)
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 16; i++ {
		got, found, err := New(dir).Lookup(NewKey("caller", "codex", fmt.Sprintf("thread-%d", i), "gpt-5"))
		if err != nil || !found || got != owner {
			t.Fatalf("lost completed thread %d: %+v %v %v", i, got, found, err)
		}
	}
}

func TestStoreRejectsCorruptUnsafeAndOversizedState(t *testing.T) {
	for _, kind := range []string{"malformed", "version", "symlink", "public_mode", "oversized"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "conversation-bindings.json")
			data := []byte(`{"version":2,"records":[]}`)
			if kind == "malformed" {
				data = []byte(`{`)
			}
			if kind == "oversized" {
				data = make([]byte, maxFileBytes+1)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if kind == "public_mode" {
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "symlink" {
				if err := os.Rename(path, filepath.Join(dir, "other.json")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("other.json", path); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := New(dir).Lookup(NewKey("caller", "codex", "thread", "model")); err == nil {
				t.Fatal("unsafe state accepted")
			}
		})
	}
}

func TestVisibleHistorySurvivesFreshLookupAndCAS(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	key := NewKey("caller", "codex", "primary", "model")
	a := Owner{CredentialID: "a", AccountID: "a", WorkspaceID: "a"}
	b := Owner{CredentialID: "b", AccountID: "b", WorkspaceID: "b"}
	if err := s.Put(key, a, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PutContinuation(key, b, &a, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(key, a, &a); err != ErrConflict {
		t.Fatalf("late completion %v", err)
	}
	s = New(dir)
	if got, err := s.LookupSessionOwner("caller", "codex", "primary", ""); err != nil || got != b {
		t.Fatal("marker changed owner lookup")
	}
	for _, tc := range []struct {
		caller, id, parent string
		want               bool
	}{
		{"caller", "primary", "", true}, {"caller", "child", "primary", true}, {"other", "primary", "", false}, {"caller", "other", "", false},
	} {
		_, _, visible, err := s.LookupContinuation(NewKey(tc.caller, "codex", tc.id, "other-model"), tc.parent)
		if err != nil || visible != tc.want {
			t.Fatalf("lookup %+v got %t %v", tc, visible, err)
		}
	}
}

func TestSeparateModelsWithDifferentOwnersRequireVisibleHistory(t *testing.T) {
	s := New(t.TempDir())
	for _, id := range []string{"a", "b"} {
		key := NewKey("caller", "codex", "session", "model-"+id)
		if err := s.Put(key, Owner{CredentialID: id, AccountID: id, WorkspaceID: id}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b"} {
		owner, found, visible, err := s.LookupContinuation(NewKey("caller", "codex", "session", "model-"+id), "")
		if err != nil || !found || !visible || owner.CredentialID != id {
			t.Fatalf("model %s owner=%v visible=%v err=%v", id, owner, visible, err)
		}
	}
}

func TestLegacyMixedOwnersWithoutMarker(t *testing.T) {
	dir := t.TempDir()
	a := Owner{"a", "account-a", "workspace-a"}
	b := Owner{"b", "account-b", "workspace-b"}
	key := NewKey("caller", "codex", "session", "model-a")
	other := NewKey("caller", "codex", "session", "model-b")
	// Serialize the previous v1 writer's two ordinary records directly.
	data, err := json.Marshal(diskState{1, []record{{key, a, time.Now()}, {other, b, time.Now()}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, stateName), data, 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s := New(dir)
		for k, want := range map[Key]Owner{key: a, other: b} {
			got, found, h, err := s.LookupHistory(k, "")
			if err != nil || !found || got != want || !h.Mixed || len(h.Verified) > 0 {
				t.Fatalf("legacy exact hit: %v %v %v %v", got, found, h, err)
			}
			if err = s.Put(k, want, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestVerifiedHistoryKeepsLatestCompactionAtCapacity(t *testing.T) {
	dir := t.TempDir()
	key := NewKey("caller", "codex", "session", "model")
	owner := Owner{"b", "account-b", "workspace-b"}
	h := History{Mixed: true}
	h.Add(NewFingerprint([]byte("previous"), true))
	latest := NewFingerprint([]byte("current"), true)
	h.Add(latest)
	for i := range 3 * MaxFingerprints {
		h.Add(NewFingerprint([]byte(fmt.Sprint(i)), false))
	}
	if err := New(dir).PutHistory(key, owner, nil, h); err != nil {
		t.Fatal(err)
	}
	_, _, got, err := New(dir).LookupHistory(key, "")
	if err != nil || !got.Mixed || len(got.Verified) != MaxFingerprints || got.Verified[0] != latest {
		t.Fatalf("history after restart: %v %v", got, err)
	}
	other := Owner{"c", "account-c", "workspace-c"}
	if err = New(dir).PutContinuation(key, other, &owner, true); err != nil {
		t.Fatal(err)
	}
	_, _, got, err = New(dir).LookupHistory(key, "")
	if err != nil || !got.Mixed || len(got.Verified) != 0 {
		t.Fatal("later move inherited the previous owner's authorization")
	}
}

func TestVerifiedHistoryFollowsOnlyBoundOwnersAcrossModels(t *testing.T) {
	dir := t.TempDir()
	a := Owner{"a", "account-a", "workspace-a"}
	b := Owner{"b", "account-b", "workspace-b"}
	x := NewKey("caller", "codex", "session", "model-x")
	y := NewKey("caller", "codex", "session", "model-y")
	common := NewFingerprint([]byte("same"), false)
	onlyA := NewFingerprint([]byte("a"), true)
	onlyB := NewFingerprint([]byte("b"), true)
	put := func(k Key, o Owner, expected *Owner, fp Fingerprint) {
		t.Helper()
		if err := New(dir).PutHistory(k, o, expected, History{Mixed: true, Verified: []Fingerprint{fp}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(k Key, want Owner, expected ...Fingerprint) {
		t.Helper()
		o, found, h, err := New(dir).LookupHistory(k, "")
		if err != nil || !found || o != want || !h.Mixed || !slices.Equal(h.Verified, expected) {
			t.Fatalf("model %q owner=%v history=%v err=%v", k.Model, o, h, err)
		}
	}
	// The encoded model field can be identical. Namespaces must still differ.
	put(x, a, nil, common)
	put(y, b, nil, common)
	check(x, a, common)
	check(y, b, common)
	put(x, a, &a, onlyA)
	put(y, b, &b, onlyB)
	check(x, a, common, onlyA)
	check(y, b, common, onlyB)
	if _, h, err := New(dir).LookupSessionHistory("caller", "codex", "session", ""); err != ErrConflict || len(h.Verified) > 0 {
		t.Fatalf("conflicting session returned history %v err=%v", h, err)
	}
	put(x, b, &a, onlyB)
	o, h, err := New(dir).LookupSessionHistory("caller", "codex", "session", "")
	if err != nil || o != b || !h.Mixed || !slices.Equal(h.Verified, []Fingerprint{common, onlyB}) {
		t.Fatalf("unanimous session %v %v %v", o, h, err)
	}
	// The last binding for A was removed. A new move cannot revive it.
	put(x, a, &b, common)
	check(x, a, common)
	check(y, b, common, onlyB)
}

func TestVerifiedHistoryReadsOriginalV1Companion(t *testing.T) {
	dir := t.TempDir()
	k := NewKey("caller", "codex", "session", "model")
	o := Owner{"b", "account-b", "workspace-b"}
	fp := NewFingerprint([]byte("existing"), true)
	legacy := k
	legacy.Provider += "-verified-items"
	legacy.Model = base64.RawURLEncoding.EncodeToString(fp[:])
	now := time.Now()
	raw, err := json.Marshal(diskState{1, []record{{k, o, now}, {visibleKey(k), o, now}, {legacy, o, now}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, stateName), raw, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, h, err := New(dir).LookupSessionHistory("caller", "codex", "session", "")
		if err != nil || got != o || !h.Mixed || !slices.Equal(h.Verified, []Fingerprint{fp}) {
			t.Fatalf("v1 history %v %v %v", got, h, err)
		}
		if err = New(dir).PutHistory(k, o, &o, History{Mixed: true}); err != nil {
			t.Fatal(err)
		}
	}
}
