// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MetaConversionEventSender is an OPTIONAL dispatcher capability: send conversion events to a pixel of the ad
// account a Meta create for the project uses (#1211). A successful call MUST return a non-nil result. called
// reports whether Meta was contacted: false for every local refusal.
type MetaConversionEventSender interface {
	SendMetaConversionEvents(ctx context.Context, projectID string, platform model.Provider, spec meta.ConversionEventsSpec) (res *model.MetaConversionEventsSent, called bool, err error)
}

const opSendMetaConversionEvents = "send_meta_conversion_events"

// metaConversionEventsCallTimeout bounds the send: the pixel check (at most 10 s of it) and one POST.
const metaConversionEventsCallTimeout = 30 * time.Second

// SendMetaConversionEvents sends events through the platform's dispatcher. The POST is never retried; nothing is
// persisted in this service.
func (o *Orchestrator) SendMetaConversionEvents(ctx context.Context, projectID string, platform model.Provider, spec meta.ConversionEventsSpec) (*model.MetaConversionEventsSent, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	c, ok := d.(MetaConversionEventSender)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaConversionEventsCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := c.SendMetaConversionEvents(callCtx, projectID, platform, spec)
	if called {
		// A refusal after the pixel check is an answer, not a Meta failure.
		upstreamErr := err
		if _, refused := domain.AsPreflightRefusal(err); refused {
			upstreamErr = nil
		}
		o.recordUpstream(ctx, platform, opSendMetaConversionEvents, start, upstreamErr)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s conversion event sender returned a nil result with no error", platform)
	}
	return res, nil
}

var metaAdsConversionEventsSend = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "conversion event send",
}

// MetaConversionEventsEnabled reports whether this deployment opted in to sending conversion events
// (constants.EnvMetaConversionEventsEnabled is exactly "true"). Read per call.
func MetaConversionEventsEnabled() bool {
	return os.Getenv(constants.EnvMetaConversionEventsEnabled) == "true"
}

// MetaConversionEventsDisabledError is the route's answer while sending is off: its typed 400, the same one the
// HTTP gate writes before the body is decoded.
func MetaConversionEventsDisabledError() error {
	return &conn.BadRequestError{Code: "400", Message: "sending meta conversion events is disabled on this deployment (" +
		constants.EnvMetaConversionEventsEnabled + " is not \"true\"); ask an operator to enable it"}
}

// SendMetaAdsConversionEvents sends website conversions to a pixel with Meta's Conversions API (#1211).
//
// Every step comes before anything is resolved or sent, in this order: the reserved LF scope, the deployment gate
// (400), the global_marketing_ops check (403, or 503 when it cannot be made), the caller's word that the people
// agreed (400), the events themselves (400), then the record of who asked (503 when it cannot be written). No log line or error holds a value from an event.
func (s *ConnectionService) SendMetaAdsConversionEvents(ctx context.Context, p *conn.SendMetaAdsConversionEventsPayload) (*conn.MetaAdsConversionEventsSent, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if !MetaConversionEventsEnabled() {
		return nil, MetaConversionEventsDisabledError()
	}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "a meta conversion event send", "conversion event",
		&conn.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role that sending meta conversion events requires; retry"},
		&conn.ForbiddenError{Code: "403", Message: "meta conversion events go to the shared ad account's pixels and require the global_marketing_ops role on this project"},
	); err != nil {
		return nil, err
	}
	if !p.ConsentConfirmed {
		return nil, &conn.BadRequestError{Code: "400", Message: "consent_confirmed must be true: send only events of people who agreed to it, or where the law does not require it"}
	}
	spec, err := metaConversionEventsSpec(p)
	if err == nil {
		_, err = meta.NormalizeConversionEvents(spec, time.Now())
	}
	if err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: metaConversionEventsInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsConversionEventsSend.label())
	if err != nil {
		return nil, err
	}
	finish, err := s.beginPlatformAction(ctx, model.PlatformAction{ProjectID: p.ProjectID, Platform: model.ProviderMetaAds,
		Action: opSendMetaConversionEvents, TargetID: spec.PixelID}, "no event was sent")
	if err != nil {
		return nil, err
	}
	res, rerr := orch.SendMetaConversionEvents(ctx, p.ProjectID, model.ProviderMetaAds, spec)
	finish(metaConversionEventsOutcome(rerr), "")
	if rerr != nil {
		return nil, s.classifyMetaConversionEventsError(ctx, p.ProjectID, rerr)
	}
	level := slog.LevelInfo
	if res.Received < res.Sent {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "sent meta conversion events", "project_id", p.ProjectID, "account_id", res.AccountID, "pixel_id", res.PixelID,
		"events_sent", res.Sent, "events_received", res.Received, "test", spec.TestEventCode != "")
	return &conn.MetaAdsConversionEventsSent{AccountID: res.AccountID, PixelID: res.PixelID, EventsSent: res.Sent, EventsReceived: res.Received}, nil
}

