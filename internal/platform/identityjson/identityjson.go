// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package identityjson refuses a JSON response that cannot be trusted as IDENTITY evidence:
// one that encoding/json would decode WITHOUT error into something other than what the bytes
// say.
//
// It exists for campaign adoption (adopt-campaign, LFXV2-2665). An adoption binds a brief to an
// arbitrary upstream campaign on the strength of one read, and the name and id that read
// returns are what an operator confirms the binding against. encoding/json has three silent
// behaviours that turn a malformed answer into a plausible one:
//
//   - malformed UTF-8 bytes inside a string are replaced with U+FFFD, with no error;
//   - an unpaired surrogate escape (`\uD800`) — six ASCII bytes, valid UTF-8 — is likewise
//     replaced with U+FFFD;
//   - a key repeated inside one object (or repeated under the decoder's case-insensitive
//     field match) is resolved in favour of the LAST value, so one object can carry two ids
//     and the decoder picks one.
//
// The Google Ads client applies the same three guards to its adoption read
// (internal/platform/googleads/campaign_lookup.go: hasDuplicateKeys,
// hasUnpairedSurrogateEscape). They are reproduced here, rather than imported, because those
// helpers are unexported in a package whose owners did not take on this change. Convergence —
// internal/platform/googleads importing this package and deleting its copies — is a follow-up
// for the Google Ads owner; until then the two must be kept in step by hand.
package identityjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrUntrustworthy marks a response this package refused. Its text is this package's own
// sentence and never carries a byte of the response.
var ErrUntrustworthy = errors.New("the response cannot be trusted as identity evidence")

// Check returns nil when raw can be decoded without any silent substitution, and an error
// wrapping ErrUntrustworthy otherwise. Malformed JSON is NOT reported here: the caller's own
// json.Unmarshal reports that, with the better diagnostic.
func Check(raw []byte) error {
	switch {
	case !utf8.Valid(raw):
		return errors.Join(ErrUntrustworthy, errors.New("it carries malformed UTF-8 bytes, which decoding would silently replace with U+FFFD"))
	case hasUnpairedSurrogateEscape(raw):
		return errors.Join(ErrUntrustworthy, errors.New("it carries an unpaired surrogate escape, which decoding would silently replace with U+FFFD"))
	case hasDuplicateKeys(raw, foldKey):
		return errors.Join(ErrUntrustworthy, errors.New("an object in it declares the same key twice, so it describes more than one value and the decoder would silently pick one"))
	}
	return nil
}

// CheckExactKeys is Check with duplicate keys compared EXACTLY (after JSON unescaping) rather
// than under the decoder's case-insensitive struct-field fold. It is for a document whose objects
// decode into Go MAPS, which encoding/json keys exactly: `{"Mobile":1,"mobile":2}` is two distinct
// entries there, not an ambiguity, while `{"mobile":1,"mobile":2}` still silently keeps the last
// value and is refused. A caller decoding some levels into structs must check those levels' keys
// under the fold itself (see FoldedKeyCollision).
func CheckExactKeys(raw []byte) error {
	switch {
	case !utf8.Valid(raw):
		return errors.Join(ErrUntrustworthy, errors.New("it carries malformed UTF-8 bytes, which decoding would silently replace with U+FFFD"))
	case hasUnpairedSurrogateEscape(raw):
		return errors.Join(ErrUntrustworthy, errors.New("it carries an unpaired surrogate escape, which decoding would silently replace with U+FFFD"))
	case hasDuplicateKeys(raw, func(k string) string { return k }):
		return errors.Join(ErrUntrustworthy, errors.New("an object in it declares the same key twice, so it describes more than one value and the decoder would silently pick one"))
	}
	return nil
}

// FoldedKeyCollision reports whether two of keys are the same under the decoder's struct-field
// fold — the case CheckExactKeys deliberately leaves to callers, for the object levels they decode
// into structs.
func FoldedKeyCollision(keys []string) error {
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		f := foldKey(k)
		if _, dup := seen[f]; dup {
			return errors.Join(ErrUntrustworthy, errors.New("an object in it declares the same field twice under different letter case, and the decoder would silently pick one"))
		}
		seen[f] = struct{}{}
	}
	return nil
}

// hasDuplicateKeys reports whether any object in b declares the same key twice, under the
// decoder's own notion of sameness (foldKey). The whole document is walked, not only the
// fields a caller reads: a duplicate anywhere is evidence the producer is not emitting what the
// caller thinks it is. Malformed JSON returns false (see Check).
func hasDuplicateKeys(b []byte, fold func(string) string) bool {
	return len(duplicateKeyPaths(b, fold, 1)) > 0
}

// DuplicateKeyPaths returns the path of each key that an object in raw declares more than once,
// compared EXACTLY after JSON unescaping (as CheckExactKeys compares them), in document order and
// at most limit of them (limit <= 0 means all). It is for a REQUEST body (cs#850): the caller logs
// or refuses the repeat by name, so the answer is where, not only whether.
//
// A path joins object keys with "." and marks an array element with its index, so the second
// "locationFacet" in {"campaigns":[{"config":{"locationFacet":1,"locationFacet":2}}]} is
// "campaigns[0].config.locationFacet". A key repeated three times is reported twice. Keys are
// written as sent only when plain (isPlainPathKey) and otherwise as "?", and a path is cut at
// MaxPathBytes, so a path is safe to put in a log line or a response. Malformed JSON returns nil: the caller's decode reports that.
func DuplicateKeyPaths(raw []byte, limit int) []string {
	return duplicateKeyPaths(raw, func(k string) string { return k }, limit)
}

