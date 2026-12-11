package accountpolicyledger

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// A background import holds the archive lock for at most importBatch lines or
// importHold (plus the record in progress), so appends, observations and
// status reads (the deployment readiness probe among them) barely wait.
const (
	importBatch = 256
	importHold  = 100 * time.Millisecond
)

// errHistoryClosed stops a background import when the archive closes.
var errHistoryClosed = errors.New("history closed")

// ImportLegacy never modifies the original rotating files. A content checkpoint
// skips completed imports; synced UUID deduplication makes interruption safe.
func (a *Archive) ImportLegacy(dir string) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.legacyDir = dir
	if a.enabled == nil || !a.enabled() || a.importing {
		return nil
	}
	files, err := openLegacy(dir)
	if err != nil {
		return err
	}
	a.importing = true
	defer func() { a.importing = false }()
	return a.importLegacy(files, true)
}

// StartLegacyImport imports the legacy files in the background, releasing the
// archive lock between batches, so a long import after an upgrade never delays
// startup or readiness. The files are captured (linked) before it returns, so
// call it before the rotating writer starts. done, when set, receives the
// first attempt's result. If collection is disabled now, the import starts
// once it is enabled; a failed attempt is retried in the background.
func (a *Archive) StartLegacyImport(dir string, done func(error)) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.legacyDir = dir
	a.importBackground = true
	start := a.enabled != nil && a.enabled() && !a.importing && !a.importComplete
	if start {
		a.importing = true
	}
	a.mu.Unlock()
	if !start {
		if done != nil {
			done(nil)
		}
		return
	}
	files, err := openLegacy(dir)
	if err != nil {
		a.finishImport(err, done)
		return
	}
	go func() { a.finishImport(a.importLegacy(files, false), done) }()
}

// importRetry spaces background attempts after a failed one.
const importRetry = 5 * time.Minute

// startImportLocked starts a background attempt; the caller holds the lock.
func (a *Archive) startImportLocked() {
	a.importing = true
	dir := a.legacyDir
	go func() {
		files, err := openLegacy(dir)
		if err == nil {
			err = a.importLegacy(files, false)
		}
		a.finishImport(err, nil)
	}()
}

func (a *Archive) finishImport(err error, done func(error)) {
	a.mu.Lock()
	a.importing = false
	if err != nil && !errors.Is(err, errHistoryClosed) {
		// Retried later in the background, never inline under the lock,
		// which would block serving and readiness.
		a.importRetryAt = time.Now().Add(importRetry)
	}
	a.mu.Unlock()
	if errors.Is(err, errHistoryClosed) {
		// Shutdown interrupted it; the next start resumes from the links.
		err = nil
	}
	if done != nil {
		done(err)
	}
}

func (a *Archive) prepare() error {
	if err := a.initialize(); err != nil {
		return err
	}
	if a.legacyDir != "" && !a.importComplete && !a.importing && a.enabled != nil && a.enabled() {
		if a.importBackground {
			// Never inline: records the import has not reached yet only show
			// up a little later.
			if !time.Now().Before(a.importRetryAt) {
				a.startImportLocked()
			}
			return nil
		}
		files, err := openLegacy(a.legacyDir)
		if err != nil {
			return err
		}
		a.importing = true
		defer func() { a.importing = false }()
		return a.importLegacy(files, true)
	}
	return nil
}

type legacyFile struct {
	name string
	// pending is the file's link under the history directory, removed once
	// the file is imported.
	pending string
	f       *os.File
}

// legacyPending holds links to legacy files whose import has not finished.
const legacyPending = "legacy-pending"

var legacyNames = [...]string{"usage.2.jsonl", "usage.1.jsonl", "usage.jsonl"}

