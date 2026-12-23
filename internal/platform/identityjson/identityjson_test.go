// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package identityjson

import (
	"errors"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		raw    string
		refuse bool
	}{
		{"plain object", `{"id":"1","name":"KubeCon"}`, false},
		{"a genuine U+FFFD is a legal name", `{"name":"bad�name","id":"1"}`, false},
		{"a valid surrogate pair", `{"name":"😀"}`, false},
		{"a doubled backslash is literal text", `{"name":"\\uD800"}`, false},
		{"same key in sibling objects", `{"a":{"id":"1"},"b":{"id":"2"}}`, false},
		{"same key across array elements", `[{"id":"1"},{"id":"2"}]`, false},
		{"malformed JSON is left to the decoder", `{"id":`, false},
		{"duplicate key", `{"id":"1","id":"2"}`, true},
		{"duplicate key differing only in case", `{"id":"1","ID":"2"}`, true},
		{"duplicate key spelled with KELVIN SIGN", `{"kid":"1","Kid":"2"}`, true},
		{"duplicate key nested in an array", `{"data":[{"name":"a","name":"b"}]}`, true},
		{"unpaired high surrogate", `{"name":"bad\uD800name"}`, true},
		{"lone low surrogate", `{"name":"bad\uDC00name"}`, true},
		{"malformed UTF-8 byte", "{\"name\":\"bad\xffname\"}", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Check([]byte(tc.raw))
			if tc.refuse != (err != nil) {
				t.Fatalf("Check(%q) = %v, want refused=%v", tc.raw, err, tc.refuse)
			}
			if err != nil && !errors.Is(err, ErrUntrustworthy) {
				t.Errorf("refusal %v does not wrap ErrUntrustworthy", err)
			}
		})
	}
}

func TestCheckExactKeysAndFoldedCollision(t *testing.T) {
	if err := CheckExactKeys([]byte(`{"a":{"Mobile":1,"mobile":2}}`)); err != nil {
		t.Errorf("case-distinct keys refused by the exact check: %v", err)
	}
	for _, raw := range []string{`{"a":{"m":1,"m":2}}`, `{"a":{"m":1,"\u006d":2}}`, "{\"m\":\"\xff\"}"} {
		if err := CheckExactKeys([]byte(raw)); !errors.Is(err, ErrUntrustworthy) {
			t.Errorf("CheckExactKeys(%q) = %v, want refused", raw, err)
		}
	}
	if err := FoldedKeyCollision([]string{"emails", "Emails"}); !errors.Is(err, ErrUntrustworthy) {
		t.Errorf("folded collision not refused: %v", err)
	}
	if err := FoldedKeyCollision([]string{"emails", "aggregate"}); err != nil {
		t.Errorf("distinct keys refused: %v", err)
	}
}

func TestDuplicateKeyPaths(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		limit int
		want  []string
	}{
		{"no repeat", `{"a":1,"b":{"a":2},"c":[{"a":3},{"a":4}]}`, 0, nil},
		{"case-distinct keys are not a repeat", `{"Mobile":1,"mobile":2}`, 0, nil},
		{"top level", `{"a":1,"a":2}`, 0, []string{"a"}},
		{"a dotted key is written ?", `{"a.b":{"x":1,"x":2}}`, 0, []string{"?.x"}},
		{"a key with a space is written ?", `{"a b":1,"a b":2}`, 0, []string{"?"}},
		{"a non-ASCII key is written ?", `{"é":1,"é":2}`, 0, []string{"?"}},
		{"escaped spelling is the same key", `{"m":1,"m":2}`, 0, []string{"m"}},
		{"nested in an array element", `{"campaigns":[{"x":1},{"config":{"locationFacet":"profileLocations","locationFacet":"locations"}}]}`, 0,
			[]string{"campaigns[1].config.locationFacet"}},
		{"after a nested object and array", `{"a":{"b":[1,{"c":2}]},"d":[3,4],"a":5}`, 0, []string{"a"}},
		{"every repeat in document order", `{"x":{"k":1,"k":2},"y":[{"j":1,"j":2}],"x":3}`, 0, []string{"x.k", "y[0].j", "x"}},
		{"limit stops the walk", `{"a":1,"a":2,"b":1,"b":2}`, 1, []string{"a"}},
		{"top-level array", `[{"a":1},{"a":1,"a":2}]`, 0, []string{"[1].a"}},
		{"malformed JSON is left to the decoder", `{"a":1,"a":2,`, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DuplicateKeyPaths([]byte(tc.raw), tc.limit)
			if len(got) != len(tc.want) {
				t.Fatalf("DuplicateKeyPaths(%s) = %q, want %q", tc.raw, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("DuplicateKeyPaths(%s) = %q, want %q", tc.raw, got, tc.want)
				}
			}
		})
	}
}

// TestDuplicateKeyPaths_BoundedWhileBuilt: a huge key above many repeats is not copied into each
// path, and a deep path is cut at MaxPathBytes.
func TestDuplicateKeyPaths_BoundedWhileBuilt(t *testing.T) {
	huge := strings.Repeat("k", 1<<20)
	raw := `{"` + huge + `":{` + strings.Repeat(`"x":1,`, 20) + `"x":1}}`
	got := DuplicateKeyPaths([]byte(raw), 20)
	if len(got) != 20 || got[0] != "?.x" {
		t.Fatalf("got %d paths, first %.80q; want 20 of \"?.x\"", len(got), got[0])
	}
	deep := strings.Repeat(`{"abcdefgh":`, 200) + `{"y":1,"y":2}` + strings.Repeat("}", 200)
	p := DuplicateKeyPaths([]byte(deep), 0)
	if len(p) != 1 || len(p[0]) > MaxPathBytes+MaxPathKeyBytes+8 || !strings.HasSuffix(p[0], "...") {
		t.Fatalf("deep path = %d bytes %.40q..., want cut at MaxPathBytes with \"...\"", len(p[0]), p[0])
	}
}
