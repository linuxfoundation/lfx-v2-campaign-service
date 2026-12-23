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

	goahttp "goa.design/goa/v3/http"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// maxLoggedDuplicateKeys bounds how many repeated key paths one request logs; the walk stops there.
const maxLoggedDuplicateKeys = 20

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
	// Decode first, exactly as goahttp.RequestDecoder does (one value, the body read no further
	// than its decoder reads it, so a tail past the body cap is not newly a 413), keeping a copy
	// of what was read. A decode error, the cap's included, is returned as before.
	var seen bytes.Buffer
	dec := json.NewDecoder(io.TeeReader(d.r.Body, &seen))
	if err := dec.Decode(v); err != nil {
		return err
	}
	// Walk only the bytes of the value just decoded: a repeat in it is what the decode resolved
	// silently, and trailing bytes the decode ignored cannot hide it.
	value := seen.Bytes()[:dec.InputOffset()]
	// The paths come bounded and plain (identityjson.MaxPathKeyBytes, MaxPathBytes), so they are
	// safe to log and to answer with.
	if paths := identityjson.DuplicateKeyPaths(value, maxLoggedDuplicateKeys); len(paths) > 0 {
		refuse := strictDuplicateKeysEnabled()
		reportDuplicateKeys(d.r, paths, refuse)
		if refuse {
			return fmt.Errorf("request body declares the key %q more than once; send each key once", paths[0])
		}
	}
	return nil
}

// strictDuplicateKeysEnabled reports whether this deployment refuses a repeated key. Read per
// request; only the exact value "true" enables it.
func strictDuplicateKeysEnabled() bool {
	return os.Getenv(constants.EnvStrictJSONDuplicateKeysEnabled) == "true"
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
