//go:build loadtest

package main

import (
	"bytes"
	"io"
	"testing"

	"github.com/klauspost/compress/gzip"
)

// Logged Claude requests shrink to 38.6% on average with the router's gzip
// level. Bodies that shrink more would flatter the runs with -compress.
func TestBodiesCompressLikeRealOnes(t *testing.T) {
	plain, packed := 0, 0
	for i := range 24 {
		req, _, size := newAgent(i, bodyQuantile(i, 24, 0.57)).request(t.Context(), "http://load.invalid")
		var out bytes.Buffer
		zw, err := gzip.NewWriterLevel(&out, 6)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.Copy(zw, req.Body); err != nil {
			t.Fatal(err)
		}
		if err = zw.Close(); err != nil {
			t.Fatal(err)
		}
		plain, packed = plain+size, packed+out.Len()
	}
	ratio := float64(packed) / float64(plain)
	t.Logf("compressed size: %.1f%%", 100*ratio)
	if ratio < 0.36 || ratio > 0.5 {
		t.Fatalf("compressed size is %.1f%% of the plain size, want 36-50%%", 100*ratio)
	}
}
