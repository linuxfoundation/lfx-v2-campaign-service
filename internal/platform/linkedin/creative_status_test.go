// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// creativeStatusServer answers the creative read with read, and counts and answers each write
// with writeStatus/writeBody (0: 204).
func creativeStatusServer(t *testing.T, read string, writeStatus int, writeBody string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/creatives/urn:li:sponsoredCreative:901") {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, read)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		writes = append(writes, r.Header.Get("X-Restli-Method")+" "+string(body))
		mu.Unlock()
		if writeStatus == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(writeStatus)
		_, _ = io.WriteString(w, writeBody)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()), withRetryBaseDelay(time.Millisecond))
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), writes...)
	}
}

func TestGetCreativeState(t *testing.T) {
	for name, tc := range map[string]struct {
		read    string
		want    CreativeState
		wantErr error
	}{
		"full": {`{"id":"urn:li:sponsoredCreative:901","account":"urn:li:sponsoredAccount:123456789","campaign":"urn:li:sponsoredCampaign:777","intendedStatus":"PAUSED"}`,
			CreativeState{CreativeID: "901", CampaignID: "777", AccountID: "123456789", IntendedStatus: "PAUSED"}, nil},
		"numeric id, no account": {`{"id":901,"campaign":"urn:li:sponsoredCampaign:777","intendedStatus":"ACTIVE"}`,
			CreativeState{CreativeID: "901", CampaignID: "777", IntendedStatus: "ACTIVE"}, nil},
		"odd status shape": {`{"id":901,"campaign":"urn:li:sponsoredCampaign:777","intendedStatus":"paused!"}`,
			CreativeState{CreativeID: "901", CampaignID: "777"}, nil},
		"another creative": {`{"id":902,"campaign":"urn:li:sponsoredCampaign:777","intendedStatus":"ACTIVE"}`, CreativeState{}, ErrCreativeUnreadable},
		"no campaign":      {`{"id":901,"intendedStatus":"PAUSED"}`, CreativeState{}, ErrCreativeUnreadable},
		"null campaign":    {`{"id":901,"campaign":null,"intendedStatus":"PAUSED"}`, CreativeState{}, ErrCreativeUnreadable},
		"other urn type":   {`{"id":901,"campaign":"urn:li:sponsoredCampaignGroup:777","intendedStatus":"PAUSED"}`, CreativeState{}, ErrCreativeUnreadable},
		"duplicate keys":   {`{"id":901,"campaign":"urn:li:sponsoredCampaign:777","campaign":"urn:li:sponsoredCampaign:778"}`, CreativeState{}, ErrCreativeUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := creativeStatusServer(t, tc.read, 0, "")
			got, err := c.GetCreativeState(context.Background(), "901")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || *got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestSetCreativeIntendedStatus_SendsOnceAndClassifies(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		body        string
		want        error
		unconfirmed bool
	}{
		"applied":   {0, "", nil, false},
		"in review": {http.StatusBadRequest, `{"message":"Creative is UNDER_REVIEW and cannot be paused"}`, ErrCreativeInReview, false},
		"other 400": {http.StatusBadRequest, `{"message":"INVALID_FIELD"}`, ErrCreativeStatusRefused, false},
		"422":       {http.StatusUnprocessableEntity, `{}`, ErrCreativeStatusRefused, false},
		"429":       {http.StatusTooManyRequests, `{}`, nil, true},
		"503":       {http.StatusServiceUnavailable, `{}`, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, writes := creativeStatusServer(t, "", tc.status, tc.body)
			err := c.SetCreativeIntendedStatus(context.Background(), "901", StatusPaused)
			switch {
			case tc.want != nil && !errors.Is(err, tc.want):
				t.Fatalf("err = %v, want %v", err, tc.want)
			case tc.want == nil && !tc.unconfirmed && err != nil:
				t.Fatalf("err = %v", err)
			case IsOutcomeUnconfirmed(err) != tc.unconfirmed:
				t.Fatalf("unconfirmed = %v, want %v (%v)", IsOutcomeUnconfirmed(err), tc.unconfirmed, err)
			}
			got := writes()
			if len(got) != 1 || got[0] != `PARTIAL_UPDATE {"patch":{"$set":{"intendedStatus":"PAUSED"}}}` {
				t.Fatalf("writes = %q, want exactly one intendedStatus PARTIAL_UPDATE", got)
			}
		})
	}
}

func TestSetCreativeIntendedStatus_RefusesBadInputBeforeAnyRequest(t *testing.T) {
	c, writes := creativeStatusServer(t, "", 0, "")
	for _, tc := range []struct{ id, status string }{{"0901", StatusPaused}, {"9a", StatusPaused}, {"901", StatusDraft}} {
		if err := c.SetCreativeIntendedStatus(context.Background(), tc.id, tc.status); err == nil {
			t.Errorf("%q %q: want a refusal", tc.id, tc.status)
		}
	}
	if len(writes()) != 0 {
		t.Fatal("a refused input was sent")
	}
}

// holdingServer lists creatives 900 and 901 under campaign 777 and answers each single read from
// states; it records every write as "<path tail>=<status>".
func holdingServer(t *testing.T, states map[string]string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/creatives"):
			if finder, ok := states["finder"]; ok {
				_, _ = io.WriteString(w, finder)
				return
			}
			_, _ = io.WriteString(w, `{"elements":[{"id":"urn:li:sponsoredCreative:900"},{"id":"urn:li:sponsoredCreative:901"}],"metadata":{}}`)
		case r.Method == http.MethodGet:
			id := r.URL.Path[strings.LastIndex(r.URL.Path, ":")+1:]
			campaign := `"urn:li:sponsoredCampaign:` + states["campaign:"+id] + `"`
			if states["campaign:"+id] == "" {
				campaign = "null"
			}
			_, _ = io.WriteString(w, `{"id":`+id+`,"campaign":`+campaign+`,"intendedStatus":"`+states[id]+`"}`)
		default:
			var p struct {
				Patch struct {
					Set map[string]string `json:"$set"`
				} `json:"patch"`
			}
			_ = json.NewDecoder(r.Body).Decode(&p)
			st := p.Patch.Set["intendedStatus"] + p.Patch.Set["status"]
			mu.Lock()
			writes = append(writes, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]+"="+st)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), writes...)
	}
}

