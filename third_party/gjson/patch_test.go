package gjson

import (
	"encoding/binary"
	"math/rand"
	"strconv"
	"strings"
	"testing"
)

// The original functions below are verbatim copies from gjson v1.18.0. The
// patched versions must return exactly the same for every input, also for
// truncated and malformed JSON.

func originalSquash(json string) string {
	// expects that the lead character is a '[' or '{' or '(' or '"'
	// squash the value, ignoring all nested arrays and objects.
	var i, depth int
	if json[0] != '"' {
		i, depth = 1, 1
	}
	for ; i < len(json); i++ {
		if json[i] >= '"' && json[i] <= '}' {
			switch json[i] {
			case '"':
				i++
				s2 := i
				for ; i < len(json); i++ {
					if json[i] > '\\' {
						continue
					}
					if json[i] == '"' {
						// look for an escaped slash
						if json[i-1] == '\\' {
							n := 0
							for j := i - 2; j > s2-1; j-- {
								if json[j] != '\\' {
									break
								}
								n++
							}
							if n%2 == 0 {
								continue
							}
						}
						break
					}
				}
				if depth == 0 {
					if i >= len(json) {
						return json
					}
					return json[:i+1]
				}
			case '{', '[', '(':
				depth++
			case '}', ']', ')':
				depth--
				if depth == 0 {
					return json[:i+1]
				}
			}
		}
	}
	return json
}

func originalTostr(json string) (raw string, str string) {
	// expects that the lead character is a '"'
	for i := 1; i < len(json); i++ {
		if json[i] > '\\' {
			continue
		}
		if json[i] == '"' {
			return json[:i+1], json[1:i]
		}
		if json[i] == '\\' {
			i++
			for ; i < len(json); i++ {
				if json[i] > '\\' {
					continue
				}
				if json[i] == '"' {
					// look for an escaped slash
					if json[i-1] == '\\' {
						n := 0
						for j := i - 2; j > 0; j-- {
							if json[j] != '\\' {
								break
							}
							n++
						}
						if n%2 == 0 {
							continue
						}
					}
					return json[:i+1], unescape(json[1:i])
				}
			}
			var ret string
			if i+1 < len(json) {
				ret = json[:i+1]
			} else {
				ret = json[:i]
			}
			return ret, unescape(json[1:i])
		}
	}
	return json, json[1:]
}

func originalParseString(json string, i int) (int, string, bool, bool) {
	var s = i
	for ; i < len(json); i++ {
		if json[i] > '\\' {
			continue
		}
		if json[i] == '"' {
			return i + 1, json[s-1 : i+1], false, true
		}
		if json[i] == '\\' {
			i++
			for ; i < len(json); i++ {
				if json[i] > '\\' {
					continue
				}
				if json[i] == '"' {
					// look for an escaped slash
					if json[i-1] == '\\' {
						n := 0
						for j := i - 2; j > 0; j-- {
							if json[j] != '\\' {
								break
							}
							n++
						}
						if n%2 == 0 {
							continue
						}
					}
					return i + 1, json[s-1 : i+1], true, true
				}
			}
			break
		}
	}
	return i, json[s-1:], false, false
}

