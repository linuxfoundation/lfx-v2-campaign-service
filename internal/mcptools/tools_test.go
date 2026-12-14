// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandlersAnswerNotConfiguredWithoutClients(t *testing.T) {
	SetClients(nil)
	res, _, err := handleListUpcomingEvents(context.Background(), nil, ListUpcomingEventsArgs{ProjectID: "tlf"})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "not configured")
}

func TestListUpcomingEventsHappyPath(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET /projects/tlf/audience-builder/events": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, eventsBody) },
	})
	f.install(0)

	res, out, err := handleListUpcomingEvents(context.Background(), nil, ListUpcomingEventsArgs{ProjectID: " tlf "})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	require.Len(t, out.Events, 1)
	assert.Equal(t, "Open Source Summit Japan", out.Events[0].Name)
	assert.Equal(t, "2026-12-08", *out.Events[0].StartDate)
	assert.False(t, out.Stale)
	assert.Equal(t, indented(t, out), textOf(t, res))
	assert.Len(t, f.calls(), 1)
}

func TestListUpcomingEventsRequiresProjectID(t *testing.T) {
	f := newFakeService(t, nil)
	f.install(0)
	res, _, _ := handleListUpcomingEvents(context.Background(), nil, ListUpcomingEventsArgs{})
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "project_id is required")
	assert.Empty(t, f.calls())
}

func TestErrorStatusesAreMappedToOperatorText(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{"401", func(w http.ResponseWriter, _ *http.Request) { writeGoaError(w, 401, "expired") }, "the configured LFX token was not accepted"},
		{"404", func(w http.ResponseWriter, _ *http.Request) { writeGoaError(w, 404, "no events site") }, "not found: no events site"},
		{"409", func(w http.ResponseWriter, _ *http.Request) { writeGoaError(w, 409, "busy") }, "conflict: busy. Do not retry blindly"},
		{"503", func(w http.ResponseWriter, _ *http.Request) { writeGoaError(w, 503, "no usable HubSpot connection") }, "service unavailable: no usable HubSpot connection"},
		{"500", func(w http.ResponseWriter, _ *http.Request) { writeGoaError(w, 500, "boom") }, "the service reported an internal error"},
		{"gateway 403 text", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(403)
			_, _ = w.Write([]byte("forbidden by heimdall"))
		}, "access denied: you need campaign_manager on this project"},
		{"gateway 502 html", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(502)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
		}, "the gateway could not reach the campaign service (HTTP 502)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeService(t, map[string]http.HandlerFunc{"GET /projects/tlf/audience-builder/events": tc.handler})
			f.install(0)
			res, _, err := handleListUpcomingEvents(context.Background(), nil, ListUpcomingEventsArgs{ProjectID: "tlf"})
			require.NoError(t, err)
			assert.True(t, res.IsError)
			got := textOf(t, res)
			assert.Contains(t, got, "failed to list upcoming events: ")
			assert.Contains(t, got, tc.want)
		})
	}
}

func TestTimeoutIsReportedWithoutTheURL(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET /projects/tlf/audience-builder/events": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
			writeJSON(w, 200, eventsBody)
		},
	})
	c := f.install(50 * time.Millisecond)
	res, _, err := handleListUpcomingEvents(context.Background(), nil, ListUpcomingEventsArgs{ProjectID: "tlf"})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	got := textOf(t, res)
	assert.Equal(t, "failed to list upcoming events: campaign service unreachable at "+c.Host()+": timeout", got)
	assert.NotContains(t, got, "/projects/")
}

func TestListAudienceListsHappyPath(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET /projects/tlf/audience-builder/lists/search": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, searchBody) },
	})
	f.install(0)

	res, out, err := handleListAudienceLists(context.Background(), nil, ListAudienceListsArgs{ProjectID: "tlf", Q: "Newsletter"})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	require.Len(t, out.Lists, 2)
	assert.Equal(t, int64(1200), *out.Lists[0].Size)
	assert.Nil(t, out.Lists[1].Size)
	assert.Equal(t, indented(t, out), textOf(t, res))
	calls := f.calls()
	require.Len(t, calls, 1)
	assert.Equal(t, "Newsletter", calls[0].Query.Get("q"))

	res, _, _ = handleListAudienceLists(context.Background(), nil, ListAudienceListsArgs{ProjectID: "tlf"})
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "q is required")
}

