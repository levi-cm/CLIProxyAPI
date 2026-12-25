//go:build loadtest

package main

import (
	"encoding/base64"
	"fmt"
	"math"
	"math/rand"
	"strconv"

	"google.golang.org/protobuf/encoding/protowire"
)

const hexDigits = "0123456789abcdef"

// corpus writes varied synthetic text: prose, code and command output drawn
// from a Zipf-distributed vocabulary. Nothing comes from a real conversation.
type corpus struct {
	rnd   *rand.Rand
	zipf  *rand.Zipf
	words []string
}

func newCorpus(seed int64) *corpus {
	rnd := rand.New(rand.NewSource(seed))
	syllables := []string{"ta", "ren", "mo", "li", "ver", "con", "str", "ing", "ed", "pa", "qu", "ex", "or", "un", "ble", "sy", "na", "der", "hi", "fo", "gra", "tle", "wi", "ma", "sh", "ou", "ck", "per", "ti", "ä", "ü", "zo"}
	vocab := rand.New(rand.NewSource(7)) // same vocabulary for every agent
	words := make([]string, 6000)
	for i := range words {
		for n := 1 + vocab.Intn(4); n > 0; n-- {
			words[i] += syllables[vocab.Intn(len(syllables))]
		}
	}
	return &corpus{rnd: rnd, zipf: rand.NewZipf(rnd, 1.15, 4, uint64(len(words)-1)), words: words}
}

func (c *corpus) word() string { return c.words[c.zipf.Uint64()] }

func (c *corpus) hex(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = hexDigits[c.rnd.Intn(16)]
	}
	return string(b)
}

func (c *corpus) uuid() string {
	return c.hex(8) + "-" + c.hex(4) + "-4" + c.hex(3) + "-a" + c.hex(3) + "-" + c.hex(12)
}

func (c *corpus) path() string {
	return "/srv/" + c.word() + "/" + c.word() + "_" + c.word() + "/" + c.word() + ".go"
}

func (c *corpus) line(dst []byte) []byte {
	switch c.rnd.Intn(8) {
	case 0:
		dst = append(dst, "\tif err := "+c.word()+"."+c.word()+"(ctx, \""+c.word()+"\"); err != nil {\n\t\treturn fmt.Errorf(\""+c.word()+" %w\", err)\n\t}\n"...)
	case 1:
		dst = append(dst, "func ("+c.word()[:1]+" *"+c.word()+") "+c.word()+"("+c.word()+" map[string]*"+c.word()+") <-chan "+c.word()+" {\n"...)
	case 2:
		dst = append(dst, c.path()+":"+strconv.Itoa(c.rnd.Intn(3000))+": "+c.word()+" "+c.word()+" => {\""+c.word()+"\": "+strconv.Itoa(c.rnd.Intn(1e6))+"}\n"...)
	case 3:
		dst = append(dst, "2026-12-"+strconv.Itoa(10+c.rnd.Intn(20))+"T"+c.hex(2)+" ["+c.hex(8)+"] "+c.word()+"="+strconv.FormatFloat(c.rnd.Float64()*1000, 'f', 3, 64)+" "+c.word()+"\n"...)
	default:
		for n := 6 + c.rnd.Intn(16); n > 0; n-- {
			dst = append(append(dst, c.word()...), ' ')
		}
		dst = append(dst, ".\n"...)
	}
	return dst
}

func (c *corpus) text(n int) string {
	b := make([]byte, 0, n+160)
	for len(b) < n {
		b = c.line(b)
	}
	return string(b)
}

// size draws a long-tailed length with the given mean.
func (c *corpus) size(mean float64) int {
	const sigma = 1.1
	return int(min(mean*12, math.Exp(math.Log(mean)-sigma*sigma/2+sigma*c.rnd.NormFloat64())))
}

func (c *corpus) bytes(n int) []byte {
	b := make([]byte, n)
	c.rnd.Read(b)
	return b
}

// signature builds a thinking signature with the outer shape the router accepts
// as a native Claude one, so thinking blocks are preserved as in production.
func (c *corpus) signature() string {
	varint := func(dst []byte, field protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(dst, field, protowire.VarintType), v)
	}
	raw := func(dst []byte, field protowire.Number, v []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(dst, field, protowire.BytesType), v)
	}
	channel := raw(varint(varint(varint(varint(nil, 1, 18), 2, 2), 3, 2), 7, 1), 8, []byte("thinking"))
	container := raw(raw(raw(raw(raw(nil, 1, channel), 2, c.bytes(12)), 3, c.bytes(12)), 4, c.bytes(48)), 5, c.bytes(500+c.rnd.Intn(2500)))
	return base64.StdEncoding.EncodeToString(varint(raw(varint(nil, 1, 4), 2, container), 3, 1))
}

// quote appends s as a JSON string the way JSON.stringify does.
func quote(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for i := 0; i < len(s); i++ {
		switch b := s[i]; {
		case b == '"' || b == '\\':
			dst = append(dst, '\\', b)
		case b == '\n':
			dst = append(dst, '\\', 'n')
		case b == '\t':
			dst = append(dst, '\\', 't')
		case b < 0x20:
			dst = append(dst, fmt.Sprintf("\\u%04x", b)...)
		default:
			dst = append(dst, b)
		}
	}
	return append(dst, '"')
}
