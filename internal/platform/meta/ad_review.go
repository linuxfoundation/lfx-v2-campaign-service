// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Ad review status, delivery issues and ad rankings (Meta brief rows E4 and E5). Every read here
// is a GET. Field names and enums follow the Marketing API reference:
//   - Ad (adgroup) effective_status: ACTIVE, PAUSED, DELETED, PENDING_REVIEW, DISAPPROVED,
//     PREAPPROVED, PENDING_BILLING_INFO, CAMPAIGN_PAUSED, ARCHIVED, ADSET_PAUSED, IN_PROCESS,
//     WITH_ISSUES (https://developers.facebook.com/docs/marketing-api/reference/adgroup/).
//   - ad_review_feedback: `global` is map<string,string>, reason key to description; each
//     `placement_specific` field (facebook, instagram, ...) is a map of the same shape
//     (https://developers.facebook.com/docs/marketing-api/reference/adgroup-review-feedback/).
//   - issues_info: list of {error_code int32, error_summary, error_message, error_type
//     (HARD_ERROR or SOFT_ERROR), level}, on the ad and on the ad set
//     (https://developers.facebook.com/docs/marketing-api/reference/adgroup-issues-info/,
//     https://developers.facebook.com/docs/marketing-api/reference/ad-campaign-issues-info/).
//   - quality_ranking, engagement_rate_ranking and conversion_rate_ranking are Insights strings
//     (Meta's own Business SDK types them as string and lists no enum), so they are passed on
//     verbatim when they are enum-shaped tokens.
//
// Meta's review reason keys and descriptions, and its issue summaries and messages, are free
// text: each is bounded, stripped of control characters and passed on as data. A malformed
// review or issue value never fails a read it rides on: it is dropped, and the ad is still read.

// Ad effective_status values the monitor's ad review read asks for.
const (
	AdEffectiveStatusDisapproved   = "DISAPPROVED"
	AdEffectiveStatusPendingReview = "PENDING_REVIEW"
	AdEffectiveStatusWithIssues    = "WITH_ISSUES"
)

// Bounds on what one ad, ad set or campaign carries.
const (
	// MaxAdReviewReasons bounds the review reasons kept for one ad, and the distinct reasons kept
	// for one campaign on the monitor.
	MaxAdReviewReasons = 10
	// MaxDeliveryIssues bounds the issues kept for one ad or ad set, and the distinct issue
	// summaries kept for one campaign on the monitor.
	MaxDeliveryIssues = 10
	// maxReviewKeyBytes / maxReviewTextBytes bound a reason key and a description or issue text.
	maxReviewKeyBytes  = 200
	maxReviewTextBytes = 1000
	// adReviewPageSize / adReviewMaxPages bound the monitor's account-wide ad review read. Past
	// the cap the read fails: a partial count would report a false "no rejected ads".
	adReviewPageSize = 500
	adReviewMaxPages = 20
)

// ReviewScopeGlobal is AdReviewReason.Scope for a reason from ad_review_feedback.global.
const ReviewScopeGlobal = "global"

// placementScopeRE is the shape of a placement_specific field name (facebook, instagram, ...).
var placementScopeRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// AdReviewReason is one entry of an ad's ad_review_feedback.
type AdReviewReason struct {
	// Scope is ReviewScopeGlobal, or the placement_specific field it came from (e.g. instagram).
	Scope string
	// Key is Meta's reason key, Description its text.
	Key         string
	Description string
}

// DeliveryIssue is one entry of an ad's or ad set's issues_info.
type DeliveryIssue struct {
	// Code is error_code, nil when absent or not an integer.
	Code    *int64
	Summary string
	Message string
	// Type is error_type (HARD_ERROR or SOFT_ERROR), "" when absent or not an enum token.
	Type string
	// Level is level (ad, ad set or campaign), "" when absent.
	Level string
}

// cleanText strips control characters, trims, and bounds s to max bytes on a rune boundary.
// ok=false when nothing printable is left.
func cleanText(s string, max int) (string, bool) {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			if r == '\n' || r == '\t' || r == '\r' {
				return ' '
			}
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = strings.TrimSpace(s[:cut])
	}
	return s, s != ""
}

