// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package microsoft

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
)

// Campaign flights for the account monitor (#1122, the Microsoft follow-up to #789).
//
// The v13 Campaign has no flight dates: Microsoft schedules delivery on the AD GROUP (flight.go).
// So a campaign's flight is read from its ad groups, with the same AdGroups/QueryByCampaignId read
// the create's find-first already makes (findAdGroupByName). There is no account-wide ad group
// read short of the Bulk service, so it is one read per campaign: the cheapest the client allows.
//
// The read is OPTIONAL. Each campaign's read stands alone and is fail-soft: a refused, failed,
// timed-out or undecodable read leaves that campaign out of the answer, and its dates stay empty.
// The rule engine then paces the whole window, as it did before #789. The monitor never fails for
// a flight it could not read.

// monitorFlightTimeout bounds the whole flight read, inside the monitor's shared call budget: at
// most this long, and at most a quarter of what remains of the caller's deadline (the same rule
// as googleads' enrichmentContext). The campaign list must already have succeeded, and the report
// steps that follow it must not be starved by an optional read.
const monitorFlightTimeout = 4 * time.Second

// monitorFlightConcurrency caps the concurrent ad group reads, so a large account does not burst
// Microsoft's per-user call rate.
const monitorFlightConcurrency = 4

// CampaignFlight is a campaign's flight as its ad groups give it, as YYYY-MM-DD calendar days in
// the campaign's own time zone (the zone Microsoft reads ad group dates in).
//
//   - StartDate is the earliest ad group StartDate, or "" when any ad group has none or an
//     unusable one, or the campaign has no ad groups.
//   - EndDate is the latest ad group EndDate, or "" when any ad group has none (it runs until
//     stopped, so the campaign does too) or an unusable one, or the campaign has no ad groups.
type CampaignFlight struct {
	StartDate string
	EndDate   string
}

// adGroupFlightElement is the subset of a v13 AdGroup the flight read needs. Pointers, so an
// omitted or null date is told apart from a present one.
type adGroupFlightElement struct {
	StartDate *msDate `json:"StartDate"`
	EndDate   *msDate `json:"EndDate"`
}

// ReadCampaignFlights reads each campaign's flight from its ad groups (one
// AdGroups/QueryByCampaignId read per campaign, at most monitorFlightConcurrency at a time, all
// within monitorFlightTimeout). The answer holds only the campaigns whose read succeeded; a
// campaign missing from it has an unknown flight. An id that is not a Microsoft id is skipped.
func (c *Client) ReadCampaignFlights(ctx context.Context, campaignIDs []string) map[string]CampaignFlight {
	out := make(map[string]CampaignFlight, len(campaignIDs))
	if len(campaignIDs) == 0 {
		return out
	}
	budget := monitorFlightTimeout
	if dl, ok := ctx.Deadline(); ok {
		if q := time.Until(dl) / 4; q < budget {
			budget = q
		}
	}
	rctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	results := make([]*CampaignFlight, len(campaignIDs))
	var failed atomic.Int32
	var firstErr atomic.Value
	g, gctx := errgroup.WithContext(rctx)
	g.SetLimit(monitorFlightConcurrency)
	for i, id := range campaignIDs {
		if !idRE.MatchString(id) {
			continue
		}
		g.Go(func() error {
			f, err := c.readCampaignFlight(gctx, id)
			if err != nil {
				// Never returned to the group: one campaign's failure must not cancel the others.
				failed.Add(1)
				firstErr.CompareAndSwap(nil, err.Error())
				return nil
			}
			results[i] = &f
			return nil
		})
	}
	_ = g.Wait()
	for i, f := range results {
		if f != nil {
			out[campaignIDs[i]] = *f
		}
	}
	// One line per read, not per campaign, so a partial read (a slow account running out of
	// budget) is visible as "read N of M" rather than as a burst of warnings.
	if n := failed.Load(); n > 0 {
		slog.WarnContext(ctx, "microsoft-ads monitor flight read incomplete; the rest keep empty dates",
			"read", len(out), "requested", len(campaignIDs), "failed", n, "first_error", firstErr.Load())
	}
	return out
}

// readCampaignFlight is one campaign's ad group read, folded into its flight.
func (c *Client) readCampaignFlight(ctx context.Context, campaignID string) (CampaignFlight, error) {
	body, err := c.doRequest(ctx, http.MethodPost, "AdGroups/QueryByCampaignId",
		queryAdGroupsRequest{CampaignId: json.Number(campaignID)}, true)
	if err != nil {
		return CampaignFlight{}, err
	}
	return decodeCampaignFlight(body)
}

// decodeCampaignFlight folds an AdGroups/QueryByCampaignId body into the campaign's flight. An
// omitted or null AdGroups field is an error (the list cannot be confirmed), as on every other
// read of this endpoint; a present, empty array is a campaign with no ad groups, and no flight.
func decodeCampaignFlight(body []byte) (CampaignFlight, error) {
	var resp struct {
		AdGroups *[]*adGroupFlightElement `json:"AdGroups"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return CampaignFlight{}, fmt.Errorf("decode AdGroups/QueryByCampaignId response: %w", err)
	}
	if resp.AdGroups == nil {
		return CampaignFlight{}, fmt.Errorf("AdGroups/QueryByCampaignId response omitted the AdGroups field")
	}
	groups := *resp.AdGroups
	if len(groups) == 0 {
		return CampaignFlight{}, nil
	}
	var start, end time.Time
	startKnown, endKnown := true, true
	for _, g := range groups {
		if g == nil {
			startKnown, endKnown = false, false
			continue
		}
		if s, ok := g.StartDate.day(); ok {
			if start.IsZero() || s.Before(start) {
				start = s
			}
		} else {
			startKnown = false
		}
		if e, ok := g.EndDate.day(); ok {
			if e.After(end) {
				end = e
			}
		} else {
			endKnown = false
		}
	}
	var f CampaignFlight
	if startKnown {
		f.StartDate = start.Format(flightDateLayout)
	}
	if endKnown {
		f.EndDate = end.Format(flightDateLayout)
	}
	return f, nil
}

// day is the Date object as midnight UTC on its calendar day, and false for a nil Date or one
// that is not a real calendar date ({Month:2,Day:30}, a zero year): absent, never a guessed day.
func (d *msDate) day() (time.Time, bool) {
	if d == nil || d.Year < 1 || d.Month < 1 || d.Month > 12 || d.Day < 1 {
		return time.Time{}, false
	}
	t := d.time()
	if t.Day() != d.Day || int(t.Month()) != d.Month || t.Year() != d.Year {
		return time.Time{}, false
	}
	return t, true
}
