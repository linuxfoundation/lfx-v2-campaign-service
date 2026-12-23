// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"net/http"
	"net/url"
	"time"

	briefsvc "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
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
//
// The 400 is badRequest (the endpoint's own typed error, so it carries `code` like every other
// 400 of the route) written through encodeErr, the endpoint's generated error encoder, so the
// generated client decodes it as that error rather than as an untyped validation failure.
func refuseMalformedQuery(badRequest error, encodeErr func(context.Context, http.ResponseWriter, error) error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
			// The status line is already written if encoding fails; nothing more can be sent.
			_ = encodeErr(r.Context(), w, badRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// emptyQueryParamMessage is the 400 refuseEmptyQueryParamsTyped answers for name. It names only the
// parameter (one of the route's own names), never a value.
func emptyQueryParamMessage(name string) string {
	return name + " must not be empty when it is sent"
}

// refuseEmptyQueryParamsTyped is refuseEmptyQueryParam for a route whose 400s must decode as its
// typed BadRequestError: an explicitly empty value of any of names (`?query=`, `?query`, or an
// empty first value) is refused with badRequest(name) written through encodeErr, the route's
// generated error encoder, instead of being rewritten to a space for the decoder to refuse with
// Goa's untyped validation body (which carries no `code`). Like refuseEmptyQueryParam it checks
// only the first value, the one the decoder reads. Apply it inside refuseMalformedQuery, which must
// stay outermost.
func refuseEmptyQueryParamsTyped(names []string, badRequest func(name string) error, encodeErr func(context.Context, http.ResponseWriter, error) error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for _, name := range names {
			if vals, present := q[name]; present && len(vals) > 0 && vals[0] == "" {
				// The status line is already written if encoding fails; nothing more can be sent.
				_ = encodeErr(r.Context(), w, badRequest(name))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// refuseBlankReadRange refuses, as the route's typed 400, an explicitly empty start_date or
// end_date and a query string with an invalid escape on a per-campaign LinkedIn read (#984), either
// of which would otherwise decode as an omitted date and read the trailing days instead, and a date
// that is not a calendar day or a date key sent twice.
func refuseBlankReadRange(encodeErr func(context.Context, http.ResponseWriter, error) error, next http.Handler) http.Handler {
	// Innermost: a date that is not a calendar day (2026-13-01) would otherwise get Goa's untyped
	// format-validation body, which the generated client cannot decode as BadRequestError.
	dates := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for _, name := range []string{"start_date", "end_date"} {
			vals := q[name]
			if len(vals) > 1 {
				// The decoder reads only the first value; a second one (blank or another date)
				// would be silently ignored.
				_ = encodeErr(r.Context(), w, &briefsvc.BadRequestError{Code: "400", Message: name + " must be sent once"})
				return
			}
			if len(vals) == 1 && vals[0] != "" {
				if _, err := time.Parse(time.DateOnly, vals[0]); err != nil {
					_ = encodeErr(r.Context(), w, &briefsvc.BadRequestError{Code: "400", Message: name + " must be a calendar date, YYYY-MM-DD"})
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
	h := refuseEmptyQueryParamsTyped([]string{"start_date", "end_date"},
		func(name string) error {
			return &briefsvc.BadRequestError{Code: "400", Message: emptyQueryParamMessage(name)}
		}, encodeErr, dates)
	return refuseMalformedQuery(&briefsvc.BadRequestError{Code: "400", Message: malformedQueryMessage}, encodeErr, h)
}
