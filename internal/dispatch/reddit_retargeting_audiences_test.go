// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// audienceCreateDispatcher serves a create answer and records every request body.
func audienceCreateDispatcher(t *testing.T, conn *model.Connection) (*RedditDispatcher, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(b))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"data":{"id":"ca.129482487242828","name":"Visitors","type":"PIXEL_RETARGETING","status":"PENDING"}}`)
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	d := NewRedditDispatcher(fakeConnReader{conn: conn}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL))
	return d, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), bodies...) }
}

var pixelAudienceRequest = model.RedditRetargetingAudienceRequest{
	Name: "Visitors", Type: reddit.RetargetingTypePixel, LookbackWindowDays: 30, ConversionEvents: []string{"PAGE_VISIT"},
}

// TestReddit_CreateRetargetingAudience_GateAndPixel: off, the create is the lookup-unsupported
// sentinel and nothing is sent; on, a pixel audience sends the CONNECTION's conversion pixel on
// the create's account and returns the new id.
func TestReddit_CreateRetargetingAudience_GateAndPixel(t *testing.T) {
	d, sent := audienceCreateDispatcher(t, activeRedditConn(goodRedditCreds))
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvRedditAudienceCreateEnabled, flag)
		res, called, err := d.CreateRedditRetargetingAudience(context.Background(), "cncf", model.ProviderRedditAds, pixelAudienceRequest)
		if res != nil || called || !errors.Is(err, domain.ErrTargetingLookupUnsupported) {
			t.Fatalf("flag %q: (%v, %v, %v), want the unsupported sentinel and no call", flag, res, called, err)
		}
	}
	if got := sent(); len(got) != 0 {
		t.Fatalf("flag off contacted Reddit: %v", got)
	}

	t.Setenv(constants.EnvRedditAudienceCreateEnabled, "true")
	res, called, err := d.CreateRedditRetargetingAudience(context.Background(), "cncf", model.ProviderRedditAds, pixelAudienceRequest)
	if err != nil || !called {
		t.Fatalf("flag on: called=%v err=%v", called, err)
	}
	if res.AccountID != "t2_acct" || res.ID != "ca.129482487242828" || res.Status != "PENDING" {
		t.Errorf("result = %+v", res)
	}
	got := sent()
	if len(got) != 1 || !strings.HasPrefix(got[0], "POST /api/v3/ad_accounts/t2_acct/custom_audiences ") ||
		!strings.Contains(got[0], `"pixel_ids":["t2_pixel"]`) {
		t.Errorf("requests = %v, want one POST carrying the connection's pixel", got)
	}
}

// TestReddit_CreateRetargetingAudience_LocalRefusalsSendNothing: invalid input and a pixel audience
// on a connection with no pixel are refused before Reddit, and are not counted as calls.
func TestReddit_CreateRetargetingAudience_LocalRefusalsSendNothing(t *testing.T) {
	t.Setenv(constants.EnvRedditAudienceCreateEnabled, "true")
	noPixel := activeRedditConn(goodRedditCreds)
	noPixel.ProviderConfig = map[string]string{}
	bad := pixelAudienceRequest
	bad.LookbackWindowDays = 91
	for name, tc := range map[string]struct {
		conn *model.Connection
		in   model.RedditRetargetingAudienceRequest
		want error
	}{
		"invalid input": {activeRedditConn(goodRedditCreds), bad, reddit.ErrRetargetingAudienceInvalid},
		"no pixel":      {noPixel, pixelAudienceRequest, reddit.ErrConnectionPixelMissing},
	} {
		t.Run(name, func(t *testing.T) {
			d, sent := audienceCreateDispatcher(t, tc.conn)
			res, called, err := d.CreateRedditRetargetingAudience(context.Background(), "cncf", model.ProviderRedditAds, tc.in)
			if res != nil || called || !errors.Is(err, tc.want) {
				t.Fatalf("(%v, %v, %v), want %v and no call", res, called, err, tc.want)
			}
			if got := sent(); len(got) != 0 {
				t.Errorf("contacted Reddit: %v", got)
			}
		})
	}
}

// TestReddit_CreateRetargetingAudience_UnaddressableAccountSendsNothing: an account id the client
// would refuse is refused by the dispatcher first, as a connection defect, and not counted as a call.
func TestReddit_CreateRetargetingAudience_UnaddressableAccountSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvRedditAudienceCreateEnabled, "true")
	bad := activeRedditConn(goodRedditCreds)
	bad.AccountID = "t2_acct/../x"
	d, sent := audienceCreateDispatcher(t, bad)
	res, called, err := d.CreateRedditRetargetingAudience(context.Background(), "cncf", model.ProviderRedditAds, pixelAudienceRequest)
	if res != nil || called || !errors.Is(err, domain.ErrConnectionNotUsable) || !errors.Is(err, reddit.ErrInvalidAccountID) ||
		errors.Is(err, domain.ErrSystemConnectionNotUsable) {
		t.Fatalf("(%v, %v, %v), want a project connection defect and no call", res, called, err)
	}
	if got := sent(); len(got) != 0 {
		t.Errorf("contacted Reddit: %v", got)
	}
}

// TestReddit_CreateRetargetingAudience_SystemRowDefects: on the LF system credential, a missing
// pixel and an unaddressable account id are the system connection's defects
// (ErrSystemConnectionNotUsable), so the caller is not told to repair a project connection.
func TestReddit_CreateRetargetingAudience_SystemRowDefects(t *testing.T) {
	t.Setenv(constants.EnvRedditAudienceCreateEnabled, "true")
	noPixel := activeRedditConn(goodRedditCreds)
	noPixel.ProviderConfig = map[string]string{}
	badAccount := activeRedditConn(goodRedditCreds)
	badAccount.AccountID = "t2_acct/../x"
	for name, tc := range map[string]struct {
		sys  *model.Connection
		want error
	}{
		"no pixel":    {noPixel, reddit.ErrConnectionPixelMissing},
		"bad account": {badAccount, reddit.ErrInvalidAccountID},
	} {
		t.Run(name, func(t *testing.T) {
			d := NewRedditDispatcher(systemScopedConnReader{sys: tc.sys}, identityEncryptor{},
				reddit.WithBaseURL("http://127.0.0.1:0/api/v3"), reddit.WithTokenURL("http://127.0.0.1:0/token"))
			res, called, err := d.CreateRedditRetargetingAudience(context.Background(), "cncf", model.ProviderRedditAds, pixelAudienceRequest)
			if res != nil || called || !errors.Is(err, domain.ErrSystemConnectionNotUsable) || !errors.Is(err, tc.want) {
				t.Fatalf("(%v, %v, %v), want ErrSystemConnectionNotUsable wrapping %v and no call", res, called, err, tc.want)
			}
		})
	}
}
