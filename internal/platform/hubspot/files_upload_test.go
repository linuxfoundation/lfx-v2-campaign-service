// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// tinyGIF is a 1x1 GIF, so each format UploadUserImageBytes accepts has a real, decodable fixture.
func tinyGIF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := gif.Encode(&buf, image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black}), nil); err != nil {
		t.Fatalf("encode fixture gif: %v", err)
	}
	return buf.Bytes()
}

// uploadedPart is what the fake Files API received for one upload.
type uploadedPart struct {
	filename    string
	contentType string
	data        []byte
	folderPath  string
	options     string
}

// readUpload parses the multipart body UploadUserImageBytes sends, failing the test on anything but
// the one POST to the Files API a re-host is supposed to make.
func readUpload(t *testing.T, r *http.Request) uploadedPart {
	t.Helper()
	if r.Method != http.MethodPost || r.URL.Path != filesPath {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	// Errorf and return, never Fatalf: this runs on the server's goroutine, where FailNow does not stop the test.
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") {
		t.Errorf("expected a multipart upload, got %q (%v)", r.Header.Get("Content-Type"), err)
		return uploadedPart{}
	}
	var got uploadedPart
	mr := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			t.Errorf("read multipart part: %v", perr)
			return got
		}
		b, _ := io.ReadAll(part)
		switch part.FormName() {
		case "file":
			got.filename, got.contentType, got.data = part.FileName(), part.Header.Get("Content-Type"), b
		case "folderPath":
			got.folderPath = string(b)
		case "options":
			got.options = string(b)
		}
	}
	return got
}

func TestUploadUserImageBytes_RehostsEachAllowedFormat(t *testing.T) {
	for _, tc := range []struct {
		name, declared, ext string
		body                []byte
	}{
		{"png", "image/png", "png", tinyPNG(t)},
		{"jpeg", "image/jpeg", "jpg", tinyJPEG(t)},
		{"gif", "image/gif", "gif", tinyGIF(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Handed over under a lock: the handler writes it on the server's goroutine, the assertions read it here.
			var mu sync.Mutex
			var captured uploadedPart
			c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				part := readUpload(t, r)
				mu.Lock()
				captured = part
				mu.Unlock()
				_, _ = io.WriteString(w, `{"url":"https://hubspot.example/hubfs/email-staging/hero.`+tc.ext+`"}`)
			})

			img, err := c.UploadUserImageBytes(context.Background(), tc.body, tc.declared)
			if err != nil {
				t.Fatalf("UploadUserImageBytes: %v", err)
			}
			mu.Lock()
			got := captured
			mu.Unlock()
			want := &UploadedImage{URL: "https://hubspot.example/hubfs/email-staging/hero." + tc.ext, ContentType: tc.declared, ByteSize: len(tc.body), Width: 1, Height: 1}
			if *img != *want {
				t.Errorf("UploadUserImageBytes = %+v, want %+v", *img, *want)
			}
			if !regexp.MustCompile(`^email-hero-[0-9a-f]{12}\.` + tc.ext + `$`).MatchString(got.filename) {
				t.Errorf("filename = %q, want email-hero-<12 hex>.%s", got.filename, tc.ext)
			}
			if got.contentType != tc.declared {
				t.Errorf("part content type = %q, want %q", got.contentType, tc.declared)
			}
			if !bytes.Equal(got.data, tc.body) {
				t.Errorf("the uploaded bytes differ from the supplied ones")
			}
			if got.folderPath != "/email-staging" || !strings.Contains(got.options, `"access":"PUBLIC_INDEXABLE"`) {
				t.Errorf("folderPath=%q options=%q, want /email-staging and PUBLIC_INDEXABLE", got.folderPath, got.options)
			}
		})
	}
}

// Every refusal here must happen BEFORE a request leaves the process: the upload is public the
// moment it lands, so "uploaded, then discovered to be wrong" is not an acceptable order.
func TestUploadUserImageBytes_RefusesWhatIsNotAnImageBeforeAnyRequest(t *testing.T) {
	wide := func() []byte {
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, maxUploadedImageDimension+1, 1))); err != nil {
			t.Fatalf("encode wide fixture: %v", err)
		}
		return buf.Bytes()
	}()
	for _, tc := range []struct {
		name, declared string
		body           []byte
	}{
		{"empty", "image/png", nil},
		{"over the size cap", "image/png", bytes.Repeat([]byte{0}, MaxUploadedImageBytes+1)},
		{"html declared as png", "image/png", []byte("<html><script>alert(1)</script></html>")},
		{"truncated header", "image/png", tinyPNG(t)[:10]},
		{"jpeg declared as png", "image/png", tinyJPEG(t)},
		{"png declared as gif", "image/gif", tinyPNG(t)},
		{"a format this service does not re-host", "image/png", modernImageBytes},
		{"wider than the dimension bound", "image/png", wide},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c, _ := newTestClient(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) })

			img, err := c.UploadUserImageBytes(context.Background(), tc.body, tc.declared)
			if img != nil {
				t.Errorf("got an image %+v for invalid bytes", *img)
			}
			if !errors.Is(err, ErrInvalidImage) {
				t.Fatalf("error = %v, want ErrInvalidImage", err)
			}
			// A request defect is not an upstream outcome: it must not be mistaken for one by the
			// predicates the dispatcher classifies on.
			var ae *apiError
			if errors.As(err, &ae) || IsDefiniteRejection(err) || IsUnconfirmed(err) {
				t.Errorf("a refused image was classified as an upstream outcome: %v", err)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("%d request(s) reached HubSpot for an image that should have been refused", n)
			}
		})
	}
}

