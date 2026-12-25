package logging

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
)

const (
	// maxBufferedPartBytes bounds the bytes AppendBytes copies into memory before
	// they are written to the part file. A typical response fits, so most requests
	// need no part file at all.
	maxBufferedPartBytes = 64 << 10
	// maxSharedPartBytes bounds the caller-owned bytes AppendShared keeps alive.
	maxSharedPartBytes = 8 << 20
)

// FileBodySource stores large log sections as ordered parts. Small appended
// sections stay in memory; larger ones are written to temp files.
type FileBodySource struct {
	mu      sync.Mutex
	baseDir string
	prefix  string
	dir     string // created with the first part file
	parts   []bodyPart
	cleaned bool
}

// bodyPart is the content of its file, if any, followed by the bytes in memory.
type bodyPart struct {
	path        string
	segments    [][]byte
	tailOwned   bool // the last segment was allocated here and may grow
	copiedBytes int
	sharedBytes int
	retrySpill  int   // after a failed spill: buffered bytes at which to try again
	fileBytes   int64 // set by snapshot: bytes of the file to read, -1 for all
}

// NewFileBodySourceInDir creates a source that keeps its part files under baseDir.
func NewFileBodySourceInDir(baseDir string, prefix string) (*FileBodySource, error) {
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return nil, fmt.Errorf("base directory is required")
	}
	return &FileBodySource{baseDir: baseDir, prefix: sanitizeTempPrefix(prefix)}, nil
}

func sanitizeTempPrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "log"
	}
	var builder strings.Builder
	for _, r := range prefix {
		switch {
		case r >= 'a' && r <= 'z':
			builder.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			builder.WriteRune(r)
		case r >= '0' && r <= '9':
			builder.WriteRune(r)
		case r == '-' || r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteByte('-')
		}
	}
	out := strings.Trim(builder.String(), "-_")
	if out == "" {
		return "log"
	}
	return out
}

// CreatePart creates one ordered detail log part.
func (s *FileBodySource) CreatePart(prefix string) (*os.File, error) {
	if s == nil {
		return nil, fmt.Errorf("file body source is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return nil, fmt.Errorf("file body source has been cleaned")
	}
	file, errCreate := s.createPartFileLocked(prefix)
	if errCreate != nil {
		return nil, errCreate
	}
	s.parts = append(s.parts, bodyPart{path: file.Name()})
	return file, nil
}

func (s *FileBodySource) ensureDirLocked() error {
	if s.dir != "" {
		return os.MkdirAll(s.dir, 0755)
	}
	if errMkdir := os.MkdirAll(s.baseDir, 0755); errMkdir != nil {
		return errMkdir
	}
	dir, errCreate := os.MkdirTemp(s.baseDir, "request-log-parts-"+s.prefix+"-*")
	if errCreate != nil {
		return errCreate
	}
	s.dir = dir
	return nil
}

func (s *FileBodySource) createPartFileLocked(prefix string) (*os.File, error) {
	if errDir := s.ensureDirLocked(); errDir != nil {
		return nil, errDir
	}
	return os.CreateTemp(s.dir, sanitizeTempPrefix(prefix)+"-*.tmp")
}

// AppendPart appends one complete ordered part to the source.
func (s *FileBodySource) AppendPart(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	file, errCreate := s.CreatePart("part")
	if errCreate != nil {
		return errCreate
	}
	writeErr := writeLogPart(file, data, false)
	if errClose := file.Close(); errClose != nil {
		if writeErr == nil {
			writeErr = errClose
		}
	}
	return writeErr
}

// AppendBytes appends a copy of raw bytes to a single ordered part.
func (s *FileBodySource) AppendBytes(data []byte) error {
	return s.appendBytes(data, false)
}

// AppendShared appends raw bytes to a single ordered part without copying them.
// The caller must not modify data afterwards.
func (s *FileBodySource) AppendShared(data []byte) error {
	return s.appendBytes(data, true)
}

func (s *FileBodySource) appendBytes(data []byte, shared bool) error {
	if s == nil {
		return fmt.Errorf("file body source is nil")
	}
	if len(data) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return fmt.Errorf("file body source has been cleaned")
	}
	if len(s.parts) == 0 {
		s.parts = append(s.parts, bodyPart{})
	}
	part := &s.parts[len(s.parts)-1]
	switch last := len(part.segments) - 1; {
	case shared:
		part.segments = append(part.segments, data)
		part.sharedBytes += len(data)
	case part.tailOwned:
		part.segments[last] = append(part.segments[last], data...)
		part.copiedBytes += len(data)
	default:
		part.segments = append(part.segments, bytes.Clone(data))
		part.copiedBytes += len(data)
	}
	part.tailOwned = !shared
	if (part.copiedBytes > maxBufferedPartBytes || part.sharedBytes > maxSharedPartBytes) && part.copiedBytes+part.sharedBytes >= part.retrySpill {
		if errSpill := s.spillLocked(part); errSpill != nil {
			// The bytes stay in memory, so the log remains complete.
			part.retrySpill = 2 * (part.copiedBytes + part.sharedBytes)
			log.WithError(errSpill).Warn("failed to write log part file, keeping the part in memory")
		}
	}
	return nil
}

