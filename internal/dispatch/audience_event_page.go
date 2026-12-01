// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/eventurl"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/lfevents"
)

// eventLookup recognises an event page among the Linux Foundation's upcoming events. Satisfied
// in production by lfevents.Catalogue.
type eventLookup interface {
	Lookup(ctx context.Context, pageURL string) (lfevents.Event, bool)
}

const (
	// eventPageTTL is how long one reading of an event page is reused. Drafting an audience
	// reads the same page for the draft and again for the list discovery seconds later; this
	// makes that one fetch and one model call. Short enough that a corrected page is picked up
	// within the same sitting.
	eventPageTTL = 10 * time.Minute
	// eventPageMaxEntries bounds the cache. The key is an operator-typed URL.
	eventPageMaxEntries = 64
	// eventLookupTimeout bounds the catalogue lookup, which may read the events listing once.
	// The lookup only improves on the page's own metadata, so it must not hold a draft up.
	eventLookupTimeout = 4 * time.Second
)

// eventPage is one reading of an event page.
type eventPage struct {
	identity audience.EventIdentity
	// location is the event's place, from the listing when the event is in it and otherwise
	// from the page.
	location string
}

type cachedEventPage struct {
	page    eventPage
	expires time.Time
}

// SetEventCatalogue gives the explorer the upcoming-events listing to recognise event pages
// against. Optional: without it every page is read from its own markup alone.
func (x *AudienceExplorer) SetEventCatalogue(events eventLookup) {
	if isNilIface(events) {
		return
	}
	x.events = events
}

// EventCatalogueBound reports whether SetEventCatalogue bound a listing. It exists for wiring
// tests: an explorer without one compiles and serves, reading every page from its markup alone.
func (x *AudienceExplorer) EventCatalogueBound() bool { return x.events != nil }

// readEventPage fetches and reads an event page: its name, dates and place, plus the brand
// token the model extracts.
//
// When the page is one of the Linux Foundation's upcoming events, the listing's name, dates
// and place are used in preference to the page's markup. The listing is the events team's own
// record, while markup yields a browser title ("Event | Linux Foundation Events") and often no
// dates at all, and an event with no dates gets no year, no past editions and no
// current-registrants suppression.
//
// A reading is reused for eventPageTTL. Only a complete one is kept: a reading whose brand
// extraction failed is returned but not cached, so the next call asks the model again.
func (x *AudienceExplorer) readEventPage(ctx context.Context, eventURL string) (eventPage, error) {
	if x.fetcher == nil || x.parser == nil {
		return eventPage{}, audience.ErrEventPageUnavailable
	}
	key := strings.TrimSpace(eventURL)
	if page, ok := x.cachedEventPage(key); ok {
		return page, nil
	}

	body, err := x.fetcher.Fetch(ctx, eventURL)
	if err != nil {
		return eventPage{}, err
	}
	details := x.parser.Parse(body)
	if listed, ok := x.lookUpEvent(ctx, eventURL); ok {
		details = withListing(details, listed)
	}

	identity := audience.EventIdentity{
		Name:  strings.TrimSpace(details.Name),
		Dates: audience.SanitizeEventDates([]string{details.StartDate, details.EndDate}),
	}
	complete := x.enrichIdentity(ctx, &identity, details)
	if identity.Name == "" {
		// Without a name there are no search queries and no keywords, so every suppression
		// predicate would reject everything and discovery would report an empty portal.
		// Saying so is the only useful answer.
		return eventPage{}, audience.ErrEventNameUnresolved
	}
	page := eventPage{identity: identity, location: sanitizeExtractedField(details.Location)}
	if complete {
		x.storeEventPage(key, page)
	}
	return page, nil
}

// lookUpEvent asks the listing for the event at eventURL, within eventLookupTimeout.
func (x *AudienceExplorer) lookUpEvent(ctx context.Context, eventURL string) (lfevents.Event, bool) {
	if x.events == nil {
		return lfevents.Event{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, eventLookupTimeout)
	defer cancel()
	return x.events.Lookup(ctx, eventURL)
}

// withListing overlays the listing's facts on the page's parsed details. Each is taken only
// when the listing has it, so a listing row with no dates leaves the page's dates in place.
func withListing(details eventurl.EventDetails, listed lfevents.Event) eventurl.EventDetails {
	if listed.Name != "" {
		details.Name = listed.Name
	}
	if listed.StartDate != "" {
		details.StartDate = listed.StartDate
		details.EndDate = listed.EndDate
	}
	if place := listed.Location(); place != "" && place != "Virtual" {
		details.Location = place
	}
	return details
}

func (x *AudienceExplorer) cachedEventPage(key string) (eventPage, bool) {
	x.pagesMu.Lock()
	defer x.pagesMu.Unlock()
	entry, ok := x.pages[key]
	if !ok {
		return eventPage{}, false
	}
	if !x.now().Before(entry.expires) {
		delete(x.pages, key)
		return eventPage{}, false
	}
	return copyEventPage(entry.page), true
}

func (x *AudienceExplorer) storeEventPage(key string, page eventPage) {
	x.pagesMu.Lock()
	defer x.pagesMu.Unlock()
	now := x.now()
	if x.pages == nil {
		x.pages = map[string]cachedEventPage{}
	}
	if len(x.pages) >= eventPageMaxEntries {
		for k, entry := range x.pages {
			if !now.Before(entry.expires) {
				delete(x.pages, k)
			}
		}
		// Still full: drop arbitrary entries. A miss costs one re-read of a page.
		for k := range x.pages {
			if len(x.pages) < eventPageMaxEntries {
				break
			}
			delete(x.pages, k)
		}
	}
	x.pages[key] = cachedEventPage{page: copyEventPage(page), expires: now.Add(eventPageTTL)}
}

// copyEventPage copies the one slice an eventPage holds, so a caller that edits its identity
// cannot change the cached reading.
func copyEventPage(page eventPage) eventPage {
	page.identity.Dates = append([]string(nil), page.identity.Dates...)
	return page
}
