// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// adGroupStatusServer answers the ad group read with rows and adGroups:mutate with mutateStatus
// and mutateBody, recording the mutate bodies.
func adGroupStatusServer(t *testing.T, rows []string, mutateStatus int, mutateBody string) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		mutates []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if writeAccountsToken(w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "adGroups:mutate") {
			mu.Lock()
			mutates = append(mutates, string(body))
			mu.Unlock()
			if mutateStatus != 0 {
				w.WriteHeader(mutateStatus)
			}
			_, _ = io.WriteString(w, mutateBody)
			return
		}
		_, _ = io.WriteString(w, `{"results":[`+strings.Join(rows, ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), mutates...)
	}
}

func adGroupStatusRow(campaign, group, status string) string {
	return `{"campaign":{"id":"` + campaign + `"},"adGroup":{"id":"` + group + `","name":"G","status":"` + status + `"}}`
}

func TestListCampaignAdGroups(t *testing.T) {
	srv, _ := adGroupStatusServer(t, []string{adGroupStatusRow("555", "11", "ENABLED"), adGroupStatusRow("555", "12", "REMOVED")}, 0, "")
	got, err := newAccountsTestClient(t, srv).ListCampaignAdGroups(context.Background(), "555")
	if err != nil || len(got) != 2 || got[0].ID != "11" || got[0].Status != "ENABLED" || got[1].Status != "REMOVED" {
		t.Fatalf("got %+v, %v", got, err)
	}
	for name, rows := range map[string][]string{
		"another campaign": {adGroupStatusRow("556", "11", "ENABLED")},
		"non-numeric id":   {adGroupStatusRow("555", "1x", "ENABLED")},
		"duplicate":        {adGroupStatusRow("555", "11", "ENABLED"), adGroupStatusRow("555", "11", "PAUSED")},
	} {
		srv, _ := adGroupStatusServer(t, rows, 0, "")
		if _, err := newAccountsTestClient(t, srv).ListCampaignAdGroups(context.Background(), "555"); err == nil {
			t.Errorf("%s: want the read refused", name)
		}
	}
}

func TestUpdateAdGroupStatus(t *testing.T) {
	t.Run("one status-only mutate, confirmed by name", func(t *testing.T) {
		srv, mutates := adGroupStatusServer(t, nil, 0, `{"results":[{"resourceName":"customers/1234567890/adGroups/11"}]}`)
		if err := newAccountsTestClient(t, srv).UpdateAdGroupStatus(context.Background(), "11", StatusPaused); err != nil {
			t.Fatalf("UpdateAdGroupStatus: %v", err)
		}
		m := mutates()
		if len(m) != 1 || !strings.Contains(m[0], `"resourceName":"customers/1234567890/adGroups/11"`) ||
			!strings.Contains(m[0], `"status":"PAUSED"`) || !strings.Contains(m[0], `"updateMask":"status"`) {
			t.Fatalf("mutates = %v", m)
		}
	})
	t.Run("a 2xx that names another group is unconfirmed", func(t *testing.T) {
		srv, _ := adGroupStatusServer(t, nil, 0, `{"results":[{"resourceName":"customers/1234567890/adGroups/12"}]}`)
		err := newAccountsTestClient(t, srv).UpdateAdGroupStatus(context.Background(), "11", StatusPaused)
		if !IsOutcomeUnconfirmed(err) {
			t.Fatalf("err = %v, want unconfirmed", err)
		}
	})
	t.Run("a definite 400 is refused", func(t *testing.T) {
		srv, _ := adGroupStatusServer(t, nil, http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
		err := newAccountsTestClient(t, srv).UpdateAdGroupStatus(context.Background(), "11", StatusEnabled)
		if !errors.Is(err, ErrAdGroupStatusRefused) || IsOutcomeUnconfirmed(err) {
			t.Fatalf("err = %v, want a definite refusal", err)
		}
	})
	t.Run("bad input never reaches Google", func(t *testing.T) {
		srv, mutates := adGroupStatusServer(t, nil, 0, "")
		c := newAccountsTestClient(t, srv)
		if c.UpdateAdGroupStatus(context.Background(), "1x", StatusPaused) == nil || c.UpdateAdGroupStatus(context.Background(), "11", "REMOVED") == nil || len(mutates()) != 0 {
			t.Fatal("want a non-numeric id and an unsupported status refused locally")
		}
	})
}
