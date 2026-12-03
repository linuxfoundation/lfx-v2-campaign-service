// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"testing"

	explore "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_audience_builder"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/lfevents"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubCatalogue struct {
	events []lfevents.Event
	stale  bool
	err    error
}

func (s stubCatalogue) Upcoming(context.Context) ([]lfevents.Event, bool, error) {
	return s.events, s.stale, s.err
}

func TestListAudienceUpcomingEvents_MapsEventsAndOmitsWhatTheListingLacks(t *testing.T) {
	// No explorer: the picker needs no HubSpot connection.
	svc := NewAudienceExploreService(nil)
	svc.SetEventCatalogue(stubCatalogue{stale: true, events: []lfevents.Event{
		{ID: "31", Name: "Synthetic Summit Japan", URL: "https://events.example.org/synthetic-summit-japan/",
			StartDate: "2027-03-09", EndDate: "2027-03-11", City: "Tokyo", Country: "Japan"},
		{ID: "12", Name: "Build Day", URL: "https://events.example.org/build-day/", Virtual: true},
	}})

	res, err := svc.ListAudienceUpcomingEvents(context.Background(), &explore.ListAudienceUpcomingEventsPayload{ProjectID: "proj-1"})
	require.NoError(t, err)
	require.True(t, res.Stale)
	require.Len(t, res.Events, 2)

	first := res.Events[0]
	assert.Equal(t, "31", first.ID)
	assert.Equal(t, "Synthetic Summit Japan", first.Name)
	assert.Equal(t, "https://events.example.org/synthetic-summit-japan/", first.URL)
	require.NotNil(t, first.StartDate)
	assert.Equal(t, "2027-03-09", *first.StartDate)
	require.NotNil(t, first.City)
	assert.Equal(t, "Tokyo", *first.City)
	assert.False(t, first.Virtual)

	second := res.Events[1]
	assert.True(t, second.Virtual)
	assert.Nil(t, second.StartDate, "an optional attribute is absent, never an empty string")
	assert.Nil(t, second.EndDate)
	assert.Nil(t, second.City)
	assert.Nil(t, second.Country)
}

func TestListAudienceUpcomingEvents_AnEmptyListingIsAnEmptyArray(t *testing.T) {
	svc := NewAudienceExploreService(nil)
	svc.SetEventCatalogue(stubCatalogue{})

	res, err := svc.ListAudienceUpcomingEvents(context.Background(), &explore.ListAudienceUpcomingEventsPayload{ProjectID: "proj-1"})
	require.NoError(t, err)
	require.NotNil(t, res.Events)
	assert.Empty(t, res.Events)
}

func TestListAudienceUpcomingEvents_Answers503WithoutLeakingTheCause(t *testing.T) {
	var unavailable *explore.ConnServiceUnavailableError

	_, err := NewAudienceExploreService(nil).ListAudienceUpcomingEvents(context.Background(),
		&explore.ListAudienceUpcomingEventsPayload{ProjectID: "proj-1"})
	require.ErrorAs(t, err, &unavailable, "no listing configured")

	svc := NewAudienceExploreService(nil)
	svc.SetEventCatalogue(stubCatalogue{err: errors.New("dial tcp 10.0.0.7:443: refused")})
	_, err = svc.ListAudienceUpcomingEvents(context.Background(), &explore.ListAudienceUpcomingEventsPayload{ProjectID: "proj-1"})
	require.ErrorAs(t, err, &unavailable)
	assert.NotContains(t, unavailable.Message, "10.0.0.7")
	assert.Contains(t, unavailable.Message, "enter the event page URL")
}

func TestSetEventCatalogue_IgnoresNil(t *testing.T) {
	svc := NewAudienceExploreService(nil)
	svc.SetEventCatalogue(stubCatalogue{})
	svc.SetEventCatalogue(nil)

	_, err := svc.ListAudienceUpcomingEvents(context.Background(), &explore.ListAudienceUpcomingEventsPayload{ProjectID: "proj-1"})
	require.NoError(t, err, "a nil listing does not unset the one already bound")
}
