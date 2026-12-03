// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/eventurl"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/lfevents"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/snowflake"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingFetcher counts page fetches.
type countingFetcher struct{ calls int }

func (f *countingFetcher) Fetch(context.Context, string) ([]byte, error) {
	f.calls++
	return []byte("<html/>"), nil
}

// stubLookup answers one event for every page, or none.
type stubLookup struct {
	event lfevents.Event
	found bool
	err   error
	asked []string
}

func (s *stubLookup) Lookup(_ context.Context, pageURL string) (lfevents.Event, bool, error) {
	s.asked = append(s.asked, pageURL)
	return s.event, s.found, s.err
}

// failingResolver is a warehouse that does not answer.
type failingResolver struct{}

func (failingResolver) ResolvePastEventNames(context.Context, string, string, string) ([]snowflake.Event, error) {
	return nil, errors.New("warehouse timeout")
}

const syntheticPage = "https://events.example.org/synthetic-summit/"

func pageExplorer(fetcher eventPageReader, details eventurl.EventDetails, llm completer) *AudienceExplorer {
	return NewAudienceExplorer(nil, fetcher, stubParser{details: details}, llm)
}

func TestReadEventPage_ReadsThePageOnceForDraftAndDiscovery(t *testing.T) {
	fetcher := &countingFetcher{}
	llm := &stubLLM{reply: `{"eventName":"","brandShort":"SYN","eventDates":[]}`}
	x := pageExplorer(fetcher, eventurl.EventDetails{Name: "Synthetic Summit", StartDate: "2026-03-02"}, llm)

	first, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
	second, err := x.eventIdentity(context.Background(), " "+syntheticPage+" ")
	require.NoError(t, err)

	assert.Equal(t, 1, fetcher.calls, "the second reading reuses the first")
	assert.Equal(t, 1, llm.called, "and does not ask the model again")
	assert.Equal(t, first.identity, second)
	assert.Equal(t, "SYN", second.BrandShort)
}

func TestReadEventPage_ReadsAgainOnceTheReadingExpires(t *testing.T) {
	fetcher := &countingFetcher{}
	x := pageExplorer(fetcher, eventurl.EventDetails{Name: "Synthetic Summit"}, nil)
	now := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	x.now = func() time.Time { return now }

	_, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
	now = now.Add(eventPageTTL)
	_, err = x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)

	assert.Equal(t, 2, fetcher.calls)
}

func TestReadEventPage_DoesNotKeepAReadingWhoseBrandExtractionFailed(t *testing.T) {
	fetcher := &countingFetcher{}
	llm := &stubLLM{err: errors.New("model unavailable")}
	x := pageExplorer(fetcher, eventurl.EventDetails{Name: "Synthetic Summit"}, llm)

	page, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err, "the page's own name is still an answer")
	assert.Empty(t, page.identity.BrandShort)

	llm.err, llm.reply = nil, `{"eventName":"","brandShort":"SYN","eventDates":[]}`
	page, err = x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
	assert.Equal(t, "SYN", page.identity.BrandShort, "the next reading asks the model again")
	assert.Equal(t, 2, fetcher.calls)
}

func TestReadEventPage_ACallerCannotChangeTheKeptReading(t *testing.T) {
	x := pageExplorer(&countingFetcher{}, eventurl.EventDetails{Name: "Synthetic Summit", StartDate: "2026-03-02"}, nil)

	first, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
	require.NotEmpty(t, first.identity.Dates)
	first.identity.Dates[0] = "1999-01-01"

	second, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
	assert.Equal(t, "2026-03-02", second.identity.Dates[0])
}

func TestReadEventPage_TheListingSuppliesNameDatesAndPlace(t *testing.T) {
	lookup := &stubLookup{found: true, event: lfevents.Event{
		Name: "Synthetic Summit Japan", URL: syntheticPage,
		StartDate: "2027-03-09", EndDate: "2027-03-11", City: "Tokyo", Country: "Japan",
	}}
	// The page's markup gives a browser title and no dates, as the events site's pages do.
	x := pageExplorer(&countingFetcher{}, eventurl.EventDetails{Name: "Synthetic Summit Japan | Example Events", Location: "Somewhere"}, nil)
	x.SetEventCatalogue(lookup)

	page, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)

	assert.Equal(t, "Synthetic Summit Japan", page.identity.Name)
	assert.Equal(t, []string{"2027-03-09", "2027-03-11"}, page.identity.Dates)
	assert.Equal(t, "Tokyo, Japan", page.location)
	assert.Equal(t, "Synthetic Summit Japan 2027", audience.WithEventYear(page.identity.Name, page.identity.Dates),
		"so the edition name carries the year its registrations are stored under")
	assert.Equal(t, []string{syntheticPage}, lookup.asked)
}

