package sjson

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/tidwall/gjson"
)

// Verbatim copies of the upstream v1.2.5 functions, renamed.

func origAppendRawPaths(buf []byte, jstr string, paths []pathResult, raw string,
	stringify, del bool) ([]byte, error) {
	var err error
	var res gjson.Result
	var found bool
	if del {
		if paths[0].part == "-1" && !paths[0].force {
			res = gjson.Get(jstr, "#")
			if res.Int() > 0 {
				res = gjson.Get(jstr, strconv.FormatInt(int64(res.Int()-1), 10))
				found = true
			}
		}
	}
	if !found {
		res = gjson.Get(jstr, paths[0].gpart)
	}
	if res.Index > 0 {
		if len(paths) > 1 {
			buf = append(buf, jstr[:res.Index]...)
			buf, err = origAppendRawPaths(buf, res.Raw, paths[1:], raw,
				stringify, del)
			if err != nil {
				return nil, err
			}
			buf = append(buf, jstr[res.Index+len(res.Raw):]...)
			return buf, nil
		}
		buf = append(buf, jstr[:res.Index]...)
		var exidx int // additional forward stripping
		if del {
			var delNextComma bool
			buf, delNextComma = deleteTailItem(buf)
			if delNextComma {
				i, j := res.Index+len(res.Raw), 0
				for ; i < len(jstr); i, j = i+1, j+1 {
					if jstr[i] <= ' ' {
						continue
					}
					if jstr[i] == ',' {
						exidx = j + 1
					}
					break
				}
			}
		} else {
			if stringify {
				buf = appendStringify(buf, raw)
			} else {
				buf = append(buf, raw...)
			}
		}
		buf = append(buf, jstr[res.Index+len(res.Raw)+exidx:]...)
		return buf, nil
	}
	if del {
		return nil, errNoChange
	}
	n, numeric := atoui(paths[0])
	isempty := true
	for i := 0; i < len(jstr); i++ {
		if jstr[i] > ' ' {
			isempty = false
			break
		}
	}
	if isempty {
		if numeric {
			jstr = "[]"
		} else {
			jstr = "{}"
		}
	}
	jsres := gjson.Parse(jstr)
	if jsres.Type != gjson.JSON {
		if numeric {
			jstr = "[]"
		} else {
			jstr = "{}"
		}
		jsres = gjson.Parse(jstr)
	}
	var comma bool
	for i := 1; i < len(jsres.Raw); i++ {
		if jsres.Raw[i] <= ' ' {
			continue
		}
		if jsres.Raw[i] == '}' || jsres.Raw[i] == ']' {
			break
		}
		comma = true
		break
	}
	switch jsres.Raw[0] {
	default:
		return nil, &errorType{"json must be an object or array"}
	case '{':
		end := len(jsres.Raw) - 1
		for ; end > 0; end-- {
			if jsres.Raw[end] == '}' {
				break
			}
		}
		buf = append(buf, jsres.Raw[:end]...)
		if comma {
			buf = append(buf, ',')
		}
		buf = appendBuild(buf, false, paths, raw, stringify)
		buf = append(buf, '}')
		return buf, nil
	case '[':
		var appendit bool
		if !numeric {
			if paths[0].part == "-1" && !paths[0].force {
				appendit = true
			} else {
				return nil, &errorType{
					"cannot set array element for non-numeric key '" +
						paths[0].part + "'"}
			}
		}
		if appendit {
			njson := trim(jsres.Raw)
			if njson[len(njson)-1] == ']' {
				njson = njson[:len(njson)-1]
			}
			buf = append(buf, njson...)
			if comma {
				buf = append(buf, ',')
			}

			buf = appendBuild(buf, true, paths, raw, stringify)
			buf = append(buf, ']')
			return buf, nil
		}
		buf = append(buf, '[')
		ress := jsres.Array()
		for i := 0; i < len(ress); i++ {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, ress[i].Raw...)
		}
		if len(ress) == 0 {
			buf = appendRepeat(buf, "null,", n-len(ress))
		} else {
			buf = appendRepeat(buf, ",null", n-len(ress))
			if comma {
				buf = append(buf, ',')
			}
		}
		buf = appendBuild(buf, true, paths, raw, stringify)
		buf = append(buf, ']')
		return buf, nil
	}
}

