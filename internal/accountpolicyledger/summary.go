package accountpolicyledger

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"sort"
	"sync"
	"time"
)

const (
	// summaryBlockBytes is how much of a segment one set of cached totals covers.
	summaryBlockBytes = 1 << 20
	// summaryCacheSegments bounds the cache to the newest segments.
	summaryCacheSegments = 32
)

// summaryBlock holds the daily totals of the complete records between the end
// of the block before it and end. from and to are the earliest and latest
// request times in it. A stored block is never changed.
type summaryBlock struct {
	end      int64
	from, to time.Time
	totals   map[string]Totals
}

// summaryCache keeps the totals of ledger bytes that were already read.
// Segments only ever grow by appended records, so these stay true, and a
// repeated summary decodes only new records and the blocks its time range
// cuts through.
type summaryCache struct {
	mu       sync.Mutex
	segments map[string][]summaryBlock
}

func (c *summaryCache) get(name string) []summaryBlock {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.segments[name]
}

func (c *summaryCache) put(name string, blocks []summaryBlock) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.segments == nil {
		c.segments = map[string][]summaryBlock{}
	}
	c.segments[name] = blocks
	if len(c.segments) > summaryCacheSegments {
		oldest := name
		for other := range c.segments {
			oldest = min(oldest, other)
		}
		delete(c.segments, oldest)
	}
}

func (b *summaryBlock) add(r Request) {
	if len(b.totals) == 0 || r.RequestedAt.Before(b.from) {
		b.from = r.RequestedAt
	}
	if len(b.totals) == 0 || r.RequestedAt.After(b.to) {
		b.to = r.RequestedAt
	}
	addTotal(b.totals, r, "day")
}

// dailySummary returns the unfiltered daily totals of the requests in [q.From, q.To).
func (a *Archive) dailySummary(ctx context.Context, q Query) (map[string]Totals, error) {
	totals := map[string]Totals{}
	if err := validQuery(q); err != nil {
		return nil, err
	}
	if a == nil {
		return nil, errors.New("history unavailable")
	}
	root, segments, _, err := a.requestPositions(q)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return totals, ctx.Err()
	}
	defer func() { _ = root.Close() }()
	for _, segment := range segments {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if err = a.addSegmentSummary(ctx, root, segment, q, totals); err != nil {
			return nil, err
		}
	}
	return totals, nil
}

func (a *Archive) addSegmentSummary(ctx context.Context, root *os.Root, segment segmentPosition, q Query, totals map[string]Totals) error {
	blocks := a.summaries.get(segment.Name)
	if len(blocks) == 0 && !requestSegmentInRange(root, segment, q) {
		return nil
	}
	info, err := root.Lstat(segment.Name)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("unsafe history segment")
	}
	f, err := root.Open(segment.Name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	if blocks, err = extendSummaryBlocks(ctx, f, blocks, segment.Size); err != nil {
		return err
	}
	a.summaries.put(segment.Name, blocks)

	start := int64(0)
	for _, block := range blocks {
		from := start
		start = block.end
		switch {
		case len(block.totals) == 0,
			!q.From.IsZero() && block.to.Before(q.From),
			!q.To.IsZero() && !block.from.Before(q.To):
		case !block.from.Before(q.From) && (q.To.IsZero() || block.to.Before(q.To)):
			mergeTotals(totals, block.totals)
		default:
			_, err = eachRequest(ctx, f, from, block.end, func(_ int64, r Request) {
				if matches(q, r.RequestedAt, "", "", "") {
					addTotal(totals, r, "day")
				}
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// extendSummaryBlocks returns blocks plus what the segment holds behind them up
// to size. The given blocks may be shared and are not modified.
func extendSummaryBlocks(ctx context.Context, f *os.File, blocks []summaryBlock, size int64) ([]summaryBlock, error) {
	start := int64(0)
	if len(blocks) > 0 {
		start = blocks[len(blocks)-1].end
	}
	if start >= size {
		// A concurrent summary may have captured a later end of a growing
		// segment. Its requests began before that summary, so the time range
		// decides about them as it does about every other record.
		return blocks, nil
	}
	blocks = append([]summaryBlock(nil), blocks...)
	current := summaryBlock{totals: map[string]Totals{}}
	first := start
	if n := len(blocks); n > 0 {
		before := int64(0)
		if n > 1 {
			before = blocks[n-2].end
		}
		if start-before < summaryBlockBytes {
			current = blocks[n-1]
			current.totals = maps.Clone(current.totals)
			blocks, first = blocks[:n-1], before
		}
	}
	end, err := eachRequest(ctx, f, start, size, func(offset int64, r Request) {
		current.add(r)
		if offset-first >= summaryBlockBytes {
			current.end, first = offset, offset
			blocks = append(blocks, current)
			current = summaryBlock{totals: map[string]Totals{}}
		}
	})
	if err != nil {
		return nil, err
	}
	if end > first {
		current.end = end
		blocks = append(blocks, current)
	}
	return blocks, nil
}

// eachRequest visits the readable records in [start, end) with the offset
// behind each and returns the offset behind the last complete line.
func eachRequest(ctx context.Context, f *os.File, start, end int64, visit func(offset int64, r Request)) (int64, error) {
	reader := bufio.NewReader(io.NewSectionReader(f, start, end-start))
	for {
		if err := ctx.Err(); err != nil {
			return start, err
		}
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			return start, nil
		}
		if err != nil {
			return start, err
		}
		start += int64(len(line))
		var r Request
		if json.Unmarshal(line, &r) == nil && r.SchemaVersion == SchemaVersion {
			visit(start, r)
		}
	}
}

func mergeTotals(into, from map[string]Totals) {
	for key, t := range from {
		if old, ok := into[key]; ok {
			t.Attempts += old.Attempts
			t.Failed += old.Failed
			t.InputTokens += old.InputTokens
			t.OutputTokens += old.OutputTokens
			t.CacheReadTokens += old.CacheReadTokens
			t.CacheWriteTokens += old.CacheWriteTokens
			t.ReasoningTokens += old.ReasoningTokens
			t.TotalTokens += old.TotalTokens
			t.MeasuredAttempts += old.MeasuredAttempts
			t.MeasuredInput += old.MeasuredInput
			t.MeasuredCache += old.MeasuredCache
			t.setCachedInputPercent()
		}
		into[key] = t
	}
}

func (t *Totals) setCachedInputPercent() {
	if t.MeasuredInput > 0 {
		p := 100 * float64(t.MeasuredCache) / float64(t.MeasuredInput)
		t.CachedInputPercent = &p
	}
}

func sortedTotals(totals map[string]Totals) []Totals {
	out := make([]Totals, 0, len(totals))
	for _, t := range totals {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return totalKey(out[i]) < totalKey(out[j]) })
	return out
}
