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

var _ service.MetaCustomAudienceCreator = (*MetaDispatcher)(nil)

// CreateMetaCustomAudience makes one custom audience in the ad account a Meta create for the project uses
// (#1207). It resolves as ListMetaCustomAudiences does, so a create accepts the new id. The caller never
// names the account or the Page. called is false for every local refusal.
func (d *MetaDispatcher) CreateMetaCustomAudience(ctx context.Context, projectID string, platform model.Provider, in meta.CustomAudienceSpec) (_ *model.MetaCustomAudienceCreated, called bool, _ error) {
	spec, err := meta.NormalizeCustomAudienceSpec(in)
	if err != nil {
		return nil, false, err
	}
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
	pageID := strings.TrimSpace(res.providerConfig["page_id"])
	if spec.NeedsPage() && meta.ValidatePageID(pageID) != nil {
		return nil, false, res.systemScoped(fmt.Errorf("%w: %w: the meta connection for project %s has no usable page id",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, projectID))
	}
	// Not cachedMetaClient, whose client carries no Page.
	client := meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken},
		meta.AccountConfig{AccountID: accountID, PageID: pageID, Label: res.label}, d.opts...)
	created, err := client.CreateCustomAudience(ctx, accountID, spec)
	if err != nil {
		return nil, true, err
	}
	return &model.MetaCustomAudienceCreated{AccountID: accountID, ID: created.ID, Name: created.Name}, true, nil
}
