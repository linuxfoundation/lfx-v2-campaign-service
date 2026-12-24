// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.MetaPageReader = (*MetaDispatcher)(nil)

// ListMetaPages lists every Facebook Page Meta reports for the ad account a create for the project
// uses (#1148), marking the resolved connection's own. It resolves with creds.resolve, the create
// path's resolution, as ListMetaPixels does. Unlike a create, a connection without a page_id is not
// refused: the list is still an answer, with no Page connected.
//
// TENANCY: the LF Meta ad account is shared by every foundation, so this returns every foundation's
// Pages; the gateway admits only global_marketing_ops of the project to the route. called is false for
// every local refusal before the read (no connection, an unusable one, no ad account, a stored account
// id that is not act_<digits>).
func (d *MetaDispatcher) ListMetaPages(ctx context.Context, projectID string, platform model.Provider) (_ *model.MetaPages, called bool, _ error) {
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
	rows, lerr := client.ListPromotePages(ctx, accountID)
	if lerr != nil {
		return nil, true, lerr
	}
	pageID := strings.TrimSpace(res.providerConfig["page_id"])
	// make, not var: an ad account with no Page is a real, empty answer.
	out := make([]model.MetaPage, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.MetaPage{ID: r.ID, Name: r.Name, IsPublished: r.IsPublished, Connected: r.ID == pageID})
	}
	return &model.MetaPages{AccountID: accountID, PageID: pageID, Pages: out}, true, nil
}