func originalParseSquash(json string, i int) (int, string) {
	// expects that the lead character is a '[' or '{' or '('
	// squash the value, ignoring all nested arrays and objects.
	// the first '[' or '{' or '(' has already been read
	s := i
	i++
	depth := 1
	var c byte
	for i < len(json) {
		for i < len(json)-8 {
			jslice := json[i : i+8]
			c = vchars[jslice[0]]
			if c != 0 {
				i += 0
				goto token
			}
			c = vchars[jslice[1]]
			if c != 0 {
				i += 1
				goto token
			}
			c = vchars[jslice[2]]
			if c != 0 {
				i += 2
				goto token
			}
			c = vchars[jslice[3]]
			if c != 0 {
				i += 3
				goto token
			}
			c = vchars[jslice[4]]
			if c != 0 {
				i += 4
				goto token
			}
			c = vchars[jslice[5]]
			if c != 0 {
				i += 5
				goto token
			}
			c = vchars[jslice[6]]
			if c != 0 {
				i += 6
				goto token
			}
			c = vchars[jslice[7]]
			if c != 0 {
				i += 7
				goto token
			}
			i += 8
		}
		c = vchars[json[i]]
		if c == 0 {
			i++
			continue
		}
	token:
		if c == 2 {
			// '"' string
			i++
			s2 := i
		nextquote:
			for i < len(json)-8 {
				jslice := json[i : i+8]
				if jslice[0] == '"' {
					i += 0
					goto strchkesc
				}
				if jslice[1] == '"' {
					i += 1
					goto strchkesc
				}
				if jslice[2] == '"' {
					i += 2
					goto strchkesc
				}
				if jslice[3] == '"' {
					i += 3
					goto strchkesc
				}
				if jslice[4] == '"' {
					i += 4
					goto strchkesc
				}
				if jslice[5] == '"' {
					i += 5
					goto strchkesc
				}
				if jslice[6] == '"' {
					i += 6
					goto strchkesc
				}
				if jslice[7] == '"' {
					i += 7
					goto strchkesc
				}
				i += 8
			}
			goto strchkstd
		strchkesc:
			if json[i-1] != '\\' {
				i++
				continue
			}
		strchkstd:
			for i < len(json) {
				if json[i] > '\\' || json[i] != '"' {
					i++
					continue
				}
				// look for an escaped slash
				if json[i-1] == '\\' {
					n := 0
					for j := i - 2; j > s2-1; j-- {
						if json[j] != '\\' {
							break
						}
						n++
					}
					if n%2 == 0 {
						i++
						goto nextquote
					}
				}
				break
			}
		} else {
			// '{', '[', '(', '}', ']', ')'
			// open close tokens
			depth += int(c) - 2
			if depth == 0 {
				i++
				return i, json[s:i]
			}
		}
		i++
	}
	return i, json[s:]
}

func originalValidstring(data []byte, i int) (outi int, ok bool) {
	for ; i < len(data); i++ {
		if data[i] < ' ' {
			return i, false
		} else if data[i] == '\\' {
			i++
			if i == len(data) {
				return i, false
			}
			switch data[i] {
			default:
				return i, false
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				for j := 0; j < 4; j++ {
					i++
					if i >= len(data) {
						return i, false
					}
					if !((data[i] >= '0' && data[i] <= '9') ||
						(data[i] >= 'a' && data[i] <= 'f') ||
						(data[i] >= 'A' && data[i] <= 'F')) {
						return i, false
					}
				}
			}
		} else if data[i] == '"' {
			return i + 1, true
		}
	}
	return i, false
}

