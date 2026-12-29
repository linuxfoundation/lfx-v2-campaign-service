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

// RedditConversionEventSender is an OPTIONAL dispatcher capability: send conversion events to a pixel of the ad
// account a Reddit create for the project uses (#1213). A successful call MUST return a non-nil result. called
// reports whether Reddit was contacted: false for every local refusal.
type RedditConversionEventSender interface {
	SendRedditConversionEvents(ctx context.Context, projectID string, platform model.Provider, spec reddit.ConversionEventsSpec) (res *model.RedditConversionEventsSent, called bool, err error)
}

const opSendRedditConversionEvents = "send_reddit_conversion_events"

// redditConversionEventsCallTimeout bounds the send: the pixel check (at most 10 s of it) and one POST.
const redditConversionEventsCallTimeout = 45 * time.Second

// SendRedditConversionEvents sends events through the platform's dispatcher. The POST is never retried; nothing is
// persisted in this service.
func (o *Orchestrator) SendRedditConversionEvents(ctx context.Context, projectID string, platform model.Provider, spec reddit.ConversionEventsSpec) (*model.RedditConversionEventsSent, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	c, ok := d.(RedditConversionEventSender)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, redditConversionEventsCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := c.SendRedditConversionEvents(callCtx, projectID, platform, spec)
	if called {
		// A refusal after the pixel check is an answer, not a Reddit failure.
		upstreamErr := err
		if _, refused := domain.AsPreflightRefusal(err); refused {
			upstreamErr = nil
		}
		o.recordUpstream(ctx, platform, opSendRedditConversionEvents, start, upstreamErr)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s conversion event sender returned a nil result with no error", platform)
	}
	return res, nil
}

var redditAdsConversionEventsSend = accountDiscovery{
	provider:        model.ProviderRedditAds,
	displayName:     "reddit ads",
	notUsableRemedy: redditAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "conversion event send",
}

// RedditConversionEventsEnabled reports whether this deployment opted in to sending conversion events
// (constants.EnvRedditConversionEventsEnabled is exactly "true"). Read per call.
func RedditConversionEventsEnabled() bool {
	return os.Getenv(constants.EnvRedditConversionEventsEnabled) == "true"
}

// RedditConversionEventsDisabledError is the route's answer while sending is off: its typed 400, the same one the
// HTTP gate writes before the body is decoded.
func RedditConversionEventsDisabledError() error {
	return &conn.BadRequestError{Code: "400", Message: "sending reddit conversion events is disabled on this deployment (" +
		constants.EnvRedditConversionEventsEnabled + " is not \"true\"); ask an operator to enable it"}
}

// SendRedditAdsConversionEvents sends website conversions to a pixel with Reddit's Conversions API (#1213).
//
// The steps are SendMetaAdsConversionEvents's, in the same order and all before anything is resolved or sent: the
// reserved LF scope, the deployment gate (400), the global_marketing_ops check (403, or 503 when it cannot be made),
// the caller's word that the people agreed (400), the events themselves (400), then the record of who asked (503 when it
// cannot be written). No log line or error holds a value from an event.
func (s *ConnectionService) SendRedditAdsConversionEvents(ctx context.Context, p *conn.SendRedditAdsConversionEventsPayload) (*conn.RedditAdsConversionEventsSent, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if !RedditConversionEventsEnabled() {
		return nil, RedditConversionEventsDisabledError()
	}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "a reddit conversion event send", "conversion event",
		&conn.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role that sending reddit conversion events requires; retry"},
		&conn.ForbiddenError{Code: "403", Message: "reddit conversion events go to the shared ad account's pixels and require the global_marketing_ops role on this project"},
	); err != nil {
		return nil, err
	}
	if !p.ConsentConfirmed {
		return nil, &conn.BadRequestError{Code: "400", Message: "consent_confirmed must be true: send only events of people who agreed to it, or where the law does not require it"}
	}
	spec, err := redditConversionEventsSpec(p)
	if err == nil {
		_, err = reddit.NormalizeConversionEvents(spec, time.Now())
	}
	if err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: redditConversionEventsInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(redditAdsConversionEventsSend.label())
	if err != nil {
		return nil, err
	}
	finish, err := s.beginPlatformAction(ctx, model.PlatformAction{ProjectID: p.ProjectID, Platform: model.ProviderRedditAds,
		Action: opSendRedditConversionEvents, TargetID: spec.PixelID}, "no event was sent")
	if err != nil {
		return nil, err
	}
	res, rerr := orch.SendRedditConversionEvents(ctx, p.ProjectID, model.ProviderRedditAds, spec)
	finish(redditPartialWriteOutcome(rerr), "")
	if rerr != nil {
		return nil, s.classifyRedditConversionEventsError(ctx, p.ProjectID, rerr)
	}
	level, processed := slog.LevelInfo, -1
	if res.Processed != nil {
		processed = *res.Processed
	}
	if processed < res.Sent {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "sent reddit conversion events", "project_id", p.ProjectID, "account_id", res.AccountID, "pixel_id", res.PixelID,
		"events_sent", res.Sent, "events_processed", processed, "test", spec.TestID != "")
	return &conn.RedditAdsConversionEventsSent{AccountID: res.AccountID, PixelID: res.PixelID, EventsSent: res.Sent, EventsProcessed: res.Processed}, nil
}