// decodeReviewFeedback reads ad_review_feedback. Absent, null or a shape other than documented
// is nil. Reasons are global first, then by placement, each sorted by key, at most
// MaxAdReviewReasons.
func decodeReviewFeedback(raw json.RawMessage) []AdReviewReason {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var fb map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fb); err != nil {
		return nil
	}
	var out []AdReviewReason
	add := func(scope string, m json.RawMessage) {
		var reasons map[string]json.RawMessage
		if err := json.Unmarshal(m, &reasons); err != nil {
			return
		}
		keys := make([]string, 0, len(reasons))
		for k := range reasons {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			key, ok := cleanText(k, maxReviewKeyBytes)
			if !ok {
				continue
			}
			var desc string
			_ = json.Unmarshal(reasons[k], &desc) // a non-string description is left empty
			desc, _ = cleanText(desc, maxReviewTextBytes)
			out = append(out, AdReviewReason{Scope: scope, Key: key, Description: desc})
		}
	}
	if g, ok := fb["global"]; ok {
		add(ReviewScopeGlobal, g)
	}
	if ps, ok := fb["placement_specific"]; ok {
		var placements map[string]json.RawMessage
		if err := json.Unmarshal(ps, &placements); err == nil {
			names := make([]string, 0, len(placements))
			for name := range placements {
				if placementScopeRE.MatchString(name) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			for _, name := range names {
				add(name, placements[name])
			}
		}
	}
	if len(out) > MaxAdReviewReasons {
		out = out[:MaxAdReviewReasons]
	}
	return out
}

// issueWire is one issues_info entry; raw so a wrong type drops one field, not the entry.
type issueWire struct {
	ErrorCode    json.RawMessage `json:"error_code"`
	ErrorSummary json.RawMessage `json:"error_summary"`
	ErrorMessage json.RawMessage `json:"error_message"`
	ErrorType    json.RawMessage `json:"error_type"`
	Level        json.RawMessage `json:"level"`
}

func rawString(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// decodeIssues reads issues_info. Absent, null or not a list is nil; an entry with neither a
// summary nor a message nor a code is dropped. At most MaxDeliveryIssues, in Meta's order.
func decodeIssues(raw json.RawMessage) []DeliveryIssue {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var list []issueWire
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil
	}
	var out []DeliveryIssue
	for _, w := range list {
		var is DeliveryIssue
		if len(w.ErrorCode) > 0 {
			if n, err := strconv.ParseInt(string(w.ErrorCode), 10, 64); err == nil {
				is.Code = &n
			}
		}
		is.Summary, _ = cleanText(rawString(w.ErrorSummary), maxReviewTextBytes)
		is.Message, _ = cleanText(rawString(w.ErrorMessage), maxReviewTextBytes)
		if t := rawString(w.ErrorType); statusTokenRE.MatchString(t) {
			is.Type = t
		}
		is.Level, _ = cleanText(rawString(w.Level), 64)
		if is.Summary == "" && is.Message == "" && is.Code == nil {
			continue
		}
		out = append(out, is)
		if len(out) == MaxDeliveryIssues {
			break
		}
	}
	return out
}

// enumToken reads one enum-shaped string (an Insights ranking, an effective_status): nil when
// absent, null, not a string or not an enum-shaped token.
func enumToken(raw json.RawMessage) *string {
	s := rawString(raw)
	if !statusTokenRE.MatchString(s) {
		return nil
	}
	return &s
}

// AdReview is one campaign's ads that Meta's review or delivery holds back, from the monitor's
// ad review read.
type AdReview struct {
	// Disapproved, PendingReview and WithIssues count the campaign's ads in each effective_status.
	Disapproved, PendingReview, WithIssues int
	// RejectionReasons are the distinct review reason keys of the disapproved ads, sorted, at most
	// MaxAdReviewReasons.
	RejectionReasons []string
	// IssueSummaries are the distinct issues_info summaries (or messages, when a summary is
	// absent) of the ads with issues, sorted, at most MaxDeliveryIssues.
	IssueSummaries []string
}

// adReviewFields is the field set the monitor's ad review read asks for. account_id is the
// per-row proof the edge answered about the requested account.
const adReviewFields = "id,campaign_id,account_id,effective_status,ad_review_feedback,issues_info"

type adReviewWire struct {
	ID               *string         `json:"id"`
	CampaignID       *string         `json:"campaign_id"`
	AccountID        *string         `json:"account_id"`
	EffectiveStatus  *string         `json:"effective_status"`
	AdReviewFeedback json.RawMessage `json:"ad_review_feedback"`
	IssuesInfo       json.RawMessage `json:"issues_info"`
}