func origSet(jstr, path, raw string,
	stringify, del, optimistic, inplace bool) ([]byte, error) {
	if path == "" {
		return []byte(jstr), &errorType{"path cannot be empty"}
	}
	if !del && optimistic && isOptimisticPath(path) {
		res := gjson.Get(jstr, path)
		if res.Exists() && res.Index > 0 {
			sz := len(jstr) - len(res.Raw) + len(raw)
			if stringify {
				sz += 2
			}
			if inplace && sz <= len(jstr) {
				if !stringify || !mustMarshalString(raw) {
					jsonh := *(*stringHeader)(unsafe.Pointer(&jstr))
					jsonbh := sliceHeader{
						data: jsonh.data, len: jsonh.len, cap: jsonh.len}
					jbytes := *(*[]byte)(unsafe.Pointer(&jsonbh))
					if stringify {
						jbytes[res.Index] = '"'
						copy(jbytes[res.Index+1:], []byte(raw))
						jbytes[res.Index+1+len(raw)] = '"'
						copy(jbytes[res.Index+1+len(raw)+1:],
							jbytes[res.Index+len(res.Raw):])
					} else {
						copy(jbytes[res.Index:], []byte(raw))
						copy(jbytes[res.Index+len(raw):],
							jbytes[res.Index+len(res.Raw):])
					}
					return jbytes[:sz], nil
				}
				return []byte(jstr), nil
			}
			buf := make([]byte, 0, sz)
			buf = append(buf, jstr[:res.Index]...)
			if stringify {
				buf = appendStringify(buf, raw)
			} else {
				buf = append(buf, raw...)
			}
			buf = append(buf, jstr[res.Index+len(res.Raw):]...)
			return buf, nil
		}
	}
	var paths []pathResult
	r, simple := parsePath(path)
	if simple {
		paths = append(paths, r)
		for r.more {
			r, simple = parsePath(r.path)
			if !simple {
				break
			}
			paths = append(paths, r)
		}
	}
	if !simple {
		if del {
			return []byte(jstr),
				&errorType{"cannot delete value from a complex path"}
		}
		return setComplexPath(jstr, path, raw, stringify)
	}
	njson, err := origAppendRawPaths(nil, jstr, paths, raw, stringify, del)
	if err != nil {
		return []byte(jstr), err
	}
	return njson, nil
}

func origResult(json []byte, path, raw string, stringify, del, optimistic bool) ([]byte, error) {
	res, err := origSet(string(json), path, raw, stringify, del, optimistic, false)
	if err == errNoChange {
		return json, nil
	}
	return res, err
}

func patchedResult(json []byte, path, raw string, stringify, del, optimistic bool) ([]byte, error) {
	switch {
	case del:
		return SetBytesOptions(json, path, dtype{}, &Options{Optimistic: optimistic})
	case stringify:
		return SetBytesOptions(json, path, raw, &Options{Optimistic: optimistic})
	default:
		return SetRawBytesOptions(json, path, []byte(raw), &Options{Optimistic: optimistic})
	}
}

func compare(t *testing.T, json, path, raw string) {
	t.Helper()
	for mode := 0; mode < 6; mode++ {
		stringify, del, optimistic := mode%3 == 0, mode%3 == 1, mode > 2
		input := []byte(json)
		got, gotErr := patchedResult(input, path, raw, stringify, del, optimistic)
		want, wantErr := origResult([]byte(json), path, raw, stringify, del, optimistic)
		if !bytes.Equal(got, want) || (got == nil) != (want == nil) || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
			t.Fatalf("json %q path %q raw %q mode %d:\n got %q, %v\nwant %q, %v", json, path, raw, mode, got, gotErr, want, wantErr)
		}
		if string(input) != json {
			t.Fatalf("json %q path %q: input was modified to %q", json, path, input)
		}
	}
}

func seeds() (docs, paths, raws []string) {
	long := strings.Repeat("conversation \\u00e9 \\\" ", 400)
	docs = []string{
		``, ` `, `{}`, `[]`, `null`, `"text"`, `7`, `{`, `[`, `{"a"`, `{"a":1`, `[1,2`, ` { "a" : 1 , "b" : [ 1 , 2 ] } `,
		`{"a":1,"b":2,"c":3}`, `{"a":{"b":{"c":1}},"d":[{"e":1},{"e":2},{"f":[]}]}`, `[1,[2,3],{"a":4}]`,
		`{"a":1,"a":2}`, `{"a.b":1,"a":{"b":2}}`, `{"messages":[{"content":"` + long + `"}],"model":"m","a":{"b":1}}`,
		`{"model":"m","messages":[{"content":[{"text":"` + long + `"}]}]}`,
	}
	paths = []string{
		``, `a`, `b`, `c`, `z`, `a.b`, `a.b.c`, `a.b.z`, `z.y.x`, `z.1.x`, `d.0`, `d.1.e`, `d.-1`, `d.5`, `d.5.e`, `b.0`, `b.-1`, `0`, `1.0`, `3`, `-1`,
		`a\\.b`, `:0`, `a.:1`, `d.#.e`, `d.#(e==2).e`, `*`, `model`, `messages.0.content`, `messages.0.content.0.text`, `messages.-1`, `messages.0.x`, `a|b`, `@this`,
	}
	raws = []string{``, `1`, `x"y`, `{"k":[1,2]}`, long}
	return docs, paths, raws
}

func TestPatchedSetMatchesUpstream(t *testing.T) {
	docs, paths, raws := seeds()
	for _, doc := range docs {
		for _, path := range paths {
			for _, raw := range raws {
				compare(t, doc, path, raw)
			}
		}
	}
}

func FuzzPatchedSet(f *testing.F) {
	docs, paths, raws := seeds()
	for i, doc := range docs {
		for j, path := range paths {
			f.Add(doc, path, raws[(i+j)%len(raws)])
		}
	}
	f.Fuzz(func(t *testing.T, json, path, raw string) {
		for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r < '0' || r > '9' }) {
			if n, err := strconv.Atoi(part); err != nil || n > 1000 {
				t.Skip("an array index of this size only fills memory with nulls")
			}
		}
		compare(t, json, path, raw)
	})
}

func BenchmarkSetLargeDocument(b *testing.B) {
	doc := []byte(`{"model":"m","messages":[{"content":"` + strings.Repeat("0123456789abcdef", 35000) + `"}],"stream":true}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(doc)))
	for i := 0; i < b.N; i++ {
		if _, err := SetBytes(doc, "stream", false); err != nil {
			b.Fatal(err)
		}
	}
}