// slowLookup does not answer until the caller's context ends, as a catalogue still reading a
// cold listing does; once ready is set it answers at once.
type slowLookup struct {
	event lfevents.Event
	ready bool
}

func (s *slowLookup) Lookup(ctx context.Context, _ string) (lfevents.Event, bool, error) {
	if s.ready {
		return s.event, true, nil
	}
	<-ctx.Done()
	return lfevents.Event{}, false, ctx.Err()
}

func TestReadEventPage_DoesNotKeepAReadingWhoseLookupTimedOut(t *testing.T) {
	fetcher := &countingFetcher{}
	lookup := &slowLookup{event: lfevents.Event{Name: "Synthetic Summit", URL: syntheticPage, StartDate: "2027-03-09"}}
	x := pageExplorer(fetcher, eventurl.EventDetails{Name: "Synthetic Summit"}, nil)
	x.SetEventCatalogue(lookup)
	x.lookupTimeout = 10 * time.Millisecond

	page, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err, "the page's own reading is still an answer")
	assert.Empty(t, page.identity.Dates, "the page itself gives no dates")

	lookup.ready = true
	page, err = x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
	assert.Equal(t, []string{"2027-03-09"}, page.identity.Dates, "the next reading asks the listing again")
	assert.Equal(t, 2, fetcher.calls)
}

func TestReadEventPage_DoesNotKeepAReadingWhoseLookupFailedFast(t *testing.T) {
	fetcher := &countingFetcher{}
	lookup := &stubLookup{err: lfevents.ErrUnavailable}
	x := pageExplorer(fetcher, eventurl.EventDetails{Name: "Synthetic Summit"}, nil)
	x.SetEventCatalogue(lookup)

	_, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err, "the page's own reading is still an answer")

	lookup.err = nil
	lookup.found = true
	lookup.event = lfevents.Event{Name: "Synthetic Summit", URL: syntheticPage, StartDate: "2027-03-09"}
	page, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
	assert.Equal(t, []string{"2027-03-09"}, page.identity.Dates, "a failed listing read was cached as a final miss")
	assert.Equal(t, 2, fetcher.calls)
}

func TestReadEventPage_KeepsAReadingOfAPageTheListingDoesNotHold(t *testing.T) {
	fetcher := &countingFetcher{}
	x := pageExplorer(fetcher, eventurl.EventDetails{Name: "Community Day"}, nil)
	x.SetEventCatalogue(&stubLookup{})

	for range 2 {
		_, err := x.readEventPage(context.Background(), "https://community.example.org/day/")
		require.NoError(t, err)
	}
	assert.Equal(t, 1, fetcher.calls, "a settled miss is a final answer and the reading is kept")
}

// gatedFetcher counts fetches and holds each one until release is closed.
type gatedFetcher struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (f *gatedFetcher) Fetch(context.Context, string) ([]byte, error) {
	f.calls.Add(1)
	f.entered <- struct{}{}
	<-f.release
	return []byte("<html/>"), nil
}

// The draft and its opt-in discovery ask for the same page at once: they share one fetch and one
// model call, and both get the reading.
func TestReadEventPage_ConcurrentCallersShareOneReading(t *testing.T) {
	fetcher := &gatedFetcher{entered: make(chan struct{}, 4), release: make(chan struct{})}
	llm := &stubLLM{reply: `{"eventName":"","brandShort":"SYN","eventDates":[]}`}
	x := pageExplorer(fetcher, eventurl.EventDetails{Name: "Synthetic Summit"}, llm)

	const callers = 3
	pages := make(chan eventPage, callers)
	errs := make(chan error, callers)
	var started sync.WaitGroup
	for range callers {
		started.Add(1)
		go func() {
			started.Done()
			page, err := x.readEventPage(context.Background(), syntheticPage)
			pages <- page
			errs <- err
		}()
	}
	started.Wait()
	<-fetcher.entered
	// Give the other callers time to join the read in progress before it finishes.
	time.Sleep(50 * time.Millisecond)
	close(fetcher.release)
	for range callers {
		require.NoError(t, <-errs)
		assert.Equal(t, "SYN", (<-pages).identity.BrandShort)
	}
	assert.EqualValues(t, 1, fetcher.calls.Load(), "one fetch for every caller")
	assert.Equal(t, 1, llm.called, "and one model call")
}

