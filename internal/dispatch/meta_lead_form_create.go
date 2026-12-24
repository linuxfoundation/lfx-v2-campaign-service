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

var _ service.MetaLeadFormCreator = (*MetaDispatcher)(nil)

// CreateMetaLeadForm builds one Instant Form on the Page of the Meta connection a create for the
// project uses (#1149). It resolves as the lead form picker does (creds.resolve and the connection's
// page_id), so the new form is one the create's own check (meta.checkLeadForm) can accept. The caller
// never names a Page.
//
// The form is checked first (meta.NormalizeLeadFormSpec), and called is false for it and for every
// connection refusal, since nothing was sent. The client's errors are returned as they are, for the
// service to classify; meta.Client.CreateLeadForm keeps the Page token out of them.
func (d *MetaDispatcher) CreateMetaLeadForm(ctx context.Context, projectID string, platform model.Provider, spec meta.LeadFormSpec) (_ *model.MetaLeadFormCreated, called bool, _ error) {
	form, err := meta.NormalizeLeadFormSpec(spec)
	if err != nil {
		return nil, false, err
	}
	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, false, err
	}
	pageID := strings.TrimSpace(res.providerConfig["page_id"])
	if meta.ValidatePageID(pageID) != nil {
		return nil, false, res.systemScoped(fmt.Errorf("%w: %w: the meta connection for project %s has no usable page id",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, projectID))
	}
	// Not cachedMetaClient, whose client carries no Page; built as Dispatch builds it.
	client := meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken},
		meta.AccountConfig{AccountID: strings.TrimSpace(res.accountID), PageID: pageID, Label: res.label}, d.opts...)
	created, err := client.CreateLeadForm(ctx, form)
	if err != nil {
		return nil, true, err
	}
	return &model.MetaLeadFormCreated{PageID: pageID, ID: created.ID, Name: created.Name}, true, nil
}
