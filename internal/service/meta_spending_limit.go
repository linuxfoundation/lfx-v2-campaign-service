// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"fmt"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// MetaSpendingLimitReader is an OPTIONAL dispatcher capability: the spending limit of the ad account
// a create for this project uses (#1036). called is false when nothing was sent to the platform.
type MetaSpendingLimitReader interface {
	ReadMetaSpendingLimit(ctx context.Context, projectID string, platform model.Provider) (res *model.MetaSpendingLimit, called bool, err error)
}

const opReadMetaSpendingLimit = "read_meta_spending_limit"

// metaSpendingLimitCallTimeout bounds the read: one request.
const metaSpendingLimitCallTimeout = 30 * time.Second

// ReadMetaSpendingLimit reads the ad account's spending limit through the platform's dispatcher.
func (o *Orchestrator) ReadMetaSpendingLimit(ctx context.Context, projectID string, platform model.Provider) (*model.MetaSpendingLimit, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	r, ok := d.(MetaSpendingLimitReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaSpendingLimitCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := r.ReadMetaSpendingLimit(callCtx, projectID, platform)
	// Recorded only when Meta was reached: a local refusal sent nothing.
	if called {
		o.recordUpstream(ctx, platform, opReadMetaSpendingLimit, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s spending limit reader returned a nil result with no error", platform)
	}
	return res, nil
}

// metaAdsSpendingLimitLookup words this read's errors like the other Meta account lookups.
var metaAdsSpendingLimitLookup = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "account spending limit lookup",
}

// GetMetaAccountSpendingLimit implements get-meta-account-spending-limit (#1036).
func (s *ConnectionService) GetMetaAccountSpendingLimit(ctx context.Context, p *conn.GetMetaAccountSpendingLimitPayload) (*conn.MetaAccountSpendingLimit, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsSpendingLimitLookup.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadMetaSpendingLimit(ctx, p.ProjectID, model.ProviderMetaAds)
	if rerr != nil {
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, metaAdsSpendingLimitLookup, rerr)
	}
	return &conn.MetaAccountSpendingLimit{AccountID: res.AccountID, Currency: res.Currency, SpendingLimit: res.Limit, AmountSpent: res.Spent, AmountRemaining: res.Remaining}, nil
}
