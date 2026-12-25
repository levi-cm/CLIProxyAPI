package thinking

import (
	"strings"
	"testing"
)

func BenchmarkApplySummaryConfigCodex(b *testing.B) {
	body := []byte(`{"model":"gpt-5.4","input":"` + strings.Repeat("x", 600<<10) + `","reasoning":{"effort":"high","summary":"auto"}}`)
	b.ReportAllocs()
	for b.Loop() {
		applySummaryConfigForProvider(body, "codex", "gpt-5.4", "codex", nil, SummaryConfig{Mode: SummaryEnabled})
	}
}
