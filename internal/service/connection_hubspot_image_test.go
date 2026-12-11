// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// mockImageUploaderDispatcher implements ImageUploader and deliberately NOT CampaignSearcher or
// EmailSearcher: the capabilities are independent, and a mock satisfying several would hide a
// handler wired to the wrong one.
type mockImageUploaderDispatcher struct {
	hosted *model.HostedImage
	err    error
	// nilHosted forces the (nil, nil) contract violation the orchestrator must refuse.
	nilHosted bool

	calls       int
	gotProject  string
	gotPlatform model.Provider
	gotUpload   model.ImageUpload
}

func (m *mockImageUploaderDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

// COMPILE-TIME assertion, for the reason the campaign mock gives: the orchestrator resolves this
// capability with a dynamic type assertion, so a mock whose signature drifts would silently fall
// into the "unsupported" arm and every test below would go on passing while exercising nothing.
var _ ImageUploader = (*mockImageUploaderDispatcher)(nil)

func (m *mockImageUploaderDispatcher) UploadImage(_ context.Context, projectID string, platform model.Provider, upload model.ImageUpload) (*model.HostedImage, error) {
	m.calls++
	m.gotProject, m.gotPlatform, m.gotUpload = projectID, platform, upload
	if m.err != nil {
		return nil, m.err
	}
	if m.nilHosted {
		return nil, nil
	}
	return m.hosted, nil
}

func imgB64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func TestUploadHubspotImage_DecodesForwardsAndMapsEveryField(t *testing.T) {
	// Distinct values per field so a mapper that crossed two fails here.
	d := &mockImageUploaderDispatcher{hosted: &model.HostedImage{
		URL: "https://hubspot.example/hubfs/email-staging/email-hero-0123456789ab.jpg", ContentType: "image/jpeg", ByteSize: 4321, Width: 1200, Height: 628,
	}}
	image := []byte{0xff, 0xd8, 0xff, 0xe0, 'p', 'a', 'y', 'l', 'o', 'a', 'd'}

	res, err := newCampaignSvc(d).UploadHubspotImage(context.Background(),
		&conn.UploadHubspotImagePayload{ProjectID: "cncf", ContentType: "image/jpeg", Bytes: imgB64(image)})
	if err != nil {
		t.Fatalf("UploadHubspotImage: %v", err)
	}

	if d.gotProject != "cncf" || d.gotPlatform != model.ProviderHubSpot {
		t.Errorf("dispatched for (%q, %q), want (cncf, hubspot)", d.gotProject, d.gotPlatform)
	}
	if d.gotUpload.ContentType != "image/jpeg" || string(d.gotUpload.Bytes) != string(image) {
		t.Errorf("the dispatcher received %+v, want the declared type and the DECODED bytes", d.gotUpload)
	}
	want := conn.HubspotImage{URL: d.hosted.URL, ContentType: "image/jpeg", ByteSize: 4321, Width: 1200, Height: 628}
	if *res != want {
		t.Errorf("result = %+v, want %+v", *res, want)
	}
}

// A request that cannot be an image is refused before the connection is looked up or the
// platform contacted: nothing about it needs HubSpot to decide.
func TestUploadHubspotImage_RefusesAnUnusableBodyBeforeTheDispatcher(t *testing.T) {
	tooBig := make([]byte, 2<<20+1)
	for _, tc := range []struct {
		name, encoded, wantInMessage string
	}{
		{"not base64", "this is not base64!!", "base64"},
		{"urlsafe alphabet", "-_-_", "base64"},
		{"unpadded", "QUJD" + "RA", "base64"},
		{"empty after decoding", "", "empty"},
		{"over 2 MiB decoded", imgB64(tooBig), "2 MiB"},
		{"encoded string that could never decode within the cap", strings.Repeat("A", 4<<20), "2 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockImageUploaderDispatcher{hosted: &model.HostedImage{URL: "https://x"}}

			res, err := newCampaignSvc(d).UploadHubspotImage(context.Background(),
				&conn.UploadHubspotImagePayload{ProjectID: "cncf", ContentType: "image/png", Bytes: tc.encoded})

			if res != nil {
				t.Errorf("got a result %+v for an unusable body", *res)
			}
			var bad *conn.BadRequestError
			if !errors.As(err, &bad) || bad.Code != "400" {
				t.Fatalf("error = %#v, want a 400", err)
			}
			if !strings.Contains(bad.Message, tc.wantInMessage) {
				t.Errorf("message = %q, want it to mention %q", bad.Message, tc.wantInMessage)
			}
			if d.calls != 0 {
				t.Errorf("the dispatcher was called %d time(s) for a body that should have been refused", d.calls)
			}
		})
	}
}

func TestUploadHubspotImage_RefusesTheSystemScope(t *testing.T) {
	d := &mockImageUploaderDispatcher{hosted: &model.HostedImage{URL: "https://x"}}
	_, err := newCampaignSvc(d).UploadHubspotImage(context.Background(),
		&conn.UploadHubspotImagePayload{ProjectID: model.SystemProjectID, ContentType: "image/png", Bytes: imgB64([]byte{1})})
	var nf *conn.NotFoundError
	if !errors.As(err, &nf) || d.calls != 0 {
		t.Fatalf("error = %#v (dispatcher calls %d), want the reserved scope to be a 404 that never reaches the platform", err, d.calls)
	}
}