// keyFrame is one still-open container in duplicateKeyPaths' walk.
type keyFrame struct {
	seen  map[string]struct{} // the object's keys so far (folded); nil for an array
	key   string              // the object's current key, as sent
	index int                 // the array's current element index
}

// duplicateKeyPaths is the single token walk behind hasDuplicateKeys and DuplicateKeyPaths.
func duplicateKeyPaths(b []byte, fold func(string) string, limit int) []string {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var (
		stack     []keyFrame
		dups      []string
		expectKey bool
	)
	// endValue records that a value finished inside the innermost container: an object then
	// expects its next key, an array moves on to its next element.
	endValue := func() {
		if len(stack) == 0 {
			return
		}
		top := &stack[len(stack)-1]
		if top.seen != nil {
			expectKey = true
		} else {
			top.index++
		}
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			// Token answers a body cut off inside a container with io.EOF too, so only an EOF
			// with every container closed is the end of a whole document.
			if errors.Is(err, io.EOF) && len(stack) == 0 {
				return dups
			}
			return nil
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, keyFrame{seen: map[string]struct{}{}})
				expectKey = true
			case '[':
				stack = append(stack, keyFrame{})
				expectKey = false
			case '}', ']':
				if len(stack) == 0 {
					return nil
				}
				stack = stack[:len(stack)-1]
				expectKey = false
				endValue()
			}
		case string:
			if expectKey {
				top := &stack[len(stack)-1]
				top.key = t
				k := fold(t)
				if _, dup := top.seen[k]; dup {
					dups = append(dups, keyPath(stack))
					if limit > 0 && len(dups) >= limit {
						return dups
					}
				}
				top.seen[k] = struct{}{}
				expectKey = false
				continue
			}
			endValue()
		default:
			endValue()
		}
	}
}

// MaxPathKeyBytes and MaxPathBytes bound each DuplicateKeyPaths path as it is built, so a body of
// one huge key holding many repeats costs a few hundred bytes per path, not a copy of the key each
// time: a key longer than MaxPathKeyBytes, or with any byte outside [A-Za-z0-9_-] (a dot included,
// which would read as a level), is written "?", and a path that reaches MaxPathBytes ends in "...".
const (
	MaxPathKeyBytes = 64
	MaxPathBytes    = 512
)

// keyPath renders the walk's position: each object's current key, each array's current index.
func keyPath(stack []keyFrame) string {
	var sb strings.Builder
	for _, f := range stack {
		if sb.Len() >= MaxPathBytes {
			sb.WriteString("...")
			break
		}
		if f.seen == nil {
			sb.WriteString("[")
			sb.WriteString(strconv.Itoa(f.index))
			sb.WriteString("]")
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString(".")
		}
		if !isPlainPathKey(f.key) {
			sb.WriteString("?")
			continue
		}
		sb.WriteString(f.key)
	}
	return sb.String()
}

// isPlainPathKey reports whether k is a non-empty key of at most MaxPathKeyBytes ASCII letters,
// digits, '_' or '-', the only keys a path carries as sent.
func isPlainPathKey(k string) bool {
	if k == "" || len(k) > MaxPathKeyBytes {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// foldKey maps a key onto the form encoding/json matches struct fields by: case-insensitive,
// with KELVIN SIGN and LATIN SMALL LETTER LONG S folding to 'k' and 's' as the decoder's
// simple fold does. Every platform this serves uses one case convention throughout, so no
// legitimate object carries two keys differing only in case.
func foldKey(k string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		switch r {
		case '\u212A': // KELVIN SIGN
			return 'k'
		case '\u017F': // LATIN SMALL LETTER LONG S
			return 's'
		}
		return r
	}, k))
}

// hasUnpairedSurrogateEscape reports whether b contains a \uD800-\uDFFF escape that is not part
// of a valid high+low pair. A doubled backslash is literal data and starts no escape.
func hasUnpairedSurrogateEscape(b []byte) bool {
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		if i+1 < len(b) && b[i+1] == '\\' {
			i++
			continue
		}
		if i+5 >= len(b) || b[i+1] != 'u' {
			continue
		}
		r, ok := hex4(b[i+2 : i+6])
		if !ok {
			continue // malformed hex: json.Unmarshal reports it
		}
		switch {
		case r >= 0xD800 && r <= 0xDBFF:
			if i+11 >= len(b) || b[i+6] != '\\' || b[i+7] != 'u' {
				return true
			}
			lo, ok := hex4(b[i+8 : i+12])
			if !ok || lo < 0xDC00 || lo > 0xDFFF {
				return true
			}
			i += 11
		case r >= 0xDC00 && r <= 0xDFFF:
			return true
		default:
			i += 5
		}
	}
	return false
}

// hex4 parses exactly four hex digits, the fixed width of a JSON \u escape.
func hex4(b []byte) (uint32, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var v uint32
	for _, c := range b {
		switch {
		case c >= '0' && c <= '9':
			v = v<<4 | uint32(c-'0')
		case c >= 'a' && c <= 'f':
			v = v<<4 | uint32(c-'a'+10)
		case c >= 'A' && c <= 'F':
			v = v<<4 | uint32(c-'A'+10)
		default:
			return 0, false
		}
	}
	return v, true
}
