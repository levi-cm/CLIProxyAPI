package accountpolicyledger

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newLookupArchive(t *testing.T) *Archive {
	t.Helper()
	a, err := New(t.TempDir(), func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if err := a.lookupDir("requests"); err != nil {
		t.Fatal(err)
	}
	return a
}

// The parallel walk matches the recursive signature on a tree with nested
// splits, with and without a memo, and fills the memo with what it read.
func TestLookupTreeSignatureMatchesRecursiveWalk(t *testing.T) {
	a := newLookupArchive(t)
	entries := map[string]string{}
	for i := 0; i < 3000; i++ {
		entries[fmt.Sprintf("%02x%062x", i%7, i)] = fmt.Sprintf("requests-%d.jsonl", i%3)
	}
	if err := a.mergeRecoveredLookup("requests", "", entries); err != nil {
		t.Fatal(err)
	}
	want, err := a.lookupSignature("requests", "")
	if err != nil || want.Count != uint64(len(entries)) {
		t.Fatalf("recursive signature: %+v %v", want, err)
	}
	if got, err := a.lookupTreeSignature("requests"); err != nil || got != want {
		t.Fatalf("parallel signature without memo: %+v %v", got, err)
	}
	a.startLookupMemo()
	defer a.stopLookupMemo()
	if got, err := a.lookupTreeSignature("requests"); err != nil || got != want {
		t.Fatalf("parallel signature filling the memo: %+v %v", got, err)
	}
	if len(a.lookupMemo.buckets) == 0 {
		t.Fatal("memo was not filled")
	}
	if got, err := a.lookupTreeSignature("requests"); err != nil || got != want {
		t.Fatalf("parallel signature from the memo: %+v %v", got, err)
	}
}

// A misplaced entry or an unreadable leaf fails the walk instead of being skipped.
func TestLookupTreeSignatureRejectsBadLeaves(t *testing.T) {
	a := newLookupArchive(t)
	if err := a.mergeRecoveredLookup("requests", "", map[string]string{strings.Repeat("a", 64): "requests-1.jsonl"}); err != nil {
		t.Fatal(err)
	}
	// Force a split root whose child "b" holds an entry that starts with "a".
	if err := a.writeLookup(lookupBase("requests", "")+".split", map[string]int{"version": 1}, false); err != nil {
		t.Fatal(err)
	}
	if err := a.writeLookup(lookupBase("requests", "b")+".json", map[string]string{strings.Repeat("a", 64): "requests-1.jsonl"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.lookupTreeSignature("requests"); err == nil || !strings.Contains(err.Error(), "misplaced") {
		t.Fatalf("misplaced entry accepted: %v", err)
	}
	leaf := filepath.Join(a.dir, filepath.FromSlash(lookupBase("requests", "c")+".json"))
	if err := os.WriteFile(leaf, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.writeLookup(lookupBase("requests", "b")+".json", map[string]string{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.lookupTreeSignature("requests"); err == nil {
		t.Fatal("invalid leaf accepted")
	}
}

// A lookup write drops only the path it writes from the memo; a failed write
// drops the whole memo, so a modified map is never served again.
func TestLookupWriteForgetsOnlyItsPath(t *testing.T) {
	a := newLookupArchive(t)
	a.startRepairMemo()
	defer a.stopLookupMemo()
	keep, written := lookupBase("requests", "1"), lookupBase("requests", "2")
	a.lookupMemo.buckets[keep] = map[string]string{"k": "requests-1.jsonl"}
	a.lookupMemo.splits[keep] = false
	a.lookupMemo.buckets[written] = map[string]string{"stale": "requests-1.jsonl"}
	a.lookupMemo.splits[written] = false
	if err := a.writeLookup(written+".json", map[string]string{}, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.lookupMemo.buckets[written]; ok {
		t.Fatal("written leaf still memoized")
	}
	if _, ok := a.lookupMemo.splits[written]; ok {
		t.Fatal("written path's split marker still memoized")
	}
	if a.lookupMemo.buckets[keep] == nil {
		t.Fatal("unrelated leaf dropped")
	}
	// A memoized "not split" must not survive writing the split marker.
	if split, err := a.lookupSplit(written); err != nil || split {
		t.Fatalf("before the marker: %v %v", split, err)
	}
	if split, ok := a.lookupMemo.splits[written]; !ok || split {
		t.Fatal("lookupSplit did not memoize the leaf state")
	}
	if err := a.writeLookup(written+".split", map[string]int{"version": 1}, false); err != nil {
		t.Fatal(err)
	}
	if split, err := a.lookupSplit(written); err != nil || !split {
		t.Fatalf("memo still reports no split marker: %v %v", split, err)
	}
	// A directory where the temporary file goes makes the write fail.
	blocker := filepath.Join(a.dir, filepath.FromSlash(lookupBase("requests", "3")+".json.tmp"))
	if err := os.MkdirAll(blocker, 0700); err != nil {
		t.Fatal(err)
	}
	if err := a.writeLookup(lookupBase("requests", "3")+".json", map[string]string{}, false); err == nil {
		t.Fatal("write into a directory succeeded")
	}
	if a.lookupMemo == nil || len(a.lookupMemo.buckets) != 0 || len(a.lookupMemo.splits) != 0 {
		t.Fatalf("failed write kept memo entries: %+v", a.lookupMemo)
	}
}

// A merge into a full memoized leaf modifies that leaf's map, then fails on an
// unreadable child before writing anything. The uncommitted entry must not be
// served from the memo, and it must not reach disk.
func TestFailedOverflowingMergeLeavesNoUncommittedEntry(t *testing.T) {
	a := newLookupArchive(t)
	full := map[string]string{}
	for i := 0; i < lookupBucketEntries; i++ {
		full[fmt.Sprintf("0%063x", i)] = "requests-1.jsonl"
	}
	root := lookupBase("requests", "")
	if err := a.writeLookup(root+".json", full, false); err != nil {
		t.Fatal(err)
	}
	// Every entry lands in child "0", which is unreadable.
	child := filepath.Join(a.dir, filepath.FromSlash(lookupBase("requests", "0")+".json"))
	if err := os.WriteFile(child, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	a.startRepairMemo()
	defer a.stopLookupMemo()
	if bucket, err := a.lookupBucket(root); err != nil || len(bucket) != lookupBucketEntries {
		t.Fatalf("root leaf not memoized: %d %v", len(bucket), err)
	}
	extra := "0" + strings.Repeat("f", 63)
	if err := a.mergeRecoveredLookup("requests", "", map[string]string{extra: "requests-2.jsonl"}); err == nil {
		t.Fatal("merge into an unreadable child succeeded")
	}
	bucket, err := a.lookupBucket(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bucket[extra]; ok {
		t.Fatal("memo serves the uncommitted entry")
	}
	if len(bucket) != lookupBucketEntries {
		t.Fatalf("root leaf has %d entries", len(bucket))
	}
	a.stopLookupMemo()
	onDisk, err := a.readLookupBucket(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := onDisk[extra]; ok {
		t.Fatal("uncommitted entry reached disk")
	}
}

// Outside the startup repair (bulk import), a lookup write still drops the
// whole memo, so new records never keep the decoded lookup in memory.
func TestImportMemoWriteDropsEverything(t *testing.T) {
	a := newLookupArchive(t)
	a.startLookupMemo()
	defer a.stopLookupMemo()
	keep, written := lookupBase("requests", "1"), lookupBase("requests", "2")
	a.lookupMemo.buckets[keep] = map[string]string{"k": "requests-1.jsonl"}
	a.lookupMemo.splits[keep] = false
	if err := a.writeLookup(written+".json", map[string]string{}, false); err != nil {
		t.Fatal(err)
	}
	if a.lookupMemo == nil || a.lookupMemo.pathOnly || len(a.lookupMemo.buckets) != 0 || len(a.lookupMemo.splits) != 0 {
		t.Fatalf("import memo kept entries after a write: %+v", a.lookupMemo)
	}
}
