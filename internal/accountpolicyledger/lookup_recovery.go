package accountpolicyledger

import (
	"crypto/sha256"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

// A commutative checksum lets startup compare complete indexes while retaining
// only one segment index and one bounded lookup leaf, rather than every UUID.
type lookupSignature struct {
	Count uint64
	Hash  [sha256.Size]byte
}

func (s *lookupSignature) add(digest, segment string) {
	h := sha256.Sum256([]byte(digest + "\x00" + segment))
	s.Count++
	for i := range h {
		s.Hash[i] ^= h[i]
	}
}

func (s *lookupSignature) combine(other lookupSignature) {
	s.Count += other.Count
	for i := range s.Hash {
		s.Hash[i] ^= other.Hash[i]
	}
}

// forEachParallel calls fn(0..n-1) on up to GOMAXPROCS goroutines and returns
// when all calls are done. fn must not modify shared Archive state.
func forEachParallel(n int, fn func(int)) {
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < min(runtime.GOMAXPROCS(0), n); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

// lookupLeaves appends the prefix of every leaf under kind/prefix.
func (a *Archive) lookupLeaves(kind, prefix string, leaves *[]string) error {
	split, err := a.lookupSplit(lookupBase(kind, prefix))
	if err != nil {
		return err
	}
	if !split {
		*leaves = append(*leaves, prefix)
		return nil
	}
	if len(prefix) >= sha256.Size*2-1 {
		return errors.New("invalid lookup depth")
	}
	for _, digit := range "0123456789abcdef" {
		if err := a.lookupLeaves(kind, prefix+string(digit), leaves); err != nil {
			return err
		}
	}
	return nil
}

// lookupTreeSignature is lookupSignature(kind, "") with the leaves read and
// hashed in parallel, which dominates startup on a large history. Without a
// memo it keeps no leaf after hashing it, like the recursive walk. With one,
// workers only read the memo and the buckets they read from disk are added to
// it afterwards. After the first bad leaf, the remaining leaves are skipped.
func (a *Archive) lookupTreeSignature(kind string) (lookupSignature, error) {
	var result lookupSignature
	var prefixes []string
	if err := a.lookupLeaves(kind, "", &prefixes); err != nil {
		return result, err
	}
	type leaf struct {
		// read is a bucket read from disk, kept only to fill the memo.
		read map[string]string
		sig  lookupSignature
		err  error
	}
	memo := a.lookupMemo
	leaves := make([]leaf, len(prefixes))
	var failed atomic.Bool
	forEachParallel(len(prefixes), func(i int) {
		if failed.Load() {
			return
		}
		base := lookupBase(kind, prefixes[i])
		l := &leaves[i]
		var bucket map[string]string
		if memo != nil {
			bucket = memo.buckets[base]
		}
		if bucket == nil {
			bucket, l.err = a.readLookupBucket(base)
			if memo != nil {
				l.read = bucket
			}
		}
		for digest, segment := range bucket {
			if l.err != nil {
				break
			}
			if !strings.HasPrefix(digest, prefixes[i]) {
				l.err = errors.New("misplaced lookup entry")
			}
			l.sig.add(digest, segment)
		}
		if l.err != nil {
			failed.Store(true)
		}
	})
	for i, l := range leaves {
		if l.err != nil {
			return lookupSignature{}, l.err
		}
		if l.read != nil {
			memo.buckets[lookupBase(kind, prefixes[i])] = l.read
		}
		result.combine(l.sig)
	}
	return result, nil
}

func (a *Archive) lookupSignature(kind, prefix string) (lookupSignature, error) {
	var result lookupSignature
	base := lookupBase(kind, prefix)
	split, err := a.lookupSplit(base)
	if err != nil {
		return result, err
	}
	if split {
		if len(prefix) >= sha256.Size*2-1 {
			return result, errors.New("invalid lookup depth")
		}
		for _, digit := range "0123456789abcdef" {
			child, err := a.lookupSignature(kind, prefix+string(digit))
			if err != nil {
				return result, err
			}
			result.combine(child)
		}
		return result, nil
	}
	bucket, err := a.lookupBucket(base)
	if err != nil {
		return result, err
	}
	for digest, segment := range bucket {
		if !strings.HasPrefix(digest, prefix) {
			return result, errors.New("misplaced lookup entry")
		}
		result.add(digest, segment)
	}
	return result, nil
}

// repairLookup adds entries missing from an otherwise valid lookup. That is the
// normal state after an abrupt stop between a segment append and its lookup
// write, or after an interrupted rebuild, and it avoids rewriting the whole
// tree for a handful of records. It also drops entries that name the newest
// segment but are absent from its index (see pruneTailLookup). The caller
// re-verifies the complete signature and falls back to restoreLookup if
// anything else differs.
func (a *Archive) repairLookup(kind string, names []string) error {
	if err := a.lookupDir(kind); err != nil {
		return err
	}
	if a.lookupMemo == nil {
		a.startLookupMemo()
		defer a.stopLookupMemo()
	}
	pruned := map[string]bool{}
	if len(names) > 0 {
		tail := names[len(names)-1]
		idx, err := a.index(tail)
		if err != nil {
			return err
		}
		known := make(map[string]bool, len(idx.IDs))
		for id := range idx.IDs {
			known[lookupDigest(id)] = true
		}
		if err := a.pruneTailLookup(kind, "", tail, known, pruned); err != nil {
			return err
		}
	}
	missing := map[string]string{}
	for _, name := range names {
		idx, err := a.index(name)
		if err != nil {
			return err
		}
		for id := range idx.IDs {
			found, err := a.hasID(kind, id)
			if err != nil {
				return err
			}
			if !found {
				missing[lookupDigest(id)] = name
			}
		}
	}
	for digest := range pruned {
		if _, ok := missing[digest]; ok {
			// The record exists in an older segment: the entry was assigned to
			// the wrong segment, which only the full rebuild may resolve.
			return errors.New("lookup entry assigned to the wrong segment")
		}
	}
	return a.mergeRecoveredLookup(kind, "", missing)
}

// pruneTailLookup removes entries that name the newest segment but are absent
// from its index. A copy of a live writer takes the raw segments before the
// lookup tree, so its lookup can already hold records appended after the
// segment was copied; a full rebuild drops exactly those entries. Sealed older
// segments never gain records, so extra entries there (or for unknown
// segments) are left alone and still force the full rebuild.
func (a *Archive) pruneTailLookup(kind, prefix, tail string, known, pruned map[string]bool) error {
	base := lookupBase(kind, prefix)
	split, err := a.lookupSplit(base)
	if err != nil {
		return err
	}
	if split {
		if len(prefix) >= sha256.Size*2-1 {
			return errors.New("invalid lookup depth")
		}
		for _, digit := range "0123456789abcdef" {
			if err := a.pruneTailLookup(kind, prefix+string(digit), tail, known, pruned); err != nil {
				return err
			}
		}
		return nil
	}
	bucket, err := a.lookupBucket(base)
	if err != nil {
		return err
	}
	changed := false
	for digest, segment := range bucket {
		if segment == tail && !known[digest] {
			delete(bucket, digest)
			pruned[digest] = true
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return a.writeLookup(base+".json", bucket, false)
}

func (a *Archive) restoreLookup(kind string, names []string) error {
	// Validate the namespace before deleting derived metadata. RemoveAll stays
	// confined to the archive root and never alters authoritative raw segments.
	if err := a.lookupDir(kind); err != nil {
		return err
	}
	a.resetLookupMemo()
	if err := a.root.RemoveAll("lookup/" + kind); err != nil {
		return err
	}
	if err := a.lookupDir(kind); err != nil {
		return err
	}
	for _, name := range names {
		idx, err := a.index(name)
		if err != nil {
			return err
		}
		entries := make(map[string]string, len(idx.IDs))
		for id := range idx.IDs {
			entries[lookupDigest(id)] = name
		}
		if err := a.mergeRecoveredLookup(kind, "", entries); err != nil {
			return err
		}
	}
	return nil
}

// Recovery batches one segment at a time, keeping memory bounded by the segment
// size instead of total history. Each affected leaf is written once per batch.
// Only this disposable rebuild skips individual fsyncs: raw segments and normal
// appends retain their durability. Startup checks the entire lookup against the
// segment indexes before using it, so interrupted rebuilds are rebuilt again.
func (a *Archive) mergeRecoveredLookup(kind, prefix string, entries map[string]string) error {
	if len(entries) == 0 {
		return nil
	}
	base := lookupBase(kind, prefix)
	split, err := a.lookupSplit(base)
	if err != nil {
		return err
	}
	if !split {
		bucket, err := a.lookupBucket(base)
		if err != nil {
			return err
		}
		// The map is modified below; an overflowing leaf is never written back.
		a.forgetLookup(base)
		for digest, segment := range entries {
			if _, exists := bucket[digest]; !exists {
				bucket[digest] = segment
			}
		}
		if len(bucket) <= lookupBucketEntries {
			return a.writeLookup(base+".json", bucket, false)
		}
		entries = bucket
	}
	if len(prefix) >= sha256.Size*2-1 {
		return errors.New("lookup hash collision")
	}
	children := map[string]map[string]string{}
	for digest, segment := range entries {
		child := digest[:len(prefix)+1]
		if children[child] == nil {
			children[child] = map[string]string{}
		}
		children[child][digest] = segment
	}
	for child, items := range children {
		if err := a.mergeRecoveredLookup(kind, child, items); err != nil {
			return err
		}
	}
	if !split {
		return a.writeLookup(base+".split", map[string]int{"version": 1}, false)
	}
	return nil
}
