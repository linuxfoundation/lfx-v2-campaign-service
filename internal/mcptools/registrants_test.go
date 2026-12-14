// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mcptools

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const edition = "Open Source Summit Japan 2026"

func registrantsFake(t *testing.T, row map[string]any, preview map[string]any) *fakeService {
	t.Helper()
	routes := map[string]http.HandlerFunc{
		"GET /projects/tlf/audience-builder/suppression-lists": func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, edition, r.URL.Query().Get("registrants_event"))
			rows := []map[string]any{suppressionRow("lf_global_opt_outs", "301", "LF Global Opt-Outs", "standard", int64Ptr(50000), nil)}
			if row != nil {
				rows = append(rows, row)
			}
			writeJSON(w, 200, map[string]any{"lists": rows})
		},
	}
	if preview != nil {
		routes["POST /projects/tlf/audience-builder/preview-count"] = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, preview) }
	}
	f := newFakeService(t, routes)
	f.install(0)
	return f
}

func TestGetEventRegistrantsRejectsAYearlessEditionBeforeAnyRequest(t *testing.T) {
	f := registrantsFake(t, nil, nil)
	for _, bad := range []string{"Open Source Summit Japan", "2026", ""} {
		res, _, err := handleGetEventRegistrants(context.Background(), nil, GetEventRegistrantsArgs{ProjectID: "tlf", Edition: bad})
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Contains(t, textOf(t, res), "edition must name the event and its year")
	}
	assert.Empty(t, f.calls())
}

func TestGetEventRegistrantsWillCreate(t *testing.T) {
	f := registrantsFake(t, suppressionRow("current_registrants", "", edition+" - Current Registrants", "current_registrants", nil, boolPtr(true)), nil)
	res, out, err := handleGetEventRegistrants(context.Background(), nil, GetEventRegistrantsArgs{ProjectID: "tlf", Edition: edition})
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.False(t, out.Exists)
	assert.True(t, out.WillCreate)
	assert.Equal(t, edition+" - Current Registrants", out.ListName)
	assert.Nil(t, out.Count)
	assert.Contains(t, out.Note, "nothing is created by this call")
	assert.Equal(t, indented(t, out), textOf(t, res))
	assert.Len(t, f.calls(), 1)
}

func TestGetEventRegistrantsUsesTheReportedSize(t *testing.T) {
	f := registrantsFake(t, suppressionRow("current_registrants", "777", edition+" - Current Registrants", "current_registrants", int64Ptr(812), nil), nil)
	_, out, err := handleGetEventRegistrants(context.Background(), nil, GetEventRegistrantsArgs{ProjectID: "tlf", Edition: edition})
	require.NoError(t, err)
	assert.True(t, out.Exists)
	assert.Equal(t, "777", out.ListID)
	require.NotNil(t, out.Count)
	assert.Equal(t, int64(812), *out.Count)
	assert.True(t, *out.CountExact)
	assert.Len(t, f.calls(), 1, "a reported size needs no preview-count")
}

func TestGetEventRegistrantsCountsWhenHubSpotGaveNoSize(t *testing.T) {
	f := registrantsFake(t,
		suppressionRow("current_registrants", "777", edition+" - Current Registrants", "current_registrants", nil, nil),
		map[string]any{"exact": true, "count": 640, "estimate": 640, "reason": "counted"},
	)
	_, out, err := handleGetEventRegistrants(context.Background(), nil, GetEventRegistrantsArgs{ProjectID: "tlf", Edition: edition})
	require.NoError(t, err)
	assert.True(t, out.Exists)
	require.NotNil(t, out.Count)
	assert.Equal(t, int64(640), *out.Count)
	assert.True(t, *out.CountExact)
	assert.Contains(t, out.Note, "preview_audience_count")
	calls := f.calls()
	require.Len(t, calls, 2)
	assert.Equal(t, "/projects/tlf/audience-builder/preview-count", calls[1].Path)
	var sent map[string][]string
	require.NoError(t, json.Unmarshal(calls[1].Body, &sent))
	assert.Equal(t, []string{"777"}, sent["list_ids"], "exactly the registrants list is counted")
}

func TestGetEventRegistrantsCountFalseMakesOneRequest(t *testing.T) {
	f := registrantsFake(t, suppressionRow("current_registrants", "777", edition+" - Current Registrants", "current_registrants", nil, nil), nil)
	_, out, err := handleGetEventRegistrants(context.Background(), nil, GetEventRegistrantsArgs{ProjectID: "tlf", Edition: edition, Count: boolPtr(false)})
	require.NoError(t, err)
	assert.True(t, out.Exists)
	assert.Nil(t, out.Count)
	assert.Contains(t, out.Note, "no count was read")
	assert.Len(t, f.calls(), 1)
}

func TestGetEventRegistrantsWithoutARowIsAnError(t *testing.T) {
	f := registrantsFake(t, nil, nil)
	res, _, err := handleGetEventRegistrants(context.Background(), nil, GetEventRegistrantsArgs{ProjectID: "tlf", Edition: edition})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "no current-registrants row")
	assert.Len(t, f.calls(), 1)
}

// TestGetEventRegistrantsAFailedSearchIsNotAbsence: an empty id with will_create unset means the
// service's HubSpot search failed, so whether the list exists is unknown; it must not be reported
// as "does not exist".
func TestGetEventRegistrantsAFailedSearchIsNotAbsence(t *testing.T) {
	registrantsFake(t, suppressionRow("current_registrants", "", edition+" - Current Registrants", "current_registrants", nil, nil), nil)
	res, out, err := handleGetEventRegistrants(context.Background(), nil, GetEventRegistrantsArgs{ProjectID: "tlf", Edition: edition})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, textOf(t, res), "could not tell whether")
	assert.False(t, out.Exists)
	assert.Empty(t, out.Note)
}

// TestGetEventRegistrantsCountFailureKeepsTheList: the list was found; a failed count must keep
// what the first read established, and the count request's own failure must be reported as a
// transport failure, not as the first request's 200 that could not be decoded.
func TestGetEventRegistrantsCountFailureKeepsTheList(t *testing.T) {
	f := newFakeService(t, map[string]http.HandlerFunc{
		"GET /projects/tlf/audience-builder/suppression-lists": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, 200, map[string]any{"lists": []map[string]any{
				suppressionRow("current_registrants", "777", edition+" - Current Registrants", "current_registrants", nil, nil)}})
		},
		"POST /projects/tlf/audience-builder/preview-count": func(w http.ResponseWriter, _ *http.Request) {
			// Drop the connection without an answer.
			conn, _, herr := w.(http.Hijacker).Hijack()
			require.NoError(t, herr)
			_ = conn.Close()
		},
	})
	f.install(0)
	res, out, err := handleGetEventRegistrants(context.Background(), nil, GetEventRegistrantsArgs{ProjectID: "tlf", Edition: edition})
	require.NoError(t, err)
	require.False(t, res.IsError, textOf(t, res))
	assert.True(t, out.Exists)
	assert.Equal(t, "777", out.ListID)
	assert.Nil(t, out.Count)
	assert.Contains(t, out.Note, "count could not be read")
	assert.Contains(t, out.Note, "unreachable", "no answer is a transport failure, not the lookup's 200")
	assert.NotContains(t, out.Note, "could not be decoded")
}
