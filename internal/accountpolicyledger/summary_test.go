package accountpolicyledger

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// exportedSummary is the reference: every matching record decoded and added.
func exportedSummary(t testing.TB, a *Archive, q Query) []Totals {
	t.Helper()
	totals := map[string]Totals{}
	if err := a.Export(q, func(r Request) error { addTotal(totals, r, "day"); return nil }); err != nil {
		t.Fatal(err)
	}
	return sortedTotals(totals)
}

func TestDailySummaryMatchesExportWhileTheArchiveGrows(t *testing.T) {
	a, err := New(t.TempDir(), func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	a.HandleUsage(context.Background(), usage.Record{RequestID: uuid.NewString(), Provider: "claude", AuthID: "live", Model: "m", RequestedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	random := rand.New(rand.NewSource(1))
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := start
	line := func() []byte {
		at = at.Add(time.Duration(random.Intn(120)) * time.Second)
		r := Allowlisted(usage.Record{
			RequestID: uuid.NewString(), Provider: "codex", AuthID: fmt.Sprintf("account-%d", random.Intn(3)),
			Model: fmt.Sprintf("model-%d", random.Intn(3)), RequestedAt: at.Add(-time.Duration(random.Intn(3600)) * time.Second),
			Failed: random.Intn(9) == 0,
			Detail: usage.Detail{InputTokens: int64(random.Intn(1000)), CacheReadTokens: int64(random.Intn(500)), OutputTokens: int64(random.Intn(99)), TotalTokens: int64(random.Intn(2000))},
		})
		data, errMarshal := json.Marshal(r)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		return append(data, '\n')
	}
	// Append to the segment files directly: one synced write per record is slow.
	segment := 1
	for round := range 8 {
		if round%3 == 2 {
			segment++
		}
		var bulk bytes.Buffer
		for range random.Intn(2400) {
			bulk.Write(line())
		}
		bulk.WriteString("{corrupt}\n")
		f, errOpen := os.OpenFile(filepath.Join(a.dir, fmt.Sprintf("requests-%020d.jsonl", segment)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if errOpen != nil {
			t.Fatal(errOpen)
		}
		if _, err = f.Write(bulk.Bytes()); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		span := at.Sub(start)
		queries := []Query{{}, {From: at.Add(-3 * time.Hour), To: at}, {To: start.Add(span / 2)}, {From: at.Add(time.Hour)}}
		for range 2 {
			from := start.Add(time.Duration(random.Int63n(int64(span))))
			queries = append(queries, Query{From: from, To: from.Add(1 + time.Duration(random.Int63n(int64(span))))})
		}
		for _, q := range queries {
			got, errSummary := a.Summary(q, "day")
			if errSummary != nil {
				t.Fatal(errSummary)
			}
			if want := exportedSummary(t, a, q); !reflect.DeepEqual(got, want) {
				t.Fatalf("round %d, %v to %v: %d totals differ from the exported %d", round, q.From, q.To, len(got), len(want))
			}
		}
	}
	blocks := 0
	for _, list := range a.summaries.segments {
		blocks = max(blocks, len(list))
	}
	if len(a.summaries.segments) != segment || blocks < 3 {
		t.Fatalf("test covers %d segments with at most %d blocks", len(a.summaries.segments), blocks)
	}
	var group sync.WaitGroup
	want := exportedSummary(t, a, Query{})
	for range 8 {
		group.Go(func() {
			if got, errSummary := a.Summary(Query{}, "day"); errSummary != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("concurrent summary differs: %v", errSummary)
			}
		})
	}
	group.Wait()
}

func TestDailySummaryRejectsWhatExportRejects(t *testing.T) {
	now := time.Now()
	if _, err := (*Archive)(nil).Summary(Query{}, "day"); err == nil {
		t.Fatal("a nil archive must report unavailable history")
	}
	a, err := New(t.TempDir(), func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	if _, err = a.Summary(Query{From: now, To: now}, "day"); err == nil {
		t.Fatal("an empty range must be rejected")
	}
	if got, errEmpty := a.Summary(Query{}, "day"); errEmpty != nil || len(got) != 0 {
		t.Fatalf("empty archive: %v, %v", got, errEmpty)
	}
}

func TestAllowanceKeepsOnlyTheAskedAccountAndWindow(t *testing.T) {
	a, err := New(t.TempDir(), func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	at := time.Now().UTC().Add(-time.Hour)
	for i, id := range []string{`a<&>"é`, "b", `a<&>"é`, `a<&>"é`} {
		seconds := int64(604800)
		if i == 2 {
			seconds = 18000
		}
		if err = a.Observe(Observation{CredentialID: id, Provider: "codex", DurationSeconds: seconds, ObservedAt: at.Add(time.Duration(i) * time.Minute), ResetAt: at.Add(48 * time.Hour), UsedPercent: float64(i), RemainingPercent: float64(100 - i)}); err != nil {
			t.Fatal(err)
		}
	}
	var seen []float64
	q := Query{CredentialID: `a<&>"é`, From: at.Add(-time.Hour), To: at.Add(time.Hour)}
	if err = a.Allowance(q, 604800, func(o Observation) error { seen = append(seen, o.UsedPercent); return nil }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(seen, []float64{0, 3}) {
		t.Fatalf("observations %v", seen)
	}
}

// benchArchive holds about 48 MiB of requests over two days and four
// quota segments of 8 MiB, the newest over the same days, for four accounts.
func benchArchive(b *testing.B) (*Archive, time.Time) {
	b.Helper()
	dir := b.TempDir()
	history := filepath.Join(dir, "history")
	if err := os.Mkdir(history, 0o700); err != nil {
		b.Fatal(err)
	}
	end := time.Now().UTC()
	write := func(kind string, segments, size int, next func(done float64) any) {
		for segment := range segments {
			var data bytes.Buffer
			for data.Len() < size {
				line, _ := json.Marshal(next((float64(segment) + float64(data.Len())/float64(size)) / float64(segments)))
				data.Write(line)
				data.WriteByte('\n')
			}
			if err := os.WriteFile(filepath.Join(history, fmt.Sprintf("%s-%020d.jsonl", kind, segment+1)), data.Bytes(), 0o600); err != nil {
				b.Fatal(err)
			}
		}
	}
	at := func(done float64) time.Time { return end.Add(-time.Duration((1 - done) * float64(48*time.Hour))) }
	n := 0
	write("requests", 3, 16<<20, func(done float64) any {
		n++
		return Allowlisted(usage.Record{RequestID: uuid.NewString(), Provider: "codex", AuthID: fmt.Sprintf("account-%d", n%6), Model: fmt.Sprintf("model-%d", n%4), RequestedAt: at(done), Detail: usage.Detail{InputTokens: 100, CacheReadTokens: 50, TotalTokens: 100}})
	})
	write("quota", 4, 8<<20, func(done float64) any {
		n++
		done = 4*done - 3
		return Observation{SchemaVersion: 1, ID: uuid.NewString(), CredentialID: fmt.Sprintf("account-%d", n%4), IdentityRef: uuid.NewString(), Provider: "codex", Scope: "account", DurationSeconds: 604800, ObservedAt: at(done), UsedPercent: 10, RemainingPercent: 90, ResetAt: end, Event: "observed"}
	})
	a, err := New(dir, func() bool { return true })
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = a.Close() })
	return a, end
}

// BenchmarkSamplerQueries runs what the subagent sampler reads every five
// minutes: two daily summaries and the weekly allowance of four accounts.
func BenchmarkSamplerQueries(b *testing.B) {
	a, end := benchArchive(b)
	b.ReportAllocs()
	for b.Loop() {
		for _, span := range []time.Duration{24 * time.Hour, 3 * time.Hour} {
			if _, err := a.Summary(Query{From: end.Add(-span), To: end}, "day"); err != nil {
				b.Fatal(err)
			}
		}
		for account := range 4 {
			q := Query{CredentialID: fmt.Sprintf("account-%d", account), From: end.Add(-24 * time.Hour), To: end}
			if err := a.Allowance(q, 604800, func(Observation) error { return nil }); err != nil {
				b.Fatal(err)
			}
		}
	}
}
