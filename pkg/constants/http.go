// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package constants

import "time"

const (
	RequestIDHeader = "X-Request-ID"

	DefaultShutdownTimeout   = 25 * time.Second
	DefaultReadHeaderTimeout = 15 * time.Second
	// 120s, not 60s: this deadline is installed when the request HEADERS are read and keeps
	// expiring through the body read AND the handler, so it must cover DefaultReadTimeout
	// (90s) plus UploadHandlerHeadroom (30s). At 60s a legitimate slow upload could finish
	// reading with no budget left to answer.
	DefaultWriteTimeout = 120 * time.Second
	DefaultIdleTimeout  = 90 * time.Second
)

// MaxRequestBodyBytes caps how many bytes the server will read from the creative-asset
// upload's request body before refusing it with 413; every other route is held to
// MaxNonUploadRequestBodyBytes.
//
// It exists because the size bounds declared in design/ do NOT bound the wire. The
// creative-asset upload declares MaxLength(41943040) on a base64 `String` attribute --
// the ENCODED ceiling, base64.EncodedLen of the 30 MiB stored-file limit -- but the
// generated validator counts CHARACTERS of that string, and it only ever sees the string
// after goahttp.RequestDecoder's json.Decoder has read the entire request body. Without an
// inbound cap an unauthenticated caller streams an arbitrarily large body and the server
// buffers all of it before any declared limit is consulted. (The base64 DECODE happens later
// still, in the service method after authentication.)
//
// The value is derived, not guessed. Base64 expands by exactly 4/3 with padding
// (RFC 4648 standard alphabet, the encoding the attribute documents), so the largest
// LEGAL upload — 30 MiB of image — arrives as 41,943,040 base64 characters, which is
// 40 MiB to the byte. Only two fields ride in the body — content_type and bytes;
// project_id and brief_id are PATH parameters — so the JSON envelope adds just 39
// bytes for the shortest enum value ("image/png") and 50 for the longest
// ("application/x-subrip", #1068), putting the worst case at 41,943,090. A 40 MiB cap would
// therefore reject every maximum-size upload by those bytes. 42 MiB clears it with ~2 MiB of
// headroom, while still bounding the read at a fixed, modest multiple of the largest
// thing the contract admits.
//
// It applies ONLY to the creative-asset upload (middleware.isUploadRequest). Every other
// route is held to MaxNonUploadRequestBodyBytes, because no other endpoint takes a body
// remotely this large and a 42 MiB ceiling on them is 42 MiB of pre-auth allocation per
// request for nothing (#177). Raising design/'s MaxLength requires raising this in step,
// or max-size uploads start failing with 413.
const MaxRequestBodyBytes int64 = 42 << 20 // 42 MiB

// MaxNonUploadRequestBodyBytes caps the request body of every route EXCEPT the creative-asset
// upload, before the body is read.
//
// Why a separate, much smaller cap (#177). Goa decodes the body before the endpoint
// authenticates the caller, so whatever this cap admits is allocated on behalf of a caller nobody
// has checked yet. Those routes are not gated by UploadAdmission, so the per-request cap is the
// only bound on them, and the decoder amplifies it: an `Any` attribute (create-brief's copy,
// keywords, targeting, event_details; a campaign's config; the wizard's sections) materialises as
// boxed interface values several times the size of the JSON it came from. At 42 MiB a single
// request could approach the pod's 512 MiB limit on its own.
//
// Sized from the largest LEGITIMATE body, which is the email wizard's update-sections, not a
// Goa-declared field: its `sections` is ArrayOf(Any), and the bound lives in the service
// (internal/service/email_wizard_sections.go): at most maxWizardSections (120) blocks and an
// assembled body of maxWizardBodyHTML (200,000) runes. The wire size of that body depends on the
// CLIENT's JSON encoder, and the worst case JSON permits is 12 bytes per rune: a rune outside the
// Basic Multilingual Plane (an emoji) escaped as a UTF-16 surrogate pair, `\ud83d\ude00`, which is
// what Python's default encoder writes. 200,000 runes at 12 bytes is ~2.4 MB before the section
// envelopes, so a 2 MiB cap would refuse an email the service renders in full.
// TestNonUploadRoutes_AdmitMaximalWizardSections sends exactly that body and pins it under this
// cap. 4 MiB clears it with headroom while cutting the pre-auth allocation one request can force
// by a factor of 10. Raising the wizard limits requires revisiting this in step.
//
// What it does NOT do: bound how many such requests run at once. Concurrency of unauthenticated
// bodies belongs at the gateway, which can authenticate before reading (see #177).
const MaxNonUploadRequestBodyBytes int64 = 4 << 20 // 4 MiB