// A caller that gives up stops only its own wait: the shared reading finishes for the others
// and is kept.
func TestReadEventPage_ACallerThatGivesUpDoesNotAbortTheSharedReading(t *testing.T) {
	fetcher := &gatedFetcher{entered: make(chan struct{}, 4), release: make(chan struct{})}
	x := pageExplorer(fetcher, eventurl.EventDetails{Name: "Synthetic Summit"}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := x.readEventPage(ctx, syntheticPage)
		done <- err
	}()
	<-fetcher.entered
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		close(fetcher.release)
		t.Fatal("a caller that gave up was still waiting on the page fetch")
	}

	close(fetcher.release)
	require.Eventually(t, func() bool {
		_, ok := x.cachedEventPage(syntheticPage)
		return ok
	}, time.Second, 5*time.Millisecond, "the reading carried on and was kept")
	_, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
	assert.EqualValues(t, 1, fetcher.calls.Load())
}

func TestReadEventPage_APageNotInTheListingIsReadFromItsMarkup(t *testing.T) {
	x := pageExplorer(&countingFetcher{}, eventurl.EventDetails{Name: "Community Day", StartDate: "2026-05-01", Location: "Lyon, France"}, nil)
	x.SetEventCatalogue(&stubLookup{})

	page, err := x.readEventPage(context.Background(), "https://community.example.org/day/")
	require.NoError(t, err)
	assert.Equal(t, "Community Day", page.identity.Name)
	assert.Equal(t, []string{"2026-05-01"}, page.identity.Dates)
	assert.Equal(t, "Lyon, France", page.location)
}

func TestWithListing_KeepsThePagesFactsWhereTheListingHasNone(t *testing.T) {
	details := eventurl.EventDetails{Name: "Page Name", StartDate: "2026-05-01", EndDate: "2026-05-02", Location: "Lyon, France"}

	got := withListing(details, lfevents.Event{Virtual: true})
	assert.Equal(t, details, got, "an empty listing row changes nothing, and Virtual is not a place")

	got = withListing(details, lfevents.Event{Name: "Listed Name", StartDate: "2027-01-05"})
	assert.Equal(t, "Listed Name", got.Name)
	assert.Equal(t, "2027-01-05", got.StartDate)
	assert.Empty(t, got.EndDate, "the listing's dates replace the page's as a pair")
	assert.Equal(t, "Lyon, France", got.Location)
}

func TestSetEventCatalogue_IgnoresANilListing(t *testing.T) {
	x := pageExplorer(&countingFetcher{}, eventurl.EventDetails{Name: "Synthetic Summit"}, nil)
	var none *lfevents.Catalogue
	x.SetEventCatalogue(none)
	assert.Nil(t, x.events)

	_, err := x.readEventPage(context.Background(), syntheticPage)
	require.NoError(t, err)
}

// A warehouse that does not answer is not a first-time event: the draft says the past
// editions could not be checked.
func TestInterpretCustom_SaysWhenPastEditionsCouldNotBeChecked(t *testing.T) {
	portal := seoulPortal()
	srv := portal.serve(t)
	defer srv.Close()
	llm := &seqLLM{replies: []string{
		`{"eventName":"","brandShort":"SYN","eventDates":[]}`,
		`{"criteria":{"cities":[],"countries":[],"contact_location":false,"event_registered":false,"education_enrolled":true,"gate_event_history":false,"brand_short":"","property_filters":[],"speakers":null,"ambassadors":false,"education_topics":[],"page_view_urls":["events.example.org/synthetic-summit"],"registered_for":["Synthetic Summit 2025"],"label":""},"include_past_editions":true,"questions":[],"notes":[]}`,
	}}
	repo := &scopedConnReader{rows: map[string]*model.Connection{"proj-1": activeHubSpotConn(goodHubSpotCreds)}}
	builder := NewAudienceBuilder(repo, identityEncryptor{}, failingResolver{}, hubspot.WithBaseURL(srv.URL))
	x := NewAudienceExplorer(builder, &stubFetcher{body: []byte("<html/>")}, stubParser{details: eventurl.EventDetails{Name: "Synthetic Summit", StartDate: "2026-03-02"}}, llm)

	out, err := x.InterpretCustom(context.Background(), "proj-1", "", "https://events.example.org/synthetic-summit", nil)
	require.NoError(t, err)

	assert.Contains(t, out.Draft.Notes, pastEditionsUncheckedNote)
	assert.Empty(t, out.Draft.Criteria.RegisteredFor, "an edition that could not be verified is not kept")
	joined := ""
	for _, n := range out.Draft.Notes {
		joined += n + "\n"
	}
	assert.Contains(t, joined, "this event's past editions could not be looked up")
	assert.NotContains(t, joined, "no past editions were found", "an outage is not reported as a first-time event")
}
