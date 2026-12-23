// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	goahttp "goa.design/goa/v3/http"
)

// strictBodyRouteSuffixes are the POST routes whose JSON body is decoded strictly: an unknown key
// anywhere in the body is refused instead of dropped.
//
// linkedin-ads/audience-forecast (#985) forecasts the audience of linkedInConfig.targeting, which
// the create refuses with an unknown key (dispatch checkTargetingShape: "a misspelled exclude
// would otherwise be dropped and the campaign created without the caller's exclusions"). A
// forecast that dropped a misspelled "excldue" would count a wider audience than the caller
// meant, for targeting the create then refuses.
var strictBodyRouteSuffixes = []string{"/linkedin-ads/audience-forecast"}

// ConnectionRequestDecoder is goahttp.RequestDecoder, except for the strictBodyRouteSuffixes
// routes, whose bodies are decoded with DisallowUnknownFields. Goa turns a decode error into a
// decode_payload 400 carrying the error's text, which the non-echoing encoder does not rewrite,
// so a malformed body is answered with errBodyShape's fixed sentence, never encoding/json's
// message, which would quote the caller's unknown key.
func ConnectionRequestDecoder(r *http.Request) goahttp.Decoder {
	if r.Method == http.MethodPost {
		for _, s := range strictBodyRouteSuffixes {
			if strings.HasSuffix(r.URL.Path, s) {
				return strictJSONDecoder{body: r.Body}
			}
		}
	}
	return goahttp.RequestDecoder(r)
}

// strictJSONDecoder decodes one JSON value, refusing unknown keys and anything but whitespace
// after the value.
type strictJSONDecoder struct{ body io.Reader }

// errBodyShape answers any body that is not one JSON object of the documented keys and types.
var errBodyShape = errors.New("request body must be one JSON object with only the documented keys, each of its documented type")

func (d strictJSONDecoder) Decode(v any) error {
	if d.body == nil {
		return io.EOF
	}
	// MaxBodyBytes bounds this read.
	raw, err := io.ReadAll(d.body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		// Goa reads io.EOF as a missing payload, as goahttp.RequestDecoder answers an empty body.
		return io.EOF
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errBodyShape
	}
	// Nothing but whitespace may follow the value. dec.More is not an end-of-input check: it
	// reports false before a stray ] or }, so a body ending "}]" would pass it.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errBodyShape
	}
	return nil
}
