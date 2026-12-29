---
type: "Go Package"
title: "internal/middleware"
description: "Package middleware provides HTTP middleware for the service."
resource: "internal/middleware"
---

# internal/middleware

Package middleware provides HTTP middleware for the service.

## Inbound request body cap (LFXV2-3295)

`MaxBodyBytes(limit)` bounds how much of a request body the server will read.
`cmd/campaign-service` applies it per route through `MaxBodyBytesPerRoute(uploadLimit, otherLimit)`:
`constants.MaxRequestBodyBytes` (42 MiB) for the creative-asset upload (`isUploadRequest`, the
same predicate `UploadAdmission` gates on) and `constants.MaxNonUploadRequestBodyBytes` (4 MiB)
for every other route.

**Why per route (#177).** Goa decodes a body before the endpoint authenticates the caller, and
only the upload is gated by `UploadAdmission`, so on every other route the per-request cap is the
ONLY pre-auth bound. While all routes shared the upload's 42 MiB cap, one request to create-brief
(whose `Any` attributes accept arbitrary JSON) could make the decoder allocate tens of MiB, and
several times that once boxed into interface values, before any token was checked. The smaller
cap runs at the same point and through the same two arms as the upload's. It is sized from the
largest legitimate body, the email wizard's `update-sections` (`ArrayOf(Any)`, bounded only in
the service at 120 blocks and a 200,000-rune assembled body): JSON-escaped at the worst case JSON
permits (a surrogate-pair escape, 12 bytes per rune) that is ~2.4 MB, which 2 MiB would refuse. `TestNonUploadRoutes_AdmitMaximalWizardSections` pins that
body under the cap. What it does not bound is concurrency: many sub-cap unauthenticated bodies at once is
the gateway's to own, since only it can authenticate before reading.
`TestNonUploadRoutes_RejectOversizeBodyBeforeDecoding` drives every body-bearing route in the
served OpenAPI document (both the declared and chunked arms) through the real chain.

It exists because the size bounds declared in `design/` do not bound the wire. A Goa `Bytes`
attribute's `MaxLength` is checked by the GENERATED VALIDATOR against the encoded base64 string,
and the validator only sees that slice after `goahttp.RequestDecoder`'s `json.Decoder` has read
the entire body off the socket and materialised that string. (The upload declares that ceiling in base64
CHARACTERS — `MaxLength(41943040)` — because that is the unit the published schema measures; the
30 MiB DECODED ceiling is enforced separately in the handler at `maxCreativeStoredBytes`.) Before this middleware there was no
`http.MaxBytesReader` anywhere in the service — every `LimitReader` in the tree caps an OUTBOUND
response — so an unauthenticated caller could stream an arbitrarily large body to the
creative-asset upload and the server would buffer and decode all of it before any declared limit
was consulted.

Two arms, because a body can exceed the cap in two ways. A `Content-Length` past the cap is
refused up front without reading a byte. A body whose length is absent, understated, or chunked
can only be discovered by reading, so `http.MaxBytesReader` wraps it and the read fails one byte
past the cap. The second arm is what makes this more than a `Content-Length` check: that header is
caller-supplied and a chunked request carries none.

Both arms answer `413` in the service's `{code, message}` JSON shape rather than letting the
overflow surface as a decode failure — an unbounded body reaching the Goa decoder produces a
`400` about malformed JSON, which tells an operator the client sent bad input when the server in
fact refused to read it. Nothing about the body is logged or echoed: the message is fixed, and on
the `Content-Length` arm the bytes are never read at all.

