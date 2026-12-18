// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"net/http"
	"net/url"

	goahttp "goa.design/goa/v3/http"
	goa "goa.design/goa/v3/pkg"
)

// refuseEmptyQueryParam makes an explicitly empty optional query parameter (`?q=`) reach the
// generated decoder as a blank value instead of as an omitted one.
//
// Goa's decoder for an optional string reads `qp.Get(name)` and treats "" as absent, so `?q=`
// decodes exactly like no q at all, and the design's MinLength(1)/Pattern(`\S`) never run. On
// list-google-ads-audiences (#496) that turns a malformed search into an unfiltered list. The
// generated code is not hand-edited; instead this wrapper rewrites the first value of name,
// when it is present and empty, to a single space. The decoder then sees a non-empty value,
// runs the design's Pattern, and refuses it with its ordinary 400, so the refusal keeps the
// standard error body and wording. Only the first value matters: it is the one Get returns.
func refuseEmptyQueryParam(name string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if vals, present := q[name]; present && len(vals) > 0 && vals[0] == "" {
			vals[0] = " "
			q[name] = vals
			r2 := r.Clone(r.Context())
			r2.URL.RawQuery = q.Encode()
			r = r2
		}
		next.ServeHTTP(w, r)
	})
}

// malformedQueryMessage is the 400 refuseMalformedQuery answers. Fixed text: the query string is
// the caller's, and may carry an operator's search text, so none of it is echoed.
const malformedQueryMessage = "the query string is not valid URL encoding"

// refuseMalformedQuery answers 400 for a query string url.ParseQuery cannot parse (an invalid
// percent escape such as `query=%zz`), before next runs.
//
// r.URL.Query(), which refuseEmptyQueryParam and the generated decoder both use, silently drops a
// parameter it cannot parse, so `?type=interest&query=%zz` would otherwise decode as no query at
// all and run an unfiltered search, and a malformed limit would run with the default. Apply it
// OUTERMOST, so it sees the raw query before refuseEmptyQueryParam re-encodes it (which would
// drop the bad parameter for good). It is applied only to the routes that opt in.
func refuseMalformedQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
			body := goahttp.NewErrorResponse(r.Context(), goa.PermanentError("bad_request", "%s", malformedQueryMessage))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		next.ServeHTTP(w, r)
	})
}
