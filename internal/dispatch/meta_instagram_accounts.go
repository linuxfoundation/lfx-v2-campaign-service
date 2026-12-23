// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.MetaInstagramAccountReader = (*MetaDispatcher)(nil)

// ListMetaInstagramAccounts lists every Instagram account Meta reports for the ad account a create
// for the project uses (#1130), for the metaConfig.instagramUserId picker. It resolves with
// creds.resolve, the create path's resolution, as ListMetaPixels does.
//
// TENANCY: the LF Meta ad account is shared by every foundation, so this returns every
// foundation's Instagram accounts; the gateway admits only global_marketing_ops of the project to
// the route. called is false for every local refusal before the read (no connection, an unusable
// one, no ad account, a stored account id that is not act_<digits>).
func (d *MetaDispatcher) ListMetaInstagramAccounts(ctx context.Context, projectID string, platform model.Provider) (_ *model.MetaInstagramAccounts, called bool, _ error) {
	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, false, err
	}
	accountID, err := requireMetaAccountID(res, projectID)
	if err != nil {
		return nil, false, err
	}
	if verr := meta.ValidateAccountID(accountID); verr != nil {
		return nil, false, res.systemScoped(fmt.Errorf("%w: %w", domain.ErrConnectionNotUsable, verr))
	}
	client := d.cachedMetaClient(projectID, platform, res, creds)
	rows, lerr := client.ListInstagramAccounts(ctx, accountID)
	if lerr != nil {
		return nil, true, lerr
	}
	// make, not var: an ad account with no Instagram account is a real, empty answer.
	out := make([]model.MetaInstagramAccount, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.MetaInstagramAccount{ID: r.ID, Username: r.Username})
	}
	return &model.MetaInstagramAccounts{AccountID: accountID, Accounts: out}, true, nil
}