func checkSameAsOriginal(t *testing.T, content string) {
	t.Helper()
	i, ok := validstring([]byte(content), 0)
	if wantI, wantOK := originalValidstring([]byte(content), 0); i != wantI || ok != wantOK {
		t.Fatalf("validstring(%q) = %d %v, want %d %v", content, i, ok, wantI, wantOK)
	}
	for _, lead := range []string{`"`, "{", "[", "("} {
		json := lead + content
		if got, want := squash(json), originalSquash(json); got != want {
			t.Fatalf("squash(%q) = %q, want %q", json, got, want)
		}
		if lead == `"` {
			raw, str := tostr(json)
			wantRaw, wantStr := originalTostr(json)
			if raw != wantRaw || str != wantStr {
				t.Fatalf("tostr(%q) = %q, %q, want %q, %q", json, raw, str, wantRaw, wantStr)
			}
			for _, prefix := range []string{"", `\`, `{"a":`} {
				i, val, esc, ok := parseString(prefix+json, len(prefix)+1)
				wantI, wantVal, wantEsc, wantOK := originalParseString(prefix+json, len(prefix)+1)
				if i != wantI || val != wantVal || esc != wantEsc || ok != wantOK {
					t.Fatalf("parseString(%q) = %d %q %v %v, want %d %q %v %v", prefix+json, i, val, esc, ok, wantI, wantVal, wantEsc, wantOK)
				}
			}
			continue
		}
		for _, prefix := range []string{"", `"k":`} {
			i, val := parseSquash(prefix+json, len(prefix))
			wantI, wantVal := originalParseSquash(prefix+json, len(prefix))
			if i != wantI || val != wantVal {
				t.Fatalf("parseSquash(%q) = %d %q, want %d %q", prefix+json, i, val, wantI, wantVal)
			}
		}
	}
}

func TestPatchedScannersMatchOriginal(t *testing.T) {
	// Every string of up to seven bytes over the bytes that steer the scanners.
	const steering = "\"\\{}[a"
	var walk func(prefix string, left int)
	walk = func(prefix string, left int) {
		checkSameAsOriginal(t, prefix)
		if left == 0 {
			return
		}
		for _, c := range []byte(steering) {
			walk(prefix+string(c), left-1)
		}
	}
	walk("", 7)

	random := rand.New(rand.NewSource(1))
	pieces := []string{`"`, `\`, `\\`, `\"`, `\\"`, `\n`, `\u00e9`, "\u00e9", "{", "}", "[", "]", "(", ")", ",", ":", " ", "\x00", "\xff", "true", "-1.5e3", strings.Repeat("a", 7), strings.Repeat("b", 33), strings.Repeat(`\`, 9)}
	for range 200000 {
		var content strings.Builder
		for range random.Intn(24) {
			content.WriteString(pieces[random.Intn(len(pieces))])
		}
		checkSameAsOriginal(t, content.String())
	}
}

func TestMasksMarkExactBytes(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	const near = "\x00\x01\x1f !\"#$[\\]^a\x7f\x80\xa2\xdc\xff"
	for n := range 2000000 {
		var word [8]byte
		var wantQuote, wantSpecial uint64
		for i := range word {
			if word[i] = near[random.Intn(len(near))]; n%4 == 0 {
				word[i] = byte(random.Intn(256))
			}
			c := word[i]
			if c == '"' {
				wantQuote |= 0x80 << (8 * i)
			}
			if c < ' ' || c == '"' || c == '\\' {
				wantSpecial |= 0x80 << (8 * i)
			}
		}
		x := binary.LittleEndian.Uint64(word[:])
		if got := zeroMask(x ^ onesMask*'"'); got != wantQuote {
			t.Fatalf("quotes in %q = %#x, want %#x", word, got, wantQuote)
		}
		if got := specialMask(x); got != wantSpecial {
			t.Fatalf("specialMask(%q) = %#x, want %#x", word, got, wantSpecial)
		}
	}
}

func FuzzPatchedScannersMatchOriginal(f *testing.F) {
	f.Add(`a\"b":[1,{"c":"\\"}]}`)
	f.Fuzz(checkSameAsOriginal)
}

// BenchmarkPatched compares both versions on 1 MiB of messages. The number of
// bytes per quote decides which one is faster, so cover the whole range.
func BenchmarkPatched(b *testing.B) {
	for _, text := range []struct{ name, content string }{
		{"json", `{"id":12,"name":"bob","ok":true,"tags":["a","b"]},`},
		{"code", "\tfmt.Println(\"generated output\", 42) // done\n\tif err != nil {\n\t\treturn err\n\t}\n"},
		{"prose", strings.Repeat("The generated step finished and the next line continues. ", 5) + `"ok"`},
	} {
		message := `{"role":"user","content":[{"type":"text","text":` + strconv.Quote(strings.Repeat(text.content, 2000/len(text.content))) + `}]},`
		json := "[" + strings.Repeat(message, 1<<20/len(message)) + "{}]"
		data := []byte(json)
		for _, f := range []struct {
			name string
			run  func()
		}{
			{"skip/original", func() { originalParseSquash(json, 0) }},
			{"skip/patched", func() { parseSquash(json, 0) }},
			{"array/original", func() { originalSquash(json) }},
			{"array/patched", func() { squash(json) }},
			{"valid/original", func() {
				for i := 0; i < len(data); i++ {
					if data[i] == '"' {
						i, _ = originalValidstring(data, i+1)
					}
				}
			}},
			{"valid/patched", func() {
				for i := 0; i < len(data); i++ {
					if data[i] == '"' {
						i, _ = validstring(data, i+1)
					}
				}
			}},
		} {
			b.Run(text.name+"/"+f.name, func(b *testing.B) {
				b.SetBytes(int64(len(json)))
				for b.Loop() {
					f.run()
				}
			})
		}
	}
}
