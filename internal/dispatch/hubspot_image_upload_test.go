// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// uploadTestPNG is a real 3x2 PNG: the dimensions are distinct so a mapper that swapped width and
// height fails, and the bytes decode, because the platform layer validates them.
func uploadTestPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatalf("encode fixture png: %v", err)
	}
	return buf.Bytes()
}

func imageDispatcher(srvURL string) *HubSpotDispatcher {
	return NewHubSpotDispatcher(fakeConnReader{conn: activeHubSpotConn(goodHubSpotCreds)}, identityEncryptor{},
		fakeAudienceReader{}, hubspot.WithBaseURL(srvURL))
}

// The adapter seam: the client tests assert what the client returns and the service tests assert
// what the wire carries, but nothing sits between them. Dropping a field here would leave both
// green while the browser received an image with no dimensions.
func TestHubSpot_UploadImageCrossesTheSeam(t *testing.T) {
	body := uploadTestPNG(t)
	// Handed over under a lock: the handler writes on the server's goroutine, the assertion reads here.
	var mu sync.Mutex
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotMethod = r.URL.Path, r.Method
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"url":"https://hubspot.example/hubfs/email-staging/email-hero-0123456789ab.png"}`)
	}))
	t.Cleanup(srv.Close)

	got, err := imageDispatcher(srv.URL).UploadImage(context.Background(), "cncf", model.ProviderHubSpot,
		model.ImageUpload{ContentType: "image/png", Bytes: body})
	if err != nil {
		t.Fatalf("UploadImage: %v", err)
	}
	// Compared whole, so a field added to model.HostedImage and forgotten in the mapping fails here.
	want := &model.HostedImage{
		URL: "https://hubspot.example/hubfs/email-staging/email-hero-0123456789ab.png", ContentType: "image/png",
		ByteSize: len(body), Width: 3, Height: 2,
	}
	if *got != *want {
		t.Errorf("UploadImage mapped %+v, want %+v", *got, *want)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotMethod != http.MethodPost || gotPath != "/files/v3/files" {
		t.Errorf("the upload went to %s %s, want POST /files/v3/files", gotMethod, gotPath)
	}
}

// An image the platform layer refuses is a defect in the request. It must be tagged as that, and
// must not be run through the platform-outcome taxonomy: nothing reached HubSpot, so calling it
// rejected, never-sent or unconfirmed would each send the operator to the wrong remedy.
func TestHubSpot_UploadImageTagsAnInvalidImageAndNeverCallsHubSpot(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		name  string
		input model.ImageUpload
	}{
		{"not an image", model.ImageUpload{ContentType: "image/png", Bytes: []byte("<html>nope</html>")}},
		{"declared type does not match the bytes", model.ImageUpload{ContentType: "image/jpeg", Bytes: uploadTestPNG(t)}},
		{"empty", model.ImageUpload{ContentType: "image/png"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := imageDispatcher(srv.URL).UploadImage(context.Background(), "cncf", model.ProviderHubSpot, tc.input)
			if got != nil || !errors.Is(err, domain.ErrInvalidImage) {
				t.Fatalf("got (%v, %v), want no image and domain.ErrInvalidImage", got, err)
			}
			for _, notWant := range []error{domain.ErrPlatformRejected, domain.ErrPlatformPermission, domain.ErrPlatformNeverSent} {
				if errors.Is(err, notWant) {
					t.Errorf("a refused image is also tagged %v: %v", notWant, err)
				}
			}
		})
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d request(s) reached HubSpot for images that should have been refused first", n)
	}
}

// The service classifies an upload outcome from domain sentinels alone, so this layer must
// actually produce them. Nothing else in the chain would notice if it stopped.
func TestHubSpot_UploadImageTagsDomainSentinels(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		wantTags    []error
		notWantTags []error
	}{
		// The missing files scope: the 403 an under-scoped private-app token earns.
		{"403 is a permission rejection", http.StatusForbidden, []error{domain.ErrPlatformPermission, domain.ErrPlatformRejected}, nil},
		{"400 is a definite rejection but not a permission one", http.StatusBadRequest, []error{domain.ErrPlatformRejected}, []error{domain.ErrPlatformPermission}},
		// A 502 may have committed the file, so it stays untagged and is treated as unconfirmed.
		// Safe to retry here, but that is the SERVICE's decision, not a reason to tag it rejected.
		{"502 is left unclassified", http.StatusBadGateway, nil, []error{domain.ErrPlatformRejected, domain.ErrPlatformPermission, domain.ErrInvalidImage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"message":"nope"}`)
			}))
			defer srv.Close()

			_, err := imageDispatcher(srv.URL).UploadImage(context.Background(), "cncf", model.ProviderHubSpot,
				model.ImageUpload{ContentType: "image/png", Bytes: uploadTestPNG(t)})
			if err == nil {
				t.Fatalf("a %d was reported as success", tc.status)
			}
			for _, want := range tc.wantTags {
				if !errors.Is(err, want) {
					t.Errorf("a %d is not tagged %v, so the service cannot classify it: %v", tc.status, want, err)
				}
			}
			for _, notWant := range tc.notWantTags {
				if errors.Is(err, notWant) {
					t.Errorf("a %d is wrongly tagged %v: %v", tc.status, notWant, err)
				}
			}
		})
	}
}

// A context already done before the upload is sent is a clean pre-send failure: nothing left, so it is "never sent",
// not the unconfirmed outcome that tells an operator something may have been stored.
func TestHubSpot_UploadImageCancelledBeforeSendIsNeverSent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var posted atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/files/v3/files" {
			posted.Add(1)
		}
	}))
	defer srv.Close()

	_, err := imageDispatcher(srv.URL).UploadImage(ctx, "cncf", model.ProviderHubSpot,
		model.ImageUpload{ContentType: "image/png", Bytes: uploadTestPNG(t)})
	if err == nil {
		t.Fatal("a cancelled context was reported as a successful upload")
	}
	if hubspot.IsUnconfirmed(err) || !hubspot.IsNeverSent(err) {
		t.Errorf("an upload cancelled before it was sent must read as never sent, not unconfirmed: %v", err)
	}
	if posted.Load() != 0 {
		t.Errorf("the upload was POSTed %d times under a context that was already done", posted.Load())
	}
}

// A transport failure once the upload is on the wire is an UNCONFIRMED outcome, not a rejection and not "never sent":
// the bytes may have been stored. Safe to answer with a retryable 503, because the upload is idempotent by content.
func TestHubSpot_UploadImageInFlightFailureIsUnconfirmed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/files/v3/files" {
			// The request reached the server: drop the connection without an answer, so the bytes may have been stored.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("the test server cannot drop a connection")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	_, err := imageDispatcher(srv.URL).UploadImage(context.Background(), "cncf", model.ProviderHubSpot,
		model.ImageUpload{ContentType: "image/png", Bytes: uploadTestPNG(t)})
	if err == nil {
		t.Fatal("an interrupted upload was reported as a success")
	}
	if !hubspot.IsUnconfirmed(err) {
		t.Errorf("a transport failure on a write in flight is not recognised as unconfirmed: %v", err)
	}
	for _, notWant := range []error{domain.ErrPlatformRejected, domain.ErrPlatformPermission, domain.ErrInvalidImage} {
		if errors.Is(err, notWant) {
			t.Errorf("a transport failure is wrongly tagged %v: %v", notWant, err)
		}
	}
}
