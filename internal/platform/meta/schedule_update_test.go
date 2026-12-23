// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func newEndDateClient(baseURL string) *Client {
	return NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_777"},
		WithBaseURL(baseURL), withRetryBaseDelay(time.Millisecond))
}

func TestAdSetEndTime(t *testing.T) {
	got, err := AdSetEndTime("2027-03-31")
	if err != nil || !got.Equal(time.Date(2027, 3, 31, 23, 59, 59, 0, time.UTC)) {
		t.Fatalf("AdSetEndTime = %v, %v", got, err)
	}
	for _, bad := range []string{"", "2027-02-30", "2027-3-1", "31/03/2027", "2027-03-31T00:00:00Z", " 2027-03-31"} {
		if _, err := AdSetEndTime(bad); !errors.Is(err, ErrInvalidEndDate) {
			t.Errorf("%q: want ErrInvalidEndDate, got %v", bad, err)
		}
	}
}

func TestUpdateAdSetEndDate_Classification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		refused     bool
		unconfirmed bool
	}{
		{"invalid parameter", 400, `{"error":{"message":"x","code":100,"error_subcode":1487793}}`, true, false},
		{"object missing says nothing about the date", 400, `{"error":{"message":"x","code":100,"error_subcode":33}}`, false, false},
		{"expired token", 400, `{"error":{"message":"x","code":190}}`, false, false},
		{"permission", 403, `{"error":{"message":"x","code":200}}`, false, false},
		{"throttle as a 400", 400, `{"error":{"message":"x","code":17}}`, false, true},
		{"429", 429, `{"error":{"message":"x","code":100}}`, false, true},
		{"transient invalid parameter", 400, `{"error":{"message":"x","code":100,"is_transient":true}}`, false, true},
		{"duplicated code", 400, `{"error":{"message":"x","code":1,"code":100}}`, false, true},
		{"service unavailable as a 400", 400, `{"error":{"message":"x","code":2}}`, false, true},
		{"HTML 400", 400, `<html>bad gateway</html>`, false, true},
		{"408", 408, `{"error":{"message":"x","code":100}}`, false, true},
		{"2xx that denies success", 200, `{"success":false}`, false, true},
		{"2xx that confirms nothing", 200, `{}`, false, true},
		{"5xx", 500, `{"error":{"message":"x","code":100}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			err := newEndDateClient(srv.URL).UpdateAdSetEndDate(context.Background(), "777", "2027-03-31")
			if err == nil {
				t.Fatal("want an error")
			}
			if got := errors.Is(err, ErrScheduleRefused); got != tc.refused {
				t.Errorf("ErrScheduleRefused = %v, want %v (%v)", got, tc.refused, err)
			}
			if got := ClassifyAdSetWrite(err) == AdSetWriteUnconfirmed; got != tc.unconfirmed {
				t.Errorf("unconfirmed = %v, want %v (%v)", got, tc.unconfirmed, err)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("the write must be sent once, got %d", n)
			}
		})
	}
}

func TestUpdateAdSetEndDate_BadInputSendsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("no request may be sent") }))
	defer srv.Close()
	c := newEndDateClient(srv.URL)
	if err := c.UpdateAdSetEndDate(context.Background(), "7/../x", "2027-03-31"); !errors.Is(err, ErrInvalidAdSetID) {
		t.Errorf("ad set id: %v", err)
	}
	if err := c.UpdateAdSetEndDate(context.Background(), "777", "soon"); !errors.Is(err, ErrInvalidEndDate) {
		t.Errorf("end date: %v", err)
	}
}
