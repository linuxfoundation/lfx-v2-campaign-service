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
	"strconv"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
)

// The leads people sent through a campaign's Instant Forms (#1210). READ-ONLY.
//
// PERSONAL DATA. A lead holds what a person typed. Nothing here logs it, and no error of this file ever
// holds a value from a lead: only a position, an id or a count.
//
// SOURCES. Meta's "Retrieving Leads" guide: leads are read from an ad (GET /{ad_id}/leads) or a form, and
// there is no campaign edge. The form is not used, because one form can serve many campaigns, another
// foundation's included. So the campaign's ads are listed and each is read. The guide documents the
// time_created filter with GREATER_THAN, GREATER_THAN_OR_EQUAL and LESS_THAN; the edge's reference says it
// takes no parameters, so the range is checked again on every row here.
//
// Meta leaves archived ads out of a listing unless a status filter names them, and refuses a filter that
// names DELETED (both read on the LF ad account on 29 Dec 2026). Archived ads are therefore asked for, and
// the leads of a deleted ad cannot be read here.
//
// NOT live-verified: no lead was read through this code. Meta documents that the connection needs
// leads_retrieval, and does not say what it answers without it.

const (
	leadAdPageSize = 100
	leadAdMaxPages = 2
	leadPageSize   = 100
	// leadAdParallel is how many ads are read at once: every ad costs a request, with leads or without.
	leadAdParallel = 5
	// leadRowsMax bounds the rows Meta returns, in the range or not, in case it ignores the time filter.
	leadRowsMax = 20000

	// LeadsMax bounds the leads in the range. More is ErrTooManyLeads, never a partial list.
	LeadsMax = 2000

	leadTimeLayout  = "2006-01-02T15:04:05-0700"
	maxLeadFields   = 100
	maxLeadTextSize = 16 << 10
)

// leadAdStatuses is every effective_status of an ad but DELETED.
const leadAdStatuses = `["ACTIVE","PAUSED","PENDING_REVIEW","DISAPPROVED","PREAPPROVED","PENDING_BILLING_INFO",` +
	`"CAMPAIGN_PAUSED","ADSET_PAUSED","IN_PROCESS","WITH_ISSUES","ARCHIVED"]`

var (
	// ErrTooManyLeads reports a range with more leads than one read returns.
	ErrTooManyLeads = errors.New("meta: more leads than one read returns")
	// ErrTooManyLeadRows reports a campaign Meta returned more rows for than one read goes through, whatever
	// the range: a shorter one does not help.
	ErrTooManyLeadRows = errors.New("meta: the campaign has more leads than one read goes through")
	// ErrTooManyLeadAds reports a campaign with more ads than one read goes through.
	ErrTooManyLeadAds = errors.New("meta: the campaign has more ads than one lead read goes through")
)

// LeadAnswer is one answer, under the form's own field name.
type LeadAnswer struct {
	Name   string
	Values []string
}

// LeadConsent is one consent box of the form's disclaimer.
type LeadConsent struct {
	Key     string
	Checked bool
}

// Lead is one submitted form.
type Lead struct {
	ID        string
	CreatedAt time.Time
	AdID      string
	FormID    string // "" when Meta gave none
	Answers   []LeadAnswer
	Consents  []LeadConsent
}

// LeadRange limits a read to leads sent at or after From and before To; a zero time is no limit.
type LeadRange struct{ From, To time.Time }

func (r LeadRange) holds(t time.Time) bool {
	return (r.From.IsZero() || !t.Before(r.From)) && (r.To.IsZero() || t.Before(r.To))
}

// filtering is Meta's filter for the range, "" for no limit. Meta counts whole seconds; holds is exact.
func (r LeadRange) filtering() string {
	type f struct {
		Field    string `json:"field"`
		Operator string `json:"operator"`
		Value    int64  `json:"value"`
	}
	var fs []f
	if !r.From.IsZero() {
		fs = append(fs, f{"time_created", "GREATER_THAN_OR_EQUAL", r.From.Unix()})
	}
	if !r.To.IsZero() {
		to := r.To.Unix()
		if r.To.Nanosecond() > 0 {
			to++
		}
		fs = append(fs, f{"time_created", "LESS_THAN", to})
	}
	if len(fs) == 0 {
		return ""
	}
	b, _ := json.Marshal(fs) // plain strings and integers: cannot fail
	return string(b)
}