// redditPartialWriteOutcome is the outcome recorded for a write of many entries that ended with err. A refusal by
// Reddit is unconfirmed, because some entries may have been taken, unless it refused the credential.
func redditPartialWriteOutcome(err error) model.PlatformActionOutcome {
	var notSent *reddit.ConversionEventsNotSentError
	var notChanged *reddit.CustomerListNotChangedError
	switch {
	case err == nil:
		return model.PlatformActionDone
	case errors.As(err, &notSent), errors.As(err, &notChanged):
		return model.PlatformActionFailed
	case reddit.IsOutcomeUnconfirmed(err):
		return model.PlatformActionUnconfirmed
	}
	if status, ok := domain.UpstreamStatus(err); ok && status != http.StatusUnauthorized && status != http.StatusForbidden {
		return model.PlatformActionUnconfirmed
	}
	return model.PlatformActionFailed
}

// redditConversionEventsSpec copies the payload. The design has already refused an optional text sent blank.
func redditConversionEventsSpec(p *conn.SendRedditAdsConversionEventsPayload) (reddit.ConversionEventsSpec, error) {
	spec := reddit.ConversionEventsSpec{PixelID: p.PixelID, TestID: deref(p.TestID), Events: make([]reddit.ConversionEvent, 0, len(p.Events))}
	for i, e := range p.Events {
		if e == nil {
			return spec, fmt.Errorf("%w: events[%d] must be an event", reddit.ErrConversionEventsInvalid, i)
		}
		at, err := time.Parse(time.RFC3339, e.EventTime)
		if err != nil {
			return spec, fmt.Errorf("%w: events[%d].event_time must be an RFC 3339 time", reddit.ErrConversionEventsInvalid, i)
		}
		spec.Events = append(spec.Events, reddit.ConversionEvent{
			TrackingType: e.TrackingType, CustomName: deref(e.CustomEventName), ID: e.EventID, Time: at, SourceURL: e.EventSourceURL,
			HashedEmail: deref(e.HashedEmail), HashedPhone: deref(e.HashedPhone), HashedExternalID: deref(e.HashedExternalID),
			ClientIPAddress: deref(e.ClientIPAddress), ClientUserAgent: deref(e.ClientUserAgent), ClickID: deref(e.ClickID), UUID: deref(e.RdtUUID),
			Value: e.Value, Currency: deref(e.Currency), ItemCount: e.ItemCount,
			LimitedDataUse: e.LimitedDataUse != nil && *e.LimitedDataUse, Country: deref(e.DataUseCountry), Region: deref(e.DataUseRegion),
		})
	}
	return spec, nil
}

// redditConversionEventsInvalidMessage is the 400 for events the rules refuse. The platform's text never holds a
// caller value, so it is passed on without its prefix.
func redditConversionEventsInvalidMessage(err error) string {
	return "the conversion events are not valid: " + strings.TrimPrefix(err.Error(), reddit.ErrConversionEventsInvalid.Error()+": ")
}

// redditConversionEventsResend tells the caller how to send again without counting an event twice.
const redditConversionEventsResend = "Reddit may have taken some of them; send the same events again with the same event_id values, and Reddit counts each once"

// classifyRedditConversionEventsError maps a send failure in this order: invalid events or a refusal after the pixel
// check (400), a send that stopped before the POST (400 when a retry cannot help, else 503), an unconfirmed outcome
// (503), a refusal by Reddit (400 with its status and, when it gave one, the identifier-shaped reason), then the
// connection-state arms.
func (s *ConnectionService) classifyRedditConversionEventsError(ctx context.Context, projectID string, err error) error {
	if errors.Is(err, reddit.ErrConversionEventsInvalid) {
		return &conn.BadRequestError{Code: "400", Message: redditConversionEventsInvalidMessage(err)}
	}
	if msg, ok := domain.AsPreflightRefusal(err); ok {
		slog.WarnContext(ctx, "refused reddit conversion events after the pixel check", "project_id", projectID, "reason", msg)
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	var notSent *reddit.ConversionEventsNotSentError
	if errors.As(err, &notSent) {
		slog.WarnContext(ctx, "reddit conversion events were not sent", "project_id", projectID, "error", notSent)
		if notSent.Definite {
			return &conn.BadRequestError{Code: "400", Message: notSent.Error()}
		}
		return &conn.ConnServiceUnavailableError{Code: "503", Message: notSent.Error() + "; retry"}
	}
	if reddit.IsOutcomeUnconfirmed(err) {
		slog.WarnContext(ctx, "a reddit conversion event send could not be confirmed", "project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: "the reddit conversion events could not be confirmed. " + redditConversionEventsResend}
	}
	if status, ok := domain.UpstreamStatus(err); ok {
		refusal := "HTTP " + strconv.Itoa(status)
		if reason, ok := domain.UpstreamReason(err); ok {
			refusal += ", " + reason
		}
		slog.WarnContext(ctx, "reddit refused conversion events", "project_id", projectID, "refusal", refusal)
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return &conn.BadRequestError{Code: "400", Message: "reddit refused the conversion events (" + refusal +
				"): the reddit ads connection needs Reddit's adsconversions permission for this pixel; ask an operator to check it"}
		}
		return &conn.BadRequestError{Code: "400", Message: "reddit refused the conversion events (" + refusal + "). " +
			redditConversionEventsResend + ", after correcting what was wrong"}
	}
	return s.classifyTargetingLookupError(ctx, projectID, redditAdsConversionEventsSend, err)
}
