// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.LinkedInLeadFormCreator = (*LinkedInDispatcher)(nil)

// CreateLinkedInLeadForm builds one Lead Gen Form, in DRAFT, on the ad account a LinkedIn create
// for the project uses (#1067, LinkedIn brief item LC12). It resolves as the lead form picker does
// (createLookupClient, honouring the request's account_id), so the new form is one the create's
// own form check (checkLeadForm) accepts on that account.
//
// The draft is checked first (linkedin.NormalizeLeadFormDraft), and called is false for it and
// for every credential or account refusal, since nothing was sent. The POST is sent once; its
// error is returned unwrapped by any sentinel but the connection's, for the service to classify
// with linkedin.IsOutcomeUnconfirmed before anything else.
func (d *LinkedInDispatcher) CreateLinkedInLeadForm(ctx context.Context, projectID string, platform model.Provider, draft linkedin.LeadFormDraft) (_ *model.LinkedInLeadFormCreated, called bool, _ error) {
	norm, err := linkedin.NormalizeLeadFormDraft(draft)
	if err != nil {
		return nil, false, err
	}
	res, client, accountID, err := d.createLookupClient(ctx, projectID, platform)
	if err != nil {
		return nil, false, err
	}
	created, err := client.CreateLeadForm(ctx, norm)
	if err != nil {
		if linkedin.IsOutcomeUnconfirmed(err) {
			return nil, true, err
		}
		return nil, true, linkedInLookupError("create linkedin lead gen form", res, err)
	}
	return &model.LinkedInLeadFormCreated{
		AccountID: accountID,
		Form:      model.LinkedInLeadForm{ID: created.ID, URN: created.URN(), Name: created.Name, State: created.State},
	}, true, nil
}