// metaConversionEventsOutcome is the outcome recorded for a send that ended with err. A refusal by Meta is
// unconfirmed: Meta still takes the valid events of a refused request.
func metaConversionEventsOutcome(err error) model.PlatformActionOutcome {
	var notSent *meta.ConversionEventsNotSentError
	var refused *meta.APIError
	switch {
	case err == nil:
		return model.PlatformActionDone
	case errors.As(err, &notSent):
		return model.PlatformActionFailed
	case meta.IsOutcomeUnconfirmed(err), errors.As(err, &refused):
		return model.PlatformActionUnconfirmed
	}
	return model.PlatformActionFailed
}

// metaConversionEventsSpec copies the payload. The design has already refused an optional text sent blank.
func metaConversionEventsSpec(p *conn.SendMetaAdsConversionEventsPayload) (meta.ConversionEventsSpec, error) {
	spec := meta.ConversionEventsSpec{PixelID: p.PixelID, TestEventCode: deref(p.TestEventCode), Events: make([]meta.ConversionEvent, 0, len(p.Events))}
	for i, e := range p.Events {
		if e == nil {
			return spec, fmt.Errorf("%w: events[%d] must be an event", meta.ErrConversionEventsInvalid, i)
		}
		at, err := time.Parse(time.RFC3339, e.EventTime)
		if err != nil {
			return spec, fmt.Errorf("%w: events[%d].event_time must be an RFC 3339 time", meta.ErrConversionEventsInvalid, i)
		}
		spec.Events = append(spec.Events, meta.ConversionEvent{
			Name: e.EventName, ID: e.EventID, Time: at, SourceURL: e.EventSourceURL,
			HashedEmails: e.HashedEmails, HashedPhones: e.HashedPhones, HashedExternalIDs: e.HashedExternalIds,
			HashedFirstName: deref(e.HashedFirstName), HashedLastName: deref(e.HashedLastName),
			HashedCity: deref(e.HashedCity), HashedState: deref(e.HashedState), HashedZip: deref(e.HashedZip), HashedCountry: deref(e.HashedCountry),
			ClientIPAddress: deref(e.ClientIPAddress), ClientUserAgent: e.ClientUserAgent, FBC: deref(e.Fbc), FBP: deref(e.Fbp),
			Value: e.Value, Currency: deref(e.Currency), LimitedDataUse: e.LimitedDataUse != nil && *e.LimitedDataUse,
		})
	}
	return spec, nil
}

// metaConversionEventsInvalidMessage is the 400 for events the rules refuse. The platform's text never holds a
// caller value, so it is passed on without its prefix.
func metaConversionEventsInvalidMessage(err error) string {
	return "the conversion events are not valid: " + strings.TrimPrefix(err.Error(), meta.ErrConversionEventsInvalid.Error()+": ")
}

// metaConversionEventsResend tells the caller how to send again without counting an event twice.
const metaConversionEventsResend = "Meta may have taken some of them; send the same events again with the same event_id values within 48 hours, and Meta counts each once"

// classifyMetaConversionEventsError maps a send failure in this order: invalid events or a refusal after the pixel
// check (400), a send that stopped before the POST (400 when a retry cannot help, else 503), an unconfirmed
// outcome (503), a refusal by Meta (400 with only its status and codes; Meta still takes the valid events of a
// refused request), then the connection-state arms.
func (s *ConnectionService) classifyMetaConversionEventsError(ctx context.Context, projectID string, err error) error {
	if errors.Is(err, meta.ErrConversionEventsInvalid) {
		return &conn.BadRequestError{Code: "400", Message: metaConversionEventsInvalidMessage(err)}
	}
	if msg, ok := domain.AsPreflightRefusal(err); ok {
		slog.WarnContext(ctx, "refused meta conversion events after the pixel check", "project_id", projectID, "reason", msg)
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	var notSent *meta.ConversionEventsNotSentError
	if errors.As(err, &notSent) {
		slog.WarnContext(ctx, "meta conversion events were not sent", "project_id", projectID, "error", notSent)
		if notSent.Definite {
			return &conn.BadRequestError{Code: "400", Message: notSent.Error() + "; check the connection's access to the ad account"}
		}
		return &conn.ConnServiceUnavailableError{Code: "503", Message: notSent.Error() + "; retry"}
	}
	if meta.IsOutcomeUnconfirmed(err) {
		slog.WarnContext(ctx, "a meta conversion event send could not be confirmed", "project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: "the meta conversion events could not be confirmed. " + metaConversionEventsResend}
	}
	var refused *meta.APIError
	if errors.As(err, &refused) {
		slog.WarnContext(ctx, "meta refused conversion events", "project_id", projectID, "refusal", refused.RefusalCodes())
		return &conn.BadRequestError{Code: "400", Message: "meta refused the conversion events (" + refused.RefusalCodes() + "). " +
			metaConversionEventsResend + ", after correcting what was wrong"}
	}
	return s.classifyTargetingLookupError(ctx, projectID, metaAdsConversionEventsSend, err)
}
