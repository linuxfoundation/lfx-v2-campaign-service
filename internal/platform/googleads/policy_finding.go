// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

// Google refuses ad text on policy grounds with one of two error codes, each carrying its
// own details block (google/ads/googleads/v23/errors/errors.proto):
//
//   - policyFindingError POLICY_FINDING — details.policyFindingDetails.policyTopicEntries[]
//     .topic, the policy topic the text was disapproved under;
//   - policyViolationError POLICY_ERROR — details.policyViolationDetails, whose key.policyName
//     (and externalPolicyName, its readable form) names the policy.
//
// Both carry location.fieldPathElements, which say WHICH asset was refused:
// operations[0].create.ad.responsive_display_ad.headlines[1].text is the second headline.
//
// Before #833 neither reached anyone: Error() names only the method, path and status (#208),
// and the WARN log carried the field path but not the topic. An operator whose Display ad was
// refused for an exclamation mark saw "could not confirm its setup finished" and nothing to
// change. policyFindings turns the two into "headline 2 [TOPIC]" phrases, built only from
// Google's field NAMES, indexes and identifier-shaped topic names — never the violating text
// Google echoes back in trigger / violatingText, which is caller copy and may hold anything.

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// maxPolicyFindings bounds how many findings one refusal keeps, as maxRetainedErrorCodes
// bounds its codes. Five headlines, five descriptions, a long headline and a business name is
// twelve, so a real ad never reaches it.
const maxPolicyFindings = 12

// maxPolicyReasonChars bounds policyReason below domain's 600-character reason shape, leaving
// room for the "; and N more" tail.
const maxPolicyReasonChars = 560

