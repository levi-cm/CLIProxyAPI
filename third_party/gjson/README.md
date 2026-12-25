# Patched gjson

This is [tidwall/gjson](https://github.com/tidwall/gjson) v1.18.0 with two changes in `gjson.go`: `squash`, `parseSquash`, `parseString` and `tostr` find the end of a string (`stringEnd`) and `validstring` finds the next byte that matters by looking at eight bytes at a time instead of one. Results are identical for every input, including malformed JSON.

Why: a request body carries the whole conversation, often several MB, and one request looks up many fields in it. Skipping over long strings was about half of the router's CPU time.

- The root `go.mod` replaces exactly v1.18.0. After an upgrade of gjson the replacement no longer applies: port the change or remove this directory and the `replace` line.
- This is a separate module, so test it on its own: `cd third_party/gjson && go test .`
- `patch_test.go` compares the patched functions with verbatim copies of the originals. `go test -fuzz FuzzPatchedScanners .` searches further.