func TestActivateCampaignAndCreativesHolding(t *testing.T) {
	c, writes := holdingServer(t, map[string]string{"901": "PAUSED", "campaign:901": "777"})
	if err := c.ActivateCampaignAndCreativesHolding(context.Background(), "777", []string{"901", "555"}); err != nil {
		t.Fatalf("activate: %v", err)
	}
	got := writes()
	want := []string{"urn:li:sponsoredCreative:900=ACTIVE", "777=ACTIVE"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("writes = %v, want %v (901 held, the campaign last)", got, want)
	}
}

func TestActivateCampaignAndCreativesHolding_RefusesBeforeAnyWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		states map[string]string
		held   []string
		want   error
	}{
		"held is active":           {map[string]string{"901": "ACTIVE", "campaign:901": "777"}, []string{"901"}, ErrHeldCreativeActive},
		"every creative held":      {map[string]string{"900": "PAUSED", "901": "PAUSED", "campaign:900": "777", "campaign:901": "777"}, []string{"900", "901"}, ErrAllCreativesHeld},
		"held campaign unreported": {map[string]string{"901": "ACTIVE"}, []string{"901"}, ErrCreativeUnreadable},
		// Duplicate "elements" keys: a lenient decode keeps only the last list, which hides held 901.
		"finder page untrusted": {map[string]string{"finder": `{"elements":[{"id":"urn:li:sponsoredCreative:901"}],"elements":[{"id":"urn:li:sponsoredCreative:900"}],"metadata":{}}`, "901": "ACTIVE", "campaign:901": "777"}, []string{"901"}, nil},
		"held status unknown":   {map[string]string{"901": "", "campaign:901": "777"}, []string{"901"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			c, writes := holdingServer(t, tc.states)
			err := c.ActivateCampaignAndCreativesHolding(context.Background(), "777", tc.held)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if IsOutcomeUnconfirmed(err) {
				t.Fatalf("a refusal before any write reads as unconfirmed: %v", err)
			}
			if got := writes(); len(got) != 0 {
				t.Fatalf("writes = %v, want none", got)
			}
		})
	}
}