// PodMemoryLimitBytes mirrors resources.limits.memory in
// charts/lfx-v2-campaign-service/values.yaml (512Mi).
//
// It is duplicated here because the admission budget below has to be derived from a real
// number, and the authoritative one lives in a chart the Go build cannot read. Duplication
// across a repo boundary is exactly the kind of fact that goes stale silently, so it is not
// left to vigilance: TestPodMemoryLimitMatchesChart parses values.yaml and fails if the chart
// moves without this constant. Change one and the test names the other.
const PodMemoryLimitBytes int64 = 512 << 20 // 512 MiB

// UploadMemoryBudgetFallbackBytes is the per-pod upload memory budget used when neither
// UPLOAD_MEMORY_BUDGET_BYTES nor a cgroup memory limit is available: 40% of PodMemoryLimitBytes
// (~205 MiB). In a container the budget is normally 40% of the limit read from the cgroup, so a
// deployment that overrides resources.limits.memory gets a budget sized for the limit it actually
// runs under (internal/membudget.Resolve).
//
// ONE budget, drawn on by both upload admission points (#179): middleware.UploadAdmission charges
// the WIRE side, UploadAdmissionWeightFor, before the body is read; service.DecodeReserver charges
// the PIXEL buffer, after the header is read and before image.Decode allocates. The two charges do
// not overlap (see UploadAdmissionWeightBytes), so the sum of what every admitted upload holds can
// never exceed the budget. Before #179 each had its own quarter-of-the-pod semaphore and the wire
// weight also counted the pixel buffer, so neither "half the pod" nor any other process-wide figure
// actually held. TestUploadMemoryBudgetComposes asserts the composed property and its effective
// concurrency.
const UploadMemoryBudgetFallbackBytes int64 = PodMemoryLimitBytes / 100 * 40

// CreativeDecodePeakBytes is the largest pixel buffer one creative-asset decode may allocate. It
// mirrors maxCreativeDecodedBytes in internal/service, which is the enforcing constant; a service
// test fails if they drift.
const CreativeDecodePeakBytes int64 = 80 << 20 // 80 MiB

// UploadAdmissionWeightBytes is the WIRE-side weight of the worst legal upload: what
// middleware.UploadAdmission charges before the body is read, and holds for the whole handler.
//
// It deliberately EXCLUDES the pixel buffer. That buffer is charged separately, against the same
// budget, by service.DecodeReserver, because compression severs it from the wire size (a flat
// 4000x4000 PNG is ~68 KiB on the wire and 61 MiB decoded). Before #179 this figure was 128 MiB
// and included the 80 MiB pixel buffer while the decode reservation charged it again, so the two
// bounds double-counted it and could not be added up to reason about the pod.
//
// What it covers, at its peak — the base64 decode in UploadCreativeAsset, before any pixel is
// allocated:
//
//	~42 MiB  the Goa decoder's body buffer (Go frees on GC, not on last use)
//	~40 MiB  the base64 STRING the JSON decoder materialises (design/brief.go)
//	~30 MiB  the base64-decoded slice
//	 = ~112 MiB
//
// UploadCreativeAsset clears the string once decoded, so while the pixel buffer is live what
// coexists is the body buffer, the decoded slice and the pixels: 42 + 30 + 80 = 152 MiB, which is
// below this weight plus CreativeDecodePeakBytes (192 MiB). The composed charge therefore covers
// both peaks of one upload. TestUploadAdmissionWeightCoversTheCoexistingPeak pins both inequalities.
//
// It is the weight of the WORST LEGAL upload, and it is charged only to an upload that is
// actually that large; see UploadAdmissionWeightFor, which prices a request from its declared size.
const UploadAdmissionWeightBytes int64 = 112 << 20 // 112 MiB