// policyTopicShape is what a topic or policy name must look like to be kept: Google's topics
// are enum-like identifiers ("DESTINATION_NOT_WORKING") and its external names short words
// ("Unacceptable spacing"). Anything else — a URL, quotes, a sentence with punctuation — is
// dropped rather than cleaned, because a cleaned value is one this service would be vouching
// for.
var policyTopicShape = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_ -]{0,63}$`)

// policyFieldShape is the same rule for a field NAME from the field path.
var policyFieldShape = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// policyFinding is one refused asset: the field it is in and the policy it broke.
type policyFinding struct {
	// Field is the operator's name for the asset, "headline 2", "long headline".
	Field string
	// Topics are Google's policy topic or policy names, de-duplicated, in body order.
	Topics []string
}

// policyFailureEnvelope is the slice of the error body these findings are read from. Kept
// apart from googleAdsErrorEnvelope so the classification path and its tests do not change
// shape for a field only this file reads.
type policyFailureEnvelope struct {
	Error struct {
		Details []struct {
			Type   string `json:"@type"`
			Errors []struct {
				ErrorCode map[string]json.RawMessage `json:"errorCode"`
				Location  struct {
					FieldPathElements []struct {
						FieldName string `json:"fieldName"`
						Index     *int   `json:"index"`
					} `json:"fieldPathElements"`
				} `json:"location"`
				Details struct {
					PolicyFindingDetails struct {
						PolicyTopicEntries []struct {
							Topic string `json:"topic"`
						} `json:"policyTopicEntries"`
					} `json:"policyFindingDetails"`
					PolicyViolationDetails struct {
						ExternalPolicyName string `json:"externalPolicyName"`
						Key                struct {
							PolicyName string `json:"policyName"`
						} `json:"key"`
					} `json:"policyViolationDetails"`
				} `json:"details"`
			} `json:"errors"`
		} `json:"details"`
	} `json:"error"`
}

// parsePolicyFindings reads the policy refusals out of a non-2xx body. Errors that are not
// policy errors are skipped, so a body mixing a policy refusal with a field error still
// names the policy. Returns nil when there are none or the body does not parse.
func parsePolicyFindings(body []byte) []policyFinding {
	if len(body) == 0 {
		return nil
	}
	var env policyFailureEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}
	var out []policyFinding
	for _, d := range env.Error.Details {
		if !strings.HasSuffix(d.Type, "GoogleAdsFailure") {
			continue
		}
		for _, e := range d.Errors {
			if !isPolicyErrorCode(e.ErrorCode) {
				continue
			}
			var topics []string
			add := func(t string) {
				t = strings.TrimSpace(t)
				if !policyTopicShape.MatchString(t) {
					return
				}
				// Case-insensitive: a POLICY_ERROR names its policy twice, as key.policyName
				// ("capitalization") and externalPolicyName ("Capitalization").
				for _, have := range topics {
					if strings.EqualFold(have, t) {
						return
					}
				}
				topics = append(topics, t)
			}
			for _, entry := range e.Details.PolicyFindingDetails.PolicyTopicEntries {
				add(entry.Topic)
			}
			add(e.Details.PolicyViolationDetails.Key.PolicyName)
			add(e.Details.PolicyViolationDetails.ExternalPolicyName)

			path := make([]pathElement, 0, len(e.Location.FieldPathElements))
			for _, el := range e.Location.FieldPathElements {
				path = append(path, pathElement{name: el.FieldName, index: el.Index})
			}
			out = append(out, policyFinding{Field: policyFieldLabel(path), Topics: topics})
			if len(out) >= maxPolicyFindings {
				return out
			}
		}
	}
	return out
}

// isPolicyErrorCode reports whether an errorCode object is one of the two policy refusals.
func isPolicyErrorCode(code map[string]json.RawMessage) bool {
	for category, raw := range code {
		var v string
		if json.Unmarshal(raw, &v) != nil {
			continue
		}
		if (category == "policyFindingError" && v == "POLICY_FINDING") ||
			(category == "policyViolationError" && v == "POLICY_ERROR") {
			return true
		}
	}
	return false
}

type pathElement struct {
	name  string
	index *int
}

// policyFieldLabels are the operator's names for the ad-text fields a policy refusal can
// point at, keyed by Google's proto field name. A list field takes its 1-based position.
var policyFieldLabels = map[string]string{
	"headlines":               "headline",
	"long_headline":           "long headline",
	"long_headlines":          "long headline",
	"descriptions":            "description",
	"marketing_images":        "landscape image",
	"square_marketing_images": "square image",
	"logo_images":             "logo",
	"square_logo_images":      "square logo",
	"business_name":           "business name",
	"call_to_action_text":     "call to action",
	"final_urls":              "final URL",
	"path1":                   "display path 1",
	"path2":                   "display path 2",
}

// policyFieldLabel names the refused field from its path: the LAST element with a known
// label, numbered when it is a list. A path with none — an unknown field, or no location —
// falls back to the last safe-shaped field name with its underscores as spaces, and to "ad"
// when there is nothing usable at all.
func policyFieldLabel(path []pathElement) string {
	for i := len(path) - 1; i >= 0; i-- {
		if label, ok := policyFieldLabels[path[i].name]; ok {
			return numbered(label, path[i].index)
		}
	}
	for i := len(path) - 1; i >= 0; i-- {
		n := path[i].name
		if n == "text" || n == "asset" || n == "operations" || n == "create" || !policyFieldShape.MatchString(n) {
			continue
		}
		return numbered(strings.ReplaceAll(n, "_", " "), path[i].index)
	}
	return "ad"
}

func numbered(label string, index *int) string {
	if index == nil || *index < 0 {
		return label
	}
	return fmt.Sprintf("%s %d", label, *index+1)
}

// policyReason renders findings as one line for UpstreamReason and the ad-creation error:
// "Google Ads policy refused headline 2 [EXCLAMATION]; description 1 [CAPITALIZATION]". A
// finding Google gave no usable topic for is still named, so the operator knows which copy
// to change. Bounded by maxPolicyReasonChars. Returns "" for no findings.
//
// It applies to EVERY Google Ads refusal carrying a policy finding, not only Display's ad:
// apiError.UpstreamReason is client-wide, so a Search or Performance Max policy refusal is
// named the same way.
func policyReason(findings []policyFinding) string {
	if len(findings) == 0 {
		return ""
	}
	out := "Google Ads policy refused "
	for i, f := range findings {
		head := f.Field
		if i > 0 {
			head = "; " + head
		}
		// domain.UpstreamReason drops a reason over its 600-character shape WHOLE, so a
		// refusal of every asset would otherwise name none of them. Stop early and count the
		// rest instead. The first field always fits: a label is at most ~70 characters.
		if i > 0 && len(out)+len(head) > maxPolicyReasonChars {
			return out + fmt.Sprintf("; and %d more", len(findings)-i)
		}
		out += head
		// Topics fill what room is left, one at a time, so one finding with many topics
		// still keeps its field name and as many topics as fit.
		var topics []string
		used := len(out) + len(" []")
		for _, t := range f.Topics {
			add := len(t)
			if len(topics) > 0 {
				add += len(", ")
			}
			if used+add > maxPolicyReasonChars {
				break
			}
			topics = append(topics, t)
			used += add
		}
		if len(topics) > 0 {
			out += " [" + strings.Join(topics, ", ") + "]"
		}
	}
	return out
}

// adGroupPolicyError carries a multi-group Display ad failure with the position of the ad
// group whose ad was refused, so its UpstreamReason reads "ad group 2 of 3: Google Ads policy
// refused headline 2 [TOPIC]". Error() and Unwrap() are the wrapped error's, so no log line
// and no errors.Is/As changes; only the operator reason gains the group.
type adGroupPolicyError struct {
	err           error
	group, groups int
}

func (e *adGroupPolicyError) Error() string { return e.err.Error() }
func (e *adGroupPolicyError) Unwrap() error { return e.err }

// UpstreamReason prefixes the inner reason with the group, and is empty when the inner error
// named no policy — so a non-policy failure stays exactly as it was.
func (e *adGroupPolicyError) UpstreamReason() string {
	var ae *apiError
	if !errors.As(e.err, &ae) {
		return ""
	}
	r := ae.UpstreamReason()
	if r == "" {
		return ""
	}
	return fmt.Sprintf("ad group %d of %d: %s", e.group, e.groups, r)
}