// ReadAdReview reads, account-wide, the ads Meta has disapproved, still holds in review, or
// reports with delivery issues, counted per campaign id:
//
//	GET /{accountID}/ads?fields=…&effective_status=["DISAPPROVED","PENDING_REVIEW","WITH_ISSUES"]&limit=500
//
// Bounded cursor paging, all or nothing: a page past the cap, a row with no canonical id or
// campaign id, a repeated ad, a row under another account, or a row outside the requested
// statuses fails the read, so a campaign absent from the answer is a measured zero.
func (c *Client) ReadAdReview(ctx context.Context, accountID string) (map[string]AdReview, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("read meta ad review: %w", err)
	}
	statuses, err := json.Marshal([]string{AdEffectiveStatusDisapproved, AdEffectiveStatusPendingReview, AdEffectiveStatusWithIssues})
	if err != nil {
		return nil, fmt.Errorf("read meta ad review: %w", err)
	}
	out := map[string]AdReview{}
	reasons := map[string]map[string]struct{}{}
	issues := map[string]map[string]struct{}{}
	ids := map[string]struct{}{}
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < adReviewMaxPages; page++ {
		path := "/" + accountID + "/ads?fields=" + url.QueryEscape(adReviewFields) +
			"&effective_status=" + url.QueryEscape(string(statuses)) +
			"&limit=" + strconv.Itoa(adReviewPageSize)
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, gerr := c.getCheckedFeedback(ctx, path)
		if gerr != nil {
			return nil, fmt.Errorf("read meta ad review: %w", gerr)
		}
		p, perr := decodePage(raw, path)
		if perr != nil {
			return nil, fmt.Errorf("read meta ad review: %w", perr)
		}
		malformed := func(format string, args ...any) error {
			return fmt.Errorf("read meta ad review: %w", &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf(format, args...)})
		}
		for i, rowRaw := range *p.Data {
			var w adReviewWire
			if err := json.Unmarshal(rowRaw, &w); err != nil {
				return nil, malformed("page %d row %d: row is not an ad object of the expected shape", page, i)
			}
			if w.ID == nil || validateGraphObjectID(*w.ID) != nil {
				return nil, malformed("page %d row %d: row has no canonical ad id", page, i)
			}
			if w.CampaignID == nil || ValidateCampaignID(*w.CampaignID) != nil {
				return nil, malformed("page %d row %d: row has no canonical campaign id", page, i)
			}
			if w.AccountID == nil || canonicalAccountID(*w.AccountID) != accountID {
				return nil, malformed("page %d row %d: row is not reported under the requested ad account", page, i)
			}
			if _, dup := ids[*w.ID]; dup {
				return nil, malformed("page %d row %d: the same ad is listed twice", page, i)
			}
			ids[*w.ID] = struct{}{}
			if w.EffectiveStatus == nil {
				return nil, malformed("page %d row %d: row has no effective_status", page, i)
			}
			cid := *w.CampaignID
			r := out[cid]
			switch *w.EffectiveStatus {
			case AdEffectiveStatusDisapproved:
				r.Disapproved++
				for _, reason := range decodeReviewFeedback(w.AdReviewFeedback) {
					addToSet(reasons, cid, reason.Key)
				}
			case AdEffectiveStatusPendingReview:
				r.PendingReview++
			case AdEffectiveStatusWithIssues:
				r.WithIssues++
				for _, is := range decodeIssues(w.IssuesInfo) {
					text := is.Summary
					if text == "" {
						text = is.Message
					}
					if text != "" {
						addToSet(issues, cid, text)
					}
				}
			default:
				// The edge answered with a status the filter did not ask for: the filter was not
				// applied, so the counts could not be trusted either way.
				return nil, malformed("page %d row %d: row is outside the requested effective_status filter", page, i)
			}
			out[cid] = r
		}
		next, done, cerr := nextCursor(p, cursors)
		if cerr != nil {
			return nil, fmt.Errorf("read meta ad review: %w", cerr)
		}
		if done {
			for cid, set := range reasons {
				r := out[cid]
				r.RejectionReasons = sortedCapped(set, MaxAdReviewReasons)
				out[cid] = r
			}
			for cid, set := range issues {
				r := out[cid]
				r.IssueSummaries = sortedCapped(set, MaxDeliveryIssues)
				out[cid] = r
			}
			return out, nil
		}
		after = next
	}
	return nil, errors.New("read meta ad review: more than the page cap of ads under review or with issues; refusing a partial count")
}

func addToSet(m map[string]map[string]struct{}, id, v string) {
	if m[id] == nil {
		m[id] = map[string]struct{}{}
	}
	m[id][v] = struct{}{}
}

func sortedCapped(set map[string]struct{}, n int) []string {
	list := make([]string, 0, len(set))
	for v := range set {
		list = append(list, v)
	}
	slices.Sort(list)
	if len(list) > n {
		list = list[:n]
	}
	return list
}
