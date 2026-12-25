// Package accountpolicybindings persists verified conversation ownership, not
// prompts, response bodies, credentials, or routing recommendations.
package accountpolicybindings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"unicode/utf8"
)

const maxFileBytes = 64 << 20
const maxRecords = 65536
const stateName = "conversation-bindings.json"

var ErrUnavailable = errors.New("conversation ownership state unavailable")
var ErrConflict = errors.New("conversation ownership changed")

type Key struct {
	CallerHash  string `json:"caller_hash"`
	Provider    string `json:"provider"`
	SessionHash string `json:"session_hash"`
	Model       string `json:"model"`
}

type Owner struct {
	CredentialID string `json:"credential_id"`
	AccountID    string `json:"account_id"`
	WorkspaceID  string `json:"workspace_id"`
}

type record struct {
	Key         Key       `json:"key"`
	Owner       Owner     `json:"owner"`
	CompletedAt time.Time `json:"completed_at"`
}

type diskState struct {
	Version int      `json:"version"`
	Records []record `json:"records"`
}

// snapshot is one validated file version. items is never modified. file stays
// open so the kernel cannot give its inode number to a replacement file.
type snapshot struct {
	items map[string]record
	stamp fileStamp
	file  *os.File
}

// Store lock order: putMu, the cross-process file lock, loadMu, snapMu.
type Store struct {
	dir    string
	putMu  sync.Mutex   // one Put at a time
	loadMu sync.Mutex   // one reload or replacement at a time
	snapMu sync.RWMutex // guards snap
	snap   *snapshot

	pendMu  sync.Mutex // guards pending; never held while waiting
	pending map[*pendingPut]struct{}
}

// pendingPut is a Put that has started and not yet returned.
type pendingPut struct {
	key  Key
	done chan struct{}
}

// New is lazy to preserve disabled-policy startup and avoids a second lifecycle
// lock owner. Every access compares the file on disk with the snapshot in memory
// and reloads it after any change; updates do so under the cross-process lock.
func New(dir string) *Store { return &Store{dir: dir} }

func hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func NewKey(caller, provider, session, model string) Key {
	if caller == "" || provider == "" || session == "" || model == "" {
		return Key{}
	}
	return Key{hash(caller), provider, hash(session), model}
}

func (k Key) valid() bool {
	_, callerErr := hex.DecodeString(k.CallerHash)
	_, sessionErr := hex.DecodeString(k.SessionHash)
	return callerErr == nil && sessionErr == nil && len(k.CallerHash) == 64 && len(k.SessionHash) == 64 && k.Provider != "" && len(k.Provider) <= 128 && k.Model != "" && len(k.Model) <= 1024
}

func (k Key) id() string { data, _ := json.Marshal(k); return hash(string(data)) }
func (o Owner) valid() bool {
	return o.CredentialID != "" && o.AccountID != "" && o.WorkspaceID != "" && len(o.CredentialID) <= 4096 && len(o.AccountID) <= 4096 && len(o.WorkspaceID) <= 4096
}

func (s *Store) open(create bool) (*os.Root, error) {
	if s.dir == "" {
		return nil, ErrUnavailable
	}
	abs, err := filepath.Abs(s.dir)
	if err != nil {
		return nil, ErrUnavailable
	}
	for path := abs; ; path = filepath.Dir(path) {
		info, errStat := os.Lstat(path)
		if errStat != nil && !os.IsNotExist(errStat) || errStat == nil && !info.IsDir() {
			return nil, ErrUnavailable
		}
		if filepath.Dir(path) == path {
			break
		}
	}
	if create {
		if err := os.MkdirAll(abs, 0700); err != nil {
			return nil, ErrUnavailable
		}
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		if !create && os.IsNotExist(err) {
			return nil, nil
		}
		return nil, ErrUnavailable
	}
	return root, nil
}

// openState opens and checks the state file. A missing file is (nil, nil, nil).
func openState(root *os.Root) (*os.File, os.FileInfo, error) {
	f, err := root.OpenFile(stateName, os.O_RDONLY|noFollow, 0)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > maxFileBytes {
		_ = f.Close()
		return nil, nil, ErrUnavailable
	}
	return f, info, nil
}

// setSnapshot installs next, or drops the snapshot when next is nil.
func (s *Store) setSnapshot(next *snapshot) {
	s.snapMu.Lock()
	previous := s.snap
	s.snap = next
	s.snapMu.Unlock()
	if previous != nil {
		_ = previous.file.Close()
	}
}

