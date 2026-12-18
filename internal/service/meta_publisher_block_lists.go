// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MetaPublisherBlockListReader is an OPTIONAL dispatcher capability: list the Publisher Block Lists
// of the Meta ad account a create for the project uses (#835). Type-asserted like
// MetaCustomAudienceReader.
//
// A successful call MUST return a result with a NON-NIL BlockLists slice. called reports whether
// Meta was actually contacted.
type MetaPublisherBlockListReader interface {
	ListMetaPublisherBlockLists(ctx context.Context, projectID string, platform model.Provider) (res *model.MetaPublisherBlockLists, called bool, err error)
}

const opListMetaPublisherBlockLists = "list_meta_publisher_block_lists"

// metaPublisherBlockListsCallTimeout bounds the block list read: up to five sequential Graph pages.
const metaPublisherBlockListsCallTimeout = 30 * time.Second

// ReadMetaPublisherBlockLists lists the Publisher Block Lists of the Meta ad account a create for
// the project uses, through the platform's dispatcher. A pure read; nothing is persisted. Like
// ReadMetaCustomAudiences it is not refused on a shared-tenancy platform: the gateway admits only
// global_marketing_ops of the project to this route.
func (o *Orchestrator) ReadMetaPublisherBlockLists(ctx context.Context, projectID string, platform model.Provider) (*model.MetaPublisherBlockLists, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	r, ok := d.(MetaPublisherBlockListReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaPublisherBlockListsCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := r.ListMetaPublisherBlockLists(callCtx, projectID, platform)
	// Recorded only when Meta was reached: a local refusal sent nothing.
	if called {
		o.recordUpstream(ctx, platform, opListMetaPublisherBlockLists, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil || res.BlockLists == nil {
		return nil, fmt.Errorf("%s publisher block list reader returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdsPublisherBlockListLookup is the block list read's descriptor for the shared
// connection-state arms (classifyTargetingLookupError); the remedy is the custom-audience read's.
var metaAdsPublisherBlockListLookup = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "publisher block list lookup",
}

// ListMetaPublisherBlockLists lists the Publisher Block Lists of the Meta ad account a create for
// this project uses, for the metaConfig.brandSafety.excludedPublisherListIds picker (#835).
//
// Gated on global_marketing_ops at the gateway (the marketing-ops-api rule), like
// ListMetaCustomAudiences. Off unless META_BRAND_SAFETY_ENABLED is "true" (400, before any
// credential is resolved), the flag that gates metaConfig.brandSafety itself.
func (s *ConnectionService) ListMetaPublisherBlockLists(ctx context.Context, p *conn.ListMetaPublisherBlockListsPayload) (*conn.MetaPublisherBlockLists, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if os.Getenv(constants.EnvMetaBrandSafetyEnabled) != "true" {
		return nil, &conn.BadRequestError{Code: "400", Message: "the meta publisher block list read is disabled on this deployment (" +
			constants.EnvMetaBrandSafetyEnabled + " is not \"true\"); ask an operator to enable it"}
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsPublisherBlockListLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadMetaPublisherBlockLists(ctx, p.ProjectID, model.ProviderMetaAds)
	if rerr != nil {
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, metaAdsPublisherBlockListLookup, rerr)
	}
	lists := append([]model.MetaPublisherBlockList(nil), res.BlockLists...)
	sort.SliceStable(lists, func(i, j int) bool {
		li, lj := strings.ToLower(lists[i].Name), strings.ToLower(lists[j].Name)
		if li != lj {
			return li < lj
		}
		return lists[i].ID < lists[j].ID
	})
	out := make([]*conn.MetaPublisherBlockList, 0, len(lists))
	for _, l := range lists {
		out = append(out, &conn.MetaPublisherBlockList{ID: l.ID, Name: l.Name})
	}
	return &conn.MetaPublisherBlockLists{AccountID: res.AccountID, BlockLists: out, BlockListCount: len(out)}, nil
}
