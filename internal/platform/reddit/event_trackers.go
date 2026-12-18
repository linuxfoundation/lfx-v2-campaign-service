// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// FieldEventTrackers is the redditConfig key of the ads' third-party trackers (#861).
const FieldEventTrackers = "eventTrackers"

// Event tracker types Reddit documents for an ad's event_trackers (create-ad): CLICK calls the URL
// on a click, VIEW on an impression.
const (
	EventTrackerClick = "CLICK"
	EventTrackerView  = "VIEW"
)

// MaxEventTrackers bounds the trackers one create sends on each ad. Reddit documents no limit;
// a handful covers any measurement setup, and the bound keeps a request from growing without one.
const MaxEventTrackers = 10

// MaxEventTrackerURLRunes bounds one tracker URL.
const MaxEventTrackerURLRunes = 2048

// EventTracker is one entry of an ad's event_trackers: the event that calls the URL, and the URL.
type EventTracker struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// ValidateEventTrackers checks the trackers' own shape: at most MaxEventTrackers, each a CLICK or
// VIEW (case-insensitive) with an absolute https URL carrying no credentials. Repeats are not
// refused: the config snapshot keeps only each URL's scheme and host, and a snapshot must replay. It returns them with the type canonicalised. Whether Reddit accepts each URL's domain needs a
// read (checkEventTrackerDomains). Its errors are service-authored and never quote the URL, which
// can carry a measurement provider's account parameters.
func ValidateEventTrackers(trackers []EventTracker) ([]EventTracker, error) {
	if len(trackers) == 0 {
		return nil, nil
	}
	if len(trackers) > MaxEventTrackers {
		return nil, fmt.Errorf("%s has %d trackers; at most %d are allowed", FieldEventTrackers, len(trackers), MaxEventTrackers)
	}
	out := make([]EventTracker, len(trackers))
	for i, t := range trackers {
		kind := strings.ToUpper(strings.TrimSpace(t.Type))
		if kind != EventTrackerClick && kind != EventTrackerView {
			return nil, fmt.Errorf("%s[%d].type must be %s or %s", FieldEventTrackers, i, EventTrackerClick, EventTrackerView)
		}
		raw := strings.TrimSpace(t.URL)
		if raw == "" {
			return nil, fmt.Errorf("%s[%d].url is required", FieldEventTrackers, i)
		}
		if utf8.RuneCountInString(raw) > MaxEventTrackerURLRunes {
			return nil, fmt.Errorf("%s[%d].url is longer than %d characters", FieldEventTrackers, i, MaxEventTrackerURLRunes)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			return nil, fmt.Errorf("%s[%d].url must be an absolute https URL", FieldEventTrackers, i)
		}
		if u.User != nil {
			return nil, fmt.Errorf("%s[%d].url must not carry credentials", FieldEventTrackers, i)
		}
		out[i] = EventTracker{Type: kind, URL: raw}
	}
	return out, nil
}

// trackerDomains is GET /third_party_trackers' data: the domains Reddit accepts for click and for
// impression (VIEW) trackers.
type trackerDomains struct {
	Click      []string `json:"click_tracker_domains"`
	Impression []string `json:"impression_tracker_domains"`
}

// errTrackerDomainsUnreadable marks a /third_party_trackers answer this client cannot use.
var errTrackerDomainsUnreadable = errors.New("third-party tracker domains could not be read")

// readTrackerDomains reads the domains Reddit accepts for event trackers (GET /third_party_trackers).
// A list Reddit leaves out is read as empty, so it refuses only trackers of that type; a data that
// is not an object is unreadable and fails the create before any write.
func (c *Client) readTrackerDomains(ctx context.Context) (trackerDomains, error) {
	resp, err := c.request(ctx, http.MethodGet, "/third_party_trackers", nil)
	if err != nil {
		return trackerDomains{}, err
	}
	var d trackerDomains
	if len(resp.Data) == 0 || string(resp.Data) == "null" || json.Unmarshal(resp.Data, &d) != nil {
		return trackerDomains{}, fmt.Errorf("%w (%d bytes)", errTrackerDomainsUnreadable, len(resp.Data))
	}
	return d, nil
}

// checkEventTrackerDomains refuses a tracker whose host is not one of the accepted domains for its
// type, or a subdomain of one. Hosts and domains compare case-insensitively.
func checkEventTrackerDomains(trackers []EventTracker, d trackerDomains) error {
	for i, t := range trackers {
		domains := d.Click
		if t.Type == EventTrackerView {
			domains = d.Impression
		}
		u, err := url.Parse(t.URL)
		if err != nil {
			return fmt.Errorf("%s[%d].url must be an absolute https URL", FieldEventTrackers, i)
		}
		if !hostInDomains(u.Hostname(), domains) {
			return fmt.Errorf("%s[%d].url is not on a domain Reddit accepts for %s trackers (GET /third_party_trackers)", FieldEventTrackers, i, t.Type)
		}
	}
	return nil
}

// hostInDomains reports whether host is one of domains or a subdomain of one.
func hostInDomains(host string, domains []string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, d := range domains {
		d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
		d = strings.TrimPrefix(d, "*.")
		if d == "" {
			continue
		}
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// eventTrackersBody is the ad body's event_trackers value, nil when there are none.
func eventTrackersBody(trackers []EventTracker) []map[string]string {
	if len(trackers) == 0 {
		return nil
	}
	out := make([]map[string]string, len(trackers))
	for i, t := range trackers {
		out[i] = map[string]string{"type": t.Type, "url": t.URL}
	}
	return out
}