// The operator picked a file and gave no URL, so an undecodable upload must not be reported as a
// source URL that failed to return an image. The fetched-URL path keeps its wording: the dispatcher
// keys on it (see undecodableFromURL).
func TestUploadUserImageBytes_UndecodableBytesDoNotBlameASourceURL(t *testing.T) {
	c, _ := newTestClient(t, func(http.ResponseWriter, *http.Request) {})

	_, err := c.UploadUserImageBytes(context.Background(), []byte("<html>not an image</html>"), "image/png")
	if !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("error = %v, want ErrInvalidImage", err)
	}
	if strings.Contains(err.Error(), "source URL") {
		t.Errorf("an uploaded file was reported as a source URL problem: %v", err)
	}
	if !strings.Contains(err.Error(), "the uploaded file is not a decodable image") {
		t.Errorf("error = %v, want it to say the uploaded file is not a decodable image", err)
	}

	_, _, urlErr := sniffImageFormat([]byte("<html>not an image</html>"))
	if urlErr == nil || !strings.Contains(urlErr.Error(), "source URL did not return a decodable image") {
		t.Errorf("fetched-URL wording changed: %v", urlErr)
	}
}

func TestUploadUserImageBytes_DeclaredTypeIsComparedCaseInsensitively(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"url":"https://hubspot.example/hubfs/h.png"}`)
	})
	if _, err := c.UploadUserImageBytes(context.Background(), tinyPNG(t), " Image/PNG "); err != nil {
		t.Fatalf("a differently-cased declared type was refused: %v", err)
	}
}

func TestUploadUserImageBytes_RequiresAToken(t *testing.T) {
	c, _ := newTestClient(t, func(http.ResponseWriter, *http.Request) {
		t.Errorf("no request should be made without a token")
	})
	c.creds.PrivateAppToken = ""
	_, err := c.UploadUserImageBytes(context.Background(), tinyPNG(t), "image/png")
	if err == nil || errors.Is(err, ErrInvalidImage) {
		t.Fatalf("error = %v, want a missing-token error that is not ErrInvalidImage", err)
	}
}

// A refusal by HubSpot is the upstream's verdict and must stay classifiable as one: the missing
// files scope shows up as a 403 here, and the operator's remedy depends on telling it apart from a
// bad image.
func TestUploadUserImageBytes_UpstreamRefusalStaysAnAPIError(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"missing scope"}`)
	})
	img, err := c.UploadUserImageBytes(context.Background(), tinyPNG(t), "image/png")
	if img != nil || err == nil {
		t.Fatalf("got (%v, %v), want an error and no image", img, err)
	}
	if !IsPermissionRejection(err) || errors.Is(err, ErrInvalidImage) {
		t.Errorf("error = %v, want a permission rejection that is not ErrInvalidImage", err)
	}
}

func TestUploadUserImageBytes_SameBytesSameFileDifferentBytesDifferentFile(t *testing.T) {
	var mu sync.Mutex
	var names []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		name := readUpload(t, r).filename
		mu.Lock()
		names = append(names, name)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"url":"https://hubspot.example/hubfs/h.png"}`)
	})
	for _, b := range [][]byte{tinyPNG(t), tinyPNG(t), tinyJPEG(t)} {
		declared := "image/png"
		if bytes.Equal(b, tinyJPEG(t)) {
			declared = "image/jpeg"
		}
		if _, err := c.UploadUserImageBytes(context.Background(), b, declared); err != nil {
			t.Fatalf("UploadUserImageBytes: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(names) != 3 || names[0] != names[1] {
		t.Errorf("names = %v, want the same bytes to map to the same file (a retry must not leave a second copy)", names)
	}
	if names[2] == names[0] {
		t.Errorf("different images shared the file name %q in the shared folder", names[0])
	}
}

// The uploaded hero is re-hosted again when its campaign is staged (the dispatcher fetches the URL
// the upload returned). When the CDN serves the bytes back unchanged, that second pass must land on
// the file the first created, not append a second hash. (HubSpot's CDN can serve an optimised copy
// instead, which hashes differently and rightly names a second file; that is not this test's case.)
func TestDeriveImageFilename_RehostingAnUploadedFileKeepsItsName(t *testing.T) {
	body := tinyPNG(t)
	uploaded := deriveUploadedImageFilename("png", body)
	rehosted := deriveImageFilename("https://www.linuxfoundation.org/hubfs/email-staging/"+uploaded, "png", body)
	if rehosted != uploaded {
		t.Errorf("re-hosting %q produced %q, want the same name", uploaded, rehosted)
	}
}

func TestDeriveImageFilename_OnlyStripsAWholeTrailingContentHash(t *testing.T) {
	body := []byte("bytes")
	hash := strings.TrimSuffix(strings.TrimPrefix(deriveUploadedImageFilename("png", body), "email-hero-"), ".png")
	for _, tc := range []struct{ url, want string }{
		// A trailing "-<12 hex>" is a content hash this service appended: replaced, not stacked.
		{"https://cdn.example/hero-0123456789ab.png", "hero-" + hash + ".png"},
		// Not preceded by a dash, one digit too many, or nothing left of the stem: all left alone.
		{"https://cdn.example/0123456789ab.png", "0123456789ab-" + hash + ".png"},
		{"https://cdn.example/hero-0123456789abc.png", "hero-0123456789abc-" + hash + ".png"},
		{"https://cdn.example/-0123456789ab.png", "-0123456789ab-" + hash + ".png"},
		// Upper-case hex is not what this service writes.
		{"https://cdn.example/hero-0123456789AB.png", "hero-0123456789AB-" + hash + ".png"},
	} {
		if got := deriveImageFilename(tc.url, "png", body); got != tc.want {
			t.Errorf("deriveImageFilename(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}