// spillLocked moves the buffered bytes of part to its file.
func (s *FileBodySource) spillLocked(part *bodyPart) error {
	var file *os.File
	var errOpen error
	if part.path == "" {
		file, errOpen = s.createPartFileLocked("part")
	} else if errOpen = s.ensureDirLocked(); errOpen == nil {
		file, errOpen = os.OpenFile(part.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	}
	if errOpen != nil {
		return errOpen
	}
	part.path = file.Name()
	info, errWrite := file.Stat()
	if errWrite == nil {
		for _, segment := range part.segments {
			if _, errWrite = file.Write(segment); errWrite != nil {
				// Drop a partial copy: all segments are still in memory.
				if errTruncate := file.Truncate(info.Size()); errTruncate != nil {
					log.WithError(errTruncate).Warn("failed to truncate log part file")
				}
				break
			}
		}
	}
	if errClose := file.Close(); errClose != nil && errWrite == nil {
		log.WithError(errClose).Warn("failed to close log part file")
	}
	if errWrite != nil {
		return errWrite
	}
	part.segments = nil
	part.tailOwned = false
	part.copiedBytes = 0
	part.sharedBytes = 0
	part.retrySpill = 0
	return nil
}

// HasPayload reports whether any detail parts were recorded.
func (s *FileBodySource) HasPayload() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.parts) > 0 && !s.cleaned
}

// Paths returns the ordered paths of the parts that have a file.
func (s *FileBodySource) Paths() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pathsLocked()
}

func (s *FileBodySource) pathsLocked() []string {
	out := make([]string, 0, len(s.parts))
	for _, part := range s.parts {
		if part.path != "" {
			out = append(out, part.path)
		}
	}
	return out
}

// snapshot copies the part list. Segments only ever grow past their current
// length, so the copied slices stay valid while more bytes are appended. They may
// be moved to the file later, so the file is then read only up to its size now.
func (s *FileBodySource) snapshot() []bodyPart {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]bodyPart, len(s.parts))
	copy(out, s.parts)
	for i := range out {
		out[i].segments = append([][]byte(nil), out[i].segments...)
		out[i].fileBytes = -1
		if out[i].path != "" && len(out[i].segments) > 0 {
			if info, errStat := os.Stat(out[i].path); errStat == nil {
				out[i].fileBytes = info.Size()
			}
		}
	}
	return out
}

