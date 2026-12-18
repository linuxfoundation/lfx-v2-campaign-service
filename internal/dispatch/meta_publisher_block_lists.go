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

var _ service.MetaPublisherBlockListReader = (*MetaDispatcher)(nil)

// ListMetaPublisherBlockLists lists every Publisher Block List of the Meta ad account a create for
// the project uses (#835), for the metaConfig.brandSafety.excludedPublisherListIds picker.
//
// It resolves with creds.resolve, the CREATE path's resolution, as ListMetaCustomAudiences does.
//
// TENANCY: the LF Meta ad account is shared by every foundation, so this returns every
// foundation's block lists; the gateway admits only global_marketing_ops of the project to the
// route. called is false for every local refusal before the read.
func (d *MetaDispatcher) ListMetaPublisherBlockLists(ctx context.Context, projectID string, platform model.Provider) (_ *model.MetaPublisherBlockLists, called bool, _ error) {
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
	rows, lerr := client.ListPublisherBlockLists(ctx, accountID)
	if lerr != nil {
		return nil, true, lerr
	}
	// make, not var: an account with no block list is a real, empty answer.
	out := make([]model.MetaPublisherBlockList, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.MetaPublisherBlockList{ID: r.ID, Name: r.Name})
	}
	return &model.MetaPublisherBlockLists{AccountID: accountID, BlockLists: out}, true, nil
}
