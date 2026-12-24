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

// MetaCustomConversionReader is an OPTIONAL dispatcher capability: list the custom conversions of the
// Meta ad account a create for the project uses (#1138). Type-asserted like MetaPixelReader.
//
// A successful call MUST return a result with a NON-NIL CustomConversions slice. called reports
// whether Meta was actually contacted.
type MetaCustomConversionReader interface {
	ListMetaCustomConversions(ctx context.Context, projectID string, platform model.Provider) (res *model.MetaCustomConversions, called bool, err error)
}

const opListMetaCustomConversions = "list_meta_custom_conversions"

// metaCustomConversionsCallTimeout bounds the read: up to five sequential Graph pages.
const metaCustomConversionsCallTimeout = 30 * time.Second

// ReadMetaCustomConversions lists the custom conversions of the Meta ad account a create for the
// project uses, through the platform's dispatcher. A pure read; nothing is persisted.
//
// Like ReadMetaPixels, it is NOT refused on a shared-tenancy platform: the answer holds EVERY
// foundation's custom conversions, which is why the gateway admits only global_marketing_ops of the
// project to this route.
func (o *Orchestrator) ReadMetaCustomConversions(ctx context.Context, projectID string, platform model.Provider) (*model.MetaCustomConversions, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	r, ok := d.(MetaCustomConversionReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaCustomConversionsCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := r.ListMetaCustomConversions(callCtx, projectID, platform)
	// Recorded only when Meta was reached: a local refusal sent nothing.
	if called {
		o.recordUpstream(ctx, platform, opListMetaCustomConversions, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil || res.CustomConversions == nil {
		return nil, fmt.Errorf("%s custom conversion reader returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdsCustomConversionLookup is the read's descriptor for the shared connection-state arms
// (classifyTargetingLookupError); the remedy is metaAdsCustomAudienceLookup's.
var metaAdsCustomConversionLookup = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "custom conversion lookup",
}

// ListMetaCustomConversions lists the custom conversions of the Meta ad account a create for this
// project uses (#1138), archived and unavailable ones included. A value Meta did not report is left
// absent, never defaulted.
//
// Gated on global_marketing_ops at the gateway (the marketing-ops-api rule), like ListMetaPixels:
// the ad account is shared by every foundation.
func (s *ConnectionService) ListMetaCustomConversions(ctx context.Context, p *conn.ListMetaCustomConversionsPayload) (*conn.MetaCustomConversions, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsCustomConversionLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadMetaCustomConversions(ctx, p.ProjectID, model.ProviderMetaAds)
	if rerr != nil {
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, metaAdsCustomConversionLookup, rerr)
	}
	conversions := append([]model.MetaCustomConversion(nil), res.CustomConversions...)
	sort.SliceStable(conversions, func(i, j int) bool {
		li, lj := strings.ToLower(conversions[i].Name), strings.ToLower(conversions[j].Name)
		if li != lj {
			return li < lj
		}
		return conversions[i].ID < conversions[j].ID
	})
	out := make([]*conn.MetaCustomConversion, 0, len(conversions))
	for _, cc := range conversions {
		row := &conn.MetaCustomConversion{
			ID:              cc.ID,
			Name:            cc.Name,
			CustomEventType: cc.EventType,
			PixelID:         cc.PixelID,
			IsArchived:      cc.Archived,
			IsUnavailable:   cc.Unavailable,
		}
		if cc.LastFiredTime != nil {
			ts := cc.LastFiredTime.UTC().Format(time.RFC3339)
			row.LastFiredTime = &ts
		}
		out = append(out, row)
	}
	return &conn.MetaCustomConversions{AccountID: res.AccountID, CustomConversions: out, CustomConversionCount: len(out)}, nil
}
