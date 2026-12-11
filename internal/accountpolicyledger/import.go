package accountpolicyledger

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"io"
	"os"
	"time"
)

// importBatch is how many legacy lines one hold of the archive lock imports
// during a background import, so appends, observations and status reads (the
// deployment readiness probe among them) wait at most one batch.
const importBatch = 256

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
// startup or readiness. done, when set, receives the result. If collection is
// disabled now, the import runs once it is enabled, as with ImportLegacy.
func (a *Archive) StartLegacyImport(dir string, done func(error)) {
	if a == nil {
		return
	}
	finish := func(err error) {
		a.mu.Lock()
		a.importing = false
		if err != nil && !errors.Is(err, errHistoryClosed) {
			// A failed import is retried at the next start, never inline under
			// the lock, which would block serving and readiness again.
			a.importComplete = true
		}
		a.mu.Unlock()
		if errors.Is(err, errHistoryClosed) {
			// Shutdown interrupted it; the next start resumes from the markers.
			err = nil
		}
		if done != nil {
			done(err)
		}
	}
	a.mu.Lock()
	a.legacyDir = dir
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
	// The files are opened now: a rotation while they are imported then
	// cannot move an unread file under a name already imported.
	files, err := openLegacy(dir)
	if err != nil {
		finish(err)
		return
	}
	go func() { finish(a.importLegacy(files, false)) }()
}

func (a *Archive) prepare() error {
	if err := a.initialize(); err != nil {
		return err
	}
	// A background import is never repeated inline: records it has not
	// reached yet only show up a little later.
	if a.legacyDir != "" && !a.importComplete && !a.importing && a.enabled != nil && a.enabled() {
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
	f    *os.File
}

// openLegacy opens every legacy file at once, oldest first. Open handles keep
// their content across a later rename or deletion by the rotating writer.
func openLegacy(dir string) (files []legacyFile, err error) {
	if err = checkDirectory(dir); err != nil {
		return nil, err
	}
	source, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	defer func() {
		if err != nil {
			closeLegacy(files)
			files = nil
		}
	}()
	for _, name := range []string{"usage.2.jsonl", "usage.1.jsonl", "usage.jsonl"} {
		info, e := source.Lstat(name)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil || !info.Mode().IsRegular() {
			return files, errors.New("unsafe legacy segment")
		}
		f, e := source.Open(name)
		if e != nil {
			return files, e
		}
		files = append(files, legacyFile{name: name, f: f})
		if st, e := f.Stat(); e != nil || !st.Mode().IsRegular() {
			return files, errors.New("unsafe legacy segment")
		}
	}
	return files, nil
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
		unlock()
		if e == nil {
			continue
		}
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

// importLines appends the legacy records read from reader, importBatch lines
// per hold of the lock.
func (a *Archive) importLines(reader *bufio.Reader, name string, lock, unlock func()) error {
	for {
		var lines [][]byte
		tail, eof := false, false
		for len(lines) < importBatch {
			line, e := reader.ReadBytes('\n')
			if e == io.EOF {
				tail, eof = len(line) > 0, true
				break
			}
			if e != nil {
				return e
			}
			lines = append(lines, line)
		}
		lock()
		e := a.importBatchLocked(lines, name, tail)
		unlock()
		if e != nil || eof {
			return e
		}
	}
}

func (a *Archive) importBatchLocked(lines [][]byte, name string, tail bool) error {
	if a.closed {
		return errHistoryClosed
	}
	for _, line := range lines {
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
			continue
		}
		fields := map[string]any{"request_id": &old.RequestID, "provider": &old.Provider, "credential_id": &old.CredentialID, "model": &old.Model, "requested_at": &old.RequestedAt, "latency_ms": &old.LatencyMS, "failed": &old.Failed, "status_code": &old.StatusCode, "input_tokens": &old.InputTokens, "output_tokens": &old.OutputTokens, "reasoning_tokens": &old.ReasoningTokens, "cache_read_tokens": &old.CacheReadTokens, "cache_write_tokens": &old.CacheWriteTokens, "total_tokens": &old.TotalTokens}
		for key, dst := range fields {
			if raw, ok := v[key]; ok {
				_ = json.Unmarshal(raw, dst)
			}
		}
		if old.RequestID == "" {
			a.status.Healthy = false
			continue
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
	}
	if tail {
		a.status.UncertainCoverage = append(a.status.UncertainCoverage, CoverageGap{Reason: "incomplete_legacy_tail"})
	}
	return nil
}
