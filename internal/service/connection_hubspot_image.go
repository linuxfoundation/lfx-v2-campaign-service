// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// hubspotImageUploadDiscovery is the image upload's own descriptor, separate from the campaign
// ones for the same reason those two are separate from each other: `operation` reaches the
// operator, and an upload that reported "campaign creation is unavailable" would name an
// operation the caller did not ask for.
var hubspotImageUploadDiscovery = accountDiscovery{
	provider:    model.ProviderHubSpot,
	displayName: "hubspot",
	operation:   "image upload",
	notUsableRemedy: "check that it is active and that the stored credential is valid json " +
		"with private_app_token set",
}

// hubspotImageRefusal is what an image the platform layer refused is reported as. It names the
// whole rule rather than the one clause that failed, because the clause is decided below the
// service and an echo of its text would be a way to read internals; the rule is short enough to
// act on.
const hubspotImageRefusal = "the image cannot be used: it must be a PNG, JPEG or GIF of at most 2 MiB, " +
	"whose content matches its declared type and whose sides are between 1 and 8192 pixels"

// UploadHubspotImage re-hosts an image in the HubSpot file manager of the connection this project
// resolves and returns the public URL it is served from. It backs the hero image a user uploads for
// a survey or report email.
//
// The ENCODING is checked before the connection is looked up -- valid base64, not empty, within the 2 MiB ceiling --
// so those are a 400 whatever the state of the connection. Whether the bytes are a PNG, JPEG or GIF, match the declared
// type and have usable dimensions is checked by the platform client, which runs only after the connection resolves: a
// non-image sent to a project with no usable HubSpot connection gets that connection's error, not a 400. Either way
// nothing reaches HubSpot until every check has passed.
//
// IT IS SAFE TO RETRY. The hosted file's name is derived from the bytes and the upload overwrites,
// so the same image always lands on the same file. That is the one difference from
// CreateHubspotCampaign's classification, whose unconfirmed arm sends the operator to look first
// because a repeat there makes a duplicate; here an unconfirmed outcome is a plain retryable 503.
func (s *ConnectionService) UploadHubspotImage(ctx context.Context, p *conn.UploadHubspotImagePayload) (*conn.HubspotImage, error) {
	d := hubspotImageUploadDiscovery
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	data, err := decodeHubspotImageBytes(p.Bytes)
	if err != nil {
		return nil, err
	}
	_, _, orch, err := s.resolveBackendWithOrch(d.label())
	if err != nil {
		return nil, err
	}

	hosted, uerr := orch.UploadImage(ctx, p.ProjectID, d.provider, model.ImageUpload{ContentType: p.ContentType, Bytes: data})
	if uerr != nil {
		return nil, s.classifyImageUploadError(ctx, p.ProjectID, d, uerr)
	}
	return &conn.HubspotImage{
		URL:         hosted.URL,
		ContentType: hosted.ContentType,
		ByteSize:    hosted.ByteSize,
		Width:       hosted.Width,
		Height:      hosted.Height,
	}, nil
}

// decodeHubspotImageBytes turns the base64 string of an upload into bytes, refusing anything that
// cannot be a legal image before a single byte is allocated for it where that can be known.
//
// The encoded length is bounded by the generated validator (the design's MaxLength), but that runs
// only after the JSON decoder has read the whole string, and the decoded size is a different
// quantity from the encoded one. So the decoded ceiling is enforced here, from the encoded length
// first (a cheap upper bound, so an oversized string never reaches the decoder) and from the real
// length after.
func decodeHubspotImageBytes(encoded string) ([]byte, error) {
	if base64.StdEncoding.DecodedLen(len(encoded)) > hubspot.MaxUploadedImageBytes+2 {
		return nil, &conn.BadRequestError{Code: "400", Message: "the image is larger than 2 MiB"}
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		// The decoder's error names the offending offset and byte, so it is not echoed.
		return nil, &conn.BadRequestError{Code: "400", Message: "bytes must be the image base64-encoded (RFC 4648 standard alphabet, padded)"}
	}
	switch {
	case len(data) == 0:
		return nil, &conn.BadRequestError{Code: "400", Message: "the image is empty"}
	case len(data) > hubspot.MaxUploadedImageBytes:
		return nil, &conn.BadRequestError{Code: "400", Message: "the image is larger than 2 MiB"}
	}
	return data, nil
}

