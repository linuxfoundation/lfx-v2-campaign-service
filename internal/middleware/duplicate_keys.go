// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"

	goahttp "goa.design/goa/v3/http"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// maxLoggedDuplicateKeys bounds how many repeated key paths one request logs; the walk stops there.
const maxLoggedDuplicateKeys = 20

// maxDuplicateKeySegment bounds one key of a logged or answered path. A longer key, or one with a
// character outside [A-Za-z0-9_-], is written as "?": the path is the caller's text, and a log line
// or a 400 must not carry an arbitrary string of it.
const maxDuplicateKeySegment = 64

// duplicateKeyWarning is the one log message of a request whose body repeats a key.
const duplicateKeyWarning = "request body repeats a JSON key; the decoder keeps the last value"

// DuplicateKeyRequestDecoder is goahttp.RequestDecoder for the briefs, audiences and
// audience-builder servers, except that a JSON body is first walked once for a key that one object
// declares twice (cs#850). encoding/json keeps the last of the two, so the service would act on one
// value with no sign the caller sent two that disagree.
//
// Phase 1 logs every such body (DuplicateKeyReport) and decodes it as before. With
// STRICT_JSON_DUPLICATE_KEYS_ENABLED set to exactly "true" it is refused instead: Goa answers the
// decode error as a decode_payload 400 naming the first repeated key's path. Keys are compared
// exactly, as the config maps key them; keys differing only in case reach the dispatchers as two
// keys and are refused per field there.
//
// A body that is not JSON (a Content-Type other than application/json, or none, which Goa also
// decodes as JSON) is passed to goahttp.RequestDecoder untouched, and so is the creative-asset
// upload (isUploadRequest): its body is up to MaxRequestBodyBytes of base64, and a second buffer
// and token walk would raise the pre-auth peak that UploadAdmissionWeightBytes prices. Its keys
// are a fixed few typed fields, with no config map a repeat could hide in.
func DuplicateKeyRequestDecoder(r *http.Request) goahttp.Decoder {
	if isUploadRequest(r) || !isJSONContentType(r.Header.Get("Content-Type")) {
		return goahttp.RequestDecoder(r)
	}
	return duplicateKeyDecoder{r: r}
}

// isJSONContentType reports whether goahttp.RequestDecoder would decode this Content-Type as JSON.
func isJSONContentType(ct string) bool {
	if ct == "" {
		return true
	}
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		ct = mt
	}
	return ct == "application/json"
}

type duplicateKeyDecoder struct {
	r *http.Request
}

func (d duplicateKeyDecoder) Decode(v any) error {
	if d.r.Body == nil {
		return io.EOF
	}
	// MaxBodyBytesPerRoute bounds this read, and a read error (the cap) is returned as the JSON
	// decoder would have returned it.
	raw, err := io.ReadAll(d.r.Body)
	if err != nil {
		return err
	}
	if paths := identityjson.DuplicateKeyPaths(raw, maxLoggedDuplicateKeys); len(paths) > 0 {
		for i, p := range paths {
			paths[i] = boundKeyPath(p)
		}
		refuse := strictDuplicateKeysEnabled()
		reportDuplicateKeys(d.r, paths, refuse)
		if refuse {
			return fmt.Errorf("request body declares the key %q more than once; send each key once", paths[0])
		}
	}
	// Exactly what goahttp.RequestDecoder does with a JSON body: one value, no trailing check.
	return json.NewDecoder(bytes.NewReader(raw)).Decode(v)
}

// strictDuplicateKeysEnabled reports whether this deployment refuses a repeated key. Read per
// request; only the exact value "true" enables it.
func strictDuplicateKeysEnabled() bool {
	return os.Getenv(constants.EnvStrictJSONDuplicateKeysEnabled) == "true"
}

// boundKeyPath rewrites each key of a dotted path (an array index stays) that is longer than
// maxDuplicateKeySegment or carries a character outside [A-Za-z0-9_-] as "?".
func boundKeyPath(p string) string {
	segs := strings.Split(p, ".")
	for i, s := range segs {
		key, idx := s, ""
		if j := strings.IndexByte(s, '['); j >= 0 && isIndexSuffix(s[j:]) {
			key, idx = s[:j], s[j:]
		}
		if !isPlainKey(key) {
			key = "?"
		}
		segs[i] = key + idx
	}
	return strings.Join(segs, ".")
}

// isIndexSuffix reports whether s is one or more "[<digits>]" groups, as DuplicateKeyPaths writes them.
func isIndexSuffix(s string) bool {
	for s != "" {
		end := strings.IndexByte(s, ']')
		if s[0] != '[' || end < 2 {
			return false
		}
		if _, err := strconv.Atoi(s[1:end]); err != nil {
			return false
		}
		s = s[end+1:]
	}
	return true
}

// isPlainKey reports whether k is a non-empty key of at most maxDuplicateKeySegment ASCII letters,
// digits, '_' or '-'. An empty key before an index (a top-level array) is plain too.
func isPlainKey(k string) bool {
	if len(k) > maxDuplicateKeySegment {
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

// duplicateKeyNote carries one request's repeated keys from the decoder to DuplicateKeyReport, and
// the caller's principal from the service's JWTAuth, which runs after the decode.
type duplicateKeyNote struct {
	paths     []string
	refused   bool
	principal string
}

type duplicateKeyNoteKey struct{}

// DuplicateKeyReport is the server middleware (Server.Use) that logs the one warning of a request
// whose body repeats a key, after the handler has run, so the warning can name the authenticated
// principal (NoteDuplicateKeyPrincipal). A refused body never reaches JWTAuth, so its warning has
// no principal.
func DuplicateKeyReport(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		note := &duplicateKeyNote{}
		r = r.WithContext(context.WithValue(r.Context(), duplicateKeyNoteKey{}, note))
		next.ServeHTTP(w, r)
		if len(note.paths) > 0 {
			logDuplicateKeys(r, note)
		}
	})
}

// NoteDuplicateKeyPrincipal records the authenticated principal for DuplicateKeyReport's warning.
// A no-op outside a DuplicateKeyReport request.
func NoteDuplicateKeyPrincipal(ctx context.Context, principal string) {
	if note, ok := ctx.Value(duplicateKeyNoteKey{}).(*duplicateKeyNote); ok {
		note.principal = principal
	}
}

// reportDuplicateKeys hands the repeats to the request's DuplicateKeyReport, or logs them at once
// when the decoder is used without it, so a repeat is never silent.
func reportDuplicateKeys(r *http.Request, paths []string, refused bool) {
	if note, ok := r.Context().Value(duplicateKeyNoteKey{}).(*duplicateKeyNote); ok {
		note.paths, note.refused = paths, refused
		return
	}
	logDuplicateKeys(r, &duplicateKeyNote{paths: paths, refused: refused})
}

// logDuplicateKeys writes the warning: the route, the repeated key paths (never a value), whether
// the body was refused, and the principal when one was authenticated.
func logDuplicateKeys(r *http.Request, note *duplicateKeyNote) {
	route := r.Pattern
	if route == "" {
		route = r.Method + " " + r.URL.Path
	}
	attrs := []any{
		"route", route,
		"duplicate_key_paths", note.paths,
		"refused", note.refused,
	}
	if note.principal != "" {
		attrs = append(attrs, "principal", note.principal)
	}
	slog.WarnContext(r.Context(), duplicateKeyWarning, attrs...)
}