func TestDiscoverAudienceListsHappyPathAndURLCheck(t *testing.T) {
	body := map[string]any{
		"event": map[string]any{"event_name": "Open Source Summit Japan", "brand_short": "OSS", "event_dates": []string{"2026-12-08", "2026-12-10"}},
		"lists": []map[string]any{{
			"list_id": "201", "name": "OSS Japan 2025 Registrants", "signal": "event_registration", "size": 3400,
			"reason": "past edition's registration list", "list_type": "DYNAMIC", "hubspot_url": "https://app.hubspot.com/contacts/1/lists/201",
		}},
		"missing_signals": []string{"event_speakers"},
		"inspected":       120,
		"hidden":          4,
	}
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST /projects/tlf/audience-builder/discover": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, body) },
	})
	f.install(0)

	res, out, err := handleDiscoverAudienceLists(context.Background(), nil, DiscoverAudienceListsArgs{ProjectID: "tlf", EventURL: "https://events.linuxfoundation.org/open-source-summit-japan/"})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	require.NotNil(t, out.Event)
	assert.Equal(t, "OSS", *out.Event.BrandShort)
	require.Len(t, out.Lists, 1)
	assert.Equal(t, "event_registration", out.Lists[0].Signal)
	assert.Equal(t, []string{"event_speakers"}, out.MissingSignals)
	assert.Equal(t, int64(120), *out.Inspected)
	assert.Equal(t, indented(t, out), textOf(t, res))
	calls := f.calls()
	require.Len(t, calls, 1)
	var sent map[string]string
	require.NoError(t, json.Unmarshal(calls[0].Body, &sent))
	assert.Equal(t, "https://events.linuxfoundation.org/open-source-summit-japan/", sent["event_url"])

	res, _, _ = handleDiscoverAudienceLists(context.Background(), nil, DiscoverAudienceListsArgs{ProjectID: "tlf", EventURL: "events.linuxfoundation.org/x"})
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "event_url must be an http(s) URL")
	assert.Len(t, f.calls(), 1)
}

func TestGetAudienceSuppressionsHappyPath(t *testing.T) {
	body := map[string]any{
		"lists": []map[string]any{
			suppressionRow("lf_global_opt_outs", "301", "LF Global Opt-Outs", "standard", int64Ptr(50000), nil),
			suppressionRow("current_registrants", "", "Open Source Summit Japan 2026 - Current Registrants", "current_registrants", nil, boolPtr(true)),
		},
		"standard_list": map[string]any{"list_id": "399", "name": "LFX Standard Suppressions - tlf", "hubspot_url": "https://app.hubspot.com/contacts/1/lists/399", "size": 61000},
	}
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET /projects/tlf/audience-builder/suppression-lists": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, body) },
	})
	f.install(0)

	res, out, err := handleGetAudienceSuppressions(context.Background(), nil, GetAudienceSuppressionsArgs{
		ProjectID: "tlf", BrandShort: "OSS", EventName: "Open Source Summit Japan", RegistrantsEvent: "Open Source Summit Japan 2026",
	})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	require.Len(t, out.Lists, 2)
	assert.Equal(t, "standard", out.Lists[0].Category)
	assert.False(t, out.Lists[0].WillCreate)
	assert.True(t, out.Lists[1].WillCreate)
	require.NotNil(t, out.StandardList)
	assert.Equal(t, "399", out.StandardList.ListID)
	assert.Equal(t, indented(t, out), textOf(t, res))
	calls := f.calls()
	require.Len(t, calls, 1)
	assert.Equal(t, "OSS", calls[0].Query.Get("brand_short"))
	assert.Equal(t, "Open Source Summit Japan", calls[0].Query.Get("event_name"))
	assert.Equal(t, "Open Source Summit Japan 2026", calls[0].Query.Get("registrants_event"))

	res, _, _ = handleGetAudienceSuppressions(context.Background(), nil, GetAudienceSuppressionsArgs{ProjectID: "tlf", RegistrantsEvent: "Open Source Summit Japan"})
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "registrants_event must name the event and its year")
	assert.Len(t, f.calls(), 1)
}

func TestDescribeAudienceListsHappyPathAndBounds(t *testing.T) {
	body := map[string]any{"lists": []map[string]any{{
		"list_id": "101", "name": "TLF Newsletter", "size": 1200, "processing_type": "DYNAMIC", "hubspot_url": "https://app.hubspot.com/contacts/1/lists/101",
		"status": "described", "summary": "Contacts subscribed to the TLF newsletter.", "match": "all",
		"groups": []map[string]any{{"conditions": []string{"Newsletter subscription is TLF"}}}, "complete": true,
	}}}
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST /projects/tlf/audience-builder/lists/describe": func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, body) },
	})
	f.install(0)

	res, out, err := handleDescribeAudienceLists(context.Background(), nil, DescribeAudienceListsArgs{ProjectID: "tlf", ListIDs: []string{" 101 ", ""}})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	require.Len(t, out.Lists, 1)
	assert.Equal(t, "described", out.Lists[0].Status)
	require.Len(t, out.Lists[0].Groups, 1)
	assert.Equal(t, indented(t, out), textOf(t, res))
	calls := f.calls()
	require.Len(t, calls, 1)
	var sent map[string][]string
	require.NoError(t, json.Unmarshal(calls[0].Body, &sent))
	assert.Equal(t, []string{"101"}, sent["list_ids"])

	too := make([]string, maxDescribeLists+1)
	for i := range too {
		too[i] = "1"
	}
	res, _, _ = handleDescribeAudienceLists(context.Background(), nil, DescribeAudienceListsArgs{ProjectID: "tlf", ListIDs: too})
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "the limit is 25 per call")
	res, _, _ = handleDescribeAudienceLists(context.Background(), nil, DescribeAudienceListsArgs{ProjectID: "tlf"})
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "at least one HubSpot list id")
	assert.Len(t, f.calls(), 1)
}

