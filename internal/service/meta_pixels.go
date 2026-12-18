// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// MetaPixelReader is an OPTIONAL dispatcher capability: list the pixels of the Meta ad account a
// create for the project uses (#834). Type-asserted like MetaCustomAudienceReader.
//
// A successful call MUST return a result with a NON-NIL Pixels slice. called reports whether Meta
// was actually contacted.
type MetaPixelReader interface {
	ListMetaPixels(ctx context.Context, projectID string, platform model.Provider) (res *model.MetaPixels, called bool, err error)
}

const opListMetaPixels = "list_meta_pixels"

// metaPixelsCallTimeout bounds the pixel read: up to five sequential Graph pages.
const metaPixelsCallTimeout = 30 * time.Second

// ReadMetaPixels lists the pixels of the Meta ad account a create for the project uses, through the
// platform's dispatcher. A pure read; nothing is persisted.
//
// Like ReadMetaCustomAudiences, it is NOT refused on a shared-tenancy platform: the answer holds
// EVERY foundation's pixels, which is why the gateway admits only global_marketing_ops of the
// project to this route.
func (o *Orchestrator) ReadMetaPixels(ctx context.Context, projectID string, platform model.Provider) (*model.MetaPixels, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	r, ok := d.(MetaPixelReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaPixelsCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := r.ListMetaPixels(callCtx, projectID, platform)
	// Recorded only when Meta was reached: a local refusal sent nothing.
	if called {
		o.recordUpstream(ctx, platform, opListMetaPixels, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil || res.Pixels == nil {
		return nil, fmt.Errorf("%s pixel reader returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdsPixelLookup is the pixel read's descriptor for the shared connection-state arms
// (classifyTargetingLookupError); the remedy is metaAdsCustomAudienceLookup's.
var metaAdsPixelLookup = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "pixel lookup",
}

// ListMetaPixels lists the pixels of the Meta ad account a create for this project uses, for the
// metaConfig.pixelId picker (#834).
//
// Gated on global_marketing_ops at the gateway (the marketing-ops-api rule), like
// ListMetaCustomAudiences: the ad account is shared by every foundation.
func (s *ConnectionService) ListMetaPixels(ctx context.Context, p *conn.ListMetaPixelsPayload) (*conn.MetaPixels, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsPixelLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadMetaPixels(ctx, p.ProjectID, model.ProviderMetaAds)
	if rerr != nil {
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, metaAdsPixelLookup, rerr)
	}
	pixels := append([]model.MetaPixel(nil), res.Pixels...)
	sort.SliceStable(pixels, func(i, j int) bool {
		li, lj := strings.ToLower(pixels[i].Name), strings.ToLower(pixels[j].Name)
		if li != lj {
			return li < lj
		}
		return pixels[i].ID < pixels[j].ID
	})
	out := make([]*conn.MetaPixel, 0, len(pixels))
	for _, px := range pixels {
		row := &conn.MetaPixel{ID: px.ID, Name: px.Name}
		if px.LastFiredTime != nil {
			ts := px.LastFiredTime.UTC().Format(time.RFC3339)
			row.LastFiredTime = &ts
		}
		out = append(out, row)
	}
	return &conn.MetaPixels{AccountID: res.AccountID, Pixels: out, PixelCount: len(out)}, nil
}
