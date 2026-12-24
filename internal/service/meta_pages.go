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

// MetaPageReader is an OPTIONAL dispatcher capability: list the Facebook Pages the Meta ad account a
// create for the project uses can advertise with (#1148). Type-asserted like MetaPixelReader.
//
// A successful call MUST return a result with a NON-NIL Pages slice. called reports whether Meta
// was actually contacted.
type MetaPageReader interface {
	ListMetaPages(ctx context.Context, projectID string, platform model.Provider) (res *model.MetaPages, called bool, err error)
}

const opListMetaPages = "list_meta_pages"

// metaPagesCallTimeout bounds the read: up to five sequential Graph pages.
const metaPagesCallTimeout = 30 * time.Second

// ReadMetaPages lists the Pages of the Meta ad account a create for the project uses, through the
// platform's dispatcher. A pure read; nothing is persisted.
//
// Like ReadMetaPixels, it is NOT refused on a shared-tenancy platform: the answer holds EVERY
// foundation's Pages, which is why the gateway admits only global_marketing_ops of the project to
// this route.
func (o *Orchestrator) ReadMetaPages(ctx context.Context, projectID string, platform model.Provider) (*model.MetaPages, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	r, ok := d.(MetaPageReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaPagesCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := r.ListMetaPages(callCtx, projectID, platform)
	// Recorded only when Meta was reached: a local refusal sent nothing.
	if called {
		o.recordUpstream(ctx, platform, opListMetaPages, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil || res.Pages == nil {
		return nil, fmt.Errorf("%s page reader returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdsPageLookup is the read's descriptor for the shared connection-state arms
// (classifyTargetingLookupError); the remedy is metaAdsCustomAudienceLookup's.
var metaAdsPageLookup = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "page lookup",
}

// ListMetaPages lists the Facebook Pages the Meta ad account a create for this project uses can
// advertise with, and which one the project's connection uses (#1148).
//
// Gated on global_marketing_ops at the gateway (the marketing-ops-api rule), like ListMetaPixels:
// the ad account is shared by every foundation.
func (s *ConnectionService) ListMetaPages(ctx context.Context, p *conn.ListMetaPagesPayload) (*conn.MetaPages, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsPageLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadMetaPages(ctx, p.ProjectID, model.ProviderMetaAds)
	if rerr != nil {
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, metaAdsPageLookup, rerr)
	}
	pages := append([]model.MetaPage(nil), res.Pages...)
	sort.SliceStable(pages, func(i, j int) bool {
		li, lj := strings.ToLower(pages[i].Name), strings.ToLower(pages[j].Name)
		if li != lj {
			return li < lj
		}
		return pages[i].ID < pages[j].ID
	})
	out := make([]*conn.MetaPage, 0, len(pages))
	for _, pg := range pages {
		out = append(out, &conn.MetaPage{ID: pg.ID, Name: pg.Name, IsPublished: pg.IsPublished, Connected: pg.Connected})
	}
	result := &conn.MetaPages{AccountID: res.AccountID, Pages: out, PageCount: len(out)}
	if res.PageID != "" {
		result.PageID = &res.PageID
	}
	return result, nil
}