// openLegacy links every legacy file into the history directory, then opens
// the links, oldest first. The rotating writer may rename or delete a file
// while it is imported, and the process may stop before the import ends; the
// link keeps its content until the file is imported, at this or a later start.
func openLegacy(dir string) (files []legacyFile, err error) {
	if err = checkDirectory(dir); err != nil {
		return nil, err
	}
	source, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	pendingDir := "history/" + legacyPending
	if _, e := source.Lstat(pendingDir); os.IsNotExist(e) {
		if err = source.MkdirAll(pendingDir, 0700); err != nil {
			return nil, err
		}
		if err = syncDir(source, "history"); err != nil {
			return nil, err
		}
	}
	// A rotation between finding a file and linking it moves or removes it:
	// capture again, so the file is linked under whichever name it now has.
	for attempt := 0; ; attempt++ {
		err = linkLegacy(source, pendingDir)
		if err == nil || !os.IsNotExist(err) || attempt >= 3 {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	pending, err := pendingNames(source, pendingDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			closeLegacy(files)
			files = nil
		}
	}()
	for _, p := range pending {
		f, e := source.Open(pendingDir + "/" + p)
		if e != nil {
			return files, e
		}
		files = append(files, legacyFile{name: p[strings.LastIndex(p, "-")+1:], pending: legacyPending + "/" + p, f: f})
		if st, e := f.Stat(); e != nil || !st.Mode().IsRegular() {
			return files, errors.New("unsafe legacy segment")
		}
	}
	return files, nil
}

// linkLegacy links each legacy file not linked yet into pendingDir.
func linkLegacy(source *os.Root, pendingDir string) error {
	pending, err := pendingNames(source, pendingDir)
	if err != nil {
		return err
	}
	now := time.Now().UnixNano()
	linked := false
	for i, name := range legacyNames {
		info, e := source.Lstat(name)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil || !info.Mode().IsRegular() {
			return errors.New("unsafe legacy segment")
		}
		known := false
		for _, p := range pending {
			if other, e := source.Lstat(pendingDir + "/" + p); e == nil && os.SameFile(info, other) {
				known = true
				break
			}
		}
		if known {
			continue
		}
		if e = source.Link(name, fmt.Sprintf("%s/%020d-%d-%s", pendingDir, now, i, name)); e != nil {
			if linked {
				// Keep what is linked durable before the caller retries.
				_ = syncDir(source, pendingDir)
			}
			return e
		}
		linked = true
	}
	if !linked {
		return nil
	}
	return syncDir(source, pendingDir)
}

func syncDir(source *os.Root, name string) error {
	d, err := source.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// pendingNames lists the pending links in import order: by link time, then
// oldest legacy file first.
func pendingNames(source *os.Root, dir string) ([]string, error) {
	d, err := source.Open(dir)
	if err != nil {
		return nil, err
	}
	entries, err := d.ReadDir(-1)
	if err = errors.Join(err, d.Close()); err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".jsonl") {
			if !e.Type().IsRegular() {
				return nil, errors.New("unsafe legacy segment")
			}
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func closeLegacy(files []legacyFile) {
	for _, l := range files {
		_ = l.f.Close()
	}
}

// importLegacy imports and closes the opened legacy files. With held, the
// caller holds the archive lock throughout; otherwise it is taken for each
// batch only.
func (a *Archive) importLegacy(files []legacyFile, held bool) (err error) {
	defer closeLegacy(files)
	lock, unlock := a.mu.Lock, a.mu.Unlock
	if held {
		lock, unlock = func() {}, func() {}
	}
	lock()
	if a.closed {
		unlock()
		return errHistoryClosed
	}
	if err = a.initialize(); err != nil {
		unlock()
		return err
	}
	memo := a.lookupMemo == nil
	if memo {
		// Lookup writes, including other appenders' between batches, reset
		// the memo, so it stays valid while the lock is released.
		a.startLookupMemo()
	}
	unlock()
	if memo {
		defer func() {
			lock()
			a.stopLookupMemo()
			unlock()
		}()
	}
	for _, l := range files {
		name, f := l.name, l.f
		h := sha256.New()
		_, e := io.Copy(h, f)
		if e != nil {
			return e
		}
		digest := hex.EncodeToString(h.Sum(nil))
		marker := "import-" + digest + ".json"
		lock()
		if a.closed {
			unlock()
			return errHistoryClosed
		}
		_, e = a.root.Lstat(marker)
		if e == nil {
			e = a.root.Remove(l.pending)
			unlock()
			if e != nil {
				return e
			}
			continue
		}
		unlock()
		if _, e = f.Seek(0, io.SeekStart); e != nil {
			return e
		}
		if e = a.importLines(bufio.NewReader(f), name, lock, unlock); e != nil {
			return e
		}
		lock()
		if a.closed {
			unlock()
			return errHistoryClosed
		}
		e = a.saveJSON(marker, map[string]any{"schema_version": 1, "source": name, "digest": digest})
		if e == nil {
			e = a.root.Remove(l.pending)
		}
		unlock()
		if e != nil {
			return e
		}
	}
	lock()
	a.importComplete = true
	unlock()
	return nil
}

// importLines appends the legacy records read from reader. Each hold of the
// lock imports at most importBatch lines and stops after importHold.
func (a *Archive) importLines(reader *bufio.Reader, name string, lock, unlock func()) error {
	for {
		lock()
		if a.closed {
			unlock()
			return errHistoryClosed
		}
		deadline := time.Now().Add(importHold)
		for n := 0; n < importBatch && time.Now().Before(deadline); n++ {
			line, e := reader.ReadBytes('\n')
			if e == io.EOF {
				if len(line) > 0 {
					a.status.UncertainCoverage = append(a.status.UncertainCoverage, CoverageGap{Reason: "incomplete_legacy_tail"})
				}
				unlock()
				return nil
			}
			if e == nil {
				e = a.importLineLocked(line, name)
			}
			if e != nil {
				unlock()
				return e
			}
		}
		unlock()
	}
}

func (a *Archive) importLineLocked(line []byte, name string) error {
	var old struct {
		RequestID, Provider, CredentialID, Model                string
		RequestedAt                                             time.Time
		LatencyMS                                               float64
		Failed                                                  bool
		StatusCode                                              int
		InputTokens, OutputTokens, ReasoningTokens, TotalTokens int64
		CacheReadTokens, CacheWriteTokens                       *int64
	}
	// Legacy names are snake_case; use a raw allowlist to avoid ever carrying
	// unrecognized fields (including credential material) into the archive.
	var v map[string]json.RawMessage
	if json.Unmarshal(line, &v) != nil {
		a.status.Healthy = false
		a.status.UnhealthySegments = append(a.status.UnhealthySegments, "legacy:"+name)
		return nil
	}
	fields := map[string]any{"request_id": &old.RequestID, "provider": &old.Provider, "credential_id": &old.CredentialID, "model": &old.Model, "requested_at": &old.RequestedAt, "latency_ms": &old.LatencyMS, "failed": &old.Failed, "status_code": &old.StatusCode, "input_tokens": &old.InputTokens, "output_tokens": &old.OutputTokens, "reasoning_tokens": &old.ReasoningTokens, "cache_read_tokens": &old.CacheReadTokens, "cache_write_tokens": &old.CacheWriteTokens, "total_tokens": &old.TotalTokens}
	for key, dst := range fields {
		if raw, ok := v[key]; ok {
			_ = json.Unmarshal(raw, dst)
		}
	}
	if old.RequestID == "" {
		a.status.Healthy = false
		return nil
	}
	outcome := "success"
	if old.Failed {
		outcome = "failed"
	}
	detail := usage.Detail{InputTokens: old.InputTokens, OutputTokens: old.OutputTokens, ReasoningTokens: old.ReasoningTokens, TotalTokens: old.TotalTokens}
	if old.CacheReadTokens != nil {
		detail.CacheReadTokens = *old.CacheReadTokens
		detail.Measurements.CacheRead = true
	}
	if old.CacheWriteTokens != nil {
		detail.CacheCreationTokens = *old.CacheWriteTokens
		detail.Measurements.CacheWrite = true
	}
	detail = usage.EnsureTokenBreakdownForProvider(detail, old.Provider, "")
	item := Request{SchemaVersion: 1, RequestID: old.RequestID, Provider: old.Provider, CredentialID: old.CredentialID, RequestedModel: old.Model, RequestedAt: old.RequestedAt.UTC(), DurationMS: old.LatencyMS, Outcome: outcome, StatusCode: old.StatusCode, Tokens: detail.TokenBreakdown, Measurements: detail.Measurements, MeasurementQuality: "incomplete", Legacy: true}
	if e := a.append("requests", item.RequestID, item); e != nil {
		a.writeError()
		return e
	}
	return nil
}
