// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	explore "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/dispatch"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/lfevents"
)

const wiringListing = `[{"id": 31, "name": "Synthetic Summit Japan",
  "url": "https://events.example.org/synthetic-summit-japan/",
  "date_start": "2999/03/09", "date_end": "2999/03/11",
  "location": {"city": "Tokyo", "country": "Japan", "virtual": false}}]`

// containerWithListing returns a container whose one events catalogue reads a local listing.
// The production catalogue reads the public events site through the address-guarded client,
// which a unit test must not reach and which refuses loopback, so the catalogue is seeded
// through the same sync.Once eventCatalogue uses. Everything downstream of eventCatalogue is
// the production wiring.
func containerWithListing(t *testing.T) *Container {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(wiringListing))
	}))
	t.Cleanup(srv.Close)

	c := &Container{}
	c.eventCatalogueOnce.Do(func() {
		c.eventCatalogueValue = lfevents.NewCatalogue(srv.Client(), lfevents.WithURL(srv.URL))
	})
	return c
}

// The events endpoint is served by the service newAudienceExploreService builds. The listing is
// late-bound, so a helper that skipped the binding would compile, mount and answer every request
// with "the events listing is not configured". This drives the endpoint through the helper and
// never binds the listing itself.
func TestNewAudienceExploreService_ServesTheContainersEventListing(t *testing.T) {
	c := containerWithListing(t)

	svc := c.newAudienceExploreService(nil, nil)
	res, err := svc.ListAudienceUpcomingEvents(context.Background(), &explore.ListAudienceUpcomingEventsPayload{ProjectID: "proj-1"})
	if err != nil {
		t.Fatalf("the service built by the container cannot list events: %v", err)
	}
	if len(res.Events) != 1 || res.Events[0].Name != "Synthetic Summit Japan" {
		t.Fatalf("the service did not serve the container's listing: %+v", res.Events)
	}
}

// The explorer reads an event page with the listing's name and dates only when the listing is
// bound. Without it every page silently falls back to its markup, so the binding is pinned on the
// explorer the container actually builds.
func TestNewAudienceExplorer_BindsTheContainersEventListing(t *testing.T) {
	c := containerWithListing(t)
	c.audienceBuilder = dispatch.NewAudienceBuilder(nil, nil, nil)

	explorer, ok := c.newAudienceExplorer().(*dispatch.AudienceExplorer)
	if !ok || explorer == nil {
		t.Fatalf("newAudienceExplorer did not build a *dispatch.AudienceExplorer")
	}
	if !explorer.EventCatalogueBound() {
		t.Fatal("the explorer the container builds has no events listing bound: " +
			"event pages would be read from their markup alone")
	}
}
