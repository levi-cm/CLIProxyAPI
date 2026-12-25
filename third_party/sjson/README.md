# Patched sjson

This is [tidwall/sjson](https://github.com/tidwall/sjson) v1.2.5 with one change in `sjson.go`: an edit reserves the size of the whole result at its first write (`sized`), and an edit that changes nothing makes no copy. Results are identical for every input, including malformed JSON.

Why: a request body carries the whole conversation, often several MB. Upstream starts each edit with an empty buffer, so the conversation was copied twice per edited field and left a second large block for the garbage collector.

- The root `go.mod` replaces exactly v1.2.5. After an upgrade of sjson the replacement no longer applies: port the change or remove this directory and the `replace` line.
- This is a separate module, so test it on its own: `cd third_party/sjson && go test .`
- `patch_test.go` compares the patched functions with verbatim copies of the originals. `go test -fuzz FuzzPatchedSet .` searches further.
