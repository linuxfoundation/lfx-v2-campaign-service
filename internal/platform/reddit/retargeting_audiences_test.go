// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

// Response bodies follow Reddit's published v3 OpenAPI document (create_custom_audience:
// {"data": CustomAudience}). They prove this client's handling of that shape, not that Reddit
// sends it; retargeting_audiences.go records that.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

type audienceCreateStub struct {
	mu     sync.Mutex
	calls  int
	method string
	path   string
	body   []byte
}

func (s *audienceCreateStub) snapshot() (int, string, string, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, s.method, s.path, s.body
}

// audienceCreateClient serves status and body on every request and records what it got.
func audienceCreateClient(t *testing.T, account AccountConfig, status int, body string) (*Client, *audienceCreateStub) {
	t.Helper()
	stub := &audienceCreateStub{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		stub.mu.Lock()
		stub.calls++
		stub.method, stub.path, stub.body = r.Method, r.URL.Path, b
		stub.mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(tokenHandlerReturning("tok"))
	t.Cleanup(tok.Close)
	return NewClient(testCreds, account, WithBaseURL(api.URL+"/api/v3"), WithTokenURL(tok.URL),
		WithNowFunc(fixedRedditClock()), withRetryBaseDelay(tinyBackoff)), stub
}

var pixelAccount = AccountConfig{AccountID: "t2_acct", ConversionPixelID: "t2_pixel1"}

func validPixelAudience() RetargetingAudience {
	return RetargetingAudience{Name: "  Site visitors 30d ", Type: RetargetingTypePixel, LookbackWindowDays: 30, ConversionEvents: []string{"PAGE_VISIT", "SIGN_UP"}}
}

func validEngagementAudience() RetargetingAudience {
	return RetargetingAudience{Name: "Engagers", Type: RetargetingTypeEngagement, LookbackWindowDays: 180,
		TrackingTypes: []string{"CLICKS", "UPVOTES"}, CampaignIDs: []string{"1227626377556566459", "1227626377556566460"}}
}

func TestCreateRetargetingAudience_PixelSendsTheConnectionsPixel(t *testing.T) {
	c, stub := audienceCreateClient(t, pixelAccount, 200,
		`{"data":{"id":"ca.129482487242828","name":"Site visitors 30d","type":"PIXEL_RETARGETING","status":"PENDING"}}`)
	got, err := c.CreateRetargetingAudience(context.Background(), validPixelAudience())
	if err != nil {
		t.Fatalf("CreateRetargetingAudience: %v", err)
	}
	if got.ID != "ca.129482487242828" || got.Name != "Site visitors 30d" || got.Type != RetargetingTypePixel || got.Status != "PENDING" {
		t.Errorf("got %+v", got)
	}
	calls, method, path, body := stub.snapshot()
	if calls != 1 || method != http.MethodPost || path != "/api/v3/ad_accounts/t2_acct/custom_audiences" {
		t.Fatalf("calls=%d %s %s", calls, method, path)
	}
	var sent map[string]any
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatal(err)
	}
	want := `{"data":{"name":"Site visitors 30d","pixel_audience_config":{"lookback_window_days":30,"pixel_ids":["t2_pixel1"],"targetings":["PAGE_VISIT","SIGN_UP"]},"type":"PIXEL_RETARGETING"}}`
	if b, _ := json.Marshal(sent); string(b) != want {
		t.Errorf("body = %s\nwant   %s", b, want)
	}
}

func TestCreateRetargetingAudience_EngagementBody(t *testing.T) {
	c, stub := audienceCreateClient(t, AccountConfig{AccountID: "t2_acct"}, 200, `{"data":{"id":"67547345732543"}}`)
	got, err := c.CreateRetargetingAudience(context.Background(), validEngagementAudience())
	if err != nil {
		t.Fatalf("CreateRetargetingAudience: %v", err)
	}
	// Reddit echoed no name or type: what was sent stands in.
	if got.ID != "67547345732543" || got.Name != "Engagers" || got.Type != RetargetingTypeEngagement || got.Status != "" {
		t.Errorf("got %+v", got)
	}
	_, _, _, body := stub.snapshot()
	var sent map[string]any
	_ = json.Unmarshal(body, &sent)
	want := `{"data":{"engagement_audience_config":{"campaign_ids":["1227626377556566459","1227626377556566460"],"lookback_window_days":180,"tracking_types":["CLICKS","UPVOTES"]},"name":"Engagers","type":"ENGAGEMENT_RETARGETING"}}`
	if b, _ := json.Marshal(sent); string(b) != want {
		t.Errorf("body = %s\nwant   %s", b, want)
	}
}