// classifyImageUploadError maps an image upload's failure onto the connection service's wire
// errors. Only the unconfirmed arm differs from the campaign create's classification (see
// UploadHubspotImage); every other arm answers the same question the same way, so that one
// incident cannot look like two faults depending on which write hit it.
func (s *ConnectionService) classifyImageUploadError(ctx context.Context, projectID string, d accountDiscovery, uerr error) error {
	switch {
	case errors.Is(uerr, ErrImageUploadUnsupported):
		return &conn.BadRequestError{Code: "400", Message: d.label() + " is not supported for this platform"}
	// A refused IMAGE first: it is a defect in the request, decided before anything was sent.
	case errors.Is(uerr, domain.ErrInvalidImage):
		return &conn.BadRequestError{Code: "400", Message: hubspotImageRefusal}
	// SETUP failures are reported as themselves: they prove nothing reached HubSpot, and the
	// remedy is the connection, not the file.
	case errors.Is(uerr, domain.ErrNotFound), errors.Is(uerr, domain.ErrSystemConnectionMissing),
		errors.Is(uerr, domain.ErrConnectionNotUsable), errors.Is(uerr, domain.ErrCredentialDecryptionFailed):
		return s.classifyDiscoveryError(ctx, projectID, d, uerr)
	}
	// The behavioural marker too, not only the sentinels above: the credential layer marks every
	// failure that happened before the request was built, including ones it will add later.
	var notSent interface{ NoUpstreamCreate() bool }
	if errors.As(uerr, &notSent) && notSent.NoUpstreamCreate() {
		return s.classifyDiscoveryError(ctx, projectID, d, uerr)
	}

	slog.ErrorContext(ctx, "hubspot image upload failed",
		"project_id", projectID, "definite_rejection", errors.Is(uerr, domain.ErrPlatformRejected), "error", safeErrSummary(uerr))
	switch {
	// FIRST among the platform outcomes: never-sent and rejected are mutually exclusive.
	case errors.Is(uerr, domain.ErrPlatformNeverSent):
		return &conn.ConnServiceUnavailableError{
			Code:    "503",
			Message: "the image upload never reached hubspot; nothing was stored — retry, and check connectivity if it persists",
		}
	case errors.Is(uerr, domain.ErrPlatformPermission):
		// WHOSE token was refused decides who can fix it, exactly as for a campaign create: a
		// project with no connection of its own uploads through the shared LF row, which no
		// caller can repair over HTTP, so telling it to check "the connection's" token would send
		// it to a connection it does not have. 500 and an ERROR log, so the operator who can
		// repair the shared token is the one told.
		if errors.Is(uerr, domain.ErrSystemConnectionOrigin) {
			slog.ErrorContext(ctx, "the shared LF HubSpot connection was refused on permissions; image upload is failing for every project without its own connection",
				"project_id", projectID, "provider", string(model.ProviderHubSpot))
			return &conn.InternalServerError{Code: "500", Message: "the image could not be uploaded"}
		}
		return &conn.BadRequestError{
			Code:    "400",
			Message: "hubspot refused the image upload on permissions; nothing was stored — check that the connection's private app token is valid and has the files write scope",
		}
	case errors.Is(uerr, domain.ErrPlatformRejected):
		return &conn.BadRequestError{Code: "400", Message: "hubspot rejected the image; nothing was stored — try a different file"}
	}
	// Everything else is UNCONFIRMED: a 5xx or 429 from HubSpot, a transport failure mid-flight, a
	// 2xx with no usable body. A retry is safe because the upload is idempotent by content.
	return &conn.ConnServiceUnavailableError{
		Code:    "503",
		Message: "the image upload could not be confirmed — retry; the upload is idempotent, so a retry cannot leave a second copy",
	}
}