The cap is sized from the largest LEGAL upload, not guessed. Base64 expands by exactly 4/3, so the
30-MiB stored-file ceiling arrives as 41,943,040 characters — 40 MiB to the byte, which is exactly
what the upload's `bytes` attribute declares as `MaxLength`. Only `content_type` and `bytes` travel in the body (`project_id` and `brief_id` are path
parameters), so the JSON envelope adds 39 bytes for the shortest enum value (`"image/png"`) and 50
for the longest (`"application/x-subrip"`, #1068), putting the worst legal body at **41,943,090** — the
SRT case, since `content_type` rides in the body and its length therefore counts. A 40-MiB cap
would reject every maximum-size upload by those bytes; 42 MiB clears it with ~2 MiB of headroom.
Raising the declared `MaxLength` (or the `maxCreativeStoredBytes` ceiling it encodes) requires
raising this constant in step.

Both enum values are driven by `TestUploadRoute_AdmitsMaximumLegalUpload`, and the JPEG case is
what makes the last byte load-bearing: a cap of 41,943,079 passes a PNG-only fixture while
refusing every maximum-size JPEG the contract admits.

In the handler chain the cap sits inside the request-ID/debug/OTel wrappers (so a 413 still
carries a request id and is still traced) but outside the mux, since the Goa decoders behind the
mux are what would otherwise do the buffering.

## Upload admission bound (LFXV2-3295)

`UploadAdmission(budgetBytes, maxBodyBytes, weightFor, wait)` bounds the TOTAL bytes concurrent
uploads may cause the process to allocate. The body cap above bounds ONE request; this bounds how
many run at once.

The distinction is the point. Against a fixed pod memory limit, N concurrent and entirely LEGAL
uploads multiply a per-request allocation until the pod is OOM-killed — a cheap denial of service
that no tightening of a per-request number can fix, because the quantity being bounded is
different in kind.

Placement is the security property, and it is why this is NOT a semaphore inside
`UploadCreativeAsset`. Goa's generated handler calls `decodeRequest(r)` and only then
`endpoint(...)`, and the generated endpoint calls `authJWTFn` as its first statement — so the
body read and the JSON unmarshal both complete BEFORE any JWT is examined (the base64 DECODE now
happens in the service method, after auth — which moves ~30 MiB to the authenticated side but does
not shrink the pre-auth half, since the encoded string is larger than the bytes it encodes). A guard in the service
method would acquire after ~72 MiB had already been allocated for an unauthenticated caller,
bounding only the decode tail while reading as though the problem were solved. Admission
therefore sits immediately outside `MaxBodyBytes` and outside the mux, taking its permit before
the decoder touches the body.

Scope, stated honestly: this bounds the pod's memory. It does not authenticate, and it does not
prevent an unauthenticated body from being read — auth-before-body-read belongs at the gateway.
It ensures such a read cannot happen without first taking a permit from a budget tied to the
pod's real limit.

What the weight accounts, precisely: the WIRE side of the inbound request — the buffered body
and the base64 STRING the JSON decoder materialises for one upload. It does NOT account the decoded PIXEL buffer, and
the two must not be treated as one bound. The weight is priced from `Content-Length`, and image
compression severs the link between wire bytes and decoded bytes: a flat 4000x4000 PNG is ~68 KiB
on the wire and 61 MiB decoded, so it takes the minimum wire permit while allocating a pixel
buffer that permit never paid for. Decoded pixels are charged separately, against the SAME per-pod
budget, by `service.DecodeReserver` — see
`docs/knowledge/code/internal-service.md`. Reading this middleware as covering pixels would make
that second reservation look redundant and invite its removal.

It also does NOT account memory an unrelated path later allocates from bytes stored
earlier. Outbound dispatch reads assets back out of Postgres, but that runs in a dispatch
worker long after the HTTP request returned and released its permit — a different lifetime and code path, not an undercount of this one. Dispatch-side
memory is bounded by its own control on that path: the Meta dispatcher resolves each distinct
asset once per dispatch and caps the total distinct bytes one dispatch may hold, so repeating a
single asset across variants does not multiply what is resident.

**One per-pod budget (#179).** Production installs `UploadAdmissionShared`, charging the
`internal/membudget` budget the container builds (`Container.UploadBudget`), which
`service.DecodeReserver` also charges for the pixel buffer. The wire weight
(`constants.UploadAdmissionWeightBytes`, 112 MiB: body buffer + base64 string + decoded slice)
excludes the pixels, so the two charges never overlap and their sum is a process-wide bound. The
budget is `UPLOAD_MEMORY_BUDGET_BYTES` when set, else 40% of the cgroup memory limit, else 40% of
`PodMemoryLimitBytes` (`UploadMemoryBudgetFallbackBytes`, ~205 MiB), and never below one
worst-case upload (`UploadWorstCaseBytes`, 192 MiB). Its use is exported as
`campaign_upload_memory_budget_in_use_bytes` (size: `campaign_upload_memory_budget_bytes`). Every
`503` on the upload route carries `Retry-After`, including the handler's own when the decode
reservation sheds. Before #179 each point had its own quarter-of-the-pod semaphore and the wire
weight (then 128 MiB) also counted the pixel buffer.

Two refusals, and their ORDER is deliberate. A body whose DECLARED `Content-Length` already
exceeds `maxBodyBytes` is answered `413` immediately, before any permit is sought: that verdict is
permanent and knowable from the headers, so shedding it with a retryable `503` because the budget
happened to be busy would tell the caller to retry something that can never succeed at any size of
budget. The check reads an already-parsed header and consumes no body, so it does not weaken the
pre-auth placement above. An UNDECLARED or chunked body is deliberately not covered here — its
size is unknowable without reading it, so it proceeds through admission and meets `MaxBodyBytes`'
`MaxBytesReader` arm, which is where that case belongs.

The weight is PRICED per request, not charged flat, by `constants.UploadAdmissionWeightFor`. A
flat charge equal to the budget made effective concurrency exactly 1 — a 200 KiB logo held the
same permit as a 30 MiB image. Declared sizes are charged proportionally
(`UploadAdmissionAmplification`) between a floor (`UploadAdmissionMinWeightBytes`, 8 MiB) and the
worst-case ceiling, so ordinary uploads that DECLARE a length run up to ~15 at a time against the ~125 MiB wire share of the
default ~205 MiB budget. The floor applies to declared lengths only — see below for the undeclared case,
which is charged the ceiling and therefore serializes.

Unknown length (chunked or absent, `ContentLength < 0`) is charged the worst-case CEILING. Two
ceilings exceed the default budget, so undeclared uploads run strictly ONE AT A TIME and a
concurrent one is shed with 503.

The floor was tried here and reverted, and the reason is worth keeping because both positions were
defensible. Charging the floor bought concurrency for the generated client — goa's stock
`RequestEncoder` never sets `ContentLength`, so a briefs client built with it streams this upload
chunked and lands on this branch. But the permit is taken BEFORE the body is read, so a
floor charge assumes "small" about a request that may be worst-case, and the aggregate that follows
is not survivable: 16 admitted uploads each hold a decoded slice of up to ~31.5 MiB live in
`asset.Bytes` through `sha256Hex` and the whole `CreateAsset` insert — roughly 480 MiB on a 512 MiB
pod. The body read that feeds it is reachable pre-auth because this middleware sits outside the mux
by design; the decode itself now happens in the service method, after auth, but the permit is taken
before either and must price both.

Neither other control bounds that sum: `MaxBodyBytes` caps ONE body rather than the total, and the
`DecodeReserver` budget covers only the PIXEL buffer and releases the moment `image.Decode`
returns. The permit weight is the only thing that bounds the aggregate, which is why it must not
under-price the case it cannot measure.

So the memory bound wins over throughput here: it is the property this middleware exists to
provide, and a retryable 503 under concurrent uploads fails safe where an OOM takes the pod down
for every route. Uploads are low-frequency, so the cost is throughput, not correctness. The fix is
on the client, not here: [pkg/uploadclient](pkg-uploadclient.md)'s `RequestEncoder` makes the
generated client DECLARE its encoded length, so ordinary uploads are priced by size and this branch
becomes rare rather than the default (issue #183). `TestUploadClient_*` in `cmd/campaign-service`
prove both halves end to end against the real chain: declared uploads run concurrently, and a
chunked one is still charged the whole budget.

Under saturation a request waits a bounded `UploadAdmissionWait` (250 ms, absorbing ordinary
jitter) and is then shed with an explicit `503` plus `Retry-After` in the service's
`{code, message}` shape. Never a `200`, never an empty body: a refusal that surfaced as success
would tell a caller its asset was stored when the body was never read. Non-upload routes are
never gated, so a memory control cannot become an availability regression.

`DefaultReadTimeout` accompanies it: `ReadHeaderTimeout` alone leaves a slowloris able to dribble
a body indefinitely while holding a permit, which would exhaust the budget with requests that
never complete.

## Strict body decoding (`strict_decoder.go`, #985)

`ConnectionRequestDecoder` is the connections server's request decoder (`cmd/campaign-service/server.go`).
It is `goahttp.RequestDecoder` for every route except the POSTs in `strictBodyRouteSuffixes`:
`linkedin-ads/audience-forecast`, `meta-ads/lead-form-creations`, `meta-ads/custom-audience-creations`, `meta-ads/conversion-events`, `reddit-ads/conversion-events`, `reddit-ads/customer-lists` and `reddit-ads/customer-list-changes` (below) and `meta-ads/audience-estimate` (#1128, whose `metaConfig` is free-form,
so only its top level is checked for unknown keys). Such a body is decoded with `DisallowUnknownFields` and must
be one JSON value with nothing but whitespace after it (checked with `Token` returning `io.EOF`:
`More` reports false before a stray `]` or `}`). The forecast takes `linkedInConfig.targeting`, which the create refuses with an
unknown key (dispatch `checkTargetingShape`), so a misspelled `exclude` is refused rather than
dropped into a wider count. A repeated key (`identityjson.Check`, exact or differing in case) is
refused, and so is an explicit null for any of the route's `nonNullKeys` (the forecast's
`location_facet`): typed decoding cannot tell a null from an omitted key, and the create refuses a
null `locationFacet` (`checkLocationFacetShape`) while an omitted one is the default. Any decode
failure returns `errBodyShape`'s fixed sentence: Goa
answers it as a `decode_payload` 400 with the error's text, which the non-echoing encoder does not
rewrite, and `encoding/json`'s own message would quote the caller's key. A read error (the body
cap) passes through unchanged.

A dotted `nonNullKeys` entry names a key inside an object: the forecast lists `bid_pricing` and
each of its keys (#1005), so a null `objective` is refused as the create refuses it
(`checkObjectiveShape`) rather than priced as the strategy's default.

`meta-ads/lead-form-creations` (#1149) is strict too, with `noNulls`: a null at any depth is refused. A Meta
form is live at once and can never be edited, so a misspelled `disclaimer`, or a consent whose `required`
is null, must not publish a form without its consent text. `meta-ads/custom-audience-creations` (#1207) is
decoded the same way, so a misspelled or null field never makes another audience than the one asked for.
`meta-ads/conversion-events` (#1211), `reddit-ads/conversion-events` (#1213) and both Reddit customer list routes (#1214) are too, so a plain `email` is refused rather than dropped.

Three of them also set `maxItems`: a body whose lists hold more items in total than the design allows is refused before
Goa validates it. Goa checks every item of a list it already found too long, and copies all earlier errors for each bad
one, so a few MiB of bad items would otherwise hold a CPU for hours before the caller is authenticated.

## Repeated JSON keys (`duplicate_keys.go`, cs#850)

`DuplicateKeyRequestDecoder` is the request decoder of the briefs, audiences and audience-builder
servers (`cmd/campaign-service/server.go`). For a body Goa decodes as JSON (`application/json`, or
no Content-Type) it decodes the first value exactly as `goahttp.RequestDecoder` does, through a
`TeeReader` so the body is read no further than before, then walks only that value's bytes
(`InputOffset`) once with `identityjson.DuplicateKeyPaths` (exact key comparison, the walker `identityjson.Check` uses for
`ConnectionRequestDecoder`). Trailing bytes the decode ignores neither hide a repeat nor are read. Any
other body, and the creative-asset upload (`isUploadRequest`, whose pre-auth peak
`UploadAdmissionWeightBytes` prices without a second buffer), goes to `goahttp.RequestDecoder` untouched.

Phase 1 only logs: `DuplicateKeyReport` (installed with each server's `Use`) writes one warning per
request after the handler, with `route` (`r.Pattern`), `duplicate_key_paths` (at most 20; a key
longer than 64 bytes or not `[A-Za-z0-9_-]` is written `?` as the path is built, and a path is cut
at 512 bytes), `refused`, `user_agent` (first 200 bytes), and `principal_kind` (`system` for an
Auth0 client-credentials principal ending `@clients`, else `user`), which the services'
`authenticate` notes through `NotePrincipalKind` because JWTAuth runs after the decode. Values and
the principal itself (an LFID username, personal data) are never logged. With `STRICT_JSON_DUPLICATE_KEYS_ENABLED` exactly `true` the
decode returns an error naming the first path, which Goa answers as a `decode_payload` 400 before
the service runs (so no `principal_kind` is logged). Phase 2 turns the flag on after one release of logs.

## Response-writer capabilities

`deferredBufferWriter` wraps every request with a non-nil body, so any interface it fails to
forward is silently lost to every in-mux handler — a type assertion simply returns `ok == false`
with no error anywhere. It implements `Unwrap`, `Flush` and `Hijack` for that reason.

`Flush` is deliberately inert while the response is being held: flushing a buffered response
would put a body describing a truncated request on the wire and make it unrewritable, defeating
the deferred buffering. `Hijack` marks the response committed, since a hijacked connection can no
longer be rewritten to a 413.

See [internal/middleware](../../../internal/middleware).