// A platform that never gained the capability must be refused as unsupported, not as a fault.
func TestUploadHubspotImage_PlatformWithoutTheCapabilityIsUnsupported(t *testing.T) {
	res, err := newCampaignSvc(&mockCampaignSearcherDispatcher{}).UploadHubspotImage(context.Background(),
		&conn.UploadHubspotImagePayload{ProjectID: "cncf", ContentType: "image/png", Bytes: imgB64([]byte{1})})
	var bad *conn.BadRequestError
	if res != nil || !errors.As(err, &bad) || !strings.Contains(bad.Message, "not supported") {
		t.Fatalf("got (%v, %#v), want a 400 'not supported'", res, err)
	}
}

// Each upstream outcome has its own remedy, and the status is how the caller tells them apart, so
// the table pins both the type AND the words that carry the remedy.
func TestUploadHubspotImage_ClassifiesEveryFailure(t *testing.T) {
	type want struct {
		status string // "400" | "404" | "500" | "503"
		in     string // substring the message must carry
		notIn  string // substring it must NOT carry (an echo of the cause, or the wrong remedy)
	}
	permission := errors.Join(domain.ErrPlatformPermission, domain.ErrPlatformRejected, errors.New("hubspot: POST /files/v3/files returned 403 secret-detail"))
	for _, tc := range []struct {
		name string
		err  error
		want want
	}{
		{"a refused image", fmt.Errorf("upload: %w", errors.Join(domain.ErrInvalidImage, errors.New("hubspot: the bytes are image/png, not the declared type"))),
			want{"400", "PNG, JPEG or GIF", "the bytes are"}},
		{"no connection for the project", fmt.Errorf("resolve: %w", domain.ErrNotFound), want{"404", "no hubspot connection", ""}},
		{"a stored connection that cannot be used", fmt.Errorf("resolve: %w", domain.ErrConnectionNotUsable), want{"400", "cannot be used", ""}},
		{"missing files scope on the project's own token", permission, want{"400", "files write scope", "secret-detail"}},
		{"missing files scope on the shared LF token", errors.Join(domain.ErrSystemConnectionOrigin, permission), want{"500", "could not be uploaded", "scope"}},
		{"hubspot rejected the file", errors.Join(domain.ErrPlatformRejected, errors.New("raw upstream text")), want{"400", "rejected the image", "raw upstream text"}},
		{"the request never left the process", errors.Join(domain.ErrPlatformNeverSent, errors.New("dial tcp")), want{"503", "never reached hubspot", "dial"}},
		{"an unconfirmed outcome is retryable", errors.New("hubspot: POST /files/v3/files returned 502"), want{"503", "idempotent", "502"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockImageUploaderDispatcher{err: tc.err}

			res, err := newCampaignSvc(d).UploadHubspotImage(context.Background(),
				&conn.UploadHubspotImagePayload{ProjectID: "cncf", ContentType: "image/png", Bytes: imgB64([]byte{1})})

			if res != nil {
				t.Fatalf("got a result %+v for a failed upload", *res)
			}
			code, msg := wireErrorCodeAndMessage(t, err)
			if code != tc.want.status {
				t.Errorf("status = %s (%q), want %s", code, msg, tc.want.status)
			}
			if !strings.Contains(strings.ToLower(msg), strings.ToLower(tc.want.in)) {
				t.Errorf("message = %q, want it to carry %q", msg, tc.want.in)
			}
			if tc.want.notIn != "" && strings.Contains(strings.ToLower(msg), strings.ToLower(tc.want.notIn)) {
				t.Errorf("message = %q must not carry %q", msg, tc.want.notIn)
			}
		})
	}
}

// The orchestrator refuses (nil, nil), so a dispatcher that fell through a branch cannot make the
// handler dereference nothing: it surfaces as an unconfirmed upload.
func TestUploadHubspotImage_ANilImageWithoutAnErrorIsNotASuccess(t *testing.T) {
	d := &mockImageUploaderDispatcher{nilHosted: true}
	res, err := newCampaignSvc(d).UploadHubspotImage(context.Background(),
		&conn.UploadHubspotImagePayload{ProjectID: "cncf", ContentType: "image/png", Bytes: imgB64([]byte{1})})
	if res != nil || err == nil {
		t.Fatalf("got (%v, %v), want an error and no result", res, err)
	}
	if code, _ := wireErrorCodeAndMessage(t, err); code != "503" {
		t.Errorf("status = %s, want a retryable 503", code)
	}
}

// wireErrorCodeAndMessage reads the status and message off whichever connection-service wire error
// the handler returned, failing the test for anything that is not one: an untyped error would reach
// the client as a 500 with the transport's own text.
func wireErrorCodeAndMessage(t *testing.T, err error) (code, message string) {
	t.Helper()
	var (
		bad *conn.BadRequestError
		nf  *conn.NotFoundError
		ise *conn.InternalServerError
		su  *conn.ConnServiceUnavailableError
	)
	switch {
	case errors.As(err, &bad):
		return bad.Code, bad.Message
	case errors.As(err, &nf):
		return nf.Code, nf.Message
	case errors.As(err, &ise):
		return ise.Code, ise.Message
	case errors.As(err, &su):
		return su.Code, su.Message
	}
	t.Fatalf("error %#v is not a connection-service wire error", err)
	return "", ""
}
