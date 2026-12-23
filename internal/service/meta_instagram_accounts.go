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

// MetaInstagramAccountReader is an OPTIONAL dispatcher capability: list the Instagram accounts of
// the Meta ad account a create for the project uses (#1130). Type-asserted like MetaPixelReader.
//
// A successful call MUST return a result with a NON-NIL Accounts slice. called reports whether Meta
// was actually contacted.
type MetaInstagramAccountReader interface {
	ListMetaInstagramAccounts(ctx context.Context, projectID string, platform model.Provider) (res *model.MetaInstagramAccounts, called bool, err error)
}

const opListMetaInstagramAccounts = "list_meta_instagram_accounts"

// metaInstagramAccountsCallTimeout bounds the read: up to five sequential Graph pages.
const metaInstagramAccountsCallTimeout = 30 * time.Second

// ReadMetaInstagramAccounts lists the Instagram accounts of the Meta ad account a create for the
// project uses, through the platform's dispatcher. A pure read; nothing is persisted.
//
// Like ReadMetaPixels, it is NOT refused on a shared-tenancy platform: the answer holds EVERY
// foundation's accounts, which is why the gateway admits only global_marketing_ops of the project
// to this route.
func (o *Orchestrator) ReadMetaInstagramAccounts(ctx context.Context, projectID string, platform model.Provider) (*model.MetaInstagramAccounts, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	r, ok := d.(MetaInstagramAccountReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaInstagramAccountsCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := r.ListMetaInstagramAccounts(callCtx, projectID, platform)
	// Recorded only when Meta was reached: a local refusal sent nothing.
	if called {
		o.recordUpstream(ctx, platform, opListMetaInstagramAccounts, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil || res.Accounts == nil {
		return nil, fmt.Errorf("%s instagram account reader returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdsInstagramAccountLookup is the read's descriptor for the shared connection-state arms
// (classifyTargetingLookupError); the remedy is metaAdsCustomAudienceLookup's.
var metaAdsInstagramAccountLookup = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "instagram account lookup",
}

// ListMetaInstagramAccounts lists the Instagram accounts of the Meta ad account a create for this
// project uses, for the metaConfig.instagramUserId picker (#1130).
//
// Gated on global_marketing_ops at the gateway (the marketing-ops-api rule), like ListMetaPixels:
// the ad account is shared by every foundation.
func (s *ConnectionService) ListMetaInstagramAccounts(ctx context.Context, p *conn.ListMetaInstagramAccountsPayload) (*conn.MetaInstagramAccounts, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsInstagramAccountLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadMetaInstagramAccounts(ctx, p.ProjectID, model.ProviderMetaAds)
	if rerr != nil {
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, metaAdsInstagramAccountLookup, rerr)
	}
	accounts := append([]model.MetaInstagramAccount(nil), res.Accounts...)
	sort.SliceStable(accounts, func(i, j int) bool {
		li, lj := strings.ToLower(accounts[i].Username), strings.ToLower(accounts[j].Username)
		if li != lj {
			return li < lj
		}
		return accounts[i].ID < accounts[j].ID
	})
	out := make([]*conn.MetaInstagramAccount, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, &conn.MetaInstagramAccount{ID: a.ID, Username: a.Username})
	}
	return &conn.MetaInstagramAccounts{AccountID: res.AccountID, InstagramAccounts: out, InstagramAccountCount: len(out)}, nil
}
