// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// RedditCustomerListManager is an OPTIONAL dispatcher capability: create a customer list on the ad account a Reddit
// create for the project uses, and change who is on one (#1214). A successful create MUST return a non-nil result.
// called reports whether Reddit was contacted: false for every local refusal.
type RedditCustomerListManager interface {
	CreateRedditCustomerList(ctx context.Context, projectID string, platform model.Provider, name string) (res *model.RedditRetargetingAudience, called bool, err error)
	ChangeRedditCustomerList(ctx context.Context, projectID string, platform model.Provider, change reddit.CustomerListChange) (accountID string, called bool, err error)
}

const (
	opCreateRedditCustomerList = "create_reddit_customer_list"
	opChangeRedditCustomerList = "change_reddit_customer_list"

	// What platform_action_log calls a change. Adding is the one for which the caller confirms consent.
	actionAddToRedditCustomerList      = "add_to_reddit_customer_list"
	actionRemoveFromRedditCustomerList = "remove_from_reddit_customer_list"

	// redditCustomerListCallTimeout bounds either call: a change is one read (at most 10 s of it) and one PATCH.
	redditCustomerListCallTimeout = 45 * time.Second
)

func (o *Orchestrator) redditCustomerListManager(platform model.Provider) (RedditCustomerListManager, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	m, ok := d.(RedditCustomerListManager)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	return m, nil
}