// ListCampaignLeads reads every lead of the campaign's ads in the range, all or nothing.
func (c *Client) ListCampaignLeads(ctx context.Context, campaignID, accountID string, r LeadRange) ([]Lead, error) {
	const op = "list meta leads"
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	ads, err := c.leadAds(ctx, campaignID, accountID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	filter := ""
	if f := r.filtering(); f != "" {
		filter = "&filtering=" + url.QueryEscape(f)
	}
	perAd := make([][]Lead, len(ads))
	var rows, kept atomic.Int64
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(leadAdParallel)
	for i, ad := range ads {
		g.Go(func() error {
			seen := map[string]struct{}{}
			path := "/" + ad + "/leads?fields=id,created_time,ad_id,form_id,field_data,custom_disclaimer_responses&limit=" + strconv.Itoa(leadPageSize) + filter
			return c.leadPages(gctx, path, leadRowsMax/leadPageSize, ErrTooManyLeadRows, func(row json.RawMessage) error {
				if rows.Add(1) > leadRowsMax {
					return ErrTooManyLeadRows
				}
				l, err := decodeLead(row, ad)
				if err != nil {
					return err
				}
				if _, dup := seen[l.ID]; dup || !r.holds(l.CreatedAt) {
					return nil
				}
				if kept.Add(1) > LeadsMax {
					return ErrTooManyLeads
				}
				seen[l.ID] = struct{}{}
				perAd[i] = append(perAd[i], l)
				return nil
			})
		})
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := []Lead{}
	for _, leads := range perAd {
		out = append(out, leads...)
	}
	return out, nil
}

// leadAds lists the ids of the campaign's ads, each proven to be this campaign's in this account.
func (c *Client) leadAds(ctx context.Context, campaignID, accountID string) ([]string, error) {
	var ads []string
	seen := map[string]struct{}{}
	base := "/" + campaignID + "/ads?fields=id,campaign_id,account_id&effective_status=" + url.QueryEscape(leadAdStatuses) + "&limit=" + strconv.Itoa(leadAdPageSize)
	err := c.leadPages(ctx, base, leadAdMaxPages, ErrTooManyLeadAds, func(row json.RawMessage) error {
		var w struct {
			ID         graphID `json:"id"`
			CampaignID graphID `json:"campaign_id"`
			AccountID  graphID `json:"account_id"`
		}
		if json.Unmarshal(row, &w) != nil || ValidateAdID(string(w.ID)) != nil {
			return errors.New("not an ad with a canonical id")
		}
		if string(w.CampaignID) != campaignID {
			return errors.New("the ad is not reported under the requested campaign")
		}
		if canonicalAccountID(string(w.AccountID)) != accountID {
			return ErrAdAccountMismatch
		}
		if _, dup := seen[string(w.ID)]; !dup {
			seen[string(w.ID)] = struct{}{}
			ads = append(ads, string(w.ID))
		}
		return nil
	})
	return ads, err
}

// leadPages walks a paged edge, giving each row to each. More than maxPages pages is tooMany.
func (c *Client) leadPages(ctx context.Context, base string, maxPages int, tooMany error, each func(json.RawMessage) error) error {
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < maxPages; page++ {
		path := base
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return err
		}
		p, err := decodePage(raw, path)
		if err != nil {
			return err
		}
		for i, row := range *p.Data {
			if err := each(row); err != nil {
				return &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: %w", page, i, err)}
			}
		}
		next, done, err := nextCursor(p, cursors)
		if err != nil || done {
			return err
		}
		after = next
	}
	return tooMany
}

// decodeLead validates one lead of ad. Its errors never hold a value from the lead.
func decodeLead(raw json.RawMessage, ad string) (Lead, error) {
	var w struct {
		ID      graphID  `json:"id"`
		Created string   `json:"created_time"`
		AdID    *graphID `json:"ad_id"`
		FormID  *graphID `json:"form_id"`
		Fields  *[]struct {
			Name   string   `json:"name"`
			Values []string `json:"values"`
		} `json:"field_data"`
		Consents []struct {
			Key     string          `json:"checkbox_key"`
			Checked json.RawMessage `json:"is_checked"`
		} `json:"custom_disclaimer_responses"`
	}
	if json.Unmarshal(raw, &w) != nil {
		return Lead{}, errors.New("not a lead object of the expected shape")
	}
	if ValidateAdID(string(w.ID)) != nil {
		return Lead{}, errors.New("no canonical lead id")
	}
	created, err := time.Parse(leadTimeLayout, w.Created)
	if err != nil {
		return Lead{}, errors.New("no readable created_time")
	}
	if w.AdID != nil && string(*w.AdID) != ad {
		return Lead{}, errors.New("the lead is reported under a different ad")
	}
	if w.Fields == nil {
		return Lead{}, errors.New("no field_data")
	}
	if len(*w.Fields) > maxLeadFields || len(w.Consents) > maxLeadFields {
		return Lead{}, errors.New("more answers than a form can have")
	}
	l := Lead{ID: string(w.ID), CreatedAt: created.UTC(), AdID: ad, Answers: make([]LeadAnswer, 0, len(*w.Fields))}
	if w.FormID != nil {
		if ValidateAdID(string(*w.FormID)) != nil {
			return Lead{}, errors.New("no canonical form_id")
		}
		l.FormID = string(*w.FormID)
	}
	for _, f := range *w.Fields {
		size := len(f.Name)
		for _, v := range f.Values {
			size += len(v)
		}
		if f.Name == "" || size > maxLeadTextSize {
			return Lead{}, errors.New("an answer has no name or is too long")
		}
		l.Answers = append(l.Answers, LeadAnswer{Name: f.Name, Values: append([]string{}, f.Values...)})
	}
	for _, b := range w.Consents {
		checked, ok := leadBoxChecked(b.Checked)
		if b.Key == "" || !ok {
			return Lead{}, errors.New("a consent box is not readable")
		}
		l.Consents = append(l.Consents, LeadConsent{Key: b.Key, Checked: checked})
	}
	return l, nil
}

// leadBoxChecked reads is_checked: Meta's guide shows "1" for a ticked box and "" for one left empty. A
// value it does not show fails the read, because a consent must not be guessed.
func leadBoxChecked(raw json.RawMessage) (checked, ok bool) {
	switch string(raw) {
	case `"1"`, `1`, `true`:
		return true, true
	case `""`, `"0"`, `0`, `false`:
		return false, true
	}
	return false, false
}