func TestNormalizeRetargetingAudience_RefusesEveryRule(t *testing.T) {
	pixel := validPixelAudience
	eng := validEngagementAudience
	tooMany := make([]string, MaxEngagementCampaignIDs+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i + 1)
	}
	cases := map[string]func() RetargetingAudience{
		"blank name": func() RetargetingAudience { a := pixel(); a.Name = "   "; return a },
		"long name": func() RetargetingAudience {
			a := pixel()
			a.Name = strings.Repeat("é", MaxRetargetingAudienceNameLen+1)
			return a
		},
		"control in name":       func() RetargetingAudience { a := pixel(); a.Name = "a\nb"; return a },
		"invalid utf8 name":     func() RetargetingAudience { a := pixel(); a.Name = "a\xffb"; return a },
		"unknown type":          func() RetargetingAudience { a := pixel(); a.Type = "CUSTOMER_LIST"; return a },
		"pixel lookback 0":      func() RetargetingAudience { a := pixel(); a.LookbackWindowDays = 0; return a },
		"pixel lookback 91":     func() RetargetingAudience { a := pixel(); a.LookbackWindowDays = 91; return a },
		"no events":             func() RetargetingAudience { a := pixel(); a.ConversionEvents = nil; return a },
		"CUSTOM event":          func() RetargetingAudience { a := pixel(); a.ConversionEvents = []string{"CUSTOM"}; return a },
		"lowercase event":       func() RetargetingAudience { a := pixel(); a.ConversionEvents = []string{"page_visit"}; return a },
		"repeated event":        func() RetargetingAudience { a := pixel(); a.ConversionEvents = []string{"LEAD", "LEAD"}; return a },
		"pixel with campaigns":  func() RetargetingAudience { a := pixel(); a.CampaignIDs = []string{"1"}; return a },
		"pixel with tracking":   func() RetargetingAudience { a := pixel(); a.TrackingTypes = []string{"CLICKS"}; return a },
		"engagement lookback":   func() RetargetingAudience { a := eng(); a.LookbackWindowDays = 181; return a },
		"engagement with event": func() RetargetingAudience { a := eng(); a.ConversionEvents = []string{"LEAD"}; return a },
		"no tracking types":     func() RetargetingAudience { a := eng(); a.TrackingTypes = nil; return a },
		"unknown tracking type": func() RetargetingAudience { a := eng(); a.TrackingTypes = []string{"SHARES"}; return a },
		"no campaigns":          func() RetargetingAudience { a := eng(); a.CampaignIDs = nil; return a },
		"too many campaigns":    func() RetargetingAudience { a := eng(); a.CampaignIDs = tooMany; return a },
		"campaign id shape":     func() RetargetingAudience { a := eng(); a.CampaignIDs = []string{"1/../2"}; return a },
		"padded campaign id":    func() RetargetingAudience { a := eng(); a.CampaignIDs = []string{" 1"}; return a },
		"repeated campaign":     func() RetargetingAudience { a := eng(); a.CampaignIDs = []string{"1", "1"}; return a },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizeRetargetingAudience(mk()); !errors.Is(err, ErrRetargetingAudienceInvalid) {
				t.Fatalf("err = %v, want ErrRetargetingAudienceInvalid", err)
			}
		})
	}
}

// TestCreateRetargetingAudience_RefusalsSendNothing: an invalid input, an unusable account id and
// a pixel audience on a connection without a pixel never reach Reddit. The refusal text holds no
// caller value.
func TestCreateRetargetingAudience_RefusalsSendNothing(t *testing.T) {
	secretName := func() RetargetingAudience {
		a := validPixelAudience()
		a.Name = "SECRET\x01"
		return a
	}
	for name, tc := range map[string]struct {
		account AccountConfig
		in      RetargetingAudience
		want    error
	}{
		"invalid input":   {pixelAccount, secretName(), ErrRetargetingAudienceInvalid},
		"no pixel":        {AccountConfig{AccountID: "t2_acct"}, validPixelAudience(), ErrConnectionPixelMissing},
		"malformed pixel": {AccountConfig{AccountID: "t2_acct", ConversionPixelID: "t2/x"}, validPixelAudience(), ErrConnectionPixelMissing},
		"bad account":     {AccountConfig{AccountID: "t2/acct", ConversionPixelID: "t2_p"}, validPixelAudience(), nil},
	} {
		t.Run(name, func(t *testing.T) {
			c, stub := audienceCreateClient(t, tc.account, 200, `{"data":{"id":"1"}}`)
			_, err := c.CreateRetargetingAudience(context.Background(), tc.in)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the error echoes the caller's name: %v", err)
			}
			if calls, _, _, _ := stub.snapshot(); calls != 0 {
				t.Errorf("sent %d requests, want none", calls)
			}
		})
	}
}