// CreateRedditCustomerList makes an empty customer list through the platform's dispatcher. Nothing is persisted here.
func (o *Orchestrator) CreateRedditCustomerList(ctx context.Context, projectID string, platform model.Provider, name string) (*model.RedditRetargetingAudience, error) {
	m, err := o.redditCustomerListManager(platform)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, redditCustomerListCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := m.CreateRedditCustomerList(callCtx, projectID, platform, name)
	if called {
		o.recordUpstream(ctx, platform, opCreateRedditCustomerList, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s customer list manager returned a nil result with no error", platform)
	}
	return res, nil
}

// ChangeRedditCustomerList changes who is on a customer list through the platform's dispatcher and returns the ad
// account's id.
func (o *Orchestrator) ChangeRedditCustomerList(ctx context.Context, projectID string, platform model.Provider, change reddit.CustomerListChange) (string, error) {
	m, err := o.redditCustomerListManager(platform)
	if err != nil {
		return "", err
	}
	callCtx, cancel := context.WithTimeout(ctx, redditCustomerListCallTimeout)
	defer cancel()
	start := time.Now()
	accountID, called, err := m.ChangeRedditCustomerList(callCtx, projectID, platform, change)
	if called {
		// A refusal after the audience check is an answer, not a Reddit failure.
		upstreamErr := err
		if _, refused := domain.AsPreflightRefusal(err); refused {
			upstreamErr = nil
		}
		o.recordUpstream(ctx, platform, opChangeRedditCustomerList, start, upstreamErr)
	}
	return accountID, err
}

var redditAdsCustomerLists = accountDiscovery{
	provider:        model.ProviderRedditAds,
	displayName:     "reddit ads",
	notUsableRemedy: redditAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "customer list write",
}

// RedditCustomerListsEnabled reports whether this deployment opted in to customer lists
// (constants.EnvRedditCustomerListsEnabled is exactly "true"). Read per call.
func RedditCustomerListsEnabled() bool {
	return os.Getenv(constants.EnvRedditCustomerListsEnabled) == "true"
}

// RedditCustomerListsDisabledError is both routes' answer while customer lists are off: their typed 400, the same one
// the HTTP gate writes before the body is decoded.
func RedditCustomerListsDisabledError() error {
	return &conn.BadRequestError{Code: "400", Message: "reddit customer lists are disabled on this deployment (" +
		constants.EnvRedditCustomerListsEnabled + " is not \"true\"); ask an operator to enable them"}
}

// redditCustomerListGuard is what both routes check before the body: the reserved LF scope, the deployment gate (400)
// and the global_marketing_ops role (403, or 503 when it cannot be checked).
func (s *ConnectionService) redditCustomerListGuard(ctx context.Context, projectID string) error {
	if err := rejectSystemScope(projectID); err != nil {
		return err
	}
	if !RedditCustomerListsEnabled() {
		return RedditCustomerListsDisabledError()
	}
	return s.requireGlobalMarketingOps(ctx, projectID, "a reddit customer list write", "customer list",
		&conn.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role that reddit customer lists require; retry"},
		&conn.ForbiddenError{Code: "403", Message: "reddit customer lists are on the shared ad account and require the global_marketing_ops role on this project"})
}

// CreateRedditAdsCustomerList makes an empty customer list on the Reddit ad account a create for this project uses
// (#1214), so its id can go into redditConfig.customAudienceIds or excludedCustomAudienceIds once people are on it.
func (s *ConnectionService) CreateRedditAdsCustomerList(ctx context.Context, p *conn.CreateRedditAdsCustomerListPayload) (*conn.RedditAdsCustomerList, error) {
	if err := s.redditCustomerListGuard(ctx, p.ProjectID); err != nil {
		return nil, err
	}
	name, err := reddit.NormalizeCustomerListName(p.Name)
	if err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: redditCustomerListInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(redditAdsCustomerLists.label())
	if err != nil {
		return nil, err
	}
	finish, err := s.beginPlatformAction(ctx, model.PlatformAction{ProjectID: p.ProjectID, Platform: model.ProviderRedditAds,
		Action: opCreateRedditCustomerList}, "no list was made")
	if err != nil {
		return nil, err
	}
	res, rerr := orch.CreateRedditCustomerList(ctx, p.ProjectID, model.ProviderRedditAds, name)
	if rerr != nil {
		finish(redditCustomerListCreateOutcome(rerr), "")
		return nil, s.classifyRedditCustomerListError(ctx, p.ProjectID, rerr, retargetingAudienceMayExist, "")
	}
	finish(model.PlatformActionDone, res.ID)
	out := &conn.RedditAdsCustomerList{AccountID: res.AccountID, ID: res.ID, Name: res.Name}
	if res.Status != "" {
		out.Status = &res.Status
	}
	slog.InfoContext(ctx, "created a reddit customer list", "project_id", p.ProjectID, "account_id", res.AccountID, "audience_id", res.ID)
	return out, nil
}

// ChangeRedditAdsCustomerList adds people to a customer list or removes them (#1214). Adding needs the caller's word
// that the people agreed (400); removing does not, so a person who withdraws can always be taken off. No log line or
// error holds a hash.
func (s *ConnectionService) ChangeRedditAdsCustomerList(ctx context.Context, p *conn.ChangeRedditAdsCustomerListPayload) (*conn.RedditAdsCustomerListChanged, error) {
	if err := s.redditCustomerListGuard(ctx, p.ProjectID); err != nil {
		return nil, err
	}
	if p.Action != reddit.CustomerListRemove && (p.ConsentConfirmed == nil || !*p.ConsentConfirmed) {
		return nil, &conn.BadRequestError{Code: "400", Message: "consent_confirmed must be true to add people: add only people who agreed to it, or where the law does not require it"}
	}
	change := reddit.CustomerListChange{AudienceID: p.AudienceID, Action: p.Action, HashedEmails: p.HashedEmails}
	if err := reddit.CheckCustomerListChange(change); err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: redditCustomerListInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(redditAdsCustomerLists.label())
	if err != nil {
		return nil, err
	}
	action := actionAddToRedditCustomerList
	if change.Action == reddit.CustomerListRemove {
		action = actionRemoveFromRedditCustomerList
	}
	finish, err := s.beginPlatformAction(ctx, model.PlatformAction{ProjectID: p.ProjectID, Platform: model.ProviderRedditAds,
		Action: action, TargetID: change.AudienceID}, "the list was not changed")
	if err != nil {
		return nil, err
	}
	accountID, rerr := orch.ChangeRedditCustomerList(ctx, p.ProjectID, model.ProviderRedditAds, change)
	finish(redditPartialWriteOutcome(rerr), "")
	if rerr != nil {
		return nil, s.classifyRedditCustomerListError(ctx, p.ProjectID, rerr, "the reddit customer list change could not be confirmed. "+redditCustomerListResend, redditCustomerListResend)
	}
	slog.InfoContext(ctx, "changed a reddit customer list", "project_id", p.ProjectID, "account_id", accountID,
		"audience_id", change.AudienceID, "action", change.Action, "people", len(change.HashedEmails))
	return &conn.RedditAdsCustomerListChanged{AccountID: accountID, AudienceID: change.AudienceID, Action: change.Action, HashesSent: len(change.HashedEmails)}, nil
}

// redditCustomerListCreateOutcome is the outcome recorded for a create that failed with err. A refused create made
// nothing.
func redditCustomerListCreateOutcome(err error) model.PlatformActionOutcome {
	if errors.Is(err, reddit.ErrRetargetingAudienceUnconfirmed) || reddit.IsOutcomeUnconfirmed(err) {
		return model.PlatformActionUnconfirmed
	}
	return model.PlatformActionFailed
}

// redditCustomerListInvalidMessage is the 400 for input the rules refuse. The platform's text never holds a caller
// value, so it is passed on without its prefix.
func redditCustomerListInvalidMessage(err error) string {
	return "the customer list request is not valid: " + strings.TrimPrefix(err.Error(), reddit.ErrCustomerListInvalid.Error()+": ")
}

// redditCustomerListResend tells the caller what to do after an unclear or refused change.
const redditCustomerListResend = "Reddit may have changed some of the list; send the same change again"

// classifyRedditCustomerListError maps a failure of either write in this order: invalid input or a refusal after the
// audience check (400), a change that stopped before the PATCH (400 when a retry cannot help, else 503), an
// unconfirmed outcome (503 with unconfirmed), a refusal by Reddit (400 with its status and, when it gave one, the
// identifier-shaped reason, then afterRefusal when set; a 401 or 403 names the adsedit permission instead), then the
// connection-state arms.
func (s *ConnectionService) classifyRedditCustomerListError(ctx context.Context, projectID string, err error, unconfirmed, afterRefusal string) error {
	if errors.Is(err, reddit.ErrCustomerListInvalid) {
		return &conn.BadRequestError{Code: "400", Message: redditCustomerListInvalidMessage(err)}
	}
	if msg, ok := domain.AsPreflightRefusal(err); ok {
		slog.WarnContext(ctx, "refused a reddit customer list change after the audience check", "project_id", projectID, "reason", msg)
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	var notChanged *reddit.CustomerListNotChangedError
	if errors.As(err, &notChanged) {
		slog.WarnContext(ctx, "a reddit customer list was not changed", "project_id", projectID, "error", notChanged)
		if notChanged.Definite {
			return &conn.BadRequestError{Code: "400", Message: notChanged.Error()}
		}
		return &conn.ConnServiceUnavailableError{Code: "503", Message: notChanged.Error() + "; retry"}
	}
	if errors.Is(err, reddit.ErrRetargetingAudienceUnconfirmed) || reddit.IsOutcomeUnconfirmed(err) {
		slog.WarnContext(ctx, "a reddit customer list write could not be confirmed", "project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: unconfirmed}
	}
	if status, ok := domain.UpstreamStatus(err); ok {
		msg := "reddit refused the customer list request (HTTP " + strconv.Itoa(status)
		if reason, ok := domain.UpstreamReason(err); ok {
			msg += ", " + reason
		}
		msg += ")"
		slog.WarnContext(ctx, msg, "project_id", projectID)
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return &conn.BadRequestError{Code: "400", Message: msg + ": the reddit ads connection needs Reddit's adsedit permission on this ad account; ask an operator to check it"}
		}
		if afterRefusal != "" {
			msg += ". " + afterRefusal + ", after correcting what was wrong"
		}
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	return s.classifyTargetingLookupError(ctx, projectID, redditAdsCustomerLists, err)
}