func TestPreviewAudienceCountHappyPathAndBounds(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"POST /projects/tlf/audience-builder/preview-count": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"exact": false, "count": 4600, "estimate": 4600, "reason": "sum of list sizes; HubSpot gave no union"})
		},
	})
	f.install(0)

	res, out, err := handlePreviewAudienceCount(context.Background(), nil, PreviewAudienceCountArgs{ProjectID: "tlf", ListIDs: []string{"101", "201"}})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.False(t, out.Exact)
	assert.Equal(t, int64(4600), out.Count)
	assert.Equal(t, indented(t, out), textOf(t, res))

	too := make([]string, maxPreviewLists+1)
	for i := range too {
		too[i] = "1"
	}
	res, _, _ = handlePreviewAudienceCount(context.Background(), nil, PreviewAudienceCountArgs{ProjectID: "tlf", ListIDs: too})
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "the limit is 50 per call")
	assert.Len(t, f.calls(), 1)
}

func TestFindBriefHappyPathAndNotFound(t *testing.T) {
	brief := map[string]any{
		"id": "b-1", "project_id": "tlf", "program_type": "events", "event_slug": "open-source-summit-japan",
		"delivery_type": "email", "stage": "Registration Push", "status": "approved", "version": 3,
		"event_details": map[string]any{"eventName": "Open Source Summit Japan", "eventDates": []string{"2026-12-08"}},
	}
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET /projects/tlf/briefs": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("stage") == "Final Countdown" {
				writeGoaError(w, 404, "brief not found")
				return
			}
			writeJSON(w, 200, brief)
		},
	})
	f.install(0)

	res, out, err := handleFindBrief(context.Background(), nil, FindBriefArgs{ProjectID: "tlf", EventSlug: "open-source-summit-japan", DeliveryType: "email", Stage: "Registration Push"})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.Equal(t, FindBriefResult{BriefID: "b-1", EventSlug: "open-source-summit-japan", DeliveryType: "email", Stage: "Registration Push", Status: "approved", EventName: "Open Source Summit Japan", Version: 3}, out)
	assert.Equal(t, indented(t, out), textOf(t, res))
	calls := f.calls()
	require.Len(t, calls, 1)
	assert.Equal(t, "open-source-summit-japan", calls[0].Query.Get("event_slug"))
	assert.Equal(t, "email", calls[0].Query.Get("delivery_type"))
	assert.Equal(t, "Registration Push", calls[0].Query.Get("stage"))

	res, _, _ = handleFindBrief(context.Background(), nil, FindBriefArgs{ProjectID: "tlf", EventSlug: "open-source-summit-japan", DeliveryType: "email", Stage: "Final Countdown"})
	assert.True(t, res.IsError)
	assert.Equal(t, "no brief for that send yet: generate the brief in LFX One (Campaigns > Plan) first, then call find_brief again", textOf(t, res))

	res, _, _ = handleFindBrief(context.Background(), nil, FindBriefArgs{ProjectID: "tlf", EventSlug: "x", DeliveryType: "sms"})
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "delivery_type must be one of")
	assert.Len(t, f.calls(), 2)
}

// TestFindBriefLogsTheLifecycleUnderItsOwnKey: k.ok logs the HTTP status as "status"; the brief's
// lifecycle must not reuse that key, or a parser keeping the last value reads "approved".
func TestFindBriefLogsTheLifecycleUnderItsOwnKey(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET /projects/tlf/briefs": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"id": "b-1", "project_id": "tlf", "program_type": "events", "event_slug": "e",
				"delivery_type": "email", "stage": "Registration Push", "status": "approved", "version": 1})
		},
	})
	var buf bytes.Buffer
	c, err := NewClients(Config{APIURL: f.srv.URL, LFXToken: testToken}, slog.New(slog.NewJSONHandler(&buf, nil)))
	require.NoError(t, err)
	SetClients(c)
	t.Cleanup(func() { SetClients(nil) })

	_, _, err = handleFindBrief(context.Background(), nil, FindBriefArgs{ProjectID: "tlf", EventSlug: "e", DeliveryType: "email", Stage: "Registration Push"})
	require.NoError(t, err)
	line := buf.String()
	assert.Equal(t, 1, strings.Count(line, `"status":`), "one status key: the HTTP status")
	assert.Contains(t, line, `"status":200`)
	assert.Contains(t, line, `"brief_status":"approved"`)
}