// TestCreateRetargetingAudience_UnbelievableSuccessIsUnconfirmed: a 2xx without a usable id is an
// error saying the audience may exist, never a success.
func TestCreateRetargetingAudience_UnbelievableSuccessIsUnconfirmed(t *testing.T) {
	for name, body := range map[string]string{
		"no data":        `{}`,
		"null data":      `{"data":null}`,
		"data a list":    `{"data":[{"id":"1"}]}`,
		"no id":          `{"data":{"name":"x"}}`,
		"numeric id":     `{"data":{"id":123}}`,
		"id with slash":  `{"data":{"id":"ca/1"}}`,
		"trailing dot":   `{"data":{"id":"ca."}}`,
		"padded id":      `{"data":{"id":" 1"}}`,
		"repeated id":    `{"data":{"id":"1","id":"2"}}`,
		"repeated data":  `{"data":{"id":"1"},"data":{"id":"2"}}`,
		"overlong id":    `{"data":{"id":"` + strings.Repeat("1", 65) + `"}}`,
		"not json":       `<html>`,
		"empty response": ``,
	} {
		t.Run(name, func(t *testing.T) {
			c, stub := audienceCreateClient(t, pixelAccount, 200, body)
			got, err := c.CreateRetargetingAudience(context.Background(), validPixelAudience())
			if err == nil || got != nil {
				t.Fatalf("got (%+v, %v), want an error", got, err)
			}
			if !errors.Is(err, ErrRetargetingAudienceUnconfirmed) && !IsOutcomeUnconfirmed(err) {
				t.Errorf("err = %v, want it reported as unconfirmed", err)
			}
			if calls, _, _, _ := stub.snapshot(); calls != 1 {
				t.Errorf("calls = %d, want exactly one POST", calls)
			}
		})
	}
}

// TestCreateRetargetingAudience_FailuresAreNotRetriedAndNeverEchoTheBody: a 429 is not retried (a
// retry could make a second audience) and is unconfirmed; a 400 is definite and carries only the
// identifier-shaped reason; Reddit's message never appears.
func TestCreateRetargetingAudience_FailuresAreNotRetriedAndNeverEchoTheBody(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		unconfirmed bool
	}{
		"throttled": {http.StatusTooManyRequests, true},
		"5xx":       {http.StatusBadGateway, true},
		"refused":   {http.StatusBadRequest, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, stub := audienceCreateClient(t, pixelAccount, tc.status,
				`{"error":{"code":"INVALID_INPUT","message":"pixel t2_pixel1 SECRET-TEXT","fields":[{"field":"pixel_ids","message":"SECRET-TEXT"}]}}`)
			_, err := c.CreateRetargetingAudience(context.Background(), validPixelAudience())
			if err == nil {
				t.Fatal("want an error")
			}
			if calls, _, _, _ := stub.snapshot(); calls != 1 {
				t.Errorf("calls = %d, want exactly one POST", calls)
			}
			if got := IsOutcomeUnconfirmed(err); got != tc.unconfirmed {
				t.Errorf("IsOutcomeUnconfirmed = %v, want %v", got, tc.unconfirmed)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the error echoes Reddit's message: %v", err)
			}
			if status, ok := domain.UpstreamStatus(err); !ok || status != tc.status {
				t.Errorf("UpstreamStatus = %d, %v", status, ok)
			}
			if tc.status == http.StatusBadRequest {
				if r, ok := domain.UpstreamReason(err); !ok || !strings.Contains(r, "pixel_ids") {
					t.Errorf("UpstreamReason = %q, %v; want the refused field named", r, ok)
				}
			}
		})
	}
}
