// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// campaignBodyRecorder wraps a cascade handler and keeps the campaigns:mutate body, handing the
// request on unchanged. The mutex is the handoff between the server goroutine and the test.
func campaignBodyRecorder(next http.HandlerFunc) (http.HandlerFunc, func() string) {
	var (
		mu   sync.Mutex
		body string
	)
	h := func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "campaigns:mutate") {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			body = string(b)
			mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		next(w, r)
	}
	return h, func() string {
		mu.Lock()
		defer mu.Unlock()
		return body
	}
}

// Display, Performance Max and Video each build their own campaign create struct, so the Search
// and Demand Gen cases say nothing about them (Google Ads review finding I8). Each is driven with
// GeoTargetType empty and presence-or-interest, and the campaigns:mutate body must carry the
// matching positiveGeoTargetType.
func TestCreateCampaign_GeoTargetTypeReachesEveryOtherChannel(t *testing.T) {
	type channel struct {
		name   string
		server func(t *testing.T) http.HandlerFunc
		create func(c *Client, srvURL, geoType string) error
	}
	channels := []channel{
		{
			name: "display",
			server: func(t *testing.T) http.HandlerFunc {
				budgetH, _ := capturedMutate(1, displayBudgetResource)
				campaignH, _ := capturedMutate(1, displayCampaignResource)
				adGroupH, _ := capturedMutate(1, displayAdGroupResource)
				assetH, _ := displayAssets()
				adH, _ := capturedMutate(1, displayAdResource)
				images := displayImages(t)
				return func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasSuffix(r.URL.Path, "campaignBudgets:mutate"):
						budgetH(w, r)
					case strings.HasSuffix(r.URL.Path, "campaigns:mutate"):
						campaignH(w, r)
					default:
						displayCascade(t, images, adGroupH, assetH, adH)(w, r)
					}
				}
			},
			create: func(c *Client, srvURL, geoType string) error {
				in := displayInput(srvURL)
				in.GeoTargetType = geoType
				_, err := c.CreateDisplayCampaign(context.Background(), in)
				return err
			},
		},
		{
			name: "performance-max",
			server: func(t *testing.T) http.HandlerFunc {
				assetH, _ := okPMaxAssets()
				groupH, _ := okPMaxGroup()
				return pmaxCascade(t, pmaxImages(t), assetH, groupH)
			},
			create: func(c *Client, srvURL, geoType string) error {
				in := demandGenInput()
				in.PerformanceMaxCreative = pmaxCreativeAt(srvURL)
				in.GeoTargetType = geoType
				_, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
				return err
			},
		},
		{
			name: "video",
			server: func(t *testing.T) http.HandlerFunc {
				budgetH, _ := capturedMutate(1, videoBudgetResource)
				campaignH, _ := capturedMutate(1, videoCampaignResource)
				adGroupH, _ := capturedMutate(1, videoAdGroupResource)
				assetH, _ := capturedMutate(1, videoAssetResource)
				adH, _ := capturedMutate(1, videoAdResource)
				return func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasSuffix(r.URL.Path, "campaignBudgets:mutate"):
						budgetH(w, r)
					case strings.HasSuffix(r.URL.Path, "campaigns:mutate"):
						campaignH(w, r)
					default:
						videoCascade(t, adGroupH, assetH, adH)(w, r)
					}
				}
			},
			create: func(c *Client, _ string, geoType string) error {
				in := videoInput()
				in.GeoTargetType = geoType
				_, err := c.createVideoCampaignCascade(context.Background(), in)
				return err
			},
		},
	}
	for _, ch := range channels {
		for geoType, want := range map[string]string{"": geoTargetPresence, GeoTargetTypePresenceOrInterest: geoTargetPresenceOrInterest} {
			t.Run(ch.name+"/"+geoType, func(t *testing.T) {
				h, readBody := campaignBodyRecorder(ch.server(t))
				srv := demandGenTLSServer(t, h)
				if err := ch.create(demandGenClient(t, srv), srv.URL, geoType); err != nil {
					t.Fatalf("create: %v", err)
				}
				if body := readBody(); !strings.Contains(body, `"positiveGeoTargetType":"`+want+`"`) {
					t.Errorf("campaigns:mutate body does not carry positiveGeoTargetType %s:\n%s", want, body)
				}
			})
		}
	}
}
