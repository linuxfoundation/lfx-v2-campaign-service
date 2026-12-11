# 2026-11-30 — Survey and report emails take an uploaded hero image

**Update** — A survey or report email had no way to carry a hero image: the survey layout already
renders one directly under the LF Research logo band, but the only source of the image was an event
page scrape, and a survey has no event page. A user can now supply the image as a file.

- **`POST /projects/{projectId}/connection-hubspot/images`** (`upload-hubspot-image`). The body is
  `{content_type, bytes}` with the image base64-encoded; the decoded image is at most 2 MiB. 2 MiB
  rather than larger because the request body is bounded at 4 MiB for every non-upload route and the
  base64 form of 2 MiB (2,796,204 characters) fits under it; loosening that bound for one route was
  the alternative, and it is a security control. The service returns the HubSpot-hosted URL, which the
  staging request then carries as `hubspotConfig.heroImageUrl`.
- **The bytes are checked, not trusted.** `hubspot.Client.UploadImageBytes` decodes the header and
  refuses (`ErrInvalidImage`, before any request) an empty or oversize body, a non-PNG/JPEG/GIF, a
  declared type that differs from the sniffed one, and a side outside 1 to 8192 pixels. The file is
  public, so "uploaded, then found to be wrong" is not an acceptable order.
- **Safe to retry.** The file name is `email-hero-<12 hex of the content hash>.<ext>` with no
  caller-supplied stem, so the same bytes land on the same file (confirmed against the LF portal: a
  repeated upload returns the same URL). `deriveImageFilename` now strips a trailing content hash
  before appending its own, so the re-host that staging performs on the returned URL does not stack a
  second hash onto the name. HubSpot's CDN serves a losslessly optimised copy of a PNG (a 12,906-byte
  upload was served as 1,125 bytes of the same dimensions), so that re-host usually hashes different
  bytes and writes a second, smaller file, which the email uses: at most two small public files per
  hero.
- **Classification.** The unconfirmed arm is a retryable 503, unlike the campaign create's; the
  rest mirrors it. A permission refusal is a 400 naming the files write scope, except on the shared LF
  connection (500 + ERROR log). `tagHubSpotWriteError` was extracted from `CreateCampaign` so the two
  writes share one taxonomy; `CreateCampaign`'s behaviour is unchanged and its tests still pin it.
- **Chart.** The path is added to BOTH the HTTPRoute regex and the RuleSet (`campaign_manager`),
  and `parity_test.go` has the accepted row plus two rejected ones. The parity test checks curated
  rows rather than enumerating the Goa routes, so a route added without these two edits would have
  been reachable in tests and unroutable in a cluster.

Verification: `go build ./...`, `go vet` on the touched packages and `go test` for
`internal/platform/hubspot`, `internal/dispatch`, `internal/service` and `charts/...` pass. The
Windows-only failures that already exist on `main` (container, okfgen, okfvalidate symlink tests,
googleads dial test) are unchanged. The endpoint was exercised against the real LF portal through a
locally running service: a 600x200 PNG returned 201 with its URL, type, size and dimensions, the URL
served the image publicly, a repeat returned the same URL, and a malformed body, a mismatched type,
an unsupported type and an oversize body were refused (400, 400, 400, 413) without a request to
HubSpot.
