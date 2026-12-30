// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
)

// TestOptionalSuppressionLists_SearchesNoStandardTerm: the caller already read the standard set
// strictly, so the nine standard searches and the standing list lookup must not run again.
func TestOptionalSuppressionLists_SearchesNoStandardTerm(t *testing.T) {
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == hubSpotTokenInfoPath {
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
			return
		}
		var body struct {
			Query string `json:"query"`
		}
		assert.Equal(t, "/crm/v3/lists/search", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		mu.Lock()
		queries = append(queries, body.Query)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"lists":[
			{"listId":"1","name":"CNCF Global Opt-Outs","objectTypeId":"0-1"},
			{"listId":"2","name":"Synthetic Summit Suppression","objectTypeId":"0-1"}],"hasMore":false,"offset":0}`)
	}))
	defer srv.Close()

	rows, err := describeExplorer(srv.URL).OptionalSuppressionLists(context.Background(), "proj-1", "CNCF", "Synthetic Summit")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, audience.SuppressionCategoryBrand, rows[0].Category)
	assert.Equal(t, "1", rows[0].ListID)
	assert.Equal(t, audience.SuppressionCategoryEvent, rows[1].Category)
	assert.Equal(t, "2", rows[1].ListID)

	want := append([]string{audience.BrandOptOutProbe("CNCF")}, audience.EventSuppressionProbes("Synthetic Summit")...)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, want, queries)
}

// TestOptionalSuppressionLists_ARefusedConnectionIsAnError: reading it as "no brand or event list"
// would hide a revoked credential.
func TestOptionalSuppressionLists_ARefusedConnectionIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == hubSpotTokenInfoPath {
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"status":"error","message":"forbidden"}`)
	}))
	defer srv.Close()

	_, err := describeExplorer(srv.URL).OptionalSuppressionLists(context.Background(), "proj-1", "CNCF", "")
	require.Error(t, err)
}

// TestDescribeLists_KeepsTheObjectType: a company list is described like any other, and says it is
// not a contact list; one whose type HubSpot left out is not called one.
func TestDescribeLists_KeepsTheObjectType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case hubSpotTokenInfoPath:
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
		case "/crm/v3/lists/1":
			_, _ = io.WriteString(w, `{"list":{"listId":"1","name":"Contacts","processingType":"MANUAL","objectTypeId":"0-1"}}`)
		case "/crm/v3/lists/2":
			_, _ = io.WriteString(w, `{"list":{"listId":"2","name":"Companies","processingType":"MANUAL","objectTypeId":"0-2"}}`)
		case "/crm/v3/lists/3":
			_, _ = io.WriteString(w, `{"list":{"listId":"3","name":"Untyped","processingType":"MANUAL"}}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	got, err := describeExplorer(srv.URL).DescribeLists(context.Background(), "proj-1", []string{"1", "2", "3"})
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.False(t, got[0].NotContactList())
	assert.True(t, got[1].NotContactList())
	assert.Equal(t, "0-2", got[1].ObjectTypeID)
	assert.False(t, got[2].NotContactList())
}