// UploadWorstCaseBytes is what ONE worst-case legal upload holds against the shared budget at
// once: its wire weight plus its pixel reservation. The resolved budget is never smaller than
// this (internal/membudget.Resolve), so a maximum-size upload is always admittable on an idle pod.
const UploadWorstCaseBytes = UploadAdmissionWeightBytes + CreativeDecodePeakBytes // 192 MiB

// UploadAdmissionAmplification is how many bytes of WIRE-side resident memory one byte of request
// body may cause this route to allocate before the pixel decode.
//
// The same arithmetic that produced UploadAdmissionWeightBytes, as a ratio so it can price a
// request smaller than the worst case: the worst legal upload is 42 MiB on the wire
// (MaxRequestBodyBytes) and peaks at ~112 MiB wire-side, 112/42 is just under 2.7, so 3 is the
// next whole ratio above it. Deliberately a whole number and an over-estimate: this multiplies a
// CALLER-SUPPLIED length, so every source of error in it must round against the caller.
const UploadAdmissionAmplification int64 = 3

// UploadAdmissionMinWeightBytes floors what any single upload is charged.
//
// Without a floor, size-proportional pricing degenerates: a request DECLARING Content-Length 0
// (or a few bytes) would be charged nothing and the budget would admit unboundedly many of them.
// Each still costs the process a goroutine, a connection and a decoder, so the floor is what
// keeps "many tiny uploads" bounded rather than free.
//
// It applies only to DECLARED lengths. A chunked request declaring nothing at all is NOT floored
// — UploadAdmissionWeightFor charges it the worst-case ceiling, because an undeclared body's
// cost is unknown until it has been read and the permit is taken before the read. See that
// function for why the floor was tried for the undeclared case and reverted.
//
// 8 MiB admits 15 concurrent small DECLARED uploads against the ~125 MiB the wire stage may use of
// the ~205 MiB fallback budget (the rest is reserved for pixel charges, internal/membudget) —
// enough that ordinary traffic never sheds, few enough that the aggregate stays a minority of
// the pod.
const UploadAdmissionMinWeightBytes int64 = 8 << 20 // 8 MiB