// cached returns the snapshot's records if the file on disk is still the same
// version. The read lock keeps snapshot.file open during the comparison.
func (s *Store) cached(root *os.Root) (map[string]record, bool) {
	s.snapMu.RLock()
	defer s.snapMu.RUnlock()
	if s.snap == nil {
		return nil, false
	}
	f, info, err := openState(root)
	if err != nil || f == nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	stamp, ok := stampOf(info)
	if !ok || stamp != s.snap.stamp {
		return nil, false
	}
	return s.snap.items, true
}

// load returns the current records. Callers must not modify them.
func (s *Store) load(root *os.Root) (map[string]record, error) {
	if root == nil {
		return nil, nil
	}
	if items, ok := s.cached(root); ok {
		return items, nil
	}
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	// Another caller may have reloaded the file in the meantime.
	if items, ok := s.cached(root); ok {
		return items, nil
	}
	s.setSnapshot(nil)
	f, info, err := openState(root)
	if err != nil || f == nil {
		return nil, err
	}
	items, err := decode(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	// Keep the records only if the file did not change while it was read.
	before, ok := stampOf(info)
	if info, err = f.Stat(); ok && err == nil {
		if after, _ := stampOf(info); after == before {
			s.setSnapshot(&snapshot{items: items, stamp: before, file: f})
			return items, nil
		}
	}
	_ = f.Close()
	return items, nil
}

func decode(f io.Reader) (map[string]record, error) {
	items := map[string]record{}
	var disk diskState
	decoder := json.NewDecoder(io.LimitReader(f, maxFileBytes+1))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&disk) != nil || disk.Version != 1 || len(disk.Records) > maxRecords {
		return nil, ErrUnavailable
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return nil, ErrUnavailable
	}
	for _, item := range disk.Records {
		if !item.Key.valid() || !item.Owner.valid() || item.CompletedAt.IsZero() {
			return nil, ErrUnavailable
		}
		id := item.Key.id()
		if _, duplicate := items[id]; duplicate {
			return nil, ErrUnavailable
		}
		items[id] = item
	}
	return items, nil
}

// begin announces a Put to the lookups of its conversation until end is called.
func (s *Store) begin(key Key) (end func()) {
	put := &pendingPut{key: key, done: make(chan struct{})}
	s.pendMu.Lock()
	defer s.pendMu.Unlock()
	if s.pending == nil {
		s.pending = map[*pendingPut]struct{}{}
	}
	s.pending[put] = struct{}{}
	return func() {
		s.pendMu.Lock()
		delete(s.pending, put)
		s.pendMu.Unlock()
		close(put.done)
	}
}

// settle waits for the matching Puts that have already started. A conversation's
// next turn can arrive while the owner chosen for the previous one is still
// being written; reading the old owner then would refuse that turn.
func (s *Store) settle(match func(Key) bool) {
	var started []*pendingPut
	s.pendMu.Lock()
	for put := range s.pending {
		if match(put.key) {
			started = append(started, put)
		}
	}
	s.pendMu.Unlock()
	for _, put := range started {
		<-put.done
	}
}

// Lookup returns the owner of one conversation, including every Put for it that
// started earlier. Puts for other conversations do not delay it.
func (s *Store) Lookup(key Key) (Owner, bool, error) {
	if !key.valid() {
		return Owner{}, false, ErrUnavailable
	}
	s.settle(func(put Key) bool { return put == key })
	root, err := s.open(false)
	if err != nil {
		return Owner{}, false, err
	}
	if root != nil {
		defer func() { _ = root.Close() }()
	}
	items, err := s.load(root)
	item, found := items[key.id()]
	return item.Owner, found, err
}

// LookupSessionOwner returns the unanimous owner across models for the primary
// and optional parent within one caller and provider. It reads one snapshot.
func (s *Store) LookupSessionOwner(caller, provider, primary, parent string) (Owner, error) {
	if caller == "" || provider == "" || primary == "" {
		return Owner{}, ErrUnavailable
	}
	callerHash, primaryHash := hash(caller), hash(primary)
	var parentHash string
	if parent != "" {
		parentHash = hash(parent)
	}
	matches := func(key Key) bool {
		return key.CallerHash == callerHash && key.Provider == provider && (key.SessionHash == primaryHash || key.SessionHash == parentHash)
	}
	s.settle(matches)
	root, err := s.open(false)
	if err != nil {
		return Owner{}, err
	}
	if root != nil {
		defer func() { _ = root.Close() }()
	}
	items, err := s.load(root)
	if err != nil {
		return Owner{}, err
	}
	var owner Owner
	for _, item := range items {
		if !matches(item.Key) {
			continue
		}
		if owner != (Owner{}) && owner != item.Owner {
			return Owner{}, ErrConflict
		}
		owner = item.Owner
	}
	return owner, nil
}

