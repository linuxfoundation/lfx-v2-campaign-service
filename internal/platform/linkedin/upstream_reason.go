// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// LinkedIn's reason for a refused request (#886).
//
// A gated document create failed with a bare "HTTP 400" after its campaign was created, and nothing
// recorded which call LinkedIn refused or why. apiError.UpstreamReason names it from LinkedIn's
// structured error envelope ("Create and Manage Creatives", error table; the Rest.li
// errorDetails.inputErrors block bid_update.go already reads), keeping only identifier-shaped
// parts: the top-level `code`, the `serviceErrorCode`, and each input error's code and fieldPath.
// The free `message` and every echoed `value` are never read, because they can carry request
// material (a destination URL's query, a caller's text). The document create also writes the
// reason into its Steps, so the campaign record names the refused field.

// upstreamReasonMaxInputErrors caps the input errors a reason lists, so one body cannot grow
// every error.
const upstreamReasonMaxInputErrors = 8

// upstreamReasonMaxLen is the longest reason domain.UpstreamReason admits; input errors are added
// only while the reason stays within it, so the whole reason is never dropped for its length.
const upstreamReasonMaxLen = 600

// upstreamFieldPathRE is the shape a fieldPath must have once its slashes are dots: Rest.li field
// names and array indexes only. Anything else is dropped, not escaped.
var upstreamFieldPathRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z0-9_]+|\[[0-9]{1,4}\])*$`)

// reasonEnvelope is the part of LinkedIn's error envelope a reason is built from.
type reasonEnvelope struct {
	Status           *int    `json:"status"`
	Code             *string `json:"code"`
	ServiceErrorCode *int64  `json:"serviceErrorCode"`
	ErrorDetails     *struct {
		InputErrors            []reasonInputError `json:"inputErrors"`
		ConditionalInputErrors []reasonInputError `json:"conditionalInputErrors"`
	} `json:"errorDetails"`
}

type reasonInputError struct {
	Code  string `json:"code"`
	Input struct {
		InputPath struct {
			FieldPath string `json:"fieldPath"`
		} `json:"inputPath"`
	} `json:"input"`
}

// UpstreamReason implements domain.UpstreamReasonCarrier: what LinkedIn's error envelope says was
// refused, built from codes and field paths only, or "" when the body is not a trustworthy
// envelope (it fails identityjson, does not decode, or its own `status` is missing or disagrees
// with the HTTP status) or names neither. domain.UpstreamReason re-checks the shape before anyone renders it.
func (e *apiError) UpstreamReason() string {
	if e == nil || e.StatusCode < 400 || len(e.raw) == 0 || identityjson.Check(e.raw) != nil {
		return ""
	}
	var env reasonEnvelope
	if json.Unmarshal(e.raw, &env) != nil {
		return ""
	}
	// The envelope must say which response it describes: a body with no status, or another one,
	// is not trusted to name the reason for this one.
	if env.Status == nil || *env.Status != e.StatusCode {
		return ""
	}
	var parts []string
	if env.Code != nil && upstreamErrorCodeRE.MatchString(*env.Code) {
		parts = append(parts, "linkedin error code "+*env.Code)
	}
	if env.ServiceErrorCode != nil && *env.ServiceErrorCode > 0 {
		parts = append(parts, fmt.Sprintf("serviceErrorCode %d", *env.ServiceErrorCode))
	}
	reason := strings.Join(parts, "; ")
	if env.ErrorDetails == nil {
		return reason
	}
	seen := map[string]bool{}
	var fields []string
	for _, ie := range append(append([]reasonInputError(nil), env.ErrorDetails.InputErrors...), env.ErrorDetails.ConditionalInputErrors...) {
		entry := upstreamInputError(ie)
		if entry == "" || seen[entry] {
			continue
		}
		seen[entry] = true
		fields = append(fields, entry)
		if len(fields) == upstreamReasonMaxInputErrors {
			break
		}
	}
	// Add input errors only while the whole reason stays within upstreamReasonMaxLen:
	// domain.UpstreamReason drops a longer reason whole, the code included.
	for i := len(fields); i > 0; i-- {
		next := "refused fields: " + strings.Join(fields[:i], ", ")
		if reason != "" {
			next = reason + "; " + next
		}
		if len(next) <= upstreamReasonMaxLen {
			return next
		}
	}
	return reason
}

// upstreamInputError renders one input error as "<field.path> <CODE>", "<field.path>" or
// "<CODE>", or "" when neither part has its shape.
func upstreamInputError(ie reasonInputError) string {
	path := strings.ReplaceAll(strings.Trim(strings.TrimSpace(ie.Input.InputPath.FieldPath), "/"), "/", ".")
	if !upstreamFieldPathRE.MatchString(path) || len(path) > 120 {
		path = ""
	}
	code := strings.TrimSpace(ie.Code)
	if !upstreamErrorCodeRE.MatchString(code) {
		code = ""
	}
	return strings.TrimSpace(path + " " + code)
}

// upstreamReasonSuffix renders err's LinkedIn reason as "; LinkedIn: <reason>" for a Step, or
// nothing when the chain carries none. It goes through domain.UpstreamReason so a Step gets the
// same backstop shape check as the job failure message.
func upstreamReasonSuffix(err error) string {
	if r, ok := domain.UpstreamReason(err); ok {
		return "; LinkedIn: " + r
	}
	return ""
}

// refusedCall describes a failed dark post or creative call for a Step from parts this code owns:
// the method, path and status of LinkedIn's answer, then its reason. Nothing else from err is
// rendered, because a transport failure's cause (a RoundTripper's error, a 2xx's echoed id) is not
// ours to persist.
func refusedCall(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Error() + upstreamReasonSuffix(err)
	}
	// A rejected token is a credentialsExpiredError, not an apiError, but LinkedIn did answer:
	// say the method and status it carries, and that the connection needs re-authorizing.
	var ce *credentialsExpiredError
	if errors.As(err, &ce) && ce.StatusCode > 0 {
		return fmt.Sprintf("LinkedIn answered %s -> %d (the connection's token was not accepted; re-authorize it)", ce.Method, ce.StatusCode)
	}
	if status, ok := domain.UpstreamStatus(err); ok {
		return fmt.Sprintf("LinkedIn answered HTTP %d", status)
	}
	return "no readable answer from LinkedIn"
}