// UploadAdmissionWeightFor prices ONE upload against the budget from its DECLARED body size.
//
// Why declared size is safe to trust here, when Content-Length is caller-supplied and a caller
// may lie: the two directions of the lie are not symmetric, and neither one can under-charge.
//
//   - Over-declaring charges the caller MORE than it will spend. That is self-limiting — it
//     exhausts the liar's own admission first — and it is refused outright above
//     MaxRequestBodyBytes by MaxBodyBytes' Content-Length arm.
//   - UNDER-declaring is the dangerous direction, and it is closed downstream rather than here.
//     MaxBodyBytes wraps the body in http.MaxBytesReader, so a request that understates its
//     length cannot then read more than MaxRequestBodyBytes; it is refused with 413 at the read.
//     A liar therefore buys a cheap permit and still cannot spend more than the ceiling this
//     function would have charged it.
//
// Absent or chunked (ContentLength < 0) is charged the WORST-CASE CEILING. Two of those exceed
// the fallback budget (2 x 112 MiB > ~205 MiB), so on a default pod undeclared uploads run
// strictly ONE AT A TIME.
//
// That cost is real and was accepted deliberately, so do not "fix" it by lowering the charge
// without re-reading this block. goa's stock goahttp.RequestEncoder never sets ContentLength, so
// a generated briefs client built with it streams this upload chunked and lands here. A Go
// caller avoids that by passing pkg/uploadclient.RequestEncoder to the generated NewClient,
// which declares the encoded length (issue #183); any client that still sends chunked -- a
// stock-encoder Go caller or a third party -- is serialized here, by design.
//
// The floor was tried here and reverted (when the budget was 128 MiB). Charging the floor (8 MiB) admitted 16 concurrent
// undeclared uploads, and the aggregate that produces is not survivable:
//
//   - internal/service's UploadCreativeAsset holds the base64-DECODED slice (the output of
//     decodeCreativeBytes, up to ~31.5 MiB) live in asset.Bytes through sha256Hex AND the whole
//     CreateAsset insert. So 16
//     admitted uploads coexist holding ~480 MiB of decoded slices alone, on a 512 MiB pod,
//     before any wire buffer.
//   - Neither other control bounds that aggregate. MaxBodyBytes caps ONE body, not the sum.
//     The decode reservation covers only the PIXEL buffer and releases the instant
//     image.Decode returns — it never covers p.Bytes.
//   - What is reachable PRE-AUTH is the buffered body plus the ~40 MiB base64 STRING goa
//     materialises, because the generated handler decodes the request before the endpoint
//     calls authJWTFn. The base64 DECODE is NOT pre-auth: decodeCreativeBytes runs inside
//     UploadCreativeAsset, which the generated endpoint reaches only after authJWTFn returns
//     (gen/.../endpoints.go). The aggregate above is therefore what 16 AUTHENTICATED uploads
//     hold, and it is still the reason the floor was reverted — the decoded slices coexist on
//     one pod whether or not their callers authenticated, and the permit is taken before the
//     read, which is the only point any of it can be bounded.
//
// Both positions were defensible, which is why this comment records the trade rather than just
// the outcome: the floor bought concurrency for the real client and cost the memory bound; the
// ceiling keeps the memory bound and costs concurrency. The memory bound wins because it is the
// property this middleware exists to provide, and because failing safe (a retryable 503 under
// concurrent uploads) beats an OOM that takes the pod down for every route.
//
// The server cannot price what it has not read, so the fix is on the client: declare the length.
// pkg/uploadclient.RequestEncoder does that for the generated client (issue #183), which makes
// undeclared bodies the rare case rather than the default; TestUploadClient_* in
// cmd/campaign-service prove it end to end, and that a chunked upload is still charged the
// ceiling. Uploads are low-frequency, so serialized undeclared uploads remain a throughput cost
// for clients that do not declare, not a correctness one.
func UploadAdmissionWeightFor(contentLength int64) int64 {
	if contentLength < 0 {
		// Unknown length is charged the WORST CASE, so on a default pod undeclared uploads
		// run strictly one at a time. See the doc comment: the server
		// cannot know what a chunked body will spend until it has read it, and the permit is
		// the only bound that runs BEFORE the read.
		return UploadAdmissionWeightBytes
	}
	// Overflow-safe: contentLength is bounded by MaxRequestBodyBytes downstream, but this
	// function must not depend on a bound applied by a different middleware, so the compare
	// happens before the multiply rather than after it.
	if contentLength > UploadAdmissionWeightBytes/UploadAdmissionAmplification {
		return UploadAdmissionWeightBytes
	}
	w := contentLength * UploadAdmissionAmplification
	if w < UploadAdmissionMinWeightBytes {
		return UploadAdmissionMinWeightBytes
	}
	return w
}

// DecodeAdmissionWait is how long a request will wait for DECODE budget before it is shed
// with 503.
//
// It exists because the wait cannot be left to the caller's context. The upload handler passes
// the HTTP request context, and net/http gives a handler's r.Context() no deadline at all:
// http.Server's ReadTimeout and WriteTimeout install deadlines on the SOCKET and never cancel
// that context. An acquisition governed only by it therefore blocks until the client hangs up —
// and because the request is still holding its outer UploadAdmission permit while it waits, an
// unbounded wait here converts a memory bound into permit and goroutine exhaustion. That is a
// hang, not a bound.
//
// Matched to UploadAdmissionWait, and for the same reason: long enough to absorb ordinary
// jitter between two uploads decoding at once, far short of the write deadline so a shed
// request is answered honestly rather than killed with no response. The two admission stages
// are the same control at different points in the request, so they shed on the same clock.
const DecodeAdmissionWait = 250 * time.Millisecond

// UploadAdmissionWait is how long a request will wait for a permit before it is shed with 503.
//
// Short and bounded. Long enough to absorb ordinary arrival jitter so two near-simultaneous
// uploads do not shed one needlessly; far short of DefaultWriteTimeout, so a shed request is
// answered honestly rather than being killed by the write deadline with no response at all.
const UploadAdmissionWait = 250 * time.Millisecond