// Put uses ownership CAS: an obsolete in-flight completion cannot replace a
// newer owner. Never evict established ownership just to admit a new session.
func (s *Store) Put(key Key, owner Owner, expected *Owner) (errPut error) {
	if !key.valid() || !owner.valid() {
		return ErrUnavailable
	}
	defer s.begin(key)()
	s.putMu.Lock()
	defer s.putMu.Unlock()
	root, err := s.open(true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	unlock, err := lock(root)
	if err != nil {
		return err
	}
	defer unlock()
	items, err := s.load(root)
	if err != nil {
		return err
	}
	id := key.id()
	previous, found := items[id]
	if found && previous.Owner != owner && (expected == nil || *expected != previous.Owner) {
		return ErrConflict
	}
	if !found && expected != nil {
		return ErrConflict
	}
	if !found && len(items) >= maxRecords {
		return ErrUnavailable
	}
	// After a failed write the next access reads the file again.
	defer func() {
		if errPut != nil {
			s.loadMu.Lock()
			s.setSnapshot(nil)
			s.loadMu.Unlock()
		}
	}()
	next := record{Key: key, Owner: owner, CompletedAt: time.Now().UTC().Round(0)}
	updated := make(map[string]record, len(items)+1)
	maps.Copy(updated, items)
	updated[id] = next
	items = updated
	keys := make([]string, 0, len(items))
	for id := range items {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	disk := diskState{Version: 1, Records: make([]record, 0, len(keys))}
	for _, id := range keys {
		disk.Records = append(disk.Records, items[id])
	}
	data, err := json.Marshal(disk)
	if err != nil || len(data) > maxFileBytes {
		return ErrUnavailable
	}
	// An unpredictable temporary name plus O_EXCL prevents symlink replacement.
	tmp := ".conversation-bindings-" + hash(time.Now().String())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, 0600)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = root.Remove(tmp) }()
	_, errWrite := f.Write(data)
	errSync := f.Sync()
	written, errStat := f.Stat()
	errClose := f.Close()
	if errors.Join(errWrite, errSync, errStat, errClose) != nil {
		return ErrUnavailable
	}
	if s.replace(root, tmp, written, items, next) != nil {
		return ErrUnavailable
	}
	directory, err := root.Open(".")
	if err != nil {
		return ErrUnavailable
	}
	errSync, errClose = directory.Sync(), directory.Close()
	if errors.Join(errSync, errClose) != nil {
		return ErrUnavailable
	}
	return nil
}

// replace renames tmp over the state file and installs items as its snapshot.
// Holding loadMu keeps lookups from reloading the file in between.
func (s *Store) replace(root *os.Root, tmp string, written os.FileInfo, items map[string]record, next record) error {
	s.loadMu.Lock()
	defer s.loadMu.Unlock()
	if err := root.Rename(tmp, stateName); err != nil {
		return err
	}
	s.setSnapshot(snapshotOf(root, written, items, next))
	return nil
}

// snapshotOf returns nil, so that the next access reloads the file, unless the
// file now in place is the one just written and decodes to exactly items.
func snapshotOf(root *os.Root, written os.FileInfo, items map[string]record, next record) *snapshot {
	// JSON replaces invalid UTF-8, so such a record would read back differently.
	for _, text := range []string{next.Key.Provider, next.Key.Model, next.Owner.CredentialID, next.Owner.AccountID, next.Owner.WorkspaceID} {
		if !utf8.ValidString(text) {
			return nil
		}
	}
	f, info, err := openState(root)
	if err != nil || f == nil {
		return nil
	}
	before, okBefore := stampOf(written)
	stamp, ok := stampOf(info)
	if !okBefore || !ok || !stamp.renamedFrom(before) {
		_ = f.Close()
		return nil
	}
	return &snapshot{items: items, stamp: stamp, file: f}
}