// WriteTo merges all ordered parts into w.
func (s *FileBodySource) WriteTo(w io.Writer) (int64, error) {
	if s == nil || w == nil {
		return 0, nil
	}
	var totalWritten int64
	wrote := false
	for _, part := range s.snapshot() {
		var file *os.File
		if part.path != "" {
			var errOpen error
			file, errOpen = os.Open(part.path)
			if errOpen != nil && !os.IsNotExist(errOpen) {
				return totalWritten, errOpen
			}
			if errOpen != nil {
				file = nil
			}
		}
		if file == nil && len(part.segments) == 0 {
			continue
		}
		written, errWrite := part.writeTo(w, file, wrote)
		totalWritten += written
		if file != nil {
			if errClose := file.Close(); errClose != nil {
				log.WithError(errClose).Warn("failed to close log part file")
				if errWrite == nil {
					errWrite = errClose
				}
			}
		}
		if errWrite != nil {
			return totalWritten, errWrite
		}
		wrote = true
	}
	return totalWritten, nil
}

// fileReader limits file to the bytes that belong to the snapshot.
func (p bodyPart) fileReader(file *os.File) io.Reader {
	if p.fileBytes < 0 {
		return file
	}
	return io.LimitReader(file, p.fileBytes)
}

func (p bodyPart) writeTo(w io.Writer, file *os.File, prependNewline bool) (int64, error) {
	var totalWritten int64
	if prependNewline {
		n, errWrite := io.WriteString(w, "\n")
		totalWritten += int64(n)
		if errWrite != nil {
			return totalWritten, errWrite
		}
	}
	if file != nil {
		n, errCopy := io.Copy(w, p.fileReader(file))
		totalWritten += n
		if errCopy != nil {
			return totalWritten, errCopy
		}
	}
	for _, segment := range p.segments {
		n, errWrite := w.Write(segment)
		totalWritten += int64(n)
		if errWrite != nil {
			return totalWritten, errWrite
		}
	}
	return totalWritten, nil
}

type bodySourceReader struct {
	io.Reader
	files []*os.File
}

func (r *bodySourceReader) Close() error {
	var firstErr error
	for _, file := range r.files {
		if errClose := file.Close(); errClose != nil && firstErr == nil {
			firstErr = errClose
		}
	}
	return firstErr
}

// open returns a reader over everything appended with AppendBytes.
func (s *FileBodySource) open() (io.ReadCloser, error) {
	result := &bodySourceReader{}
	var readers []io.Reader
	for _, part := range s.snapshot() {
		if part.path != "" {
			file, errOpen := os.Open(part.path)
			if errOpen != nil {
				_ = result.Close()
				return nil, errOpen
			}
			result.files = append(result.files, file)
			readers = append(readers, part.fileReader(file))
		}
		for _, segment := range part.segments {
			readers = append(readers, bytes.NewReader(segment))
		}
	}
	result.Reader = io.MultiReader(readers...)
	return result, nil
}

// Bytes merges all ordered parts into memory.
func (s *FileBodySource) Bytes() ([]byte, error) {
	var buf bytes.Buffer
	if _, errWrite := s.WriteTo(&buf); errWrite != nil {
		return nil, errWrite
	}
	return buf.Bytes(), nil
}

// Cleanup removes all temp detail parts and their directory.
func (s *FileBodySource) Cleanup() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.cleaned {
		s.mu.Unlock()
		return nil
	}
	paths := s.pathsLocked()
	dir := s.dir
	s.parts = nil
	s.cleaned = true
	s.mu.Unlock()

	var firstErr error
	for _, path := range paths {
		if errRemove := os.Remove(path); errRemove != nil && !os.IsNotExist(errRemove) && firstErr == nil {
			firstErr = errRemove
		}
	}
	if dir != "" {
		if errRemove := os.RemoveAll(dir); errRemove != nil && firstErr == nil {
			firstErr = errRemove
		}
	}
	return firstErr
}

func cleanupFileBodySources(sources ...*FileBodySource) {
	for _, source := range sources {
		if source == nil {
			continue
		}
		if errCleanup := source.Cleanup(); errCleanup != nil {
			log.WithError(errCleanup).Warn("failed to clean up log part files")
		}
	}
}