// MaxRequestHeaderBytes caps the request line and headers of every request (#1152).
//
// net/http reads them before any handler runs, so whatever this admits is allocated for a caller
// nobody has checked yet, and no body cap or upload admission covers it. Left unset, net/http
// allows 1 MiB per request.
//
// Sized from the largest legitimate request: a login token of a few KiB plus the longest query
// string the API bounds, the HubSpot email search's `match` (8 values of 120 characters, about
// 11.5 KiB when every character is a percent-encoded emoji). 64 KiB leaves several times that.
// The values the API does not bound (event_slug, the `q` searches) are far shorter in real use.
// net/http adds 4 KiB of slack of its own and answers 431 above it.
const MaxRequestHeaderBytes = 64 << 10 // 64 KiB

// DefaultReadTimeout bounds the time spent reading an ENTIRE request, headers and body.
//
// DefaultReadHeaderTimeout bounds only the headers, which leaves a slowloris able to dribble a
// body indefinitely — holding a connection, and on the upload route an admission permit, for as
// long as it likes. Without this, the admission budget above could be exhausted by clients that
// never send a complete request at all, which would turn the memory bound into a cheaper denial
// of service than the one it was added to prevent.
//
// The deadlines share one clock, and the binding constraint is net/http's ordering: the WRITE
// deadline is installed when the request HEADERS are read, and it keeps expiring while the
// handler reads the body AND while the handler runs. So every second spent reading the body is a
// second subtracted from the budget available to decode, persist and write the response.
//
// That makes ReadTimeout == WriteTimeout wrong too, not just ReadTimeout > WriteTimeout. Equal
// budgets let a slow body consume essentially the whole write deadline and leave nothing for
// image.Decode, the insert and the response — the same dropped-connection failure as the
// too-long read deadline, reached a different way.
//
// The read budget is therefore held strictly BELOW the write budget, with the difference
// reserved as handler headroom:
//
//	DefaultReadTimeout + UploadHandlerHeadroom <= DefaultWriteTimeout
//
// Sizing: a 42 MiB body is ~34s at 10 Mbps and ~67s at 5 Mbps, so a read budget of 90s covers a
// genuinely slow but real uploader. WriteTimeout is raised to 120s to hold that plus headroom —
// squeezing the read budget instead would reject legitimate uploads from ordinary connections,
// which is a worse failure than a longer deadline on a route already bounded by admission
// control and MaxBodyBytes.
//
// TestServerTimeoutsReserveHandlerHeadroom asserts the inequality on the real server, so changing
// any one of the three without the others fails rather than silently starving the response.
const DefaultReadTimeout = 90 * time.Second

// UploadHandlerHeadroom is the response budget reserved inside WriteTimeout after the body has
// been read: decode, persist, and write. It is not itself a deadline — net/http has no such
// knob — but naming it makes the relationship between the read and write deadlines explicit and
// testable rather than an unwritten assumption about two constants that happen to differ.
//
// 30s is generous for a decode-and-insert that normally completes in well under a second; it is
// sized to survive a slow database rather than to be tight.
const UploadHandlerHeadroom = 30 * time.Second

// DefaultIndexerSyncWait is the X-Sync wait when INDEXER_SYNC_WAIT is unset, the
// indexer-service demo's WAIT_TIMEOUT.
const DefaultIndexerSyncWait = 10 * time.Second

// MaxIndexerSyncWait bounds INDEXER_SYNC_WAIT, and also the write as a whole: a wait is cut so
// the request answers within this long of the write starting. LFX One's API client gives up
// after 30s, so a later answer would reach nobody.
const MaxIndexerSyncWait = 30 * time.Second

// EnvStrictJSONDuplicateKeysEnabled turns the repeated-JSON-key check on the briefs, audiences and
// audience-builder request bodies (cs#850) from logging into refusing. encoding/json keeps the LAST
// of two repeated keys, so {"locationFacet":"profileLocations","locationFacet":"locations"} reaches
// the service as "locations" with no sign the caller sent two values. Every such body is logged
// (middleware.DuplicateKeyRequestDecoder); only the exact value "true" also answers it with a 400
// naming the repeated key's path. Off by default for one release of logs before the contract changes.
const EnvStrictJSONDuplicateKeysEnabled = "STRICT_JSON_DUPLICATE_KEYS_ENABLED"
