---
type: "Go Package"
title: "internal/dispatch"
description: "Per-platform PlatformDispatcher adapters bridging the orchestrator to the channel API clients (six paid ad platforms plus the hubspot email channel), plus the HubSpot audience builder and the audience EXPLORER an operator drives before a brief commits — discovery, suppression and precedent reads that degrade to a partial answer with the gap named, and the one non-idempotent write that does not. The google-ads adapter adds the two keyword-and-bid levers: WriteBid, which refuses unless the row records exactly one ad group and Google itself reports MANUAL_CPC, and AddNegativeKeywords, which pre-reads the campaign's negatives because Google's mutate is atomic and so every keyword actually sent shares one outcome (LFXV2-2665)."
resource: "internal/dispatch"
---

# internal/dispatch

Package dispatch holds the per-platform `PlatformDispatcher` adapters that connect the
orchestrator (`internal/service`) to the ad-platform API clients
(`internal/platform/*`). The orchestrator is agnostic to the platforms — it calls
`Dispatch(ctx, brief, provider, config)` on a registered adapter and expects back a
`*model.Campaign` with `PlatformCampaignID`/`Status`/`Result` populated. This package
is the only place that knows both the orchestrator's contract and the concrete
clients, which is why it lives outside `service` (keeping `service` free of platform
imports) and outside each `platform/*` package (avoiding an import cycle).

## Also here: the audience builder

`AudienceBuilder` (`audience_builder.go`) is NOT a `PlatformDispatcher` — it implements
`service.AudienceBuilder` for the audience build (LFXV2-2774). It lives in this package for the
same reason the adapters do: HubSpot credentials are stored per project as encrypted
connections, so it needs the same `credsSource` resolution, and putting it in `service` would
drag platform clients back into the orchestrator's package.

It resolves its HubSpot client once per BUILD, cached on a context scope created by
`BeginBuild` — not on the builder. The distinction matters in both directions: one build creates
several lists which must all land in the same portal (or the master references ids that do not
exist together), but the builder is a container SINGLETON, so caching on it would pin a
credential for the life of the process and keep using a connection that had since been rotated,
revoked or deleted.

### One reading of an event page (`audience_event_page.go`, 2026-11-27)

`AudienceExplorer.readEventPage` is the single fetch, parse and enrich path for an event page. Both
`eventIdentity` (discovery) and `customEventContext` (interpret) go through it, so drafting an
audience from an event page reads the page and asks the model once, not once per endpoint.

- **Cache.** A reading is kept for `eventPageTTL` (10 minutes) in a map bounded at
  `eventPageMaxEntries` (64), keyed by the trimmed URL. Only a COMPLETE reading is kept: one whose
  brand extraction failed, or whose catalogue lookup ran out of time, is returned but not stored,
  so the next call asks the model, or the now-warm listing, again. A settled miss (the listing does
  not hold the page) is kept. The cached value is copied on the way in and out, so a caller cannot
  change it.
- **Concurrent callers share one reading.** A draft starts interpret and its opt-in discovery
  together, so both used to miss the cache and fetch and ask the model twice. An uncached reading
  runs once per URL through `pageReads` (singleflight), detached from any one caller and bounded
  by `eventPageReadTimeout` (60 seconds); each caller waits under its own context, so one that
  gives up stops only its own wait.
- **The listing beats the markup.** When `SetEventCatalogue` has bound the upcoming-events listing
  ([internal/platform/lfevents](internal-platform-lfevents.md)) and the page is one of its events,
  the listed name, dates and place replace the parsed ones (`withListing`); each is taken only when
  the listing has it, and the dates as a pair. Events-site pages often parse to a browser title and
  no dates, and an event with no dates gets no year, no past editions and no current-registrants
  suppression. The lookup is bounded by `eventLookupTimeout` (4 seconds) and a miss or a timeout
  simply leaves the page's own facts in place.
- **The binding is optional and therefore pinned.** Without a catalogue the explorer compiles and
  serves, reading every page from its markup alone. `EventCatalogueBound` exists so
  `TestNewAudienceExplorer_BindsTheContainersEventListing` in `internal/container` can assert it on
  the explorer the container actually builds.
- **A failed past-editions lookup is not a first-time event.** When the warehouse does not answer,
  `CustomEventContext.PastEditionsUnchecked` is set and interpret adds `pastEditionsUncheckedNote`
  saying the editions could not be checked, instead of reporting that none were found. An edition
  the model proposed that could not be verified is not kept in `registered_for`.

## What each adapter does

1. **Resolve credentials** (shared) — `credsSource.resolve(projectID, provider)` does
   the ONE mechanical step common to every platform: `ConnectionReader.Get` then, on a
   cache miss, `Encryptor.Decrypt`, returning the raw plaintext blob plus the connection's
   non-secret fields (`AccountID`, `ProviderConfig`, `Status`). The `Get` runs on EVERY
   call — it is what the cached entry is validated against — while the decrypt is skipped
   when a live entry matches the row id and version that `Get` just returned; see
   "Credential and client caching" below for the cache, its validation and its lifetime.
   It does NOT interpret
   the plaintext — credential shapes differ per platform (OAuth2 refresh tokens,
   OAuth1 4-tuples, static bearer tokens), so each adapter unmarshals the blob into
   its own credential struct. When the project has NO connection, resolution falls
   back to the reserved `model.SystemProjectID` scope (see below).
2. **Map inputs** (per-platform) — the adapter reads the brief's event destination
   from its top-level `URL` field (with a nested `registrationUrl` in the opaque JSON
   only as a fallback) and the event name from the opaque JSON blobs — read as
   `eventName`, falling back to `name`, which is the spelling the UI writes
   (LFXV2-3259) — plus the
   per-platform config (its OWN nested key — `redditConfig`/`linkedInConfig`/… — out
   of the single `CreateCampaigns` `Input.Config` envelope, via
   `unmarshalPlatformConfig`) onto the client's `CampaignInput`. The **Project** name
   segment is stamped from the authenticated `brief.ProjectID`, NOT from caller JSON
   (it's the data pipeline's attribution join key — see docs/api-catalog.md).
   **Meta additionally RESOLVES creative assets in this step.** A variant may name an
   `imageAssetId` — a creative image uploaded against the brief. `resolveVariantAssets`
   loads each referenced asset's bytes through a narrow read-only port
   (`creativeAssetReader` — a dispatcher must never create an asset), scoped to the
   dispatching brief's project and id so one brief cannot reference another's asset.
   The port carries TWO reads and the ORDER matters: `GetAssetSize` returns `byte_size`
   without touching the `BYTEA`, and the aggregate memory reservation is taken from that
   figure BEFORE `GetAsset` materialises the blob. Reserving after the load would bound
   nothing — every concurrent dispatch would already hold its full allowance by the time
   it blocked on the semaphore. It also means the asset that trips the per-dispatch
   ceiling is refused on its size and never loaded. The resolved bytes are written into a COPY of the variants — for CALLER ISOLATION:
   `cfg.Variants` is read again afterwards (by `campaignFromMeta` for the config
   snapshot and by `Dispatch` for the degraded-ad count), and those readers must see
   the config the caller sent. The copy is NOT what keeps bytes out of storage:
   `meta.AdVariant.ImageBytes` is tagged `json:"-"`
   (`internal/platform/meta/client.go:2469`), so resolved bytes cannot marshal into
   `config_snapshot` even from an in-place write. This runs BEFORE the client is constructed and therefore before
   any upstream call: every failure here — malformed id, unknown or foreign asset, an
   asset with no stored bytes, an unbound store — is wrapped in `notCreated`, so the
   (brief, platform) claim is RELEASED rather than stranded. A bad asset must never fall
   through to a link-only ad: the caller asked for an image, and silently creating an
   imageless ad spends budget on a creative nobody approved. A variant carrying an image
   URL instead resolves to nothing here and is attached by the client as
   `link_data.picture`; supplying BOTH is refused by the client's pre-spend validation.
3. **Call the client** and map the result → `model.Campaign` (upstream id, name, the
   provider result blob in `Result`, and a status, since the orchestrator does not set
   a status on success and `UpsertCampaign` writes it verbatim). The success status is
   `created` normally, or **`created_degraded`** when the campaign was created upstream
   but a non-fatal sub-step is incomplete — a promoted-post/ad that failed or is
   unconfirmed, or fewer ads created than requested. The adapter returns a NIL error in
   the degraded case (the paid campaign exists, so failing the job would mislead and be
   unrecoverable by retry — idempotency short-circuits a re-dispatch), and instead makes
   the shortfall VISIBLE via the distinct status (details are in `Result`/Steps) for a
   human or monitor to reconcile. The orchestrator fills project/brief/job/platform
   (and, for a retained ambiguous orphan, a `pending` status).

## `config_snapshot` is persisted UNENCRYPTED, so URLs are stripped before they reach it

`applyCampaignConfig` marshals the validated per-platform config struct whole into
`Campaign.ConfigSnapshot`, and that column is stored in the clear and outlives the
campaign. A URL's query and fragment are the part of a config most likely to carry a
secret, so every adapter that snapshots one rewrites it first rather than trusting its
contents: `sanitizeSnapshotURL` keeps SCHEME AND HOST and nothing else, failing closed
(to empty) on a value carrying userinfo. `reddit.go` applies it to `PostURL`/`ImageURL`,
`meta.go` to each variant's `ImageURL`.

The PATH used to survive, on the reasoning that a path segment is a route rather than a
secret. `caller-url-must-be-redacted-before-errors-steps-and-snapshots` says otherwise in
as many words — `https://litellm.example.com/sup3r-s3cret/v1` parses with the token as a
PATH segment, and `redactAIProxyURL` took four rounds to stop making that assumption. A
password-reset or magic-link URL is the realistic shape here, and it survives a
query-and-fragment strip untouched. The HOST stays, and that is a different call under
the same rule's two-part test: this column's only reader is a human reconstructing what a
campaign was configured with, and "which site did this link point at" is the whole of what
a redacted URL can still tell them. The path is not load-bearing for that, so it goes;
over-redacting here costs nothing, because unlike an operator-facing error this value is
never used to diagnose anything in the moment.

That test has to be RE-RUN per consumer, and it does not always land the same way. The
twitter client's `displayTwitterUtmURL` builds the Steps entry for the manual workflow —
the destination link an operator PASTES INTO the tweet they post by hand — and it keeps
the path while dropping userinfo, fragment and the brief's pre-existing query. A review
round has read that as the snapshot rule being broken, since both values land in the
unencrypted `campaigns.result`. It is the same rule reaching the other answer: the path
is exactly what is load-bearing for THIS reader. Reduced to scheme+host the link points
at the site root instead of the registration page, and the operator either rebuilds it by
hand from the brief or ships the wrong URL in a real ad. Over-redacting costs nothing in
the snapshot column and costs the whole value of the entry here.

So the residual exposure — a brief whose registration URL hides a secret in its PATH — is
accepted on this one path, and it is accepted because the alternatives are worse rather
than because it is not real. It cannot be screened the way the query is: the query gate
matches a bounded list of KEY NAMES, and a path segment offers no equivalent. Nothing
separates `/reset/abc123` from `/blog/kubecon-recap` except a heuristic that either
catches nothing or fails a create over an ordinary deep link. The same reasoning is why
`rejectCredentialQueryParams` screens only the query on the publication path.

An http(s)-scheme value that will NOT reduce to scheme+host — it does not parse, has
no host, or carries userinfo — fails closed to empty rather than falling through to
the truncating fallback, which keeps the path. `https:///reset/SECRET` parses cleanly
with an EMPTY host and offers no `?`, `#` or `@` to truncate at, and
`https://example.org/reset/SEC%zz` does not parse at all; both used to come back
whole, which is the exposure the reduction exists to close. Nothing legitimate is
lost, because every caller of this helper supplies a URL — a value that announced an
http scheme and will not reduce is malformed input, not data with another meaning.
The truncating branch still serves a value that never claimed to be a URL, such as a
reddit thing id.

"Announced an http scheme" is decided on the SCHEME ALONE, not on `http://`. Requiring the
double slash left one character between a link and a leak: `http:/reset/SECRET` — one
slash, which is how a hand-typed or line-wrapped link arrives — parses with an empty host,
so it failed the reduction, then failed the scheme test, then reached the truncating branch
with no `?`, `#` or `@` to truncate at and was stored whole. The opaque form
`http:reset/SECRET` has the same shape and the same answer. The run pattern matching free
text makes the `//` optional for the same reason; it cannot swallow prose, because
something has to follow the colon with no space between, so a sentence that merely ends a
clause with the word `http:` is never a candidate.

The scheme+host is rebuilt through
`url.URL.String()` rather than concatenated, because `URL.Host` holds the DECODED
authority — a zone-scoped IPv6 literal would come back as `[fe80::1%eth0]`, a bare `%`
that is not a valid escape, turning a well-formed URL into one that no longer parses.

X's `tweetText` is the same exposure through a free-text field. It is operator-authored
prose that routinely carries a registration link, and a link pasted out of a logged-in
browser brings whatever query that session put in it. `sanitizeSnapshotText` rewrites
every `http`/`https` run in the text through `sanitizeSnapshotURL`, so the two paths
cannot drift on what "stripped" means, and leaves the surrounding prose exactly as
written — it redacts links, it does not go looking for secrets in sentences. Runs are
matched greedily up to whitespace or a quote/bracket: sentence-final punctuation is legal
inside a URL, and a run trimmed too eagerly leaves the query behind as bare text, which is
the exact leak this prevents. `]` is one of those terminators — it closes a markdown link
— which cut an IPv6 literal host in half: `https://[2001:db8::1]/reg?t=…` matched only as
far as `https://[2001:db8::1`, and the path AND query survived in the snapshot as prose.

The stop set is therefore drawn from what RFC 3986 excludes from a URI OUTRIGHT, not from
what tends to sit next to one in prose. `'` was in it and did not belong: an apostrophe is
a sub-delimiter, legal in a query, so `…/reg?x=1'api_token=SECRET` ended the run at the
quote and left `'api_token=SECRET` in the snapshot as bare text — the same leak as the
bracket, through a character an operator can type by accident. It is out. The DOUBLE quote
stays, because `"` cannot appear in a URI unescaped. Over-matching is the safe direction
here: swallowing an English possessive's `'s` costs a snapshot nothing, and stopping one
character early costs it a secret.

The pattern also carries no word boundary before the scheme, and that is the same
asymmetry applied to the other end of the run. `\b` was there, and in Go `\b` is defined
over `\w`, which includes `_` — so `_https://events.example/cb?access_token=…` had no
boundary between the underscore and the `h`, matched nothing, and survived whole into the
UNENCRYPTED snapshot. An underscore is how markdown italicises a link and how one arrives
out of most chat clients, so that is a shape real operator prose has. Teaching the
boundary about `_` specifically would have left the identical hole one character over;
dropping it entirely is what the stop-set reasoning already argues for, because the cost
of matching a scheme buried inside a longer word is a mangled fragment of prose and the
cost of missing one is a persisted token. RE2 has no lookbehind either way. The screen in
`internal/platform/twitter` does keep a boundary rule, because the scanner there also
drives t.co length weighting and destination matching, where over-matching changes an
answer; here nothing depends on it.
The pattern now tries a bracketed host first and only then falls back to the general run,
so the terminator still ends a bracketed ordinary URL while an IPv6 authority is matched
whole. That branch admits any non-space run up to the closing `]` rather than a hex/colon
IP grammar, which looks safer and is not: the tighter class rejected the zone-scoped form
`https://[fe80::1%25eth0]/…`, which then fell through to the general alternative and
truncated at the bracket again — reopening the leak for the one host shape the branch
exists to close. Validity is left to `net/url`, because over-matching a bracketed run that
is not a host costs a sanitized fragment of prose while under-matching costs a token.

Requiring a scheme was itself a hole, and it opened the moment the twitter client learned
that X publishes links without one. That client screens `www.host/r?…` and bare
`host.tld/r?…` before it authors a tweet; this redactor still matched only `http(s)://`,
so a scheme-less link the screen merely did not object to — its parameters not on the
denylist, or the campaign written before the screen existed — kept its query and fragment
in the UNENCRYPTED snapshot. Fixing the publication side alone moved the exposure rather
than closing it. `sanitizeSnapshotText` now runs a second pass with the same host grammar
the screen uses, reducing each scheme-less run to its authority and adding no scheme back,
because the operator wrote none.

The two passes need no masking or byte-offset bookkeeping to avoid colliding, only their
order. The scheme-ful pass runs first and strips every query and fragment it rewrites; the
scheme-less pattern only ever matches a run that still HAS one, so a reduced
`https://a.example` is already invisible to it. The one difference from the twitter
pattern is a userinfo prefix: that screen only READS a run, so where it begins costs
nothing, while this one REWRITES it, and a pattern starting at the host would leave
`user:pw@` behind as bare text — the password surviving beside the redacted token.
Consuming the userinfo makes the whole run fail closed, which is the answer
`sanitizeSnapshotURL` already gives.

A third pass follows, for `user:password@host` with NO query — a shape neither of the
other two has anything to say about, since one needs a scheme and the other needs a `?` or
`#`. It is replaced by nothing rather than reduced to a host: a run reaching this pass has
already failed to be either of the other shapes, and which site it pointed at is not worth
the risk of splitting userinfo from authority wrongly on a malformed run. It runs LAST
precisely because it needs no query — earlier, it would take a query-bearing run down to
its host before the pass responsible for queries ever saw it. The colon requirement is the
same one the twitter screen carries, and for the same reason: without it, every email
address in operator copy is erased from the snapshot.

So is the second discriminator. `sanitizeUserinfoSnapshotRun` leaves a run alone only when
`redact.UsernameIsClock` calls the pair a clock (`keynote 14:00@events.example`), a score or
a ratio: at most two digits a side, or a real clock behind any sub-delim except `+`. The X
screen's `userinfoRunIsClockShaped` calls the same function, and deliberately so:
a discriminator living on only one of the two patterns puts the screen and the redactor
back out of agreement, which is the exact defect this third pass was added to fix. The
COST direction differs and this side is the milder one — over-redacting loses a line of
the operator's own copy from a diagnostic snapshot, where over-refusing on the twitter
side blocks a brief before anything is created. Milder is not free, since the snapshot
exists to be read by a human, and the clock test gives up only a bounded residual to buy
it: a pair of at most two digits a side, or a two-digit password <= 59 behind an hour.

A FOURTH pass covers the last shape that reached the snapshot with its path intact: a
scheme-less link whose secret is in the PATH and which carries no query, fragment or
userinfo — `events.example/reset/SECRET`, the password-reset link this whole section names
as the realistic case. One pass needs a scheme, one needs a `?` or `#`, one needs a
userinfo colon; none of them fires on that. It reduces to the host rather than blanking,
which is where it parts company with the userinfo pass: there is no userinfo to split
wrongly, the run begins at the host by construction, and blanking would make the same link
redact differently depending on whether the operator typed `https://` in front of it.

It runs last, and for the same reason the userinfo pass used to be last: it is the least
discriminating of the four, so it must only ever see what the others had nothing to say
about. Every earlier pass rewrites its runs to a bare authority or to nothing, and a bare
authority has no path for this one to match. An `@` still standing when this pass runs
belongs to something an earlier pass kept ON PURPOSE — a clock, a colon-less email — so a
matched run carrying one is returned untouched. Go's `regexp` has no lookbehind, which is
why the pattern consumes the `@` prefix at all: consuming it is the only way to recognise
the shape in order to leave it alone.

This is the ONE point where the redactor deliberately reaches further than the twitter
screen, and the divergence is recorded on both patterns. The two are kept in step on what a
link LOOKS like — the host production, the letter-initial TLD, the punycode and IPv4 forms
— and not on what to do about one, because their cost directions are opposite. This
pattern's only discriminator is a slash, and a slash is everywhere in prose: over-matching
costs a fragment of the operator's copy from a snapshot no one diagnoses anything with,
while over-matching on the publication side refuses a brief X would have accepted, which no
retry fixes. The screen also has nothing to READ in such a run — it asks whether a query or
fragment parameter names a credential, and a path-only run has neither — so mirroring it
would buy refusals and no new detection.

`sanitizeSnapshotURL` applies the same reduction, through the same helper, to a field whose
whole value is that shape. A field and the same link written inside `tweetText` must not
redact differently; a value that is not link-shaped has no dotted TLD-shaped host followed
by a slash and still falls through the truncating branch.

`campaignFromTwitter` sanitizes a COPY of the config, so the
text actually sent to X is untouched.

**Google Ads sitelinks are sanitized the same way, and for the same reason.**
`googleAdsSnapshotConfig` deep-copies the `Sitelinks` slice and reduces each caller-supplied
`finalUrl` through `sanitizeSnapshotURL` before `applyCampaignConfig` persists it, on both
the create and the adoption path. `config_snapshot` is stored UNENCRYPTED, and a registration
URL pasted from a browser brings whatever query that session put in it. The DEEP copy is the
load-bearing half: the config is passed by value but its slice shares a backing array with
the caller's, so sanitizing in place would redact the URL the create path is about to send to
Google and break the sitelink — a worse defect than the one being fixed.

**The Demand Gen creative's five image lists are sanitized the same way.**
`sanitizeSnapshotURLs` applies `sanitizeSnapshotURL` across a list, returning nil for an
empty one so an absent list stays absent in the row, and `googleAdsSnapshotConfig`
deep-copies the whole `demandGenCreative` block before reducing all five. Creative URLs
are the case the signed-URL risk is sharpest: a CDN asset link often carries its
credential IN the query string, so the unencrypted row would otherwise hold a working
key to the asset. Each list is asserted individually in
`TestGoogleAdsSnapshotConfig_SanitizesEveryCreativeURLList` rather than in aggregate —
a helper applied to four of five lists passes any "no secrets anywhere" check as long as
the fifth happens to be empty in the fixture, which is exactly how the fifth list gets
missed. The deep copy matters here more than for sitelinks: the fetch that downloads
these images runs AFTER the snapshot is taken, so sanitizing in place would leave the
create path trying to download a URL with its credentials stripped.

**The Performance Max asset group has five URL lists of its own, and they are not the
same five.** `portraitImages` is shared, `tallPortraitImages` does not exist on an asset
group and `landscapeLogoImages` does not exist on a Demand Gen ad, so
`googleAdsSnapshotConfig` sanitizes its own block rather than reusing the Demand Gen
one, and `TestGoogleAdsSnapshotConfig_SanitizesEveryPerformanceMaxURLList` asserts all
five individually for the reason the Demand Gen test gives.

**The responsive display ad has FOUR URL lists, and they are neither of those sets.**
There is no portrait slot on a display ad, and `squareLogoImages` exists on neither
sibling, so `googleAdsSnapshotConfig` sanitizes a third block of its own and
`TestGoogleAdsSnapshotConfig_SanitizesEveryDisplayURLList` asserts all four individually,
one more time for the same reason. Every `displayAdGroups` entry's creative (#475) carries
the same four lists and goes through the same `sanitizeSnapshotDisplayCreative`, on a copied
group slice so the caller's groups keep the signed URLs the fetch needs;
`TestGoogleAdsSnapshotConfig_SanitizesEveryDisplayAdGroup` pins both halves.

**Promotion and price extensions carry destinations too.** A promotion has one
`finalUrl`; a price extension has one per OFFERING, which is where its deep copy has to
reach. `googleAdsPriceConfig` copied at the top level still shares its `Offerings`
backing array with the caller's config, so sanitizing a row in place would strip the
path off a URL the create path is about to send — the sitelink trap one level deeper.
`TestGoogleAdsSnapshotConfig_DoesNotMutateTheCallersPriceOfferings` pins that, and
`..._SanitizesEveryPriceOfferingURL` asserts every row rather than the first, for the
reason the creative-list tests give. Call extensions are NOT sanitized and NOT part of
the early return's condition set: a phone number is not a URL and carries no query to
strip.

**A lead form carries a URL that is never tagged, and is persisted all the same.** The
privacy-policy URL is the one caller URL the client validates but deliberately does not
UTM-tag, because it is a link Google renders inside the form rather than an ad
destination. That changes nothing here: `config_snapshot` is plaintext either way, so
`googleAdsSnapshotConfig` reduces it on a copied slice like every other caller URL, and
`TestGoogleAdsSnapshotConfig_SanitizesTheLeadFormPrivacyPolicyURL` pins both halves —
the snapshot loses the signing query, and the caller's config keeps the full URL Google
requires. A shallow slice copy suffices here; only the price extension's nested
`Offerings` needs the deep one.

The early return that skips the whole copy names TWELVE fields now — sitelinks,
promotions, prices, lead forms, the Demand Gen creative, video creative, ad list and ad
groups (#460, #474), the asset group, the Display creative, the Display ad groups
(#475) and the Search campaign assets (#477), and deliberately NOT `videoCreative`, which carries YouTube video ids and text and
no URL of any kind, so a config holding only a video creative has nothing to sanitize.
`TestGoogleAdsSnapshotConfig_EachEarlyReturnFieldAlone` sets each of the twelve ALONE with
a signed URL and asserts the snapshot loses the signature, because a config carrying only
one of them taking that return is precisely the bug each condition was added to prevent;
`TestGoogleAdsSnapshotConfig_SanitizesTheAssetGroupAlone`,
`..._SanitizesTheDisplayCreativeAlone`, `..._SanitizesEachNewExtensionAlone`,
`..._SanitizesTheLeadFormPrivacyPolicyURL`, `..._SanitizesDemandGenAdsAlone` and
`..._SanitizesEveryDisplayAdGroup` pin the same per channel with their full slot sets.

This is not redundant with the X client's `rejectCredentialQueryParams`. That refuses a
credential-SHAPED parameter because the text is about to be PUBLISHED, and it is a
denylist that cannot name every credential parameter a registration page might use, and it
does not apply at all to rows written before it existed. The snapshot does not have to
guess, so it keeps nothing.

**Which fields each adapter scrubs.** Per adapter snapshot builder, as of LFXV2-2665:

- `reddit.go` — `PostURL`, `ImageURL` (`sanitizeSnapshotURL`); each variant's `headline`/`body`,
  every `keywords`, `geoTargets`, `subCountryGeoTargets`, `excludedSubCountryGeoTargets`, `subreddits` and `interests` entry, each `negativeKeywords` text (#901), and `callToAction`,
  `conversionPixelId`, `videoGoal` (`sanitizeSnapshotText`) — `redditSnapshotConfig`, #245. Each
  `carouselCards` entry's `destinationUrl` (`sanitizeSnapshotURL`) and `headline`
  (`sanitizeSnapshotText`), #661; its `imageAssetId` is kept verbatim. `textBody` (`sanitizeSnapshotText`), #1215.
- `meta.go` — each variant's `ImageURL` (`sanitizeSnapshotURL`) and `PrimaryText`/`Headline`/
  `Description`, every `geoTargets` entry, `pixelId`, `dsaBeneficiary`, `dsaPayor`
  (`sanitizeSnapshotText`) — `metaSnapshotConfig`, #245.
- `googleads.go` — each sitelink's `finalUrl` (`googleAdsSnapshotConfig`); keyword and ad text
  are kept VERBATIM by design.
- `twitter.go` — `tweetText` (`sanitizeSnapshotText`).
- `microsoft.go` — `timeZone` and every `keywords[].text`, both through `sanitizeSnapshotText`
  (`microsoftSnapshotConfig`); the snapshot is a redacted record, not a verbatim one.
- `hubspot.go` — snapshots only the provenance fields (`hubspotConfigProvenance`); subject and
  body HTML are never stored.
- `linkedin.go` — each variant's `IntroText`/`Headline`/`Name`/`Description`, every `geoTargets[].label`,
  `targetingProfile`, and every `targetingProfiles[].id`/`label`/`skills`/`groups` entry
  (`sanitizeSnapshotText`) —
  `linkedinSnapshotConfig`, #245. Before #245 it persisted the raw `linkedinConfig`.

**#245: LinkedIn, Meta and Reddit free text.** The rule the three builders share is the one
`microsoftSnapshotConfig` set: every caller string the client does not shape-check before a
campaign exists goes through `sanitizeSnapshotText`, and the ad copy is the field that matters —
a password-reset link pasted into an intro text, primary text or body keeps its secret in the
PATH, which a query strip never touches. A field the client REFUSES unless it is a URN, an enum
or a numeric id stays verbatim, and each builder's doc comment names which those are (for
example LinkedIn `imageUrn` and `employerExclusions`, Meta `objective`, `instagramUserId` and `customConversionId`,
Reddit `objective`). A field validated only when it is used — LinkedIn `skills`/`groups` on a
profile `targetingProfile` does not select, Reddit `callToAction` once `postUrl` is
set, `videoGoal` outside `video_views`, Meta `pixelId` outside a pixel objective, Meta
`geoTargets` that `validateGeoTargets` filters — is redacted, because the unused value still
reaches the column as typed. `sanitizeSnapshotTexts` (`creds.go`) is the list form; it keeps nil
as nil and empty as empty so the stored JSON says what the caller sent. Every rewritten slice is
reallocated first, so the platform still receives the full text.
`snapshot_free_text_test.go` builds each snapshot through the adapter's `campaignFrom*` mapper,
gives every field its own marker, and asserts both halves per field.

**The redactors live in `pkg/redact`, and the update path uses them generically.** The pure
string sanitizers (`SnapshotURL`, `SnapshotText` and the run patterns behind them) moved
unchanged to `pkg/redact/snapshot.go`; `creds.go` keeps `sanitizeSnapshotURL` /
`sanitizeSnapshotText` as one-line wrappers, so every adapter above and `creds_test.go` are
untouched and behaviour is byte-identical. The move exists because `internal/dispatch`
imports `internal/service`, so the service cannot import this package without a cycle, and
the service needs the same rules: `UpdateCampaign` (`PUT .../campaigns/{id}`) accepts
`config` as Goa `Any` with no adapter in the loop, and it used to persist that JSON straight
into `config_snapshot`, bypassing every per-adapter scrub listed above. It now walks the
value and runs EVERY string value and object key through `SnapshotText` before persisting (see
[internal/service](internal-service.md), "Campaign config update"). The per-adapter list
above is the CREATE/adoption path only.

**Microsoft scrubs `timeZone` and the links inside keywords.** `campaignFromMicrosoft` persists
`microsoftSnapshotConfig(cfg)`, never the caller's raw `microsoftConfig`. The struct carries no
URL field: the ad's `FinalUrls` is the BRIEF's registration URL plus the client's `utm_*`
params and never reaches the snapshot. `timeZone` is meant to be an enum but is forwarded
UNVALIDATED, so it is caller free text and goes through `sanitizeSnapshotText` (every real enum
value is a bare identifier and passes through unchanged). `keywords[].text` is caller text too —
`validateKeywords` only trims, length-checks and validates the match type, so
`https://example.test/reset/SECRET?token=VALUE` and `example.org/reset/SECRET` are valid keywords
— and goes through the same full `sanitizeSnapshotText`. A link's PATH can carry a token as
readily as its query (knowledge base: `caller-url-must-be-redacted-before-errors-steps-and-snapshots`
— "it kept the path" is a finding), so no keyword exemption is made: the snapshot is a REDACTED
record, and a path-like targeting term is reduced too (`k8s.io/docs tutorial` is stored as
`k8s.io tutorial`, `node.js/express` as `node.js`). What Microsoft receives is not
snapshot-redacted — only the client's own validation applies (trim, canonical match type,
case-insensitive de-duplication); only the stored copy is redacted. The keyword slice is
reallocated first, so the snapshot redaction never reaches the config sent to Microsoft.
`budget`, `cpcBid`, `matchType` (only Exact/Phrase/Broad gets past
the client before a snapshot can be written), `geoTargets` (ISO-2 codes, shape-checked by
the client) and `startDate`/`endDate` (YYYY-MM-DD, validated by the client before anything is
created) cannot carry a URL. The persisted `result` (`microsoft.CampaignResult`) carries no
caller URL: its `Steps` interpolate only ids, counts, geo codes and the validated flight dates,
and its `microsoftAdsUrl` is a deep link the client composes from the account id.

**Microsoft flight dates.** `microsoftConfig.startDate`/`endDate` are optional, YYYY-MM-DD —
the keys and format `metaConfig` uses. The dispatcher passes them to the client as
`CampaignInput.StartDate`/`EndDate`, which validates them before any request and sends them
as the AD GROUP's `StartDate`/`EndDate` (see [microsoft](internal-platform-microsoft.md),
"Flight dates"). `campaignFromMicrosoft` records them on the row through `applyCampaignConfig`,
as Meta's are, so the brief view paces the campaign over its flight — but only when the result
says `FlightApplied` (this run created the ad group with them), the same rule `BidApplied`
sets for the recorded bid. A reused ad group or an UNCONFIRMED partial records no dates; the
config snapshot still keeps what was asked for. Absent dates record none, as before. An invalid date is a `PreflightRefusal` from the client, so `Dispatch` returns it
wrapped in `notCreated` and the claim is released — the same job-time (not synchronous 400)
failure an invalid Meta date gives; `PreflightCreate` does not check dates.

## The claim contract (release vs retain)

The claim is PERMANENT until released — deliberately NOT auto-reclaimed on a timer. `pending`
is overloaded: it marks both a claim merely in flight AND an AMBIGUOUS dispatch outcome, which
the orchestrator persists as `pending` precisely because the provider MAY already have created
a paid campaign. No column distinguishes the two, so a time-based reclaim would eventually
authorize a DUPLICATE paid create against a campaign that already exists upstream — the exact
failure the claim exists to prevent. Safe automatic recovery needs provider idempotency keys or
an authoritative reconcile first (LFXV2-2665).

The cost is that a pod crashing between claim and release strands a `pending` row that blocks
every future dispatch for that pair, recoverable only by a human. `StuckDispatchClaims` makes
those rows VISIBLE (read-only, `stuckClaimReportAge` = 4m, bounded by `providerCallTimeout` so a
healthy in-flight claim is never reported) instead of leaving them silently invisible until
someone notices a campaign will not dispatch.

**Every stuck claim requires an upstream-platform check before deletion — including a bare
`version = 1` row with no platform id and no result blob.** That shape is NOT evidence the
provider was never called: `dispatchOne` retains the claim WITHOUT upserting when a dispatcher
returns `(nil, nil)`, when it returns an empty upstream id, and when it returns a non-pre-create
`(nil, err)`. In each case a paid campaign may already exist upstream while the row remains
byte-for-byte identical to an abandoned pre-create claim. Confirming that no worker is running
is therefore NOT sufficient to delete: the schema cannot distinguish the two, so the only safe
floor is to check the platform. The `remediation` field on each logged claim states this, and
`version`/`platform_campaign_id`/`has_result` only sharpen WHY the check is owed, never waive it.

The orchestrator single-flight-claims a `(brief, platform)` pair before dispatch and
decides, from the returned error, whether to RELEASE the claim (retry-safe) or RETAIN
it (a blind retry could double-create). Adapters drive that decision:

- A failure that happened BEFORE any upstream create — missing/invalid/undecryptable
  connection, config/validation errors, incomplete credentials, or a client `(nil,
  err)` — is wrapped as a `preCreateError` (via `notCreated`), which implements
  `NoUpstreamCreate() bool`. The orchestrator detects it with `errors.As` and RELEASES
  the claim.
- Any NON-NIL client result returned alongside an error means something may have
  landed upstream, so the adapter hands the campaign back with the error and the
  orchestrator RETAINS the claim. The decision keys on `result == nil` ALONE — NOT on
  whether the campaign id is populated: an ambiguous first-create (or a 2xx with no
  id) returns a non-nil, name-only partial whose `PlatformCampaignID` is EMPTY, and
  that still must retain the claim (LinkedIn even returns a non-nil result carrying a
  `CampaignGroupID` on a definite campaign failure, because the group is permanent).
  The retained row is recorded as a recoverable orphan; its upstream id may be empty
  until reconciled.

The two bullets are INDEPENDENT preconditions on the release, and the orchestrator enforces
both — `dispatchErrIsPreCreate(derr) && campaign == nil`. `NoUpstreamCreate` is only the
ADAPTER's assertion about its own error, while a non-nil campaign is evidence from the same
return that a resource was built; when they disagree the evidence wins and the claim is
RETAINED. Every adapter today returns `preCreateError` with a nil campaign, so the second
term guards a future adapter rather than a live path — but a release here frees the
`(brief, platform)` slot and authorizes a duplicate PAID create, so the conservative term is
kept regardless. The guard tests `campaign == nil` alone, never `PlatformCampaignID != ""`,
for the reason the bullet above gives: the id-less name-only partial is precisely the shape
that must retain.

`NoUpstreamCreate` answers only that one question, so it is not a general "this was a repo
failure" marker and must not be reused as one. `connLoadFailed` (`creds.go`) — the wrap for a
failure to READ the stored connection row — therefore wraps `domain.ErrConnectionLoadFailed`
ALONGSIDE `notCreated`, rather than letting a read-only caller infer a datastore outage from a
claim about the upstream platform it never contacted. The addition is purely additive: every
existing consumer matches on `NoUpstreamCreate` or lands in a default arm, and neither moves.
What it buys is a read-only caller — `TestLinkedinAds` — that can now distinguish "the row could
not be read", a RETRYABLE 503, from a verdict on the connection; see
[internal-service.md](internal-service.md). It is distinct from `ErrNotFound` (the row is absent,
a settled fact) and from `ErrConnectionNotUsable` (the row was read and is unusable), and is the
only one of the three that retrying can fix.

### Slot versions and unique upstream names

A deliberate second campaign on one slot (the service concept's `new_version`) must not
compose the first campaign's upstream name on a provider that treats a matching name as the
same campaign. Microsoft enforces case-insensitive name uniqueness and its find-first lookup
REUSES a match, so `MicrosoftDispatcher` sets `NameSuffix: model.SlotNameSuffix(brief.ID,
model.DispatchSlotVersion(ctx))`: slot 1 is the bare brief id (every existing name and retry is
byte-identical) and slot 2+ appends `-<n>` — an internal identifier where the brief id already
sat, not a version label.

**Funnel-stage token (cs-1).** A Microsoft campaign whose CLAIMED ROW carries a funnel stage also
gets the stage as its own name segment before the suffix — `LFX | Search Campaign | <project> |
<event> | ToFU | <brief id>[-<n>]` (`MoFU` / `BoFU` for mid / lower, the vocabulary the data
pipeline's name parser reads) — via `CampaignInput.StageToken`, set from
`model.DispatchLabels(ctx)`, which the orchestrator fills from the claimed row, never the request.
An unlabelled row (every campaign before `000054`, and any created without a stage) sets no token
and composes no stage segment (since #731 every row's name also carries the edition year and a
last Region segment); a retry of a labelled row composes the same name again. The tactic never reaches the Microsoft name. Pinned by
`TestMicrosoft_StageTokenComesFromTheClaimedRow` (golden names).

**Google (cs-2).** `GoogleAdsDispatcher` sets the same `NameSuffix: model.SlotNameSuffix(brief.ID,
model.DispatchSlotVersion(ctx))`, plus `CampaignInput.StageToken` and `CampaignInput.Tactic` from
`model.DispatchLabels(ctx)`. `googleads.ComposeName` builds the budget, campaign AND Search ad group
names from them, so a labelled slot-2 campaign is the 7-segment `LFX | Search Campaign | <project> |
<event> | MoFU | retargeting | <brief id>-2` (budget `LFX | Budget | …`, ad group `LFX | Ad Group |
…`); a stage without a tactic drops the tactic segment, and an unlabelled slot-1 row composes its
legacy 5-segment names byte for byte. Unlike Microsoft, Google's name carries the tactic (the plan's
7-segment Google shape), as its slug except `content-promotion`, written `content-promo` because the
data pipeline's ad-format parser matches `MOTION` anywhere in a name (`googleAdsTactic`); the other
slugs contain none of its format, funnel or channel words. Because every name-keyed Google path takes the composed
name, slot 2 never meets slot 1's: a `DUPLICATE_CAMPAIGN_NAME` on slot 2 means a prior slot-2
attempt (the partial names slot 2, with no id), the budget reuse after `DUPLICATE_NAME` looks up
slot 2's budget name only, and `adoptExisting` searches slot 2's campaign name. The Demand Gen,
Video and Display ad groups keep their event-named `<event> - Demand Gen` style names, which only
need to be unique inside their own campaign. The ad, sitelink and extension URLs' `utm_campaign`
last-resort fallback reads `CampaignInput.UTMCampaignFallback` (the bare brief id), not
`NameSuffix`, so it does not move with the slot (unreachable from the dispatcher today, which
refuses a brief without an event name). Pinned by `TestGoogleAds_NamesComeFromTheClaimedRow`
(goldens, each dispatched twice), `TestGoogleAds_Slot2NeverBindsSlot1ByName`,
`TestGoogleAds_BudgetNameIsUniquePerSlot`, `TestGoogleAds_UTMCampaignDoesNotMoveWithTheSlot`, and
the live `TestLiveGoogleSecondCampaignThroughTheOrchestrator`.

**Reddit and Meta (cs-3).** Both names are the data pipeline's 8-segment `Program | Event |
Region | Objective | Targeting | Ad Format | Project | Funnel` contract, which lf-dbt parses
positionally only when a name has exactly 8 ` | ` segments. `RedditDispatcher` and
`MetaDispatcher` set `CampaignInput.StageToken` and `CampaignInput.Tactic` from
`model.CampaignLabels.NameTokens` (the claimed row's stored labels) and `CampaignInput.SlotToken`
from `model.SlotNameToken(model.DispatchSlotVersion(ctx))` — `""` on slot 1, `#<n>` from slot 2
on. The builders (`buildRedditCampaignName`, `meta.buildCampaignName`) change only two segments:
the stage token replaces the legacy funnel (Reddit `ToFU`, Meta `MoFU`) in segment 8, and the
tactic and slot token are appended to segment 5 (`Intent retargeting #2`). The uniqueness token
never becomes a segment and never touches the Event (2) or Project (7) segments the pipeline joins
on; an unlabelled slot-1 row composes its legacy name byte for byte, and a tactic-only row keeps
the legacy funnel. Tactic tokens come from `model.Tactic.NameToken`, shared with Google
(`content-promotion` → `content-promo`, kept off lf-dbt's substring ad-format parser). For an
8-segment name lf-dbt reads every field BY POSITION, so its `targeting` column holds the raw
segment — `Intent`, `Intent #2`, `Intent retargeting #2` — a distinct value per tactic and slot,
not a normalised Prospecting / Retargeting (the substring parsers are only fallbacks for names
that are not 8 segments). That raw segment is also what gives slot 2 its own
`paid_ads_campaign_key`; a report grouped by targeting splits by slot until lf-dbt normalises it.
Nothing binds slot 2 to slot 1 by name: Reddit never looks a campaign up by name on create, and Meta's `findCampaignByName` runs
only under `CampaignInput.ReconcileByName`, which no dispatcher sets. Length: Reddit's 200-rune
check already covers every composed name before the first request; Meta, which documents no
campaign-name limit, refuses a LABELLED or later-slot name over 255 runes
(`maxLabelledCampaignNameRunes`) before its account GET, and leaves unlabelled names unbounded as
before. Pinned by `TestRedditMeta_NamesComeFromTheClaimedRow` (goldens, each dispatched twice, 8
segments, segment 8 ∈ {ToFU, MoFU, BoFU}), `TestRedditMeta_Slot2NeverBindsSlot1`,
`TestMeta_OverlongLabelledNameIsRefusedBeforeAnyRequest`, the client tests
`TestBuildRedditCampaignName_LabelTokens`, `TestBuildCampaignName_LabelTokens` and
`TestCreateCampaign_OverlongLabelledNameRefusedBeforeAnyRequest` (both packages), and the live
`TestLiveRedditMetaSecondCampaignThroughTheOrchestrator`.

**LinkedIn and X (cs-4).** Both names are the same 8-segment contract —
LinkedIn `Events | <event> | <region> | <Objective> | Prospecting | Static | <project> | MoFU`, X
`Events | <event [year]> | <region> | <objective> | Prospecting | Promoted Post | <project> | MoFU` — and
`LinkedInDispatcher` and `TwitterDispatcher` set `CampaignInput.StageToken`, `Tactic` and
`SlotToken` exactly as Reddit and Meta do (claimed row's labels via
`model.CampaignLabels.NameTokens`, slot via `model.SlotNameToken`). The client builders
(`linkedin.buildCampaignName`, `buildTwitterCampaignName`) put the stage token in segment 8 in
place of the legacy `MoFU` (a tactic-only row keeps `MoFU`) and compose the Targeting segment as
`Retargeting` for the retargeting tactic, else `Prospecting <tactic>`, plus `#<n>` (#587; e.g.
`Retargeting #2`); an unlabelled slot-1 X row composes the same name as before (LinkedIn's region
segment changed for every row in #587, with a legacy-name fallback on reuse), and the group name (`Events | <event [year]> | <project> | <brief id>` since #721) and
X's line-item name carry no slot token. The difference from Reddit and Meta is that both clients REUSE
a campaign by that composed name on create: LinkedIn's `findCampaignByNameInGroup` (inside the
brief's campaign group, which every slot of the brief shares) and X's `findCampaignByName`, which runs on every create. Because
the lookup key is the row-derived name, slot 2 never finds slot 1's live campaign, so it creates
its own, and its children follow it: LinkedIn creatives are created under slot 2's campaign, X's
line item is created (and found by name) under slot 2's campaign and the promoted tweet attaches
to that line item. A retry of the same row composes the same name and reuses its own campaign.
`LinkedInDispatcher` also passes the stored brief's `ID` and `briefEditionYear(brief)` (the year
segment of `event_slug`, else the first year in `event_details.dates`; `linkedin_edition.go`) as
`CampaignInput.BriefID` and `EditionYear` (#721), from the brief and never the request, so the group
is the brief's own and a year-less event name carries its edition year; pinned by
`TestBriefEditionYear` and `TestLinkedIn_NamesCarryTheEdition`. Since #731 `MicrosoftDispatcher`
and `TwitterDispatcher` pass the same `briefEditionYear(brief)` as their `CampaignInput.EditionYear`,
so Microsoft and X names carry the edition too; pinned by
`TestMicrosoft_MadridNameCarriesTheEditionAndRegion` (`LFX | Search Campaign | cncf | KubeCon Europe
2027 | brief-1 | EMEA`) and `TestDispatch_XComposedNameOverflowIsARefusal`.
Length: both clients' existing 255-character campaign-name checks (`maxNameLen`,
`validateEntityName`) run on the composed, labelled name before the first request, so an
over-long labelled or later-slot name is a `PreflightRefusal`, the client returns `(nil, err)`
and the dispatcher releases the claim (`notCreated`); an unlabelled name that fit before still
fits. Pinned by `TestLinkedInX_NamesComeFromTheClaimedRow` (goldens; each row dispatched twice
against a stateful fake that answers the by-name lookup, so the retry reuses and one create is
sent; 8 segments; segment 8 ∈ {ToFU, MoFU, BoFU}), `TestLinkedInX_Slot2NeverBindsSlot1` (slot 1
live in the fake; slot 2 unlabelled and labelled gets its own campaign and its creatives / line
item / promoted tweet), `TestLinkedInX_OverlongLabelledNameIsRefusedBeforeAnyRequest`
(`NoUpstreamCreate`, zero requests), the client tests `TestBuildCampaignName_LabelTokens`
(LinkedIn), `TestBuildTwitterCampaignName_LabelTokens` and
`TestCreateCampaign_OverlongLabelledNameRefusedBeforeAnyRequest` (both packages), and the live
`TestLiveLinkedInXSecondCampaignThroughTheOrchestrator`.

So `model.ProviderSupportsSlotVersions` and `model.ProviderNamesByStage` now hold every ad
platform — Microsoft, Google, Reddit, Meta, LinkedIn and X — and `create-campaigns` refuses
`new_version`, `funnel_stage` and `tactic` with a 400 only for HubSpot, which clones an email under
the same name. A provider joins both in the same change that makes its name unique per slot
version and carries the stage.

## Registration

Adapters are registered in `internal/container` (`registerDispatchers`), called from
BOTH the fast path and the cold-start retry path so the set is identical regardless
of how the DB comes up. A provider without a registered adapter records jobs that
report "no dispatcher registered" (logged as a startup warning via
`logMissingDispatchers`); adapters land incrementally per platform.

The registered set is `registerDispatchers` in `internal/container` — check there for which
providers currently have an adapter rather than duplicating the list here, since it grows
per platform PR and the two drift.

Each adapter interprets its own credential + config shape; see the "Dispatch adapter
(internal/dispatch)" section of the matching platform concept for the per-platform detail:
[reddit](internal-platform-reddit.md), [linkedin](internal-platform-linkedin.md),
[meta](internal-platform-meta.md), [twitter](internal-platform-twitter.md),
[googleads](internal-platform-googleads.md), [microsoft](internal-platform-microsoft.md),
[hubspot](internal-platform-hubspot.md).

## Stored-connection defects are tagged where they are detected

This section is about the six PAID-ADS adapters. HubSpot is a registered dispatcher too and it
is deliberately outside the scope; the table below says why.

Every paid-ads adapter runs the same pre-flight before it contacts a platform: the connection row
must be `active`, its decrypted blob must be valid JSON, the decoded credentials must have every
required field, and (for the paths that need one) an ad account must have been selected. All four
are STORED-STATE defects — a human has to edit the connection, and no amount of retrying helps.

The service layer has exactly one default arm for an error it does not recognize, and it answers
**503**. So an untagged defect is not merely mislabelled: it tells the caller a platform did not
respond, about a platform that was never contacted, and prescribes a remedy (wait, retry) that
cannot ever succeed. Each defect is therefore wrapped with `domain.ErrConnectionNotUsable` — which
selects the status — PLUS a reason sentinel from the fixed vocabulary (`ErrConnectionInactive`,
`ErrCredentialsUndecodable`, `ErrCredentialsIncomplete`, `ErrAccountNotSelected`), which is what
the handler logs. Both are required: the status marker alone logs `reason=unclassified`.

Two properties of this pattern are easy to lose and worth stating outright:

- **The unmarshal error is DROPPED, not wrapped.** It is produced by decoding the DECRYPTED
  credential blob, and `encoding/json` quotes its input — `*json.SyntaxError` names the offending
  character, `*json.UnmarshalTypeError` names the field. Keeping it in the chain puts
  credential-derived bytes within reach of anything that renders or `errors.As`-walks the error.
  Nothing actionable is lost: the remedy is "re-save the credential", not "fix byte 41".
- **The tagging belongs in the SHARED resolve/validate helper, not at each call site.** Where an
  adapter HAS one — Google Ads, Reddit, X/Twitter and Microsoft Ads each route Dispatch,
  `ToggleStatus` and (where wired) `ReadMetrics` through a single helper — tagging it once covers
  every path. Meta gained one in LFXV2-3061 (`resolveMetaCredentials`) and
  LinkedIn in LFXV2-3196 (`resolveLinkedInCredentials`), so every ad adapter now has one. Tagging per-path is how Google Ads ended up correct on discovery while its other
  callers were still bare, before the helper absorbed it.

Which adapters honour it today:

| Adapter | Tagged | Paths covered |
|---|---|---|
| Google Ads | yes | `validateGoogleAdsCredentials` — dispatch, toggle, metrics, discovery |
| Reddit | yes | `resolveRedditClient` — dispatch, toggle, metrics |
| X/Twitter | yes | `validateTwitterConnection` — dispatch, toggle, metrics |
| Microsoft Ads | yes | `validateMicrosoftConnection` — dispatch, toggle, metrics (async Reporting API; default-OFF) |
| Meta | yes | `resolveMetaCredentials` — dispatch, toggle, metrics (LFXV2-3061) |
| LinkedIn | yes | `resolveLinkedInCredentials` — dispatch, toggle, metrics (LFXV2-3196 for toggle and metrics; dispatch joined 2026-10-15 and wraps the result in `notCreated()` to release the claim) |
| HubSpot (email) | **n/a** | out of scope — see below |

HubSpot is listed for completeness, not as a gap. Its checks in `internal/dispatch/hubspot.go`
are bare — inactive row, JSON decode, empty `privateAppToken`, and no ad-account check at all,
because an email connection has no ad account to select. But they are bare on a DIFFERENT axis:
they are wrapped in `notCreated(...)`, the pre-create classification the orchestrator uses to
release the dispatch claim, and campaign create is asynchronous, so none of them is choosing
between a 409 and a 503 the way the six above are. Tagging them would change what a polled job
result says, which is worth doing, but it is a separate question from the status mapping this
section is about — do not read the empty cell as work queued behind LFXV2-3069 part 2.

LinkedIn was the last adapter still inlining `d.creds.resolve(...)` at more than one call site,
so tagging it was an extraction rather than an annotation — Meta was in the same state until
LFXV2-3061 performed exactly that extraction. LFXV2-3196 did the same for LinkedIn's toggle and
metrics paths.

Its `Dispatch` validated inline until 2026-10-15, which meant an empty account id failed with a
bare `notCreated` that never named the missing choice. It now calls `resolveLinkedInCredentials`
(bound to `d.creds.resolve`, so creation stays governed by the forced-system flag) and wraps the
helper's plain classified error in `notCreated()` ITSELF — the Meta, X and Microsoft split. The
helper never needs to know which caller it has, and the claim is still released. Only the org id,
which is creation-only, stays an inline check in `Dispatch`. An account-less connection therefore
reaches the polled job result as `this project's linkedin-ads connection cannot be used as
configured (reason: account_not_selected); nothing was sent` (issue #208's connection-class
sentence), or the LF-system variant when the row is the fallback.

The inline org-id refusal never passes through `systemScoped`, so it once named the PROJECT's
connection even when the credentials came from the LF system fallback row — sending an operator
to fix a row the project does not own. `linkedInMissingOrgIDRefusal` now reads the same
provenance (`res.isFromSystem()`) and uses the #208 sentence heads: `this project's linkedin-ads
connection is missing its org id; nothing was sent`, or `the LF system linkedin-ads connection
is missing its org id; nothing was sent` for the unforced fallback and the forced-system row
alike. It stays a `PreflightRefusal` (copied verbatim into the job result, so "org id" survives)
wrapped in `notCreated()`, raised before any request.

One asymmetry worth carrying: LinkedIn emits `account_not_selected` on toggle and metrics (as
well as create) where Meta does not. LinkedIn's client is constructed with a `RuntimeConfig` naming the account, so an
empty account id cannot reach the platform at all; Meta targets the campaign node by platform id
and never reads the account, so an account cleared after creation must not block pausing.

The full rationale for the classification — including why a decrypt failure splits into two
sentinels, and why an inactive row is refused rather than treated as "pending" — lives in the
Google Ads discussion under *Account discovery* below, since that is where the pattern was first
worked out.

## Status toggle (optional capability)

`StatusToggler` is an OPTIONAL dispatcher interface (separate from `PlatformDispatcher`) —
`ToggleStatus(ctx, projectID, platform, campaign *model.Campaign, status)` — for
pausing/resuming a live campaign on the platform (ACTIVE↔PAUSED). It receives the full
persisted `*model.Campaign` (not just the id) so an adapter can reach any child ids it stored
at creation. The orchestrator's `ToggleCampaignStatus` type-asserts it (returning
`ErrToggleUnsupported` when a platform hasn't wired it), so it can be added platform-by-platform
without touching every adapter.

An UNCONFIRMED client outcome (via `<platform>.IsOutcomeUnconfirmed`) is wrapped in
`unconfirmedToggleError`, whose `Unconfirmed()` the service detects across the package
boundary (same behavioral-interface pattern as `NoUpstreamCreate`) — every adapter that
implements `StatusToggler` follows this contract; see the linked platform concepts below
for which do and their implementation details.

**Where an adapter classifies BOTH an expiry and an unconfirmed outcome, the unconfirmed
check must come FIRST.** A cascading toggle is multi-step, so a credential can die BETWEEN
steps: on LinkedIn's PAUSE the campaign gate is flipped first and the creatives second, so
a mid-cascade 401 arrives as a `partialCascadeError` whose `Unwrap` exposes the inner
expiry — and an expiry-first check matched a state in which delivery had ALREADY stopped,
reporting only "reconnect the connection". Worse, the expiry arm tags the error with
`domain.ErrConnectionNotUsable`, which the service's toggle switch matches ABOVE its own
unconfirmed arm, so the partial cascade answered a non-retryable 409 and the platform-state
ambiguity was never surfaced or logged at all. Both facts are true; the ordering question is
which one a caller can act on. "Verify the platform state before retrying" describes a
partial effect that persists whether or not the credential is ever repaired, whereas
"reconnect" is a precondition the very next call rediscovers. Nothing is lost by
de-prioritising it: `unconfirmedToggleError` WRAPS the cause, so
`errors.Is(err, ErrCredentialsExpired)` still answers true. A PRE-SEND expiry is not
unconfirmed (nothing was sent, nothing applied), so it falls through to the expiry arm and
keeps answering "reconnect", unchanged.

Which children a toggle must reach, any asymmetric ACTIVATE/PAUSE handling, and
whether a platform has wired `StatusToggler` at all, is per-platform and
documented in that platform's own "Dispatch adapter (internal/dispatch)"
section: [reddit](internal-platform-reddit.md), [linkedin](internal-platform-linkedin.md),
[meta](internal-platform-meta.md), [twitter](internal-platform-twitter.md),
[googleads](internal-platform-googleads.md), [microsoft](internal-platform-microsoft.md),
[hubspot](internal-platform-hubspot.md) — not summarized here, since a
platform wiring or changing its toggle behavior would otherwise mean editing
this shared file too.

## Settings readback (optional capability, LFXV2-3067)

`SettingsReader` — `ReadSettings(ctx, projectID, platform, campaign *model.Campaign)
(*model.CampaignSettingsReadback, error)` — reads a campaign's live configuration and
compares it against what the campaign row recorded. Discovered by the same type assertion
`MetricsReader` uses; a dispatcher without it yields
`domain.ErrSettingsReadbackUnsupported` -> 400. **Google Ads, Microsoft Advertising, Meta,
Reddit and X implement it** (LFXV2-2665 added the last four; see "Settings readback on
Microsoft, Meta, Reddit and X" below); LinkedIn and HubSpot do not, and a dispatcher without
it is a 400 rather than a silent empty readback.

**Read-only in two senses, both load-bearing.** It issues no mutating call upstream, and it
never writes back onto the campaign row. `budget_amount`/`budget_type`/`config_snapshot`
record what a dispatch ASKED FOR; overwriting them with an observation would change their
meaning from request to observation, break shape-consistency with every sibling adapter's
rows, and let one transient bad read destroy the only record of the request. Divergence is
information an operator acts on, not state this service reconciles.

**The comparison is per field, and `unknown` is never folded into `match`.**
`model.CompareSettingsField` is the single place the rule lives: `match` and `diverged` both
require BOTH sides to have been read, so an absent side always yields `unknown`. Reporting a
field nobody could read as a match would be a fabricated "they match" — agreement asserted
from an observation that never happened.

The Google Ads adapter compares `budget_amount`, `budget_type`, `campaign_name`,
`advertising_channel_type`, `start_date` and `end_date`, and reports four settings
**upstream-only** — `status`, `budget_delivery_method`, `budget_explicitly_shared` and
`bidding_strategy_type`. Those four share a verdict but NOT a reason, and collapsing the
reasons into one is the mistake to avoid here. Nothing in a Google Ads dispatch config can
express `budget_delivery_method` or `budget_explicitly_shared`, so those two have no
recorded side at all; they are reported anyway because a budget that reads as expected
while being `ACCELERATED` or shared across campaigns is exactly the state that explains a
spend anomaly the compared fields cannot. **`bidding_strategy_type` is a third reason
again:** `googleAdsConfig.BiddingStrategy` now DOES record one, so the recorded side exists
and the field is nonetheless left uncompared on purpose. Comparing it would require mapping
this client's caller vocabulary onto Google's OUTPUT_ONLY `BiddingStrategyTypeEnum`, and
that mapping is unverified exactly where it is ambiguous — `target-cpa` and
`maximize-conversions` are both sent as `maximize_conversions` (except on Demand Gen and Display,
which send the standalone `targetCpa`, #474, #578), and which enum Google reports back for the
targeted one has not been observed — while on the adopt path the row
records a strategy that was never pushed upstream, so the two sides are expected to
disagree. A guessed mapping would report a false divergence on campaigns set exactly as
asked; `unknown` under-informs, a false divergence misinforms, and only the second costs the
operator an investigation. **`status` is upstream-only for an
entirely different reason: the campaign row HAS a `status` column.** It carries this
service's own lifecycle vocabulary — mostly provisioning state (`pending`, `created`,
`created_degraded`, `deleted`) and only sometimes a run state set by the status toggle —
while Google's `ENABLED`/`PAUSED`/`REMOVED` is purely delivery state. The two are different
axes, exactly as `model.PlatformCampaignRef` documents, so comparing them would report a
permanent, meaningless divergence on nearly every campaign. Writing "no column expresses it"
here would be false, and would also imply that adding a column is the fix — it is not.

**`advertising_channel_type` is COMPARED, not upstream-only, and that distinction is easy to
get wrong** — it looks like the other platform observations and it is the only compared field
whose recorded side comes from `config_snapshot` rather than from a column.
`googleAdsConfig.Channel` is marshalled whole into `ConfigSnapshot` by `applyCampaignConfig`
on both the create and the adoption path, so the row DOES record which channel was asked for.
`googleAdsRecordedChannelType` decodes it and expresses it in Google's own vocabulary —
`search` and an ABSENT channel both map to `SEARCH` (absence has meant Search since before the
field existed), `demand-gen` maps to `DEMAND_GEN`, `performance-max` to `PERFORMANCE_MAX`, `video` to `VIDEO` and
`display` to `DISPLAY`. A campaign recorded as demand-gen and
running upstream as `SEARCH` is a real misconfiguration, and passing `nil` for the recorded
side made it permanently `unknown` — the finding could not be produced at all. The recorded
side is still nil, and the verdict still `unknown`, where nothing interpretable was recorded:
a row with no snapshot, a snapshot that is not a JSON object, an object carrying no `"channel"`
key at all (so not one `applyCampaignConfig` wrote — see the recognisability rule below), a
`"channel"` that is not a JSON string, or a channel outside the closed set this service
creates. Claiming `diverged` from a recorded value this
code cannot interpret would be a fabricated finding rather than an observed one. The
`campaign-settings-field` description in `design/brief.go` enumerates that compared list, so
moving a field between compared and upstream-only is a CONTRACT change: the description is
copied verbatim into the generated clients and into both OpenAPI copies, and a stale one
keeps telling every consumer the field can only ever read `unknown`. Re-run `make apigen` and
commit `gen/` plus `cmd/campaign-service/kodata/gen/http/openapi*` with the design edit.
The count of permanently-unknown fields is a RANGE, not a constant — four on a row whose
snapshot records a channel, five on a legacy row without one (it was six/seven before the
flight dates gained a recorded side and stopped being permanently unknown) — precisely because this field's
recorded side depends on the snapshot; any prose stating one number is wrong for the other row. Flight dates
are normalised to the row's `YYYY-MM-DD` before comparison (`googleAdsDateOnly`): Google
returns `yyyy-MM-dd HH:mm:ss` in the ad account's timezone, so comparing the raw strings
would report a divergence for every campaign that actually agrees. The parse is STRICT and a
value that fails it yields an ABSENT upstream side rather than the raw string: a bare
`2026-08-01` with the documented time component missing is byte-identical to the recorded
side's own `YYYY-MM-DD` rendering, so passing it through reported `match` for a value the
code could not validate. The recorded side of both
dates WAS always NULL for Google Ads — its config carried none — and the comparison was
wired through anyway so a future config populating them would start diverging without
anyone having to remember. `googleAdsConfig` now carries `startDate`/`endDate`
(LFXV2-2023), so that recorded side exists and these compare for real. A nil recorded side
is still ordinary rather than a defect: both fields are optional and campaigns created
before they existed have NULL columns. Adoption is NOT in that set — it persists whatever
window the ADOPTING request supplied, so the recorded side reflects that request and not
whatever created the campaign upstream, which is a disagreement the comparison is right to
surface. It also
translates Google's `campaign_budget.period` into `model.BudgetType` via
`googleAdsBudgetTypeFromPeriod` — `DAILY` -> `daily`, `CUSTOM_PERIOD` -> `lifetime` (Google
has no `LIFETIME` value), and `UNKNOWN`/anything else -> unmapped, which fails closed to an
`unknown` verdict rather than manufacturing one.

**Budget amounts are rendered to two decimals ONLY when the upstream value is a whole number
of cents.** `googleAdsUpstreamBudgetAmount` is where the two sides are made comparable, and it
deliberately does not run one uniform format over both. The row's column is `NUMERIC(14,2)`,
so two decimals is the right rendering for a whole-cent budget and is what stops a row holding
`500` and a platform holding `500.00` from being reported as diverging. A SUB-CENT upstream
budget is the exception, and it is the whole point of that function's care: rounding an
upstream `10.004` to `"10.00"` would make it compare EQUAL to a recorded `10.00` and report
`match` for two budgets that genuinely differ. Sub-cent micros are therefore rendered at FULL
precision, so they can only ever read as a divergence.

**The PERIOD selects which budget amount is read, and an unnamed period reads none.**
Google's two amount fields are different quantities — `amount_micros` is a DAILY rate,
`total_amount_micros` a whole-flight CAP — so `googleAdsUpstreamBudgetAmount` picks by
`BudgetPeriod` rather than by whichever field happens to be present. Taking "whichever is
there" is not a reading of the budget but a guess at which question the number answers: a
campaign recorded as a daily `500` against an upstream row carrying only
`total_amount_micros=500000000` and NO period reported `match`, though a 500/day rate and a
500 lifetime cap are different budgets and the equal digits were a coincidence of the units.

The gate reuses `googleAdsBudgetTypeFromPeriod`, so one period cannot name a budget type for
that field while failing to select an amount for this one, and it inherits that function's
fail-closed default: an absent, `UNKNOWN`/`UNSPECIFIED`, or padded `" DAILY "` period selects
nothing and the field reads `unknown`.

**The client relies on this half being here.** `GetCampaignSettings` refuses an amount that
contradicts a NAMED period, and deliberately passes an ABSENT one, because absence means
"Google did not report this field" across all of `CampaignSettings` — pinned by
`TestGetCampaignSettings_UnreadableFieldIsAbsentNotZero` — and cannot start signalling
"inconsistent pair" without breaking that meaning everywhere else. Its comment states that the
partial pair is safe to pass on precisely because the dispatcher yields `unknown`. That was a
claim about behaviour the dispatcher did not yet have; the gate is what makes it true.

**A REMOVED campaign must be REPORTED, and getting that requires an explicit status
predicate.** GAQL excludes removed resources by default unless the filter names `REMOVED`, so
a `FROM campaign WHERE campaign.id = N` query with no status clause silently returns nothing
for a removed campaign — which `GetCampaignSettings` reads as a clean absence `(nil, nil)`,
the dispatcher turns into `ErrPlatformCampaignAbsent`, and the API turns into a 404. That
hides the most actionable divergence this endpoint has. The query names `ENABLED`, `PAUSED`
and `REMOVED` explicitly; there is no "no filter" that includes removed rows. This is the
inverse of `campaign_lookup.go`, which excludes them with `status != 'REMOVED'` so a
tombstone cannot be adopted. Note that a stub-server test cannot catch a regression here: the
stub returns whatever rows the test handed it and performs no filtering, so only the query
TEXT can be asserted.

**Decoding normalises absence, never the value.** `blankToNil` in `campaign_settings.go`
maps a whitespace-only optional field to nil — a blank status or channel type is not a value a
caller can interpret, and comparing `""` against a recorded value would report a divergence
the platform never showed. It does NOT trim the value it keeps, and that half is the one
that is easy to get wrong: it runs BEFORE every consumer that validates these strings, so
trimming would hand them a well-formed value the platform never sent. `googleAdsDateOnly`
parses with a strict layout and WITHHOLDS an unparseable value, returning nil so the field
carries an `unknown` verdict; were it to pass the value through whole, an upstream
`"2026-08-01 "` trimmed to `"2026-08-01"` would become byte-equal to a recorded `YYYY-MM-DD`
and report `match` for a value that never parsed. `googleAdsBudgetTypeFromPeriod` has the same
shape with `" DAILY "`. Normalisation upstream of validation manufactures exactly the
agreement this readback exists to make impossible. Tests that call those helpers with a
literal cannot catch it — they never exercise the decode step — so the guard is pinned at the
client layer instead.

**The consumers have to agree with that, and one of them did not.** Stopping the trim in
`blankToNil` only buys anything if the code it feeds then declines to name the malformed
value. `googleAdsBudgetTypeFromPeriod` was itself calling `strings.TrimSpace` on the period
before matching, which reconstructed the well-formed `DAILY` the platform never sent and
reported `match` against a recorded daily budget — reintroducing, one layer down, the exact
fabrication the client-side change had just removed. It now matches the EXACT `DAILY` /
`CUSTOM_PERIOD` spellings, so a padded value takes the same fail-closed path as `UNKNOWN`:
absent upstream side, `unknown` verdict. `googleAdsDateOnly` now enforces the same
discipline for dates, returning nil rather than the unparsed string — a passthrough is only
safe where the raw value cannot share a spelling with the side it is compared against, and a
date-only value shares it exactly. The general rule: when a decode step stops normalising so that
malformed input stays malformed, every consumer downstream of it must be checked for a trim
of its own — a single one is enough to undo the guarantee for its field.

**And the RECORDED side is a consumer too.** The rule above was applied only downstream of the
upstream decode, so `campaign_name` kept the same defect on the other side of the comparison:
`recordedName` was built as `strPtr(strings.TrimSpace(campaign.CampaignName))` while
`settings.Name` was carried verbatim, so a row holding `" name "` compared EQUAL to an
upstream `"name"` and reported `match`. That row is reachable rather than theoretical —
`UpdateCampaign` assigns `p.Campaign.CampaignName` verbatim with no whitespace validation in
the service layer, in `design/`, or on the column.

`TrimSpace` still has a job on the recorded side, and only one: DETECTING an all-blank legacy
value, which means the row never captured a name and must read `unknown` rather than diverge
against a real upstream one. The distinction to hold is **detect versus produce** — trim to
decide whether a value exists, never to build the value you compare. Deleting the trim
outright would swap one fabricated verdict for another, turning every blank column into a
divergence. A test proving this needs PADDED recorded values: trimming a string with no
surrounding whitespace is the identity, so an unpadded fixture passes against the bug.

Symmetry is the actual invariant, not "never normalise". `budget_amount` runs both sides
through the same numeric formatter, and `advertising_channel_type` trims and lowercases the
recorded value onto a FIXED constant (`"SEARCH"`, `"DEMAND_GEN"`) rather than onto
caller-derived text — neither can manufacture agreement. What must not happen is a
normalisation applied to one side of a string comparison only.

**A default may only be applied over the population it was reasoned about.**
`googleAdsRecordedChannelType` decoded the snapshot into `googleAdsConfig`, whose
`Channel string` cannot distinguish an omitted key, an explicit `"channel": null`, and a
config object carrying no Google Ads fields at all: all three decode to `""` and all three
were reported as a recorded `SEARCH`. Only the first is the legacy caller the default exists
for, and `UpdateCampaign` persists arbitrary caller-supplied `config` JSON, so the other two
arrive from an untrusted request — a fabricated match or divergence against a value nobody
recorded, breaking the "both sides were read" rule.

Recognisability is now decided BEFORE the default, on a property this adapter guarantees:
`applyCampaignConfig` marshals the `googleAdsConfig` STRUCT VALUE whole and no field carries
`omitempty`, so a snapshot this adapter wrote ALWAYS contains the `"channel"` key even when
its value is `""`. Presence of the key is therefore equivalent to "written by this adapter".
The snapshot is decoded into `map[string]json.RawMessage` first, because decoding straight
into the struct is what collapses the three cases; a missing key, a value that is not a JSON
string, and an explicit `null` each yield `nil`/`unknown`. **Absence still means exactly what
it meant before**: the default was never "an empty string means Search", it was "a caller
predating the field means Search", and such a caller's row was written by
`applyCampaignConfig` and so HAS the key with an empty value. Those rows still read `SEARCH`.

One trap worth recording: `json.Unmarshal` of `null` into a `string` SUCCEEDS in Go and leaves
the zero value, so a decode error alone does not catch an explicit null — it needs its own
check before the decode. That gap survived the first version of this fix and was caught only
because the test table enumerated `null` separately from the wrong-typed values.

**Adding a field to `googleAdsConfig` means adding it WITHOUT `omitempty`.** The
recognisability rule above rests on "a snapshot this adapter wrote always contains every key",
and one `omitempty` tag anywhere in the struct silently retires that guarantee for rows written
after it lands. The serving-readiness fields (`negativeKeywords`, `cpcBid`, `startDate`,
`endDate` — see
[internal/platform/googleads](internal-platform-googleads.md) § Search serving readiness)
follow it, and `startDate`/`endDate` are spelled exactly as the meta and reddit configs spell
them so a caller does not learn a third vocabulary for the same idea. All four are passed
straight through to `googleads.CampaignInput`, which owns their validation; the adapter adds no
interpretation of its own. `startDate`/`endDate` also reach `applyCampaignConfig` on BOTH the
create and the adoption path, so the recorded flight-window side is populated whenever the
caller supplied a date and is nil only for rows predating the fields and callers that omit
them.

The LFXV2-2665 targeting, extension and ad-group fields — `excludedGeoTargets`, `geoTargetType` (#699),
`proximityTargets`, `languages`, `adSchedules`, `deviceBidModifiers`, `excludedAgeRanges`,
`excludedGenders`, `sitelinks`, `callouts`, `structuredSnippets` and `adGroups`, plus
`geoTargets` now also carrying raw geo target constant ids (see
[internal/platform/googleads](internal-platform-googleads.md) § Search campaign
completeness) — follow the same rule and the same hands-off posture: each gets its own
JSON-tagged wire type for the reason `googleAdsKeywordConfig` has one, and a mapper that
copies fields and validates nothing.

The #473 Search-parity fields are passed through on the same terms: `path1`/`path2` at the
top level and on each `adGroups[].ads[]` entry, `adGroups[].negativeKeywords` (mapped by
`googleAdsKeywords`, as the campaign-level list is), and `excludedIncomeRanges` and
`excludedParentalStatuses`. Which channel takes each is the client preflight's decision, so
an off-channel value is refused there for the create and the adoption path alike.
`observedDemographics` (#497) is passed through the same way; the client refuses it off
Search. Dispatch refuses any non-empty list first, on any channel, unless
`GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED` is exactly `"true"`
(`googleAdsDemographicTargetingEnabled`). Its request shape passed validateOnly probes on
2026-11-06 (#497), but no live create has exercised it yet, and a wrong guess would fail after
the budget and campaign exist, so the gate stays off until lfx-v2-argocd turns it on.

The #477 fields follow the same rule. `sharedNegativeKeywordLists` is passed through
verbatim. Its type check (#548) is the client's: `CreateCampaign` reads every named set's type
and status before the budget and returns `(nil, err)`. The adapter's ordinary not-created wrap
therefore releases the claim. A refusal reaches the job verbatim (a `PreflightRefusal`), and a
failed read reaches it through `DispatchFailureMessage`'s upstream-status arm.
`TestGoogleAds_SharedListTypeCheckJobMessages` pins both. `searchAssets` is `googleAdsSearchAssetsConfig`: `adImages`, `landscapeAdImages`
(#538) and `businessLogoImages` are `googleAdsImageRefs`, so each entry is a URL or an
`{"imageAssetId": …}` object. All three lists are enumerated by `googleAdsCreativeSlots` (as
`search adImages`, `search landscapeAdImages` and `search businessLogoImages`), beside every
other Google image slot, so stored assets resolve and are budgeted with the rest.
`googleAdsSnapshotConfig` sanitizes all three lists on a deep copy and names `SearchAssets` in its
early return. `googleAdsSearchAssets` maps nil to the zero value.

Two details of those mappers are load-bearing. Each returns **nil** for an empty input, as
`googleAdsKeywords` does, so an omitted field stays nil end-to-end rather than becoming an
empty-but-non-nil slice — and for the per-ad-group fields nil is specifically what the client
reads as "inherit the campaign-level value", so the distinction is not cosmetic. And
`adSchedules[].bidModifier` is a POINTER on the wire type as well as in the client, because an
absent modifier ("no adjustment") must stay distinct from an explicit `0`, which the client
refuses on an ad schedule (Google admits only `0.1`..`10.0` there; `0` is a device exclusion):
a value-typed hop would make every unadjusted interval fail as a `0`.

`demandGenCreative` follows the same pattern one level deeper: a `*googleAdsDemandGenCreativeConfig`
POINTER on the config, so absent and present-but-empty stay distinguishable, mapped by
`googleAdsDemandGenCreative` which answers the zero `googleads.DemandGenCreative` for nil —
the value the platform layer reads as "no creative asked for", which is the pre-existing
no-ad behaviour every Demand Gen campaign created before this feature relies on. Its test
asserts each of the seven lists lands in its OWN slot rather than counting images: a mapper
that crossed `portraitImages` with `tallPortraitImages` would satisfy any count-based check
— both lists non-empty, totals matching — and build the campaign with 4:5 images where
Google wants 9:16.

`demandGenVideoCreative` and `demandGenAdGroups` (#460) follow it: the video creative is a
`*googleAdsDemandGenVideoCreativeConfig` pointer mapped by `googleAdsDemandGenVideoCreative`
(nil to the zero value), and each `demandGenAdGroups` entry carries `name`, `audience` and
`creative` / `videoCreative` pointers of those two config types, mapped by
`googleAdsDemandGenAdGroups` with no checks of its own — the one-creative rule, the cap, the
duplicate names and the audience's account are the client's preflight's. Their image lists
are image slots like every other: `googleAdsCreativeSlots` enumerates the video logo and every
group's five image lists and video logo (labelled `demand gen ad group N …`), so stored-asset
entries resolve in them and `TestGoogleAdsConfigNamesItsAssetInEverySlot` counts them; and
`googleAdsSnapshotConfig` deep-copies the video creative and the group slice, reducing every
URL through `sanitizeSnapshotDemandGenImage` / `sanitizeSnapshotDemandGenVideo`.

`demandGenAds` and each group's `ads` (#474) are lists of `googleAdsDemandGenAdConfig` —
`name` plus `creative` / `videoCreative` pointers of the same two types — mapped by
`googleAdsDemandGenAds` with no checks of its own; the cap, the one-creative rule and the
unique names are the client's. `googleAdsCreativeSlots` enumerates every ad's slots through
`appendDemandGenSlots` (labelled `demand gen ad N …` and `demand gen ad group N ad M …`),
and `googleAdsSnapshotConfig` deep-copies both lists with `sanitizeSnapshotDemandGenAds`;
the snapshot's early return names `demandGenAds` beside `demandGenAdGroups`. On the way
back, `googleAdsToggleTargets` reads each `adGroups` entry's `plannedAds`: a Demand Gen group
holding fewer `adIds` than it planned (ad 2 failed or came back UNCONFIRMED) is still
toggled for the ads it has and is reported in `incomplete_ad_groups`, never read as
complete. `plannedAds` absent (Search, older rows) keeps the old reading.

`performanceMaxCreative` is the same shape again — a pointer on the config, a mapper that
validates nothing, the zero value for nil — and its test asserts nine lists into nine
slots plus four scalars. The trap there is the three TEXT lists rather than the images:
headlines, longHeadlines and descriptions are three distinct Google asset field types, so
a mapper that merged any two would still produce a campaign Google creates, with the
wrong field type on assets it renders differently. `googleads_pmax_wiring_test.go` proves
the wire config actually reaches the client without exercising the asset-group mutates —
reaching those needs real image bytes, and the creative fetch's dial guard and TLS roots
are relaxable only from inside the googleads package, which is the one hole that must not
be opened for a test. It asserts instead that `channel: "performance-max"` reaches the
campaign shell (`PERFORMANCE_MAX`, `maximizeConversions`, no ad group and no ad) and that
a complete asset group gets past every bound and into the fetch, with each list omitted in
turn producing that list's own refusal.

`performanceMaxSearchThemes` and `performanceMaxAudienceSignal` (#461) are top-level config
fields, not members of `performanceMaxCreative`, named for the channel like it and passed
through verbatim; the client's preflight owns every rule, including the refusal off
Performance Max and without a creative. Their dispatch test,
`googleads_pmax_signals_wiring_test.go`, cannot reach the signals mutate for the image-fetch
reason above, so it proves each field mapped by a refusal only the client can produce from
it — signals without a creative, a foreign audience, an over-long theme, either field on
another channel — each before the budget mutate. The same file proves sitelinks, callouts
and structured snippets on `performance-max` reach `campaignAssets:mutate` on the created
campaign, and that a call extension there is refused before anything is created.

`videoCreative` is the same shape a fourth time — a pointer, a mapper that validates nothing,
the zero `googleads.VideoCreative` for nil — but `googleads_video_wiring_test.go` is the one
file of the five that cannot assert a campaign body, because **the Google Ads API cannot
create a Video campaign at all** and dispatch refuses the channel before anything is sent
(see `googleads.CreateVideoCampaign`). It asserts the two things that are still reachable
and still matter. First, the refusal itself: `channel: "video"` must come back wrapping
`googleads.ErrVideoCreateUnsupported` with a nil campaign and — the binding assertion —
`!cap.sawBudget`, because the budget is step 1 and `campaigns:mutate` is step 2, so a
refusal one step late leaves a real billable budget behind per attempt and a retry composes
the same budget name and dies at `DUPLICATE_NAME` instead of reconciling it. Second, the
mapper, proved by WHICH refusal each wire shape produces: omitting any of the four required
lists gives that list's own validation refusal (the validator runs at
`ValidateCampaignInputKind`, ahead of the channel refusal), while omitting the optional
`callToActions` reaches the channel refusal instead — which is what now pins the required
set, and keeps the validator honest while the create path is closed. The cascade's own
payload proofs moved down into the googleads package, where `video_test.go` runs them
against `createVideoCampaignCascade` directly.

The refusal lives in the create switch rather than in `ValidateCampaignInputKind` because
that validator runs BEFORE the adoption branch, and Video ADOPTION and reporting are
legitimately supported — only creation is impossible, so refusing earlier would break a
path Google does serve.

`displayCreative` is the shape a fifth time, and the one that breaks the pattern:
`longHeadline` is a SCALAR here, not a list, so a mapper copied from Performance Max or
Video compiles and silently drops the field or keeps only its first element.
`googleads_display_creative_test.go` pins each of the nine fields to its own slot for that
reason. `googleads_display_wiring_test.go` goes back to the Performance Max shape rather
than Video's — Display fetches image bytes, so the ad mutate is out of reach from here
without opening the dial-guard hole — and asserts that `channel: "display"` reaches the
shell as `DISPLAY` with **no** `advertisingChannelSubType` (the deliberate contrast with
Video's pinned `VIDEO_ACTION`), with one ad group and no ad; that a complete creative gets
past every bound and into the fetch; and that each field omitted in turn produces its own
refusal. The two marketing arrays are omitted ONE AT A TIME in that table, because Google
requires each shape on its own (#437), so a mapper that dropped either array is refused by
that array's own name. The logo arrays and the
call-to-action text are omitted together too, to prove optional means optional.

Display's audiences and placement exclusions (#462) are five more pass-through fields:
`audienceSegments` now reaches the Display cascade too, and `customAudiences`,
`customAffinities`, `userInterests` and `excludedPlacements` map one to one onto
`CampaignInput`. Dispatch decides none of their rules — which channel takes them, the
resource-name shape and the THIS-account check, the bare-domain rule — because the client's
preflight does, on both the create and the `adoptExisting` paths. The one thing Dispatch adds
is a deployment gate, `GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED`, described with the Demand Gen
gate below.
`TestGoogleAds_DisplayAudiencesAndPlacementExclusionsReachTheCriteria` proves each reaches its
oneof arm in the ad group's criteria mutate and the placements the campaign's, and
`TestGoogleAds_ExcludedPlacementsRefusedOnSearch` that the field reaches the preflight off
Display, with no budget sent. None of them silences the "NO geo targeting" warning below: an
audience narrows WHO and a placement exclusion WHERE ON THE WEB, and neither bounds the
geography the campaign spends in.

`displayDemographics` (#499) is `googleAdsDisplayDemographicsConfig`, copied list by list by
`googleAdsDisplayDemographics`; it names no account resource, so no audience gate applies,
and the client refuses it off Display. Its request shape is unprobed, so dispatch refuses any
non-empty list first, on any channel, unless `GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED` is
exactly `"true"`, the same gate as `observedDemographics`.

`displayAdGroups` and `excludedAudienceSegments` (#475) pass through the same way:
`googleAdsDisplayAdGroups` maps each group's name, its creative through the same
`googleAdsDisplayCreative` mapper, its four audience lists and its own
`excludedAudienceSegments`, and the campaign-level `excludedAudienceSegments` maps one to one.
`googleAdsCreativeSlots` enumerates each group's four image slots, labelled
`display ad group <n> <slot>`, so a stored asset named in a group resolves under the same
dispatch-wide budget. `googleads_display_adgroups_test.go` pins the mapping field by field,
the campaign-level exclusion reaching the campaign criteria mutate, a second group's foreign
exclusion refused by that group's name before any budget, both fields refused on Search, the
snapshot and the slot labels. Like the campaign-level creative, a group's ad is out of reach
from here; the cascade is pinned in `display_adgroups_test.go`. Neither field silences the
"NO geo targeting" warning either.

One thing this layer does decide for itself is the post-create "NO geo targeting" warning,
which is the operator's only signal that a campaign will spend wherever the ad account
allows. It counts every POSITIVE shape, so `proximityTargets` silences it exactly as
`geoTargets` does — a radius criterion bounds spend the same way a location criterion
does, and warning about a proximity-only campaign would report a worldwide spend the
criteria prevent. `excludedGeoTargets` deliberately does NOT silence it: an exclusion
narrows an otherwise-unbounded campaign without bounding it, so a campaign carrying only
exclusions still serves wherever the account allows minus a few places, which is precisely
what the warning exists to say out loud. A warning an operator learns to distrust is worse
than none.

The channel rules — proximity, demographics, every extension but sitelinks and the Search
ad-group list are refused on Demand Gen, which takes languages on its ad group (#459),
ad schedules, device exclusions and sitelinks at the campaign level (#474) and its own
`demandGenAdGroups` (#460) and `demandGenAds` (#474), and `demandGenAudience`,
`demandGenVideoCreative`, `demandGenAds` and `demandGenAdGroups` are refused everywhere
else — are deliberately **not** restated here;
`demandGenAudience` is mapped verbatim onto `CampaignInput.DemandGenAudience`, as
`audienceSegments` and `geoTargets` are, once one deployment gate has passed: unless
`GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED` is exactly `"true"`, `Dispatch` refuses any non-empty
`demandGenAudience` as not-created, straight after decoding the config
(`googleAdsDemandGenAudienceEnabled`), and likewise any `demandGenAdGroups` entry with a
non-empty `audience` (`googleAdsDemandGenAdGroupAudiencesSet`, #460), whose refusal names the
entries by 1-based position — never the caller's group names or Audience. A group without an
audience is not gated. That gate is not a channel rule. It is a per-deployment opt-in, off by
default, that ops turns on by setting it to exactly `"true"` in lfx-v2-argocd; it stays off until the
role check below is deployed. The client checks the Audience against the connected Google Ads account (same
customer id). That account is shared by every foundation, and `campaign_manager` includes
foundation executive directors, so `BriefService.CreateCampaigns` also requires
`global_marketing_ops` on the project for any audience (`service.GoogleAdsMarketingOpsInputs`;
`TestSharedAccountInputDetectionAgreesWithTheCreateGate` pins the two detections together, for
this gate and the three below). The flag sits in the adapter so it also covers callers that
reach `Dispatch` directly.

`campaignAudienceSegments` (#513) is mapped verbatim onto `CampaignInput.CampaignAudienceSegments`;
the client refuses it off Search and checks each list against the account. It has no
deployment flag, but it names the shared account's user lists, so the create path counts it for
the `global_marketing_ops` check (`service.GoogleAdsMarketingOpsInputs`, pinned by the same
agreement test).

`demandGenDemographics` (#498, `googleAdsDemandGenDemographicsConfig`) is mapped verbatim onto
`CampaignInput.DemandGenDemographics` (`googleAdsDemandGenDemographics`) once two gates pass:
any `demandGenDemographics` object, `{}` included, needs
`GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED` exactly `"true"`, and a non-empty
`audienceSegments` or (#516) `customAudiences` list (`googleAdsDemandGenDemographicSegmentsSet`,
which names the lists set so the refusal names each), which name existing user lists and
custom audiences, also needs `GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED`. The create path counts those
same lists as an audience for the `global_marketing_ops` check
(`service.GoogleAdsMarketingOpsInputs`, pinned by the same agreement test);
demographics without user lists or custom audiences are not part of it, since the Audience is new and holds only
Google's demographic brackets. Each `demandGenAdGroups` entry's own `demographics` (#518, the
same config type) is mapped onto `DemandGenAdGroup.Demographics` and sits behind the same two
gates. `googleAdsDemandGenGroupDemographicsSet` names the entries for the demographic-targeting
refusal, and `googleAdsDemandGenDemographicSegmentsSet` also names each entry's lists
(`demandGenAdGroups entry 2 demographics.audienceSegments`), the names the create path's
`global_marketing_ops` check uses too.

`GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED` is the same gate for #462's account-owned Display
segments (`googleAdsDisplayAudiencesEnabled`, `googleAdsDisplayAudienceFieldsSet`): unless it is
exactly `"true"`, `Dispatch` refuses a non-empty `customAudiences` or `customAffinities` on any
channel, and a non-empty `audienceSegments` on `display`, right after the Demand Gen gate.
Since #475 it also refuses a non-empty `excludedAudienceSegments` on `display` (on any channel
until #762, which took a Search campaign's out of the gate, as its observed lists are) and, on any
`displayAdGroups` entry, a non-empty `audienceSegments`, `customAudiences`,
`customAffinities` or `excludedAudienceSegments`, named by 1-based position
(`displayAdGroups entry 2 excludedAudienceSegments`): the group list replaces the single ad
group, so without that a caller could move a gated list into a group, and a user list is
account-owned whether it targets or excludes. `TestGoogleAds_DisplayAudienceExclusionsGate`
pins each of the five fields against unset, `""`, `"false"`, `"TRUE"` and `" true"`;
`..._GateOpensOnExactlyTrue` and `..._GateLeavesUngatedGroupInputsAlone` pin the two open
paths.
Search's `audienceSegments` are observation-only and predate it, so they are not behind the
flag; they still name the shared account's user lists, so the create path's role check covers
them (campaign level and each `adGroups` entry).
`userInterests` are not gated either, at the campaign level or on a group: they are Google's
own affinity and in-market categories, the same ids on every account. `excludedPlacements` are not gated: they are public domains, not
account resources, and they only narrow where the campaign appears. Both gates refuse through
`googleAdsInputDisabled`: not-created, and a `domain.PreflightRefusal`, so the asynchronous
create job reports the gate's sentence instead of the generic "platform campaign creation
failed": `google-ads: <fields> is disabled on this deployment (<FLAG> is not "true"); omit
<fields>; or ask an operator to set <FLAG> to "true"`. The two remedies are split by `;`
because a Display refusal joins several fields with `, `.

`GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED` (G14, #965, `googleAdsDemandGenChannelsEnabled`) gates
`googleAdsConfig.demandGenChannels` the same way: any list at all, `[]` included and on any
channel, is refused through `googleAdsInputDisabled` before the budget unless the value is exactly
`"true"`. With it on the list is mapped to `googleads.CampaignInput.DemandGenChannels` verbatim;
every other refusal is the client's `validateDemandGenChannels`. It names no account resource, so
it is in `sharedAccountUngatedFields`. The same gate also runs synchronously in
`GoogleAdsDispatcher.PreflightCreate` (`googleads_preflight.go`, a `service.CreatePreflighter`): it
decodes only the gated keys as raw JSON (so an unrelated wrong-typed field, such as a
`marketingImages` entry, cannot stop the decode before the gated list is read), refused through `googleAdsCreateConfigDisabled` (the same
sentence wrapped in `domain.ErrCreateConfigInvalid`), so the create endpoint answers 400 before any
job exists; `ErrPreflightNotApplicable` otherwise, and the `Dispatch` guard stays as the backstop.
A `demandGenChannels` or `excludedContentLabels` value that is not a JSON array at all is refused
there first, gate on or off, as "must be a list of strings" (`googleAdsPreflightListShape`, #971),
not with the gate's "disabled" message and not as a 202 whose decode fails into a generic job error.
Pinned by `TestGoogleAds_DemandGenChannelsGate`, `TestGoogleAds_PreflightCreate` and
`TestGoogleAds_DemandGenChannelsReachTheAdGroup`.

`GOOGLE_ADS_FREQUENCY_CAP_ENABLED` (G13, #918, `googleAdsFrequencyCapEnabled`) gates
`googleAdsConfig.frequencyCap` the same way: any `frequencyCap` object at all, `{}` included and
on any channel, is refused through `googleAdsInputDisabled` before the budget unless the value is
exactly `"true"`. With it on the cap is mapped to `googleads.CampaignInput.FrequencyCap`
verbatim; the channel, range and unit refusals are the client's `validateFrequencyCap`. It names
no account resource, so it is in `sharedAccountUngatedFields`. Pinned by
`TestGoogleAds_FrequencyCapGate` and `TestGoogleAds_FrequencyCapReachesTheDisplayCampaign`.
`GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED` (C16, #1106,
`googleAdsDemandGenFrequencyCapEnabled`) stacks on it for Demand Gen. It is passed as
`CampaignInput.DemandGenFrequencyCap`, and the client refuses a Demand Gen cap, naming the flag,
until it is on. Pinned by `TestGoogleAds_FrequencyCapRefusedOnDemandGen` and
`TestGoogleAds_FrequencyCapReachesTheDemandGenCampaign`.

`GOOGLE_ADS_IP_EXCLUSIONS_ENABLED` and `GOOGLE_ADS_APP_CATEGORY_EXCLUSIONS_ENABLED` (C14, #1100;
`googleAdsIPExclusionsEnabled`, `googleAdsAppCategoryExclusionsEnabled`) gate
`googleAdsConfig.excludedIpAddresses` and `excludedMobileAppCategories` on the same terms as the
content labels below: a non-empty list is refused before the budget, in `Dispatch` and in
`PreflightCreate`, unless its flag is exactly `"true"`, and a value that is not a list is refused
for its shape. Both are in `sharedAccountUngatedFields`. `googleads_ip_app_exclusions_test.go`
pins them.

`GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED` (G15, #966, `googleAdsContentSuitabilityEnabled`) gates
`googleAdsConfig.excludedContentLabels` the same way: any non-empty list, on any channel and
whatever it holds, is refused through `googleAdsInputDisabled` before the budget unless the value
is exactly `"true"`; an empty list is not gated. With it on the list is mapped to
`googleads.CampaignInput.ExcludedContentLabels` verbatim; the channel and vocabulary refusals are
the client's `validateContentLabelExclusions`. It names no account resource, so it is in
`sharedAccountUngatedFields`. The same gate also runs synchronously in
`GoogleAdsDispatcher.PreflightCreate` (a 400 before any job, as for G14 above). Pinned by
`TestGoogleAds_ContentSuitabilityGate`, `TestGoogleAds_PreflightCreate` and
`TestGoogleAds_ContentSuitabilityReachesTheDisplayCampaign`.

`GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED` (#972, `googleAdsCombinedAudiencesEnabled`) gates
`googleAdsConfig.combinedAudiences` and each `displayAdGroups` entry's `combinedAudiences` the same
way: any non-empty list, at either level, on any channel and whatever it holds, is refused through
`googleAdsInputDisabled` before the budget unless the value is exactly `"true"`
(`googleAdsCombinedAudienceFieldsSet` names the lists); an empty list is not gated. With it on the
lists are mapped to `googleads.CampaignInput.CombinedAudiences` and
`googleads.DisplayAdGroup.CombinedAudiences` verbatim; the channel, shape and account refusals are
the client's. Combined audiences are resources of the shared account, so both paths are in
`sharedAccountGatedFields` and `service.GoogleAdsMarketingOpsInputs` names them (global_marketing_ops
at create). The same gate also runs synchronously in `GoogleAdsDispatcher.PreflightCreate`
(`googleAdsPreflightCombinedAudiencesSet`, each `displayAdGroups` entry decoded on its own). Pinned by
`TestGoogleAds_CombinedAudiencesGate`, `TestGoogleAds_PreflightCreate` and
`TestGoogleAds_CombinedAudiencesReachTheDisplayAdGroup`.

`GOOGLE_ADS_TOTAL_BUDGET_ENABLED` (G16, #956, `googleAdsTotalBudgetEnabled`) gates
`googleAdsConfig.lifetimeBudget` the same way: `true` on any channel is refused through
`googleAdsInputDisabled` before the budget unless the value is exactly `"true"`. With it on the
flag is mapped to `googleads.CampaignInput.LifetimeBudget` verbatim (the channel, date and duration
refusals are the client's `validateTotalBudget`), and `applyCampaignConfig` records the row's
`budget_type` as `lifetime` on both the create and the adoption path. It names no account
resource, so it is in `sharedAccountUngatedFields`. Pinned by `TestGoogleAds_TotalBudgetGate` and
`TestGoogleAds_TotalBudgetRecordedAsLifetime` and `TestGoogleAds_TotalBudgetRecordedOnAdoption`.

`GOOGLE_ADS_TRACKING_ENABLED` (G34, #953, `googleAdsTrackingEnabled`) gates
`googleAdsConfig.trackingUrlTemplate`, `finalUrlSuffix` and `urlCustomParameters` the same way:
any of them set, an empty `urlCustomParameters` list included, is refused through
`googleAdsInputDisabled` before the budget unless the value is exactly `"true"`. With it on they
are mapped to `googleads.CampaignInput.Tracking` verbatim; the format refusals are the client's
`validateURLTracking`. `googleAdsSnapshotConfig` stores only their shape in config_snapshot: an
https:// template reduced to scheme+host (an `{lpurl}` one to the tag alone), the suffix as its
parameter count alone (`[redacted: N parameter(s)]`: a suffix key is unchecked caller text and
can be a URL with a token in it, `TestSnapshotFinalURLSuffix`), and the custom parameters' keys (`TestGoogleAdsSnapshotConfig_RedactsTracking`).
They name no account resource, so they are in
`sharedAccountUngatedFields`. Pinned by `TestGoogleAds_TrackingGate` and
`TestGoogleAds_TrackingReachesTheCampaign`.

`GOOGLE_ADS_DISPLAY_RESUME_ENABLED` (#839, `googleAdsDisplayResumeEnabled`) is not a refusal
gate: exactly `"true"` sets `CampaignInput.DisplayResume`, which lets a Display create that
meets this brief's own stuck campaign add the missing responsive display ad to the existing ad
group once read-only checks prove the state (see the googleads package's Display section).
Anything else keeps the `campaign_name_taken` refusal. `adoptExisting`, when asked for, still
runs first and adopts without the ad. `TestGoogleAds_DisplayResumeFlagReachesTheCreate` pins
that the ad groups are read only for exactly `"true"`. With the flag on the dispatcher also
implements `service.RetainedPartialResumer` for Display configs (a plain retry may take over the
failed create's `pending` row, #898) and passes the claim's reservation to the create as
`CampaignInput.ReserveCampaignID`; off, both are absent (`googleAdsDisplayResumeReservation`).

`GOOGLE_ADS_PMAX_AUDIENCE_SIGNAL_ENABLED` is the third gate of the kind, for #461's
`performanceMaxAudienceSignal` (`googleAdsPMaxAudienceSignalEnabled`): unless it is exactly
`"true"`, `Dispatch` refuses any non-empty value, whitespace included and on any channel, right
after the Display gate, through the same `googleAdsInputDisabled`. Like the Demand Gen gate it is
a per-deployment opt-in, and the client checks the Audience against the connected Google Ads
account. The rest of #461 is
not gated: `performanceMaxSearchThemes` are free text, and the sitelinks, callouts and
structured snippets it admits on Performance Max are text and the caller's own destination
URLs, created as new assets, so none names an existing account resource.
`TestGoogleAds_PerformanceMaxAudienceSignalGate` and
`TestGoogleAds_PerformanceMaxAudienceSignalGateLeavesThemesAlone` pin both halves.

`GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED` is the fourth, for #477's
`sharedNegativeKeywordLists` (`googleAdsSharedNegativeListsEnabled`): unless it is exactly
`"true"`, `Dispatch` refuses any non-empty list, whatever its entries hold and on any channel,
right after the Performance Max gate, through the same `googleAdsInputDisabled`. A list names an
EXISTING shared set, which the client checks against the connected Google Ads account; like the
other three, the gate is a per-deployment opt-in. `searchAssets` is not gated: its images, logo and business name
are the caller's own content, created as new assets. `TestGoogleAds_SharedNegativeListsGate`
and `TestGoogleAds_SharedNegativeListsGateLeavesSearchAssetsAlone` pin both halves.

`GOOGLE_ADS_COUNTDOWN_ENABLED` gates `headlineCountdown` (G12, #916; `googleAdsCountdownEnabled`):
unless it is exactly `"true"`, `Dispatch` refuses any `headlineCountdown` object, `{}` included and
on any channel, right after the shared-list gate, through `googleAdsInputDisabled`. It names no
account resource; it keeps an unprobed request shape off the shared account.
`TestGoogleAds_CountdownGate` and `TestGoogleAds_CountdownReachesTheAPI` pin both halves.

`GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED` (C7, #999; `googleAdsPMaxNegativeKeywordsEnabled`) is a
`Dispatch` refusal like the countdown gate: a non-empty `negativeKeywords` on a `performance-max`
create is refused unless it is exactly `"true"`. Search attached them before the gate and stays
outside it; other channels are refused by the client's preflight whatever the flag says.
`googleads_pmax_negative_keywords_test.go` pins the gate, Search left alone, and the API payload.

`GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED` (C28, #974; `googleAdsDGAudienceSegmentsEnabled`) is
not a dispatch-time refusal: `Dispatch` passes it as `CampaignInput.DemandGenAudienceSegments`,
and `googleAdsDemandGenDemographics` maps `userInterests`, `lifeEvents` and `detailedDemographics`
for the campaign and each group. They are Google reference data, so they stay out of
`googleAdsDemandGenDemographicSegmentsSet` and the marketing-ops gate.
`googleads_dg_audience_segments_test.go` pins the gate and the Audience payload.

`GOOGLE_ADS_DG_TARGET_ROAS_ENABLED` (C8, #1002; `googleAdsDGTargetROASEnabled`) is not a
dispatch-time refusal: `Dispatch` passes it to the client as `CampaignInput.DemandGenTargetROAS`,
and the bid strategy lever passes it to `AllowedBidStrategies` and `PlanBidStrategyChange`. On, Demand
Gen takes a target ROAS (sent as the standalone `targetRoas`); off, the client refuses it as before.
`googleads_dg_target_roas_test.go` pins create and live change with the flag on and off.

`GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED` (C27, #1093; `googleAdsTargetImpressionShareEnabled`)
is not a dispatch-time refusal either: `Dispatch` passes it as `CampaignInput.TargetImpressionShare`
with the three config fields (`impressionShareLocation`, `impressionSharePercent`,
`maxCpcBidLimit`). The bid strategy lever does not pass it, so the live change never offers the
strategy. `googleads_target_impression_share_test.go` pins the gate and the create payload.

`GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED` (C27 part 2, #1104; `googleAdsDisplayViewableCPMEnabled`)
is passed the same way, as `CampaignInput.DisplayViewableCPM`, with `cpmBid` and each
`displayAdGroups[].cpmBid`. The bid strategy lever does not pass it.
`googleads_display_viewable_cpm_test.go` pins the gate, the refusals and the create payload.

`GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED` (C26, #1091; `googleAdsSearchSegmentsEnabled`) is passed to
the client as `CampaignInput.SearchSegments`, whose preflight refuses `userInterests` and
`customAudiences` names in a Search `audienceSegments` (and `adGroups[].audienceSegments`) unless
it is exactly `"true"`. No new config field: `googleads_search_segments_test.go` pins both states.

`GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED` (C9, #1006; `googleAdsDisplayManualCPCEnabled`) is not a
`Dispatch` refusal: it is passed to the client as `CampaignInput.DisplayManualCPC`, whose preflight
refuses `manual-cpc` and any `cpcBid` on Display unless it is exactly `"true"`. Each
`displayAdGroups[]` entry's `cpcBid` maps to `DisplayAdGroup.CPCBid`. The bid edit after create
(`WriteBid`) needs no flag: it keys on MANUAL_CPC and one recorded ad group, so it works on a
one-group Display campaign and refuses several. `googleads_display_manual_cpc_test.go` pins both.

`GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED` (C25, #1088; `googleAdsDisplayContentTargetingEnabled`)
is passed to the client as `CampaignInput.DisplayContentTargeting`, whose preflight refuses
`displayPlacements`, `displayTopics` and `displayKeywords` unless it is exactly `"true"`. The three
are not account resources, so the marketing-ops gate leaves them ungated.
`googleads_display_content_targeting_test.go` pins both states.

`GOOGLE_ADS_DEMAND_GEN_OPTIMIZED_TARGETING_ENABLED` (C16, #1106;
`googleAdsDemandGenOptimizedTargetingEnabled`) gates `googleAdsConfig.demandGenOptimizedTargeting`
in Dispatch: only `true` is refused, through `googleAdsInputDisabled`, before the budget. With it on,
the value is mapped to `CampaignInput.DemandGenOptimizedTargeting` verbatim, and the channel
refusal is the client's. It names no account resource, so it is in `sharedAccountUngatedFields`.
Pinned by `googleads_demandgen_optimized_targeting_test.go`.

The four C15 flags (#1102), `GOOGLE_ADS_PMAX_{CALL,PROMOTION,PRICE,LEAD_FORM}_ASSETS_ENABLED`, are
read through `googleAdsFlagOn` and passed to the client as `CampaignInput.PMaxCallAssets`,
`PMaxPromotionAssets`, `PMaxPriceAssets` and `PMaxLeadFormAssets`. The client refuses a type on
Performance Max while its flag is off, naming it (`refusePMaxExtraAssets`).
`googleads_pmax_extra_assets_test.go` pins the gate and that the client's flag names match the
constants.

`GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED` (C10, #1010; `googleAdsPMaxAgeExclusionsEnabled`) is also
passed to the client, as `CampaignInput.PMaxAgeExclusions`: on, a Performance Max create sends
`excludedAgeRanges` as negative age range criteria; off, the client refuses them before the budget.
Gender exclusions stay refused on PMax either way. `googleads_pmax_age_exclusions_test.go` pins both.

`GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED` (C13, #1096; `googleAdsDisplayCreativeOptionsEnabled`)
gates the Display creative's `youtubeVideoIds`, `mainColor`, `accentColor`, `allowFlexibleColor`
and `formatSetting`, on `displayCreative` and each `displayAdGroups[].creative`. Off, Dispatch
refuses any of them before the budget and `PreflightCreate` returns the same refusal as a 400
(`googleAdsPreflightDisplayOptionsSet` counts any value but null, "" or []).
`googleads_display_creative_options_test.go` pins it.

`GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED` (C11, #1085; `googleAdsPMaxURLExclusionsEnabled`) gates
`performanceMaxUrlExclusions` in `Dispatch` and in `PreflightCreate` (a 400 before any job): any
non-empty list is refused while it is off. On, the entries map verbatim to
`CampaignInput.PerformanceMaxURLExclusions`. It names no account resource, so it is in
`sharedAccountUngatedFields`. The snapshot keeps each entry and its match but none of its url, since a bare path can carry a token. `PreflightCreate` also refuses a non-list value or a non-object entry.
`googleads_pmax_url_exclusions_test.go` pins both.

`GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED` (C11 part 2, #1092; `googleAdsPMaxPageFeedsEnabled`) gates
`performanceMaxPageFeed` the same way, in `Dispatch` and `PreflightCreate`, which also refuses a
feed that is not an object with a list of page objects. It names no account resource, so it is in
`sharedAccountUngatedFields`. The snapshot keeps each page's labels but none of its url.
`googleads_pmax_page_feed_test.go` pins both.

The account each of the four account gates above checks its inputs against is shared by every foundation,
and `campaign_manager` includes foundation executive directors, so the flags alone are not an
authorization boundary. `BriefService.CreateCampaigns` requires `global_marketing_ops` on the
path project for every field the four gates detect, plus Search's `audienceSegments` and `conversionActions`
(`service.GoogleAdsMarketingOpsInputs`, one check per request, 403 naming the fields, 503 when
the check cannot be made). The service cannot import this package, so it decodes the same field
names itself. `TestSharedAccountInputDetectionAgreesWithTheCreateGate` compares its field list,
over a fixed corpus, with one built from `googleAdsDisplayAudienceFieldsSet` and the same
conditions `Dispatch` uses for the other gates. `TestEveryGoogleAdsConfigFieldIsClassifiedForTheMarketingOpsGate`
walks `googleAdsConfig` and its three ad-group entry types by reflection: every JSON field must be
listed as gated or deliberately ungated, so a new field fails CI until it is classified, and each
gated field sent alone must be named by both detections. `conversionActions` is gated as well (owner's
decision, 2026-11-05): it names existing conversion actions on the shared account and no flag
guards it, so on any channel it needs `global_marketing_ops` at create.

The client enforces the channel rules inside its own preflight,
before its first mutate, and `Dispatch` validates unconditionally (including on the adoption
path), so both paths already refuse in one place. A second copy in the adapter could only
drift from it.

**Validate for the RESOLVED kind, which is why the channel switch runs first.** `Dispatch` calls
`ValidateCampaignInputKind(campaignKind, in)`, not the Search-assuming `ValidateCampaignInput`,
and the channel switch was moved ABOVE that call to make the kind available. The ordering is
load-bearing: `preflightCampaignKind` once took its kind only to compose a name, so validating
everything as Search was harmless, but the kind now gates the Search-only refusals. Validating as
Search let a Demand Gen request carrying proximity, criteria, extensions, ad groups or a CPC bid
pass, and adoption — which returns before any create — then accepted it, reinstating for exactly
those fields the accepted-if-a-campaign-happens-to-exist asymmetry the unconditional validate
exists to prevent. The switch is pure-local and contacts nothing, so moving it first keeps the
no-upstream-call guarantee intact.

**`status` is reported but deliberately NOT compared.** The row's `Status` is this service's
lifecycle vocabulary and Google's is `ENABLED`/`PAUSED`/`REMOVED` — different axes (see
`model.PlatformCampaignRef`). Comparing them would report a permanent, meaningless
divergence on every campaign. The upstream value is carried with no recorded counterpart, so
an operator can still SEE that a campaign is paused upstream.

It enforces the account-identity invariant `ReadMetrics` does, and it matters more
here: reading the stored id under a re-pointed connection could return ANOTHER campaign's
configuration, which this endpoint would then report as a divergence of THIS campaign. An
upstream campaign that no longer exists surfaces as `domain.ErrPlatformCampaignAbsent` (404)
rather than an all-`unknown` readback, which would say "we could not read these" when the
truth is far more specific.

It enforces that invariant in TWO arms, and STRICTER than `ReadMetrics`/`ToggleStatus` do
(LFXV2-3067). Absent provenance FAILS CLOSED rather than being waved through: a row recording
no creating customer is not a row that MATCHES the current connection, it is a row nothing has
established anything about, and `created != "" && created != current` read that absence as a
match. Because Google Ads was then the ONLY `SettingsReader`, that fallthrough also made the
handler's documented `ErrCampaignProvenanceUnknown` 409 arm unreachable — a documented error
nothing could produce. The empty case now returns
`errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch)`, joined
so existing `errors.Is(err, ErrCampaignAccountMismatch)` callers keep matching, and the
RECORDED-but-different arm is retained unchanged beside it: the two have different remedies
(re-dispatch versus reconnect the original account), and both are load-bearing. Checked BEFORE
the client is consulted, for the reason `hubSpotCreationPortalID` records — absent provenance
is a purely LOCAL fact, and no answer the platform could give would change it.

The stricter posture is deliberate rather than an inconsistency: this endpoint's whole purpose
is to report a comparison, so a confidently wrong report about another account's campaign is
the precise outcome it exists to prevent, whereas the toggle and metrics paths weigh that risk
against serving legacy rows at all.


## Settings readback on Microsoft, Meta, Reddit and X (LFXV2-2665)

`microsoft_settings.go`, `meta_settings.go`, `reddit_settings.go` and `twitter_settings.go`
implement `SettingsReader` with the same contract as Google's: strictly read-only (GETs, plus
Microsoft's `GetCampaignsByIds` POST, which is a read), never written back onto the row, a side
that was not read is ABSENT and `unknown`. The shared pieces live in `settings_readback.go`
(`recordedSettings`, `settingsMicrosToUnits`, `parseSettingsTimestamp`, `compareNudgedStart`)
and reuse Google's renderers (`formatBudgetUnits`, `formatSubCentBudgetUnits`) and field names,
so all five platforms report in one vocabulary and render amounts one way.

**Each platform reports only what it can answer honestly, in the units its create path
wrote.** Microsoft: one campaign read; `budget_amount` (DailyBudget, account-currency decimal,
read only under a daily `BudgetType`), `budget_type`, `campaign_name` compared;
`status`, `budget_explicitly_shared`, `bidding_strategy_type` upstream-only; no flight dates
(Microsoft campaigns have none — `microsoftConfig.startDate`/`endDate` go on the ad group, which
this reader does not read, so the dates the create path records have no upstream side). Meta: campaign + the
recorded ad set (budget, flight and bid strategy live on the ad set) + the account currency
when there is an amount; minor units are compared through the account's own offset with the
recorded side encoded exactly as `budgetToMinorUnits` sends it (`meta.MinorUnitsExact`, exact
decimal arithmetic), falling back to `round(amount × offset)` only for a fractional pre-#235 row,
which is what that era's encoder sent; a
CBO campaign's ad-set budget is `unknown`, not substituted with the shared campaign budget, unless the row was created with
one (#1205), when the campaign's budget and bid strategy are the ones compared.
Reddit: one campaign read (the create path puts goal, flight and bid strategy on the campaign,
so no ad group is read); the budget is read only when `is_campaign_budget_optimization` is
true, and that flag is reported upstream-only so an `unknown` budget is explained. X: campaign
(budget) + the recorded line item (flight, bid strategy); the budget is compared only when X
REPORTS `budget_optimization` `CAMPAIGN` (a LINE_ITEM campaign's total cap is not the recorded daily
amount), and `budget_optimization` is reported upstream-only. That gate applies to campaigns this
service created too: the create path sends no `budget_optimization` (X's current reference lists
`LINE_ITEM` as the only POST value, so sending `CAMPAIGN` would be undocumented), and which value
X then reports is unverified (v11 announcement: `CAMPAIGN` default; current reference: `LINE_ITEM`).
A created campaign reporting it absent or `LINE_ITEM` reads its budget `unknown` rather than
being assumed `CAMPAIGN`; `TestCreateSendsQueryParams` pins the omission.

**Flight dates compare as UTC calendar dates**, because every create path sends UTC instants
(Meta's end is `23:59:59+0000`). Meta and Reddit nudge a start whose day has begun to dispatch
time + a buffer; `compareNudgedStart` reports a LATER upstream day that is the row's
`CreatedAt` day or the day after (the only days a minutes-long nudge can produce) with both sides and an `unknown` verdict (via `model.UncomparableSettingsField`,
which can only ever say `unknown`) rather than a false `diverged`. An earlier day, or a later
one far from dispatch, stays `diverged`.

**Provenance is Google's rule.** No recorded creating account → `ErrCampaignProvenanceUnknown`
joined with `ErrCampaignAccountMismatch`, BEFORE the connection is resolved (pinned by tests
whose connection reader fails if consulted). A recorded account that differs → mismatch,
before the campaign is read. Where the read answers with an account (Meta's `account_id` —
`GET /{id}` is not account-scoped — Reddit's `ad_account_id`, X's `account_id`) a different
one, or a recorded ad set / line item that belongs to another campaign upstream
(`meta.ErrAdSetNotInCampaign`, `twitter.ErrLineItemNotInCampaign`), is NOT the account
mismatch: the connection already IS the recorded account, so "reconnect the original account"
would be unactionable. It is `domain.ErrCampaignUpstreamIdentityMismatch` (409, fixed
re-dispatch message).
**Adopted rows** read at the campaign level: the child-dependent fields are absent, not errors.

**Definite vs unknown.** A 404 (Reddit, X), `CampaignServiceInvalidCampaignId`
(Microsoft) or a deleted X campaign is `ErrPlatformCampaignAbsent` → 404. **Meta's readback never
reports the campaign absent:** Graph 100/33 on the campaign cannot tell a deleted campaign from
one this token cannot load (and `GET /{id}` is not account-scoped), so it is unverifiable (503)
on every HTTP status — as on the adoption read — and no account probe is sent to try to settle
it; a deleted or archived Meta campaign still answers with that status and is reported as one. A missing CHILD (ad
set / line item) only blanks its fields. Every other failure — transport, 5xx, 401/403, an
exhausted 429, a body `identityjson.Check` refuses, a wrong id echoed, a non-integer or
contradictory amount (a Meta ad set carrying both budgets) — is an ordinary error, answered 503
with no upstream text. Unlike adoption, a DELETED/ARCHIVED Meta or Reddit campaign is reported
with its status rather than as absent: the readback reports what the platform holds.

**Verified only from docs, not live:** each platform's echo of the fields read here (Meta's
`start_time`/`end_time` layout, Reddit's `goal_value` as a JSON number, X's line-item
`start_time` as `...Z`, Microsoft's `BiddingScheme.Type` suffix) is taken from the platform
references and the shapes the sibling budget/bid/adoption reads already parse.

## Budget write (optional capability, LFXV2-2665)

`BudgetWriter` — `WriteBudget(ctx, projectID, platform, campaign *model.Campaign, budget
model.BudgetChange) error` — changes an existing campaign's budget ON THE AD PLATFORM.
Discovered by the same type assertion as `StatusToggler` and `SettingsReader`; a dispatcher
without it yields `ErrBudgetWriteUnsupported` -> 400. **Google Ads, LinkedIn, Meta, Microsoft
Advertising, Reddit and X implement it today**; every other platform still answers 400. It is the settings readback's mirror: the
readback makes a budget divergence legible, and this is the only capability that can act on it.

**Adding a platform is purely additive** — the service layer holds no allowlist, so a slice is
the adapter plus its dispatcher method and nothing else. What is NOT shared between the slices
is the refusal set: each platform's budget model decides which guards even have a subject, and
the design's published refusal list is the UNION of the six (see [design.md](design.md)). The
three rules every implementation does obey, stated in `internal/service/orchestrator.go`, are:
confirm before persisting, refuse a shared budget, and enforce the account-identity invariant at
least as strictly as `ReadSettings` does.

**All six enforce provenance more strictly than their own sibling paths do, and each says so
in code.** `verifyLinkedInAccountMatch` and `verifyMicrosoftAccountMatch` return `nil` when the
campaign records no creating account (and so do `verifyRedditAccountMatch` and
`verifyTwitterAccountMatch`);
`verifyMetaAccountMatch` returns `nil` when EITHER the recorded account or the current one is
absent — deliberately, because Meta's toggle and metrics address the campaign node by id and
need no account at all. Those tolerances are correct for those callers and wrong for a budget
write, so each budget dispatcher refuses the absence(s) itself BEFORE calling the shared helper,
which is then still used for the mismatch case so the wording stays common. Reusing the helper
alone would silently inherit a contract this path cannot accept.

It MUTATES, which puts it with `StatusToggler` and `KeywordActioner` rather than with the
readers, and it is the only one of the three that changes how much money is spent. It returns
`nil` ONLY when the platform confirmed the change — the caller persists the new amount on `nil`
and on nothing else.

**Google's budget is a SEPARATE RESOURCE from the campaign** (`campaign_budget`), and three
facts live only there: which budget resource is attached (`campaign_budget.id`),
`explicitly_shared`, and the period. `GoogleAdsDispatcher.WriteBudget` therefore READS the
campaign's settings before it writes anything, and every refusal below happens BEFORE any
mutate is issued:

1. **Shared budget.** `explicitly_shared` is the safety fact. A shared budget is attached to
   more than one campaign, so writing it through this campaign moves the spend of every other
   campaign attached to it — including campaigns this service does not own and cannot see.
   Refused with `ErrBudgetShared`. **An UNREAD flag is refused too** (`ErrBudgetUnwritable`),
   never assumed unshared: the assumption is only ever wrong in the direction that spends other
   people's money. The create path pins `ExplicitlyShared=false`, so only ADOPTED campaigns can
   reach this refusal at all.
2. **No addressable budget.** The platform reported no `campaign_budget.id`, so there is no
   resource to write. `ErrBudgetUnwritable`.
3. **Pacing.** The upstream period is absent, is a value this service has no mapping for, or is
   not the pacing this request named — all `ErrBudgetUnwritable`. **A mismatch is REFUSED, never
   translated**: `amount_micros` (DAILY) and `total_amount_micros` (CUSTOM_PERIOD) are mutually
   exclusive fields on the budget resource, so honouring a `budget_type` the campaign does not
   currently use would silently switch its whole spend model behind a request that only named a
   number. This endpoint changes an amount; the pacing is changed in the ad platform.

Only then does the amount convert, through `googleads.ValidateBudgetMicros` — the SAME function
the create path uses, extracted rather than copied, so the two can never drift into disagreeing
about what a valid budget is — and a single `campaignBudgets:mutate` is sent with
`idempotent=true` and an update mask naming exactly one of the two amount fields. Re-applying the
same amount converges on identical state, which is what makes the service's unconfirmed arm able
to call a retry safe.

**The mutate's error is CLASSIFIED; the settings read's is not.** Google Ads carries "this may
have applied" in the error's SHAPE — transport failure, 5xx, redirect — rather than in an
`Unconfirmed()` method, so an unwrapped mutate error would reach the service as a definite
failure and be answered "the campaign was not modified": an affirmative false claim about a
money-moving write, with the claim lock released inline instead of held through the cooldown.
`googleads.IsOutcomeUnconfirmed` therefore gates a wrap in `unconfirmedBudgetWriteError`, the
same shape every other mutating Google Ads path uses. The wrap is deliberately scoped to the
mutate alone: the settings read changes nothing, so its failure is definite even when its status
is a 5xx, and marking it ambiguous would send an operator to verify a write that was never
built. `unconfirmedBudgetWriteError` is a sibling of `unconfirmedToggleError` rather than a
reuse of it — both satisfy the same behavioural interface, but that type's message says "status
change", and a budget write logged as a status change misdirects whoever reads it during exactly
the incident it exists for.

### LinkedIn — the budget is a FIELD ON THE CAMPAIGN

`dailyBudget` and `totalBudget` are fields on the campaign itself, each a
`{amount, currencyCode}` pair whose amount is a two-decimal string. A campaign id therefore
fully addresses its budget: there is no budget-id resolution, and **nothing to share** — a
LinkedIn budget cannot be attached to a second campaign, so the shared-budget refusal that
dominates the Google path has no analogue here and is deliberately absent rather than forgotten.

**Both of its platform calls are classified through `linkedinExpiry` and `res.systemScoped`**,
like every other LinkedIn capability. An expired member credential or a rejected application
credential is PERMANENT: untagged it loses to every `errors.Is` arm in the service switch and is
answered 503 with a retry invitation, where the toggle answers the identical failure 409.
`systemScoped` is what keeps a failure on the LF SYSTEM row from being reported against the
caller's project. The ORDER differs between the two calls and that is the contract: the
current-budget read built no mutate, so its defect tag is applied directly; the `PARTIAL_UPDATE`
checks `IsOutcomeUnconfirmed` FIRST, because a 401 there may still have applied and "nothing was
modified" is then the one claim that cannot be made — the cause is not lost either way, since
`unconfirmedBudgetWriteError` wraps the tagged error.

`LinkedInDispatcher.WriteBudget` refuses, before any mutate: an unparseable current amount
(`ErrBudgetUnwritable` — a value that failed to parse reads as "this field is unused", which is
the answer that selects the wrong field to write); the same pacing guard Google makes, reached
through a different fact — LinkedIn reports its pacing model by WHICH FIELD IS PRESENT, so NEITHER
present identifies no shape to write, and BOTH present is a lifetime budget with a daily cap
(#584): lifetime-paced, so a lifetime amount writes `totalBudget` alone (refused below the cap,
through `linkedin.ValidateTotalCoversCap`) and a daily amount is refused; and then a campaign whose
currency is not USD, because the minimums are USD-specific and this client only ever SENDS
`currencyCode "USD"`, so writing over another currency would silently redenominate the campaign.

**The currency guard sits BELOW the pacing guard, and that ORDER is itself the guard.** The
currency is read off whichever budget field the platform reported, so an EMPTY currency has two
possible meanings — a campaign with no budget at all, where it is harmless, and a campaign that
HAS a budget whose `currencyCode` LinkedIn did not report, where writing USD over it is exactly
the redenomination the guard exists to prevent. Placed above the pacing guard it had to permit
empty to let the first case through; placed below it, the first case has already been refused
("NEITHER budget present"), so the only empty left is the second and it is REFUSED.

**Every present budget's currency is checked, not the one the read collapses them to (#636).**
`linkedin.CampaignBudget.CurrencyCode` prefers the daily budget's code, so on a lifetime budget
with a daily cap a USD cap over a total whose currency is missing or different passed a single
check. The guard reads `DailyBudgetCurrency` and `TotalBudgetCurrency` and requires an explicit
USD on each field that is present.

The amount then converts through `linkedin.ValidateBudgetAmount`, the same function the create
path calls — `$10` daily and `$100` lifetime minimums — and **the WIRE STRING it returns is what
is sent**, never a re-formatted float, so the amount validated is byte-for-byte the amount
written. Its rules are checked against the ROUNDED value, which is load-bearing: `9.999` is sent
as `"10.00"` and therefore meets the $10 minimum, where checking the raw float would refuse an
amount the platform accepts. The mutate is a `PARTIAL_UPDATE` that returns **no body**, so the
2xx itself is the confirmation.

**A refused AMOUNT is classified, not passed through as a generic failure.** Every refusal
`ValidateBudgetAmount` makes wraps `linkedin.ErrBudgetAmountInvalid` and carries a client-safe
sentence, retrievable with `linkedin.BudgetAmountReason`. The dispatcher maps exactly those to
`domain.ErrBudgetAmountRejected` inside a `rejectedBudgetAmountError`, whose
`BudgetAmountReason() string` method is the behavioural interface the service reads — the same
shape as `unconfirmedBudgetWriteError`'s `Unconfirmed() bool`. That is what keeps LinkedIn's
`$10`/`$100` minimums a **400** rather than falling to the default 503: the service layer holds
no per-platform floor, so without this the caller would be invited to retry a request that can
never succeed. Only the adapter's own sentence reaches the client; the rendered error chain
never does.

### Meta — the budget is on the AD SET, in MINOR UNITS

Meta differs from both: the amount lives on the **ad set** this service created under the
campaign, read from the persisted result blob (`meta.CampaignResult` is marshalled UNTAGGED, so
the persisted keys are the Go field names `AccountID`/`AdSetID`). A row recording no ad set is
`ErrCampaignNotProvisioned` — there is nothing addressable to write, and the refusal is
deterministic, so it is a 409 rather than the default 503.

**The ad set's OWNERSHIP is then checked against the campaign the request named**
(`ErrCampaignAccountMismatch`), and this is the one invariant the account guards cannot reach.
Every guard above establishes that the ACCOUNT is right; none establishes that the AD SET is.
The ad set id comes from this service's own persisted row and the write is addressed to it
directly, so a stale or corrupted `AdSetID` reaches a real, writable ad set — and inside one
account, the shared LF system account most of all, that ad set belongs to another campaign, with
every account check passing on the way there. `GetAdSetBudget` already reports the owner on the
read this path makes anyway, so the fact is checked rather than assumed. An **unreported** owner
is refused too, the same fail-closed reading the shared-budget and pacing guards apply: "we could
not establish that this ad set belongs to the named campaign" and "it does" are opposite facts,
and only the second justifies moving money.

**A connection with no ad account selected is NOT unknown campaign provenance.** The refusal
goes through the shared `requireMetaAccountID`, which wraps `ErrAccountNotSelected` under
`ErrConnectionNotUsable` and passes it through `res.systemScoped`. The campaign DID record its
creating account — the provenance guard above has already refused the case where it did not — so
what is missing is a selection on the CONNECTION, and the remedy is saving an ad account id on
it, not re-dispatching a campaign row that is correct. A hand-rolled refusal joining
`ErrCampaignProvenanceUnknown` here claims the opposite and skips the system-origin scoping
every other Meta account check goes through.

**Campaign Budget Optimization is Meta's form of Google's shared budget.** Under CBO the
campaign holds one amount and distributes it across every ad set beneath it, so writing an
ad-set budget there either fails or converts the campaign off CBO — and in both cases changes
the spend of ad sets this request never named, including ad sets this service does not own and
cannot see. `GetAdSetBudget` therefore fetches the ad set's budget fields and the parent
campaign's **in ONE request** via field expansion, so a CBO budget appearing between two
separate calls cannot slip past the guard that exists to catch it, and CBO is checked BEFORE
pacing: an ad set under a CBO campaign has no budget fields of its own, so a pacing answer there
would explain the wrong thing.

The exception is a campaign created with `metaConfig.campaignBudget` (#1205, `meta_campaign_budget.go`), which its result
marks. `writeMetaCampaignHeldBudget` applies the same guards to the campaign: reported under the creating account, one
readable budget, paced as asked. It refuses an `ad_set_id` (`domain.ErrMetaBudgetOnCampaign`) and checks the amount
against every recorded ad set's bid, reading the strategy from the campaign. An ad set Meta reports `DELETED` or
`ARCHIVED` is skipped: it spends nothing, and its old bid would block the change.

Amounts are handled throughout in the **account currency's minor units**, resolved by
`resolveCurrencyOffset` — extracted from `CreateCampaign` with its rules and error texts intact,
so an amount this service would refuse to create with cannot be reached by editing. The account
currency is authoritative and a conflicting explicit `AccountConfig.CurrencyOffset` is REJECTED
rather than preferred; a value the account does not supply falls back to the explicit offset.
Unlike the create path, the budget write **deliberately does NOT gate on `account_status`**:
lowering the budget of an account under review is precisely the action that reduces exposure.
A reported amount that is present but unparseable — including a fractional one — is refused, not
truncated, because truncation is a silent change to money.

Meta classifies refusals the same way LinkedIn does, and the SPLIT is the point.
`ResolveBudgetMinorUnits` can fail three ways and they are not the same fault. A refused amount
wraps `meta.ErrBudgetAmountInvalid`, is read back with `meta.BudgetAmountReason`, and becomes
`domain.ErrBudgetAmountRejected` → **400**. An ad account whose currency has no known minor-unit
scale wraps `meta.ErrAccountCurrencyUnresolvable` and becomes `ErrBudgetUnwritable` → **409**:
the amount is perfectly valid and the remedy is in Meta Ads Manager or in this service's
currency map, so mapping it to a 400 would tell an operator to change a number that is not the
problem. A failed account preflight stays the default 503. **This path cannot fall back to an
explicit `AccountConfig.CurrencyOffset`** the way the create path can — the client here is built
from the connection row alone and the offset is carried on neither the row nor the campaign — so
a project whose account uses an unmapped currency can be CREATED with an explicit offset and
never EDITED here. That is the fail-closed side of the trade: a budget encoded at the wrong
scale is off by a factor of a hundred.

`UpdateAdSetBudget` writes exactly one field, `daily_budget` or `lifetime_budget`, as a decimal
STRING, and **sends no `end_time`**: it only ever writes `lifetime_budget` on an ad set that
already reports one, which already has its end time set.

### Microsoft — FIELDS ON THE CAMPAIGN, unless a shared Budget owns them

`MicrosoftDispatcher.WriteBudget` (`internal/dispatch/microsoft_budget.go`). Microsoft's model
sits between LinkedIn's and Google's: `DailyBudget` (a plain decimal in the AD ACCOUNT's currency
— not micros, not minor units) and `BudgetType` are fields on the campaign, so the campaign id
addresses the budget and there is no budget-id resolution — **unless `BudgetId` is set**, in
which case the campaign draws on a SHARED `Budget` entity and both fields are read-only echoes of
a pool other campaigns also spend from. So the shared-budget guard Google has, and LinkedIn
deliberately lacks, reappears here, reached through `BudgetId`.

**Daily Standard only.** Microsoft's
[BudgetLimitType](https://learn.microsoft.com/en-us/advertising/campaign-management-service/budgetlimittype)
reference documents both `DailyBudgetAccelerated` ("only available for Audience campaigns that
use unshared campaign-level budgets") and `LifetimeBudgetStandard` as Audience-only, and this
service creates and reads Search campaigns only — so `DailyBudgetStandard` is the one pacing a
campaign this path can reach may have. A `lifetime` request is therefore the SAME pacing
refusal every sibling makes — `ErrBudgetUnwritable` → **409**, not a 400 — and is raised locally
before any credential is decrypted, because no Microsoft campaign this path can reach is paced
that way. (409 rather than `ErrBudgetWriteUnsupported`'s 400 is deliberate: that sentinel's
message says the PLATFORM has no budget writing, which is no longer true, and the design states
a pacing mismatch as a 409.)

Order, every refusal before the one mutate:

1. **Provenance, failed closed.** A row recording no creating account is refused
   (`ErrCampaignProvenanceUnknown` joined with `ErrCampaignAccountMismatch`) — stricter than
   `ToggleStatus`, whose "unknown, proceed" is right for a pause and wrong for money.
2. **Lifetime request** → `ErrBudgetUnwritable`, no call at all.
3. **Id shape.** A recorded platform id that is not a positive integer is a fact about the row →
   `ErrBudgetUnwritable`, no call at all.
4. **Resolution and the mismatch guard** — the SAME `resolveMicrosoftClient` (`resolveExisting`
   on the creation account) and `verifyMicrosoftAccountMatch` that `ToggleStatus` uses, so a
   re-pointed connection is refused before Microsoft is contacted.
5. **Read** `GetCampaignBudget` (`POST Campaigns/QueryByIds`). Its failure is DEFINITE and is
   returned unclassified; Microsoft's `CampaignServiceInvalidCampaignId` → `ErrPlatformCampaignAbsent`
   (404).
6. **Experiment campaign** (`ExperimentId` set) → `ErrBudgetUnwritable`: its budget is inherited
   from the base campaign and Microsoft documents it as not settable.
7. **Shared budget** → `ErrBudgetShared` (409); an UNREADABLE `BudgetId` → `ErrBudgetUnwritable`,
   never assumed private.
8. **Budget type** must be `DailyBudgetStandard` as Microsoft REPORTED it; unreported, lifetime or
   unknown → `ErrBudgetUnwritable`. **`DailyBudgetAccelerated` is refused too**
   (`ErrBudgetUnwritable`, zero PUTs): the read asked for `CampaignType` Search, and Microsoft
   documents Accelerated as Audience-only, so a Search campaign reporting it is a contradictory
   response — failed closed rather than echoed back on the PUT. The reported type is what the
   write sends back, never a default.

Then ONE `PUT Campaigns` (UpdateCampaigns), idempotent, body
`{"AccountId":…,"Campaigns":[{"Id":…,"BudgetType":<reported>,"DailyBudget":<amount>}]}`. The
mutate's outcome is classified: `microsoft.IsOutcomeUnconfirmed` (5xx, transport, redirect,
exhausted 429, a 200 that does not answer `PartialErrors`, or any failure after the client
retried a 429 — that refusal answers only the last attempt) → `unconfirmedBudgetWriteError`
(503 "verify upstream"); Microsoft's `CampaignServiceCannotUpdateSharedBudget` (a budget attached
between the read and the write) → `ErrBudgetShared`; `CampaignServiceInvalidDailyBudget` or a
budget below spend → `rejectedBudgetAmountError` (**400** with the client's sentence). Those two
follow a PUT that WAS sent, so on Microsoft these sentinels do not mean "refused before any
mutate": they mean what they mean on every platform — the platform confirmed NO change, here by a
DEFINITE refusal of the mutate. An unconfirmed outcome is never either of them. Any other
`PartialError` on the single operation, or a definite 4xx, is a definite failure (503 "not
modified").

**Precision.** The amount is sent UNROUNDED, as the shortest decimal that round-trips the float —
the same as the create path sends `DailyBudget`. The siblings round to a unit they KNOW (LinkedIn
two decimals, Meta the account currency's minor unit, Google a micro); this client does not know
the account currency, and rounding to an assumed two decimals would silently change a JPY amount.
Microsoft's own validation is the authority on the smallest settable amount, and its refusal is
the 400 above rather than the default 503. Unlike LinkedIn and Meta, then, Microsoft's floor is
stated only by its mutate — which is why its amount refusal is a DEFINITE refusal of that mutate,
never a pre-write validation.

### Reddit — the budget is the CAMPAIGN's goal, in MICRO-UNITS

Where the budget lives is taken from this repo's own create path, not assumed:
`reddit.Client.CreateCampaign` sends `is_campaign_budget_optimization: true`, `goal_type:
"LIFETIME_SPEND"` and `goal_value` (integer micro-units of the account currency) on the
**campaign**, and sends no budget on the ad group. So `RedditDispatcher.WriteBudget` addresses
the campaign itself — the same top-level `/campaigns/{campaignID}` resource (cs#800) the status
toggle PATCHes, after the client's ownership read confirms the campaign is in the connection's
account — and writes `goal_value` alone: never `goal_type` (the pacing), never a
schedule field.

Order, all before the one PATCH:

1. **Provenance, failed closed.** `verifyRedditAccountMatch` waves an absent creating account
   through, and on Reddit that covers every row written before `accountId` existed — there is no
   URL fallback to recover it from. The budget write refuses that absence itself
   (`ErrCampaignProvenanceUnknown` joined with `ErrCampaignAccountMismatch`), before a credential
   is resolved or a token fetched, then uses the shared helper for the mismatch.
2. **Amount.** `reddit.BudgetMicros` applies the create path's own bound (`redditMaxBudgetUSD`,
   which keeps the ×1e6 conversion clear of int64 overflow) and rounding (`toMicrodollars`,
   half-away-from-zero), and refuses an amount that rounds to zero micros. Its refusals wrap
   `reddit.ErrBudgetAmountInvalid` and become `ErrBudgetAmountRejected` → **400** via
   `rejectedBudgetAmountError`. Like Google's, these bounds are the service's own, so the mapping
   is defense in depth for a non-HTTP caller.
3. **Credentials** through `resolveRedditClient` with `existingResolver(created)` — the same
   resolution and connection-defect tagging as `ToggleStatus` and `ReadMetrics`.
4. **Read** (`GetCampaignBudget`, a pure read — its failure is definite, never unconfirmed). A 404
   is `ErrPlatformCampaignAbsent`; an answer naming a different campaign id is refused; an
   answer naming a different `ad_account_id` is `ErrCampaignAccountMismatch`. The two ids the
   client refuses before building a request are classified by their owner: an unaddressable
   ACCOUNT id is the connection's (`client.AccountID()`), so it is `ErrConnectionNotUsable` +
   `ErrProviderConfigInvalid` (system-scoped on the LF fallback row) → 409 "repair the
   connection"; an unaddressable CAMPAIGN id is the persisted row's, so it is
   `ErrBudgetUnwritable` → 409.
5. **The budget must be on the campaign.** `is_campaign_budget_optimization` false means spend is
   governed per AD GROUP; following Meta's precedent this service **refuses rather than choose an
   allocation** across ad groups (`ErrBudgetUnwritable`). An UNREPORTED flag is refused too, the
   fail-closed reading Google applies to `explicitly_shared`. Since #902 a create with
   `redditConfig.adGroupBudgets` (behind `REDDIT_ADGROUP_BUDGETS_ENABLED`,
   `reddit_adgroup_budgets.go`) makes such a campaign too, and this guard answers it with the same
   409 by design: change it in Reddit Ads Manager. With CBO on the number
   of ad groups is irrelevant: none of them holds a budget.
6. **Legible amount and matching pacing.** An unreadable `goal_value` (non-integer, fractional) is
   refused rather than read as "no budget". `LIFETIME_SPEND` ↔ `lifetime`, `DAILY_SPEND` ↔
   `daily`; anything else, or no `goal_type`, is a shape with no mapping; a request naming the
   other pacing is refused **409**, never translated — all `ErrBudgetUnwritable`. The create path
   only makes `LIFETIME_SPEND` campaigns, so a `daily` request against one this service created
   is always this 409.

There is **no shared-budget analogue**: a Reddit campaign's goal cannot be attached to another
campaign, so that refusal is deliberately absent. There is no currency guard either: Reddit
reports `goal_value` in the account's own currency's micro-units and this service never
converts, matching the create path.

**The PATCH is classified.** It goes through `request()`, which retries a 429 because setting the
same `goal_value` twice converges (the status toggle's PATCH does the same); an exhausted
throttle, a transport failure, a 3xx or a 5xx is `reddit.IsOutcomeUnconfirmed` and is wrapped in
`unconfirmedBudgetWriteError` → 503 "verify before retrying". **The 2xx echo is checked**: a
response naming another campaign id or another `goal_value` than the one sent — or a `data` that
is not a campaign object — is returned as an UNCONFIRMED `transportError`, because the request
reached Reddit and something not asked for may have applied. An echo naming neither is accepted;
the 2xx is the confirmation, as for the toggle. A definite 4xx passes through as a refusal.

**Unverified against a live Reddit account**: the single-campaign `GET` on the account-scoped
path, whether that GET reports `is_campaign_budget_optimization` and `ad_account_id`, the
`DAILY_SPEND` token, and whether the PATCH response echoes the campaign. Each unknown fails
closed (a 409 refusal or an UNCONFIRMED 503), never as a wrong write. See
[internal/platform/reddit](internal-platform-reddit.md).

### X — the CAMPAIGN's daily `*_local_micro`, only under a reported `CAMPAIGN` budget optimization

Where the budget lives is INFERRED from this repo's own create path and is unverified against a
live account: `twitter.Client.CreateCampaign` sends `daily_budget_amount_local_micro` on the
**campaign**, sends no `budget_optimization`, and sends no budget on the line item. X's v11
announcement makes `CAMPAIGN` the default and the only model in which a campaign-level daily
budget is valid; X's current reference page lists `LINE_ITEM` as the only value and default. So
`TwitterDispatcher.WriteBudget` (`internal/dispatch/twitter_budget.go`) never relies on the
inference: it writes only when the read REPORTS `CAMPAIGN`, and refuses a campaign reporting
`LINE_ITEM` or omitting the field (409) before any write. The write is
`PUT accounts/:account_id/campaigns/:campaign_id` — the resource the status toggle PUTs — with
exactly `daily_budget_amount_local_micro`. Never `budget_optimization`, never `entity_status`,
never `total_budget_amount_local_micro`.

**Daily only.** Under `CAMPAIGN` the cited contract REQUIRES the daily budget on the campaign, so a
`CAMPAIGN` campaign is always paced daily (a total, where present, is an extra whole-flight cap),
and the create path never sets a total. No X document this service can cite shows a total-only
campaign under `CAMPAIGN`, so a `lifetime` request is refused (409, `ErrBudgetUnwritable`) before
any call, and a campaign reporting no daily budget is refused after the read.

Order, all before the one PUT:

1. **Provenance, failed closed.** `twitterCreationAccountID` has no fallback (the persisted
   `TwitterURL` is the bare Ads Manager constant), so `verifyTwitterAccountMatch` waves an absent
   `AccountID` through. The budget write refuses that absence itself
   (`ErrCampaignProvenanceUnknown` joined with `ErrCampaignAccountMismatch`) before any
   credential is resolved, then uses the shared helper for the mismatch.
2. **Amount, then pacing.** `twitter.BudgetMicros` applies the create path's own bound
   (`maxBudgetUsd`) and rounding (`toMicroCurrency`), refuses an amount that rounds to zero
   micros, and maps to `ErrBudgetAmountRejected` → **400** via `rejectedBudgetAmountError`. X's
   reference publishes no per-currency minimum or maximum for these fields, so none is invented;
   an amount X refuses on its own rules is X's definite 4xx on the PUT. A `lifetime` request is
   then refused (409).
3. **Credentials** through `resolveTwitterClientWithRes` — the same resolution, validation and
   SHARED cached client as `ToggleStatus` and `ReadMetrics`, so the PUT queues on the account's
   one write pacer.
4. **Read** (`GetCampaignBudget`, a pure read; failure is definite). A 404, or `deleted: true`,
   is `ErrPlatformCampaignAbsent`; an answer naming another campaign id is refused. X's campaign
   object carries no `account_id`, so the account-scoped path plus step 1 are the account check.
   An unaddressable ACCOUNT id is the connection's (`ErrConnectionNotUsable` +
   `ErrProviderConfigInvalid`, system-scoped); an unaddressable CAMPAIGN id is the row's
   (`ErrBudgetUnwritable`).
5. **The budget must be on the campaign.** `budget_optimization` must be reported as `CAMPAIGN`.
   `LINE_ITEM` puts the daily budget on each line item (and forbids it on the campaign), so it is
   refused rather than allocated across line items; an unreported or unknown value is refused
   too — the two X documents disagree, which is exactly when assuming would be guessing. If the
   inference is wrong and created campaigns report `LINE_ITEM`, every X budget write is refused,
   never misapplied.
6. **Legible, daily-only amounts.** An unreadable amount (string, fraction, negative) is refused.
   The daily amount must be set (total-only or neither contradicts the `CAMPAIGN` contract) and
   no total may be set — all `ErrBudgetUnwritable` → 409.

There is **no shared-budget analogue**: X's budget is fields on the campaign.

**The PUT is classified.** Parameters ride in the query string and are OAuth 1.0a-signed, as on
every v12 write (a test recomputes the signature server-side and checks it covers the query
parameter). A 429 is retried (setting the same amount converges); a transport failure, mutating
3xx, exhausted 429 or 5xx is `twitter.IsOutcomeUnconfirmed` → `unconfirmedBudgetWriteError` →
503. **Any failure after a retried 429 is UNCONFIRMED too** — a definite 4xx or even a pre-send
dial failure answers only the last attempt (`retriedUnconfirmedError`, the Microsoft PR #255
lesson). The 2xx echo is checked like Reddit's: another campaign id or another amount →
UNCONFIRMED.

**Not gated.** X campaign writes (create, toggle) are already ungated; the budget PUT uses the same
client, pacer and classification. `TWITTER_METRICS_ENABLED` gates only the two stats-job
features (the account monitor and the audience read).

**Unverified against a live X account**: which `budget_optimization` value a campaign this
service creates actually reads back as, whether the single-campaign GET returns `deleted`
campaigns, whether the PUT response echoes the campaign, and X's unpublished per-currency
minimums. Each unknown fails closed (409, a definite 4xx, or an UNCONFIRMED 503), never as a
wrong write. See [internal/platform/twitter](internal-platform-twitter.md).

## Bid write (optional capability, LFXV2-2665)

`service.BidWriter` (`WriteBid`) sets a campaign's manual max CPC bid. **Google Ads, Microsoft
Advertising, Reddit, Meta, X and LinkedIn**; HubSpot is not a `BidWriter` (pinned by
`TestBidWriter_HubSpotDoesNotImplementIt`), so the orchestrator answers
`ErrBidUnsupported` (400) — an email channel has no bid at all. LinkedIn's leg is described in
[LinkedIn settings, bid and adoption](#linkedin-settings-bid-and-adoption-lfxv2-2665). Shared outcome types live in `bid.go`: `unconfirmedBidWriteError`
(`Unconfirmed()`) and `rejectedBidAmountError` (`BidAmountReason()`), the bid lever's
counterparts of the budget types. No env gate, matching the budget writers.

Every adapter follows the budget writers' order: provenance FAILED CLOSED first (absent creating
account → `ErrCampaignProvenanceUnknown` + `ErrCampaignAccountMismatch`, before any token or
request), then the row/request facts (bid type, recorded ad group id, amount), then credential
resolution and the account-match guard, then a READ, then the guards, then the one mutate,
classified. Nothing is written until every guard has passed.

- **Google Ads** (`googleads_bid.go`): writes `cpc_bid_micros` on the ad group recorded in the
  row's result blob (`googleAdsCampaignAdGroupIDs`) — where the create path puts the bid, with
  the keywords created bidless so they inherit it. **Google is the first platform whose row can
  record MORE THAN ONE ad group**, and more than one is REFUSED (`ErrBidUnwritable`), not
  resolved: siblings carry INDEPENDENT bids, so writing the first silently leaves the rest and
  writing the same amount to all flattens a spread nobody asked about — the request names a
  campaign, not an ad group. A row recording NONE is refused for every sibling's reason (never
  provisioned, or ADOPTED, which records none). The set is ordered through `sortedKeys` so
  neither the single-ad-group pick nor the refusal message varies between identical requests.
  Reads the CAMPAIGN (`GetCampaignSettings`) and writes only under a reported `MANUAL_CPC`; an
  unreported strategy is refused rather than assumed manual, and because Google offers no
  PORTFOLIO `MANUAL_CPC` the same guard covers the portfolio case with no second query. An
  absent campaign → `ErrPlatformCampaignAbsent`. Amount bounds are the create path's
  (`ValidateMaxCPCBid`: 0.01–100,000 in the account currency) → 400 before any call; unlike
  `WriteBudget` this leg NEEDS that mapping, because the service layer's own checks (a 1,000,000
  ceiling, and refusing anything rounding below half a micro) accept a wide band this client
  refuses, each of which would otherwise be a 503 inviting a retry that can never succeed. There
  is no amount-rejection arm on the mutate itself: Google states no floor only its mutate can
  report, so every amount refusal happens before anything is sent. **Unlike Reddit, Meta and X,
  this leg is expected to PASS on a campaign this service created**: `defaultBiddingStrategy`
  gives a SEARCH campaign `MANUAL_CPC`, so no operator change is needed there — while Demand Gen,
  Performance Max, Video and Display default to an automated strategy and are refused. The guard
  still decides on what Google REPORTS, never on that default. Mutate outcomes:
  `googleads.IsOutcomeUnconfirmed` → `unconfirmedBidWriteError` (503); anything else definite.
- **Microsoft** (`microsoft_bid.go`): writes the default `CpcBid` of the ad group recorded in
  the row's result blob (`microsoftChildIDs`) — the field the create path sets; keywords are
  created without bids and inherit it. Reads the CAMPAIGN's bid strategy
  (`GetCampaignBidStrategy`) and writes only under its OWN `EnhancedCpc` or `ManualCpc`; any
  automated scheme (MaxClicks, MaxConversions, TargetCpa, TargetRoas, MaxConversionValue,
  TargetImpressionShare, CostPerSale, ...), any portfolio (`BidStrategyId > 0`), an unreadable
  portfolio id, and an unreported or unreadable scheme → `ErrBidUnwritable`. Amount bounds are
  the create path's (`ValidateMaxCPCBid`: 0.01–1000 in the account currency) → 400 before any
  call. PUT outcomes: unconfirmed (incl. any failure after a retried 429) → 503; Microsoft's
  floor/ceiling/invalid-bid codes → `ErrBidAmountRejected`; CannotSetSearchBidOnAdGroup or an
  invalid ad group id → `ErrBidUnwritable`; anything else definite → default 503 "not modified".
  An unconfirmed further ad group that is absent but still inside
  `microsoftUnconfirmedSettleWindow` is refused with `settlingBidWriteError` (wrapping
  `ErrBidUnwritable`), whose service-authored `BidSettlingReason` names the entry and the retry
  time (`UpdatedAt` + window, RFC 3339); `UpdateCampaignBid` maps it, before the generic
  `ErrBidUnwritable` text, to a 409 saying the refusal is temporary. A row with no `UpdatedAt`
  never settles and keeps the generic 409.
  An unconfirmed further ad group that cannot be reconciled is refused with
  `reconcileBidWriteError` (also wrapping `ErrBidUnwritable`), whose service-authored
  `BidReconcileReason` names the entry and the remedy and whose `BidReconcileRetryable` says
  whether a retry can clear it: true when the lookup failed or could not prove the group found or
  absent (409: usually temporary, retry later), false when no name is recorded or can be
  recomposed (409: retrying will not help — set the bid in Microsoft Advertising or recreate the
  campaign). The lookup's upstream error reaches only the log.
- **Reddit** (`reddit_bid.go`): writes `bid_value` of the ad group recorded in the result blob
  (`redditAdGroups`; a campaign with several ad groups — subreddits and keywords split, #804 — is
  refused, 409, so no ad group is left bidding the old amount; its shape is checked with `reddit.CheckAdGroupID` before any request).
  Reads the CAMPAIGN first (`GetCampaignBudget`, which now also reports `bid_strategy`): under
  CBO the ad group's strategy must match the campaign's, and Reddit's reference could not be
  fetched to confirm more, so CBO on requires the campaign's own `MANUAL_BIDDING`, an unreported
  CBO flag is refused, and CBO off accepts only an absent or `MANUAL_BIDDING` campaign strategy;
  an absent campaign → `ErrPlatformCampaignAbsent`, a campaign reported under another account →
  `ErrCampaignAccountMismatch`. Then reads the ad group and requires: it belongs to this campaign
  (an UNREPORTED `campaign_id` is refused like a different one), `bid_strategy == MANUAL_BIDDING`,
  `bid_type == CPC`, a legible `bid_value` (an absent or null one is refused like an
  unparseable one — a manual-CPC ad group always carries a bid); else `ErrBidUnwritable`. **Every Reddit campaign this service creates with automatic bidding is `BIDLESS`** on both the
  campaign and its ad group, so this leg refuses them until an operator switches BOTH the campaign's bid strategy (Campaign Budget Optimization is on unless the create set `adGroupBudgets`, so the ad group must match it) AND the ad group to `MANUAL_BIDDING` in Reddit Ads Manager — the adapter checks the campaign first, then the ad group. A 404 on the ad group is
  `ErrBidUnwritable`, NOT `ErrPlatformCampaignAbsent` — the campaign may still exist. Amount via
  `reddit.BidMicros` (positive, ≤ 1,000,000, ≥ one micro). PATCH outcomes as the budget write's,
  plus a definite 400 carrying a STRUCTURED field error on `bid_value`
  (`error.fields[].field == "bid_value"`) → `ErrBidAmountRejected` with this service's own
  sentence (never Reddit's text); a 400 that merely mentions `bid_value` elsewhere stays a
  definite refusal. **Any failure after a retried 429 is UNCONFIRMED** (503) — the client counts
  retries (`requestCounted`) and wraps it as `retriedUnconfirmedError`, as Microsoft's
  `putUpdate` does. **Known gap, the Reddit BUDGET write only:** it still classifies a definite
  4xx after a retried 429 as DEFINITE.
- **Meta** (`meta_bid.go`): writes `bid_amount` (minor units of the account currency) on the ad set
  recorded in the result blob (`metaAdSetID`) — the object `WriteBudget` writes. Reads the ad set
  (`GetAdSetBid`) and requires: it belongs to this campaign (an UNREPORTED owner is refused too),
  `bid_strategy == LOWEST_COST_WITH_BID_CAP`, `billing_event == LINK_CLICKS` AND
  `optimization_goal == LINK_CLICKS`, a legible `bid_amount`; else `ErrBidUnwritable`. A Meta bid
  cap is per optimization event and, billed on impressions, per 1,000 impressions, so only that
  pairing is a max cost per click; `CLICKS` billing (any click) is refused too. **A Meta
  campaign created without manual bidding is `LOWEST_COST_WITHOUT_CAP`, `COST_CAP` or `LOWEST_COST_WITH_MIN_ROAS` billed on
  `IMPRESSIONS`**, so this leg refuses it until an operator moves the ad set to a link-click bid cap. For a campaign
  created with `campaignBudget` (#1205) `readMetaHeldBid` reads the strategy and budget from the campaign, and a bid above
  a fifth of its daily budget is `ErrBidAmountRejected`; one moved to ad set budgets since is read as any other. The amount is
  encoded AFTER the read by `ResolveBidMinorUnits` against the account's own currency (an
  unknown currency → `ErrBidUnwritable`; under one minor unit or over 1,000,000 →
  `ErrBidAmountRejected`); a missing account selection is `ErrAccountNotSelected` before any
  request, and a stored account id that is not `act_<digits>` (`meta.ValidateAccountID`) is
  `ErrConnectionNotUsable` + `ErrProviderConfigInvalid` (409, system-scoped) before any request —
  `verifyMetaAccountMatch` would otherwise read a malformed id as "unknown" and the id would be
  spliced into the currency preflight's Graph path. POST outcomes: the throttle is NOT retried in-call, so a 429 or HTTP-400 rate-limit
  code is UNCONFIRMED; transport/3xx/5xx UNCONFIRMED; a definite 4xx whose `error_data.blame_field_specs`
  names `bid_amount` → `ErrBidAmountRejected` with this service's own sentence (the message is
  never consulted); else definite.
- **X** (`twitter_bid.go`): writes `bid_amount_local_micro` on the line item recorded in the
  result blob (`twitterChildIDs`). Provenance is stricter than the toggle's: a row recording no
  creating account is refused first. A stored account id the client cannot put in a path is
  `twitter.ErrInvalidAccountID`, mapped exactly as `WriteBudget` maps it: `ErrConnectionNotUsable`
  + `ErrProviderConfigInvalid` (409, system-scoped). Reads the line item (`GetLineItemBid`, `with_deleted=true`)
  and requires: it belongs to this campaign (unreported refused), not deleted,
  `bid_strategy == MAX`, `pay_by == LINK_CLICK`, a legible bid; else `ErrBidUnwritable`. A 404 or
  deleted line item is `ErrBidUnwritable`, not `ErrPlatformCampaignAbsent`. **Every X campaign
  this service creates is `AUTO`**, so this leg refuses them until an operator moves the line
  item to a manual max bid charged per link click. Amount via `twitter.BidMicros` before any call.
  PUT outcomes: the 429 is NOT retried in-call (UNCONFIRMED); transport/3xx/5xx and a 2xx echo of
  another line item or amount UNCONFIRMED; a definite 400 carrying `INVALID_PARAMETER` with
  `parameter == bid_amount_local_micro` → `ErrBidAmountRejected`; else definite (a code merely
  containing "BID" is not an amount refusal).

## Metrics read (optional capability)

`MetricsReader` is a second OPTIONAL dispatcher interface, alongside `StatusToggler` —
`ReadMetrics(ctx, projectID, platform, campaign *model.Campaign, window model.MetricsWindow)
(*model.CampaignMetrics, error)` — for a live, read-only performance snapshot of one
campaign (impressions, clicks, cost, CTR) over a caller-supplied window. Same pattern as the
toggle: the orchestrator's `ReadCampaignMetrics` type-asserts it (returning
`ErrMetricsUnsupported` when a platform's dispatcher doesn't implement it, without ever
contacting the platform), so it is added platform-by-platform without touching every adapter,
and it receives the full persisted `*model.Campaign` so an adapter can reach any child ids it
stored at creation (e.g. an ad group/ad set id, if a platform's reporting API needs it).
Unlike `ToggleStatus`, a `ReadMetrics` call has no ambiguous mutation to protect — there is
nothing to leave in an unknown state — so adapter errors propagate to the service verbatim; there
is no UNCONFIRMED wrapping equivalent to `unconfirmedToggleError`.

`window` arrives as a closed, platform-agnostic `model.MetricsWindow` value (`today`,
`yesterday`, `last_7_days`, `last_14_days`, `last_30_days`, `this_month`, `last_month`) — never
a platform's own literal. Each platform adapter owns the mapping from this vocabulary to its
platform's actual query syntax (e.g. Google Ads' GAQL `DURING` literals, Meta's Insights
`date_preset`), and any platform-specific validation of the mapped value (e.g. an allow-list
guard against GAQL injection) belongs in that platform's client package, not in the adapter or
the orchestrator.

### Conversions: which platforms can report one (LFXV2-3314)

`model.CampaignMetrics.Conversions` is a `*float64`, and the pointer is load-bearing: **absent is
not a measured zero.** Since #175 a consumer reads the total only through `ReportedConversions`
(absent unless `ConversionsStatus` is `reported`) and the reason for an absence from
`ConversionsStatus`; before #175, absent meant "not measured" — the platform cannot report it, or
(LinkedIn, Microsoft) the read was incomplete. The contract is stated over the
READ, not the platform: LinkedIn withdraws the whole total to nil when any returned element omits
`externalWebsiteConversions`, and Microsoft does the same on a missing column or blank
`ConversionsQualified` cell (both below), so a nil from either is NOT evidence that the platform
cannot report conversions. A consumer must not classify the channel from the nil. Since #175 it
does not have to: `model.CampaignMetrics.ConversionsStatus` names the case (`reported`,
`unavailable`, `incomplete`, `no_conversions`) and the API's `conversions_status` carries it.
LinkedIn and Microsoft set it explicitly; the other adapters are classified by
`ResolvedConversionsStatus` (a total is `reported`, none is `unavailable`), which also applies the
channel-wide rules: `reported` with zero clicks and a zero total is `no_conversions` (Google's
no-rows branch, a zero-click Microsoft report), and `reported` with no total is `unavailable`.
`ReportedConversions` publishes the total only with `reported`, and `ReportedConversionValue` /
`ReportedRoas` hold `conversion_value` and `roas` to the same rule. Only three of
the seven adapters populate it, and which three was settled field-by-field against each vendor's
published reference rather than inferred from what the clients happened to request:

| Platform | Reports conversions? | Field / column | Type |
|---|---|---|---|
| Google Ads | Yes | `metrics.conversions` (added to the GAQL SELECT) | `DOUBLE` — a bare JSON number, unlike the int64 metrics Google encodes as strings |
| LinkedIn | Yes | `externalWebsiteConversions`, named in the request's `fields` list | `long` |
| Microsoft | Yes | `ConversionsQualified` report column | `double` |
| Meta | **Recorded event only** (#550) | conversions live in the Insights `actions` array as `{action_type, value}`; only for a campaign whose create result records a conversion event or a custom conversion (#1139), and only while `META_CONVERSIONS_METRICS_ENABLED` is on, is its action type read (otherwise unavailable) | the `value` string, parsed as a non-negative float |
| X (Twitter) | **No scalar** | split across `conversion_purchases`, `conversion_sign_ups`, … each a JSON object, under metric groups this client does not request | — |
| Reddit | **Not requested** | the v3 report request names only `IMPRESSIONS`, `CLICKS` and `SPEND` | — |
| HubSpot (email) | **No such concept** | the statistics counter vocabulary contains no conversion counter | — |

Three corrections that a plausible-looking implementation would have got wrong:

- **Microsoft's `Conversions` column is DEPRECATED as of 2022.** Microsoft's own reference
  directs callers to `ConversionsQualified` and warns the legacy column's values "may be
  inaccurate" because it cannot carry the decimal conversion values Microsoft now supports —
  so reading the obvious column would have produced a *wrong* number, not merely an older one.
- **Google's and Microsoft's counts are doubles, not integers.** Both credit fractional
  conversions under attribution models that split credit, so both adapters carry the value
  through UNROUNDED — the domain field is a `*float64` and the fraction survives to it. Neither
  rounding nor truncating is safe: either would report a campaign holding 0.8 of a conversion
  as having none, and `no_conversions` fires on exactly zero, so it would manufacture the very
  finding the rule exists to report honestly.
- **Microsoft's conversions column is resolved but NOT required.** It is only populated for
  accounts using Universal Event Tracking, so requiring it would break the whole read —
  impressions, clicks and spend included — for every account that does not track conversions.
- **A BLANK Microsoft conversions cell is an absence, not a zero, and it withdraws the whole
  total.** A present `ConversionsQualified` column can still carry empty cells, because the
  column is only populated for UET-enabled accounts. `foldReportRows` therefore reads it with
  `parseConversionCell`, not the spend-shaped `parseReportFloat` — the latter maps an empty
  cell to `0`, which is correct for spend/impressions/clicks (a blank there genuinely means
  nothing was spent or served) and wrong here. If **any** row's cell is blank, `Conversions`
  is left nil for the entire report rather than summing the rows that did carry a value:
  a partial sum is published to every consumer as a complete measurement with nothing left in
  the type to say otherwise, so a report with four blank cells and one reading `0` would total
  exactly `0` and fire `no_conversions` High against a campaign whose real count is unknown.
  This mirrors `reportDataIsIncomplete`, which refuses a flagged report on the flag alone,
  "whatever the rows happen to contain".

- **A Google window with NO result rows is a measured zero, and must carry a non-nil zero.**
  Google Ads omits a campaign from GAQL results entirely when it had no impressions in the
  window, so `GetCampaignMetrics`'s `len(rows) == 0` branch means the query ran and the answer
  was nothing — not that conversions could not be measured. That branch originally returned a
  zero-value `CampaignMetrics`, which for a POINTER field is nil, so a genuinely quiet Google
  campaign serialised as "not measured" — a false statement about a window the query did
  answer. It now materialises a non-nil zero, matching what the row-decoding path produces and
  what the struct's own comment already promised ("Google can, so this adapter never leaves it
  nil"). The fix is about the truth of the field, NOT about alerting: `no_conversions` also
  requires `Clicks >= minClicksForConversions` (50), and a no-rows window reports zero clicks,
  so the rule cannot fire on it either way. A campaign that delivered nothing is
  `zero_delivery`'s finding, not `no_conversions`'s.

For the four that cannot report one, the field is left **absent rather than zero** (and the
LinkedIn and Microsoft incomplete-read cases above are absent for the same reason). A fabricated
zero is indistinguishable from a measured one to every consumer, and it would make the
`no_conversions` rule fire on every campaign on those platforms forever. Deriving a single number
for Meta or X would additionally require choosing which action types count as a conversion — a
per-advertiser attribution policy this service is never given.

**Microsoft Ads implements `MetricsReader` as of LFXV2-3260**, but the read is gated OFF
by default. Its Campaign Management API v13 (REST/JSON, synchronous — what the create
dispatcher and status toggle use) has no metrics surface; metrics live in a separate
service, the Reporting API v13. That API is **REST/JSON, not SOAP** — an earlier revision of
this document said SOAP — and it is asynchronous (`SubmitGenerateReport` → poll
`PollGenerateReport` until the status leaves `Pending` → download a zipped CSV via a
`ReportDownloadUrl`).

The adapter absorbs the asynchrony behind one bounded call: `reportPollBudget` (15s) caps
the whole submit+poll phase and must stay strictly under `metricsCallTimeout` (20s), or the
caller's context cancels first and `ErrReportNotReady` becomes unreachable —
`TestReportPollBudgetStaysUnderTheMetricsCallTimeout` pins that relationship. The download
sits outside the budget deliberately: once `Success` is reported the file exists, and
cutting off the transfer would discard a report already paid for.

"The whole submit+poll phase" is a claim about WHERE the deadline is taken, and it only
became true in LFXV2-3260. `GetCampaignMetrics` computes `deadline` BEFORE calling
`submitReport` and passes it into `pollReport`, so submit time is charged against the same
budget the polling spends. An earlier revision created the deadline INSIDE `pollReport`,
after submit had already returned: submit was effectively free, and a slow submit surfaced
the caller's `context deadline exceeded` instead of `ErrReportNotReady`, with no download
headroom left. `pollReport` also checks the budget BEFORE its first poll, so a submit that
already consumed it answers `ErrReportNotReady` without issuing a poll there is no time to
act on. `TestPollBudgetCoversTheSubmitPhase` pins this with a clock that advances only
during the submit — an every-reading clock expires the budget either way and cannot tell the
two placements apart.

Because the request/response shapes follow Microsoft's published documentation but have
never been exercised against a live Bing account, `ReadMetrics` answers
`domain.ErrMetricsUnsupported` unless `MICROSOFT_METRICS_ENABLED` is exactly `"true"` —
the same fail-closed gate Reddit uses. Delete the gate once the shape is confirmed live.

**Microsoft enforces the same account-identity invariant Google Ads does, on BOTH its read
and its toggle** (LFXV2-3260). A Microsoft campaign id is unique only WITHIN an ad account,
while `resolveMicrosoftClient` returns the project's CURRENT connection, which
`UpdateMicrosoftAds` can re-point between create and a later call. Unguarded, the stored
`PlatformCampaignID` is addressed against the NEW account, where it matches nothing (a false
"no metrics") or collides with an unrelated campaign — whose numbers would be rendered as
this campaign's measurement on the read path, and whose delivery would be changed on the
toggle path. `verifyMicrosoftAccountMatch` is shared by both callers so they cannot drift,
and returns `domain.ErrCampaignAccountMismatch` (409) before any request is issued.

The creating account is stamped into the result blob as `microsoft.CampaignResult.AccountID`.
`microsoftCreationAccountID` prefers that field and falls back to the `aid=` parameter of the
`microsoftAdsUrl` the blob has always carried, so rows written before the field existed stay
checkable rather than silently unguarded. It mirrors `googleAdsCreationCustomerID`'s
`customerId`/`ocid` pair exactly, INCLUDING the contract that an ABSENT id means "unknown,
proceed": only a present-and-different id is a mismatch. Absence must not become a new
failure signal, or every pre-LFXV2-3260 row would be stranded — unlike HubSpot, which fails
closed on absent provenance because a bare HubSpot email id carries no recoverable fallback
at all. The comparison is against `Client.AccountID()` (the ad account), NOT the MCC parent
`customer_id`.

**LinkedIn, Meta, Reddit and X carry the same invariant** (LFXV2-3050), closing the four
adapters that had none: a campaign created under account A was silently read, toggled and
measured against account B, which the system-account fallback (LFXV2-3040) makes reachable.
Each stamps its creating account into the result blob (`AccountID` on every
`CampaignResult`), reads it back through a `<platform>CreationAccountID` helper, and shares one
`verify<Platform>AccountMatch` between `ToggleStatus` and `ReadMetrics` so the two cannot
drift. The absent-means-"unknown, proceed" contract is identical to the Google Ads and
Microsoft pair.

The RECOVERABLE FALLBACK differs per platform, and the difference is load-bearing. LinkedIn
parses the account out of the `linkedInUrl` path (`/campaignmanager/accounts/<id>/campaigns`),
taking the segment that FOLLOWS the literal `accounts` marker so an unexpected path shape
fails closed rather than reading the wrong segment; Meta parses the `act=` parameter of
`metaUrl`. Reddit and X have NO fallback — `RedditURL` and `TwitterURL` are the bare
ads-manager constants (`https://ads.reddit.com`, `https://ads.x.com`) and never carried an
account — so a row written before the stamp existed records no provenance anywhere and is
waved through; only a re-dispatch can give it one.

Meta needs a NORMALISATION the others do not: the connection stores `act_777` while `metaUrl`
carries the bare digits `777`, so a raw comparison would report every legacy row as a mismatch.
`normalizeMetaAccountID` puts both sides in one vocabulary, and anything that is not
`act_<digits>` — including a bare `act_` — normalises to `""` so malformed provenance lands in
the "unknown, proceed" arm instead of acting as a real account and manufacturing a false 409.

Meta also needs the absence question asked of the CURRENT side, which no other platform does.
Because `ToggleStatus` and `ReadMetrics` deliberately do not require an account selection (see
`requireMetaAccountID` above), a connection whose account was cleared via `PUT` still resolves
to an empty id — an ABSENCE, not a different account. Treating it as one would 409 exactly the
paths that section documents as servable, for any row recording provenance, which via the
`act=` fallback is nearly every historical row. All four guards therefore proceed when EITHER
side is unknown; on LinkedIn, Reddit and X that arm is unreachable (each resolver refuses an
account-less connection with `domain.ErrAccountNotSelected` first) and says so rather than
depending on an unpinned precondition.

**The Google Ads insight reads apply the same invariant to a SCOPE rather than to one campaign,
and fail closed on a PARTIAL mismatch** (`googleAdsScopeForCustomer`, LFXV2-2641). The keyword
and audience reads are confined to the project's own campaign ids, because Google Ads is one
customer shared across foundations. Each id is checked against the customer the connection NOW
resolves to; entries with NO recorded provenance are still KEPT (unknown cannot prove a
mismatch, and a misleading read is recoverable where an irreversible `REMOVE` is not — the
documented asymmetry against `ApplyKeywordActions`). But if ANY entry has CONFLICTING
provenance, the WHOLE read fails with `domain.ErrCampaignAccountMismatch` rather than returning
the matching subset. Dropping the mismatched entries would return a silent partial result: both
endpoints report success and NEITHER response carries an omitted-campaign signal, so a caller
cannot distinguish a filtered project from one that genuinely has no other campaigns — and an
audience distribution computed over half a project's campaigns looks exactly like a complete
one. The service maps the sentinel to a 409, so no contract field was added — but the REMEDY
the 409 carries had to change with it, and that is easy to miss when only the failure mode is
widened. Failing closed on ANY mismatch makes the MIXED case the common one: some campaigns
under the account the connection now resolves to, others under an older one. "Reconnect the
original account" — correct on the single-campaign paths, where exactly one account is in
play — is actively wrong advice there, because reconnecting merely swaps WHICH subset
mismatches and breaks the campaigns that currently work. `classifyInsightsError` therefore
tells the caller to reconcile or re-dispatch the mismatched campaign ROWS onto the connected
account, offering the reconnect only for the case where one account owns every campaign in
scope. **Widening a guard from "all" to "any" changes who the remedy is addressed to**; the
message has to be re-read against the new condition, not carried over with the sentinel.

**Which resolver each Google Ads keyword path uses is decided by whether it names ONE campaign**
(LFXV2-2641 x LFXV2-3324). `resolveGoogleAdsClient` takes a `*model.Campaign` and forwards
`googleAdsCreationCustomerID(campaign)` to `credsSource.resolveExisting`. The two insight READS
pass `nil`: they are scoped by a SET of campaigns, so there is no single recorded creation
account, and `nil` yields the empty id that resolveExisting documents as "unknown, proceed" —
ordinary project-then-system resolution, with per-campaign identity enforced downstream by
`googleAdsScopeForCustomer` as described above. `ApplyKeywordActions` passes the CAMPAIGN,
because it operates on one already-created campaign and then compares that campaign's recorded
creating customer against `client.CustomerID()`. Those two steps are coupled: resolving the
project's own account there would make the guard refuse every campaign created while
`LFX_FORCE_SYSTEM_ADS_ACCOUNT` was on for a project holding a connection of its own — the
POST-cutover stranding `resolveExisting` exists to prevent, arriving on the path that stops
keywords from serving. All three call sites state which case they are in, because the argument
that merely type-checks is not the argument that is correct.

**The keyword-action ad-group bound is the campaign's FULL set of ad groups.**
`googleAdsCampaignAdGroupIDs` reads every `AdGroups` entry's id from the persisted result
blob, plus the scalar `adGroupId` for legacy rows, and each action's `adGroupId` must be in
that set — the guard that stops a caller holding a criterion id from any campaign in the
shared account from acting on it through a campaign they do own. Checking only the scalar id
refused every action naming group 2 or later: fail-closed, so never unsafe, but it made
keyword actions unusable on exactly the multi-group campaigns the feature was added for. The
set is deliberately NOT `googleAdsToggleTargets`' narrower list — a group with keyword
criteria but no ad is still this campaign's, its keywords are real and serving nothing, and
pausing or removing them is a legitimate thing to ask for.

ORDERING is load-bearing on all four. The provenance check runs BEFORE each platform's
narrower provisioning guard — Meta's ad-set check, Reddit's child-id check, X's line-item
check, and LinkedIn's creative-servability check (which lives INSIDE the client call, so
running it first would also contact LinkedIn). On a re-pointed connection those guards describe
a campaign in a DIFFERENT account, so answering "not provisioned" would explain the wrong
campaign. This is the same trap `verifyMicrosoftAccountMatch` records at the keyword gate.

**Meta** also implements it: `MetaDispatcher.ReadMetrics` resolves the connection the same way
`ToggleStatus`/`Dispatch` do, then calls `meta.Client.ReadCampaignMetrics`, which issues a single
`GET /{campaign-id}/insights` Graph API request for `impressions`, `clicks`, `spend` (plus `actions`
for conversions, and `reach`, `frequency`, `actions`, `video_thruplay_watched_actions`, `results` and `cost_per_result` for the extended read, #987, #1201, #1204) over a
`date_preset` mapped from `window` (validated against a platform-side allow-list — an invalid
caller value fails inside the client). The campaign id is validated as digits-only (the same
`numericIDRE` sibling Meta client methods use) BEFORE string concatenation into the request path,
since the Graph API has no parameterized path segments. `spend` arrives as a JSON string in
whole units of the ad ACCOUNT's currency (not micros, unlike Google Ads, and not necessarily
USD — the service does no FX conversion) and is `strconv.ParseFloat`'d then scaled ×1,000,000 and
rounded (not truncated) to `CostMicros`, guarding against non-finite (`NaN`/`Inf`) results. CTR is
computed client-side the same way as Google Ads.

**LinkedIn** implements it as `LinkedInDispatcher.ReadMetrics`, which resolves the account
credentials and then delegates to the platform client helper
`linkedin.Client.GetCampaignMetrics(ctx, accountID, campaignID, window)` — the helper is not
itself the `MetricsReader`, its signature differs from the interface. The helper maps the
shared `model.MetricsWindow` to a Rest.li 2.0 nested date-range literal via
`dateRangeForWindow`, then queries the Ad Analytics `adAnalytics` finder
(`q=analytics`) scoped to the campaign/account URNs built from the persisted bare numeric
`PlatformCampaignID`. Five of the shared vocabulary's seven windows map to a concrete date
range — `today`, `last_7_days`, `last_30_days`, `this_month`, `last_month`. `yesterday` and
`last_14_days` are NOT mapped, and `ErrUnsupportedWindow` for them is raised by the clock-free
`linkedin.ValidateMetricsWindow`, which the dispatcher calls BEFORE `creds.resolve` and
translates to `ErrMetricsWindowUnsupported`. That order is load-bearing rather than stylistic:
an unsupported window is a permanent 400 whatever state the connection is in, but resolving
credentials first makes a project with an inactive or incomplete connection fail with a
connection error, reported as something other than the window defect the caller actually has.
(Before LFXV2-3196 that error was untagged and `BriefService` mapped it to 503 — telling the
caller to retry a request that can never succeed. `resolveLinkedInCredentials` now tags it, so
the same states answer 409 for a project-owned row and 500 for an unusable LF system fallback;
the ordering argument is unchanged, since neither answer is the window's 400.) `dateRangeForWindow` calls the same validator first, so the two cannot drift.
Spend (`costInLocalCurrency`, the ad account's own currency since #821; it was `costInUsd`
before) is converted to
micro-currency (×1e6, rounded rather than truncated) after a `maxCostDecimalLen` (40-byte) bound
— the 10 MiB response cap does not bound a single decimal, and `big.Rat` parsing/scaling is
super-linear in digit count and does not observe the request context. `Ctr` is computed as
clicks/impressions, 0 when impressions is 0. A finder response with an empty (non-nil)
`elements` array is zero-activity, not an error; a nil/missing `elements` field on a 2xx is
rejected as a decode error rather than silently reported as zero. An element reporting clicks
with zero impressions is likewise rejected: a click implies the impression that carried it, so
that shape means the element is incomplete and publishing it would report `Ctr=0` beside a
non-zero click count. Per-metric presence tracking is deliberately not used — an
omitted-because-zero key is indistinguishable from an omitted-because-malformed one, so
requiring every key would reject responses that are genuinely fine.

**Reddit implements it, but the capability is GATED OFF BY DEFAULT because the contract
has NOT YET BEEN EXERCISED AGAINST A LIVE AD ACCOUNT**
(`internal/platform/reddit/metrics.go`). `RedditDispatcher.ReadMetrics` returns
`domain.ErrMetricsUnsupported` — the same 400 a platform with no metrics support at all
produces — unless `REDDIT_METRICS_ENABLED` is exactly `"true"`; any other value, including
unset, fails closed. The gate exists because DECLARING the method is itself the capability
switch: the orchestrator discovers `MetricsReader` by type assertion and the published
endpoint invokes it immediately, so an ungated wiring would return 200 from a contract no
live call has confirmed, with none of the caveats visible in the response. The gate is read per
call rather than at construction, so a deployment flips it without a rebuild.
`REDDIT_METRICS_ENABLED` is declared in `pkg/constants` and wired in the chart's
`values.yaml`. Once the shape is exercised against a live ad account, the gate is deleted.

The request and response shapes come from Reddit's **official public OpenAPI document**
(`https://ads-api.reddit.com/api/v3/openapi.json`, "Download Specs" on
`https://ads-api.reddit.com/docs/v3/`), operation `POST /ad_accounts/{ad_account_id}/reports`.
This SUPERSEDES the LFXV2-2995 BLOCKED finding recorded here previously, which stated that
Reddit published no public documentation and that the shape was a guess inferred from this
package's own v3 conventions. That finding was a claim about what a fetcher could reach, not
about what exists: the docs site renders client-side. Reading the spec falsified five of the
six things previously guessed — only the path and method survived; see
`docs/knowledge/code/internal-platform-reddit.md` for the table.

What remains unverified is narrower and is why the gate stays: no request has been made
against a live Reddit ad account, so behaviour a schema cannot express — whether a
zero-activity campaign is omitted or returned as an explicit zero row, and whether the
account's configured attribution window shifts the numbers — is still unconfirmed.

**X/Twitter** implements it: `twitterMetricsWindow` maps the shared `model.MetricsWindow`
vocabulary to X Ads' own `MetricsWindow` literals, then `GetCampaignMetrics(ctx, campaignID,
window)` queries the X Ads `/stats` endpoint. **CRITICAL: X's stats endpoint caps queryable
date ranges at 7 days per request.** Only `yesterday`, `today`, and `last_7_days` map to a
supported X window (`YESTERDAY`/`TODAY`/`LAST_7_DAYS`); every other foundation window
(`last_14_days`, `last_30_days`, `this_month`, `last_month`) returns `twitter.ErrUnsupportedWindow` explaining
the platform's API limitation (NOT a reduced range, average, or extrapolation). This is a
permanent X API constraint documented in the knowledge base. Spend is returned by X as
`billed_charge_local_micro`, already in micro-currency units (no USD parsing or conversion).

**HubSpot (the email channel)** implements it too, and it is the one `MetricsReader` whose
subject is not an ad campaign. `HubSpotDispatcher.ReadMetrics` calls
`hubspot.ValidateMetricsWindow` BEFORE `resolveHubSpotClient` — the same load-bearing order as
LinkedIn and for the same reason — then reads the staged email's statistics and restates
`CampaignID` as the SERVICE's campaign UUID, which the platform client cannot know (it keyed
its result by the HubSpot email id it queried).

Four things about it differ from every ad adapter, and a consumer that assumes otherwise
reports false numbers:

- **Identity is bound to the PORTAL, and it is resolved from the token, not from config.** A
  HubSpot email id is a bare numeric that is unique only inside the portal that minted it, so
  `Dispatch` records the portal in the campaign's `Result` blob and `ReadMetrics` refuses
  (`domain.ErrCampaignAccountMismatch`, 409) unless it still matches. Both sides come from
  `Client.AuthenticatedPortalID`, which calls `POST /oauth/v2/private-apps/get/access-token-info` — deliberately NOT
  `providerConfig["portal_id"]`, an optional operator-supplied string used only for app URLs
  that `SetCredentialHubspot` leaves untouched when it swaps the token. A config-on-config
  comparison would fire only on the DECLARED change and stay silent on the undeclared token
  swap, which is the actual risk; that version was written, found unsound and reverted before
  this one. The asymmetry between the two callers is intentional: the `Dispatch` lookup is
  BEST-EFFORT (the call can still fail on network or upstream error, and a provenance read must
  not block a send that is otherwise ready), while `ReadMetrics` FAILS CLOSED — including when
  the row records no portal, which is every campaign staged before this landed. Those rows are
  unreadable until re-dispatched, and that is the honest outcome: nothing about such a row
  establishes which portal its id means.

  A row with no recorded portal is an ABSENCE, not a MISMATCH, and the two need different
  operator-facing remedy text: "reconnect the original account" (the mismatch case) tells the
  operator to point the connection back at a tenant this row never named, which is not
  something they can do. `ReadMetrics` returns `errors.Join(domain.ErrCampaignProvenanceUnknown,
  domain.ErrCampaignAccountMismatch)` for the no-portal case — joined, not returned alone, so
  every pre-existing `errors.Is(err, ErrCampaignAccountMismatch)` caller still matches — and
  `brief.go`'s status mapping checks `ErrCampaignProvenanceUnknown` FIRST (case order matters
  in that switch) to give the correct "must be re-dispatched" 409 message instead.

  That absence is checked BEFORE `AuthenticatedPortalID` is called, and the order is
  load-bearing rather than incidental. Absent provenance is a purely LOCAL fact — no value the
  lookup could return would change the answer — so asking first inverted the outcome for exactly
  the rows the guard exists for: a legacy row read while token-info was throttled or down
  returned the transient "cannot establish which portal this token authenticates against" 503
  instead of the deterministic `ErrCampaignProvenanceUnknown` 409, hiding the one remedy that
  fixes it (re-dispatch, which writes the provenance) behind an upstream failure that no amount
  of retrying the read will clear, and spending up to `portalLookupTimeout` of the 20s metrics
  budget on a call whose result was already irrelevant. Pinned by
  `TestHubSpot_ReadMetricsRefusesUnrecordedProvenanceBeforeContactingHubSpot`, which asserts the
  lookup is never CONTACTED — asserting only on the sentinel would keep passing against an
  implementation that asks first and happens to get an answer.

  The best-effort portal lookup in `Dispatch` is bounded by its OWN `portalLookupTimeout` (10s),
  not the caller's context: the HubSpot client's retry policy alone can wait up to
  `retryMax*maxRetryWait` (180s) under sustained throttling, which exceeds the entire 2-minute
  `providerCallTimeout` (`internal/service/orchestrator.go`) and would otherwise hand the
  mutating `CloneEmail`/`SetSendList` calls that follow an already-cancelled context. A
  provenance read whose failure is only ever logged must not be able to spend the budget those
  calls need.

  The send targets `CampaignAudience.SendListIDs()`, not `platform_master_list_id`:
  `resolveBuiltAudience` returns every recorded include list (or the master alone when none are
  recorded) and `SetSendList` receives all of them. The pre-clone overlap check runs against that
  WHOLE set — a suppression naming any include list is refused before the clone, because HubSpot
  applies exclusions after inclusions and the send would exclude that entire list while reporting
  success. Unreadable include ids fail the dispatch rather than falling back to the master.

  Send-time standing-list check (LFXV2-2770): the project's standing standard suppression list is
  shared and only grows, so after an audience is recorded a later compose or attach can make it
  cover a list that audience sends to -- or a SOURCE of one: a composed audience's one send list is
  its master, and attach-existing accepts existing masters in `include_list_ids` -- and excluding it
  would then exclude that whole inclusion while the id check above passes. After the portal guard
  and before the clone, `standingCoversSendList` runs `audience.StandingSendCheck`:
  - the filter of every DYNAMIC send list is read, up to `audience.MaxSendListFilterReads` (50);
    the rest keep the direct id check only, logged, and no send is refused for its size. A static
    (MANUAL, SNAPSHOT) send list has no filter and no sources and is checked by id only;
  - the send's exclusions are its recorded suppressions plus every NOT_IN_LIST list a read send
    list excludes itself (a master excludes the standing list whatever the email's suppressions);
  - the standing list among them is the name-search hit when that is one of them; otherwise, since
    search lags a fresh list and misses a renamed one, the exclusions are read (at most
    `audience.MaxStandingCandidateReads`, 50; over that only the search hit counts, logged) and one
    named `LFX Standard Suppressions - …` is it;
  - the standing list is IN EFFECT per OR alternative of each send list: everywhere when it is
    among the email's suppressions (and then a send list it covers is refused by id), otherwise
    only in an alternative that excludes it itself -- in (IN X) OR (IN Y AND NOT S), X still
    delivers whatever S covers. Where it is in effect, a covered IN_LIST source refuses.
  Any covered inclusion path is a pre-create `PreflightRefusalf` naming the lists. A failed read,
  or a DYNAMIC send list or the standing list read back without a filter tree
  (`audience.ErrListFilterUnreadable`), refuses too, with nothing created. The email wizard applies
  the same check (`wizardStandingCoversSendList`: a 409, or a 503 for an unreadable list).

- **The window does not scope the counters.** HubSpot's statistics span selects WHICH EMAILS
  are in scope by SEND date; the counters returned are that email's totals to date. `today`
  and `last_30_days` on an email sent this morning return the same numbers. `Window` records
  what was asked, not a period the counters cover. Genuine event-time windowing needs the
  email-events API and is deliberately not attempted.
- **An empty match is a successful read of nothing, not a failure.** The adapter marks
  `hubspot.ErrNoSentEmailInWindow` with `domain.ErrNoMetricsInWindow` so the service answers
  409. Unmarked it would take the 503 default — and this is the ORDINARY state, because
  `Dispatch` stages the cloned email as a DRAFT for a human to send. Note what the sentinel
  does NOT claim: sent-outside-the-window, never-sent and no-such-id arrive in one
  indistinguishable shape, so it names all three.
- **`CostMicros` is always 0**, and the extra counters ride in `CampaignMetrics.Email`
  (`sent`, `delivered`, `opens`, `clicks`, `bounces`, `unsubscribes`), a nil-for-ad-platforms
  pointer. `Impressions`/`Clicks` mirror `opens`/`clicks`. The zero cost means "not billed
  per send", not "free", and must not be blended into a cross-channel CPA.

`resolveHubSpotClient` was extracted from `Dispatch` once `ReadMetrics` became a second
caller, rather than inlining the credential sequence a third time. Its two error axes are owned
by different places:

- **CREATE axis — the mutating caller's.** The helper adds `NoUpstreamCreate` to nothing;
  `creds.resolve`'s error already carries it, and a read has no create to disown. `Dispatch`
  therefore passes an already-marked error through and wraps everything else in `notCreated`,
  the same shape the reddit adapter uses.
- **AUDIENCE axis — the helper's, at the point of detection.** Each of the three
  stored-connection defects carries `domain.ErrConnectionNotUsable` plus a reason sentinel:
  `ErrConnectionInactive`, `ErrCredentialsUndecodable`, `ErrCredentialsIncomplete`. Returned
  bare they fall to `GetCampaignMetrics`' default arm and answer 503 for a platform that was
  never contacted. Same template as `validateGoogleAdsCredentials`, including the named return
  with `defer func() { err = res.systemScoped(err) }()` so a later return site cannot forget to
  re-attribute the error to the LF system row. The `json.Unmarshal` cause is DROPPED, not
  wrapped — it is derived from the DECRYPTED blob and `encoding/json` quotes its input.

The token is `TrimSpace`d ONCE inside the helper and the trimmed value is
what reaches `hubspot.NewClient`, so the incomplete-credential check is made against the value
the client will actually use.

## Report-backed keyword read (Microsoft, LFXV2-2665)

`microsoft_keyword_report.go` makes `MicrosoftDispatcher` a `service.KeywordReportReader` — the
report-backed stand-in for `KeywordInsightsReader.ReadKeywordPerformance`, as
`AccountReportReader` stands in for `AccountMetricsReader`. It does NOT implement
`KeywordInsightsReader`, so the Google-shaped audience read stays `ErrKeywordInsightsUnsupported`
(400) for Microsoft: `AgeGenderAudienceReportRequest` has age and gender but no device dimension,
so the three-dimension answer would need a second report and could be half-finished. Microsoft's
age/gender-only read is a separate capability (below).

- `KeywordReportAccount` — makes NO upstream call. Gate (`MICROSOFT_METRICS_ENABLED`, off →
  `ErrKeywordInsightsUnsupported`), window (`ErrMetricsWindowUnsupported`), scope ceiling (more
  than 300 campaigns → `domain.ErrKeywordReportScopeTooLarge`), then `resolveOwned` (the
  project's OWN connection; no LF fallback), the strict stored-account check, and the provenance
  filter `microsoftKeywordScope`, after `microsoftKeywordScopeIDs` (local, no connection: each
  id must be canonical — else `domain.ErrKeywordReportScopeInvalid` — ids are de-duplicated, and
  the 300 ceiling applies to the DISTINCT count): ANY scope ROW whose recorded creation account
  (`microsoftCreationAccountID`) is not the bound account refuses the whole read with
  `ErrCampaignAccountMismatch` — `googleAdsScopeForCustomer`'s rule; an unrecorded account is
  "unknown, proceed". Returns the bound account, which keys the saved report.
- `SubmitKeywordReport` — re-runs the window, connection, bound-account
  (`requireMicrosoftManagedAccount`) and scope checks, then submits for exactly the scope's
  campaign ids, which it returns so the orchestrator records what the report covers. A 2027
  scope rejection (`microsoft.ErrKeywordReportScopeRejected`) is tagged `domain.ErrServiceDefect`:
  permanent, and ours.
- `CheckKeywordReport` — same connection and account checks, one poll; rows normalised onto the
  published enums (`BidMatchType` → `EXACT`/`PHRASE`/`BROAD`/`UNKNOWN`, `KeywordStatus` →
  `ENABLED`/`PAUSED`/`UNKNOWN`) with `KeywordId` + `AdGroupId` kept as the action handle; a spend
  whose micros would overflow int64 is refused.

Tests (`microsoft_keyword_report_test.go`): gate off on all three methods, every refusal arm with
zero upstream calls, the provenance filter, the system-fallback refusal, the submitted scope
(Campaigns only, no `AccountIds`), and the poll states.

The scope rules, gate and connection resolution are shared helpers parameterised by the read
(`microsoftReportScopeIDs` / `microsoftReportScope` over `microsoftReportScopeRules`,
`microsoftInsightsEnabled`, `resolveMicrosoftInsightsClient`); the keyword functions are thin
wrappers with unchanged behaviour. Each kind's rules carry its own platform id check
(`validateID`: `ValidateKeywordReportCampaignID` / `ValidateAudienceReportCampaignID`), so a
refused id's error chain names that kind's scope sentinel.

## Report-backed age/gender audience read (Microsoft, LFXV2-2665)

`microsoft_audience_report.go` makes `MicrosoftDispatcher` a `service.AudienceReportReader`, the
keyword reader's twin for the `AgeGenderAudienceReportRequest` (no device dimension):
`AudienceReportEnabled` / `AudienceReportAccount` / `SubmitAudienceReport` /
`CheckAudienceReport` with the keyword methods' gate, window, own-connection, bound-account,
de-duplication, 300-ceiling and provenance rules, but the AUDIENCE sentinels
(`microsoft.ErrAudienceReportScope`, `domain.ErrAudienceScopeInvalid`,
`domain.ErrAudienceScopeTooLarge`) so a 409 names the read that refused; a 2027 rejection
(`microsoft.ErrAudienceReportScopeRejected`) is tagged `ErrServiceDefect`. Check maps rows to
`model.AudienceReportRow` (campaign, age group, gender, counters) and refuses a spend whose micros
would overflow. Tests (`microsoft_audience_report_test.go`) mirror the keyword ones on the same
fake Microsoft, plus a check that a malformed report fails rather than returning partial rows.

## Meta launch readiness: Instagram identity and EU DSA (`meta.go`)

`MetaDispatcher.PreflightCreate` runs `checkMetaPublishIdentity` after the bid plan, on the same
best-effort decode, so these are a synchronous 400 (`ErrCreateConfigInvalid`) before the create
job exists: `geoTargets` naming any EU or EEA country without BOTH `dsaBeneficiary` and `dsaPayor`; a
one-sided pair; a disclosure over 256 runes or with a control, line-separator or bidi character; a non-numeric
`instagramUserId`; and any of the three present with a non-string JSON type (`checkMetaStringFieldShape`,
run before the best-effort decode, which would otherwise read `true` or `1` as absent). The rules
are `meta.CheckPublishIdentity`'s, so the 400 and the client agree;
`Dispatch` runs them again before the client exists, as `notCreated`, and the client a third time.
An absent `instagramUserId` is not refused. The client binds it only when an Instagram placement
is enabled. See [internal/platform/meta](internal-platform-meta.md) § Publishability.

## Meta audience read (`meta_audience.go`, LFXV2-2665)

`MetaDispatcher` implements `service.MetaAudienceReader` (`ReadMetaAudienceInsights`), a
capability SEPARATE from `KeywordInsightsReader`: Meta has no keyword read, and its audience
shape (a combined age+gender breakdown, a two-valued placement) does not fit `AudienceBucket`.
Every other dispatcher — Google, LinkedIn, Microsoft, Reddit, X — lacks it, so the orchestrator
answers `ErrKeywordInsightsUnsupported` (400) for them.

Order mirrors `GoogleAdsDispatcher.ReadAudienceInsights`: window first (`metaMetricsWindow` →
`ErrMetricsWindowUnsupported`), then `resolveMetaCredentials` through
`existingResolver("")` — ordinary project-then-system resolution, so a fallback project reads
only its own campaigns, and no connection at all is `domain.ErrNotFound` (404) — then
`requireMetaAccountID` (`ErrConnectionNotUsable` + `ErrAccountNotSelected`) and
`meta.ValidateAccountID` on the stored id (`act_<digits>`, else `ErrConnectionNotUsable`), then
`metaScopeForAccount`: every stored id must be a canonical Meta campaign id
(`domain.ErrAudienceScopeInvalid`, 409) and ANY entry whose recorded creation account
(`metaCreationAccountID`) differs from the connection's refuses the whole read with
`ErrCampaignAccountMismatch` (409), `googleAdsScopeForCustomer`'s rule. Only then is
`meta.Client.GetAudienceInsights` called; `meta.ErrAudienceScopeTooLarge` /
`ErrAudienceScopeInvalid` are re-tagged with the domain sentinels, every upstream failure is
returned unclassified (503 at the service). Tests: `meta_audience_test.go` (mapping, every
refusal with zero upstream calls, partial mismatch, unknown provenance proceeds, 403 stays
unclassified).

## X audience read (`twitter_audience.go`, LFXV2-2665)

`TwitterDispatcher` implements `service.TwitterAudienceReader` (`ReadTwitterAudienceInsights`),
a third capability beside `KeywordInsightsReader` and `MetaAudienceReader`: X's AGE, GENDER and
PLATFORMS segmentations carry ONE value each (so the bucket is `dimension` + `value`, not Meta's
named fields), and X has no keyword read. Every other dispatcher lacks it → 400 not supported.

Order: `twitterAudienceEnabled()` first — `TWITTER_METRICS_ENABLED` must be exactly `"true"`,
else `ErrKeywordInsightsUnsupported` (400) before any credential read, because the read runs on
the same unverified asynchronous stats-jobs contract as the X account monitor (the synchronous
`ReadMetrics` is not gated); then the window through `twitterMetricsWindow` (yesterday, today,
last_7_days; anything longer → `ErrMetricsWindowUnsupported`, 400); then
`creds.resolveExisting(…, "")` — project-then-system, so a fallback project reads only its own
campaigns and no connection is `ErrNotFound` (404); `validateTwitterConnection` (inactive,
undecodable, incomplete, no account → `ErrConnectionNotUsable`, 400 own / 500 system fallback);
`twitter.ValidateMonitorAccountID` on the stored account (`ErrConnectionNotUsable`); then
`twitterScopeForAccount`: every stored id must pass `twitter.ValidateCampaignID`
(`ErrAudienceScopeInvalid`, 409) and ANY entry whose `twitterCreationAccountID` differs refuses
the whole read (`ErrCampaignAccountMismatch`, 409). Only then the CACHED client (shared write
pacer) calls `twitter.Client.GetAudienceInsights`; `ErrAudienceScopeTooLarge` /
`ErrAudienceScopeInvalid` / `ErrReportWindowNotWholeHours` are re-tagged with the domain
sentinels (the last as `ErrAccountTimezoneUnsupported`, 409), every upstream failure is returned
unclassified (503). Tests: `twitter_audience_test.go` (mapping and account-tz job window, every
refusal with zero upstream calls, flag values, partial mismatch, own and LF-fallback reads,
fractional-offset zone creates no job, 403 unclassified).

`AudienceEnabled()` is the same flag check exposed on the capability: the orchestrator calls it
BEFORE the scope lookup, because `readScopedAudience` answers an empty scope without reaching the
adapter — checked only inside the read, a disabled read answered 200 `[]` to every project with
no X campaigns. The client call runs through `twitterAudienceGuard` (`twitter_audience_guard.go`),
one per dispatcher (so per process), because every read holds stats-job slots on an ad account
that other foundations and the X account monitor share (X: 100 concurrent jobs per account) and
a timed-out read's jobs keep running until X expires them. Keyed by account + window + sorted
de-duplicated scope: identical concurrent reads share one call (singleflight; a joiner whose ctx
ends first gets its own ctx error; when the LEADER failed only because its own ctx ended — tagged
`leaderContextError` in the leader's deferred close — a joiner with a live ctx loops and re-leads,
at most `twitterAudienceMaxReLeads` (2) times, so one disconnecting client no longer 503s every
concurrent identical read; any other failure is shared, never retried); a SUCCESSFUL result is reused for 5 minutes (at most 256
entries; failures never cached) while `twitter.AudienceWindowBounds` at the dispatcher clock
(`audienceNow`) still gives the result's own instants, so "today" is never served across the
account's midnight; and a per-account slot (`twitterAudienceAccountConcurrency` = 1) runs one read
at a time, a waiter giving up with its context (503); the slot entry is deleted when nobody holds
or awaits it, so `slots` does not grow with accounts. A joined SUCCESS whose window no longer
`windowCurrent` (a "today" joined across the account's midnight) is re-led, like a
leader-cancelled one. The OUTSTANDING-JOB BUDGET is kept in a ledger every replica shares
(`domain.XStatsJobLedger`, bound by the container to `postgres.XStatsJobLedger` through
`SetXStatsJobLedger`): the slot holder's `admitJobs` RESERVES the read's
`twitter.AudienceJobCount` jobs before any request to X for them, and the ledger refuses (503) a
read that would take the account past `twitterAudienceOutstandingJobBudget` (12 — two full reads,
leaving most of X's 100 concurrent jobs per account to the account monitor), counting every
replica's reads in flight and every job a failed read left running. Only when it is full are the
abandoned jobs known by id put to X (`RunningStatsJobs`, one status read; from ANY pod's failed
reads), the finished ones removed (`Finished`) and the reservation tried once more. After the
fetch, `settleJobs` (detached, `twitterAudienceSettleTimeout` 5s) replaces the reservation with
one slot per job a failed read left running (`twitter.AudienceJobsAbandonedError`: by id, or
ANONYMOUS for a create that failed ambiguously — never sent to X, it only expires), each held
`twitterAudienceAbandonedJobHold` (60 minutes — the monitor's `accountReportAbandonAfter`, as X
documents no job lifetime); a successful read keeps none. A reservation is held as long, so a pod
that dies mid-read over-counts for at most the hold, never under-counts. FAILS CLOSED: with no
ledger bound (the production default until the container binds Postgres; the package's test
binary binds a process-local one, `twitter_stats_job_ledger_main_test.go`) or a ledger that
cannot be asked, the read is refused with `domain.ErrXStatsJobLedgerUnavailable` (503, fixed
text) before contacting X. So ANY pod serves the read and the account-wide total holds: the
per-account lease that made one pod the owner (and every other pod answer 503) is retired.
`NewTwitterDispatcher` appends `twitter.WithAccountPacers` with ONE registry to every client it
builds, so every connection to one ad account in the process shares that account's write pacer
and stats-job POST spacing; replicas pace independently (see `twitter.Client.pace`). The account
monitor's `SubmitAccountReport` takes no ledger slot: its jobs are bounded by the saved report in
Postgres (one pending report per key, collected by its persisted id on whichever pod serves the
next read). Tests: `TestTwitter_XStatsJobLedger_TwoPodsShareOneBudget` (two dispatchers, one
ledger: pod B refused while pod A's read and earlier abandoned jobs fill the budget, served once
pod A settles), `TestTwitter_XStatsJobLedger_UnboundFailsClosed`,
`TestTwitter_XStatsJobLedger_ErrorFailsClosed`, `TestTwitterAudienceGuard_AbandonedJobsAreSharedAcrossPods`,
`TestTwitterAudienceGuard_OtherPodsAbandonedJobsRefuse`. The scope in the key means a cached result
is only ever served for exactly the same campaigns. Tests: `TestTwitter_AudienceGuard_*`
(N callers → one set of jobs, a second account read refused while the first runs, cache hit
creates no jobs and expires by TTL and by account-local day, failures not cached) and
`twitter_audience_guard_test.go` (leader cancelled during fetch or slot wait → joiner re-leads;
joiner's own cancellation is its own error; an upstream failure is shared, fetched once; a joined
result across midnight re-leads; the abandoned-job budget, X's answer and the hold; slots do not
grow with accounts and successful reads leave the ledger empty; anonymous jobs only expire and
survive reconciliation).

## Meta ad sets (`meta_ad_sets.go`, LFXV2-2665)

`MetaDispatcher` implements `service.MetaAdSetReader` (`ReadMetaAdSets`) and
`service.MetaAdSetStatusToggler` (`ToggleMetaAdSetStatus`); no other dispatcher does, so the
orchestrator answers `domain.ErrMetaAdSetsUnsupported` (400) for them. Both run
`metaAdSetScope` first — the settings readback's provenance: `metaCreationAccountID` empty →
`ErrCampaignProvenanceUnknown` joined with the mismatch sentinel, before any credential is
resolved; `requireMetaAccountID`; `meta.ValidateAccountID`; `verifyMetaAccountMatch` — so every
409 there sends zero requests. The read maps `meta.ErrAdSetAccountMismatch` to
`ErrCampaignUpstreamIdentityMismatch`, renders budgets with `formatMinorUnits` (absent for an
unmapped currency), marks `Recorded` from `metaAdSetID`, and stamps `ReadAt` from the
`settingsNow` clock tests pin. The toggle refuses `ACTIVE` with `ErrCampaignNotProvisioned` when
the row records no ad set (adopted), and `ErrMetaAdSetNotRecorded` for any ad set but the
recorded one, before any request; a non-canonical stored campaign id is
`ErrStoredPlatformIDInvalid` on both paths; then it reads the ad set
(`GetAdSetState`), refuses another campaign's or account's ad set
(`ErrMetaAdSetNotInCampaign`) and DELETED/ARCHIVED (`ErrMetaAdSetUnwritable`), answers
`ALREADY_IN_STATE` with no write, and otherwise runs the service's `beforeWrite` hook (if any; a failure sends nothing) and sends ONE `UpdateAdSetStatusOnce`, classified by
`meta.ClassifyAdSetWrite`: unconfirmed → `unconfirmedToggleError`; not-sent and rejected →
ordinary errors. `ReadMetaAdSets` marks `DeliberatelyPaused` on the recorded ad set when the
row holds a deliberate pause of it, and `ToggleStatus` ACTIVATE on such a row calls
`ActivateCampaignHolding` with the ad set held (ads and campaign activated, the ad set left PAUSED) instead of
the full cascade (LFXV2-2665 decision, 2026-10-13). It first READS the held ad set
(`verifyMetaHeldAdSetPaused`) under the connection's account, or the campaign's creation account
when the selection was cleared: only a configured PAUSED/DELETED/ARCHIVED one proceeds. ACTIVE is
`domain.ErrMetaHeldAdSetActive` (409) and an unreadable one an ordinary error, and nothing is
written on either. See
[Meta Ad-Set Monitor and Pause/Resume](../architecture/meta-ad-sets.md).
Tests: `meta_ad_sets_test.go`, `meta_ad_set_pause_test.go`.

## Meta per-ad pause/resume (`meta_ad_status.go`, #550 gap 14)

`ToggleMetaAdStatus` implements `service.MetaAdStatusToggler`, mirroring `ToggleMetaAdSetStatus`:
both ids validated (`ErrMetaAdSetInvalid` and then `ErrMetaAdInvalid`), provenance (`metaAdSetScope`), the
ACTIVATE refusals before any request (`ErrCampaignNotProvisioned` on a row with no recorded ad set,
`ErrMetaAdNotRecorded` under another ad set), the ad read (`meta.Client.GetAdState`) proving ad set,
campaign and account (`ErrMetaAdNotInAdSet`), `ErrMetaAdUnwritable` for DELETED/ARCHIVED,
ALREADY_IN_STATE without a write, the beforeWrite hook, and one `UpdateAdStatusOnce` classified by
`meta.ClassifyAdSetWrite`. `ToggleStatus`'s ACTIVATE now also reads every ad in the row's
`UserPausedAdIDs` (`verifyMetaHeldAdsPaused`: ACTIVE → `ErrMetaHeldAdActive`, anything unreadable or
foreign → an ordinary error, nothing written) and activates through
`meta.Client.ActivateCampaignHolding`, which leaves those ads (and a held ad set) untouched.
`ReadMetaAds` sets `DeliberatelyPaused` for an ad of the recorded ad set on that record.

## Meta ad add (`meta_ad_add.go`, #1105)

`MetaDispatcher.AddMetaAd` implements `service.MetaAdAdder`: one ad in the campaign's recorded ad set.
Before any write, in this order:

- The row: a valid campaign id, an ad set (none means adopted or never fully created), and a config
  snapshot that can be used (`metaAdAddSnapshot`). `update-campaign` can replace the snapshot, so a
  carousel or a boost is refused by the snapshot's or the result's format, and a lead form must match the result's.
  So is a dynamic creative (`metaIsDynamicCreative`, #1154): Meta allows one ad in its ad set.
  A custom conversion must be the result's too (#1139), and so must a partner (#1224). A website leads snapshot (#1134) needs a
  conversion event or a custom conversion in the result, and a lead form one must have neither.
- The request: `checkMetaVideoVariants`, the brief's event name and registration URL, and
  `meta.ValidateAdAddVariant`; then `resolveVariantAssets`.
- Meta: `openMetaAdSet`, `metaClosedStatus`, the campaign's objective against the snapshot's, for a video
  the ad set's own placements (`GetAdSetTargeting`: the right column alone is a 400), the replaced
  ad (`GetAdState`), the ad count (`CountAdSetAds`, the new variant number less one), the Instant Form.

A campaign that cannot take the ad is `ErrMetaAdAddUnfit` (409), a bad request `ErrMetaAdAddInvalid`
(400), too little time `ErrMetaAdAddNoTime` and no free asset memory `ErrMetaAdAddBusy` (both 503).
The client is built here, not cached, because the
creative needs the connection's `page_id`. `metaAdAddWording` turns the create's refusals into this
endpoint's member names. A failure from the first upload on is a `*model.MetaAdAddWriteError`: its
stage, whether the outcome is unconfirmed, and the ids known to exist.

## Meta automated rules (`meta_ad_rules.go`, #1209)

`MetaDispatcher` implements `service.MetaRuleManager`. Every call resolves as the ad set levers do
(`metaAdSetScope`), after checking the stored campaign id. A rule is this campaign's when Meta reports it in the
connection's ad account with filters that match this campaign alone (`meta.AdRule.CampaignID`); a change reads the
rule first and refuses any other (`ErrMetaRuleNotOwned`, 409) and a deleted one (`ErrMetaRuleDeleted`, 409). `CreateMetaRule` checks the rule, reads the account's
currency when a condition is an amount, and lists the campaign's rules before the POST: a used name
(`ErrMetaRuleNameTaken`) and an eleventh rule (`ErrMetaRuleLimit`) are 409, so repeating a create whose outcome was
unclear adds no second rule. Only a `PAUSE` rule can be turned on (`ErrMetaRuleNotPausing`).

## Meta leads (`meta_leads.go`, #1210)

`MetaDispatcher.ReadMetaLeads` implements `service.MetaLeadReader`: the ad set levers' ownership rules
(`metaAdSetScope`) after checking the stored campaign id, then `meta.Client.ListCampaignLeads`. An ad Meta reports
under another ad account is `ErrCampaignUpstreamIdentityMismatch` (409).

## Meta ads under an ad set (`meta_ads.go`, decision D7 first step)

`MetaDispatcher` implements `service.MetaAdReader` (`ReadMetaAds`), read-only. Window, `ad_set_id`
(`ErrMetaAdSetInvalid`) and the stored campaign id (`ErrStoredPlatformIDInvalid`) are checked before
any credential work; then `metaAdSetScope`; then `GetAdSetState` must report the row's campaign
under the connection's account (`ErrMetaAdSetNotInCampaign`, 409, nothing else read); then
`meta.Client.ListAdSetAds`, whose `ErrAdAccountMismatch` maps to
`ErrCampaignUpstreamIdentityMismatch`. `ReadAt` comes from the `settingsNow` clock. See
[Meta Ad Read Under an Ad Set](../architecture/meta-ads.md). Tests: `meta_ads_test.go`.

## Meta ad preview (`meta_ad_preview.go`, #1132)

`MetaDispatcher` implements `service.MetaAdPreviewer` (`ReadMetaAdPreview`), read-only. The ids, the format
(`ErrMetaAdPreviewFormatInvalid`) and the stored campaign id are checked first, then `metaAdSetScope`;
`GetAdState` must report the ad set, campaign and account (`ErrMetaAdNotInAdSet`) before
`meta.Client.GetAdPreview` is called. See [Meta Ad Preview](../architecture/meta-ad-preview.md).

`PreviewMetaAdDraft` (`meta_ad_draft_preview.go`, #1185) implements `service.MetaAdDraftPreviewer`: the
format, copy, button and brief, then the connection as for a create, then the stored image
(`resolveVariantAssets`), then `meta.Client.PreviewDraftAd`.

`noOwnConnection` (`creds.go`) now wraps `domain.ErrConnectionAbsent` alongside `ErrNotFound`, so
a caller can answer "no connection" precisely; every existing `ErrNotFound` match is unaffected.

## Account discovery (optional capability)

`GoogleAdsDispatcher.ListAccounts(ctx, projectID, platform) ([]model.AccessibleAccount, error)`
enumerates the ad accounts reachable **upstream at the provider** with the connection's stored
credential. It exists so an operator configuring a connection can pick the right account instead
of pasting a customer ID by hand. `MetaDispatcher`, `LinkedInDispatcher`, `MicrosoftDispatcher` and
`TwitterDispatcher` implement it too, and `RedditDispatcher` since LFXV2-2665 — six in total,
two added in LFXV2-3064, X in LFXV2-3319 and Reddit in LFXV2-2665.

`RedditDispatcher.ListAccounts` resolves through `d.creds.resolve` (the discovery entry point)
and applies `validateRedditCredentials` — the active / decodable / complete checks
`resolveRedditClientWithCredsCache` also runs for `Dispatch` — but not the account-id check, so
the account-less connection discovery exists for is served while every other refusal keeps its
sentinel. It builds a fresh, uncached client with a zero `AccountConfig` and caller-scoped token
refresh, calls `reddit.Client.ListAdAccounts` (businesses, then each business's ad accounts), and
labels each row `name [currency] (business)` via `redditAccountLabel`, falling back to the id
for a nameless account.

`TwitterDispatcher.ListAccounts` shares `validateTwitterConnection` with `Dispatch` and
`ToggleStatus`, tolerating exactly one of its outcomes — `ErrAccountNotSelected`, the state the
endpoint serves — and propagating every other sentinel intact so the 400-vs-503 mapping stays
pinned. That is the MICROSOFT shape rather than the LinkedIn one, and the difference matters:
X's `Dispatch` calls the shared validator ITSELF rather than validating inline, so discovery and
create genuinely cannot drift. It also does not require `funding_instrument_id` — a create-only
field an account-less connection has no reason to have chosen yet.

**Now fully wired.** The adapter landed one PR ahead of its caller; both halves are present as of
this change. `internal/service/orchestrator.go` declares `AccountLister` alongside `StatusToggler`
and `MetricsReader`, and `Orchestrator.ReadAccounts` reaches it through the same optional-capability
type assertion `MetricsReader` uses — a platform whose dispatcher does not implement the interface
yields `ErrAccountsUnsupported`, which the service layer maps to 400 rather than to a 503 that
invites a pointless retry.

Note what it is NOT: this does not list anything this service stores. A project holds at most one
connection per provider, and that singleton is read via `GET .../connection-{provider}`.
`AccessibleAccount` (`ID`, `Label`) is a live projection of the provider's own account list, never
persisted — the same live-read-only discipline as `ReadMetrics`. Errors from the provider CALL
propagate verbatim: a read has no ambiguous mutation to protect, and the adapter does not classify
those, leaving the HTTP status mapping to the service layer.

### Google Ads

**Errors that arise BEFORE any request are classified here, and must be.** The service layer has
exactly one default arm for an unrecognized error, and it answers 503 — "the provider call failed,
retry later". Three conditions would land there wrongly: an inactive connection, a credential blob
that is incomplete or structurally malformed, and a `login_customer_id` stored with dashes. (A blob
that fails AUTHENTICATION is not one of them — see the decrypt split below.) None of them
improve with time; all of them need a human to edit the connection. So each is wrapped with
`domain.ErrConnectionNotUsable`, in the layer that knows the failure was pre-send, because nothing
downstream can recover the distinction.

Ownership of that wrap is SPLIT, and the split follows which function is in a position to know.
`validateGoogleAdsCredentials` tags the three CREDENTIAL-STATE failures — a non-`active` status,
a blob that is not valid JSON, a blob missing a required field. `validatedLoginCustomerID` tags
the one that is not about the credential at all: a `login_customer_id` stored with dashes.

**Both are called by EVERY path that reads the column, and that is the whole point of the second
one being a function.** The manager-id check used to sit INLINE in
`resolveGoogleAdsDiscoveryClient`, which meant only the discovery endpoint got it. The other paths
read the same stored column, handed it to the same client, and classified the same defect
differently: the value reached the client uninspected, failed there at `validateLoginCustomerID`,
and arrived at the orchestrator indistinguishable from an upstream failure — same call, same error
type. The default arm answered `503`, promising a retry would help, for a stored value only a
human can repair. LFXV2-3052 hoisted it into a helper.

There are **three** readers, not two, and the third is easy to miss: `resolveGoogleAdsClient`
(toggle, metrics), `resolveGoogleAdsDiscoveryClient` (account discovery), and `Dispatch` — which
builds its own client INLINE rather than through a resolver, because it predates both of them.
Enumerating callers by the abstraction ("which resolvers call this?") does not find it;
enumerating by the STORED KEY does — and, now that this PR has hoisted the read into one
helper, so does enumerating by the helper. Both commands need `-F`, because the useful search
strings contain regex metacharacters (`[`, `"`), and quoting, because an unquoted `[...]` is a
shell glob:

```bash
grep -rn -F 'login_customer_id' internal/ | grep -v '_test\.go'   # the key, every reader
grep -rn -F 'validatedLoginCustomerID' internal/                  # the helper: 3 call sites
```

Note that `grep -rn -F 'providerConfig["login_customer_id"]'` is now the WRONG enumeration even
though it runs: after the hoist there is exactly one such expression, inside the helper itself.
An enumeration keyed on an expression the refactor was designed to centralise reports one
reader and reads as reassurance. `Dispatch` is also the
path where the consequences are worst: it is the one that spends money, and the client's own
validator renders the offending value with `%q`, which the orchestrator then writes to its
dispatch-failure log line — so leaving it uninspected leaked account-identifying configuration
into logs on top of misclassifying the failure. Its wrap is `notCreated`, preserving create-only
claim semantics: nothing was sent, so the claim must be released rather than retained for
reconciliation.

A check that lives on one of several paths through the same column is not a check; it is a coin
flip on which endpoint the caller happened to use.

An empty `login_customer_id` is legal and means "no manager", so only a non-empty malformed value
fails. The error names the field and the rule but never echoes the VALUE: a manager id is
account-identifying configuration, this error reaches a log, and the rest of this path keeps
error text to a fixed sentinel vocabulary with no payload attached.

### Meta

`MetaDispatcher.ListAccounts` follows the same contract, through
`resolveMetaDiscoveryClient`, and the differences are the interesting part.

**The account id is not consulted, and `AccountConfig` is left zero.** Graph
`GET /me/adaccounts` asks what the TOKEN reaches, so scoping the client to one of the answers
would narrow the response to a subset of the question. Requiring an account id would also make
the endpoint reachable only by connections that no longer need it.

**Both lifecycles are reachable as of LFXV2-3061.** The resolver was already correct for
first-time bootstrap — credentials stored, account chosen afterwards, the way Google Ads
works — and `MetaAdsConnectionConfig` no longer declares `Required("account_id")`. Closing it
was not a one-line loosening: an empty account id had to be tagged first, or a Meta connection
parked mid-bootstrap would fail `Dispatch` with an error nothing classifies — the caller would
learn that the campaign did not launch, not that the reason is a choice they have not made.
`requireMetaAccountID` supplies that tagging. Note the shape of that answer: campaign create is ASYNCHRONOUS (`design/brief.go`
answers `StatusAccepted`), so no error of any kind surfaces as a 409 — `docs/api-catalog.md`
records the same split for Google Ads. Since issue #208 the reason DOES reach the polled job
result, as a classification only: `DispatchFailureMessage` (`internal/service/dispatch_failure.go`)
reports this as "this project's meta-ads connection cannot be used as configured (reason:
account_not_selected); nothing was sent", never quoting the error. The synchronous 409 that
names the missing account belongs to `ToggleStatus` and `ReadMetrics`, and neither needs
anything here: both target the campaign node by id and document that they need no account id
(`internal/dispatch/meta.go`), so they already work on an account-less row. `Dispatch` is
therefore the only exit tagged, and what the tagging improves is the dispatch-failure LOG LINE —
the orchestrator splits on the reason before collapsing the result, so `account_not_selected`
reaches an operator reading logs and no caller-facing surface at all. `internal/bootstrap` records
the same for the system row. Delivered by LFXV2-3061.

**The unmarshal cause on the decrypted blob is DROPPED, not wrapped.** It is the only value in
the resolver derived from decrypted plaintext, and this error is logged and, on the not-usable
arm, described to the caller. Today's `encoding/json` happens not to quote the offending bytes
for a struct of string fields, but that is a behaviour rather than a documented guarantee and
it does not hold for every field type. `TestMeta_ListAccounts_UndecodableBlobDropsTheUnmarshalCause`
asserts the error text EXACTLY, against the two sentinels plus the resolver's own project context
(`": meta credentials for project proj are not valid JSON"`) — that suffix is built from the
project id, never from plaintext. Equality is the binding form: asserting merely that the text
does not contain the secret would pass with the cause appended.

**Known-bad accounts are returned, not filtered.** Disabled, unsettled, pending-review,
pending-settlement, grace-period and closed accounts come back with the reason in the label
(`"LF Events (disabled)"`). This is a picker: dropping them answers "your token reaches no ad
accounts" about an account sitting right there. The label reuses
`inactiveAccountStatusLabels`, the same map `CreateCampaign`'s preflight refuses on, so the
picker and the create path cannot disagree about which accounts are known-bad. `account_status`
0 means the field was absent, which is not a claim of disabled, and gets no label.

### Google Ads: manager mode, discovery and the bootstrap lifecycle

This section is Google-Ads-specific, and the two after it alternate again — `### Meta: the same
bootstrap shape`, then `### Google Ads: the manager hierarchy`. The material was written as one
narrative when Google Ads was the only implementation, so provider changes fall MID-SECTION and
each one needs its own heading rather than a single split at the top.

That is what made this hard to get right: the first attempt added `### Meta` above and assumed
everything after it was Meta's; the second reopened Google Ads here and assumed everything after
THAT was Google's. Both are wrong in the same way — the boundary is wherever the subject changes,
not wherever a heading was last placed. Reading the rendered heading sequence catches it; a diff
of the inserted lines never will, because every inserted line is correct in isolation.

The manager-id check is duplicated on purpose. `Client.validateLoginCustomerID` still validates it
(the backstop for every other caller), but it does so inside the same call that talks to Google, so
by the time it fires the error is indistinguishable at this boundary from a genuine upstream
failure. `storedCustomerIDRE` in `internal/dispatch/googleads.go` therefore checks the STORED value
where it is READ, not where it is used — the check has to happen while the answer is still
classifiable. The two regexps must stay in step.

The Google Ads implementation goes via `Client.ListAccessibleCustomers`, which branches on mode
before it issues any request. In **direct mode** (no `login_customer_id`) it reaches
`customers:listAccessibleCustomers`. That endpoint is **account-agnostic** — it has no
`customers/{id}` path segment, unlike every other Google Ads call — and it is sent with a nil body
(so no `Content-Type`) and `idempotent=true` (a pure read, so retrying a 429 cannot double-apply
anything). In **manager mode** (`login_customer_id` configured) the flat endpoint is skipped
entirely: the call returns through `expandManagerHierarchy` first
(`internal/platform/googleads/client.go:1025-1027`), because a flat read whose rows are never
consumed could only add a way for discovery to fail.

**Discovery runs without an account id, deliberately, at both layers.** The call is
account-agnostic: it asks which customer ids the CREDENTIAL reaches, so an account id is not
a narrower version of the question, it is a different one.

Both lifecycles are now SUPPORTED. `GoogleAdsConnectionConfig` no longer declares
`Required("account_id")` (Meta joined it in LFXV2-3061, which added the `account_not_selected`
tagging its campaign create was missing — a credentials-first row needs both the discovery
endpoint and account-needing paths that name the missing choice), so
this endpoint serves BOTH re-pointing an existing connection ("which other customer ids does this
credential reach?") and first-time bootstrap:

```
POST   /projects/{id}/connection-google-ads          (credentials, no account_id)
GET    /projects/{id}/connection-google-ads/accounts (discovery)
PUT    /projects/{id}/connection-google-ads          (set the chosen account_id)
```

A connection in the intermediate state stays `status=active` and stores `account_id` as `""`.
That is not a loose end: `validateGoogleAdsCredentials` REFUSES a non-active connection, so any
"pending"-style status would make step two unreachable and dead-end the bootstrap it exists to
serve. `active` says the connection is ENABLED for credential-based operations, NOT that the
credentials were verified — nothing on the WRITE path verifies them, so an active row can hold
material the platform will reject. Verification exists, but only on demand: the `test-<platform>`
endpoints call `ProbeConnection`, which checks the credential and the configured account against
the provider. Nothing runs them for you, so `active` still carries no claim about either. Readiness to run a campaign is `account_id` being non-empty, and the paths
that need it say so with `ErrAccountNotSelected`.

The two preconditions below were relaxed for the endpoint's own semantics rather than for the
stored value, which is why the design change above was all that bootstrap additionally needed:

- The dispatcher's `validateGoogleAdsConnection` demands a non-empty `accountID`. Discovery now
  routes through `validateGoogleAdsCredentials` (via `resolveGoogleAdsDiscoveryClient`) instead,
  which keeps every other check — active status, decodable blob, all four OAuth fields — so a
  discovery call against a stale or half-configured connection still fails as a *connection*
  problem rather than as an opaque error from Google.
- `Client.doRequest` validates `c.account.CustomerID` as digits-only. The account-agnostic paths
  call `doRequestValidated` instead, which is `doRequest` with the id precondition discharged by
  the caller. It exists ONLY so those paths can share one copy of the URL construction, header
  set, body bounding, retry gating, and `apiError`/`transportError` classification. The
  `login-customer-id` header is still attached and still validated (`validateLoginCustomerID`).

### Meta: the same bootstrap shape

**Meta shares the same bootstrap shape as of LFXV2-3061**, now that its own account-picker
endpoint (`GET .../connection-meta-ads/accounts`, LFXV2-3062) exists to complete it:
`MetaAdsConnectionConfig` no longer declares `Required("account_id")` either (`page_id` stays
required — it names a Facebook page the operator already controls, not something discovery
resolves). The credential-state checks that used to be inlined at each of `Dispatch`,
`ToggleStatus`, and `ReadMetrics` are now `resolveMetaCredentials`, a single helper in the shape
`validateGoogleAdsCredentials` established and `resolveRedditClient` adopted — active status,
decodable blob, non-empty access token, each
tagged with `domain.ErrConnectionNotUsable` plus its reason sentinel, and a `defer` that runs
every return path through `systemScoped`. That `defer` closes over a plain local bound once
(`conn := res`), NOT over the named return: every not-usable path returns a nil connection, and
`systemScoped` is a no-op on a nil receiver, so reading the named return there would silently
drop the system-row attribution from exactly the errors that need it. It deliberately does not check
`account_id`: that is `requireMetaAccountID`, called ONLY by `Dispatch`, right after credential
resolution, because campaign creation builds Graph paths as `/{accountID}/campaigns` and needs a
real account id (Meta has no discovery for `page_id`, the other prerequisite `Dispatch` checks).
`ToggleStatus` and `ReadMetrics` do NOT call it: both target an existing campaign by platform id
(`POST /{campaignID}`, `GET /{campaignID}/insights`) and never read `AccountConfig.AccountID` at
all, so requiring a selected account for either would refuse a perfectly servable pause/resume
or metrics-read on a connection whose account selection was later cleared via `PUT`.
`requireMetaAccountID` wraps an empty account the same way Google Ads does: `ErrConnectionNotUsable`
selects the status, `domain.ErrAccountNotSelected` supplies the `account_not_selected` reason
token, and it is matched before the general unusable-connection arm.

**A CONFIRMED default is the reason to reject this without discovery, not just the goal to
build toward it.** The Google Ads log entry documenting its own bootstrap states the general
rule as "an optional `account_id` and a discovery endpoint ship together or not at all" — the
worry being a connection an operator cannot finish from inside this API. For Meta specifically
that risk did not materialize: LFXV2-3062 (the discovery endpoint) was built as the deliberate
first half of this same two-PR sequence, so by the time `Required("account_id")` was dropped
here, the completion path already existed in review, and a generic `PUT
/connection-meta-ads` (every provider gets one via `connectionMethods`) lets an operator set
`account_id` manually even on a day the discovery PR is still queued behind reviewer bandwidth.

### Google Ads: the manager hierarchy

**A manager credential needs the hierarchy walked, because the flat list does not do it.**
`customers:listAccessibleCustomers` returns the accounts the authenticated user can act on
DIRECTLY; a `login-customer-id` header does not make it enumerate that manager's children. On an
MCC connection — the normal shape for agency-managed accounts — the flat list is therefore often
just the manager itself, and every child ad account the caller actually wants to pick is missing.
So when a manager id is configured, `listManagerClients` expands it with a `customer_client` GAQL
query scoped to the manager (`gaqlSearchForCustomer`, which takes an explicit customer id rather
than the client's empty one). Manager rows are filtered out of the result: a manager account
cannot hold campaigns, so offering one would let a caller select an account that fails at the
first create. Only `status = 'ENABLED'` clients are requested. Both narrowings belong to
DISCOVERY and not to the connection probe, which walks the same hierarchy unfiltered — see *Why
Google Ads is the one probe that does not check membership*. The expansion also supplies
`descriptive_name`, which the flat endpoint does not return at all — so labels appear only for
accounts reached this way. Without a manager id there is no hierarchy root to walk and the direct
list is the whole answer.

### Shared: credential resolution and decrypt classification

`creds.resolve` classifies each of its failure branches, and the splits are deliberate. A connection
row with an EMPTY credential blob is permanently unusable as it stands, so it carries
`domain.ErrConnectionNotUsable` (→ 400) alongside `domain.ErrCredentialsAbsent` for the reason
token — without that second sentinel the most trivially diagnosable state in the set logs as
`reason=unclassified`. Two branches do not:
`domain.ErrNotFound` means there is no connection at all (→ 404, and the caller should create one,
not edit one), and a repository failure is a genuine "try again later" (→ 503). Flattening either
into "not usable" would lose a distinction the service layer depends on.

**A decrypt failure is not one condition, and it splits again.** Only a blob the encryptor could not
even ATTEMPT to authenticate — `domain.ErrCredentialsMalformed`, for AES-GCM a ciphertext shorter
than a nonce PLUS the authentication tag (`Seal` appends `Overhead()` bytes to every message,
including an empty one, so anything shorter is provably truncated) — is proven bad ROW data, and
only that branch earns `ErrConnectionNotUsable` → 400. Getting that boundary wrong is not cosmetic:
a blob between the two lengths reaches `Open`, fails authentication, and is then classified as the
key condition below. A GCM AUTHENTICATION failure carries `domain.ErrCredentialDecryptionFailed`
instead: it means a wrong or rotated APPLICATION key, or tampering or corruption of that one row
(`internal/infrastructure/crypto/aesgcm.go` states both), and the tag check CANNOT distinguish them.
The blast radius therefore is not decided by the sentinel — a wrong deployment key fails every
project at once, one corrupted row fails only that row, and the COUNT of failures is what tells a
responder which. Reported as "not usable as configured" it would answer 400 to a whole deployment's
worth of operators, each told to go fix a connection that is fine, and would erase the 500 that is
the only signal a key rotation went wrong; answering 500 for one corrupted row over-escalates, which
is the recoverable direction. An unrecognized decrypt error takes the authentication path on
purpose: an `Encryptor` that proves nothing about the row must not be read as accusing it.

**Which defect it was is carried by a second sentinel, and the log line is why.** Alongside
`ErrConnectionNotUsable`, each stored-connection defect wraps one of
`domain.ErrConnectionInactive`, `ErrCredentialsAbsent`, `ErrCredentialsUndecodable`,
`ErrCredentialsIncomplete`, or `ErrProviderConfigInvalid`. The status is still decided by the one
sentinel; these only name the
reason. They have to be sentinels rather than message text because the service layer cannot log the
error at all: `validateGoogleAdsCredentials` detects the undecodable case by decoding the DECRYPTED
blob, and `encoding/json` quotes its input — a `*json.SyntaxError` names the offending character, a
`*json.UnmarshalTypeError` names the field being read. So that unmarshal error is **dropped, not
wrapped**: nothing a reader could act on is lost (the remedy is "re-save the credential", not "fix
byte 41"), and `errors.Is` over a fixed vocabulary carries the diagnosis with no payload attached to
carry secrets in.

The two decrypt sentinels are declared in `internal/domain` rather than in `crypto` because callers depend
on the `domain.Encryptor` PORT and never import the implementation; the port's doc states the
wrapping obligation, and `crypto`'s `ErrCiphertextTooShort` / `ErrDecryptionFailed` each wrap their
domain sentinel so `errors.Is` carries the classification across the layer without inverting the
dependency. Note the decrypt branches wrap BOTH a sentinel and the decrypt error (`%w: %w`), and
the service layer never returns that cause to a caller — but whether it LOGS it is a property of
the HANDLER, not of the resolver. On the campaign toggle and metrics handlers, as of LFXV2-3065,
neither arm logs it. Authenticated-decryption failure (`ErrCredentialDecryptionFailed` → 500)
previously logged the cause, on the reasoning that the error is constructed by the encryptor from
ciphertext and key material only; that holds for the SENTINEL, but the whole chain is what reaches
the log and `domain.Encryptor` is a PORT whose implementations may quote the ciphertext or key
material they failed on. Malformed ciphertext reaches `ErrConnectionNotUsable`, which these two
handlers answer with 409 (account discovery classifies the same sentinel as 400 for its own
caller); that arm has always suppressed the cause and logs `reason=credential_blob_malformed`
alone, because the conditions on it include one detected by decoding the DECRYPTED blob. Those two handlers
are pinned by `Test{ToggleCampaignStatus,GetCampaignMetrics}_DecryptFailureLogsNoErrorText`.
Account discovery (`internal/service/connection.go`) still logs the full cause on its 500 arm and
is not covered by those tests, so this is a per-handler property rather than a service-wide
guarantee — see `internal-service.md`.

### Shared: the credential resolver cache

`credsSource` caches DECRYPTED credentials (`credcache.go`), keyed by `(projectID, provider)`.
One cache is shared by every adapter built over the same connection repository and encryptor —
the eight constructors (`NewGoogleAdsDispatcher` … `NewAudienceBuilder`) each call
`newCredsSource`, so a cache allocated per `credsSource` would be eight private caches: reuse
would never cross adapters (HubSpot is resolved by both `HubSpotDispatcher` and `AudienceBuilder`),
the resident-plaintext bound would silently become eight times `credCacheMaxEntries`, and the
provider component of the key would be dead. Sharing is keyed on the `(repo, encryptor)` pair
rather than being process-global, because the same key means a different credential under a
different database or key.
Before it, every dispatch, toggle and metrics read re-decrypted the connection and rebuilt the
platform client — and each client owns its OWN OAuth token cache, so a dashboard polling metrics
performed a decrypt plus a token exchange per read, with no reuse even for the same project
seconds apart.

**The cache holds credentials, not connection rows, and that is what makes eviction unnecessary.**
Every resolve still issues `repo.Get`; the entry records the row `id` and `version` it was
decrypted from, and the cached value is served only when BOTH match the read that just returned.
Every mutating statement in `ConnectionRepo` bumps the version (`version = version + 1` in
`update`, `SetCredential` and `Delete`), so a rotated, re-pointed or revoked credential cannot
match and the entry is dropped.

The id is checked alongside the version because the version alone does not survive a reconnect:
`Delete` soft-deletes and `Create` INSERTs a fresh row whose version starts at the column
`DEFAULT 1`. A project that connected, dispatched once while still at version 1, disconnected and
reconnected a different ad account would otherwise present the same key at the same version and be
served the credential of the account it had just disconnected.

This is deliberately not an eviction-hook design. A hook is in-process, so it cannot evict on the
OTHER replicas — the pod serving the next request need not be the pod that handled the write, and
a revoked credential would keep being served elsewhere until a TTL expired. Validating against a
freshly read version removes that failure mode instead of bounding it: the write lands in
Postgres, which every replica reads, so the first resolve after a rotation misses on every replica
at once. There is no staleness window to defend and no shared cache store to operate. The cost is
one indexed single-row SELECT per resolve, which the service already paid.

The key is exact rather than conventional: migration 000001 creates
`uq_<provider>_connections_project ON <table> (project_id) WHERE status <> 'deleted'` on all seven
provider tables, so a project cannot hold two live connections for one provider. `Delete`
soft-deletes, leaving tombstones outside that index, so a reconnect is a new row — a new version
under the same key, which reads as a miss. The key carries the RESOLVED scope, so a project
running on the LF system fallback caches under `model.SystemProjectID` and can neither read nor
poison a project-owned entry.

**The credential cache alone does not remove the OAuth exchange; the CLIENT cache does.** A
token-minting platform client caches its access token on the instance, so a client rebuilt per
resolve re-mints the token however cheap the credential lookup became — measured at five
token-endpoint hits across five resolves. That is why `GoogleAdsDispatcher`, `RedditDispatcher`
and `MicrosoftDispatcher` cache the built client (`clientCache`). `TwitterDispatcher` is cached
too but for a DIFFERENT reason — X mints no token, and the shared state that matters there is the
write pacer (see the X/Twitter section below). All four are keyed and validated by the same
(row id, version) identity as the credential, so a rotation invalidates the client in the same
step. A client is exactly as
stale as the credential it was built from; validating it any more loosely would let a revoked
credential keep authenticating inside a cached token. Discovery paths are deliberately excluded —
Google Ads' builds an account-agnostic client with an empty CustomerID, and Microsoft's
`ListAccounts` builds a ZERO `AccountConfig` (no account AND no customer, because naming either
narrows the answer discovery exists to give), so caching it under the connection's identity would
let a discovery call and a dispatch call serve each other's client. Google Ads' adoption
owned-connection path is likewise excluded as a one-shot rather than the polling loop this exists
for.

**"Wired" is a claim about a provider; the bypasses are per-PATH, and Google Ads' CREATE path is
one of them.** `GoogleAdsDispatcher.Dispatch` builds its client inline with `googleads.NewClient`
rather than through `cachedGoogleAdsClient`, so a Google Ads dispatch burst re-mints an OAuth token
per campaign and gets no reuse at all. Google Ads is genuinely wired — but only on the
toggle/metrics entry point (`resolveGoogleAdsClient`, serving `ToggleStatus` and `ReadMetrics`).
Microsoft's create path is the opposite: `MicrosoftDispatcher.Dispatch` DOES go through
`cachedMicrosoftClient`. That asymmetry between the two providers is what made this omission
plausible for two tickets, and both behaviours are now pinned by tests —
`TestClientCache_GoogleAdsDispatchBypassesTheCache` and
`TestClientCache_MicrosoftDispatchUsesTheCachedClient` — so wiring the Google Ads create path fails
the first test and forces this paragraph and `clientCache`'s roster comment to be updated in the
same change. The full set of Google Ads `googleads.NewClient` construction sites is three:
`Dispatch` (bypass), `googleAdsClientFor` (reached BOTH through `cachedGoogleAdsClient`, which is
the cached toggle/metrics path, and directly through `resolveOwnedGoogleAdsClient`, which is the
adoption bypass), and `resolveGoogleAdsDiscoveryClient` (bypass).

**Sharing one client instance across concurrent callers is a per-client property, verified per
provider rather than inherited.** Every cached client guards whatever it writes after construction
with a mutex and stashes no per-call state on the receiver, so the instance is safe to share. For
X that state is only the write pacer's next-slot instant, under the client's own `writeMu`. For Google Ads and Reddit that is the token cache plus its in-flight refresh handle, under
one mutex. Microsoft has TWO locks and the count matters: `tokenMu` for the token cache and its
refresh handle, and the separate `geo.mu` for the parsed geo-locations snapshot and its in-flight
fetch — separate because a token refresh is a small JSON round trip while a locations refresh is a
multi-MiB download, and one lock would let a slow file fetch stall every token read. Caching the
client is also what made that geo cache SHARED state: it now spans creates for one connection
rather than living and dying with a single `Dispatch`. Microsoft needed the check most: it is the client with multi-customer discovery, so a
`CustomerID` that VARIED per caller would have made a shared instance serve one caller against
another's customer. It does not — but not because the id is request-local. The configured customer
is held ON the receiver in `c.account.CustomerID`, and `doCustomerRequest` reads that field rather
than taking a customer argument. Sharing is safe because `c.account` is an immutable
`AccountConfig` fixed at construction and the cache key pins the connection row id and version, so
every caller of a given cached client is a caller for that same customer. The genuinely
per-customer path is `accountsInfoForCustomer`, whose `ListAccounts` client is built with a ZERO
`AccountConfig` and deliberately bypasses this cache. A future provider whose client stashes
MUTABLE per-call state must NOT be wired to this cache without changing the client first.

**Meta and LinkedIn were wired in the second wave of LFXV2-3033**, on their TOGGLE and METRICS
paths only. Their earlier deferral was procedural — open PRs owned those files at the time
(cs#148, cs#152, cs#158) — and those PRs have since merged, so the stated reason was gone and each
was wired after its own safety analysis (recorded on the `clients` field in `meta.go` and
`linkedin.go`). Meta's client is IMMUTABLE once built, which is stronger than the mutex-guarded
property Reddit and Microsoft rely on; LinkedIn's mutable token state is written exclusively under
`c.tokenMu`, never held across the network call. Their `Dispatch` paths stay UNWIRED on purpose:
Meta's create client carries a fuller `AccountConfig` and LinkedIn's a `RuntimeConfig` with
per-request targeting, so the client VARIES per call under a cache key that does not.

**X/Twitter was wired in the same wave, and its entry RETIRES a reason this section used to state
as technical.** The old wording said X "documents its client as safe for SEQUENTIAL use only, so it
must not be shared across concurrent callers" — which reads as memory unsafety, and is why the
wiring was deferred for weeks. It was a misreading of the package doc. `twitter.Client` had NO
mutable receiver state: every field was written once at construction and only read afterwards, and
the package contained no mutex because the struct never needed one. The real constraint is a RATE
LIMIT — X enforces 1 write-request/sec per ACCOUNT — and the hazard ran the OPPOSITE way to what
the note implied. NOT sharing was the unsafe option: `pace` was a blind per-call sleep, so two
concurrent dispatches holding separate clients each paced themselves and together issued ~2
writes/sec against a money-spending path. `twitter.Client.pace` now reserves write slots under the
client's own `writeMu`, bounding the rate per instance, which makes SHARING the precondition for
the budget being enforceable rather than a risk. Reads never call `pace` and stay concurrent, since
they do not spend the WRITE budget — X's read endpoints have their own limit windows, which the
shared 429 backoff in `doRequestAbs` covers for GETs exactly as it does for writes. The pacer also
covers the 429 RETRY path: a retried write takes a fresh slot, since the backoff sleep is not
itself a reservation and a retry is by definition issued while already throttled.

`TwitterDispatcher`'s create, toggle AND metrics paths all resolve through `cachedTwitterClient`
and share one entry — toggle and metrics via `resolveTwitterClient`, which returns it — unlike
Meta and LinkedIn, whose create paths are excluded, because X's create client
carries the same `AccountConfig` as its toggle client and so does not vary per call. Its
`ListAccounts` discovery client keeps a ZERO `AccountConfig` and bypasses the cache for the same
reason Microsoft's does, and being read-only it issues no write and needs no share of the write
budget.

**The X bound is per CLIENT INSTANCE, not per ACCOUNT.** The cache is keyed by project +
connection row, and migration 000001 makes a connection unique only WITHIN a project, so two
projects pointing at the same X ad account get separate pacers — as do separate replicas, and a
client replaced by rotation/TTL/LRU while a caller still holds its predecessor. It removes the
common case — a burst of concurrent dispatches for one project — and leaves the residue to the 429
backoff in `doRequestAbs`. A limiter keyed by X account with a lifetime independent of the client
cache, plus cross-replica coordination, remains LFXV2-2665. The pacing bound is pinned by a
CONCURRENT test asserting both admission spacing and real elapsed time — a sequential test cannot
distinguish a per-call sleep from a rate bound, and a spacing-only test cannot distinguish a real
wait from bookkeeping, which is precisely how the original defect survived.

"Rebuilds a client" is still not "re-mints a token", but the two come apart per provider and, for
LinkedIn, per CREDENTIAL SHAPE. **Meta** never exchanges — it holds an already-minted bearer token
and mints nothing at construction or after — so its win is allocation only. **X** signs each
request with stored OAuth 1.0a credentials and also mints nothing, so its win is neither allocation
nor a token round-trip but the shared write pacer above. **LinkedIn depends on the shape**: a
refresh-capable connection exchanges on the FIRST request of every new client, because no
access-token expiry is persisted and the injected-token branch that would skip it is dead
(`internal/platform/linkedin/token.go`), so caching saves a real token round-trip there exactly as
it does for Google Ads and Reddit; only a bearer-only connection reduces to allocation. The wiring
tests assert client IDENTITY rather than a token hit count because identity holds across all those
shapes, whereas a count pins only the fixture's shape.

Client construction is COALESCED per identity, not merely cached. A cold key under a burst is the
case the warm-key reuse does not cover: N callers all miss, each builds its own client, and each
mints its own token from its own instance cache — measured at 16 exchanges across 16 concurrent
callers, i.e. a cold key behaved as though there were no cache at all. That is the shape a
dashboard produces when several panels load at once or a pod restarts.

**Three properties of these tests were asserted before they were exercised, and each needed a
compiling mutation to expose.** They are recorded here because the shapes recur:

* A probe reached a base URL the fixture did not stub. `microsoft.Client` splits its API across
  three hosts, an un-overridden origin falls back to the PRODUCTION default rather than failing,
  and the probes discard their API error — so the Microsoft cache tests dialled
  `reporting.api.bingads.microsoft.com` on every run while passing, with the cache assertions
  resting on a live network error. The guard is a dialler that refuses non-loopback addresses, not
  a timing assertion.
* A bookkeeping mutex held across the probe (`mu.Lock(); defer mu.Unlock()` before the call) made
  the 16-caller `-race` burst run strictly serially. Deleting the production-side locking from
  `reddit.Client.refreshToken` left it passing; the lock must cover only the shared appends.
* The cache tests all drove `resolveMicrosoftClient`, so `Dispatch`'s own construction line was
  unbound — reverting it to a direct `microsoft.NewClient` kept the whole suite green. The binding
  assertion is the token COUNT across two dispatches of an unchanged connection.

**The TTL bounds memory residency, not staleness.** Correctness comes from the id+version check;
the 5-minute TTL and 512-entry LRU cap exist because entries hold plaintext, and an unbounded cache
would converge on every project's decrypted credentials resident for the life of the pod. It is a
SLIDING idle window refreshed on each hit, so a credential polled more often than the TTL stays
resident for as long as it is used — for the pod's lifetime in the dashboard case. That is
deliberate: continuous reuse is what the cache is for, and an absolute cap would force a
re-decrypt mid-poll without reducing exposure, since the credential is in memory throughout
either way. What the window bounds is a credential that has stopped being used.

Concurrent misses are coalesced through `singleflight` keyed by `(project, provider, row id,
version)` — the same four components the cache entry is validated on, so a burst either side of a
rotation OR a reconnect cannot be served the other's plaintext — so
N simultaneous callers perform one decrypt. That is a decrypt guarantee only — each caller
receives its own clone and builds its own client, and the access token is cached on the client
INSTANCE, so collapsing the token exchange is the separate job of the client cache above (wired
into Google Ads, Reddit, Microsoft, X/Twitter and — on their toggle/metrics paths — Meta and
LinkedIn; what reuse SAVES still differs per provider, and rebuilding is not re-minting for Meta
or X — see the roster above, which is the single source of truth for who is wired and on which
paths).
The version in that
key is load-bearing: without it a caller that had read the ROTATED row could join a leader's
pre-rotation flight and receive the superseded credential. Callers each receive a shallow COPY of
the cached `resolved`, because `resolve` stamps `fromSystem` on the value it returns — a property
of how that call resolved, not of the credential. Sharing one pointer would both leak that
attribution across callers and be a write race. The copy is shallow deliberately: the plaintext
bytes and `providerConfig` map are read-only to every consumer (each adapter only unmarshals the
blob), so a deep copy would cost an allocation per resolve to defend a mutation nobody makes.

### HubSpot: email search, not account discovery

`HubSpotDispatcher.SearchEmails` implements `service.EmailSearcher`, a capability that sits
alongside `AccountLister` rather than inside it. The distinction is the point.

**There is no account to discover.** A HubSpot connection is scoped to the portal its
private-app token authenticates against — `Client.AuthenticatedPortalID` reads it back from the
token itself, not from the optional operator-supplied `portal_id`, which a credential swap
leaves untouched. So the question every ad platform's discovery answers ("which account may this
credential act as?") has no HubSpot analogue.

**What has no default is the TEMPLATE.** `Dispatch` stages an email by CLONING a caller-specified
source (`hubspotConfig.SourceEmailID`, required, no default), so without a way to find one the
channel cannot be driven from a UI at all. That is a per-campaign choice travelling in the
dispatch config, not a per-connection one stored on the row — which is why `MarketingEmail` is
its own model type rather than a reuse of `AccessibleAccount`. Sharing the type would only make
two unrelated lifetimes look interchangeable.

**The status mapping IS shared, deliberately.** `classifyDiscoveryError` was lifted out of
`listAccounts` unchanged so both endpoints answer 404/400/500/503 from one switch — the helper's
own contract is that a provider gets the judgements reasoned about there or none of them, and a
second copy is where one of them quietly diverges. Only the operation noun differs, carried by
`accountDiscovery.operation`: telling a caller who searched for an email template that "account
discovery could not be completed" describes an operation they did not perform.

One arm is NOT shared. A dispatcher with no `EmailSearcher` yields `ErrEmailSearchUnsupported`,
a separate sentinel from `ErrAccountsUnsupported`, because the two capabilities are genuinely
independent: HubSpot searches emails and has no ad accounts, while the ad platforms that
implement `AccountLister` are the reverse — Google Ads, Meta, LinkedIn and Microsoft as of
LFXV2-3064, plus X as of LFXV2-3319. Reddit implements neither capability, its client having no
`ListAdAccounts`. Folding the two sentinels into one
would make "this platform cannot do X" ambiguous about which X.

**The `AccountLister` roster is pinned by a test rather than restated in prose, and the reason is
worth reading before adding another enumeration.** The set has moved four times (Google Ads, then
Meta under LFXV2-3062, then LinkedIn and Microsoft under LFXV2-3064, then X under LFXV2-3319), and
each move left a member list somewhere describing the previous world. `internal/bootstrap/sysacct.go`
carried a comment that had been "corrected three times, each correction falsified by the next
ticket"; LFXV2-3319 falsified it a fourth time and simultaneously left
`docs/knowledge/kubernetes/ruleset.md` naming `twitter-ads` among the providers "whose clients have
no `ListAdAccounts`" while its companion `httproute.md` was updated.

`TestAccountListerProseMatchesTheInterface` (`internal/dispatch`) derives the roster from
`service.AccountLister` by type assertion and fails when the HTTPRoute template or `ruleset.md`
disagrees with it. It also fails if the sentence it binds to disappears, so a doc restructure
cannot turn it into a check that passes forever.

**What is deliberately NOT derived: the second eligibility half.** `accountDiscoveryProviders` (the
bootstrap CLI's credentials-first gate) needs both halves — discovery AND a create path that names
the missing choice with `ErrAccountNotSelected`. The second is a call-graph property, "does
`Dispatch` itself call the tagging validator", and every dispatcher including Reddit mentions that
sentinel, so no grep or reflection separates LinkedIn (tagged in a resolver `Dispatch` never calls)
from X (whose `Dispatch` calls the validator itself). `TestAccountDiscoveryProvidersIsASubsetOfAccountListers`
therefore pins only the invariant that survives — every member holds the first half — and
deliberately does not assert equality, because the sets are unequal on purpose and forcing that
judgement to be relitigated as a test failure is what produced the serial corrections. Since issue
#181 (which admitted Microsoft) its candidate roster is itself derived: it walks
`model.AllProviders()` filtered by `IsPaidAds()` and fails when a paid-ads provider has no entry in
its dispatcher table, so a provider added later cannot be left out of the lister set it checks
against, and it refuses a non-paid-ads member outright.

**Draft emails are returned, with their state — archived ones are absent.** Same reasoning as Meta's disabled
accounts: filtering the row the user is looking for answers "your portal has no such email"
about an email sitting right there. The caller gets `state` and decides — a DRAFT is the case
worth surfacing, since cloning an unfinished template is the mistake a picker can prevent.

Archived rows are a different matter and cannot be warned about at all: they are absent from the
result, so there is no row to carry a state. Anyone looking for one will not find it here, and
the endpoint has no way to say why — which is the honest limit of this contract rather than
something `state` can express.

**Phrase search (2026-11-25).** `SearchEmailsAnyPhrase` implements `service.EmailPhraseSearcher`
over `hubspot.Client.SearchEmailsAnyPhrase`: the template picker's brand-and-event scope, any of
several whole-word phrases in one walk. It shares `SearchEmails`' body (`searchEmailsWith`), so
connection resolution, the permission tag and the row mapping are identical by construction.

**List descriptions (`audience_describe.go`, 2026-11-25).** `AudienceExplorer.DescribeLists` reads
each requested list with its filters and renders it through `audience.DescribeList`. It names what
the rules reference within per-request budgets (`describeListNameBudget` 20 referenced-list names
via `listName`, `describePropertyBudget` 20 contact properties via `GetContactProperty`, and one
`ListEventDefinitions` read only when an event type outside `audience.KnownEventLabels` is
referenced, and one `SubscriptionDefinitionNames` read only when a rule filters on subscription
status); past a budget, or when a lookup fails, a rule renders with an id instead. A list that 404s is described as
`not_found` and any other read failure as `unreadable`, without failing the batch; the call
returns an error only when NO list could be read and a failure was not a 404, because then the
answer is about the connection. One deadline (`describeListsTimeout`, the same 25 s as `previewCountTimeout`)
bounds the whole request, reads and label lookups together: the client's timeout is per attempt.
A list the deadline leaves unread is `unreadable`, and a label it leaves unresolved falls back to
its id.

## Channel kinds: paid ads vs email

`model.ChannelKind` classifies each provider as **`paid-ads`** or **`email`** (`Provider.Kind()`,
with `Provider.IsPaidAds()` as the common shorthand). The distinction is BEHAVIOURAL, not
cosmetic: a paid ad channel CREATES a campaign that spends budget and can be paused/resumed
mid-flight, whereas the email channel STAGES a draft a human sends — no budget, no delivery
this service controls, nothing to pause.

HubSpot is the only email provider today. Branch on `Kind()` rather than comparing against
`ProviderHubSpot`, so a second email provider does not require hunting down every hardcoded
check. `Kind()` enumerates providers explicitly and returns `""` for an unclassified one, so a
newly added provider surfaces the omission instead of silently inheriting paid-ads behaviour.

Two places this shows up today:

- `dispatchableProviders` (container) spans BOTH kinds — email is dispatchable even though it
  is not an ad platform — which is why it is named for dispatch rather than "ad platforms".
  `logMissingDispatchers` logs each missing provider's kind so an operator can tell a missing
  paid platform (budget unspent) from a missing email channel (no drafts staged).
- The `ErrToggleUnsupported` 400 distinguishes the two reasons: email has no run state BY
  DESIGN, while an ad platform's toggle may simply not be wired yet.

See [internal/dispatch](../../../internal/dispatch).

### Applying generated copy to the staged draft

`applyEmailContent` writes the generated `subject` and `bodyHtml` onto the HubSpot draft after it
is cloned from the template. It is **best-effort and ordered**: subject first, then body, and
every failure is logged and swallowed rather than returned.

That is deliberate. The draft already exists and is the deliverable; failing the whole dispatch
because a subject patch 500'd would discard a staged email a human could still edit by hand. The
log lines say exactly what the operator is left with — "it keeps the template's subject" / "it
keeps the template's body" — so a draft that silently kept template copy is diagnosable.

It is also RECORDED: `applyEmailContentWithHero` reports whether the generated subject AND body
both landed, and the campaign result carries that as `contentStaged` (omitted when false). A
survey send workflow sends drafts without a reviewer opening each one, so it refuses a draft
without the flag rather than send the template's copy
(`TestHubSpot_AFailedSubjectIsNotRecordedAsStagedCopy`).

The dispatcher chooses the draft's layout from the brief: `emailLayoutFor` returns
`hubspot.LayoutSurvey` for a brief whose delivery type is `survey` and the event layout otherwise,
and the one choice is carried to the A/B variant so the two halves of a test cannot differ. For a
survey brief it also runs `surveyCopyWarnings`, an ADVISORY check that the generated body states no
percentage, calendar date, or question or minute count that the brief's `event_details.sourceText`
does not contain. Tags are stripped first, so a `line-height:160%` is not a claim, and a
non-breaking space reads as a space. Month spelling is not compared; a year is compared only when
the copy states one: "April 30" is backed by the day alone, but "April 30, 2028" needs that date in
2028 in the source, so a deadline moved a year is reported. The source is
read with the SAME patterns as the body and the two are compared as claim keys (`claimKeys`), never
as raw text, so the patterns decide where a figure starts and ends: a full stop or a neighbouring
number ("open. 9 questions", "2026 9 questions") is not read as part of a figure, and a decimal is
read whole ("8.5 minutes" is not "5 minutes", and a source's ".5%" does not back "5%"). A key is the figure, spelled one way ("3.50" is
"3.5"), or `lower~upper` for a range, plus the unit in the singular. So a "5%" is not backed by
"35%" or "3.5%", "35%" is not backed by the range "3-5%", "5-15 minutes" is not backed by "10-15
minutes", while "10–15", "10 - 15" and "3%-5%" equal "10-15" and "3-5%", and a "3-minute
questionnaire" backs "3 minutes". A source range also backs each of its ends ("10-15 minutes"
backs "15 minutes"); a copy's range is backed only by the same range. Variant B's body is checked in the same pass as
A's, so one list covers both halves of an A/B test. Findings join the dispatch warnings that reach the job-poll
response, never a failure, capped at five, and built only from what the patterns match so no model
free text enters a persisted field.

The body write targets the **first rich-text block in the draft's LAYOUT READING ORDER**, and
refuses when the draft has no rich-text block at all — or when it has no LAYOUT. "First" comes
from `content.flexAreas`, the drag-and-drop layout tree — the only place a draft records the order
its blocks appear in. Nothing else can stand in for it: the widget map is a JSON object, so Go
randomises its iteration order, and the per-widget `order` field is absent on every drag-and-drop
template observed.

The second refusal is the one that is easy to miss, because the draft looks perfectly writable.
A CLASSIC (non-drag-and-drop) template carries no flexAreas, so `GetEmailHTMLWidgets` places
nothing and returns every block in sorted key order — deterministic, but unrelated to where the
blocks appear. `blocks[0]` is then whichever opaque module id sorts first and is as likely the
unsubscribe footer as the lede, so writing there overwrites template furniture with the operator's
copy while logging it as "the first block". Each block carries `Placed` for exactly this
distinction, and the write requires `blocks[0].Placed` rather than trusting the index; without a
layout there is no top of the email to speak of, and the draft keeps its template body.

This replaced a guard on the draft having **exactly one** rich-text widget, which refused any
template with two or more (logged at INFO, not an error) on the reasoning that there was no way to
know which block the body belonged in. The reasoning was sound and the premise was wrong: a real
LF template carries roughly nine rich-text blocks, so the guard fired on almost every one and
silently discarded operator-approved copy — the generated body never reached the draft, and
nothing surfaced as an error. Reading flexAreas answers the question the guard could not, so the
refusal is no longer needed.

Widget identity is the **presence of the `body.html` key**, not a non-empty value. An image or
divider module decodes into the same body struct with an empty HTML string, so counting
object-bodied modules made the ordinary template — one rich-text block plus a header image —
report two widgets and decline the write.

### A newsletter issue keeps its previous issue's header and footer

A `newsletter` brief does not get the full rebuild. Its clone source is the brand's previous
issue, and the rebuild replaces the whole widget tree and writes the standard Linux Foundation
Events footer, so another brand's newsletter came out with LF's social links, LF's "sent by" line
and the stock footer module in place of its own. `applyNewsletterContent`
(`hubspot_newsletter.go`) writes the issue with `hubspot.Client.ReplaceEmailBodyKeepingChrome`
instead, which keeps the header and the footer run and replaces only what sits between them.

Six things follow from that, each decided in `Dispatch`:

- **No footer to keep is a fallback, said out loud.** When the clone places neither a social nor a
  footer module, the replace returns `hubspot.ErrNoBrandChrome` having written nothing, the issue
  is applied by the full rebuild (the leading header image re-used as the hero, as before), and the
  job result carries a warning that the draft has the standard footer.
- **A kept header that looks issue-specific is a warning, never a drop.** `headerLooksIssueSpecific`
  flags a header image whose alt text, file name or link names a month or a year (a monthly banner
  linking to that month's post). The image is kept either way: a wrong guess must not remove a
  brand's logo. HubSpot's own upload timestamp in a file name is not counted as a date.
- **This issue's own header image replaces the kept one in place.** A hero the config names
  (`heroAssetId`, a stored creative asset, or `heroImageUrl`) used to be uploaded and then
  discarded, because the chrome writer took no image. `applyNewsletterContent` now passes the
  hosted URL with `heroImageAlt` and `heroLinkUrl` as `ReplaceEmailBodyInput.HeaderImage`, which
  is written into the module the brand's header already has (its section and settings kept) or,
  for a previous issue that opens with text, as one image section ahead of the content.
  `KeptChrome.HeaderReplaced` then suppresses the issue-specific warning above: the header is
  this issue's own, whatever its file is called. No header supplied keeps the previous issue's.
- **The previous issue's body images are kept in their slots, and this issue can fill them.**
  `hubspotConfig.bodyImages` (`hubspotBodyImage`: `imageUrl` or `assetId`, `alt`, `link`; at most
  `maxBodyImages`, newsletter only) names this issue's own image per slot. For a newsletter with
  `bodyHtml` (the only write that has slots), stored assets are
  resolved PRE-CREATE by `resolveBodyImageAssets` (`hubspot_body_images.go`), under
  `resolveImageAsset`'s rules, the same ones `heroAssetId` takes. One asset is resolved, held and
  charged against the shared memory budget ONCE, keyed by its canonical uuid, however many slots
  name it (in whichever spelling) and whether or not the hero names it too, as `meta.go`'s
  variants are; `hostBodyImages` then uploads each asset once (bytes through `UploadImageBytes`,
  a URL through `UploadImage`; a slot naming the hero's asset reuses the hero's hosted copy) and
  `applyNewsletterContent` passes the hosted images as `ReplaceEmailBodyInput.BodyImages`, so
  the chrome writer keeps every slot's previous image unless this issue supplied one
  (`internal/platform/hubspot/content_images.go`). A slot whose image could not be hosted keeps
  the previous issue's and is reported by number (`bodyImageFailureWarning`); slots still holding
  the previous issue's images draw one warning (`keptBodyImagesWarning`) so the operator replaces
  them in the editor. Any other email, and a newsletter with no `bodyHtml`, ignores `bodyImages`:
  its asset ids are not checked and nothing is loaded or uploaded for them. The A/B variant takes
  the same images, against the same slots (see the variant below).
- **Links are staged as written.** `tagEmailLinks` is skipped for a newsletter unless the config
  names a `utmCampaign`. The parameters it adds are the LF Events convention
  (`utm_medium=LF-Events`), which the warehouse's channel reporting keys on; applied to a brand's
  newsletter it would file its clicks under LF Events. With a named campaign it tags only the
  modules this dispatch's writes put in the draft (`KeptChrome.ContentKeys`, returned by
  `applyNewsletterContent` and `createNewsletterABVariant`), never the kept footer's links. Not a
  `staging_` prefix: an image kept from a previous issue this service staged carries one too.
- **An A/B variant keeps the chrome too, and the issue's slots.** A newsletter's variant is created
  (`createABVariantOf`) from the clone BEFORE the issue's content is written, so it is a copy of
  the previous issue, exactly what the issue's own write starts from. `createNewsletterABVariant`
  (`hubspot_newsletter.go`) then gives it the issue's write (`newsletterBodyInput`: the same header
  image, slot images and button) between the kept header and footer, with `subjectB` as one
  settings patch (the issue's subject when `subjectB` is blank: the variant starts as the previous
  issue, so a preview-text-only or body-only test would otherwise keep last issue's subject), and
  `bodyHtmlB` / `previewTextB` where set, the issue's otherwise. A variant whose subject or content
  write fails still exists, may hold the previous issue's copy, and is kept in the result for
  repair with `newsletterVariantUnfinishedWarning`; the footerless fallback's rebuild of the
  variant reports the same way. Created after
  the issue, it was a copy of the staged issue, whose slots the issue's body had already dropped
  or reordered, so `[Image N]` resolved to other images and variant B could lose or swap images
  variant A had, even when only the preview text differed. Never the full rebuild, which would
  give variant B the standard footer the clone was spared. When the previous issue has no footer
  to keep, the variant (still created first) gets the same full rebuild as the issue, with B's
  subject, body and preview text where set. Link tagging treats the variant as it does the issue:
  not at all without a named `utmCampaign`, and then only the modules its write put there.
- **The previous issue's recipient settings are stated, not left to HubSpot.** Beside its lists
  an email keeps two settings: "Don't send to unengaged contacts" (`to.suppressGraymail`) and the
  send-frequency cap (`to.limitSendFrequency`). A clone starts with HubSpot's default for the
  first (on), and the send-list write is a complete `to` object, so every staged draft had it on.
  Each of the five brand newsletters read in the LF portal on 2026-11-25 was sent with it OFF: the
  next issue, on the same lists, would have reached fewer subscribers than the one before, with
  nothing on the page to say so. `newsletterSendSettings` reads the two from the issue being
  cloned (`hubspot.Client.GetEmailSendSettings`) and `Dispatch` writes them in the same PATCH as
  the lists (`SetSendListWithSettings`). A setting the previous issue does not report is not
  written. Best-effort, with a warning in the job result in two cases: the read failed (the draft
  is staged on HubSpot's defaults), or HubSpot's answer to the write reports a different value
  than the one stated (`sendSettingsKept`). Every other email leaves both to HubSpot, as before:
  its template is some earlier send, not a statement about this one.

A newsletter staged WITHOUT copy (`bodyHtml` is optional, though the UI does not allow it) is left
as cloned: only the subject is set, and the job result warns that the draft still holds the
previous issue's content. It used to fall through to the full rebuild, and borrowing the clone's
logo as the hero (or a button) was enough to trigger it, which dropped last issue's body and
replaced the brand's footer with nothing to put in their place.

Tests: `hubspot_newsletter_test.go` (the kept layout, the event-email control, the fallback, the
header warning, the A/B variant under the kept chrome (subject and preview text; subject alone),
the link tagging in both directions, the issue staged without
copy, and the recipient settings:
kept, not invented, the event-email control, the unreadable read, the answer that disagrees).

### Which sent emails are a brand's newsletter issues

`BrandNewsletters` and `NewsletterBrands` (`audience_newsletters.go`) count an email only when
`isSentIssue` holds: LastSent's gates (a state that means it went out, not a future send), and
neither of the two other things the LF portal also names "newsletter". An AUTOMATED email is a
sign-up form's follow-up ("... - Newsletter Form - Thank You"); two of them listed "LF Standards"
and "Zephyr" as newsletter brands, and such an email has no send list to reuse. A send whose own
name marks it as a test, in brackets ("(Marketing Ops Test)", "[TEST]"), was published to a test
list; as a brand's latest issue it would have made that list the next issue's audience. "A/B test"
outside brackets is a real issue and still counts. Test: `audience_newsletters_issue_test.go`.

`IsSentBrandIssue(email, brand, now)` is the same two rules as one predicate (`isSentIssue` and
`IsBrandNewsletter`), exported for the one caller outside this package: `service`'s
`EmailReferenceSource` uses it, through a gate `internal/container` passes to its constructor, to
check an email id a brief NAMES as a reference before reading its body. The id is caller-supplied, so it has to be one
the picker could have offered.

`NewsletterBrands` and `BrandNewsletters` share one walk, `newsletterWalk`: the portal's most
recently updated emails, read up to the walk's scan bound (`SearchEmailsMatchingBounded`) with the
name rule alone as the predicate, and cached per project as
`cachedNewsletterWalk` (the matched rows, whether the walk was bounded, and the brand listing
`newsletterBrandsOf` derives from them). On a large portal the walk always stops at its bound, so
the listing is the brands with a RECENT newsletter, which is what the published contract says. It
logs when the walk was bounded, and a bounded walk that yielded no sent issue at all is
`ErrSearchIncomplete` (not cached), because that empty list cannot be told from an unread portal.
The cache is keyed by project but bound to the connection it was read with
(`hubspot.Client.CredentialFingerprint`, a short hash, never the token): the connection is
resolved before the cache is consulted, so a project that connects its own portal, replaces it, or
falls back to the shared one does not keep getting the previous portal's brands. The rows are
cached, not just the brands, because `BrandNewsletters` used to walk the portal AGAIN for a brand
the picker had just matched (the larger half of a 30-40 s wait on the LF portal). The two callers
accept different ages: `NewsletterBrands` (the dropdown) reuses a walk up to `newsletterBrandsTTL`
(15 min); `BrandNewsletters` only up to `newsletterIssuesMaxAge` (2 min), because its newest row
is the issue the next one is cloned from. From a 15-minute walk, an issue sent after the walk would
still be offered its predecessor as "the previous issue", with that issue's audience, header and
slots. Two minutes keeps the dropdown-then-brand reuse the shared walk exists for.

`BrandNewsletters` then selects the brand's sent issues from the cached rows and reads what the
walk cannot say, side by side rather than one row at a time (`readSendDates` and the per-row
`newsletterRow` in `audience_fanout.go` / `audience_newsletters.go`, an `errgroup` of
`hubspotFanout` = 4, each slot written by one goroutine; order is kept, a failed list read still
marks its row `ListsUnavailable`, a future authoritative date still drops it). The authoritative
send-date read covers the `newsletterShortlist(candidates, limit)` candidates: the newest dated
`limit` plus two of headroom, and every candidate the walk left undated (those are the only rows
that read can move), taken as two groups and capped together at `maxSendDateReads`. One prefix of
the projected order did not do it: undated rows sort last, so the cut kept the dated head and
dropped an undated row that was in fact the newest send, and an older issue became the clone source. The headroom is two, not LastSent's twelve, which read
fifteen issues to return three. The newest issue's draft is read ONCE (`hubspot.Client.NewestIssueHints`) for both
its `SourceURL` (the site its links name most, sub-sites counted together by registrable domain —
`registrableDomain`, `publicsuffix.EffectiveTLDPlusOne`, so training.linuxfoundation.org is
linuxfoundation.org while alpha.co.uk and beta.co.uk stay two sites; the last two labels made every
co.uk site one and let them outvote the issue's own .org site, 2026-12-31 — as that site's blog
index when it links to one there; another site's blog post never decides it, `newsletterSourceURL`),
its `HeaderImage` (the image above
its first text block, which the next issue keeps unless replaced) and its `BodyImages` (the
images between header and footer with their position among the text blocks: the next issue's
image slots, `body_images` on the row), in the same group. The whole
read runs under `brandNewslettersDeadline` (90 s) so a stuck portal fails before the BFF's 120 s
cutoff. Tests: `audience_newsletters_walk_test.go` (one walk for brands then issues, the
shortlist arithmetic on dated and undated portals, overlapping reads, the one draft read and its
hints, a failed read still marking its row).

`DescribeLists` reports a connection error when NO list could be read and any failure was not a
404. A missing list is an answer about that list, not proof the credential works: counted as one, a
batch of a missing list plus a refused one came back `200` with nothing readable in it.

### A/B test pre-check (`PreflightCreate`)

`HubSpotDispatcher.PreflightCreate` is the HubSpot implementation of the optional
`service.CreatePreflighter` capability (see "Create pre-check" in
[internal/service](internal-service.md) for the orchestrator side). It exists for exactly one
request shape: `hubspotConfig.abTestEnabled` on a source email that sends "based on recipients'
time zones".

HubSpot does not allow an A/B test on such an email: `ab-test/create-variation` answers HTTP 400
for it. The send mode is a property of the email and `CloneEmail` copies it, so the TEMPLATE the
caller picked as `hubspotConfig.sourceEmailId` decides it. That is why the question can be asked
before anything is cloned.

Without the pre-check the failure was invisible. The variant stage in `Dispatch`
(`createABTestVariantWithHero`) is BEST-EFFORT by design, because the primary email is already a
complete campaign by then, so a non-2xx from HubSpot logs "could not create a HubSpot A/B test
variant; the campaign proceeds as a single email" and carries on. `doRequest` discards a non-2xx
body, so the log does not say why either. A user who ticked "A/B test" got one email and no
explanation. The refusal is still not raised from `Dispatch` itself: dispatch runs after the
`202`, so the most it could do is fail the polled job. Since issue #208 the job result is no
longer always the fixed `platform campaign creation failed`: `DispatchFailureMessage` (see
[internal/service](internal-service.md), "Dispatch failure reasons in the job result") echoes a
`domain.PreflightRefusal` verbatim and gives each other class a fixed sentence, but it still never
renders a dispatcher error's own text, on purpose (the upstream text can carry connection and
account ids). Google Ads errors are still not marked as pre-flight refusals, but they no longer
stay generic on the retained path: the adapter tags them with a create-outcome token and the
client now carries its HTTP status (see "Operator-safe pre-flight refusals" above). A dispatch-time refusal would
also arrive only after the caller had been told `202`, so the check runs on the synchronous create
path instead, where it answers before anything is queued.

What it does, in order:

1. Parses `hubspotConfig` out of the raw create config. A config that does not parse returns
   `domain.ErrPreflightNotApplicable`: `Dispatch` parses the same bytes and reports a malformed one
   as the job's failure, and saying so twice would turn one defect into two.
2. Returns `domain.ErrPreflightNotApplicable` with NO HubSpot call unless `abTestEnabled` is true
   and `sourceEmailId` is non-blank. Every create that does not ask for an A/B test pays nothing
   for the check, and the orchestrator records no upstream call for it (see "Create pre-check" in
   [internal/service](internal-service.md)). It is a distinct sentinel rather than `nil` because
   `nil` means "the type was read and is fine", which the orchestrator does record.
3. Resolves the project's HubSpot client (the same resolution `Dispatch` uses) and reads the source
   email's `type` with `hubspot.Client.GetEmailType`. It is a read: it never clones an email or
   creates a variant.
4. `LOCALTIME_EMAIL` (`hubspot.EmailTypeLocalTime`) logs at INFO and returns
   `domain.ErrABTestUnsupportedSendType`. An empty type logs a WARN and returns `nil`. Any other
   type logs "A/B pre-check passed" and returns `nil`.

Only the one known-bad type is refused, so a type this service has never heard of is not a reason
to block a create. A failure to RESOLVE the client or to READ the email is returned wrapped and
non-sentinel ("resolve hubspot client for the A/B pre-check", "read the source email type for the
A/B pre-check"); the orchestrator logs those and lets the create proceed, so the pre-check never
becomes an availability dependency on creating an email.

**Not yet confirmed against a live portal:** that the v3 single-email read returns a top-level
`type`. The values were taken from HubSpot's API enum and from a connector email-details read, not
from this service's own request. The pre-check is written to fail open if the field is absent, and
it logs the type it observed on every A/B request, so the first real A/B create on a local stack
is what confirms the premise.

### `hubspotConfig.HeroImageAlt` and the `hubspotUrl` Result-blob key

`hubspotConfig` (the HubSpot arm of the dispatch config) carries `HeroImageAlt`, forwarded
unchanged into `hubspot.RebuildEmailContentInput.HeroImageAlt` — see
[hubspot](internal-platform-hubspot.md) for what the platform package does with it (trims it,
falls back to a generic "Event banner" when blank).

`campaignFromHubSpot` builds the value persisted as the campaign's `Result` blob from a struct
that embeds `*hubspot.Email` alongside explicit `PortalID`, `HubspotURL`, `ABTestVariant` and
`Warnings` fields (`Warnings` is the hero-image warning list described below, under the key
`warnings`). `HubspotURL: e.AppURL` restates `hubspot.Email.AppURL` — tagged `json:"-"` on the embedded
type, so it would not otherwise serialize — under the real JSON key `hubspotUrl`. That is the only
reason the value survives into the persisted blob: `internal/service`'s
`hubspotURLFromResult` reads that same key back out to populate the polled job result's
`hubspot_url` field (see [internal/service](internal-service.md)).

### HubSpot hero failures are reported, not silent

`hostHeroImage` (`hubspot_hero_asset.go`) is the hero's one entry point: a stored creative asset the config
names in `heroAssetId` is uploaded through `hubspot.Client.UploadImageBytes`, else `uploadHeroImage` re-hosts
`heroImageUrl`. The asset is resolved by `resolveHeroAsset` PRE-CREATE, as `resolveMicrosoftImage` is: looked
up scoped to the brief, priced by `GetAssetSize` against `hubspot.MaxImageUploadBytes` before the bytes are
loaded, charged to the shared `AssetReserver` (bound by `registerDispatchers`, re-pointed by
`bindCreativeAssetSharing`), PNG or JPEG only; an invalid id, an unknown or oversized asset, a non-image or an
unconfigured store is a `PreflightRefusal` with nothing cloned, and the canonical uuid is written back to the
config so the snapshot never stores a caller spelling. The upload itself is best-effort like the URL path: a
refused upload is a warning in the job result and the draft is staged without the image: for a newsletter
`heroAssetFailureWarning` (the previous issue's header is kept), for any other email `heroAssetNoHeroWarning`
(the full rebuild has no header to keep, so the draft has no hero).

`uploadHeroImage` re-hosts the scraped hero in the portal file manager and stays best-effort: a failure leaves
the draft without a hero section instead of failing the dispatch. It now also returns an operator-facing
warning, built from `heroFailureReason`'s fixed vocabulary (format email cannot use, not an image, download
failed, too large, refused by the network guard, missing files permission, otherwise generic) and never from
the error text, which can carry upstream content. The network-guard refusal is classified by identity, FIRST
(`errors.Is(err, eventurl.ErrEventURLForbidden)`): the download path wraps every `client.Do` failure as
"download image from …: %w", and the guard's own text names none of the matched substrings, so a string match
reported a refused private or metadata address as a failed download, inviting a retry that fails identically. `Dispatch` stores the warnings in the campaign's Result blob
(`warnings`), the orchestrator reads them back with `hubspotWarningsFromResult` next to `hubspotURLFromResult`
at all three of `dispatchPlatform`'s call sites (fast-path reuse, claim-conflict reuse, fresh dispatch — each
pinned by its own `TestOrchestrator_*CarriesHubspotURL` test), and `GetJob` returns them as
`PlatformResult.warnings`. A campaign that asked for no hero reports none. The warning sends the operator
to the HubSpot editor: staging again reuses the stored campaign and its warnings, so it does not retry
the upload. The warning asks the operator to check the draft's banner rather than asserting it is absent: a failed upload can leave the template's banner in place.

## The system account is a connection row, not a second mechanism

A project that has connected no ad account of its own dispatches through the LF-owned system
account: an ordinary connection row at the reserved scope `model.SystemProjectID`
(`system:linuxfoundation`), not an `LFX_SYS_*` env block, because a system account needs exactly
what a project account needs — encryption at rest, an account id, provider config, a status, an
`If-Match` version, an `updated_by` trail.

**Only a genuine absence falls back, and that asymmetry is the whole safety argument.** A repo
error, an empty blob, a decrypt failure each mean the project HAS a connection needing attention,
and running its campaign on the LF account spends LF money on a request the project believed was
billed to itself. `resolveConn` is shared, so a failed FALLBACK lookup is not an absence either.

**And `ErrNotFound` is not by itself a genuine absence.** `Delete` SOFT-deletes
(`status = 'deleted'`) and `ConnectionRepo.Get` filters those rows out, so a project that
deliberately DISCONNECTED its ad account arrives at the fallback wearing the same sentinel as one
that never connected — and the branch above reads that as licence to spend LF budget on its
campaigns. Absence of a statement is what this fallback is for; a statement to the contrary is
not absence. `connReader.Disconnected` is the probe that separates them, and it sits on the
INTERFACE rather than behind a type assertion so a reader that cannot answer fails to compile
instead of silently inheriting the fallback the assertion's else-branch would give it. A probe
that ERRORS fails closed: an unanswered "was this disconnected?" is not a no, and failing open
there would restore the whole defect on any database blip.

**Origin and classification are two questions, and one sentinel cannot answer both.**
`ErrSystemConnectionNotUsable` answers "who must fix this" and only rides along with
`ErrConnectionNotUsable`, so a failure it does not classify — a blob that fails authenticated
decryption — reached the service layer indistinguishable from the same failure on the caller's own
row. That arm logs a project id at ERROR and asks whether one row or every connection is broken;
naming the caller sent whoever was paged to inspect a row that project does not have, and N
projects failing over ONE corrupt system row read as N failing rows, which is the deployment-wide
conclusion the arm is written not to assert. `ErrSystemConnectionOrigin` is wrapped onto every
error the fallback produces, at the single site that knows the fallback was taken.

**The fallback is also RECORDED, not only classified** (LFXV2-3050). `fromSystem` used to feed
error attribution and then be discarded, so once a campaign was created the row said which
PROJECT it belonged to and never which CREDENTIAL served it — leaving system-account spend
unattributable and the blast radius of an LF credential revocation uncomputable. Each
`Dispatch` now applies `resolved.stampProvenance` to the campaign it returns, writing
`campaigns.ran_on_system_account` (migration `000027`).

It is applied by a `defer` on a NAMED RETURN, not at each `return campaignFromX(...)` site.
The seven dispatchers have two or three campaign-returning exits each, several of which
return a campaign ALONGSIDE an error (the UNCONFIRMED and degraded paths) — precisely the
rows an operator reconciling spend cannot afford to have unstamped. Per-site stamping would
be seventeen edits that an eighth path silently omits. An unstamped row is not mistakable for
a project-owned one — that is an explicit `false`, while unstamped is `NULL` — but the
consequence is quieter and worse: `NULL` means provenance was never recorded, so those
campaigns fall OUT of system-account attribution and credential blast-radius reporting
altogether, uncounted rather than miscounted. The helper is nil-safe on both sides, so a
dispatcher that fails before resolving records "not recorded" rather than a fabricated
`false`. `resolveRedditClientWithCreds` /
`resolveHubSpotClientWithCreds` exist only because those two adapters resolve behind a helper
that returned the client alone; the read-only callers keep the narrower signature.

No create endpoint can plant a row at the reserved scope (`projectSlugProblem` rejects it), and
`rejectSystemScope` closes get/update/delete/test/set-credential — which stay permissive on
`project_id` for historical UUID rows — at the shared helpers in `connection_handler.go`,
answering 404 not 403. **A choke point only covers what passes through it**: account discovery is
a SEVENTH endpoint taking a caller-supplied `project_id` and carries the guard inline; left open,
a `GET` there enumerates the LF's own accounts.

Nothing can install that scope over HTTP, so the installer is a REQUIRED part of the feature: the
`bootstrap-system-account` subcommand (`cmd/campaign-service/sysacct.go` → `internal/bootstrap`),
not a second binary, since ko publishes only `cmd/campaign-service`, resolving its DSN through
`config.ResolveDatabaseURL` because the chart injects `PG*` and leaves `DATABASE_URL` unset. It
reads the credential from stdin (a flag lands in shell history and every `ps`), and only
`ErrNotFound` may create. A rotation is ONE write — `UpdateWithCredential`, gated on the row's
version — because account id, config and credential must not be separately observable by
dispatch. As two writes there was no safe order: a crash between them left either the new account
carrying the old credential or the new credential on the old account, and two concurrent runs
could commit one run's account beside the other's because `SetCredential` is not version-gated. A
losing writer now gets `ErrPreconditionFailed` and is told nothing was written; the command stays
idempotent, so rerunning it converges.
Keys are folded because stored blobs and dispatch structs are both untagged, so `encoding/json`
falls back to a case-insensitive match that cannot bridge the underscore in the documented
snake_case wire form. The config an adapter refuses to create without (LinkedIn `org_id`, Meta
`page_id`, X `funding_instrument_id`) is required of the map about to be WRITTEN — on rotation the
existing columns MERGED with the flags, since `Update` rewrites every config column.

### The publishing identity is a connection fact, not a campaign one (X)

X is the one provider whose campaign config used to name an IDENTITY. `asUserId` picks which
of the ad account's promotable users a nullcast tweet is authored UNDER, and it arrived from
caller JSON and went straight to the client. The client's `resolvePromotableUser` then
confirmed the id is promotable BY THIS AD ACCOUNT — which is a different question, and on the
SHARED system connection above it is true of every LF handle. A project could therefore name
another project's handle, pass the check, and publish as them: the caller supplies the
identity and the service supplies the authority, which is the confused-deputy shape. Nothing
else was asking the authorization question, because nothing else knew there was one.

`as_user_id` is now a stored X Ads `ProviderConfig` key (migration `000034`), optional, and
`authorizedTwitterAsUserID` makes the connection authoritative WHERE IT DECLARES ONE: a caller
value must equal it, and a caller that sends none inherits it rather than falling through to
an auto-resolve that could land on a different handle. This follows the same rule as LinkedIn's
`org_id` and the brief's `Project` field — identity is stamped from the authenticated scope,
never read from caller JSON — and only more sharply, since a wrong `org_id` fails while a wrong
`asUserId` succeeds under someone else's name.

Where the connection declares nothing, behaviour is EXACTLY as before. That compatibility is
deliberate and it is also the limit of the fix: the check is inert until an operator seeds
`as_user_id` on the shared LF system row (`bootstrap -config as_user_id=...`, whose
`valueShapes` entry holds it to digits). The gap it leaves meanwhile is narrow rather than
open, because the client already refuses to guess when several promotable candidates exist and
the caller pinned nothing — but "narrow" is the honest word, not "closed".

The near-miss is worth recording because it is the failure mode a reviewer would not have
caught: the check was first written reading `res.providerConfig["as_user_id"]` while
`as_user_id` was not a storable key, so the lookup returned `""` for every connection and the
refusal could never fire. A check that cannot fire is worse than no check, because it reads as
protection. `TestAsUserIDIsAStorableConfigKey` pins the seam — `ConfigKeys()` is what the
connection repository builds its column list from — so a dropped migration or a reverted model
change fails a test instead of silently disarming the authorization.

The refusal names NEITHER the requested nor the configured id. Promotable-user ids in
persisted error text is a defect this branch already fixed once, and naming the connection's
own identity back to a caller who guessed wrong would confirm the guess.

The check is GATED on authoring actually happening.
`as_user_id` authorizes ONE act, publishing a tweet under a handle, and an explicit `tweetId`
wins over `tweetText`: no tweet is authored, no promotable user is resolved, and the value is
never read. Run unconditionally, the check refused a promote-an-existing-tweet request over a
field nothing would have used, and contradicted `docs/api-catalog.md`'s own "only meaningful
with `tweetText`". It is also the treatment the client already gives an unused `tweetText` — a
malformed but ignored field must not fail an otherwise-valid campaign.

A gate on an authorization check has to agree with the guarded condition on EVERY input, not on
the inputs a test happens to pass, and the first attempt did not — which is the part worth
keeping. It read `cfg.TweetID == ""` to mirror the client, but the client TRIMS before its own
emptiness test (`in.TweetID = strings.TrimSpace(in.TweetID)`). A `tweetId` of `"   "` was
therefore non-empty at the gate and empty at the client: the check was skipped and the client
authored `tweetText` anyway, auto-resolving a promotable user while the connection's declared
identity was neither inherited nor enforced. Whitespace is the cheapest input an attacker
controls on a caller-supplied field.

The fix is to NORMALIZE ONCE — dispatch trims `tweetId` and passes that same value into
`CampaignInput`, so the client's own trim is idempotent and the two cannot disagree about
emptiness. Restating `TrimSpace` at the gate would have fixed this input and moved the next
drift one edit further out; sharing the value removes the disagreement instead. The general
rule this instance teaches: when a gate is described as "mirroring" a condition in another
package, the mirror is only as good as the normalization on both sides, and the safe form is to
compute the value once and hand it over.

The scope of an authorization check is part of the check, and a gate is the one kind of edit
that can narrow it to nothing while every existing test still passes. So both directions are
pinned by outcome, not by the absence of an error: the ignored case asserts the supplied tweet
is promoted and the authoring endpoint and promotable-users read are never touched, and the
whitespace case asserts both a pre-create refusal with zero upstream requests AND that a
whitespace `tweetId` with no `asUserId` still INHERITS the declared identity — the half a fix
aimed only at the refusal would have left broken.

## LinkedIn account grants on the system row (#581)

The LF system LinkedIn row may carry operator-installed account grants
(`model.Connection.LinkedInGrants`, migration 000058, installed by
`bootstrap-system-account -linkedin-grant`). `credsSource.resolveConn` attaches the row's grants
to every `resolved` (not cached with the credential), and `resolved.grantScoped(account)`
returns a copy addressing a granted account: `accountID` and `providerConfig["org_id"]` are the
grant's, the providerConfig map is copied (the original comes from the shared cache), and
`grantAccount` is set. Only a resolution from the system row is ever scoped; a project-owned row
never honours a grant.

Existing-campaign operations (pause/resume, metrics, budget, bid, settings readback) follow the
campaign's recorded account through `resolveExisting`. Its system arms now ask
`existingOnSystem(sys, created)`: the row's default account, else one of its grants. So a
campaign created in a granted account is addressable however the project resolves today: no
row of its own, its own row on another account, or a disconnected row. An account that is
neither the default nor granted gets the same refusal as before. `systemCreated` counts a granted
account as the system row's, so when both scopes fail the system row's error is returned.

`cachedLinkedInClient` adds `grantAccount` to its cache key: one row now serves several accounts
and the client's `RuntimeConfig` names exactly one.

The LinkedIn account monitor and audience insights read through the same rule (step 3 of #581):
`resolveLinkedInMonitorCredentials` and `ReadLinkedInAudienceInsights` use
`existingResolver(account)`, LinkedIn implements `service.AccountMonitorScoper` and
`AccountMonitorDefaulter`, and the system credential is served only for its default account or a
grant, and only to a campaign-scoped read (see the account-monitor architecture concept).

It also implements `service.AccountMonitorConnectionScoper` (#628): `MonitorScoperForConnection`
resolves the read's credential, and on the project's own connection keeps a campaign that records
no creation account (as that connection's account); on the system row `linkedInMonitorScope` omits
and logs it. When the credential cannot be resolved it returns `resolveLinkedInMonitorCredentials`'
error unchanged, the one `ReadAccountMonitor` would return, and the orchestrator fails the read
with it rather than judging the scope by the system rule. Pinned by
`TestLinkedInMonitorScopeByConnection`.

Create-time selection (step 4 of #581, behind `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED`):
`selectLinkedInAccount(res, adAccountId)` keeps the resolved account, or — flag on, system row, a
grant — returns the grant-scoped copy, so `Dispatch` builds its `RuntimeConfig` (default account,
org, single-entry allowlist) from the grant and records that account. Every other value is a
pre-flight 400 (`ErrCreateConfigInvalid`); `PreflightCreate` runs the same check after a
database-only `creds.resolve`, leaving a resolution failure to `Dispatch`. Before either,
`checkAdAccountIDShape` refuses an `adAccountId` that is present but not a JSON string with the
same pre-flight 400 (null reads as omitted), since the best-effort pre-flight decode would leave
it empty and skip the account check. The pickers
(`createLookupClient`) read `model.PickerAccount(ctx)` and accept the resolved account, or a grant
while the flag is on (else `ErrAccountNotManagedByConnection`). With the flag on, `ListAccounts` on the system row returns
`linkedInGrantAccounts` (default + grants, no LinkedIn call). Pinned by
`TestLinkedIn_CreateInAGrantedAccount`, `TestLinkedIn_AdAccountIDRefusals` and
`TestLinkedIn_PickersAndAccountsListFollowTheGrants`.

The create-account read (`get-linkedin-ads-create-account`, #581): `LinkedInDispatcher.CreateAccount`
(`service.LinkedInCreateAccountReader`) runs `creds.resolve`, the create path's own resolution, and
reports the resolved account, its `org_id`, label, status and whether it came from the system row,
plus the accounts `selectLinkedInAccount` would accept: the resolved account, then — system row
and `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` on — its grants. No LinkedIn call. `creds.resolve`
does not validate the credential document, so a system-row result is also put through
`resolveLinkedInCredentials`' checks: an unusable LF row (inactive, undecodable, no access token,
no account id) returns `ErrSystemConnectionNotUsable` (500). A project-owned row is not validated
and keeps reporting its stored status. Pinned by
`TestLinkedIn_CreateAccountReportsWhatACreateUses`, which also feeds every listed account back
through `selectLinkedInAccount`, so the list cannot drift from what a create accepts.

Pinned by `TestLinkedIn_PauseReachesACampaignInAGrantedAccount`,
`TestLinkedIn_GrantedAndDefaultAccountsDoNotShareAClient`, `TestGrantScopedHonoursOnlyTheSystemRow`
and `TestLinkedIn_BrokenSystemRowIsBlamedForAGrantedCampaign`.

Adoption from the system row's accounts (step 5 of #581, same flag): `LinkedInDispatcher.LookupCampaign`
reads `model.AdoptionAccount(ctx)` (set by the service from adopt-campaign's `account_id`). When
it is set, the resolver is `credsSource.systemAccountResolverForAdoption(account)` instead of
`resolveOwnedForAdoption`: the flag must be on, then `resolveForcedSystem` (the system row whatever
the project has, disconnect included) and `existingOnSystem(sys, account)`, so only the row's
default account or a grant is accepted and every other account is `ErrAccountNotManagedByConnection`
with nothing sent. The rest of the lookup is unchanged (the campaign's echoed account must be the
named one), and the row records that account, so `resolveExisting`, the scoped monitor and the
levers reach it through the same grant. `ListAdoptableCampaigns` (`service.AdoptableCampaignLister`)
uses the same resolver and `linkedin.Client.ListAccountCampaignRefs` (the monitor's ACTIVE/PAUSED
campaign walk, no analytics). Unlike the monitor, which tolerates an untrusted page, that read refuses
the whole list with `linkedin.ErrUntrustworthyCampaignList` (503 through the default discovery arm)
when a page repeats a key or a row lacks a valid id, a non-blank name or an ACTIVE/PAUSED status, or
an id repeats. Both paths pass every connection-defect return through `res.systemScoped` (the
list via `linkedInLookupError`, the lookup inline): an expired or revoked LF token or a rejected LF
application credential on the system row is `ErrSystemConnectionNotUsable` (500, the operator's),
never the bare `ErrConnectionNotUsable` that adopt-campaign answers with the project-repair 409; on
the project's own row the call is a no-op. Pinned by `TestLinkedIn_AdoptFromASystemAccount`,
`TestLinkedIn_AdoptFromASystemAccountRefusals`, `TestLinkedIn_ListAdoptableCampaigns`,
`TestLinkedIn_AdoptLookupSystemCredentialRejected` and
`TestListAccountCampaignRefs_RefusesUntrustworthyCandidates`.

## Forced-primary mode: the system account as the account of record

The section above is the DEFAULT — the system row is a fallback, used only when a project has no
connection of its own. `LFX_FORCE_SYSTEM_ADS_ACCOUNT` (`constants.EnvForceSystemAdsAccount`,
exactly `"true"` to enable, default off) inverts that for paid ads: every paid-ads campaign
authenticates as the LF marketing-ops account regardless of any per-project connection, so the
system row becomes the PRIMARY credential source, not the fallback. It is read once in
`newCredsSource` from the environment — mirroring the dispatch-layer `REDDIT_METRICS_ENABLED`
flag — rather than threaded through the seven `New*Dispatcher` constructors (191 call sites) and
`Config`, since `credsSource` is the only consumer. Per-environment enablement is an ArgoCD
overlay flip like the cutover flags; the branch stays dormant until an operator opts in. See
[specs/006-force-system-ads-account](../../../specs/006-force-system-ads-account/spec.md).

### The flag governs CREATION; an existing campaign follows its CREATION ACCOUNT

`credsSource` has three entry points, and which one a caller uses decides which account answers:

| Entry point | Callers | Account resolved |
| --- | --- | --- |
| `resolve` | `Dispatch` (creation) and the discovery/`ListAccounts` helpers | system when the flag is on, else project-then-fallback |
| `resolveExisting` | `ToggleStatus`, `ReadMetrics` — anything holding a `*model.Campaign` — and the Google Ads (#591), Meta and Reddit (#615) account-monitor reads (`credsSource.monitorResolver`, keyed on the monitored account, refusing the LF system row for any account it is not configured for; via `resolveGoogleAdsMonitorClient`, `resolveMetaMonitorClient` and Reddit's `resolveMonitorClient`), the Reddit audience and keyword reads (#705: `monitorResolver` keyed on the one account `redditScopeRecordedAccounts(scope)` returns, in `redditReportClient`; `resolveOwned` when the scope records no account; a scope recording two or more is refused with the provenance 409 before any credential is resolved), and LinkedIn's account monitor and audience read (#581: `resolveLinkedInMonitorCredentials`, and `existingResolver(linkedInScopeAccount(scope))`; the system row serves its default account or a grant) | **the account the campaign RECORDS being created under** |
| `resolveOwned` | adoption, and every other provider's account-monitor read (Microsoft's and X's report-backed `ListAccountCampaigns`/`SubmitAccountReport`/`CheckAccountReport`/`ReadAccountCurrency` in `microsoft_monitor.go` and `twitter_monitor.go`, and Microsoft's report-backed keyword read in `microsoft_keyword_report.go`; round-16/17 review — see `account-monitor-endpoints.md`'s Trust boundary section) | project only (never forced, never fell back) |

The rule for an existing campaign is NOT "never forced". It is "follow the recorded creation
account", and the difference is the whole point: those two agree for a campaign created before the
cutover and disagree for every campaign the cutover itself creates.

Campaign ids on every platform here are scoped to an ad ACCOUNT, which is why each adapter carries
a provenance guard (`verifyMetaAccountMatch` and its four siblings) refusing to address a stored
campaign id under an account it was not created in. Resolve the wrong account for a pause and the
guard fires, the service returns 409 to the one operation that must never be unavailable, and the
campaign keeps serving and keeps spending. **Both directions of that failure are real**, and
neither has a fix-forward:

- a PRE-cutover campaign (created on the project's account) resolved to the SYSTEM account — the
  original bug, from sharing one resolver between creation and everything else.
- a POST-cutover campaign (created on the SYSTEM account, because creation is forced) resolved to
  the PROJECT's account whenever the project has a connection of its own — the mirror-image bug,
  which plain project-then-fallback resolution reintroduces. It is the worse of the two, because it
  strands exactly the campaigns the flag just created.

The account a campaign was created under is a HISTORICAL FACT read from the campaign's persisted
result (`metaCreationAccountID` and its four siblings) — the same model the provenance guards
already encode. `resolveExisting` therefore takes that recorded id as a PARAMETER and does not
consult the flag at all: it resolves the project scope, and when that is not the creating account
it tries the system row before giving up. Keying on the row rather than on flag state is what keeps
a cutover-created campaign stoppable **after the flag is turned back off** — a flag-conditional
rule would strand those campaigns at the moment an operator retired the flag, which is precisely
when it will be retired.

An EMPTY recorded id means the row predates the explicit account field ("unknown, proceed", as
every `*CreationAccountID` sibling documents) and falls back to ordinary project-then-system
resolution — the behaviour those rows had before the flag existed.

The recorded account governs the **failure** arm too, not only the success arm. Project-scope
resolution can fail outright — the project DISCONNECTED its own connection (a disconnect is a
statement, so `systemConn` refuses the ordinary fallback and `resolveWithFallback` returns
`ErrNotFound`), or its row is present but unusable. Neither says anything about the system
account the campaign records. Returning the project's error immediately therefore strands a
system-created campaign exactly as the mirror-image bug above did: pause and metrics fail while
the campaign keeps spending. `resolveExisting` consequently attempts the system resolution and
matches it against the recorded id on that arm as well, and returns the project's error only when
the system row is unavailable or is not the creating account.

Two preconditions gate that extra lookup, both structural rather than conventional:

- `IsPaidAds()` — `resolveForcedSystem` is the LF-system redirect, so email must never reach it
  (FR-003). Every caller of `resolveExisting` today is a paid-ads dispatcher, but asking here
  makes it a property of the function rather than a fact about its call sites.
- a NON-EMPTY recorded id — a legacy row makes no system claim, so reaching for the system row on
  its behalf would address its campaign id in a namespace it does not belong to.

Which failure is REPORTED keys on the recorded account too, and this is a third place the same
invariant applies rather than a separate rule. `internal/service/brief.go` and
`internal/service/connection.go` branch on the system sentinels to decide whose repair it is, so
the choice decides whether the caller is told to reconnect their own connection (409/404) or an
operator is paged to repair the LF row (500).

Two arms face it: both scopes failing, and the project resolving a DIFFERENT account while the
system row is broken. Neither can be answered by "which resolution failed", because both
readings are correct for one case and wrong for its sibling:

- a PROJECT-created campaign whose project disconnected or re-pointed its connection. The
  project's error is right; substituting the system error pages the platform operator for a
  repair the project has to make.
- a SYSTEM-created campaign whose system row has since broken. The project's error is wrong: it
  names a connection that never created this campaign and could not address it if repaired, so
  the project receives an unfollowable remedy while the campaign keeps spending.

`systemCreated` separates them on the recorded fact. It reads the system row's `AccountID`
COLUMN directly rather than going through `resolveForcedSystem`, because that function loads,
validates and DECRYPTS and returns an error INSTEAD of a value — so at the moment the system row
is broken, which is exactly when the routing decision matters, its account id is unavailable.
The column is readable whether or not the credentials validate.

It returns `known=false` when the question cannot be settled — no recorded provenance, a system
row that is absent, nameless, or unreadable — and callers keep the project-owned default. The
asymmetry is deliberate: claiming system creation pages an operator, so an unproven claim must
not be guessed in that direction.

**An ABSENT row is one of those unsettled cases, and acting on it separately was a regression.**
A version of this code reported absence as a third value and used it to return the system fault
when the recorded account matched neither scope. The reasoning — nothing reachable can address
the campaign, so page an operator — answered the wrong question. Two questions are in play:

- *"can anything address this campaign right now?"* — absence is evidence for this.
- *"who CREATED this campaign?"* — absence is evidence for **nothing** here.

Only the second decides who is paged, and a missing row proves only that the row is missing
**now**. A PROJECT-created campaign whose project later re-pointed its connection presents
identically: the recorded account differs from the current one and no system row exists. Acting
on absence therefore sent a 500 for a repair the project makes itself by reconnecting, inverting
the pre-branch behaviour. `TestAbsentSystemRowKeepsTheProjectFault` pins that case.

Provenance keeps exactly ONE discriminator: `systemIsTheCreator`, true only on a **positive
match** against the system row's recorded account id.

### `ConnectionReader.Get` may return `(nil, nil)`

The interface does not forbid a nil row with a nil error, so **every** call site treats that as
the same absence `ErrNotFound` expresses. This is not defensive padding: `resolveConn`'s first
act is to read `conn.ID` for the credential-cache key, so an unguarded nil panics rather than
failing closed. All nine call sites are guarded — five in `internal/dispatch/creds.go`
(`systemCreated`, `resolve`, `resolveForcedSystem`, `resolveOwned`, `systemConn`), three in
`internal/service/connection_handler.go` (`getConn`, `updateConn`, `testConn`), and one in
`internal/bootstrap/sysacct.go`. Each renders the nil as the absence its own arm already
handles, so the sentinels and fallbacks stay identical to the `ErrNotFound` path — notably
`resolve`, where a nil project row must still earn the LF system fallback.

Passing the id as a parameter is deliberate: it makes the omission a COMPILE ERROR. The bug being
fixed here was a `resolveExisting` that took only `(ctx, projectID, provider)` and so could not
consult the campaign even though every caller already held one. `credsResolver` remains the
function type for adapters whose credential helper serves BOTH kinds of caller
(`resolveMetaCredentials`, `resolveLinkedInCredentials`, `resolveRedditClient`); those call sites
bind the recorded id with `existingResolver(<platform>CreationAccountID(campaign))`, so the
creation-path signature stays free of a campaign argument it has no value for.

The CHOICE each caller makes is pinned by `resolver_identity_test.go` (#174), not only the
resolvers' behaviour. A compile-time parameter does not stop a call site, or a shared helper's
`resolveCreds` pass-through, from being swapped to `d.creds.resolve`, and before this sweep that
swap kept the suite green. The sweep drives every entry point of the LinkedIn, Meta, Reddit, X,
Microsoft and HubSpot dispatchers (Google Ads is out of its scope) against credential-less rows
with the forced-system flag ON. The scopes `scopedConnReader` is asked for, with and without a
project row, identify the resolver: `resolve` asks the system scope first; `existingResolver(<non-empty id>)`
asks project then system; `existingResolver("")` and HubSpot's unforced `resolve` reach the system
scope only when the project has no row; `resolveOwned` and `resolveOwnedForAdoption` never reach it.
Each row states the identity it expects. Every existing-campaign row also runs a third fixture.
In it the project row decrypts and carries the account the campaign records, so only a resolver
bound to THAT account stays on the project scope; one bound to any other non-empty id goes on to
ask the system scope. `TestClassifyResolver_FingerprintsAreDistinct` guards the
classifier, so a change to `credsSource` that merged two fingerprints fails there rather than
blinding the sweep. A new entry point needs a row in its dispatcher's table.

### The forced path itself

A guard at the top of `credsSource.resolve` routes to `resolveForcedSystem` when the flag is on,
the provider `IsPaidAds()`, and the request is not already at `model.SystemProjectID`. All three
matter:

- **Gated on `IsPaidAds()`** — HubSpot/email is NEVER forced, because forcing redirects
  ad-ACCOUNT selection and an email connection has no ad account to redirect. Note this is no
  longer the same trade as the fallback: `systemConn` now serves the email channel, so HubSpot
  DOES reach the LF portal — by the ordinary fallback, never by this flag. The two are told apart
  by the scopes asked (forcing consults the system scope alone; the fallback asks the project
  first).
- **`SystemProjectID` short-circuits** — a request already in the reserved scope drops to the
  ordinary path; forcing it would re-issue the identical lookup, and there is no project
  connection to override.
- **Unconditional, unlike the fallback** — `resolveForcedSystem` does NOT consult
  `Disconnected`. Forcing overrides a project's own choice by design, so a project that explicitly
  disconnected its account is still dispatched on the system account. That is the deliberate
  difference from the fallback, whose whole safety argument is that a disconnect is a statement it
  must honour.

It loads the system row directly (`Get(SystemProjectID, provider)` → `resolveConn`), holds it to
the same validate-and-decrypt standard as any connection, marks the result `fromSystem = true`,
and `systemOrigin`-tags every failure — so a system row that is missing or unusable **fails
closed** with a not-created, system-origin error rather than falling through to the project
connection the flag means to ignore. `resolveOwned` (adoption) is untouched: it never forced and
never fell back.

A MISSING system row additionally carries `domain.ErrSystemConnectionMissing`, wrapped
**alongside** `ErrNotFound` rather than instead of it. Every consumer that classifies a credential
error checks `ErrNotFound` first — it is the ordinary "this project has no connection" case — so
without a distinct marker a deployment that enabled the flag WITHOUT installing the system row
answers every caller "no connection configured for this project; connect it". That advice cannot
work: the project's own connection is exactly what forced mode ignores, and the operator who must
install the LF row is never paged. The sentinel is ordered ABOVE the `ErrNotFound` arm at
`classifyDiscoveryError`, both `brief.go` credential switches, `classifyBriefMetricsErr`, and the
async dispatch log in `orchestrator.go`; each answers 500 + an ERROR log, matching the treatment
`ErrSystemConnectionNotUsable` already gets. It is distinct from that sentinel because the repair
differs: install a row, versus fix the row that is there.

### Reversibility

While the flag is on, no **paid-ads** account id may be **persisted onto a project's connection
row** (`rejectForcedSystemAccountWrite`, guarding both `createConn` and `updateConn`). The
provider is a PARAMETER, and that is load-bearing: `model.Connection.AccountID` is shared by every
provider, and HubSpot's Required `account_id` (a list/audience id) is copied into the same field,
so a provider-blind guard rejected every HubSpot create and update while the flag was on —
blocking CRM connection setup over an id no ad-account discovery ever produced, and contradicting
FR-003. Taking the provider as an argument makes the compiler enforce the pairing at both call
sites. Discovery resolves
the system credential while forcing is active, so every id the picker can offer names an LF-owned
account; storing one outlives the flag, leaving the project's row pointing at an LF account it has
no credentials for once the flag is off. The guard rejects the WRITE rather than filtering the
discovery response, because the id is caller-supplied and need not have come from the picker.
CLEARING a selection stays allowed — PUT is a full replace and un-selecting is an absent
`account_id`, so refusing it would trap a connection in whatever state the flag found it in. It
answers **400, not 409**: the update endpoints declare `BadRequest` but not `Conflict`
(`design/connection.go`), and Goa renders an undeclared error type as a 500.

## `CampaignAdopter` (optional capability)

`CampaignAdopter` is a fourth OPTIONAL dispatcher interface, alongside `StatusToggler`,
`MetricsReader` and `AccountLister`, declared in `internal/service/orchestrator.go` and
discovered by the same type assertion. A dispatcher that does not implement it makes the
platform answer `ErrAdoptionUnsupported` (400) with no network call. **Google Ads, Microsoft
Advertising, Meta, Reddit and X implement it** (the last four since LFXV2-2665 — see "Microsoft,
Meta, Reddit and X adopters" below); LinkedIn and HubSpot do not.

```go
LookupCampaign(ctx, projectID, platform, platformCampaignID) (*model.PlatformCampaignRef, error)
```

The contract has one rule that matters more than the signature: **`(nil, nil)` means the
platform answered and the campaign is genuinely absent.** Anything an adapter could not
verify — a transport failure, an unhonoured filter, an undecodable row, a status outside the
known set — must be an ERROR, because the service turns absence into a 404 and an operator
acts on a 404 by creating a duplicate paid campaign. Never reduce an unverifiable response to
a clean absence (the `continue`-on-mismatch shape: skipping every non-matching row yields zero
matches, exactly the licence-to-create answer the check existed to prevent).

`GoogleAdsDispatcher.LookupCampaign` resolves through `resolveOwnedGoogleAdsClient`, which is the
ordinary `resolveGoogleAdsClient` with the LF system fallback removed: it calls
`credsSource.resolveOwned`, which consults the project's own scope and nothing else, and reports
the resulting absence as `domain.ErrAdoptionRequiresOwnConnection` (409). Two separate isolation
problems sit behind that. Discovery credentials see every account the login
customer administers, so adopting through them could bind a campaign belonging to a different
project — which is why this is not the discovery client. And the system fallback puts MANY
projects inside ONE LF-owned ad account, where an endpoint that takes a caller-supplied arbitrary
campaign id lets project A bind, meter and pause a campaign project B created there; the
account-mismatch guard cannot see it, because both projects resolve to the same customer id.
No upstream metadata settles ownership either — a campaign's name, labels and budget are set by
whoever created it. Requiring a project-owned connection is what this layer can enforce, and it
forbids nothing real: a project with no ad account of its own has no campaign to adopt. It is not
an ownership PROOF, and must not be read as one — inside a shared customer, a project holding its
own connection can still name a campaign another project created. Nothing here can prevent that,
because the project's credential already confers read and pause on every campaign in that customer
straight through the provider's API, and adoption cannot be more restrictive than the credential it
uses; account tenancy is where that boundary lives (see migration 000020). What the gate does
guarantee is narrower and still worth having: adoption never borrows the LF fallback, so it can
never reach an account the project has no credential of its own for. Every
OTHER platform call keeps the fallback, because each names a campaign this service already has a
project-scoped row for, and that row is the authorization.

Declining to RESOLVE the fallback, rather than resolving it and rejecting a `resolved.fromSystem`
value, is load-bearing rather than stylistic. `resolve` loads, validates and DECRYPTS the LF row
before returning, so an LF connection with no credential blob — or one that no longer decrypts —
comes back as `domain.ErrSystemConnectionNotUsable` INSTEAD of a value, and the ownership gate
never runs. Under the earlier `fromSystem` shape that surfaced as a 500 blaming an LF row for a
request whose remedy was "connect your own ad account", and about a row adoption would have
refused in perfect health. `resolveOwned` makes the refusal independent of the fallback's state,
so no future failure mode of the system scope can leak onto this path and need a new sentinel arm.
`TestAdoptionRefusesTheSystemFallback` pins the outcome for an unusable system row AND, more
strongly, that `Get(model.SystemProjectID)` is never called at all — the second assertion is what
keeps the first true for failure modes nobody has thought of yet.

It drops the platform's `ENABLED`/`PAUSED` — reaching the mapping already means the
campaign is live, since `googleads.GetCampaign` filters `REMOVED` server-side and errors on any
status outside its known set — and it fills `PlatformCampaignRef.Result` with the resolved
customer id, so the adopted row records the account it was verified under and the existing
`googleAdsCreationCustomerID` mismatch guards keep working for adopted rows. A
`googleads.ErrNotACampaignID` is re-tagged `domain.ErrInvalidPlatformCampaignID` (400): it was
rejected locally with no network call, so it is permanent input, not an unreachable platform.
**Campaign ID validation happens before resolving the connection, so a malformed ID always returns
400 regardless of connection state — the permanent input fault masks any contingent connection fault.**

It also establishes the SLOT the adopted campaign occupies. The adopt request names no campaign
type, so the only evidence is what the platform reports: the lookup selects
`campaign.advertising_channel_type` and `googleAdsVariantForChannelType` maps it onto
`PlatformCampaignRef.Variant`, which the adopt path persists. Before this, every adopted Google
campaign was stored as `default` whatever it was — so adopting a Demand Gen campaign left the
`demand-gen` slot free and the next Demand Gen dispatch created a SECOND paid campaign for the
same brief. The mapping fails CLOSED: only the types this service can create OR ADOPT are mappable — `SEARCH`,
`DEMAND_GEN`, `PERFORMANCE_MAX` and, since the Video and Display paths landed, `VIDEO` and
`DISPLAY` — while `SHOPPING`,
`HOTEL`, an unrecognised future value or an absent field are refused rather than defaulted, since
defaulting is what produces the duplicate. **`VIDEO` is ADOPT-ONLY**, and it is why the invariant
reads "create or adopt" rather than "create": the Google Ads API cannot create a Video campaign at
all, so `CreateVideoCampaign` refuses before sending anything — but a Video campaign built in the
Google Ads UI is a real campaign this service must be able to adopt, and adopting it into the
`default` slot is the very duplicate this mapping exists to prevent. A type leaves the refused set
the moment this service can PLACE it, which a create path or an adoption path each establish on
their own. The mappable set is one of the SIX places the channel list is
duplicated and has to grow together; see `googleAdsChannelIsSupported`, `AdoptableVariants`,
`googleAdsRecordedChannelType`, the dispatch create switch and the monitor GAQL's
`advertising_channel_type IN (...)` list.

Adoption establishes the slot and nothing else. `campaignFromGoogleAdsAdoption` writes
provenance only — customer id, campaign id and name — and no ad group, ad or asset group ids,
because the service did not create them and the lookup does not read them. The status toggle
therefore REFUSES to activate an adopted campaign on every channel: `googleAdsActivationGate`
asks what the `Result` blob recorded, and for an adopted row that set is empty whichever arm
the variant selects. That is the correct answer — a cascade can only flip resources it has ids
for — so each arm's message names adoption explicitly and points the operator at the Google Ads
UI, rather than describing a provisioning failure in records this service never wrote. PAUSE is
unaffected: the gate runs only on ACTIVATE, and pausing the campaign resource alone always
stops delivery. An adapter that returns an empty
variant is refused by the service layer too, so a contract violation cannot fall back to `default`.

**A Performance Max asset group id is not a serving campaign, and the gate stopped treating it as
one.** `createPerformanceMaxAssetGroup` returns the group's resource name (`pmax.go` records the
id) whenever Google answered 2xx, even when not every link could be read back, deliberately —
the group then exists, and clearing the id would hide it; rows written by the earlier
three-call cascade can also hold a group whose link step failed
outright (#437 made the group and its links one atomic request). But the activation gate used to key on that id alone, so
exactly the campaign that cannot serve was the one it called provisioned: it un-paused a campaign
whose asset group was empty and reported success. The gate now reads a second recorded fact,
`CampaignResult.AssetGroupAssetLinks`, the number of `assetGroupAssets` links Google CONFIRMED,
which `googleAdsToggleAssetGroup` decodes from the same `Result` blob as the id. Zero links refuses
with `domain.ErrCampaignNotProvisioned` and sends the operator to the Google Ads UI. The field is a
`*int` and the distinction is the whole point: **nil is not zero.** Every Performance Max row
written before the field existed has no such key, and reading absence as zero would refuse
activation on campaigns that are provisioned correctly — an over-refusal, the one failure mode
these gates must never have. Nil therefore activates, a recorded zero refuses. An UNCONFIRMED link
mutate records zero rather than nothing, also deliberately: links may exist, this client cannot say
they do, and the safe reading of "cannot say" is the UI rather than a claimed launch. PAUSE is
untouched by all of it — refusing to pause is refusing to stop spend.

**Display and Demand Gen are refused without location targeting (#812).** Once the serving gate
passes, `googleAdsGeoActivationGate` (`googleads_activation_geo.go`) refuses ACTIVATE on these two
channels when the row shows the campaign would serve wherever the ad account allows.
`googleAdsRecordedGeo` decides in a fixed order, service-owned evidence first, because
UpdateCampaign replaces `ConfigSnapshot` wholesale without touching Google Ads:
(1) `Result.PositiveGeoCriterionIDs`, when recorded, decides alone (non-empty passes; empty means
no geo or exclusions only and refuses). Every Display and Demand Gen create since #812 records it,
an empty list included when no geo was asked, so on those rows a config edit can neither clear nor
lock out the gate; (2) a snapshot that does not record geo (no usable `geoTargets` array; `googleAdsConfig` has no
`omitempty`, so every snapshot written since #139 shipped holds it) passes on a row created before
`googleAdsGeoRecordedSince` (2026-09-01), and on a newer row fails closed (`googleAdsGeoUnverifiable`,
whatever criteria are recorded, since they mix in exclusions and an exclusion-only row would
otherwise clear the gate by a config rewrite; it also wraps
`domain.ErrCampaignLocationTargetingUnconfirmed`, so the 409 says the targeting cannot be confirmed
rather than that there is none, and tells the operator to check and save the locations again,
which makes the config decide); (3) otherwise no positive target asked refuses, and one asked passes on a recorded
location criterion or refuses as not created. Steps 2-3 apply only to rows without the positive
record (created before #812, or whose geo step failed), where `GeoCriterionIDs` mixes in
exclusions. The Display and Demand Gen closing steps read the same record (`resultBoundsGeo`), so
an exclusions-only create no longer reads as targeted. The whole decision is pinned by
`TestGoogleAdsGeoActivationGate_DecisionTable`. The create path adds the matching warning as
a step line (`googleAdsNoGeoStep`) on both channels, besides the log it already wrote on all.
The refusal wraps `domain.ErrCampaignNoLocationTargeting` beside `ErrCampaignNotProvisioned`;
the status toggle matches it first and answers a 409 naming the missing location targeting, so
the operator is not sent after an ad group the campaign already has. The gate reads only the
row, with one exception: with `GOOGLE_ADS_LOCATION_UPDATE_ENABLED` exactly `"true"`, a **Display**
row that records `googleAdsGeoNone` (`googleAdsActivationNeedsLiveGeo`) defers the no-location arm
until the client is resolved and the account checked. Then `googleAdsLiveGeoGate` reads the
campaign's live locations (`ListCampaignLocations`) and passes on one ENABLED targeted location or one ENABLED
radius target, whether the location change (#1062) or the Google Ads UI put it there (#1075).
Exclusions (an excluded radius included) and paused targets alone give the same 409; a failed read refuses with an ordinary error
(503, nothing changed), as the live keyword read below does. Demand Gen (its locations sit on the ad
groups), the other geo states, PAUSE and a flag that is off read nothing and keep the row gate.

**A Search row with no recorded keyword reads its live keywords, behind the add flag (#930).**
The Search arm's keyword requirement reads `KeywordCriteriaIDs`, and the G28 keyword add
(`AddGoogleKeywords`) records nothing on the row. So with `GOOGLE_ADS_KEYWORD_ADD_ENABLED` exactly
`"true"`, an ACTIVATE of a Search row that records toggleable ad groups but no keyword criterion
(`googleAdsActivationNeedsLiveKeywords`, `googleads_activation_keywords.go`) defers that one arm:
after the client is resolved and the account checked, `googleAdsLiveKeywordsGate` reads each
recorded ad group's live positive keywords (`ListAdGroupKeywords`) and passes on the first ENABLED
one, whether the add or the Google Ads UI put it there (as the location gate above now does for an
untargeted Display row, #1075). None, or only PAUSED ones, is the same `ErrCampaignNotProvisioned` 409. A failed read refuses
the activation with an ordinary error (503, nothing changed), its cause folded in with `%v` so a
transport failure on a read is never reported as an unconfirmed status change. Reads only: no
write, no lock. A row that records keywords, PAUSE, the non-Search channels and a flag that is off
all take the old path unchanged and read nothing. The row this reaches is a Search campaign
created with no keywords (`created`); a create whose keyword step failed is persisted `pending`,
and the service refuses to toggle it before any dispatcher runs.

### Microsoft, Meta, Reddit and X adopters (LFXV2-2665)

(Binding: one upstream campaign binds one live brief, enforced by per-provider unique indexes —
Meta global (000043); Microsoft, Reddit and X keyed on the ad account (000044-000046). A second
adoption of the same campaign is `ErrPlatformCampaignAlreadyBound`, 409. See
[internal/infrastructure/postgres](internal-infrastructure-postgres.md).)

(LinkedIn joined them later in LFXV2-2665 — see
[LinkedIn settings, bid and adoption](#linkedin-settings-bid-and-adoption-lfxv2-2665).)

`MicrosoftDispatcher`, `MetaDispatcher`, `RedditDispatcher` and `TwitterDispatcher` implement
`LookupCampaign` (`microsoft_adopt.go`, `meta_adopt.go`, `reddit_adopt.go`, `twitter_adopt.go`),
which is all it took to take them off the `ErrAdoptionUnsupported` path — the orchestrator gate is a
type assertion. `adopt.go` holds what the four share and states the order each follows, because the
order is the safety argument:

1. **Validate the id as an identity before any connection work** — `microsoft.ValidateCampaignID`
   (canonical positive int64, no leading zero, no padding), `meta.ValidateCampaignID` (decimal node
   id, no leading zero, ≤32 digits), `reddit.ValidateCampaignID` (letters/digits/underscore, ≤64)
   and `twitter.ValidateCampaignID` (alphanumeric, ≤64). A failure is re-tagged
   `domain.ErrInvalidPlatformCampaignID` (400) with no repository read and no request.
2. **Resolve the project's own connection only** — `credsSource.resolveOwnedForAdoption`, which is
   `resolveOwned` with absence translated to `domain.ErrAdoptionRequiresOwnConnection` (409), the
   same translation `resolveOwnedGoogleAdsClient` applies. It has the `credsResolver` shape, so Meta
   (`resolveMetaCredentials`) and Reddit (`resolveRedditClient`) take it directly. The connection is
   then validated by the platform's toggle-path rules; an account id the client cannot address is
   `ErrConnectionNotUsable` + `ErrProviderConfigInvalid` (409, `adoptionAccountIDUnusable`), never
   an unverifiable 503.
3. **One read by id** under that connection: Microsoft `GetCampaignsByIds` (the existing
   `Campaigns/QueryByIds` read, account-scoped by body and header, asking for EVERY campaign type
   so a live non-Search campaign is refused DEFINITELY — `domain.ErrAdoptionCampaignTypeUnsupported`,
   409 — rather than read as absent), Meta
   `GET /{campaign_id}?fields=id,name,status,effective_status,account_id,objective,daily_budget,lifetime_budget,bid_strategy`,
   Reddit `GET /campaigns/{id}` (top-level, cs#800; `ad_account_id` must be the connection's), X `GET accounts/:account_id/campaigns/:id`.
   Meta's campaign-only fields (`objective`, the budget fields, `bid_strategy`) are load-bearing:
   they make Graph refuse an ad set or ad id read through the same `GET /{id}`. Reddit and X run
   `identityjson.Check` over the RAW response body (`apiResponse.raw`), not the decoded `data`, so a
   duplicated `data` envelope key is refused rather than resolved last-wins; a campaign 404 is a
   PROVEN absence only after one confirming read of the connection's own ad account
   (`confirmAccountReadable`) answers 2xx naming that account — an inaccessible or revoked account
   404s the same way, so any other answer to the confirming read is unverifiable (503).
4. **Prove provenance.** Microsoft's read is account-scoped and its Campaign object carries no
   account id, so — as on Google — the request's scope is the proof and a foreign campaign is
   answered absent. Meta's node read is NOT account-scoped (one token reaches many accounts), so the
   answer's `account_id` must equal the connection's account through `normalizeMetaAccountID`, and
   the client refuses an answer with no readable `account_id` as unverifiable. X is
   path-scoped; an `account_id` in the answer is compared when present. Reddit's read is top-level
   (cs#800), so its `ad_account_id` must be reported and be the connection's account: a foreign
   one is the mismatch below, an unreported one is unverifiable (503). A mismatch is `domain.ErrCampaignAccountMismatch`,
   which `BriefService.AdoptCampaign` answers **409** — not 404 (the campaign exists; "absent"
   invites a duplicate) and not 503 (the answer is definite).
5. **Record provenance only.** The `Result` blob is the platform's own `CampaignResult` with the
   account, id, name and an adoption Steps line — no ad group, ad, ad set, line item or keyword id —
   so each platform's creation-account reader (`microsoftCreationAccountID`,
   `metaCreationAccountID`, `redditCreationAccountID`, `twitterCreationAccountID`) holds every later
   read, toggle and lever on the row to the verified account, and each toggle refuses ACTIVATE
   (`ErrCampaignNotProvisioned`, now naming adoption in the message as Google's gate does) while
   PAUSE addresses the campaign alone. The LEVERS follow from the same missing children: the bid
   writer is refused on all four (`ErrBidUnwritable` — the manual bid lives on the ad group, ad set
   or line item), and the budget writer is refused on Meta (`ErrCampaignNotProvisioned` — the
   budget lives on the ad set) but WORKS on Microsoft, Reddit and X, whose budget is the campaign's
   own, so the write changes the adopted campaign's live budget behind the usual provenance and
   shared-budget/pacing guards. Every one of those refusals names adoption. So "an adopted row is
   an ordinary row" holds for the reads, delete and pause — not for activation or the child-level
   levers. The variant is `VariantDefault`: every platform but Google
   has one slot per brief (`model.AdoptableVariants`).

Definite vs unverifiable, per client (`GetCampaign` in each `campaign_lookup.go`): **absent
(nil, nil)** is Microsoft `CampaignServiceInvalidCampaignId` (fault or PartialError) or status
`Deleted`; Meta status `DELETED`/`ARCHIVED` ONLY (Graph 100/33 is "does not exist OR cannot be
loaded due to missing permissions", so it is unverifiable on every status); Reddit 404 confirmed by a
readable ad account, or `configured_status` `DELETED`/`ARCHIVED`; X 404 confirmed by a readable
account, or `deleted: true`. The rule behind each: 404 only when the platform has PROVEN absence —
anything that could be an access, auth or account problem is 503, because an ambiguous 404 invites
a duplicate of a campaign that may be live. A terminal state reads absent for
the reason Google's `REMOVED` does — it cannot spend, so "absent" licenses no duplicate of anything
serving. **Everything else is an error** the service answers 503 "could not be verified":
transport, 5xx, an exhausted or over-cap throttle, 401/403, an id echo that differs, a missing name,
a status outside the documented set (Microsoft Active/Paused/BudgetPaused/BudgetAndManualPaused/
Suspended; Meta ACTIVE/PAUSED; Reddit ACTIVE/PAUSED; X ACTIVE/PAUSED/DRAFT), and any body
`internal/platform/identityjson` refuses — malformed UTF-8, an unpaired surrogate escape, or a key
declared twice, the three ways encoding/json silently rewrites identity evidence. Matching is on
codes, statuses and fields only; upstream text never reaches a client. Pinned by
`internal/dispatch/adopt_test.go` (all four through one table, including through the real
orchestrator) and each client's `campaign_lookup_test.go`.

The Google dispatcher resolves the CHANNEL before it composes the campaign name, before adoption
looks anything up, and before any create. Each of those depends on which campaign type is being
dispatched, and doing it last meant all three ran assuming Search: `adoptExisting` on a Demand Gen
dispatch searched for the Search campaign's name, and an unsupported channel was refused only
after adoption could already have bound a campaign. `googleads.CampaignKindSearch` and
`CampaignKindDemandGen` are exported so the dispatcher composes the same name the client writes.


## `OrgReferenceVerifier` (optional capability)

`OrgReferenceVerifier` is another OPTIONAL dispatcher interface, declared in
`internal/service/orchestrator.go` and discovered by the same type assertion as the others
(`StatusToggler`, `MetricsReader`, `AccountLister`, `CampaignAdopter`, `SettingsReader`,
`AccountMetricsReader`, `EmailSearcher`, `KeywordInsightsReader`,
`KeywordActioner`, `BudgetWriter`). **LinkedIn is the
`AccountMetricsReader`, `AccountTotalsReader`, `EmailSearcher`, `KeywordInsightsReader`,
`KeywordActioner`, `CreatePreflighter`). **LinkedIn is the
only implementation today** — it is the only platform with an upstream signal to cross-check
a connection's configured account/org pairing against.

```go
VerifyAccountOrg(ctx, projectID, platform) error
```

`LinkedInDispatcher.VerifyAccountOrg` (`internal/dispatch/linkedin.go`) backs the connection-test
endpoint's extra LinkedIn cross-check (`ConnectionService.TestLinkedinAds`, see
[internal-service.md](internal-service.md)'s "LinkedIn org/account pairing verification"
section). It is a per-project READ, so it
resolves through `resolveLinkedInOwnedDiscoveryCredentials` (`d.creds.resolveOwned`, no LF
system fallback) rather than the way `Dispatch` resolves (`d.creds.resolve`) — honoring the
forced-system fallback here would let a connection-test on a project with no LinkedIn
connection of its own silently verify the LF SYSTEM row's pairing instead of reporting that the
project has nothing to test. It builds the client through the shared `linkedinCredentials`
helper (carrying the refresh token and connection identity) rather than a bare access token,
and wraps the resulting client-call error with `res.systemScoped(linkedinExpiry(...))` like
every sibling LinkedIn call, so an expired or revoked credential is attributed to the
connection row that owns it and reported as a real `domain.ErrConnectionNotUsable` failure —
never folded into `linkedin.ErrOrgVerificationInconclusive`, which is reserved for a
connection/transport/pagination failure of the discovery walk that proves nothing about the
pairing (see [internal/platform/linkedin](internal-platform-linkedin.md)'s "Org/account
reference verification" section).

**This method is also where that platform sentinel is CONVERTED into the domain one**, and the
conversion is a safety boundary rather than a re-tag. The platform error wraps a chain that can
render the full discovery request URL, pagination cursor included; `VerifyAccountOrg` returns
`fmt.Errorf("%w: %s", domain.ErrOrgVerificationInconclusive, linkedin.SafeInconclusiveDetail(verr))`
— the fixed classified string only, with the original chain deliberately DROPPED. This is the
only layer that knows both the service's contract and this client's types, so doing it here is
what lets `internal/service` classify the outcome without importing
`internal/platform/linkedin` at all, exactly as it does for `ErrKeyUnavailable` and
`ErrConnectionNotUsable`. `TestLinkedIn_VerifyAccountOrg` pins both halves with a subtest whose
test transport refuses the discovery dial (`platformtest.RefusedDialTransport` from the shared
`internal/platform/platformtest` test-support package, a real `http.Transport` that fails the
connect with `ECONNREFUSED` instead of racing the OS for a closed port, issue #206) and
asserts the result `errors.Is`
`domain.ErrOrgVerificationInconclusive`, is NOT `linkedin.ErrOrgVerificationInconclusive`, and
carries neither the request path nor the base URL in its text.

The CONFIRMED outcomes are converted in the same place and for the mirror-image reason. The
client marks each of them with `linkedin.ErrOrgVerificationFailed`, and `VerifyAccountOrg`
re-tags that as `domain.ErrOrgVerificationFailed` — the sentinel `internal/service` uses as an
ALLOWLIST before echoing an error's own text into the operator-visible message. That tag is
additive and adds no text: it is attached through a small unexported error type whose
`Error()` forwards to the wrapped error and whose `Is` answers for the sentinel, because
`fmt.Errorf("%w: %w", …)` would render a second "verification failed" sentence in front of the
facts the operator actually needs, and `errors.Join` would put a newline in a single-line API
message. The dispatcher's OWN verdict — a stored pairing missing either id — carries the same
tag for the same reason, so the one message that names the field to repair survives to the
caller. Errors that are neither inconclusive nor confirmed (the credential escapes that
`linkedinExpiry` has just classified) pass through untagged and are classified upstream by
their own sentinels.

A THIRD outcome is converted here too, and it is checked **before** `systemScoped` runs.
`linkedin.ErrAccountDiscoveryRejected` — a non-`429`, non-`403` `4xx` on the discovery walk —
becomes `fmt.Errorf("%w: %w: %w", domain.ErrServiceDefect, domain.ErrAccountDiscoveryRejected, verr)`.
Both domain sentinels are attached because they answer different questions: `ErrServiceDefect`
selects the typed 500, and `ErrAccountDiscoveryRejected` is the reason token
`unusableConnectionReason` logs. A status sentinel wrapped WITHOUT a reason sentinel logs
`unclassified`, so the two travel together on every arm that adds one.

Ordering matters. `res.systemScoped` is a no-op unless the error already carries
`domain.ErrConnectionNotUsable` (`creds.go`), so it cannot mis-attribute this error — but placing
the check first also keeps a rejected REQUEST from ever reaching the `ErrOrgVerificationFailed`
re-tag below it and being echoed to an operator as a verdict about their connection. The walk
embeds neither the stored account id nor the configured org id; there is no verdict in it to
report. `TestLinkedIn_VerifyAccountOrg` pins this with a subtest whose handler answers `400` and
asserts the result is `domain.ErrServiceDefect` and is NEITHER
`domain.ErrOrgVerificationFailed` nor `domain.ErrOrgVerificationInconclusive` — the two buckets
it would otherwise silently land in, neither of which names this service as the party who has to
act.

Missing `accountID`/`org_id` is checked explicitly here too, because verifying a pairing needs
both ids present and the discovery resolver only requires the credential to be otherwise usable;
the client applies its own shape guards independently, so an id that is absent or non-numeric is
refused whichever way it arrives.

Because the resolver is `resolveOwned` while `Dispatch` uses `resolve`, the two diverge under
`LFX_FORCE_SYSTEM_ADS_ACCOUNT`: in that mode a create runs on the LF system row while this
verification still answers about the PROJECT's row. That is the intended reading — the
connection test reports on the connection it was asked about — but it means a passing test in
forced mode is not a prediction about the account a create will use.

That resolver choice is pinned by two subtests in `TestLinkedIn_VerifyAccountOrg`
(`internal/dispatch/linkedin_test.go`) that turn `LFX_FORCE_SYSTEM_ADS_ACCOUNT` on — the only
condition under which `resolve` and `resolveOwned` differ, and therefore the only way a test can
tell them apart. One proves a project with no connection of its own is REFUSED without any
request reaching LinkedIn (under `resolve` the LF row would answer, and the project would be
told its absent connection is healthy); the other proves a project that does have one is checked
against ITS org id, using an LF row carrying the same account id but a different org id so the
substitution would surface as a confirmed mismatch. Every other case in that file passes
unchanged with the two resolvers swapped, so without these the boundary is undefended.

## `ConnectionProber` (REQUIRED capability, LFXV2-2665)

All six paid/email dispatchers here implement `service.ConnectionProber`:
`ProbeConnection(ctx, projectID, platform) error`. Unlike `OrgReferenceVerifier` above, this is
**not** optional — every platform can be asked whether its stored credential still works, so a
dispatcher that cannot be asked is mis-wired rather than exempt, and the orchestrator answers a
missing one with `domain.ErrServiceDefect` + `domain.ErrConnectionProbeUnwired` instead of nil.
Silence would be the worst possible answer: the connection test would report `OK: true` having
reached no platform at all, which is the exact defect this work removes.

| Dispatcher | Probe call | Account check |
| --- | --- | --- |
| `GoogleAdsDispatcher` | `ProbeAccountReach` | reached / reached-but-not-capable / unreachable (see below) |
| `MetaDispatcher` | `ListAdAccounts` | `meta.ValidateAccountID` pre-send, then configured id ∈ list (`trimMetaAccountPrefix` still normalizes `act_` on both sides, for the upstream side) |
| `RedditDispatcher` | `VerifyAccount` → `GET /ad_accounts/{id}` | direct — the stronger form |
| `TwitterDispatcher` | `VerifyAccount` → `GET` account root | direct — the stronger form |
| `MicrosoftDispatcher` | `ListAdAccounts` | configured id ∈ list |
| `HubSpotDispatcher` | `AuthenticatedPortalID` (token-info) | **none** — the token IS the account |

For the five ad platforms an unconfigured `account_id` is a **failure**, because such a
connection cannot run a campaign at all. HubSpot is the exception in both directions, and the
reason is that `portal_id` is not an account selection: **nothing routes on it.** Its only
readers are `email.go` and `lists.go`, which interpolate it into `app.hubspot.com` deep links
for assets that already exist; the portal a campaign lands in is the token's own, derived by the
client — the same fact `ReadMetrics`' provenance guard records above. So HubSpot's probe asks
only whether the token authenticates, and a `portal_id` that is blank, stale, or mismatched
answers `OK: true`. A mismatch is logged as a warning, because a stale value builds deep links
into a portal the operator is not looking at, but it is a link-building defect rather than a
verdict on the connection — failing it would report a working connection as broken, and
`accountNotReachable`'s "does not reach" would be false on top of that.

That warning carries the **authenticated** portal and not the configured one. The derived value
is the point of the line — it is where the dead links actually resolve, and it exists nowhere
else — while the configured value is the operator's own stored input, already sitting on the
connection row the same line names by `project_id`. Logging it would copy operator-supplied data
into the log stream for a diagnostic the row answers on its own.
`TestHubSpotProbe_MismatchLogsOnlyTheDerivedPortal` pins the asymmetry, because a later reader
sees half a pair and completes it.

HubSpot's `probeSubject` is therefore built with **no `accountID` at all**. `where()` renders
that field as "for account X" on a confirmed verdict, so seeding it with `portal_id` put the one
value this section documents as routing nothing into the single message an operator reads as
naming the thing that failed. It is the only probe whose subject is account-free, for the same
reason it is the only one that checks no account: the token IS the account.

### Why Google Ads is the one probe that does not check membership

The other two membership probes ask a list whether it contains the configured id. Google Ads
cannot, because the list it would ask is the account **picker's**, and in manager mode that list
is filtered: `listManagerClients` requests `status = 'ENABLED'` and drops `manager` rows, because
those are the accounts a campaign may be created in.

Presence in that list is sound — it proves the connection can dispatch. **Absence proves
nothing.** A suspended, cancelled or closed account, and a sub-manager account, are all reached
perfectly well by the credential and all missing from it. Read as membership, each produced the
confirmed, operator-facing verdict *"the google ads credential authenticates but does not reach
account X"* about a credential that reaches X — sending the operator to repoint an account id
that was correct, for a problem that lives in the Google Ads UI.

So the probe asks its own question. `googleads.Client.ProbeAccountReach` runs the same
hierarchy walk **unfiltered** and returns one of four `AccountReach` values, and the dispatcher
renders three verdicts from them: `accountIsManagerAccount`, `accountNotEnabled`, and
`accountNotReachable` — which is now a true statement, because the walk behind it no longer
drops anything. The remedies genuinely differ: a manager account means the connection names the
wrong LEVEL of the hierarchy, a disabled one means the account needs reinstating upstream, and
only the third is "this connection points at an account you cannot reach".

The picker's own query is untouched — `listManagerClients` still sends exactly the predicate it
always did, and both queries are separate consts so neither caller can silently acquire the
other's filter. `AccountUnreachable` is the **zero value** deliberately, so a reach returned
alongside a non-nil error never reads as reachable. The platform's `status` string is compared
against inside the client and never travels to a message: it is upstream text, and the
confirmed-verdict arm is echoed to the operator verbatim.

Flat mode (no `login_customer_id`) gets the same four values, in two legs.
`customers:listAccessibleCustomers` is itself unfiltered, so an absence there really does mean
the credential does not address the account — but it carries neither the manager flag nor the
status, and membership ALONE was a false success: a manager account appears in that list and
cannot hold a campaign, so a connection naming one tested green and failed at the first create.
That is the production failure this endpoint exists to catch, produced by the endpoint meant to
catch it. Presence is therefore followed by `selfReach`, which reads the configured account's OWN
customer record — `SELECT customer.id, customer.manager, customer.status FROM customer`, issued
under that customer, with no `WHERE` and no hierarchy walk, because `customer` under a customer IS
that one row. It reads `customer` rather than a narrowed `customer_client` deliberately:
`customer_client` is documented as a link resource belonging to MANAGER customers, so asking for
it in flat mode — where there is no manager — rests on behaviour the contract does not promise,
and an empty result there is indistinguishable from an account the credential cannot reach. See
`docs/knowledge/code/internal-platform-googleads.md` for the full reasoning.

The second leg's failures stay errors rather than becoming verdicts. Neither `AccountReachable`
(a success nothing established) nor `AccountUnreachable` (a confirmed verdict contradicting the
enumeration that just named the account) is honest for "reached, properties unknown", so the
error reaches `probeClass`, where `ProbeInconclusive`'s default for an error the package does not
recognise makes it inconclusive. `TestProbeAccountReach_FlatMode` pins all of it.

### Why the Microsoft probe carries the configured customer and the picker does not

`cachedMicrosoftClient` builds the dispatch client with the stored `customer_id`, and
`doCustomerRequest` sends it as the `CustomerId` header on every request — so a campaign runs
under that customer and no other. The probe must therefore enumerate under that customer too.

It used to pass a ZERO `AccountConfig`, which makes `discoveryCustomerIDs` walk every
`CustomerRole` the credential holds. A connection whose `customer_id` was stale or simply wrong
then passed its test whenever the configured account was reachable under some OTHER customer, and
failed at campaign creation under the customer actually stored. `customer_id` is operator-settable
through the connection config API, so that is a reachable state rather than a theoretical one.

This is **not** the narrowing the Google Ads probe refuses, and the difference is whose filter it
is. There the filtered walk belonged to the account PICKER and had nothing to do with dispatch, so
absence from it proved nothing. Here the narrowing IS dispatch's, so absence from the enumeration
is the true statement "not reachable as this connection is configured" — the verdict the operator
needs, pointing at the account fields rather than the credential.

With no customer configured the zero `AccountConfig` is still right, for the reason `ListAccounts`
documents at length: the credential is then the whole question, and only walking every
`CustomerRole` covers the set.

`ListAccounts` — the account PICKER — keeps the zero config in both cases and deliberately does
not scope to the stored customer, because its own contract promises every account the credential
reaches. The two callers ask different questions, so they get different scopes.

### Why the Reddit probe is the one that builds its own client

Every `ProbeConnection` resolves credentials through `d.creds.resolveOwned`. Reddit's, alone,
also took its **client** from the shared cache — `resolveRedditClientWithCreds` ends at
`d.clients.buildOnce`, which holds the built client for the life of the connection row version.

Two caches then compose, and neither is wrong on its own. `reddit.Client` holds its OAuth access
token until the expiry buffer, so `refreshToken`'s fast path returns the cached token without a
token-endpoint round trip at all; `buildOnce` keeps that client, and therefore that access token,
alive past the call that minted it. A probe served from the cache authenticates with a token some
earlier dispatch obtained and **never presents the stored refresh token**. A refresh token
revoked an hour ago then answers `OK: true` until the access token ages out — the exact
production failure this endpoint was built to catch, reproduced by the endpoint that exists to
catch it.

**One-shot probe clients also scope their token refresh to the probe.** `googleads`, `microsoft`
and `reddit` run their token refresh under a single-flight whose leader detaches the call with
`context.WithoutCancel` — the right default for a client that OUTLIVES a request and is shared by
many waiters, since one caller's cancellation must not tear down a refresh the others are parked
on. Neither reason holds for the client a probe builds, uses for one enumeration and drops: nothing
else will ever read its cache, and the detached refresh runs on the platform's own request timeout,
which is LONGER than the bound `ProbeConnection` puts on the whole probe — so cancelling the probe
left a goroutine, a socket and a file descriptor alive to finish work already unreachable, per
probe, on every connection, on platforms whose token endpoint is the slow part. Each of the three
packages therefore exports `WithCallerScopedTokenRefresh()`, and the probe construction paths here
pass it: `GoogleAdsDispatcher.resolveOwnedGoogleAdsDiscovery` takes variadic `extra` options for
exactly this (the monitor read keeps the detached default), `MicrosoftDispatcher.ProbeConnection`
appends it at construction, and `resolveRedditClientWithCredsCache`'s `!useCache` branch — the one
that already refuses to read or write the cache — passes it too. Every one of those call sites
COPIES `d.opts` (`append(append([]X(nil), d.opts...), extra...)`) rather than appending in place,
because appending to a slice the dispatcher shares can publish one caller's extra option to the
next through a reused backing array. The option is documented as safe only on a client no other
caller shares; on a shared one it reintroduces exactly the tear-down the single-flight exists to
prevent. `token_refresh_scope_test.go` in each of the three packages asserts BOTH directions.

`resolveRedditClientWithCredsCache` makes the cache a caller's choice rather than an invariant,
and `ProbeConnection` is the one caller that passes `useCache=false`. A parameter rather than a
second copy of the function, because every validation above the build — the resolve, the decode,
the completeness checks — is the part a probe most needs to keep. It does not WRITE the cache
either: seeding it would hand the next dispatch a token minted for a connection test, and
re-couple the two lifetimes this separation exists to keep apart.

This is an outlier being corrected, not a new rule. `googleads`, `meta`, `hubspot`, `microsoft`
and `twitter` each already construct their client inside `ProbeConnection`; Reddit was the only
one that did not. `probe_fresh_client_test.go` pins both directions — a revoked refresh token
must fail the probe even with a valid cached access token, and a probe must not decide which
token the next campaign creation runs on.

### The three verdicts decided before anything is sent

`noAccountConfigured`, `accountIDNotUsable` and `customerIDNotUsable` are verdicts, not failures to check: campaign
creation on such a connection cannot succeed, which is the question the test asks. Both are
decided **before** the upstream call on every probe, and the ordering is load-bearing on the two
enumerating platforms. Google Ads and Meta reach the same empty-account verdict through
`probeMembership`, but only on the path where the enumeration SUCCEEDS — deferring the check let
an unrelated 5xx classify inconclusive and answer with a platform that could not be reached — an
outage to wait out — for a connection naming no ad account at all. `TestProbeConnection_NoAccountIsDecidedBeforeTheCall` asserts both the verdict
and that nothing was sent.

`accountIDNotUsable` covers the narrower case Reddit's client can raise from its own path guard:
an account id that cannot be concatenated into a request at all. It is kept apart from the
credential-rejection arm deliberately, and so are both of X's and Reddit's pre-send sentinels —
`ProbeCredentialRejected` claims neither `reddit.ErrInvalidAccountID` nor
`twitter.ErrAccountNotConfigured`, because the platform never evaluated the credential, and
"your credential was rejected" sends an operator to re-authorise a connection whose only broken
part is a value they can see on the row. The dispatchers intercept both sentinels next to their
`ErrAccountNotSelected` arms, which is also what keeps them out of the inconclusive default.

Meta and Microsoft need the same **shape** check, and for a sharper reason: on both, the stored
id was being held to a WEAKER rule than the one dispatch applies to it. Meta's membership test
strips `act_` from both sides, so a legacy row storing the bare `123` compared equal to the
enumerated `act_123` and passed — while `MetaDispatcher.Dispatch` hands the stored id to
`meta.AccountConfig` untouched and `meta.Client.CreateCampaign` rejects it on `accountIDRE`.
Microsoft's probe validated `customer_id` but not `account_id`, and builds its discovery client
with `CustomerID` only, so `Client.validateAccountIDs` — the dispatch-path caller of
`microsoft.ValidateAccountID` — never ran on the probe path at all; a stored `0` or a 19-digit
value above `MaxInt64` therefore bought an upstream enumeration whose transient 5xx would
classify inconclusive and blame an unreachable platform. Both now call their platform's `ValidateAccountID`
before anything is sent and answer `accountIDNotUsable`. The generalisation is the one the
twitter and microsoft concepts already state: a STORED id must be held to the rule its own
dispatch path applies, never to the looser one a comparison happens to tolerate.
`TestMetaProbe_BareNumericStoredIDIsRefusedBeforeTheCall` deliberately serves `act_123` upstream,
so it fails loudly if the guard is dropped and the normalisation relied on again;
`TestMetaProbe_CanonicalStoredIDStillPasses` is the other half, pinning that the guard refuses
only what dispatch refuses.

Google Ads needs a **shape** check there as well as an emptiness check. Its `account_id` accepts
the dashed form the Google Ads UI displays — `866-674-6580` — which `ListAccessibleCustomers`
answers in the undashed form and can never contain, so without the check the membership test
missed and the probe answered "the credential authenticates but does not reach account
866-674-6580" about a credential that reaches that account perfectly well under the id Google
actually uses. The dispatcher calls the client's own exported `googleads.ValidateCustomerID`
rather than restating the pattern, and answers `accountIDNotUsable`. The design layer now
declares a `Pattern` on that field as well (see [design](design.md)), which closes the HTTP door
the dashed id arrived through; the runtime check stays because Goa validates only what comes in
over HTTP, and because rows stored before the pattern landed still carry the dashed form.

`customerIDNotUsable` is the same class for the OTHER operator-settable identity, Microsoft
Advertising's `customer_id`, which scopes the whole enumeration rather than naming the account.
`discoveryCustomerIDs` always refused a non-numeric or non-positive value — correctly — but with
an unsentineled error, which neither probe predicate recognised, so `ProbeInconclusive`'s
unrecognised-error default answered `true` and the service reported an unreachable platform for a
connection that can never dispatch — an outage in place of the field on the row that can be fixed. `microsoft.ValidateCustomerID` (exported for exactly this, alongside
`microsoft.ErrInvalidCustomerID`) is now consulted before the call, and the verdict is kept
separate from `accountIDNotUsable` because the operator has to know which of the two fields on
the same row to fix. `TestMicrosoftProbe_MalformedCustomerIDIsAVerdictNotInconclusive` pins it
over `abc`, `0`, `-1`, `1.5` and an int64 overflow.

`customerNotReachable` is that same field's POST-call sibling, and the pair is the clearest
illustration of why this file splits verdicts by remedy rather than by status. `customerIDNotUsable`
is decided here, from this service's own identity rule, and says the stored value cannot name a
customer at all. `customerNotReachable` is decided by Microsoft, after the credential
authenticated: the value is a well-formed customer identity, and `AccountsInfo/Query` answers
`400` because that customer does not exist or these credentials cannot reach it. Both are
`customer_id`; neither is the credential, and neither is the account.

That `400` used to match NEITHER predicate — `microsoft.ProbeCredentialRejected` claims `401`/`403`
and `microsoft.ProbeInconclusive` claims `429`/`408`/`5xx` — so `probeClass` fell to its default
arm and raised `domain.ErrServiceDefect`: a typed `500` that pages the service team for a stale
value on the operator's own connection row. `microsoft.ProbeConfiguredCustomerRejected` now claims
it, and `MicrosoftDispatcher.ProbeConnection` asks that predicate BEFORE `probeClass` — the same
shape as Reddit's and X's `ProbeAccountUnreachable` arms, and for the same reason: a confirmed
failure neither standard predicate can state without sending the operator to the wrong field.

The predicate is deliberately narrow on both axes, and the second axis is what keeps it honest. It
claims a `400` only when the customer id came from the CONNECTION ROW. With none configured the id
is one the client read out of `User/Query` moments earlier and the request body is otherwise
composed entirely by this service, so a `400` then is our defect and must keep reaching the defect
arm; `markConfiguredCustomerRejection` carries that provenance, and
`TestListAdAccounts_ADiscoveredCustomerRefusedStaysADefect` pins it. No error-code allowlist sits
on top of the status check: `apiError` does carry parsed `ErrorCodes`, but the Customer Management
codes for a missing or unreachable customer are pinned by nothing in this repo, and a guessed
literal that never matched would have restored the paging `500` while looking handled.
`TestMicrosoftProbe_RefusedConfiguredCustomerIsAVerdictNotAServiceDefect` pins the dispatch-level
answer, including that the sentence names the customer id.

Unlike its three siblings above, it carries NO `ErrConnectionProbeNotAttempted` marker: the
enumeration was sent and Microsoft answered it, so the call belongs in the upstream series. It also
names no account, because reaching it means the enumeration never completed — under a corrected
customer the configured account may well be reachable, and `accountNotReachable`'s sentence would
send the operator to repoint two fields when one is wrong.

All three of the pre-send verdicts carry `domain.ErrConnectionProbeNotAttempted` alongside `ErrConnectionProbeFailed`,
built through `preSendProbeVerdict`. The marker changes nothing an operator sees — same status,
same sentence — and has exactly one reader, `Orchestrator.ProbeConnection`'s metrics arm, which
must not book an upstream call for a platform that was never contacted. `probeMembership` renders
the same no-account sentence WITHOUT the marker, because reaching that line means an enumeration
completed and a real call belongs in the upstream series;
`probe_not_attempted_test.go` pins both halves verdict by verdict.

### The one verdict that is not about the credential or the account

`requiredConfigMissing` answers for a connection field that is neither an id nor a credential but
without which the platform rejects every campaign create. Reddit's `conversion_pixel_id` is the
only one today: `reddit.Client.CreateCampaign` refuses EVERY objective when none is configured
(confirmed against the live API, not just the documented `conversions` case — see
[reddit](internal-platform-reddit.md)) and refuses it before any upstream call, so the rejection
is a certainty rather than a prediction. Without this verdict a Reddit connection with a working
credential and a reachable account answered `OK: true` and then failed on first use — the exact
"tests clean, fails on dispatch" shape LFXV2-2665 exists to remove.

It runs **after** `VerifyAccount`, not before it, and is therefore the one local refusal that is
deliberately NOT marked not-attempted. A connection can be broken twice over, and answering the
pixel first would send an operator to fill in a field on a connection whose real problem is a
dead credential — they would learn the actual problem on a second round trip. Running reachability
first also means a real upstream call has happened by the time this verdict is reached, so its
sample belongs in the upstream series like any other post-call verdict. The probe reads the pixel
through `reddit.Client.ConversionPixelID()`, the same account config `CreateCampaign` reads, so
the two cannot disagree about what "configured" means. `probe_reddit_pixel_test.go` pins the
verdict, its wording (it names the field and says the credential authenticated), the absence of
the marker, and the ordering.

"Rejects every create" is scoped to what the **connection** supplies, and the distinction is
worth stating precisely because Reddit's pixel can also be carried per campaign:
`reddit.CampaignInput.ConversionPixelID` is preferred over the account config when set, and
`RedditDispatcher.Dispatch` passes `redditConfig.conversionPixelId` straight into it
(`internal/dispatch/reddit.go:178`) — so a brief carrying its own pixel dispatches fine on a
connection that has none. That override is documented (`docs/api-catalog.md`), is not deprecated,
is not narrowed by this verdict, and is pinned by
`TestCreateCampaign_CampaignPixelOverridesAnAccountWithNone`.

The verdict is still `OK: false`, because the override is the exception and not the
configuration. The pixel identifies the advertiser and belongs to the ad ACCOUNT; the service
supplies no default for it, so every brief that omits the optional override — which is what
"optional" means — is refused by `reddit.Client.CreateCampaign` before any upstream call on a
connection configured this way. Reporting such a connection healthy on the strength of a field
each individual brief would have to re-supply is the "tests clean, fails on first use" false
positive the endpoint removes, and the verdict names the field and where to find it either way.
This is the one probe verdict that is a judgement about the product rather than a certainty
about the platform, so it is stated as such here rather than presented as the only possible
reading.

### The verdict a 404 earns on Reddit and X

`accountNotReachable` is also reached WITHOUT an enumeration on the two probes that name the
configured account in the request path. Both packages export a third predicate,
`ProbeAccountUnreachable`, matching a `404` on that account read; the dispatchers consult it
immediately before `probeClass`.

Neither standard predicate can state that outcome. Claiming it as a rejection — which both
packages did until this was split out — renders "rejected the stored credential" about a
credential the platform had just honoured, sending the operator to re-authorise instead of to
repoint the account. Leaving it to fall through matches NEITHER predicate, because an `apiError`
is not inconclusive, so it becomes `ErrServiceDefect`: a typed 500 that pages us about a
connection the operator can fix themselves. The predicate lives in the platform packages because
`apiError` is unexported in both — the dispatcher cannot read a status code it has no type for.
`TestProbe404IsUnreachableNotRejected` pins both halves, verified by deleting each arm.

### Every probe resolves `resolveOwned`, never `resolve`

This is the design constraint the whole feature rests on, and it is the same trust boundary
`VerifyAccountOrg` documents above. Every other dispatch path may fall back to the shared LF
SYSTEM row under `LFX_FORCE_SYSTEM_ADS_ACCOUNT`; a connection TEST must never take it. "Is this
project's connection good?" answered from a borrowed row reports a connection the project does
not have as healthy, and nothing in the response reveals the substitution.

Where a probe needs the dispatcher's existing resolve chain, that chain was **parameterized** by
its credential entry point (`credsResolver`) rather than copied — the shape the Reddit adapter
already used, now also in the Google Ads, Meta and HubSpot adapters. Threading the resolver keeps
the two paths from drifting: a credential rejected at dispatch cannot be accepted by the test,
which is the property that makes the test worth trusting at all.

`internal/dispatch/probe_owned_resolver_test.go` pins it from SOURCE, via `go/ast`: it walks every
non-test file here, finds each `ProbeConnection` (plus any `resolve*` helper it calls in the same
file), and fails if the path reaches `d.creds.resolve` or never reaches `d.creds.resolveOwned`. An
explicit `wantProbeConnectionDispatchers` list means DELETING a method fails too. The check is on
source rather than behaviour because the failure is silent by construction — a `resolveOwned`
swapped for `resolve` compiles, passes every functional test that uses a project WITH its own
connection, and misbehaves only for the projects that do not.

### The three-predicate vocabulary and why ORDER is load-bearing

Each `internal/platform/*` package exports three predicates over its own error types —
`ProbeCredentialRejected(err) bool`, `ProbeInconclusive(err) bool` and `ProbeNotSent(err) bool` —
and one shared classifier here (`probeSubject.probeClass`) consults them **in that order** for all
six platforms. Only the first two decide anything an operator sees:

| Predicate outcome | Sentinel | Result at the service layer |
| --- | --- | --- |
| rejected | `domain.ErrConnectionProbeFailed` | `OK: false`, message echoed |
| not rejected, inconclusive | `domain.ErrConnectionProbeInconclusive` | `OK: false`, with a message naming the unreachability rather than the credential |
| neither | `domain.ErrServiceDefect` + `domain.ErrConnectionProbeRequestRejected` | typed **500** |

`ProbeInconclusive` returns `true` for an error it does not recognise — it has to, because an
unrecognised error proves nothing about the credential and the alternative is reporting
connections broken on guesses. The consequence is that a revoked credential satisfies **both**
predicates on most platforms, and only the evaluation order decides which verdict the operator
sees. Reverse it and a revoked refresh token classifies as inconclusive and is reported as a
platform that could not be reached — sending the operator to wait out an outage that is not
happening instead of to re-authorise, which hides exactly the verdict this change exists to
surface. `TestProbeClass_EvaluationOrderIsLoadBearing` exists
for that one line.

"Neither predicate" is deliberately NOT folded into inconclusive: it means the platform refused a
request this service BUILT, which is not a verdict on the credential, and treating it as
inconclusive would silently stop testing anything the day an endpoint moves.

`ProbeNotSent` is the third member. Here, on the probe path, it decides nothing an operator sees
— though `internal/platform/googleads` has a second caller where it does, separating `NOT_SENT`
from `REJECTED` on a negative-keyword outcome. It
answers only whether the request whose failure ENDED the probe left this process at all, and it
has to be asked HERE because the
platform error chain is dropped at this boundary: past `probeClass` nothing downstream can tell a
request a provider answered badly from one no provider ever received. When it matches, the
inconclusive outcome is wrapped in `notSentInconclusiveError`, which answers `errors.Is` for
`domain.ErrConnectionProbeNotAttempted` and is read by exactly one caller —
`Orchestrator.ProbeConnection`'s metrics arm. A DNS failure or a refused connection is a real
fault, but it is this deployment's network at fault rather than the provider, and recording it on
`campaign_upstream_call_duration_seconds` inflates that provider's error rate for something no
provider did. The operator-facing answer does not move: the connection still could not be
verified, and the advisory still says so.

The predicate's subject is the FAILING request, not "no bytes at all", and the difference is
load-bearing on `googleads`, `microsoft` and `reddit`, which probe on two legs — a token refresh,
then an account read. A refresh that SUCCEEDS before the account read fails to dial still carries
the marker. That is deliberate and it is the cheap direction: `recordUpstream` is handed the
probe's non-nil error, so the sample suppressed here would be an **error** sample, and recording
it books this deployment's own DNS or egress fault against the provider's error rate — the exact
inflation the marker exists to prevent. What is given up instead is one SUCCESSFUL token call,
which hides no provider failure from anyone. Narrowing the marker to a never-sent FIRST leg trades
a harmless undercount for the miscount the mechanism was built to stop.

A caller that gives up BEFORE the probe starts is the one context error the predicate claims, and
five packages claim it. `googleads`, `microsoft` and `reddit` answer a context already done at
their token path's ENTRY check with a package-local `errTokenContextAlreadyDone` wrapped around
`ctx.Err()`. `meta` and `twitter` have no token leg to guard — Meta carries a long-lived access
token as a header, X signs each request with OAuth 1.0a — so each marks the entry of its single
shared request path (`Client.do`, `Client.doRequestAbs`) with an `errRequestContextAlreadyDone`
of the same shape. Either way the package's own `ProbeNotSent` reads its own marker. Unmarked,
the bare `ctx.Err()` fell through the `false` default — on the two-leg platforms
`probeReachedThePlatform` found no local sentinel to name, and on Meta and X the context error
came back out of `http.Client.Do` wrapped as a `transportError`, a shape the predicate does not
recognise — so this deployment's own cancellation was booked as an upstream **error** sample
against the provider for a call that never left the process. Only the ENTRY check is marked, on
all five: the waiter select inside a coalesced refresh returns `ctx.Err()` too, and so does a
mid-flight cancellation on a later retry attempt, but bytes may already be on the wire at either
point, so the same claim would be false and the `false` default is the right answer. The marker
wraps rather than replaces, so `errors.Is(err, context.Canceled)` still answers. On Meta and X it
also sharpens `createOutcomeAmbiguous`, which had been reading the `transportError` as "the
mutation MAY have been applied" for a request that demonstrably was not.

A `408` belongs with `429` and `5xx` in `ProbeInconclusive`, not with the refusals, and this was
true on the token leg before it was true on the account leg. A `408` means the endpoint or an
intermediary gave up waiting for the request: nothing evaluated the credential, and the same call
can succeed on a retry — both of which a rejection promises the opposite of. `googleads`,
`microsoft` and `reddit` already read it that way when refreshing a token, but every platform's
`apiError` arm recognised only `429` and `>= 500`, so an account-read `408` matched NEITHER
predicate, fell through `probeClass`'s default arm and reached the operator as a typed **500**
service defect — paging us for a timeout.

Its default runs **opposite** to `ProbeInconclusive`'s, on purpose. `ProbeInconclusive` answers
`true` for an error it does not recognise, so an unproven connection is never reported as proven;
`ProbeNotSent` answers `false`, so an unrecognised error stays on the upstream series rather than
vanishing from it. `notSentInconclusiveError` is kept separate from its sibling
`preSendProbeVerdictError` — which carries the same marker for a CONFIRMED pre-send verdict —
because each enforces the opposite invariant: that one may only ever wrap a confirmed verdict, this
one only ever an inconclusive outcome, so a probe that reached nothing can never harden into a
failure just because the wrapper made it convenient.

The classifier also **drops** the platform error chain rather than wrapping it. The rejection arm
is the one class echoed verbatim to the caller, and these clients render request URLs and raw
response bodies; three of them (`googleads`, `reddit`, `microsoft`) carry the client secret and
refresh token in the token-request body they would otherwise quote. Confirmed-verdict text is
authored here, never copied from the platform.

## HubSpot image upload (`UploadImage`) and the shared write taxonomy

`HubSpotDispatcher.UploadImage` implements `service.ImageUploader`: it resolves the project's
connection WITH its credentials (a missing files scope is a 403 that arrives after a clean
resolution, so the origin has to be carried in) and hands the bytes to
`hubspot.Client.UploadImageBytes`. A refused image is tagged `domain.ErrInvalidImage` and is NOT run
through the platform-outcome taxonomy: nothing reached HubSpot, so calling it rejected, never-sent or
unconfirmed would each send the operator to the wrong remedy. A transport failure on the upload
stays UNCONFIRMED (the Files call does not pass through the client's pre-send check), which is the
right reading for a write whose bytes may have left and is safe because the upload is idempotent.

`tagHubSpotWriteError` is the translation of a MUTATING HubSpot call's error into the domain
sentinels the service classifies on (permission, definite rejection, never-sent, else untagged),
extracted from `CreateCampaign` so the two writes share one taxonomy and cannot drift. The
`TestHubSpot_LatePermissionFailureCarriesTheCredentialOrigin` table covers both.

`UploadImage` is the only way a user-supplied hero reaches an email: the URL it returns is sent as
`hubspotConfig.heroImageUrl`, and staging re-hosts it (a second, smaller file when HubSpot's CDN
serves an optimised copy; see the client page). The survey layout
(`hubspot.LayoutSurvey`, which both survey and report briefs use) places the hero directly under
the LF Research logo band, above the body; nothing about that placement is specific to an uploaded
hero.

## HubSpot campaign capability

`HubSpotDispatcher` implements `service.CampaignSearcher`: `SearchCampaigns` and
`CreateCampaign`, backed by the client's two campaign operations. `projectID` selects which
connection's credential to use — and therefore which PORTAL is visible, since HubSpot connections
are stored per project with their own token and `portal_id` and a project with none resolves the
LF system connection via `credsSource`.

**The create translates platform errors into domain sentinels HERE**, which is the layer that
talks to the platform. The service must tell a definite rejection (nothing created, report it as
such) from an unconfirmed outcome (verify before retrying) from a failure that never left this
process — and it must do so without importing a platform client to read its unexported error
types, which would invert service → dispatch → platform.

Three sentinels carry it: `ErrPlatformRejected` (HubSpot answered and refused),
`ErrPlatformPermission` (narrowing that to 401/403, because retrying another name cannot fix a
permission problem) and `ErrPlatformNeverSent` (a dial failure or already-cancelled context).

`ErrPlatformNeverSent` is carried ALONE, deliberately. Joining `ErrPlatformRejected` onto it
reported two mutually exclusive events as one — HubSpot refusing on the merits versus HubSpot
never seeing the request — and it showed up immediately as `definite_rejection=true` in the
create's telemetry for a DNS failure. A caller that wants "nothing was created" therefore checks
BOTH sentinels, which is the honest shape given the remedies differ: one is about the request,
the other about the network. The service checks never-sent FIRST for that reason.

Anything not POSITIVELY identified is left untagged and treated as unconfirmed upstream. That
default is the safe direction for a non-idempotent write, and
`TestHubSpot_CreateCampaignTagsDomainSentinels` pins it with a 500 case — because a translation
that silently stopped happening would leave the service's own tests passing against sentinels
nothing produces.

## HubSpot: is a staged draft still there? (`UpstreamGone`)

`HubSpotDispatcher` implements `service.UpstreamPresenceChecker`, which the orchestrator asks
before it reuses a completed HubSpot email row (see `internal-service.md`, "A reused campaign whose
upstream object is gone"). A HubSpot slot takes no new version, so without it a draft deleted in
HubSpot was reused by every later Stage and the brief could never stage another.

`UpstreamGone` is `(true, nil)` only for a definite 404 on `GET /marketing/v3/emails/{id}`, read
in the portal the email was CREATED in. The id is a bare number that means nothing outside its
portal, so it applies the same provenance guard as `ReadMetrics`, and refuses before the read: a
row whose Result records no `portalId` (`ErrCampaignProvenanceUnknown`), and a token that now
authenticates into another portal (`ErrCampaignAccountMismatch`). A 404 there would say "not in
this portal", not "deleted". Every other answer (a refusal, a 5xx, an unreadable connection) is
an error, which keeps the reuse. A row with no `PlatformCampaignID` never reached HubSpot, so it is
`(false, nil)` without a request. The capability is asserted at compile time in
`hubspot_upstream_gone_test.go`, because a signature drift would otherwise make the orchestrator's
type assertion fail silently and bring the bug back.

## Google Ads: is a created campaign still there? (`UpstreamGone`)

`GoogleAdsDispatcher` implements `service.UpstreamPresenceChecker` too (#737), so a campaign
removed in Google Ads no longer holds its brief's slot. `UpstreamGone` is `(true, nil)` only when
`googleads.GetCampaign` returns its clean absence `(nil, nil)`: no campaign with that id, or a
REMOVED one, which the query excludes server-side. It reads under the customer the campaign was
created in, with the same guards as `ReadSettings`, before any request: a row recording no
creating customer (`ErrCampaignProvenanceUnknown` joined with `ErrCampaignAccountMismatch`) and a
connection that now resolves to another customer (`ErrCampaignAccountMismatch`). Every other
failure is an error, which keeps the reuse. Asserted at compile time in
`googleads_upstream_gone_test.go`.

## Microsoft keyword levers (LFXV2-2665)

`microsoft_keywords.go` gives `MicrosoftDispatcher` two mutating capabilities on a live
campaign: `KeywordActioner` (the EXISTING `apply-keyword-actions` endpoint) and the NEW
`NegativeKeywordAdder` (`add-negative-keywords`). The Google adapter and its files are untouched;
Google's keyword actions behave and respond exactly as before.

**Keyword actions follow Google's contract in guard order** (`dispatch/googleads.go`
`ApplyKeywordActions`): (1) `microsoft.ValidateKeywordActions` on the batch — a malformed batch
is `ErrKeywordActionInvalid` (400) even against an unprovisioned campaign; (2) provisioning —
a platform campaign id and the row's `adGroupId` (`microsoftChildIDs`), else
`ErrCampaignNotProvisioned`; (3) every action must name THAT ad group, checked from the row
before Microsoft is contacted; (4) provenance FAILS CLOSED (`microsoftKeywordLeverClient`: an
unrecorded creating account is `ErrCampaignProvenanceUnknown`, refused before credentials are
decrypted — stricter than `verifyMicrosoftAccountMatch`'s "unknown, proceed", as `WriteBudget`
is), then the account must match; (5) an ownership READ, `GetAdGroupKeywords`: every keyword id
must be a live, non-`Deleted` keyword of that ad group, else `ErrKeywordActionInvalid` with
nothing mutated. A failed read is returned DEFINITE (no mutate was built). The mutation's
whole-call ambiguity is wrapped `unconfirmedKeywordLeverError` (`Unconfirmed()`); per-item
outcomes map 1:1 onto `model.KeywordOutcome*`, anything unnamed → `UNCONFIRMED`.
`ResourceName` stays empty — Microsoft has no resource names.

**The keyword ids are Microsoft's own** `Keyword.Id` within an ad group, carried in the
existing `criterion_id`/`ad_group_id` fields. The design's id rule (digits only, canonical
positive int64, ≤19 digits) was never Google-specific — both platforms' ids are `long` — so the
request contract and its validation are unchanged for Google.

**Negative keywords** go through the same guards minus the ownership read: the only id sent is
the campaign's own, from the row (`microsoftCampaignIDRE`), so nothing the caller supplies can
address another campaign. Validation first (`ErrNegativeKeywordInvalid`), then provisioning,
provenance (fail closed), account.

**Deliberately a separate interface, not a `KeywordAction` kind.** A kind on the existing enum
would be delivered to every `KeywordActioner`, including Google's adapter, which has never been
taught what a live negative keyword is; a separate optional interface means only a platform that
implements the add can be asked to perform it. Three dispatchers implement it — Microsoft (here),
`RedditDispatcher` (`reddit_negative_keywords.go`) and `TwitterDispatcher`
(`twitter_negative_keywords.go`) — and every other platform answers
`ErrNegativeKeywordsUnsupported` → 400 (so does Reddit while
`REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` is off). The method takes a `revision`, Reddit's
compare-and-set token, which Microsoft and X refuse as an invalid batch.

**Reddit and X negatives (LFXV2-2665).** The shared batch check is `negative_keywords.go`
(`validateNegativeKeywordBatch`): Microsoft's text rules for every platform, the platform's own
match types (Microsoft Exact/Phrase, X Broad/Phrase/Exact, Reddit Broad only), and duplicates
refused under `textfold.Key` — the single simple-case-fold key (`internal/platform/textfold`)
that the X already-present lookup and the X echo check also use, because `strings.ToLower` keeps
σ and ς apart where `strings.EqualFold` does not. Reddit appends to the recorded ad group's
`excluded_keywords` in one whole-targeting PATCH (revision checked, 2,000 array elements, re-read
to confirm); X sends one paced `NE` keyword criterion POST per keyword (at most 20). Both answer
per item whenever any item has a definite outcome — `ALREADY_PRESENT`, `APPLIED`, or `FAILED`
with `REJECTED` / `NOT_SENT` — and error the whole call (UNCONFIRMED) only when every item is
UNCONFIRMED. See [keyword-targeting-reddit-x](../architecture/keyword-targeting-reddit-x.md).

X's already-present key is `targetingType + NUL + textfold.Key(collapsed value)`, collapsed
**inside** `twitterNegativeKey` for the reason the Google key is: the key is built from two sources
that do not arrive in the same shape — the request side is normalised by
`NormalizeNegativeKeywordText`, the present side is X's raw `TargetingValue`, normalised by nobody
— so collapsing in only one of them made them disagree on a stored `" free download"`,
`"free  download"` or non-breaking space, which then read as ABSENT and was sent again as a
duplicate criterion. Cheaper than the Google case (one paced POST per keyword, not an atomic
batch) but the same defect, so the same fix. It only ever makes the present-set match MORE, and
only for texts X itself treats as one keyword.

**Interaction with the status cascade.** Nothing about a keyword action is persisted, so after a
REMOVE the row's `keywordIds` still names the deleted keyword. On ACTIVATE `ToggleStatus` therefore
narrows them to the live ones (`microsoftLiveKeywordIDs`, under a bounded 10s sub-budget) before
the cascade; PAUSE never reads, and a keyword-stage rejection after the confirmed gate is reported
as a successful pause — see [internal/platform/microsoft](internal-platform-microsoft.md),
"Status toggle".

**⚠️ Known limitation, documented rather than fixed: ACTIVATE re-enables a keyword an operator
PAUSED through keyword-actions.** The cascade enables every recorded, live keyword, and keywords
are CREATED Paused, so a live status of Paused cannot tell "operator paused it" from "never
enabled". Recording operator pauses in the row's JSON was considered and rejected: this endpoint
takes no If-Match and persists nothing, so a write would have to bump the row version under the
claim lock — silently staling every client's ETag and turning their next toggle or budget edit into
a 412 — and with no ENABLE action the recorded set could only be cleared by a pause made or undone
in the Bing UI, which this service never observes, so it would drift from Microsoft's state in
both directions. The limitation is stated in the endpoint description, `docs/api-catalog.md` and
here; the operator remedy is to pause the keyword again after activating.

**Gating.** No `MICROSOFT_*` flag gates either lever: the existing flag
(`MICROSOFT_METRICS_ENABLED`) gates only the unverified Reporting reads, and no Microsoft WRITE —
create, toggle, budget — is gated. Both levers follow the writes.

## Microsoft negative keywords at create (`microsoft_negative_keywords.go`, #563)

`microsoftConfig.negativeKeywords` attaches campaign-level negatives to a Microsoft campaign the
dispatch just created, through the client call the lever above makes
(`AddCampaignNegativeKeywords`), so the rules are held once, in
`microsoft.ValidateNegativeKeywords`.

- **Gate first.** `MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED` must be exactly `"true"`; off, a
  non-empty list is refused naming the flag, whatever its values. An absent, empty or `null`
  list is not "set".
- **Synchronous 400.** `PreflightCreate` runs `checkMicrosoftNegativeKeywordsShape` (a value that
  is not an array of `{text, matchType}` objects, under any key casing encoding/json would match)
  and then `checkMicrosoftNegativeKeywords` on the best-effort decode, so an unrelated mistyped
  field cannot turn a gated or invalid list into an accepted job. Both refusals are
  `ErrCreateConfigInvalid` wrapped as a `PreflightRefusal`, worded
  `microsoftConfig.negativeKeywords: …` without the client's `microsoft-ads:` prefix. `Dispatch`
  re-checks before any Microsoft call (`notCreated`, claim released).
- **After a CONFIRMED create only**, after the image extension. An UNCONFIRMED create skips it.
  `applyMicrosoftNegativeKeywords` records the positional outcomes on
  `CampaignResult.NegativeKeywords` and a count step. Any FAILED or UNCONFIRMED keyword, or a
  failed call ("NOT attached" / "UNCONFIRMED", status-only error text), degrades the campaign to
  `created_degraded`; it never fails the job, for the reason `attachMicrosoftImage` gives.
  Repeating the create does not re-run it: the orchestrator returns a `created` or
  `created_degraded` campaign as it is, so a shortfall is fixed with `add-negative-keywords`
  (the steps say so). Only a dispatch that reuses a campaign by name — one whose earlier
  attempt was never confirmed — re-sends the list, and gets `ALREADY_PRESENT` (4335) for the
  ones already there, which is not a shortfall.
- **Snapshot.** Dispatch replaces the list with the validated one before the snapshot is built,
  so it records what was sent (`jobs`/`Phrase`, not `  jobs `/`PHRASE`). That text cannot carry a
  link (no `:` or `/` passes validation), so it needs no `sanitizeSnapshotText`.

## Google Ads negative keywords (`googleads_negative_keywords.go`, LFXV2-2665)

`GoogleAdsDispatcher` implements `service.NegativeKeywordAdder`, attaching CAMPAIGN-level
negative KEYWORD criteria — the same level and resource the create path's exclusion list uses,
so a negative added here behaves exactly like one added at create and keeps applying to any ad
group added later.

Guard order is the keyword levers': the batch is validated locally first
(`validateNegativeKeywordBatch`, with Google's three match types — Broad, Phrase, Exact — so a
permanent input fault masks any contingent one), `revision` is refused (it is Reddit's
compare-and-set token), the row must record a well-formed platform campaign id, provenance
FAILS CLOSED, then the account-match guard, all before Google is contacted.

**Then a READ, and it is not an optimisation.** `campaignCriteria:mutate` is ATOMIC, so one
keyword the campaign already excludes fails the WHOLE batch, taking down the keywords Google
would have accepted. `ListCampaignNegativeKeywords` therefore runs first and anything already
present is reported `ALREADY_PRESENT` with its existing criterion id rather than sent. The
comparison key is `matchType + NUL + textfold.Key(collapsed text)` — the Unicode
simple-case-fold key every negative-keyword comparison in this service uses, which
`strings.ToLower` cannot replace (σ/ς), over text whose whitespace runs are collapsed to
single spaces. The collapse is INSIDE the key because the key's two sides do not arrive in
the same shape: the request side has been through `NormalizeNegativeKeywordText`, the present
side is whatever Google returned. Collapsing in only one of them makes a criterion Google
holds as `"free  download"` read as ABSENT, be sent again, and fail the atomic batch. It can
only ever make the present-set match MORE, which is the safe direction here — a missed match
costs the whole batch, a match costs one keyword correctly reported `ALREADY_PRESENT`.
The read is a PURE read, so its failure is definite and returned unclassified.

**Every keyword actually SENT shares one outcome**, which is atomicity restated rather than a
simplification: `APPLIED` with its criterion id, or `FAILED` (`REJECTED`, or `NOT_SENT` when the
error reports `NotAttempted()`), or `UNCONFIRMED`. A 2xx returning a different number of ids than
keywords sent is treated as UNCONFIRMED rather than paired positionally — pairing a criterion id
to a keyword it does not identify would report an id the operator cannot act on.

**503 only when there is nothing definite to report.** An unconfirmed mutate returns
`unconfirmedKeywordLeverError` (shared with Microsoft, Reddit and X) ONLY if no keyword reached a
definite outcome; if any was `ALREADY_PRESENT`, the outcome list is returned instead, so the
caller keeps the facts that were established rather than losing them to a blanket 503.

## Reddit and X keyword targeting (LFXV2-2665)

`RedditDispatcher` and `TwitterDispatcher` implement `service.KeywordTargetingReader` and
`KeywordTargetingRemover` (`reddit_keyword_targeting.go`, `twitter_keyword_targeting.go`). Both
address only the ONE ad group / line item the row recorded and prove from the platform that it is
this campaign's before returning or changing anything; the removal fails closed on provenance,
refuses a removal that would leave no keyword (`ErrKeywordTargetingWouldEmpty`), and reuses
`unconfirmedKeywordLeverError` for ambiguous outcomes. Reddit's removal is gated by
`REDDIT_KEYWORD_TARGETING_WRITES_ENABLED`, compares the caller's `revision` with a fresh read
(`ErrKeywordTargetingChanged`), writes the whole targeting back, and re-reads to confirm — all
under the ad group's write lock (`lockRedditTargeting`, `reddit_targeting_lock.go`), which the
negative-keyword add takes too. The lock is a `domain.KeywordTargetingWriteLock` scoped
`reddit/{account}/ad_groups/{ad group}`: the container binds the Postgres advisory lock
(`postgres.KeywordTargetingWriteLock`, via `SetKeywordTargetingWriteLock` on both wiring paths) so
replicas serialize; without it the dispatcher falls back to an in-process lock
(`localTargetingLock`, one replica only). It is taken before the fresh read and released after the
re-read, so a second LFX write on the ad group waits and then reads the first's result; one that
cannot get it within `domain.KeywordTargetingLockWait` (10 s) is
`domain.ErrKeywordTargetingWriteInProgress` (409), nothing sent, and any other lock failure is
tagged `domain.ErrKeywordTargetingLockUnavailable` (503, nothing sent). `lockRedditTargeting`
reports the time it waited through `domain.RecordLockWait`, so the orchestrator keeps it out of
Reddit's upstream latency. The hold is released BY OUTCOME (`releaseRedditTargeting`,
`redditWriteUnsettled`): at once when settled, after `targetingCooldown`
(`domain.KeywordTargetingUnconfirmedCooldown`, 15 s; `ReleaseAfterCooldown`) when the PATCH was
sent and the error or any per-item outcome is UNCONFIRMED, so a late-landing write cannot
overwrite the next LFX write the moment it is admitted (a mitigation, not a guarantee). Both
methods have named results so the deferred release can read them.
Tests: `reddit_targeting_lock_test.go` (same ad group serializes and the waiter then refuses as
changed; refusal on timeout sends nothing; different ad groups do not block; scope and span; a
refusal is classed as a lock refusal; the lock wait is reported; delayed-commit tests for both
orderings — a late negative add vs a waiting removal, with a mixed ALREADY_PRESENT/UNCONFIRMED
answer, and a late removal vs a waiting add — where the waiter is held for the cooldown and then
refuses as changed; a cooldown longer than the waiter's wait refuses it as in progress; and a
table pinning that every settled outcome releases at once). X's
deletes one criterion at a time with per-item outcomes, re-listing the targeting before each DELETE so a concurrent removal cannot combine with it to empty the line item (`WOULD_EMPTY`). See
[Keyword Targeting on Reddit and X](../architecture/keyword-targeting-reddit-x.md).

## Reddit positive keyword add (`reddit_keyword_add.go`, #891)

`RedditDispatcher.AddKeywordTargeting` implements `service.KeywordTargetingAdder` for Reddit, next
to X's `twitter_keyword_add.go`. Guards, all before the write: `REDDIT_KEYWORD_ADD_ENABLED` and
`REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` both exactly `"true"`; X's batch rules
(`twitter.NormalizeKeywordAdditions`); a campaign whose one recorded ad group is the subreddit one
is `ErrNoKeywordAdGroup` before any request; `redditTargetingAdGroup` picks the keyword ad group of
a split create; provenance, the account match, the per-ad-group lock and the owned read are the
removal's; a read with no keyword is `ErrNoKeywordAdGroup` too (nothing creates an ad group). A
keyword already targeted, ignoring case and repeated whitespace, is `ALREADY_PRESENT`; when nothing
is left no PATCH is sent. The 1,000-element cap is `ErrKeywordTargetingLimit`. The write's outcome
lands on every new keyword: a refusal is `FAILED`/`REJECTED`, an unconfirmed write `UNCONFIRMED`
(an error when every keyword rode on it). A confirming re-read must show exactly the list written
and an unchanged fingerprint of the other members, else `UNCONFIRMED`. Logs carry ids and outcomes
only, never keywords or the client's error text. Pinned by `reddit_keyword_add_test.go`.

## Reddit, X and Microsoft negative-keyword adapters (LFXV2-2665)

Four dispatchers implement `service.NegativeKeywordAdder` (`add-negative-keywords`): Google Ads
(above), Microsoft (`microsoft_keywords.go`), Reddit (`reddit_negative_keywords.go`) and X
(`twitter_negative_keywords.go`). This section covers the last three and the shared batch check.
The design and the upstream research are in
[Keyword Targeting on Reddit and X](../architecture/keyword-targeting-reddit-x.md); the clients are
in [internal/platform/reddit](internal-platform-reddit.md) ("Ad-group excluded keywords"),
[internal/platform/twitter](internal-platform-twitter.md) ("Line-item negative keywords") and
[internal/platform/microsoft](internal-platform-microsoft.md) ("Keyword levers on a live campaign").

**Shared batch check (`negative_keywords.go`).** `validateNegativeKeywordBatch(label, keywords, max,
allowed...)` runs before any platform is contacted and returns the batch normalised and
index-aligned. Every refusal is `ErrNegativeKeywordInvalid`: an entry count outside 1..max; a text
`microsoft.NormalizeNegativeKeywordText` refuses (Microsoft's text rules, applied to every platform
because the endpoint publishes one input contract); a match type outside the platform's `allowed`
set (any casing is accepted, via `canonicalNegativeMatchType`); the same (match type,
`textfold.Key(text)`) twice. Duplicates are REFUSED, not de-duplicated, because outcomes are
positional. `maxNegativeKeywordsPerRequest` is 60. Reddit and X (and Google) call it; Microsoft
calls `microsoft.ValidateNegativeKeywords`, the same rules with Exact/Phrase.

| | Reddit | X | Microsoft |
|---|---|---|---|
| Match types | Broad only | Broad / Phrase / Exact → `BROAD_` / `PHRASE_` / `EXACT_KEYWORD` (`twitterNegativeTargetingType`) | Exact / Phrase |
| Max per request | 60 | 20 (`maxTwitterNegativeKeywords`: one paced POST per keyword inside the 45 s mutation timeout) | 60 |
| `revision` | required, non-blank | refused if non-empty | refused if non-empty |
| Gate | `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` exactly `"true"`, else `ErrNegativeKeywordsUnsupported` | none | none |
| Target | the row's recorded ad group (`redditTargetingAdGroup`) | the row's recorded line item | the row's `PlatformCampaignID` (`microsoftCampaignIDRE`) |
| Provenance | fails closed: no recorded creating account is `ErrCampaignProvenanceUnknown` | fails closed (`ownedTwitterLineItem(..., true)`) | fails closed (`microsoftKeywordLeverClient`) |
| Account | `verifyRedditAccountMatch` | `verifyTwitterAccountMatch` | `verifyMicrosoftAccountMatch` |
| Ownership read | `readOwnedRedditTargeting`: the ad group exists and Reddit reports it under THIS campaign (an unreported `campaign_id` is refused like a different one) | `ownedTwitterLineItem`: the line item is live and X reports it under THIS campaign | none — the only id sent is the campaign's own, from the row |
| Read before write | the same targeting read: compare-and-set on `revision` (`ErrKeywordTargetingChanged`, 409), then the already-present set | `ListLineItemTargetingCriteria` (all-or-error; unreadable → `ErrKeywordTargetingUnaddressable`), then the already-present set | none — Microsoft's own 4335 reports a duplicate per item |

Every refusal in that table happens before the write, so it changes nothing. Guard order:
- *Reddit:* the gate; the batch; `revision` present; the recorded ad group; provenance; the
  account; the ad group's write lock (`ErrKeywordTargetingWriteInProgress` after its bounded
  wait, held through the re-read — the removal's); the ownership read; `revision` equal to that read's; `excluded_keywords` legible; the
  already-present set; the 2,000-element cap; a fingerprint of every other targeting member
  (`FingerprintExceptExcluded`, unreadable → `ErrKeywordTargetingUnaddressable`), kept for the
  post-write comparison.
- *X:* the batch; no `revision`; then `ownedTwitterLineItem` — a platform campaign id, provenance,
  a recorded line item, the account, the line item read live and under this campaign; then the
  complete criteria list.
- *Microsoft:* the batch; no `revision`; a well-formed platform campaign id; provenance (refused
  before credentials are decrypted); the account.

On every platform a malformed batch therefore masks a contingent fault.

**No last-keyword guard.** The removal's `ErrKeywordTargetingWouldEmpty` / `WOULD_EMPTY` guard exists
because taking out the last positive keyword widens delivery. Adding a negative only narrows it, so
none of the three adapters checks it, and X does not re-list the criteria before each POST (the
removal does).

**Idempotency and duplicates.**
- *Reddit:* a keyword whose exact text is already in `excluded_keywords` is `ALREADY_PRESENT` and
  not sent; if nothing is new, no write is made. The comparison is exact, not case-folded (the
  request side is normalised by the batch check). The array cap is counted in elements, `null`
  elements kept from the read included (`ErrNegativeKeywordLimit`, 409).
- *X:* the already-present key is `twitterNegativeKey(targetingType, value)` =
  `targetingType + NUL + textfold.Key(whitespace-collapsed value)`, built the same way for X's raw
  stored value and the normalised request text, so a stored `"Free Download"`, `" free download"`,
  doubled space or non-breaking space matches. Only live `NE` criteria count; a positive criterion
  with the same text does not. A match is `ALREADY_PRESENT` and not sent.
- *Microsoft:* there is no pre-read. The add is sent and Microsoft's
  `CampaignServiceNegativeKeywordAlreadyExists` / 4335, as an item's ONLY error, becomes
  `ALREADY_PRESENT`; the client matches it strictly.

**Outcomes and error classification.**
- *Reddit:* one `AddAdGroupExcludedKeywords` PATCH carries every new keyword, so they share its
  outcome. `reddit.IsOutcomeUnconfirmed` → UNCONFIRMED; `reddit.IsPlatformRefusal` (4xx other than
  429) → FAILED `REJECTED`; any other error is treated as never reaching Reddit → FAILED `NOT_SENT`.
  An acknowledged PATCH is then confirmed by a re-read: the ad group missing, a read error, an
  excluded list other than the one written (`reddit.SameKeywords`), or any other targeting member's
  fingerprint changed (logged at ERROR) is UNCONFIRMED; otherwise APPLIED. No id is returned.
- *X:* first, under the positive add's per-line-item lock (`lockTwitterTargeting`, released by
  `settleTwitterTargetingLock` — kept for the cooldown after any UNCONFIRMED item), the shared
  60-criterion cap (`checkTwitterCriteriaCap`): live criteria plus the negatives to send over 60 is
  `ErrKeywordTargetingLimit` (409), nothing sent. Then one `CreateNegativeKeywordCriterion` per remaining keyword, in request order. A context
  already done before an item is sent → FAILED `NOT_SENT`; success → APPLIED with the criterion id
  as `NegativeKeywordID`; `ErrWriteNotSent` → FAILED `NOT_SENT`; `twitter.IsOutcomeUnconfirmed` →
  UNCONFIRMED; any other error → FAILED `REJECTED` (see the pre-send gap noted in the X client
  concept).
- *Microsoft:* per-item outcomes from the client map through `microsoftKeywordOutcome`; anything it
  does not name is UNCONFIRMED. A whole-call UNCONFIRMED from the client is wrapped
  `unconfirmedKeywordLeverError`; a whole-call definite failure (e.g. the entity-level
  `negativeKeywordEntityError`) is returned as is.
- *When the call errors.* Reddit and X answer per item whenever any item has a definite outcome —
  `ALREADY_PRESENT`, `APPLIED`, or FAILED with `REJECTED` / `NOT_SENT`. Only a batch whose every item
  is UNCONFIRMED is returned as `unconfirmedKeywordLeverError` (`Unconfirmed()`), the service's
  verify-before-retry arm. On Reddit, `ALREADY_PRESENT` items found before the PATCH are kept
  whatever happens to the write. Microsoft errors only on a whole-call failure.

The pre-reads (`GetAdGroupTargeting`, `ListLineItemTargetingCriteria`) and the X create echo are
checked with `identityjson` before they are decoded (#359): a refused pre-read is a definite
failure with nothing sent, and a refused X echo is UNCONFIRMED, because the write was sent.

**Tests.**
- `reddit_negative_keywords_test.go`: `TestReddit_AddNegativeKeywords_OffByDefault` (`"TRUE"` is not
  `"true"`; zero requests); `_AppendsToExcludedKeywordsThenConfirms` (one PATCH, `null` element kept,
  every other member as read, `ALREADY_PRESENT` not resent); `_CreatesAnAbsentMember`;
  `_AllAlreadyPresentWritesNothing`; `_RefusalsWriteNothing` (Exact, Phrase, a disallowed
  character, duplicates incl. Unicode folding, missing/blank revision, provenance unknown,
  unprovisioned, another campaign's ad group, stale revision, an unreadable `excluded_keywords`, over
  2,000, `null` elements counting toward 2,000 — no PATCH, and no request at all for the local ones);
  `_AmbiguityIsUnconfirmed` (5xx, 429, a re-read missing the keyword or with another dimension moved,
  a wrong echo — each with the PATCH sent exactly once; a 400 answered per item as `REJECTED`);
  `_MixedBatchKeepsAlreadyPresentWhenTheWriteFails`.
- `twitter_negative_keywords_test.go`: `TestTwitter_AddNegativeKeywords_OnePostPerKeywordMappedToNE`;
  `_AlreadyPresentIgnoresCase`; `_PerItemOutcomes` (a 400 REJECTED, a 429 and an `EQ` echo UNCONFIRMED, one
  APPLIED, four POSTs, no upstream text leaked); `_NotSentIsDefinite`; `_UnicodeCaseFolding`;
  `_AllAmbiguousIsUnconfirmed` (502, 429, `"data": null` — one POST each);
  `_DeadlineSendsNothing`; `_RefusalsPostNothing` (over 20, unknown match type, duplicate, a
  revision, provenance unknown, account mismatch, no recorded line item, another campaign's or a
  deleted line item, an unreadable criteria list); `TestTwitterNegativeKey_AgreesAcrossBothSources`,
  `_StillSeparatesDifferentKeywords`, `_TargetingTypeStillSeparates`;
  `TestTwitter_AddNegativeKeywords_CountsAgainstTheCriteriaCap`, `_HoldsThePerLineItemLock`, and
  (in `twitter_keyword_add_test.go`) `TestTwitter_OverlappingPositiveAndNegativeAddsStayUnderTheCap`
  (from 59 live criteria, either order, the second add is refused by the cap and one POST is sent).
- `microsoft_keywords_test.go`: `TestMicrosoft_AddNegativeKeywords_HappyPath` (an id → APPLIED, a
  4335 → ALREADY_PRESENT, the campaign id taken from the row); `_RefusedBeforeAnyCall` (Broad, over
  100 characters, a malformed batch beating unprovisioned, a revision, a Unicode-folded duplicate,
  unprovisioned, provenance unknown, account mismatch — Microsoft never called);
  `_AmbiguityIsUnconfirmed` (a 429 is `Unconfirmed()` and not retried).

## Also here: the audience EXPLORER (LFXV2-2770)

`AudienceExplorer` (`audience_explorer.go`) is a SEPARATE type from `AudienceBuilder` even though
it borrows the same credential resolution, and the separation is the point.
`AudienceBuilder` materialises the audience a brief has COMMITTED to, and its failures fail the
brief. Exploration is what an operator does before committing, so almost every method here
degrades to a partial answer with the gap named — a suppression row that could not be resolved,
a list id that no longer exists, a discovery run reported AS capped — rather than failing the
whole request. The one exception is `ComposeMaster`, which creates real contact lists in a
production portal and is NOT idempotent.

It talks to HubSpot through the system-scoped connection (`systemScopedHubSpot`), and takes three
narrow seams so the orchestration tests without a live portal:

- `eventPageReader` — satisfied in production only by `eventurl.Fetcher`, which carries the SSRF
  guard. An operator-supplied URL is the input to this whole flow, so no other implementation may
  reach the network on its behalf.
- `eventPageParser` — the same JSON-LD/OpenGraph/HTML ladder the brief pre-fill uses.
- `completer` — the LLM seam, used for ONE thing: recovering the short brand token ("CNCF") the
  page states in prose but not in metadata. It is optional, and nothing an operator acts on
  depends on it, which is why an unconfigured model degrades the answer instead of failing it.

Classification itself never calls the model: it happens in
[internal/audience](internal-audience.md)'s `builder_discovery.go`, and this package only
fans out the probes and collects what came back.

`PreviewCount` unions MEMBERSHIPS rather than summing list sizes, because registrant/speaker
overlap is the normal case, not the exception, and a sum over-counts the people an email would
actually reach. Above the exact-count cap it SKIPS the membership sweep and returns the summed
list sizes as an inexact estimate — an UPPER bound on the union, since a contact in two lists is
counted twice — and never an exact number it cannot stand behind. It is not a floor and not the
cap: `OverCapPreviewCount(estimate)` carries the sum through as both `count` and `estimate`. A
list that reports no size at all is a third case: `UnknownSizePreviewCount` returns no number at
all rather than a total short by that whole list. The initial per-list size read (used only to decide
whether the union sweep is worth running) treats a list HubSpot reports no size for as distinct
from a genuinely empty one — `sizeOf` returns `nil`, not `0`, and any `nil` in the selection
short-circuits to `IncompleteSizePreviewCount`: an under-counted sum over the lists that DID
report a size, which is a different, less trustworthy caveat than `DegradedPreviewCount`'s ("we
know the sum, the live sweep just failed") — here even the sum is known to be short.

`ComposeMaster` creates no suppression list of its own. Its exclusions go through
`resolveSuppressions` (`audience_suppression.go`) BEFORE the master exists, and the master excludes
the resulting STANDING lists directly (`audience.MasterListWithSuppressionsFilter`: one
`NOT_IN_LIST` per excluded list on every inclusion path). Those standing lists are found by name and
reused, so the only create that can leave state to reconcile is the master's own, and
`ComposePartialError` now only ever carries `MasterName`. The outcome reports the standard list as
`Suppression` and every other excluded list as `AttachedSuppressionIDs`; the master name is
fingerprinted over the includes and the RESOLVED exclusion ids (the standing list's id, each other
excluded list, the registrants list's id), not the requested ones. A reused master excludes exactly
the ids it was built with, so its identity must be those ids: the same request resolves to a
different standing list in another project on the same portal, or after a standing or registrants
list is recreated, and either way gets a new master rather than one excluding lists it no longer
reports. The hash also covers a scheme marker (`fingerprintScheme`, `direct-exclusions-v2`): a
master from before LFXV2-2770 excluded one combined wrapper list, and for a selection whose
resolved ids equal the requested ones (no full standard set, no registrants edition) the ids alone
would tag it the same, so a repeat would reuse a master whose wrapper may have been edited or
deleted. The first such compose after deploy creates a new master once.

When `ComposeInput.RecordUnderBriefID` is set, `ComposeMaster` resolves the portal right after
`cachedClient` and BEFORE that first create, returning it on `ComposeOutcome.PortalID`. Both halves
of the ordering are load-bearing: read afterwards, a failed lookup would leave two real lists with
nothing to attach them to; read from a second credential resolution, the stamped portal would vouch
for list ids it never saw. The orchestration records nothing itself — it only resolves what the
service layer cannot obtain anywhere else honestly. With no brief id the path is unchanged, which
is why the lookup is conditional: it is a live round trip the exploratory caller should not pay
for.

`AttachExisting(ctx, projectID, includeIDs, suppressionIDs, registrantsEvent)` verifies lists that ALREADY exist
instead of composing a master.
The include ids are trimmed and de-duplicated (`audience.UniqueIDs`; none left is
`ErrNoInclusionLists`), suppressions that repeat an include id are dropped
(`audience.ExclusionIDs` — the service refuses an explicit overlap with a 400 before this runs),
and EVERY id is read back from the portal: the first include as the master, then the remaining
includes, then the suppressions, so a mistyped id (or one that is not a contact list) is a 404
rather than an audience that silently reaches fewer people. `SourceListIDs` reports the master
followed by the other include ids. The portal is resolved only after every read succeeds, and a
blank one is `ErrComposePortalUnconfirmed` rather than an unstamped row.

The suppressions then go through `resolveSuppressions`, shared with `ComposeMaster`:

- **Standard suppressions reuse ONE standing list per project.** `standardRows` resolves every
  `StandardSuppressionTerms` entry (the same lookup `SuppressionLists` serves). When the selection
  holds EVERY resolved standard list, they are replaced by the standing list (`findOrCreateStanding`, then `growStandardList`): the list named
  `audience.StandardSuppressionName(projectID)` (`LFX Standard Suppressions - <project>`, no date or
  fingerprint), found with `exactList`, created on first use as their union, and otherwise only
  ever GROWN: the new filter is the union of the lists it already covers (`CoveredListIDs`) and the
  resolved set, written with `UpdateListFilters` only when that union adds an id. It never
  shrinks, because every audience in the project excludes this one list and dispatch applies its id
  at send time: a quarter rotation (the old quarter's list still holds people while the new one
  fills), a term that stops resolving, search lag or a list an operator added by hand must not stop
  suppressing anyone. HubSpot has no conditional filter update, so every write is confirmed by
  reading the list back; when an id it meant to keep is missing (another writer replaced the filter
  from an older read) it is merged again, up to `standingGrowAttempts` (3) writes, then the call
  fails. That is the whole guarantee: it is not a lock, and a stale overwrite landing AFTER a
  writer's confirming read is not seen by that writer. A resolved standard list lost that way is
  re-added by the next attach or compose with the full standard set; a hand-added list is not. A
  list found under the name is reused only when it is a `DYNAMIC` contact list (`reusableStanding`),
  and is grown only when its filter is a pure union of lists (`audience.StandingFilterIsUnion`)
  that the rewrite reproduces; otherwise it is an `audience.StandingListConflictError` naming the
  list (409). A list read back with no `filterBranch` (missing or null), or with any node lacking
an explicit `filterBranchType` (`{}` included), is never grown: its real
  filter is unknown, and rewriting it from the resolved ids would drop everything else it
  suppresses (`audience.HasFilterTree`). It is
  the outcome's `Suppression`. A PARTIAL standard selection is attached list by list instead,
  because the union would exclude a list the operator unticked.
- **Everything else stays its own entry** in `AttachedSuppressionIDs`: brand, event-specific and
  Exclude-marked lists.
- **Current registrants.** With one or more registrants editions (event names with year: `current_registrants_event` plus the further `current_registrants_events`, merged by `audience.RegistrantsEditions`, so a co-located event such as ELC Asia beside OSS Japan gets its own list and one list keeps selecting exactly one edition), for each edition `findOrCreateStanding` (then `verifyRegistrantsList` for a list that already existed, BEFORE `growStandardList`, so an incompatible registrants list (409) never leaves the shared standing list grown)
  finds or creates `audience.CurrentRegistrantsName(edition)` from
  `audience.CurrentRegistrantsFilter` (the registration custom event, `event_name` CONTAINS the
  edition's name AND CONTAINS its year: co-located events are recorded under one combined
  event_name ending in the year, so an equality or a single contains on the events site's name
  selected nobody) and appends it as its own entry. A list found under the name whose conditions
  are not today's (`audience.RegistrantsFilterIsCurrentShape`) is this service's own and has its
  filter rewritten in place (`UpdateListFilters`) before reuse. A list found under that name is reused only when it is
  a `DYNAMIC` contact list whose filter selects ALL of this edition's registrations and nobody else
  (`audience.RegistrantsListMatches`: `RegistrationEvidence`'s exclusive case for "nobody else",
  `CoveredEditions` for "all of it", which rejects an AND adding a condition beside the
  registration or an extra filter inside the event branch, and no filter setting
  `includeObjectsWithNoValueSet`, which would also admit events with no `event_name`; the
  edition is compared exactly, only its ends trimmed); the name match is case-insensitive and anyone can create a
  list under any name, so anything else is a `StandingListConflictError` naming it (409). The name
  of an edition too long to fit is cut and tagged with a short hash of the full edition, so two
  long editions sharing a prefix never share a list.

Both standing lists are found by exact name before any create (`findOrCreateStanding`), so a repeat
or retry reuses them. HubSpot list names are unique per portal, so a create can be REFUSED because
a concurrent attach or compose made the list first, or because an earlier create landed and search
has not indexed it yet; a create can also be unconfirmed. In both cases the name is looked up again
up to three times with a short backoff (`standingRelookupWaits`, under two seconds in all) and what
is found is used; only when it is still not found does the create's own error stand, with its
unconfirmed classification intact. A permission rejection is not retried. A refused create that is
still not found is checked once more with `SearchListsAnyType` (no contact constraint): list names
are unique across object types, so a company or deal list can hold the standing name, and it is
then reported as the named `StandingListConflictError` (409) rather than a bare refusal. Nothing is
recorded on any failure.

Compose passes `resolveSuppressions` a budget check (`audience.CheckMasterExpansion`), called after
the reads and before the first write with the RESOLVED exclusion count (the standing list as one,
plus the registrants list): a master needs inclusions × (exclusions + 1) filter conditions, and
over `audience.MaxMasterFilterConditions` (2,500, conservative; HubSpot's real limit is unverified)
it is a 400 `FieldError` with nothing created or grown. Attach builds no master filter and passes
none.

`resolveSuppressions` reads before it writes: the standard terms, then each standing list by name,
and only then creates or grows anything. It also takes the send's inclusion ids (compose's includes,
attach's read-back include ids), because the caller's input overlap check cannot see what
resolution substitutes or adds: the standing list stands in for the standard ids and
`current_registrants_event` adds the registrants list, and either can be a list the send also goes
to. It runs in three steps: read both standing lists by name; obtain each (the read's hit, a
create, or what the re-lookups RECOVER after a refused or unconfirmed create); and only then verify
the registrants list and grow the standing list. Every list found or recovered is checked against
the includes before that last step, and so is every list the standing list COVERS, on its first
read and on each confirming read after a growth (`growStandardList`): it stands in for the
selected standard lists but also covers prior-quarter and hand-added lists, and excluding it
excludes all of them, so a rejected request never grows the standing list (search
lag can hide an included standing list from the read, and a late registrants hit used to surface
after the standing list had grown). The final resolved ids are checked once more before returning, so compose creates no master and attach records
nothing. Either is an `audience.ExclusionOverlapError` (wraps `ErrInvalidRequest`; a 400 naming the
list).

Not established (2026-10-26): whether `current_registrants_event` names an edition that actually
has registrations. The only check is that it carries a year (`audience.RegistrantsEditionOK`). The
warehouse resolver (`ResolvePastEditions`) returns PAST editions only, from
`event_registrations`, so it can neither confirm a current edition nor tell a misspelt one from a
new edition with no registrations yet; a misspelt edition therefore builds a list that matches
nobody. Likewise the standing standard list is named from `project_id` as given: the audience routes
accept a UUID or a slug and the service has no UUID-to-slug resolver, so one project addressed both
ways gets two standing lists (each correct on its own; case differences alone collapse, because
the name match is case-insensitive).
`SuppressionLists` adds a `current_registrants` row (with `WillCreate` when the list does not exist
yet: a read never creates) and reports the standing standard list when it already exists. Both
lookups are lenient like the standard rows: a failed search is logged and leaves the registrants
row with no list id and `WillCreate` unset, and the standing link omitted; only a permission
rejection fails the picker. Its brand and event rows come from `brandAndEventRows`, which
`OptionalSuppressionLists` serves alone to the email configuration: that caller reads the standard
set with `StrictStandardSuppressions` and would discard a second, lenient read of it.
`DescribeLists` keeps each list's `ObjectTypeID`, so a caller can tell a company or deal list
(`ListDescription.NotContactList`); the describe endpoint's response does not carry it.

`LastSent` is ONE portal sweep, ranked by when each email WENT OUT. Every part of that sentence was
once otherwise, and the endpoint returned no recent sends at all. The event name was searched as a
single contiguous substring, so `"KubeCon + CloudNativeCon North America"` had to appear verbatim in
an email's name or subject and never did — the sweep found zero candidates for an event with a full
history of sends, and `brand_short` is optional so there was often no fallback term either.
Candidates are now matched on event TOKENS across name AND subject by
[internal/audience](internal-audience.md)'s `MatchLastSent`, handed to
`hubspot.SearchEmailsMatching` as a predicate: the match policy lives in `internal/audience` so it
tests without a portal, and one walk with the caller's own rule costs one walk where the previous
per-term loop re-read identical pages (up to 40 page GETs for what one answers in 20).

Ranking is the parsed send date DESCENDING, with keyword overlap only as the tiebreak. Overlap was
the key, which ranked a wordy old email above a recent send; it measures how well a name matches and
says nothing about when the email went out. It was also computed over the NAME alone while the
search matched name or subject, so a subject-only match scored zero and was truncated away. And the
date was not read until AFTER the truncation, so the field the contract orders by influenced neither
selection nor order. A row whose date the portal did not report sorts LAST — an unknown date must
not outrank a known one and must never be read as an instant in 1970 — and `sent_at` is NORMALISED
to RFC 3339 on output rather than passed through, because the design documents that shape and
HubSpot renders these dates in more than one.

Three smaller rules hang off the same reading of this panel as PRECEDENT for an audience an operator
is about to build. `isPublished` is an explicit ALLOWLIST: substring matching inverted the answer
("UNPUBLISHED" contains "PUBLISHED"), and the prefix matching that fixed that admitted
`AUTOMATED_DRAFT` and `AUTOMATED_SENDING` — a draft and an in-flight send counted as precedent. An
unrecognised state is not a send. The list has to name the A/B and form-automation spellings of the
same live states — `PUBLISHED_AB`, `PUBLISHED_OR_SCHEDULED_AB`, `LOSER_AB`, `AUTOMATED_AB`,
`AUTOMATED_FOR_FORM` — which the prefix rule admitted for free, because omitting them reports "no
prior sends" for any event whose last send was an A/B test. `LOSER_AB` counts: the losing variant
still went out, and who it went to is the precedent being looked for. `AUTOMATED_AB_VARIANT` is
the one A/B spelling the prefix rule admitted that the allowlist deliberately DROPS, which is a
split rather than an oversight: `AUTOMATED_AB` reads as a live A/B automation, the variant as one
arm of it that may never have been the one that went out, and an unrecognised state omits a row
rather than presenting an audience nobody approved. It is no more confirmed than the rest, and if
the live enum shows it is a real send it belongs in the case list. The list is drawn from
HubSpot's documented enum and is NOT yet confirmed against a live portal; `AUTOMATED_SENT` in
particular could not be substantiated and is kept pending that check, since dropping it on a reading
of the docs is the same guess in the other direction. `sentInTheFuture` is the second half of that
check, for `PUBLISHED_OR_SCHEDULED` and its `_AB` spelling, which cover a send that has gone out AND
one merely booked; only a date the portal actually REPORTED can disqualify a row, so an absent date
never excludes and cannot empty the endpoint on a portal that ignores `includedProperties`. That
asymmetry is why the gate runs a SECOND time on the authoritative date from the send-list read, and
DROPS the row rather than merely reordering it: a blank projected date is exactly the case where the
first pass cannot see a scheduled send, and a booked send that only sorts last is still presented
as precedent. A brand-only hit is a FALLBACK tier, dropped whenever an event match exists
anywhere in the sweep — strictly stronger than the
break-on-first-matching-term it replaced, which only suppressed the brand when an EARLIER term had
matched.

The fan-out is TWO phases, and that is what keeps ordering correct on a portal that returns every
projected date blank. Candidates are ordered by the projected date, trimmed to a shortlist of
`limit + 12` capped at 22, and the authoritative date is read for each of those; the shortlist is then
re-sorted on that date by the SAME comparator and trimmed to `limit`, and only the survivors pay the
expensive `listBriefs` fan-out (which resolves v3 ids first, then maps each legacy id through
`ListIDForLegacy` and drops any id or name already listed, so one list selected under both
selections is one row). A row that does not resolve carries WHICH of the two things happened
(#238): `Missing` only where HubSpot said there is no such list — `hubspot.IsNotFound`, a 404 —
and `Unresolved` for every other read failure, a throttle, a 401/403 or a 5xx, where the list may
well still be there. The two are never both set, and a row that resolves carries neither. The
legacy loop decides the same way at every step it has, not only on the mapped id's read:
`ListIDForLegacy` and `LegacyListName` return their error beside the "" they already returned, so
a throttled or rejected id mapping, and a failed name lookup on an id that never mapped, are both
`Unresolved` rather than `Missing` — reading a 401 on the mapping call as a deletion was the same
#238 failure through a second door. Both still answer "" for a 404 and for a failure alike, and
the callers that must tell them apart ask `hubspot.IsNotFound`: the row classification here, and
`listName` for QA (#399, below). An unresolved row keeps its `HubSpotURL` where there is a v3 id to
build one from, because opening the list by hand is the operator's remedy; it is built from the
MAPPED id, not the legacy id the row came in as. The `objectLists` route resolves v3 (ILS) ids
only, so a link built from a legacy id opens HubSpot on "list not found" — exactly the deletion the
row is saying it cannot confirm — and a row that never mapped, or that resolved by legacy name
alone, therefore carries no link rather than a wrong one. A missing row has no link either. An
absent link is never itself a statement about the list. Collapsing `Unresolved` into `Missing` told
an operator a list they still hold was deleted, and rebuilding a suppression list is the costly
half of that mistake. Truncating to `limit` before reading any authoritative date — which
is what this replaced — discarded the newest send on the strength of an edit timestamp, and no later
sort can bring back a row already cut. The claim is therefore bounded rather than unconditional:
"most recently sent first" holds for any portal whose most recent send is within the shortlist, and
`maxSendDateReads` is the honest residue — a portal returning blank dates whose newest send sits
past the shortlist in last-edit order can still be missed. The headroom is FIXED rather than
proportional for that reason: `3*limit` capped at 12 gave 3x slack at `limit=3` and 1.2x at
`limit=10`, spending the protection where it was least needed and withdrawing it at the top of the
parameter range. Widening the bound costs one GET per row; widening `listBriefs` costs several. A
row whose selection read fails keeps its date — the date and the `to` selection are independent
facts, and seeding `sent_at` only from the selection read meant one failing also unknew the other. A request that yields no searchable terms AT ALL is answered before any request goes out: the design
constrains `event_name` only with `MinLength(1)`, so a name that year-strips to nothing or whose every
token is dropped as ≤2 characters empties the event's own two tiers. The gate is
`LastSentTerms.IsEmpty` across all THREE tiers, so it fires only when `brand_short` is degenerate or
absent as well — a degenerate name beside a usable brand still sweeps and can answer from the brand
fallback, which is exactly what a real event name gets when nothing matches the event. Sweeping on
genuinely empty terms matched no row, reached the scan bound and came back as `ErrSearchIncomplete` — 20 page GETs spent to answer a 503 where an
honest empty list was already known. The state and future gates likewise moved OUT of the walk
predicate and into the ranking loop, for the same reason in reverse: a predicate that rejects every
row cannot distinguish "nothing matched this event" from "the sweep ran out of pages", so an event
whose only emails were drafts returned a 503 instead of an empty list.

`ErrSearchIncomplete` still propagates rather than being swallowed per term: with one walk
there is no next term to fall through to, and "no prior sends" is the most misleading thing this
endpoint can say, because an operator reads an empty panel as "this event has never been emailed".

`RunQA` reads a list's own filter branch plus the NAMES of the lists it references — including
names only the legacy v1 endpoint can still resolve — and hands both to the pure rules in
`builder_qa.go`. The optional `send_suppression_list_ids` (up to 200) name the suppression lists
the send applies on top of the list — custom and directly attached lists carry none of their own.
Each is read; an unreadable id, a non-contact list, the audited list itself, a list EVERY branch of it
requires membership of (`audience.RequiredInListIDs` walks the filter tree; for "A OR B",
suppressing A still leaves B minus A, so A counts), or one it already excludes is skipped; the rest feed `CheckSuppression` and
`CheckExclusionCompleteness(filters, len(sendTimeIDs))`, so `exclusion_count` includes them and
`send_time_count` reports their share. A name it cannot read is a suppression it cannot credit, which is why the legacy
lookup is not optional decoration. Nor is an unread name evidence of ABSENCE (#399): `listName`
returns `(name, unreadable)`, `unreadable` when neither API produced a name and either failed with
anything but a 404 (a throttle, a 401/403, a 5xx), and `RunQA` keeps those ids beside `nameByID`.
`exclusionNames` returns, with the names, every exclusion it could not read — an unreadable name,
a wrapper whose own filters failed for anything but a 404, and an unreadable covered child — and
`CheckSuppression` takes them: while any exist it withholds every absence finding, "No GDPR
suppression list found" included, and raises one finding naming the ids and what it could not
verify. That finding stays CRITICAL (FAIL) for an EU audience whose GDPR suppression is the
unverified one, so a throttled read never softens a send that may really lack it (fail closed), and
is a HIGH NEEDS VERIFY otherwise; a suppression that WAS read is still credited. The ids are published as the optional
`unverified_list_ids` on the suppression check, where a false `applied_gdpr` / `applied_opt_out`
means not verified rather than absent. `CheckSignalMapping` takes the same set and, when no
engagement signal is found and an inclusion references an unread list, names it in a MEDIUM NEEDS
VERIFY instead of the generic "could not classify". A send-time suppression id whose read fails
with anything but a 404 is still never credited, but it joins check 3's unverified set, and
`CheckExclusionCompleteness` takes those ids so "zero exclusions" becomes a NEEDS VERIFY naming them
rather than the FAIL. Check 4 (`current_registrants`) is never left a PASS while an included list
the send still reaches has an unread name: that list may be this edition's registrants, so the PASS
becomes a HIGH NEEDS VERIFY naming it. An included or excluded list whose name read failed but whose later `listWithFilters` read succeeds is
recovered: its name goes into `nameByID` and it leaves the unreadable set, so neither check flags
evidence that did arrive. A list both APIs 404 is still a genuine "" and still absent. A single request-scoped `map[string]*hubspot.List` cache
(seeded from the `SearchLists` hits already in hand, then filled in as `listWithFilters` and
`listName` resolve ids) is threaded through the whole call so a list referenced from more than one
place — the searched-for candidate itself, or a list excluded by more than one other list — is
fetched from HubSpot once per `RunQA` call, not once per reference. Check 4 (`current_registrants`) leaves out what the send provably does not reach: every verified send-time suppression (verified independently of check 3's dedup, so one a branch already excludes still counts) and every list such a suppression's own tree fully covers, one hop deep (`audience.CoveredListIDs`: a list alone as one OR alternative; an intersection covers nothing). The suppression checks read a wrapper the same way: only the children it fully covers are credited, so "GDPR AND Opt-Outs" applies neither protection. A send-time wrapper that fully covers the audience itself (the audited list, or a list every branch requires) is no suppression, like the audited list sent directly. So is one whose covered lists together cover every path through the audience (`audience.TreeCoveredBy`: "1 OR 2" suppressed by a "1 OR 2" wrapper); one covering a single alternative still counts. The same check runs on the union of every verified suppression: separate A and B suppressions for an "A OR B" audience together leave nobody, so their credit is withheld. Check 4 reads registration evidence from each list's tree (`audience.RegistrationEvidence`): every exact completed-registration branch's editions count wherever the branch sits, less any a verified suppression's own tree excludes whole (`audience.CoveredEditions`), and the list's name counts too unless those branches are its whole membership. A registration-only audience whose every edition is suppressed inline is empty, and the suppressions' credit is withheld. A list the audited list itself excludes on every path (`audience.ExcludedOnEveryPathIDs`, as a composed master excludes its combined suppression) clears check 4's evidence the same way; a branch-local exclusion does not. An included list's own every-path exclusions clear the editions they cover from that list's evidence alone, never from the master's other branches. When the list's own and the send's exclusions together leave nobody, check 4 reports NEEDS VERIFY ("the send would reach no one") rather than a pass. `RunQA` takes the send's email `stage` too (#244): for `Post-Event`, whose intended audience is this edition's attendees, check 4 is reported `NOT APPLICABLE` with a note (`audience.CheckCurrentRegistrantsForStage`) instead of raising a CRITICAL, and the roll-up ignores it; the "reach no one" guard still overrides it. An absent stage, or any other, runs check 4 as before.

## Account-monitor currency (LFXV2-2665)

The account monitor's `currency` field reaches the service two ways
([Account-Monitor Endpoints § Currency](../architecture/account-monitor-endpoints.md#currency)):

- **Live reads.** `LinkedInDispatcher`, `MetaDispatcher` and `RedditDispatcher` implement
  `service.AccountMonitorReader` (`ReadAccountMonitor` → `model.AccountMonitorRead`), carrying
  the currency their client's `ListAccountCampaignsWithCurrency` returns. Their
  `ListAccountCampaignMetrics` returns the same read's rows, so every guard is in one body;
  Reddit's skips the currency (`readAccountMonitor(..., withCurrency=false)`), so the rows-only
  path pays no extra ad-account read. Reddit also implements `service.ScopedAccountMonitorReader`
  (`ReadAccountMonitorIn`, #659): the same read through the client's `ListAccountCampaignsIn`, so
  only the project's campaigns on the shared system account get a report. It implements
  `service.EnabledAccountMonitorReader` too (`ReadEnabledAccountMonitor`, #1178): on the
  account-wide read only ACTIVE campaigns get one. LinkedIn
  also maps `AccountCampaignRow.PacingUnknown` (budgets disagreeing about the currency).
  `GoogleAdsDispatcher` implements it too since #454: its currency is `customer.currency_code`
  from the same GAQL rows, published only when every row carries the same well-formed code
  (`googleAdsAccountCurrency`). Since #744 it also implements `service.ScopedAccountMonitorReader`
  (`ReadAccountMonitorIn`) through `googleads.Client.ListAccountCampaignsIn`, so a recorded
  campaign that has not served yet (every create starts PAUSED) is returned with zero metrics
  instead of being dropped by the account read's `impressions > 0` filter. A nil scope reads none.
- **Report-backed reads.** `MicrosoftDispatcher` and `TwitterDispatcher` implement
  `service.AccountCurrencyReader` (`ReadAccountCurrency`), each through its monitor's own
  resolver (`resolveMicrosoftMonitorClient` / `resolveTwitterMonitorClient`), so the gate,
  own-connection and bound-account checks run before any request, exactly as for the other
  three monitor methods. Microsoft calls `microsoft.Client.AccountCurrency` (one Customer
  Management read); X calls `twitter.Client.AccountCurrency`, which reuses the cached account
  read `ListAccountCampaigns` just made.

## HubSpot email account monitor (`hubspot_monitor.go`, LFXV2-2665)

`HubSpotDispatcher.ReadEmailMonitor` implements `service.EmailMonitorReader`. Order: `days`
re-checked (`validateMonitorDays`); the connection via `resolveHubSpotClientWithCreds` — the
project's own, else the LF system row, exactly as Dispatch and ReadMetrics (the per-email portal
check, not the resolver, is the boundary; neither row → `ErrNotFound`); `MonitorSpan(days)`; the
token's portal via `AuthenticatedPortalID` on its own `portalLookupTimeout`; then
`hubspotMonitorTargets` turns the campaigns the orchestrator passed into emails — each row's own
email then its recorded `Result.abTestVariant`, deduplicated by email id (first, newest row
wins, see below) — counting as unattributable any whose row records no `portalId`, another portal, or a
non-canonical id; those are never sent upstream. A `Result` that fails to decode at all — a
type error included, which would otherwise leave the fields decoded before it — is treated as
recording no portal; if it is still a JSON object with a non-null `abTestVariant`, that variant is
counted unattributable alongside the row's own email rather than vanishing. Soft-deleted rows are read and marked `Deleted`; an email on both a deleted and a live row is
owned by the live one. One `GetEmailCounters` per email through an
`errgroup` limited to `hubspotMonitorConcurrency` (2; a throttled portal fails the read).
A 401/403 on token-info or statistics is tagged `ErrConnectionNotUsable` through
`res.systemScoped` (400 own token, 500 LF fallback token), as SearchEmails/SearchCampaigns do.
`AsOf` is the client clock (`hubspot.WithClock`/`Client.Now`) at the LAST upstream response.
Attribution is decided BEFORE de-duplication and only attributable emails are de-duplicated,
keyed portal+id: an id is unique only within its portal, so a foreign-portal or malformed row
with the same number must neither suppress an attributable row nor escape the unattributable
count. `ErrNoSentEmailInWindow` is counted
(`EmailsNotSentInWindow`); ANY other error fails the whole read with no partial result.

## Custom audiences (`audience_custom.go`, LFXV2-2770)

`InterpretCustom`, `PreviewCustom` and `CreateCustom` on `AudienceExplorer`. Interpret calls the
optional `completer` (`ErrCustomInterpretUnavailable` when none is configured — the criteria form
still works without it) and then resolves what the model cannot know: the brand master gate via
`bestMatch` over `BrandMasterProbes`, and an existing `<Label> Speakers` list. Both are filled into
the draft as suggestions the operator can change. When the named brand has no master list (a hosted
project such as "gRPC"), `listBrand` searches the portal's lists for it and takes the brand they
are filed under (`DominantBrand`, e.g. CNCF), and that brand's master becomes the gate, with a draft
note saying so. This runs for a typed description as well as an event URL; a tie between brands
leaves the gate empty.

Preview and Create share `previewCustom`: every contact property the criteria read is fetched with
`GetContactProperty` (all missing names are reported together as `UnknownPropertiesError`), each
property filter's operation type is set from the portal's definition (an enumeration filtered as
MULTISTRING is accepted by HubSpot and matches nobody), the gate and speakers lists are read back
as contact lists, and the name is versioned against existing lists. **Create rebuilds from the
criteria rather than trusting a previewed filter**, so a preview the client edited afterwards is
never what gets created. Create is NOT idempotent: an unconfirmed create returns a
`ComposePartialError` carrying the name, mapped to the same do-not-retry response as compose.
Preview's `UpperBound` is the gate list's size only when every branch is gated.

`similarLists` (2026-10-10) runs during interpretation: up to 8 candidates from deterministic name
probes, ranked by a second model call that also sees the operator's answers and the draft's
restrictions. Best effort — a failed search or ranking returns the
candidates unranked, never fails the draft. `previewCustom` resolves the education topic property
with `EventTypeProperties` BEFORE validation, over string properties only (a number or
enumeration property would preview and then match nobody): a caller's value is kept only when it is one of the
portal's `CourseTopicCandidates`, otherwise the best candidate replaces it; the model's choice is
never used.

For an event audience the warehouse's past editions are `registered_for`'s DEFAULT, not an
override (2026-10-15): editions the request or the answers named (the model copies them into
`registered_for`, verbatim: parsing trims only to detect a blank) are used instead, kept by
`knownEditions` (an EXACT warehouse match first; otherwise a match ignoring case and spacing only
when exactly one warehouse spelling normalises to it, an ambiguous name being left out with a note
naming the candidates;
returned exactly as the warehouse spells it, padding included, since `CustomListFilter` writes
`registered_for` through `exactValues`, blanks dropped and every other value verbatim, padding
included, as an exact `event_name` equality) only as exact names of this event or one
of its editions (in the warehouse's spelling, any other name dropped with a note), and a draft whose
model set `include_past_editions: false`, or whose every named edition was unknown, gets none. So
an operator who asked for one edition, or ruled out past registrants, is never sent the whole
family. The check runs even when the warehouse returned no past editions (unconfigured, failed, or a
first edition): only this edition's own name is known then, and any other is dropped with a note
saying it could not be verified. This edition's name is year-qualified (`WithEventYear`) for the
prompt and the check, as registrations are stored, while the response's `event` reports the name as
the page declares it, as `discover` does. The past editions are the default of two audiences only: a REGIONAL one (cities or countries
AND a location branch: `contact_location`, `event_registered` or `education_enrolled`), and the
event's default audience, which is not location-scoped and selects the visitors of THIS event's
page (one of `page_view_urls` is the event URL, compared by `selectsPage` ignoring scheme, `www.`,
trailing slash and the path's case. The event URL loses only its fragment and its TRACKING
parameters (`withoutTracking`: `utm_*`, `hsa_*`, `gclid`, `fbclid`, `msclkid`, `mc_cid`, `mc_eid`,
`_hsenc`, `_hsmi`), both here and in the EVENT block's `url` the model copies from, so a tracking
link still yields the plain page while "/event?id=123" keeps the query that names it. Such a
query-identified page is never the event's DEFAULT audience, though: HubSpot's page-view filter is
a CONTAINS match, so "?id=123" also matches "?id=1234" and misses "?utm_source=x&id=123", and the
page cannot be isolated. No past editions are added for it, a note asks the operator to choose
editions and pages, and the prompt tells the model not to treat it as the default. A page-view
URL is the event page only when its query is exactly that remainder: another id, a bare route
(every event on it), any added parameter including a tracking tag (a narrower segment), or a
fragment is not) together with
`education_enrolled`, with no speaker or
ambassador restriction, AND only when interpretation explicitly set `include_past_editions: true`
(`CustomDraft.IncludePastEditions`): the two signals alone also match "this page's visitors plus
some other course's enrollees". The regional audience keeps its own rule, where unset applies. Visitors of any other page, or of the event page alone (no education
branch, a visitors-only request), are a different segment and get none. Anything else gets none. Even then only the warehouse
editions of THIS event are added (`sameEventEditions`: the name with its year removed equals the
event's, case and spacing aside; a year is found by the resolver's own rule, `yearIn` /
`yearInName`, a 19xx/20xx run of exactly four digits bounded by non-digits, so "Summit2026"
counts), because `ResolvePastEventNames` matches the name as a substring
and also returns other events sharing it ("Synthetic Summit Workshop 2025"); those are left out
and named in a note. Otherwise
a registration branch would AND a role with a past registration (dropping first-time speakers) or
add registrants beside a topic-only education audience. The service adds the defaults itself and
the system prompt tells the model to leave `registered_for` empty for them, so they are always
capped newest first (after dropping exact repeats: the warehouse returns distinct name and event-id
pairs, so a name can repeat and would otherwise use up cap slots); the model copies editions from the EVENT block only when specific ones are
asked for, and `knownEditions` checks them.

Interpretation keeps every draft inside the contract preview enforces: an event audience's
`registered_for` takes its editions capped at `CustomMaxRegisteredFor` (25) by
`capPastEditions` — newest year first, since the warehouse returns them alphabetically and up to
its own 500-row cap — with a draft note naming how many were left out, and `ParseCustomDraft` caps
`page_view_urls` at 10. The speakers list is auto-picked only through `audience.SpeakerListFits`,
which fails closed (no editions, or a `current_past` list without the explicit suffix, never fits).
`previewCustom` canonicalizes countries (`audience.CanonicalCountries`) and, when
`country_dropdown` is an enumeration, warns about each country that is not one of its options,
since the enumeration branch can never match it.

## Brand master lists (`audience_brand_master.go`, 2026-12-30)

When Interpret finds no master for the brand, the operator is no longer left with an empty gate
field. `MasterLists` lists the portal's standing masters (the three spellings `Master-list`,
`Master list`, `Masterlist` searched, deduplicated, kept by `audience.IsStandingMasterList`, newest
quarter first through `newerSuppression`) for the builder's dropdown. `PlanBrandMaster` says what
the brand's own would be built from: the existing master, if any, through `bestMatchStrict` over
`BrandMasterProbes` (the brand matched as its canonical token sequence, `audience.MatchesBrandMaster`,
so a multiword brand — "The Linux Foundation", "PyTorch Foundation", "LF AI & Data" — rediscovers
its master instead of having a second one created beside it, 2026-12-31), then each
`audience.BrandMasterComponents` member list the same strict way — a
failed search is an error, never a "missing" list, because a master built from fewer lists than
exist is the wrong gate and a master missed would be duplicated. `CreateBrandMaster` plans again,
returns an existing master as it is (`Created: false`), refuses with `ErrInvalidRequest` naming
the opt-in list to create when the plan is not ready, and otherwise creates
`audience.BrandMasterListName` from `MasterListFilter` over the member ids through `createList`,
an unconfirmed create becoming the `ComposePartialError` the custom create raises.

## Reddit audience read (`reddit_audience.go`, LFXV2-2665)

`RedditDispatcher` implements `service.RedditAudienceReader` (`AudienceEnabled`,
`ReadRedditAudienceInsights`). Order: `redditAudienceEnabled()` — `REDDIT_METRICS_ENABLED` must be
exactly `"true"`, else `ErrKeywordInsightsUnsupported` (400) before any credential read, because the
read runs on the metrics read's unexercised reporting contract; then `reddit.ValidateMetricsWindow`
(`ErrMetricsWindowUnsupported`, 400); then `resolveRedditClientWithCreds(…, d.creds.resolveOwned)`
— the project's OWN connection only, unlike the Meta/X audience reads' `resolveExisting`: no own
connection is `ErrNotFound` (404) even when the LF system row exists; inactive / undecodable /
incomplete / no account is `ErrConnectionNotUsable` (400); `reddit.ValidateAccountID` on the bound
account; then `redditScopeForAccount`: every stored id must pass `reddit.ValidateCampaignID`
(`ErrAudienceScopeInvalid`, 409) and ANY entry whose `redditCreationAccountID` differs refuses the
whole read (`ErrCampaignAccountMismatch`, 409). Only then the cached client's
`GetAudienceInsights`; its scope sentinels are re-tagged with the domain ones and every upstream
failure is returned unclassified (503). Tests: `reddit_audience_test.go` (mapping on the bound
account, every refusal with zero upstream calls including the LF-system-only case, flag values,
partial mismatch, matching/unknown provenance, 403 unclassified without the account id).

## Reddit reporting budget — the shared ledger (#380)

`NewRedditDispatcher` gives every dispatcher its own `reddit.NewSharedReportBudgets()`
(`newRedditReportBudgets`), and `clientOptions` puts `reddit.WithReportBudgets(d.reportBudgets)`
FIRST in every client it builds — the cached client, the probe's and `ListAccounts`' — so a
`WithReportBudgets` in `d.opts` (tests, `cmd/verify-metrics`' `NewLocalReportBudgets`) overrides it.
`SetRedditReportLedger` binds the Postgres ledger into that budget (the container's
`bindRedditReportLedger`); clients already cached see the binding because they hold the same
budget. Until it is bound every Reddit report attempt is refused with
`reddit.ErrReportBudgetUnavailable` (503) and nothing is sent. This package's test binary makes
`newRedditReportBudgets` unlimited and process-local (`reddit_report_budget_main_test.go`);
`TestReddit_ReportBudgetIsTheSharedLedger` builds the production budget and pins both halves.

## Reddit keyword performance read (LFXV2-2665)

`RedditDispatcher` also implements `service.RedditKeywordReader` (`KeywordsEnabled`,
`ReadRedditKeywordPerformance`). Both Reddit reads now share `redditReportsEnabled` (the gate) and
`redditReportClient` (the read's enable func FIRST, then window, `resolveOwned`, bound account,
`redditScopeForAccount`; it returns the TRIMMED bound account id, which keys each read's guard) in
`reddit_audience.go`; `redditReportSentinels` picks each read's 409 sentinels (audience:
`ErrAudienceScope*`; keywords: `ErrKeywordReportScope*`) and `classifyRedditReportError` re-tags
the client's `ErrReportScope*`. Tests: `reddit_keywords_test.go`.

The Reddit audience read refuses a scope entry with NO recorded creation account
(`ErrCampaignProvenanceUnknown` joined with `ErrCampaignAccountMismatch`, 409) rather than letting
it through as the X/Meta reads do; a scope holding BOTH a foreign-account and an unrecorded entry
returns `ErrCampaignProvenanceMixed` joined with both sentinels, so neither fault hides the other
(`TestReddit_ReadRedditAudienceInsights_ForeignAndUnknownReportsBoth`). It runs its upstream call through `d.audience`, a
`redditReportGuard` (`reddit_report_guard.go`): single flight for identical reads (account, window,
UTC day, sorted scope) with leader-context re-lead, and a 60 s cache of successes. Tests:
`reddit_report_guard_test.go`, and the provenance/budget cases in `reddit_audience_test.go`.

Since the keyword read, the strict-provenance `redditScopeForAccount` is the shared prelude's, so
both Reddit reads refuse an unrecorded creation account; each read has its own guard
(`d.audience`, `d.keywords`).

## LinkedIn settings, bid and adoption (LFXV2-2665)

`linkedin_settings.go`, `linkedin_bid.go` and `linkedin_adopt.go` give `LinkedInDispatcher` the
three capabilities every other non-Google ad platform had: `SettingsReader`, `BidWriter` and
`CampaignAdopter` (compile-time asserted beside the siblings'; LinkedIn joins the shared adopter
table in `adopt_test.go` and the settings wiring test). All three read the campaign through ONE
client call, `linkedin.Client.GetCampaignSettings` — `GET adAccounts/{acct}/adCampaigns/{id}`,
identity-checked, with a 404 proven absent only by a confirming ad-account read (see
[internal/platform/linkedin](internal-platform-linkedin.md)).

- **Settings** (`ReadSettings`): provenance fails closed first (unknown → 409, mismatch → 409, no
  request), then one read. COMPARES `budget_amount`/`budget_type` (exactly one of `dailyBudget`/
  `totalBudget` in USD, read as exact micro-units and rendered by `settingsMicrosToUnits`; both,
  neither — e.g. a campaign under a group's DYNAMIC budget — non-USD or unreadable → `unknown`),
  `campaign_name`, `start_date` (through `compareNudgedStart`, since `toMs` nudges a begun start)
  and `end_date`; upstream-only `status`, `bidding_strategy_type` (`optimizationTargetType`),
  `cost_type`, `unit_cost`, `unit_cost_currency` (`unitCost.currencyCode`; `unit_cost` is absent
  whenever the currency is missing, never a bare number); `objective_type` is COMPARED (LFXV2-2665)
  against `linkedinRecordedObjective` — manual → `WEBSITE_CONVERSION`; automatic → the
  `objectiveType` the create recorded in the row's Result blob (`linkedinResultObjective`, #582),
  `WEBSITE_VISIT` for a blob written before #582 recorded it; an empty or undecodable blob, or a
  value outside the two this service creates → `unknown`. The config snapshot is never read for
  it: `UpdateCampaign` stores caller JSON there verbatim, so any marker in it can be forged (PR
  #637 review); Result is server-written only. `unknown` with no recorded strategy. An `account` URN naming another account →
  `ErrCampaignUpstreamIdentityMismatch`; a 401 → the usual `linkedinExpiry` re-tag.
- **Bid** (`WriteBid`): the bid is the CAMPAIGN's `unitCost`, so there is no child id to require.
  Order: provenance (fail closed), bid type CPC, adopted row → `ErrBidAdoptedCampaign` joined with `ErrBidUnwritable` (the handler
  checks the adoption sentinel first and answers its own 409 naming Campaign Manager), the stored
  campaign id validated VERBATIM (never trimmed — " 777" is not campaign 777), campaign id
  shape, amount (`linkedin.ValidateBidAmount`: whole cents, ≤ 1,000,000 → else 400), credentials +
  account match, ONE read, then guards — the reported `account` must be present and the
  connection's, a reported status that is not terminal (CANCELED/PENDING_DELETION/REMOVED; an unreported status is refused too), `ManualCPC()` (costType CPC with
  optimizationTargetType NONE or ENHANCED_CONVERSION — LinkedIn's two manual modes; MAX_*,
  TARGET_COST_PER_*, CAP_COST_AND_*, CPM/CPV and anything unreported are refused), a legible
  `unitCost` with a well-formed reported currency (any ISO 4217 code since #821; it was USD only),
  which the bid is written in. Then one `UpdateCampaignUnitCost`, sent ONCE: unconfirmed first
  (`unconfirmedBidWriteError`, 503 verify), then `ErrBidAmountInvalid` → `rejectedBidAmountError`
  (400) — produced only from LinkedIn's parsed, identity-checked error envelope — then the
  connection-defect re-tag, else a definite failure. **Create-path finding:**
  `createSponsoredCampaign` sends costType CPC and NO optimizationTargetType or unitCost, which
  LinkedIn's schema defaults to NONE (manual) with unitCost 0; so unlike Reddit/Meta/X a created
  LinkedIn campaign is expected to PASS the strategy guard — unverified live, and never assumed.
- **Adopt** (`LookupCampaign`): `linkedin.ValidateCampaignID` (a positive int64, no leading zero) →
  `ErrInvalidPlatformCampaignID`; `resolveLinkedInCredentials` with `resolveOwnedForAdoption`
  (never the LF system row); an unaddressable account id → `adoptionAccountIDUnusable`; one read;
  a terminal status is absent; the SAME LinkedIn campaign adopted into a second brief (any
  project) is refused by migration 000042's global index → `ErrPlatformCampaignAlreadyBound` (409); an unreported or foreign `account` → `ErrCampaignAccountMismatch` (409; `account` is a required field, the bid lever's rule). The Result is
  `linkedin.AdoptedCampaignResult` — account, id, name, Campaign Manager link and **`adopted:
  true`**. LinkedIn records no child ids for a toggle to miss (it DISCOVERS creatives), so that
  flag (`linkedInAdopted`) is what `ToggleStatus` refuses ACTIVATE on (`ErrCampaignNotProvisioned`,
  naming adoption, before any request) and what makes PAUSE flip the campaign ALONE
  (`UpdateCampaignStatus`), never its creatives. Bid is refused on adopted rows; budget is allowed
  (the campaign's own field; a shared group budget leaves the campaign with none, which
  `WriteBudget` already refuses).


## LinkedIn audience read (`linkedin_audience.go`, LFXV2-2665)

`LinkedInDispatcher` implements `service.LinkedInAudienceReader` (`ReadLinkedInAudienceInsights`).
Order: `linkedin.ValidateMetricsWindow` (→ `ErrMetricsWindowUnsupported`, 400) and
`linkedInAudienceScopeIDs` (canonical ids via `linkedin.ValidateAudienceCampaignID` →
`ErrAudienceScopeInvalid`; more than `linkedin.MaxAudienceCampaigns` distinct ids →
`ErrAudienceScopeTooLarge`; both 409) BEFORE any credential is decrypted; then
`resolveLinkedInCredentials(…, d.creds.existingResolver(linkedInScopeAccount(scope)))` (#581) — the
project's own connection when bound to the account the scope records, else the LF system row as its
default account or a grant, like the LinkedIn account monitor (no connection of its own and no LF
system row, or a disconnected project whose scope records no account or one the system row does
not serve → `ErrNotFound`, 404; the project's own connection inactive / undecodable / no token / no account →
`ErrConnectionNotUsable`, 400; the same defects on the LF system row are re-tagged
`ErrSystemConnectionNotUsable` by `systemScoped` and answer 500, an operator-owned failure);
on the system credential `linkedInSystemScopeRecorded` refuses any entry that records no account
(`ErrCampaignProvenanceUnknown`, 409); then `linkedInAudienceScopeForAccount`: ANY
entry whose `linkedInCreationAccountID` differs from the serving account refuses the whole read
(`ErrCampaignAccountMismatch`, 409). Only then the cached client's `GetAudienceInsights`, given the bound account so every request is
confined to it by an `accounts` facet (one Analytics-finder request per pivot and campaign); its scope sentinels are re-tagged with the domain ones (a
malformed stored account → `ErrConnectionNotUsable`), `linkedinConnectionDefect` errors go through
`linkedinExpiry` (a 401 → `ErrCredentialsExpired`, 400), everything else is returned unclassified
(503). Tests: `linkedin_audience_test.go` (every pivot mapped, LF fallback refused with zero upstream
calls, foreign/legacy-URL/mixed provenance 409 with zero calls, unknown provenance proceeds, window
and scope faults beat an inactive connection, 401 → expired, 5xx unclassified without its body).

**Value names (`linkedin_audience_names.go`, #887).** When `linkedinAudienceValueNamesEnabled`
(`LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED`, exactly `"true"`; default off) holds, the read's
industry and country buckets are named after the read has succeeded:
`nameLinkedInAudienceValues` serves what it can from `d.entityNames` (`targetingNameCache`, per
URN, 6 h TTL, 4096 entries, `""` cached for 30 minutes for a URN LinkedIn answered without a name) and sends the
rest to `linkedin.Client.ResolveTargetingEntityNames` under `linkedInAudienceNamesTimeout` (3 s).
Concurrent reads missing the same URNs share one call (`d.nameLookups`, a `singleflight.Group` keyed by
the sorted URNs; the call runs detached from any one caller's cancellation). It runs after
`linkedInCostCurrency`, so a slow lookup cannot cost the read its currency. A failure is logged
with the URN count and whether it timed out (never the error text), not cached, and leaves
`ValueName` empty; it never fails the read. Tests: `linkedin_audience_names_test.go` (names on industry and country only from
one request and then the cache, flag off makes no call, 429/500/no elements/not JSON/slow lookups
keep the read whole and are retried next read, an unnamed URN is cached, cache TTL and bound).

## Create-time bidding (`bidding.go`, LFXV2-2665)

Every lane config (`microsoftConfig`, `metaConfig`, `redditConfig`, `twitterConfig`,
`linkedInConfig`) carries an optional `bidding` object (`biddingConfig`: `strategy`
`automatic`|`manual`, `bidAmount`). `resolveBidding` applies the shared rules — omitted =
automatic; `automatic` with any `bidAmount` refused; `manual` needs a finite `bidAmount` > 0, at
most 1,000,000 and a whole number of micro-units (`exactScaled`, a round-trip test that never
rounds) — and each platform's `*BidPlan` adds its own: Microsoft `microsoft.ValidateMaxCPCBid`
(0.01–1,000) plus the legacy `cpcBid` (alone = manual at that amount; with `bidding` it must agree,
and `automatic` refuses it); Meta `meta.ManualBidSupported` (traffic/leads) and at most two
decimals; Reddit only with `adGroupBudgets` (`reddit.CheckManualBidBudgets`, #881): `reddit.ManualCPCBidSupported` (traffic), and behind `REDDIT_MANUAL_CPM_CPV_ENABLED` `reddit.ManualBidSupported` (awareness CPM within `reddit.CheckManualBidRange`, video_views `VIDEO_VIEW_15S` CPV15; recorded manual with no `max_cpc_bid` via `bidPlan.nonCPC`, #943); LinkedIn `linkedin.ValidateBidAmount` (whole
cents), the client choosing the objective from the strategy (automatic `WEBSITE_VISIT` +
`MAX_CLICK`, manual `WEBSITE_CONVERSION`; decision 2026-10-13), and `linkedinObjective` resolving
`linkedInConfig.objective` (#582: `traffic` automatic only, or with a manual bid too — `WEBSITE_VISIT`
/ `CPC` / `NONE` — while `linkedinTrafficManualBidEnabled` (`LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED`,
#675, off by default) is on; `conversions` automatic is
`WEBSITE_CONVERSION` / `MAX_CONVERSION` and requires a non-empty `conversions`, so it inherits
`LINKEDIN_ADS_CONVERSIONS_ENABLED` and `global_marketing_ops`; `checkObjectiveShape` refuses null,
`""` and non-strings; the settings readback reads the objectiveType recorded in the row's Result in
`linkedinRecordedObjective`, which for a manual row is `WEBSITE_CONVERSION` unless the Result
records `WEBSITE_VISIT` with target `NONE`, #675); X nothing further. Refusals wrap `domain.ErrCreateConfigInvalid` with
`<configKey>.bidding: <reason>`, and `biddingInvalid` marks every one a `domain.PreflightRefusal`
(issue #208): each is a pure check raised before any upstream call, its only caller-derived text is
an amount or a config key rendered through `domain.CallerValue` (`quoteKey`), so when `Dispatch`
raises it the async job reports it verbatim.

The rules run twice: in each lane dispatcher's `PreflightCreate` (a `service.CreatePreflighter`, so
the create path answers a synchronous 400 before any job; it returns `ErrPreflightNotApplicable`
otherwise and never calls a platform), and again in `Dispatch` before any upstream call
(`notCreated`, claim released). `Dispatch` passes the plan to the client (Microsoft
`BiddingScheme` + `CpcBid`, Meta `BidCap`, Reddit `ManualCPCBid`, X `MaxBid`, LinkedIn
`ManualCPCBid`); a deferred `plan.stamp(camp)` records `BiddingStrategy` and, for manual, the
starting bid in `MaxCPCBid` ONLY when the dispatch succeeded (`err == nil`) AND the client's result
reports `BidApplied` — the run created the entity carrying the bid. A reused entity (the client adds
a "bid NOT applied to reused …" step) or a partial leaves both NULL, so the row never claims a bid
the platform was not given. Microsoft also requires at most two decimals. Meta's 5 × bid daily-budget
minimum (`meta.BidCapDailyBudgetMultiple`, from the Ad Set reference) is the CLIENT's, compared in
encoded minor units once the account currency is known — the pre-check does not attempt it. `TestMicrosoft_ManualCreatedCampaignIsAcceptedByTheBidLever`
drives a manual create and then `WriteBid` on the returned row.

**LinkedIn target cost (#674).** `linkedInConfig.bidding` alone also takes `targetAmount`
(`biddingConfig.TargetAmount`), automatic bidding's target in USD. `checkBiddingShape` admits the key
only under `linkedInConfig` (`platformBiddingFields`; every other platform reports it as an unknown
bidding field, as Microsoft's `targetCpa` is outside `microsoftConfig`), and `resolveBidding` refuses
it on any path that reaches it. `linkedinBidPlan` takes it off first (`linkedinTargetAmount`):
refused while `LINKEDIN_ADS_TARGET_COST_ENABLED` is not exactly `"true"` (`linkedinTargetCostEnabled`,
read per call; the gate is named before the amount), when `null`, with a manual strategy, and unless
`linkedin.ValidateTargetCost` accepts it (`ValidateBidAmount`'s rules: finite, above zero, at most
1,000,000, whole cents, never rounded). The plan's `targetCost` reaches the client as
`CampaignInput.TargetCost`; the row is recorded `automatic` with no `max_cpc_bid`, the config
snapshot keeps `targetAmount` (`biddingConfig.MarshalJSON`), and the result blob records the sent
amount as `targetCost`. The settings readback is unchanged: it compares only `objective_type`, and
the target shows as the upstream-only `unit_cost` beside `bidding_strategy_type` `MAX_CLICK` /
`MAX_CONVERSION` and `cost_type` `CPM`. The bid lever refuses such a campaign (not `ManualCPC`), so
it never rewrites the target; changing a target after create is out of scope. LinkedIn's
`Dispatch` runs `checkBiddingShape` before `unmarshalPlatformConfig` (PR #677 review): the strict
decode (`biddingConfig.UnmarshalJSON`) fails a string or object `targetAmount` with a plain error
that is neither `ErrCreateConfigInvalid` nor a `PreflightRefusal`, so a job that skipped the
pre-flight would report a generic creation failure; it now gets `PreflightCreate`'s refusal, marked
nothing-created, before any request. Tests:
`linkedin_target_cost_test.go` (its Dispatch refusal table includes string, null and object
targets), and the "automatic target cost create shape" row of
`TestLinkedIn_WriteBid_GuardsRefuseWithoutWriting`.

`TestCreateCampaigns_LanePlatformBiddingRefusalIsSynchronous400` (`bidding_create_e2e_test.go`)
drives the real Meta and Microsoft dispatchers through `service.BriefService.CreateCampaigns`: a bad
`bidding` is a synchronous 400 naming `<configKey>.bidding` and no job is created.
`checkBiddingShape` runs first in every lane `PreflightCreate`. It type-checks `<configKey>.bidding`
alone from the raw envelope, so a wrong-typed `bidAmount` or `strategy` is that 400 rather than a
decode failure left to Dispatch. Other fields' type errors are still left to Dispatch, as before.
PRESENCE is preserved: `biddingConfig.UnmarshalJSON` records which keys appeared, and only a
genuinely absent field defaults — an explicit `null`/`""` strategy, a `null` bidAmount or a `null`
bidding is a 400 (`checkBiddingShape`, which Dispatch also runs, and `resolveBidding`).
KEYS ARE EXACT: encoding/json matches the config's `bidding` case-insensitively with the last key
winning, so `checkBiddingShape` refuses any case variant of it, and `biddingKeyProblem` (shared with
`biddingConfig.UnmarshalJSON`) refuses a case-variant or unknown key inside bidding — keys sorted,
so the message is deterministic. Each lane `PreflightCreate` decodes its config BEST-EFFORT
(encoding/json fills every field it can past a type error) and runs the bid plan on that, so an
invalid bidding is the 400 even when an unrelated field fails the full decode; that decode error
itself stays not-applicable (Reddit's asset checks still run only on a clean decode).
SNAPSHOTS: every lane config tags `Bidding` `omitempty`, and `biddingConfig.MarshalJSON` writes only
the fields that carry a value, so a stored `config_snapshot` re-decodes through the validator to the
same plan (`TestConfigSnapshot_BiddingRoundTripsThroughTheValidator`).

## Operator-safe pre-flight refusals (issue #208)

`internal/domain/dispatch_failure.go` defines the three markers the async create job's
`DispatchFailureMessage` (internal/service) reads:

- `domain.PreflightRefusal`: a refusal THIS service wrote and raised before the first
  upstream write (a read-only lookup, such as Google adoption's `FindCampaignByName`, may come
  first). It is built with `PreflightRefusalf`, which renders an `error` argument as
  `(detail withheld)` and never as its text, or with `WrapPreflightRefusal(err)`, where the
  caller vouches for the whole chain. `Error()` is unchanged and `Unwrap` keeps
  `errors.Is`/`As` working (for example `BudgetAmountReason`). It deliberately has **no**
  `NoUpstreamCreate`, so marking a message never changes a claim verdict. A third constructor,
  `WrapQuotedPreflightRefusal(err)` (#494), is for a client whose input refusals are too many to
  rewrite one by one and that quotes every caller value with `%q`: `Error()` stays `err`'s text,
  and the OPERATOR message (`OperatorMessage`, which is what `AsPreflightRefusal` returns) is
  that text with every double-quoted segment re-rendered through `CallerValue`, so a quoted URL,
  path or free text is `(value withheld)` in the job result even where the call site did not
  call `CallerValue` itself. A quote left open to the end of its line, which a capped component
  produces when the cap cuts its closing mark, is withheld the same way, and so is a value a cap
  cut with a trailing `…`: the cut can remove what marks it a secret (an opaque token's only
  digit past byte 100), so the surviving prefix is never shown. What it cannot enforce
  stays the caller's promise: no caller value formatted unquoted, no upstream text, nothing raised
  after the first upstream write. The google-ads
  client is its one user (see `code/internal-platform-googleads.md` § Pre-flight refusals).
- `domain.UpstreamReasonCarrier`: `UpstreamReason() string`, the platform's reason built only from
  vendor error codes and refused field names (Reddit's `apiError.Reason`, #703) and, for a refused
  Reddit enum field, its message in a word shape (#794); read through
  `domain.UpstreamReason`, which re-checks the shape before `DispatchFailureMessage` renders it.
- `domain.UpstreamStatusCarrier`: `UpstreamStatus() int` on every client's HTTP error type
  (reddit, linkedin, meta `APIError`, twitter, microsoft, hubspot, and — since the
  dispatch-failure classification fix — google-ads `*apiError`). It exposes the status and
  nothing else: `*apiError` is an unexported TYPE, so no caller outside the package can name it
  in an `errors.As` to reach `Method`, `Path` or `Body` (those are still exported struct fields,
  so reflective or JSON logging of the error would serialise the body — the carrier widens
  nothing, it just does not help). Google-ads was the one client missing it, so
  every google-ads dispatch failure reached `DispatchFailureMessage` carrying no status at all
  and the status arm was unreachable for it — a definite 400 refusal and an ambiguous 503
  rendered as the same status-less sentence while `StatusCode` sat on the struct unread.
- `domain.UpstreamCreateOutcomeCarrier`: `UpstreamCreateOutcome() string`, the POST-request
  counterpart of `PreflightRefusal` (a separate type on purpose — `PreflightRefusal` promises
  the refusal came before the first upstream write; a read-only lookup may precede it). It
  answers one question, as a
  service-authored token from a fixed six-word vocabulary: what did the failed create leave in
  the ad account? `internal/dispatch/create_outcome.go`'s `withCreateOutcome` attaches it —
  `Error()` is the wrapped text unchanged and `Unwrap` keeps the chain, so it ADDS a question
  and replaces nothing, and every `errors.Is`/`As` a caller already makes (the `*apiError` and
  its status, a `context.Canceled`) still resolves. The google-ads adapter tags at the ONE wrap
  every channel's partial failure passes through (`googleads.go`), never at the create paths'
  ~50 partial-returning arms: `googleads.CreateOutcome(result, err)` reads the state off the
  partial's ids, because all five create entrypoints build partials to the same escalating
  contract — pre-budget carries names only, post-budget adds `CampaignBudgetID`, post-campaign
  adds `CampaignID` — so the ids a partial carries ARE the account state. One call therefore
  covers all five channels and cannot drift arm by arm. Each duplicate-name refusal
  (`isDuplicateBudgetNameErr` / `isDuplicateCampaignNameErr`, both definite 4xx) is checked only
  against the id state of its own step, because `parseErrorCodes` keeps the bare enum value and
  drops the error family — so a `DUPLICATE_NAME` raised by a LATER mutate in the cascade must
  not be read as "the budget name was taken, nothing was created". Otherwise the ids decide, and
  the budget-created case claims a REFUSAL only on positive evidence of one — a definite 4xx
  `*apiError` in the chain **whose error codes parsed**, since a codeless 4xx could itself be the
  duplicate-campaign-name refusal that would make "no campaign exists" false. `ErrorCodes` is nil
  whenever `parseErrorCodes` finds no `GoogleAdsFailure` detail — an unreadable or oversize body
  (`client.go`), and equally a readable envelope carrying no such detail, the ordinary shape of a
  401, a 403 or a frontend `INVALID_ARGUMENT` — so the weakening is not confined to rare
  truncated responses. Everything else there is reported as unconfirmed, because ten arms
  across the five channels hand back that partial with a plain `fmt.Errorf`: the post-2xx
  resource-name parse and validation failures, past which the campaign DOES exist, and the
  `ctx.Err()` arms, where no campaign request was sent at all.
- `domain.TokenRefreshFailure`: `MarkTokenRefreshFailure` wraps the token-exchange result in
  the reddit, microsoft and linkedin refresh leaders.

Marked refusals: the pre-send validation in each client's `CreateCampaign`, up to its first
request. That is Reddit up to the account-verify GET (name/project/budget/dates/objective/video
goal/**conversion pixel**/CTA/headline/account id/geo, the composed campaign and ad-group
name lengths, and the **campaign window** — end not after the nudged start), LinkedIn up to the group find-or-create
(account, targeting profile, event name, **budget minimums**, variants, project, geo, schedule,
name lengths), Meta up to the account preflight GET (variants and lengths, budget, currency
offset, dates, account/page id, project, event, IG id, DSA pair, objective, placements, promoted
object, variant image choice, and the two **geo refusals** — no usable geo targets, all geos
regulated), X up to `verifyAccount` (event, project, budget, date format and
calendar validity (`validateDate`), date order and lead time, tweet id, composed tweet length,
image placement and `validateImageInput`, account/funding instrument, and the composed
campaign and line-item name lengths), and Microsoft up to geo resolution (account/customer ids, project, event, budget,
name length, composed URL length, ad copy, keywords, bid, geo codes). LinkedIn's stored-image
checks (`ValidateImage`) are marked too, both in the client and in `resolveLinkedInImages`,
which runs them first. Each dispatcher's pre-create stored-asset resolution is marked the same
way: `resolveLinkedInImages`, Meta `resolveVariantAssets`, Microsoft `resolveMicrosoftImage`
(including its `ValidateImage`), X `resolveTwitterImage` and Reddit `checkRedditAsset`. That
covers malformed ids, a missing or foreign asset, size and byte limits, a full reservation, and
empty bytes. Repository-error wraps stay unmarked. Reddit's composed campaign / ad-group name length
checks used to run after the account-verify GET and so stayed unmarked; they now run before it
(every input — event name, project, objective, normalized geos — is settled by then) and are
marked, pinned with zero upstream requests by `TestCreateCampaign_ComposedNameRefusedBeforeAnyRequest`
and the "reddit composed ad group name too long" refusal case. The rest of the #208
ordering audit (every non-Google create path, 2026-10-15) moved two more groups the same way:
Reddit's window check (its inputs are the parsed StartDate/EndDate and the clock; both instants
it quotes are `toRedditTimestamp` renderings, so no caller text) and Meta's two geo refusals
(the caller's GeoTargets and static tables only; each dropped code goes through
`domain.CallerValue`, so the "dropped" list now quotes each code). Meta still appends the
"dropped"/"skipped" Steps lines after "Account verified", in the same order. Their entries go
through the same `callerValueList` / `domain.CallerValue` path as the refusals, because the
Steps are saved on the create job. So on a SUCCESSFUL create a URL-shaped geo entry reads
"(value withheld)", and every listed code is quoted (`Geo targets dropped (…): (value withheld),
"IR"`). This is a deliberate change to success-path Steps text; before it the lines joined the
raw uppercased entries.
Pinned by `TestCreateCampaign_WindowRefusedBeforeAnyRequest`,
`TestCreateCampaign_GeoRefusalsBeforeAnyRequest`, `TestCreateCampaignGeoStepsWithholdURLEntries`
and three refusal cases. Deliberately NOT
moved: LinkedIn's window re-checks in `findOrCreateCampaignGroup` / `createSponsoredCampaign`
(clock-race re-checks of what `validateSchedule` already refused up front), Meta's minor-unit
budget bounds (the offset is the account currency's, from the preflight), Reddit's late
`ImageURLSource` URL check (the URL is minted late on purpose), and HubSpot's hero-image URL
parse/scheme checks (best-effort after the clone; refusing up front would turn a degrade into a
failed create). X, Microsoft and HubSpot had no other reachable deterministic check after their
first request: what remains there is either upstream-dependent or a backstop repeating an
earlier check. Dispatcher-authored ones
are marked too: Reddit's stored-asset choice, LinkedIn's inactive / incomplete / missing-org /
no-variant / foreign-account refusals, X's missing funding instrument, and HubSpot's missing
`sourceEmailId` and send-list-in-suppression check. Every CALLER or connection value a marked
refusal names — dates, ids, URNs, objectives, keywords, CTA, video goal, list ids, targeting
profile and facet names — is rendered through `domain.CallerValue`, a strict ALLOWLIST.

- **Shown:** a value whose every character is in `[A-Za-z0-9._:-]` and which holds no opaque
  token. An opaque token is a run of 32+ characters from `[A-Za-z0-9_-]` that includes a digit
  and is not a canonical UUID. A shown value is quoted and cut to 64 runes ("… (truncated)").
- **Withheld:** anything else reads "(value withheld)". That covers every URL, every path
  (including a single `/SECRET`), every query, every encoded payload, whitespace, control
  characters and quotes.
- **Still fit:** dates and ISO instants, ids including `act_`/`t2_`, `urn:li:` URNs, UUIDs,
  objectives, video goals, codes and slugs.
- **MIME types:** image refusals render them through `domain.MIMEValue`, which quotes only
  `image/png`, `image/jpeg`, `image/gif` and `image/webp` and holds anything else to
  `CallerValue`.
- **Lineage:** `CallerValue` replaced the dispatchers' `safeAssetIDForError` and an earlier
  blocklist. The shared helpers whose text
reaches a marked refusal (LinkedIn `toMs`/`validateSchedule`/`resolveAccountID`/`resolveOrgID`/
targeting profile and facet checks, Meta `buildPromotedObject`, Microsoft keyword/geo/ad-copy
validators, X `validateDate`/`validateImageInput`, Reddit's asset-id check) use it too.
Create-time bidding (LFXV2-2665) follows the same rule: the dispatchers' `biddingInvalid`
refusals, and the clients' own pre-send bid checks — X `manualMaxBidMicros` and bid-over-budget,
Reddit's manual-bid objective and amount checks, LinkedIn `campaignBidding`, Microsoft
`validateBiddingScheme` — are marked. Meta's bid-cap checks are NOT: they need the account currency,
so they run after the account preflight GET.
Refusals that can quote a URL
(registration, image or post URL validators), carry credential-derived text (credential shape,
JSON decode) or come after a read was sent (Meta's inactive-account check) are deliberately
**not** marked. Google Ads (`googleads*.go`, `platform/googleads`) is untouched until its owner
opts in. Pinned by `preflight_refusal_test.go` (one refusal per platform, verbatim, nothing
sent; a real Meta 4xx/5xx whose body carries a secret query; a real Reddit token refusal).

**LinkedIn caller targeting (#552).** `linkedinConfig.Targeting` is gated by
`linkedinTargetingEnabled` (`LINKEDIN_ADS_TARGETING_ENABLED`, off by default) and validated by
`linkedin.ValidateTargeting` in `linkedinTargeting`, which both `PreflightCreate` (synchronous
400) and `Dispatch` (not-created refusal, before any upstream call) run. `Dispatch` replaces the
request's targeting with the normalised copy, so the client and the stored snapshot both see it.

**LinkedIn picker lookups (#552).** `LinkedInDispatcher` implements `service.AudienceReader` (kind
`ad_segment` only; any other kind is `ErrTargetingLookupUnsupported` before any request) and
`service.ConversionActionReader`, through `createLookupClient`: the CREATE path's resolution
(`creds.resolve`), so the ids are on the account the create uses. A malformed bound account is
refused there with `ErrConnectionNotUsable` before any request (so it is not recorded as an
upstream call); a credential defect is the connection's (`linkedInLookupError`); anything else is
the platform's.

**LinkedIn targeting typeahead (#585).** `LinkedInDispatcher` implements
`service.TargetingEntitySearcher` (`SearchTargetingEntities`). An unserved facet or unusable
query is `domain.ErrTargetingQueryInvalid` before any credential is read. It resolves with
`resolveLinkedInDiscoveryCredentials` (the create's `creds.resolve`, LF fallback and forced
redirect included, but no ad account required: the finder takes none) and uses the cached client
for the connection, so a refresh-capable credential mints one token per connection, not per
keystroke. Successful answers are cached by facet and lower-cased query in
`targetingEntityCache` (6 h TTL, 2048 entries, consulted after resolution, failures not cached);
a hit reports `called` false. The key is the whole query, so the cache serves a repeated
identical search, not the next keystroke: each new prefix is a new upstream call on the shared
LF token. That spend is bounded by the 2-character floor (`linkedin.MinTypeaheadQueryLen`, in the
design and in `NormalizeTypeaheadQuery`), the caller's debounce (which the API asks for), and the
platform client sending the request once, so a 429 fails fast as a 503 instead of being retried. Dropped entries are logged as counts with the facet, never the
query.

**LinkedIn audience forecast (#985).** `LinkedInDispatcher` implements
`service.LinkedInAudienceForecaster` (`linkedin_audience_forecast.go`). Before credentials are
resolved, in order: an empty targeting is refused, then `linkedinTargeting` (the create's own
pre-flight: the `LINKEDIN_ADS_TARGETING_ENABLED` and create-only facet gates, then
`linkedin.ValidateCreateTargeting` with the request's employer exclusions),
`linkedin.ValidateLocationFacet`, `linkedin.ValidateForecastGeoURNs` and
`linkedin.ForecastTargetingCriteria`; each refusal is a `PreflightRefusal` with `called` false.
Credentials then resolve through `resolveLinkedInDiscoveryCredentials` with the cached client, so
no ad account need be selected. One `audienceCounts` call follows, sent once (a 429 answers 503),
and an upstream error goes through `linkedInLookupError`.

With `q.BidPricing` (#1005) the forecast also prices the campaign: `linkedinPricingObjective` maps
`linkedInConfig.objective` to its objectiveType and `linkedin.PrepareBidPricing` applies the
create's bidding rules, both before credentials (`PreflightRefusal`, `called` false). The create's
feature gates and conversions requirement are not applied: they guard what a create sends. The
account is the create's (`selectLinkedInAccount` with `adAccountId`, else the connection's, which
must be selected: `ErrAccountNotSelected`, system-scoped on the LF row, and a positive 64-bit id: `ValidAccountID`, else
`linkedinAccountIDUnusable`, both before the count is sent). One `adBudgetPricing` call follows the count; its
failure fails the read.

**Meta audience estimate (#1128).** `MetaDispatcher` implements `service.MetaAudienceEstimator`
(`meta_audience_estimate.go`). `metaEstimateInput` decodes a create's `{"metaConfig": …}` and runs
`PreflightCreate`'s checks, create flags included, for every field that decides the audience, before any
credential is resolved. `callToAction` does not decide it and is not judged. A field of the wrong type is
a refusal that names it. Credentials, the ad account
and the Page then resolve as for a create (the LF system connection included), and
`meta.PrepareAudienceEstimate` and `Client.EstimateAudience` do the rest. `called` is false until Meta is
asked. The client is built per request, because the cached one carries no Page.

**LinkedIn conversions (#552).** `linkedinConfig.Conversions` is gated by
`linkedinConversionsEnabled` (`LINKEDIN_ADS_CONVERSIONS_ENABLED`, off by default) and validated by
`linkedin.ValidateConversions` in `linkedinConversions`, which `PreflightCreate` (synchronous 400)
and `Dispatch` (not-created refusal) both run, after `checkConversionsShape` refuses entries that
are not JSON strings (encoding/json would decode a number to `""`); `Dispatch` keeps the de-duplicated copy for the
client and the snapshot. `campaignFromLinkedIn` reports a result with `ConversionsFailed` as
`created_degraded`.

**LinkedIn reused-campaign targeting stop (#552).** A result with `TargetingNotApplied` (the
client's stop on a campaign found by name while `linkedInConfig.targeting` is set) is stamped
`pending` by `campaignFromLinkedIn`, campaign id kept, never `created_degraded`: the orchestrator
preserves and reuses `created_degraded`, so a repeat would report success for targeting that was
never applied, while `pending` with an id is the retained partial orphan `isReusableCampaign`
refuses, so a repeat answers reconciliation required. It is the state Microsoft's equivalent stop
(a `created` row returned with an error) is flattened to. Pinned by
`TestLinkedIn_ReusedCampaignTargetingStopIsNotReusable` and, through two orchestrator starts,
`TestOrchestrator_TargetingStopIsNotReusedOnRetry`.

A boost that stopped on a creative failing the client's author check (`BoostCreativeUnverified`,
#673: a creative a reused campaign already holds, or one the call posted without the post read) is
stamped `pending` the same way, so a retry does not post and delete another creative. Pinned in
`TestLinkedIn_CampaignFromLinkedInStatus`.

**LinkedIn Text Ads (#586).** `linkedinConfig.Format` and `TextAds` (`linkedin_text_ads.go`) are
checked by `checkFormatShape` (a non-string `format`; a `textAds` that is not an array of objects
of the four `TextAd` string fields, null fields and unknown keys included) and `linkedinFormat`,
which `PreflightCreate` (synchronous 400) and `Dispatch` (not-created refusal) both run:
`format: "text"` is gated by `linkedinTextAdsEnabled` (`LINKEDIN_ADS_TEXT_ADS_ENABLED`, off by
default), needs a manual bid plan (so `objective: "traffic"` only while
`LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` is on, #675), no variants and
`linkedin.ValidateTextAds`-valid ads; `textAds`
under any other format is refused. `Dispatch` stores `"text"` or `""` — an explicit
`"single_image"` is stored as the omitted default, so a default create's snapshot is unchanged.
`resolveLinkedInImages` resolves `textAds[].imageAssetId` like a variant's, under the text ad size
and 100x100 rules (`linkedin.ValidateImageForFormat`), and its refusals name the field the asset
came from — `linkedInConfig.textAds reference creative asset …` on a text create, `variants`
otherwise; the snapshot redacts text-ad copy like
variant copy, and `linkedinCreativeCount` gives `campaignFromLinkedIn` the requested creative count.

**LinkedIn document ads (#665).** `linkedin_document.go`. `checkFormatShape` (and, before the
strict decode, `Dispatch` via `checkDocumentShape`) refuses a `documentAssetId`, `documentTitle` or
`documentIntroText` that is not a JSON string. `linkedinFormat` refuses those fields under another
format and calls `linkedinDocumentFormat`: gate `LINKEDIN_ADS_DOCUMENT_ENABLED` first, then no
variants, text ads or carousel, objective omitted or `"lead_generation"` only (decision 2026-11-25),
automatic bidding, a uuid asset id and `linkedin.ValidateDocumentFields`. An omitted objective
reaches the client as `""`, which it resolves to ENGAGEMENT (`documentObjective`), and `resolveLinkedInDocument`
prices, reserves, loads and checks the PDF (brief-scoped, `model.MimeTypePDF`,
`linkedin.ValidateDocument`) before any request. `linkedinCreativeCount` is 1;
`linkedinSnapshotConfig` redacts the title and intro text; `linkedinResultObjective` accepts a
recorded `ENGAGEMENT`. Every image consumer now refuses a non-image through
`model.IsImageMimeType` (naming it with `model.AssetKindPhrase`), so a PDF never reaches an image
slot, and `TestPlatformConfigsNameTheirAssetUnderOneKey` accepts `documentAssetId` as the fourth
snapshot key. See [LinkedIn Document Ads](../architecture/linkedin-document-ads.md).

**LinkedIn carousel creates (#665).** `linkedin_carousel.go`. `checkFormatShape` hands
`carouselCards` and `carouselIntroText` to `checkCarouselFieldShape` (cards an array of objects of
the three `CarouselCard` string fields, null fields and unknown keys refused; intro text a string).
`linkedinFormat` refuses either field under another format and calls `linkedinCarouselFormat`:
gate `LINKEDIN_ADS_CAROUSEL_ENABLED` first, then no variants or text ads, uuid `imageAssetId`s and
`linkedin.ValidateCarousel`; it returns `"carousel"`, which `Dispatch` stores. `PreflightCreate`
(synchronous 400) and `Dispatch` (not-created refusal) both run it. `resolveLinkedInImages`
resolves `carouselCards[].imageAssetId` under the carousel size and image rules, naming
`carouselCards` in its refusals; `PreflightCreate` also runs `checkCarouselCardShapes`, which
reads each card asset's recorded dimensions through the optional `assetMetadataReader`
(`GetAssetMetadata`, no bytes) and refuses one that is not square (decision 2026-11-25), leaving
unknown dimensions to Dispatch; `linkedinCreativeCount` is 1 for a carousel;
`linkedinSnapshotConfig` redacts the headlines and intro text and keeps only the scheme and host of
each `destinationUrl` (`sanitizeSnapshotURL`). `TestPlatformConfigsNameTheirAssetUnderOneKey`
covers the card's `imageAssetId`. See
[LinkedIn Carousel Sponsored Content](../architecture/linkedin-carousel-ads.md).

**LinkedIn boost (#673).** `linkedinConfig.BoostPost` (`linkedin_boost.go`): `checkFormatShape`
refuses a non-string `boostPost` (null included) and lists `"boost"` among the formats;
`linkedinFormat` refuses `boostPost` under any other format and hands `format: "boost"` to
`linkedinBoostFormat`, gated by `linkedinBoostPostEnabled` (`LINKEDIN_ADS_BOOST_POST_ENABLED`,
exact `"true"`, off by default), which refuses variants, a missing post and a URN
`linkedin.ValidateBoostPostURN` refuses. `PreflightCreate` and `Dispatch` both run it; `Dispatch`
stores `"boost"`, skips the empty-variant refusal for it, and passes `BoostPost` to the client,
which reads the post in the job (a refused post fails the job not-created, with
`linkedin.ErrBoostPostIneligible`). A failed creative lookup on a reused campaign also comes back
with no result, so it fails not-created and the next dispatch repeats the lookup
(`TestLinkedIn_BoostLookupFailureIsRetried`). `linkedinFormat` checks `boostPost` before the
document and carousel fields (#665), and a boost with either is refused as under any other format.
`linkedinCreativeCount` is 1 for a boost; the snapshot keeps `format` and `boostPost` and the
result `boostedPostUrn`.

**LinkedIn video thumbnails (#1044).** `checkLinkedInVideoVariants` also gates
`variants[].thumbnailAssetId` on `LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED` (uuid, only beside a
`videoAssetId`, one thumbnail per shared video); `resolveLinkedInImages` resolves it in the same
reservation as a third map (PNG/JPEG, `linkedin.ValidateVideoThumbnail`), passed as
`CampaignInput.VideoThumbnails`.

**LinkedIn video captions (#1068).** `checkLinkedInVideoVariants` gates `variants[].captionsAssetId`
on `LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED` the same way (uuid, only beside a `videoAssetId`, not the
video or thumbnail, one file per shared video; `variantStringFields` type-checks it).
`resolveLinkedInImages` now returns a `linkedInStoredMedia` struct whose fourth map holds the SRT
files (`model.MimeTypeSRT`, at most `linkedin.MaxVideoCaptionsBytes`, `linkedin.ValidateCaptionsSRT`),
passed as `CampaignInput.VideoCaptions` and, for add-creative's `captions_asset_id`,
`CreativeAddInput.VideoCaptions`.

**LinkedIn video variants (#586).** `checkLinkedInVideoVariants` (gate `LINKEDIN_ADS_VIDEO_ENABLED`,
uuid shape, no image alongside, all-or-none) runs in `PreflightCreate` and `Dispatch`.
`resolveLinkedInImages` now resolves images AND videos under one `AssetReserver` reservation and
returns both maps; a video must be `video/mp4` and pass `linkedin.ValidateVideo`. Every image
consumer (`linkedin_creative.go`, `meta.go`, `microsoft_creative.go`, `twitter_creative.go`,
`googleads_creative_assets.go`, `reddit_asset.go`) refuses a `model.MimeTypeMP4` asset before any
request. Reddit holds no bytes, so its port (`redditAssetSizer`) is the bytes-free
`GetAssetMetadata` rather than `GetAssetSize`: `checkRedditAsset` gets size and mime type from one
query and refuses a video before the campaign and ad group exist (the signed route would 404 it
only at promoted-post time). Pinned by the `video asset in the image slot` case of
`TestRedditAsset_RefusedBeforeAnyUpstreamCall`.
`TestPlatformConfigsNameTheirAssetUnderOneKey` accepts `videoAssetId` as the second snapshot key.
See [LinkedIn Video Sponsored Content](../architecture/linkedin-video-ads.md).

**LinkedIn variant name, call to action and description (#588, #589).** `checkVariantsShape`
refuses a `variants[].name`, `callToAction` or `description` that is not a JSON string (null
included), since the best-effort pre-flight decode would drop it silently; `linkedinVariants`
refuses a `callToAction` while `linkedinCallToActionEnabled` (`LINKEDIN_ADS_CALL_TO_ACTION_ENABLED`,
off by default) is off, then runs `linkedin.ValidateVariantFields` (label enum, repeated names)
and, when the event name is known, `linkedin.ValidateCreativeNames` (a name equal to an unnamed
variant's `<event> | variant-N` default; `PreflightCreate` takes the event name from
`model.CreatePreflightBrief` through `linkedinPreflightEventName`, PR #638 review).
`PreflightCreate` (synchronous 400) and `Dispatch` (not-created refusal) both run the two.
`linkedinSnapshotConfig` redacts `Name` and `Description` like `IntroText`; `CallToAction` is an
enum and kept.

**LinkedIn Audience Expansion and Audience Network (#667).** `linkedin_delivery_options.go`.
`checkDeliveryOptionsShape` refuses an `audienceExpansionEnabled` or `offsiteDeliveryEnabled` that
is not a JSON boolean (null reads as omitted); `Dispatch` runs it before the strict decode, like
`checkAdAccountIDShape`, so a mistyped value is the config refusal rather than a decode error.
`linkedinDeliveryOptions` refuses either field, `false` included, while
`LINKEDIN_ADS_DELIVERY_OPTIONS_ENABLED` is off, then runs `linkedin.ValidateDeliveryOptions`
(the Audience Network on a text create). `PreflightCreate` (synchronous 400) and `Dispatch`
(not-created refusal, after the format) both run them; the result reaches the client as
`CampaignInput.DeliveryOptions`. `ReadSettings` reports both fields upstream-only
(`audience_expansion_enabled`, `offsite_delivery_enabled`) through `boolToStrPtr`, so an
unreported value is absent, not `"false"`.

**LinkedIn creative rotation (#963).** `linkedin_creative_rotation.go`.
`checkCreativeSelectionShape` refuses a `creativeSelection` that is not a JSON string (null reads as
omitted); `Dispatch` runs it before the strict decode. `linkedinCreativeSelection` refuses any value
while `LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED` is off, then runs
`linkedin.ValidateCreativeSelection`. `PreflightCreate` (synchronous 400) and `Dispatch`
(not-created refusal) both run them; the result reaches the client as
`CampaignInput.CreativeSelection`.

**LinkedIn brand awareness (#983).** `linkedin_brand_awareness.go`. `linkedInConfig.objective`
`"brand_awareness"` resolves in `linkedinObjective` through `linkedinBrandAwarenessObjective`: refused
while `LINKEDIN_ADS_BRAND_AWARENESS_ENABLED` is off, then by `linkedin.ValidateBrandAwareness`.
`checkAwarenessGoalShape` refuses a non-string `awarenessGoal`; `linkedinAwarenessGoal` refuses a goal
with another objective or while the gate is off. Both `PreflightCreate` and `Dispatch` run them; the
goal reaches the client as `CampaignInput.AwarenessGoal`.

**LinkedIn video views (#1000).** `linkedin_video_views.go`. `linkedInConfig.objective`
`"video_views"` resolves in `linkedinObjective` through `linkedinVideoViewsObjective`: refused while
`LINKEDIN_ADS_VIDEO_VIEWS_ENABLED` is off, then by `linkedin.ValidateVideoViews` (a video create —
the first variant names a `videoAssetId` — automatic bidding, no target cost).

**LinkedIn bidding options (#1014).** `linkedin_bid_options.go`. `checkBidOptionsShape` refuses a
wrong-typed or null `manualCostType`, `costCapUsd` or `leadOptimization` before the strict decode;
`linkedinBidOptions` (both `PreflightCreate` and `Dispatch`, after `linkedinAwarenessGoal`) refuses
them while `LINKEDIN_ADS_BID_OPTIONS_ENABLED` is off, always refuses `leadOptimization`
`"qualified_leads"` (no documented way to confirm qualified-lead setup), and checks manual CPM and
cost cap against the resolved bidding, objective and format. Accepted values reach the client as
`CampaignInput.ManualCostType` and `CampaignInput.CostCap`. A manual CPM create sets
`bidPlan.nonCPC`, so the row records strategy manual but no `max_cpc_bid`; the result blob records
`costType` and, for cost cap, `costCap`.

**LinkedIn extra targeting facets (#975).** `linkedin_extra_targeting_facets.go`.
`linkedinExtraTargetingFacetsGate` refuses a `targeting` naming `ageRanges`, `genders` or
`yearsOfExperienceRanges` (`linkedin.ExtraTargetingFacetsUsed`) while
`LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED` is off. `linkedinTargeting` runs it before
`linkedin.ValidateTargeting`, so `PreflightCreate` (synchronous 400) and `Dispatch` (not-created
refusal) both refuse before any request; it then validates with `linkedin.ValidateCreateTargeting`,
accepting the three only while the gate is on, so an unknown-facet refusal lists them only then.
`linkedinTargetingNotEditable` reports a live campaign carrying any of them as not editable, since
the update lever does not carry them.

**LinkedIn search-based targeting facets (#1015).** Same file. `schools`, `degrees`,
`fieldsOfStudy`, `titlesPast`, `employersPast` and `followedCompanies`
(`linkedin.SearchTargetingFacetsUsed`) are refused by name while
`LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED` is off: at create by
`linkedinSearchTargetingFacetsGate` in `linkedinTargeting`, and on the update lever in
`WriteTargeting` before `linkedin.PrepareGatedTargetingUpdate`, so neither sends anything; the
targeting read checks editability with the same gate.
Validation takes the gate too, so an unknown-facet refusal lists them only while it is on.
`linkedinTargetingNotEditable` reports a campaign carrying any of them as not editable while the
gate is off.

**LinkedIn list-based targeting facets (#1047).** Same file. `memberBehaviors`, `buyerGroups`,
`companyCategory` and `growthRate` (`linkedin.ListTargetingFacetsUsed`) are refused by name while
`LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED` is off, at the same three points as the #1015 facets
(`linkedinListTargetingFacetsGate`, `WriteTargeting`, `linkedinTargetingNotEditable`).
`SearchTargetingEntities` serves them through `listTargetingEntities`: one `ListTargetingEntities`
read per facet, cached whole in the typeahead cache (an empty list is not cached), with an optional
query filtering the cached list locally. Concurrent cold reads of one facet through one connection
share that read (`fetchTargetingEntityList`, `listLookups` single-flight keyed by facet, connection
and credential version), as `nameLookups` does; only the reader whose call ran reports it upstream.

**LinkedIn Lead Gen Form campaigns (#664).** `linkedin_lead_gen.go`. `linkedInConfig.objective`
`"lead_generation"` resolves in `linkedinObjective` to `linkedin.ObjectiveLeadGeneration`, refused
with a manual bid. `checkLeadGenShape` refuses a `leadGenForm` or `leadGenCallToAction` that is not a
JSON string (`Dispatch` runs it before the strict decode); `linkedinLeadGen` refuses all three while
`LINKEDIN_ADS_LEAD_GEN_ENABLED` is off, a form or label without the objective, then runs
`linkedin.ValidateLeadGen` (form id shape, label, text format, Audience Network, variant call to
action) against the validated delivery options. `PreflightCreate` and `Dispatch` both run it, after
the delivery options; the result reaches the client as `CampaignInput.LeadGen`.
`ListLinkedInLeadForms` (in `linkedin_lookups.go`) serves the form picker through
`createLookupClient`, like the segment and conversion pickers. `linkedinResultObjective` accepts a
recorded `LEAD_GENERATION`, so the settings readback compares it.

**Meta video variants (#550 gap 9).** `checkMetaVideoVariants` (gate `META_VIDEO_ENABLED`, uuid
shape, no `imageUrl`, and an `imageAssetId` as its thumbnail only behind `META_VIDEO_THUMBNAIL_ENABLED`, #1031) runs in `PreflightCreate` and `Dispatch`. `resolveVariantAssets` resolves
each variant's image slot and video slot through one `resolveSlot` closure (shared dedupe cache and
`AssetReserver` reservation); `checkMetaSlotMime` refuses a non-MP4 named as a video and an MP4 named
as an image. A video variant beside a `leadFormId` needs `META_LEAD_FORM_MEDIA_ENABLED` (#1166), on an added ad
too. `TestPlatformConfigsNameTheirAssetUnderOneKey` accepts `videoAssetId` as the second
snapshot key. See [Meta Video Ads](../architecture/meta-video-ads.md).

**Meta carousel format (#550 gap 10).** `metaConfig.Format` is gated and validated by
`checkMetaFormat` (`META_CAROUSEL_ENABLED`, `meta.NormalizeFormat`, `meta.ValidateCarousel`) in
`PreflightCreate` and `Dispatch`, and type-checked through `metaStringConfigKeys`. `Dispatch`
compares `AdCount` against `metaRequestedAds` (one for a carousel), so a created carousel is not
`created_degraded`. `checkMetaCardLinks` gates a card's `linkUrl`
(`META_CAROUSEL_CARD_LINKS_ENABLED`, #1032), and `checkMetaFormat` a video card (`META_CAROUSEL_VIDEO_ENABLED`,
#1144) on top of `checkMetaVideoVariants`. A `leadFormId` on a carousel needs `META_LEAD_FORM_MEDIA_ENABLED`
and passes `meta.CheckCarouselLeadForm` (#1166). See [Meta Carousel Ads](../architecture/meta-carousel-ads.md).

**Meta boost format (`meta_boost.go`, #1136).** `checkMetaFormat` hands format `"boost"`, and any
`boostPost`, to `checkMetaBoost`: `META_BOOST_POST_ENABLED`, then `meta.CheckBoost`, in `PreflightCreate`
and `Dispatch`. `boostInstagramMedia` (#1202) goes there too, behind `META_BOOST_INSTAGRAM_ENABLED` instead.
`metaRequestedAds` is one. `metaIsBoost` (result or snapshot) makes `metaAdAddSnapshot`
refuse the campaign. See [Meta Boost Ads](../architecture/meta-boost-ads.md).

**Meta dynamic creative (`meta_dynamic_creative.go`, #1154).** `checkMetaDynamicCreative`
(`META_DYNAMIC_CREATIVE_ENABLED`, then `meta.NormalizeDynamicCreative`) runs in `PreflightCreate`, on the value
`decodeMetaDynamicCreative` read by itself, and in `Dispatch`. The images go through the variants' stored-asset
resolver (`resolveNamedAssets`): same brief scope, reservation and type check. `metaRequestedAds` is one. The
snapshot keeps the block with URLs and texts redacted as a variant's are. See
[internal/platform/meta](internal-platform-meta.md).

**Meta Stories image (`meta_story_image.go`, #1167).** `checkMetaStoryImages` (`META_STORY_IMAGE_ENABLED`, then
`meta.CheckStoryImages`) runs in `PreflightCreate` and `Dispatch`, after the placements are decoded and checked.
`resolveNamedAssets` resolves `storyImageAssetId` as a third slot of the variant, and the snapshot redacts
`storyImageUrl` as it does `imageUrl`. `add-meta-ad` has no such field. See
[internal/platform/meta](internal-platform-meta.md).

**LinkedIn targeting update lever (#666, #552 gap 10).** `linkedin_targeting_update.go` makes
`LinkedInDispatcher` a `service.TargetingWriter`. `WriteTargeting` refuses (400, `rejectedTargetingError`
wrapping `domain.ErrTargetingRejected`) while `LINKEDIN_ADS_TARGETING_UPDATE_ENABLED` is not exactly
`"true"`, then applies the bid lever's row guards (provenance, adopted, verbatim campaign id →
`ErrTargetingUnwritable`), reads the create-time `employerExclusions` from the row's service-owned
result blob (`CampaignResult.EmployerExclusions`, which `campaignFromLinkedIn` records non-nil since
#666 only when `CampaignResult.CampaignCreated` says this run created the campaign; never the caller-editable `config_snapshot`; not recorded → 409), runs `linkedin.PrepareTargetingUpdate` (400 with the rule's
sentence), resolves the connection, checks the account and status LinkedIn reports, and sends
`UpdateCampaignTargeting` once. Unconfirmed → `unconfirmedTargetingWriteError`; LinkedIn's definite
400/422 → 400. On success `campaign.ConfigSnapshot` gets the sent `targeting`, `geoTargets` and the trusted
`employerExclusions` (known
labels kept; `targetingProfile`, `targetingProfiles` and `jobFunctions` dropped since a custom
targeting leaves them unread; other keys untouched), which the service persists.

**LinkedIn targeting readback (#851).** `linkedin_targeting_read.go` makes `LinkedInDispatcher` a
`service.TargetingReader`. `ReadTargeting` applies `ReadSettings`' provenance and account guards, makes
the one `GetCampaignSettings` GET (no deployment gate: it writes nothing), and parses
`targetingCriteria` with `linkedin.ParseTargetingCriteria` (a shape the update cannot hold →
`domain.ErrTargetingUnreadable`, 409). The row's recorded `employerExclusions` are removed from
`exclude.employers` and reported apart, since every update merges them back. `Editable` is false, with a
service-authored reason, when `WriteTargeting` would refuse the readback sent back unchanged: gate off,
adopted, LinkedIn omitting the account or status or reporting the campaign terminal, no recorded exclusions, an unknown recorded location facet, an upstream facet other than the recorded one the
update sends under, or `PrepareTargetingUpdate` refusing it.

**Reddit targeting update lever (#903).** `reddit_targeting_update.go` makes `RedditDispatcher` a
`service.TargetingWriter` for `change.Reddit` (`model.RedditTargetingChange`, the request's
`reddit_targeting`; a LinkedIn-shaped change is 400). `WriteTargeting` refuses (400,
`rejectedTargetingError`) while `REDDIT_TARGETING_UPDATE_ENABLED` is not exactly `"true"`, then runs
`reddit.NormalizeTargetingUpdate` (400) and the create flags for sub-country geolocations, country
exclusions and sub-country exclusions (400), then the row guards: provenance, at least one recorded
ad group (`redditAdGroups`; none → 409, adopted), addressable ids. Communities and interests go to the
subreddit ad group of a split create (#804) or an untyped single ad group (`redditAudienceAdGroups`;
none → 409); geolocations and exclusions to every recorded ad group. Campaign-state refusals are
`unwritableTargetingError` (409 with a service-authored reason, so the service never answers with
LinkedIn's wording). It reads the campaign (`GetCampaignSettings`: absent → 404; the status switch is closed, as the
campaign lookup's and the end-date lever's are, #910: only exactly ACTIVE or PAUSED goes through, and
ARCHIVED/DELETED, unreported, blank or unrecognised → 409), resolves communities and interests behind `REDDIT_TARGETING_RESOLUTION_ENABLED`
and validates sub-country ids (`ValidateGeolocations`) as at create (a value Reddit does not offer →
400; `redditTargetingFieldNames` renames the refusal's create-path field — `redditConfig.subreddits`,
`interests`, `subCountryGeoTargets`, `excludedSubCountryGeoTargets` — to the PATCH body's
`reddit_targeting.*` member, #910), then takes the per-ad-group targeting locks the keyword levers use, all
together as ONE hold (`lockRedditTargetingAll` → `KeywordTargetingWriteLock.LockAll`, #910): on
Postgres the whole set sits on one pooled connection, so a split update costs the campaign claim plus
one connection, not the claim plus one per ad group; the set is tried in sorted order and given back
whenever any member is held elsewhere, so it never holds part of itself while it waits (in progress
at the 10 s bound → 409; the in-process lock never grants the set to a request whose context has ended, even when every member is free). It then reads every touched ad group (`GetAdGroupTargeting`: present, under this
campaign, legible). Communities on a single ad group that targets none, or a community in its
`excluded_communities`, are refused; the final geography passes `reddit.CheckGeoPair`. Members an ad
group already holds are not written; none to write records the change with no PATCH. Each changed ad
group gets one `ReplaceAdGroupTargetingMembers` and a re-read (the same campaign the planning read
proved, written members as sent, every other member's fingerprint unchanged). The first write's failure is classified (unconfirmed → 503, Reddit's
4xx → 400, else 503 not modified); any failure after a write applied is `unconfirmedTargetingWriteError`
("partially applied"), and an unconfirmed outcome keeps the whole set for the cooldown. On success the
snapshot's `subreddits`, `interests`, `geoTargets`/`subCountryGeoTargets` and
`excludedGeoTargets`/`excludedSubCountryGeoTargets` record what was sent; a snapshot that is missing or
not an object starts from an empty object (as `linkedinTargetingSnapshot` does, #910), so a confirmed
update is never left unrecorded. The readback is #912's
`ReadTargeting`, below.

**Reddit targeting readback (#912).** `reddit_targeting_read.go` makes `RedditDispatcher` a
`service.TargetingReader`: `get-campaign-targeting`'s Reddit arm, `model.CampaignTargetingReadback.Reddit`
(`model.RedditTargetingReadback`). It shares the update's guards through helpers extracted from
`WriteTargeting`: the gate (`REDDIT_TARGETING_UPDATE_ENABLED`; off → `rejectedTargetingError`, 400,
before any request), `redditTargetingRow` (provenance, at least one recorded ad group, addressable
ids; 409), `verifyRedditAccountMatch`, `readRedditTargetingCampaign` (absent → 404, another account →
mismatch) and `readRedditAdGroupTargeting` per recorded ad group (present, in the account, under this
campaign, legible; 409 with the update's sentences). No lock and no write. Communities (via
`reddit.NormalizeSubreddits`, so no `r/`) and interests come from the audience ad groups
(`redditAudienceAdGroups`); geolocations and exclusions (upper-cased) are the union over every ad
group, with `GeolocationsDiffer`/`ExcludedGeolocationsDiffer` when the ad groups' lists differ
(`reddit.SameMemberValues`). `NotEditable` maps each member the update would refuse sent back
unchanged to its reason (`redditTargetingNotEditable`): no audience ad group, an audience ad group
with no community, a community also in `excluded_communities`, `NormalizeTargetingUpdate` or the
create gates (`redditTargetingUpdateGates`), or `reddit.CheckGeoPair` against each ad group's other
geography member; any campaign status but exactly ACTIVE or PAUSED (ARCHIVED, DELETED, omitted,
blank or unrecognised, #910) makes every member not editable, with the update's reason.
`Editable` is true when any member is.

**LinkedIn end-date update lever (#873, brief row L20).** `linkedin_schedule_update.go` makes
`LinkedInDispatcher` a `service.ScheduleWriter`. `WriteSchedule` refuses (400, `scheduleRefusalError`
wrapping `domain.ErrScheduleRejected`) while `LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED` is not exactly
`"true"`, then applies the bid lever's row guards (provenance; adopted or an unaddressable stored id →
`ErrScheduleUnwritable`, 409), checks the end date's shape (`linkedin.ValidateScheduleEndDate`, 400),
resolves the connection, reads the campaign (`GetCampaignSettings`) and its account, and calls
`UpdateCampaignEndDate`. Errors are classified in order: `ErrScheduleGroupNotCovered` (the campaign was
not written, so never unconfirmed: the generic 503 "not modified"), unconfirmed →
`unconfirmedScheduleWriteError`, `linkedin.ErrScheduleUnwritable` → 409 and `ErrScheduleInvalid` or
LinkedIn's definite 400/422 → 400, each with the platform package's sentence. On success
`campaign.EndDate` and the snapshot's `endDate` (other keys untouched; a non-object snapshot left
alone) record the new end, which the service persists.

**Reddit end-date update lever (#903).** `reddit_schedule_update.go` makes `RedditDispatcher` a
`service.ScheduleWriter`. `WriteSchedule` refuses (400) while `REDDIT_SCHEDULE_UPDATE_ENABLED` is not
exactly `"true"`, then the row guards: provenance, at least one recorded ad group (`redditAdGroups`;
an adopted row records none → 409), addressable ids, and a calendar `end_date`
(`reddit.ScheduleEndTime`, 00:00 UTC of the day as at create). It reads the campaign
(`GetCampaignSettings`) and EVERY recorded ad group (`GetAdGroupSchedule`, each reported under this
campaign). An end every entity already has is recorded with no write (retry reconciles). Otherwise
`redditScheduleGuards`: status reported and ACTIVE or PAUSED (a closed switch since #910: ARCHIVED,
DELETED, blank or unrecognised → 409, as the campaign lookup's switch is), not ended, the end in the future and
after the start (400), CBO on, and for a longer flight a recognized `goal_type` (unreported or other
than LIFETIME_SPEND/DAILY_SPEND → 409) and, for LIFETIME_SPEND, a reported positive `goal_value` (else
409) held to `ValidateBudgetFloor`'s $5 a day (400); a shorter flight skips the budget checks. A later end PATCHes the campaign then each ad group, an earlier end the ad groups
first; entities already at the end are skipped. The first write's failure is classified (unconfirmed
503, `reddit.ErrScheduleRefused` → 400, else 503 not modified); any failure after a write applied is
`unconfirmedScheduleWriteError` ("partially applied"). On success `recordRedditEndDate` sets
`EndDate` and the snapshot's `endDate` via the shared `snapshotWithEndDate` (renamed from
`linkedinSnapshotWithEndDate`).

**Google Ads flight-date lever (#925, brief row G26).** `googleads_schedule_update.go` makes
`GoogleAdsDispatcher` a `service.ScheduleWriter`. `WriteSchedule` refuses (400) while
`GOOGLE_ADS_SCHEDULE_UPDATE_ENABLED` is not exactly `"true"`, then: provenance, an addressable id,
calendar dates and an end not before a requested start (400); a well-formed stored customer id
(else a connection defect, system-scoped) that is the creating customer; the campaign read (`GetCampaignSettings`: absent → 404, status unreported or
REMOVED → 409, start unreported or unreadable → 409) and `customer.time_zone` (unknown → 409), in which
every date is held. Dates the campaign already has are recorded with no write. Otherwise
`googleAdsScheduleGuards`: not ended (409), a start change only before the start (409) and not before
today (400), the end not past and not before the start (400). One `UpdateCampaignSchedule`; an
unconfirmed outcome is `unconfirmedScheduleWriteError`, `googleads.ErrScheduleRefused` is a 400.
`recordGoogleAdsDates` sets `EndDate`/`StartDate` and the snapshot's `endDate`/`startDate` through
`snapshotWithField` (which `snapshotWithEndDate` now wraps).

**Meta end-date update lever (#979).** `meta_schedule_update.go` makes `MetaDispatcher` a
`service.ScheduleWriter`. `WriteSchedule` refuses (400) while `META_SCHEDULE_UPDATE_ENABLED` is not exactly
`"true"`, then: provenance, a recorded ad set (`metaAdSetID`; an adopted row records none → 409) and a
calendar `end_date` (`meta.AdSetEndTime`, 23:59:59 UTC as at create). The identity checks are `openMetaAdSet` and the
status rule `metaClosedStatus` (`meta_ad_set_edit.go`), shared with the targeting lever (#981). The create writes the flight on the
AD SET, so that is the object written. It reads the campaign and the ad set (`GetCampaignSettings`): reported
under the creating account, the ad set present and this campaign's (409). An end the ad set already has is
recorded with no write (retry reconciles). Otherwise `metaScheduleGuards`: the campaign's status and the ad set's
own reported and not DELETED/ARCHIVED, start and end readable, not ended (409), the new end not past and after the start (400).
One `UpdateAdSetEndDate`; an outcome `meta.ClassifyAdSetWrite` calls unconfirmed is `unconfirmedScheduleWriteError`,
`meta.ErrScheduleRefused` is a 400. Meta's minimum budget for a longer flight varies by account and is left
to Meta's own refusal. `recordMetaEndDate` sets `EndDate` and the snapshot's `endDate`.

**Meta several ad sets (#1161).** `meta_several_ad_sets.go`. `decodeMetaAdSets` decodes `metaConfig.adSets` strictly
from its raw value, after the `META_AD_SETS_ENABLED` gate, and refuses campaign-level budget, geoTargets or targeting on
their raw values. `checkMetaAdSets` runs the campaign-level checks on a view of the config per entry. PreflightCreate and
Dispatch call both. The row's budget is the sum, or the campaign's own with `campaignBudget` (`metaRowBudget`), and the ads asked for are variants times ad sets
(`metaRequestedAds`). Such a row records no single ad set, so `metaAdSetID` is empty. `ToggleStatus` hands it to
`toggleSeveralAdSets`. The levers on one ad set or ad ask `model.MetaAdSetRecorded`. The settings readback leaves the recorded
regions and cities unknown, and the audience estimate refuses the field.

**Meta Advantage+ (#1233).** `meta_advantage_plus.go`. `checkMetaAdvantagePlus` applies the `META_ADVANTAGE_PLUS_ENABLED`
gate and `meta.CheckAdvantagePlus`, in PreflightCreate and Dispatch, last of the create checks: a setting's own gate or
shape is refused first.

**Editing one of several ad sets (#1163).** `meta_several_ad_set_edits.go`. `metaAdSetForEdit` picks the ad set of a budget,
targeting or add-ad change: the id the request names when the row records it (`domain.ErrMetaAdSetNotRecorded`
otherwise), the only one without an id, `domain.ErrMetaSeveralAdSets` when there are several. `openMetaAdSet` proves
that one; `openMetaAdSets` proves all of them for an end date. `checkMetaBudgetAgainstBid` runs only on a campaign with
several. `partialScheduleError` carries which ad sets have the new end; the service returns its reason with a 503.
`WriteBid` still answers `ErrMetaSeveralAdSets`.

**Meta targeting update lever (#981).** `meta_targeting_update.go` makes `MetaDispatcher` a
`service.TargetingWriter`. `WriteTargeting` refuses (400) while `META_TARGETING_UPDATE_ENABLED` is not exactly `"true"`,
when `change.Meta` is nil or names nothing, and for a non-empty member whose create flag is off
(`metaTargetingUpdateGates`; a clear needs only the update's flag). After `openMetaAdSet` it reads the ad set's
targeting and merges the request into it (`meta.PlanTargetingUpdate`), because Meta replaces the whole object: members
the request does not name go back as read. A result equal to what the ad set holds is recorded with no write and no
status rule or lookups (retry reconciles). Otherwise `metaClosedStatus` (409), then the create's read-only lookups
(`meta.CheckPlannedTargeting`), then a second targeting read (409 if it moved meanwhile), then one `UpdateAdSetTargeting`. `metaTargetingFailure` maps a `PreflightRefusal` to a
400 with `metaUpdateWording` turning the create's sentence into the update's, and `ErrTargetingNarrowed`,
`ErrTargetingOtherLocations` and `ErrTargetingUnreadable` to a 409; a failed read stays a 503.
`recordMetaTargeting` writes `targeting` and `geoTargets` into the snapshot. The service requires
`global_marketing_ops` when either custom audience list is named, empty included
(`MetaTargetingUpdateMarketingOpsInputs`).

**Google Ads bid strategy lever (G27, #954).** `googleads_bid_strategy.go` makes `GoogleAdsDispatcher`
a `service.BidStrategyReader` and `service.BidStrategyWriter`. Both run provenance, an addressable id
and the creating customer first. `ReadBidStrategy` returns `GetCampaignBidStrategy`'s strategy and
target with the channel's allowed set (none for a campaign without creation evidence, a removed or a
portfolio one). `WriteBidStrategy` refuses (400) while `GOOGLE_ADS_BID_STRATEGY_UPDATE_ENABLED` is not
exactly `"true"`, then refuses (409) a campaign without creation evidence, and after the read an absent
one (404), an unreported status or channel, REMOVED or a portfolio strategy (409). Creation evidence
(`googleAdsCampaignCreatedHere`) is no `adopted` marker AND a recorded `campaignBudgetId`: neither
adoption path records a budget, so an unmarked adopted row (adopt-campaign before the marker, or a
dispatch-time `adoptExisting` row) is refused too. `googleads.PlanBidStrategyChange` applies the create
path's rules for the channel (400 with its sentence); both it and the read's allowed set take
`GOOGLE_ADS_DG_TARGET_ROAS_ENABLED`, which adds `target-roas` on Demand Gen (C8). A campaign already bidding as asked gets no write;
otherwise one `UpdateCampaignBidStrategy` (unconfirmed → `unconfirmedBidStrategyWriteError`,
`ErrBidStrategyRefused` → 400), then a re-read that is returned; a re-read that fails or does not match
the plan is unconfirmed (503), so a mask Google accepts without switching is never reported as written.
Nothing is persisted.

**Google Ads location change (C18 / G30, #1060).** `googleads_locations.go` makes `GoogleAdsDispatcher`
a `service.GoogleLocationsReader` and `service.GoogleLocationsWriter`, with the bid strategy lever's
guards and order (`googleAdsLocationsClient`, `googleAdsCampaignCreatedHere`, the campaign read).
`WriteGoogleLocations` refuses (400) while `GOOGLE_ADS_LOCATION_UPDATE_ENABLED` is not exactly `"true"`;
refuses (409) a campaign without creation evidence, REMOVED, with no reported status or channel,
Demand Gen (locations on its ad groups) or another channel; reads the location criteria
(`ListCampaignLocations`) and plans with `googleads.PlanLocationChange` (400 for the create path's geo
rules or a change leaving no location). No change sends nothing; otherwise one
`UpdateCampaignLocations` and a re-read, which must show exactly the planned sets or the outcome is
unconfirmed (503). A location criterion that is not ENABLED is refused (409) before planning, and the
re-read must show every location ENABLED. The read refuses Demand Gen (409) rather than report its
ad-group locations as none. The service holds the campaign's write claim (`ClaimCampaignVersion` at the
row's current version) across the read, mutate and re-read, so two changes cannot plan against one read
and together remove every location. Nothing is persisted, so the row's recorded geo criterion ids (the Display
activation gate's evidence) go stale; an edit never leaves no location, and a Display campaign created
untargeted is let through by the gate's live location read under the same flag (#1075).

**Google Ads sitelink, callout and snippet change (C19 / G32, #1069).** `googleads_campaign_assets.go`
makes `GoogleAdsDispatcher` a `service.GoogleCampaignAssetsReader` and `service.GoogleCampaignAssetsWriter`,
with the location change's guards and order. `WriteGoogleCampaignAssets` refuses (400) while
`GOOGLE_ADS_ASSET_UPDATE_ENABLED` is not exactly `"true"`; refuses (409) a campaign without creation
evidence, REMOVED, with no reported status or channel, or a channel that takes none of the three types;
reads the links (`ListCampaignExtensionAssets`), refuses (409) a paused link of a type being changed, and
plans with `googleads.PlanAssetChange` (400 for the create path's asset rules). New sitelinks are
tagged from the brief (event slug or name, `hsToken`, project, brief id) and the row's campaign name. No
change sends nothing; otherwise one `UpdateCampaignExtensionAssets` and a re-read that must show exactly
the planned links or the outcome is unconfirmed (503). The brief's event details are read only when
sitelinks are sent, and a sitelink that already names its `utm_campaign` keeps it as written. The service
passes the brief and holds the write claim across the read, mutate and re-read, and for
`unconfirmedLockCooldown` after an unconfirmed write. Nothing is persisted.

**Google Ads search theme change (C20 / G33, #1076).** `googleads_search_themes.go` makes
`GoogleAdsDispatcher` a `service.GoogleSearchThemesReader` and `service.GoogleSearchThemesWriter`, with
the location change's guards and order. `WriteGoogleSearchThemes` refuses (400) while
`GOOGLE_ADS_PMAX_SEARCH_THEMES_UPDATE_ENABLED` is not exactly `"true"` or the asset group id is not
numeric; refuses (409) a campaign without creation evidence, REMOVED, with no reported status, or not
PERFORMANCE_MAX; reads the asset groups (`ListSearchThemeAssetGroups`) and refuses (404,
`ErrGoogleAssetGroupAbsent`) a group that is not a live group of the campaign; plans with
`googleads.PlanSearchThemeChange` (400 for the create's theme rules). No change sends nothing; otherwise
one `UpdateSearchThemes` and a re-read, which must show exactly the planned themes on that group or the
outcome is unconfirmed (503). The asset group id is a request field so a campaign with several groups
(C31) needs no new contract. The service holds the campaign's write claim across the read, mutate and
re-read, as the location change does, and after an unconfirmed write keeps it for
`unconfirmedLockCooldown`, as the asset change does, so a following change cannot plan against a stale
read. Nothing is persisted.

**Google Ads recommendation apply or dismiss (C30 part 2, #1098).** `googleads_recommendation_change.go`
makes `GoogleAdsDispatcher` a `service.GoogleRecommendationWriter`, with the ad schedule change's guards
and order. `WriteGoogleRecommendation` refuses (400) while `GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED` is
not exactly `"true"` or for an action other than apply or dismiss; refuses (409) a campaign without
creation evidence, REMOVED or with no reported status; reads the recommendation by resource name
(`GetRecommendation`, 404 when gone). Dismiss works for any type (already dismissed sends nothing).
Apply is allowed only for types in `googleAdsApplicableRecommendationTypes` (KEYWORD), and only with
`GOOGLE_ADS_KEYWORD_ADD_ENABLED`, on a Search campaign that bids automatically
(`googleads.KeywordBidIsInert`; MANUAL_CPC is 409), into an ad group the row records, for a keyword
`ValidateKeywordAdditions` accepts and the ad group does not hold; it is sent with no bid. One call,
then a re-read (the keyword ENABLED in the ad group, or the recommendation dismissed or gone), else
unconfirmed (503). The service holds the write claim across it, and for `unconfirmedLockCooldown`
after an unconfirmed change.

**Google Ads ad schedule change (C18 / G30, #1079).** `googleads_ad_schedules.go` makes
`GoogleAdsDispatcher` a `service.GoogleAdSchedulesReader` and `service.GoogleAdSchedulesWriter`, with the
location change's guards and order. `WriteGoogleAdSchedules` refuses (400) while
`GOOGLE_ADS_AD_SCHEDULE_UPDATE_ENABLED` is not exactly `"true"`; refuses (409) a campaign without
creation evidence, REMOVED, with no reported status or channel, a channel other than Search, Display,
Performance Max or Demand Gen, holding an interval that is not ENABLED, or Demand Gen with an interval
adjusted in Google Ads (an update there is unverified); reads the criteria
(`ListCampaignAdSchedules`) and plans with `googleads.PlanAdScheduleChange` (400 for the create's ad
schedule rules or a modifier on Demand Gen). No change sends nothing; otherwise one
`UpdateCampaignAdSchedules` and a re-read, which must show exactly the planned intervals and modifiers
or the outcome is unconfirmed (503). The service holds the campaign's write claim across the read,
mutate and re-read, and after an unconfirmed write keeps it for `unconfirmedLockCooldown`. Nothing is
persisted.

**Google Ads ad text change (C17 step 2, #1101).** `googleads_ad_text.go` makes `GoogleAdsDispatcher` a
`service.GoogleAdTextReader` and `service.GoogleAdTextWriter`, with the ad schedule change's guards and
order. `WriteGoogleAdText` refuses (400) while `GOOGLE_ADS_AD_TEXT_UPDATE_ENABLED` is not exactly
`"true"` or an id is not numeric; refuses (409) a campaign without creation evidence, REMOVED or with no
reported status, an ad Google does not list under the named ad group of the campaign, a REMOVED ad or ad
group, and any ad type other than responsive search, responsive display and Demand Gen multi-asset;
reads the ad (`GetAdText`) and plans with `googleads.PlanAdTextChange` (400 for the create's text rules
or a field the type lacks). No change sends nothing; otherwise one `UpdateAdText` and a re-read, which
must show the changed fields as planned or the outcome is unconfirmed (503). The service holds the
campaign's write claim across the read, mutate and re-read, and after an unconfirmed write keeps it for
`unconfirmedLockCooldown`. Nothing is persisted.

### Newsletter slot lines under the full rebuild

A newsletter whose previous issue has no footer to keep is written by the full rebuild, which has
no previous issue's image modules to keep or replace. `applyEmailContentWithHero` takes the slots
(`rebuildSlots`) and the rebuild writes the body slot-aware (`RebuildEmailContentInput.ImageSlots`,
`addSlottedBodySections`), for the issue and for its A/B variant: each stretch of text is its own
rich-text module, and a slot with an image of this issue's own (`bodyImages`, hosted) is that image
as an image module of its own, keyed in the slot family, in the slot line's place; a supplied image
no line names follows the content, before the button. Separate modules, not images inside the text:
the next issue reads its slots from the image modules between header and footer, so the round trip
holds. A slot line with no image is left out and the operator is told how many
(`hubspot.UnfilledImageSlots`, `newsletterSlotsNotKeptWarning`), for variant B's own body as well
as the issue's. Never the literal "[Image N]" text in the draft.

### A/B variant creation outcomes

`createABVariantOf` (both the newsletter and the event path) tells a definite refusal, which
created nothing and is logged only, from an ambiguous one (`hubspot.IsUnconfirmed`: a timeout, a
5xx or 429, a 2xx with no id), after which a variant may exist that the result cannot name: that
adds `abVariantUnconfirmedWarning`, telling the operator to check the draft before sending. A
newsletter's variant creation is attempted once (`newsletterVariantTried`); a failed or unconfirmed
one is not retried by the event path, which would make a second variant from the issue.

### Newsletter copy and the two halves of an A/B test

Whether a newsletter has copy is `hubspot.HasNewsletterContent`, the rule both writers refuse by:
`writesSlots` is a newsletter whose `bodyHtml` has content; one without is left as the previous
issue with `newsletterNoCopyWarning`, plus `newsletterImagesWithoutCopyWarning` when `bodyImages`
were given (they are not resolved, uploaded or placed: only a slot line places them). An A/B test
asked for on such an issue creates no variant (`newsletterVariantWithoutCopyWarning`): the
event-email writer would give B the standard footer and write its slot lines as text. Copy that is
slot lines alone with no image for any of them (`hubspot.NewsletterBodyPlaces`, checked before the
variant is created) is treated the same way, with `newsletterNoSlotImageWarning` (#754). Variant B's
body is `newsletterVariantBody`: `bodyHtmlB` when it has content by the same rule, the issue's
otherwise, on the kept-chrome write and the rebuild alike. Every warning a write's outcome
(`hubspot.KeptChrome`) calls for comes from `newsletterWriteWarnings`, run on the issue's outcome
and on B's: images kept from the previous issue (`keptBodyImagesWarning`, B's named as B's) and a
kept issue-specific header; B's are appended with `appendNewWarnings`, so a warning both halves
share is told once.

**Ad Strength (#768).** `GoogleAdsDispatcher.ReadAdStrength` (`googleads_ad_strength.go`)
implements `service.AdStrengthReader`, with `ReadSettings`'s guard order:
1. A row that records no creating customer fails closed (provenance unknown, joined with the
   account mismatch) before the client is resolved.
2. A recorded customer that differs from the connection's is refused after the resolve.

Only then is `googleads.GetAdStrength` called. Nothing is persisted.

## Draft sender, STEP 2B (`hubspot_sender.go`)

`hubspotConfig` carries `fromName` and `replyTo`, sent only by the email configuration's stage.
After the send list is set, `applyDraftSender` writes them with `PatchEmailSettings` (v3 `from`:
`fromName`, `replyTo`). Nothing configured writes nothing, so every other path keeps the clone
source's sender. A refused write is the job warning `draftSenderNotSetWarning`, not a failure: the
draft is already cloned and addressed. The address is never logged, and the two fields are not in
`hubspotConfigProvenance`, the API-visible snapshot. Not applied to an A/B variant.

`hubspotConfig.expectedAudienceId` / `expectedAudienceVersion` bind a dispatch to one audience
row: `resolveBuiltAudience` refuses, before any HubSpot write, when the brief's newest built
HubSpot audience is not that id at that version. The email configuration's stage sends the row its
attach-existing recorded, so another attach or build between approval and the job cannot change
the recipients. Unset for every other caller.

## Reddit per-entity pause/resume (`reddit_entity_status.go`, cs#900)

`RedditDispatcher.ToggleRedditEntityStatus` implements `service.RedditEntityStatusToggler`: pause or
resume ONE ad group or ad. In order, before any write: the kind, id (`reddit.ValidateEntityID`) and
status are checked (`ErrRedditEntityInvalid`); the id must be one the row RECORDED
(`redditRecordedParents`: an ad group of `redditAdGroups`, an ad of `redditChildIDs`) or it is
`ErrRedditEntityNotRecorded` with zero requests — an adopted row records none; provenance
(`verifyRedditAccountMatch`); then the entity is read (`GetAdGroupStatus` / `GetAdStatus`) and must
be under the connection's account (`ErrCampaignAccountMismatch`), this campaign and, for an ad, the
ad group the row records it in (`ErrRedditEntityNotInCampaign`). ARCHIVED/DELETED is
`ErrRedditEntityUnwritable`; an unknown status is a plain error. A connection account id that cannot
address a request (`reddit.ErrInvalidAccountID`) is mapped by `redditEntityReadAccountUnusable` to
`ErrConnectionNotUsable` + `ErrProviderConfigInvalid`, system-scoped (#910). A non-empty `expected`
(the caller's optional `expected_status`, #910) must then equal the read's `configured_status`
exactly, or the call is `ErrRedditEntityStatusChanged` (409) with nothing sent and `beforeWrite`
never run; it is checked after those refusals, so an unreadable or unrecognised entity keeps its
answer, and an empty one skips it. A matching status is `ALREADY_IN_STATE` with nothing sent; otherwise `beforeWrite` runs once and `SetEntityStatus` sends
the PATCH: nil is APPLIED, `IsOutcomeUnconfirmed` is an `unconfirmedToggleError`.

`ToggleStatus` ACTIVE honours the record: `redditHeldEntities` takes the row's
`userPausedAdGroupIds` / `userPausedAdIds` that are still recorded children, `verifyRedditHeldPaused`
reads each (PAUSED, ARCHIVED or DELETED may be held; ACTIVE is `ErrRedditHeldAdGroupActive` /
`ErrRedditHeldAdActive`, 409; under another campaign `ErrRedditEntityNotInCampaign`, 409 — the
service advises recreating the campaign, since the entity lever refuses it too; an unaddressable
connection account id `ErrConnectionNotUsable` via `redditEntityReadAccountUnusable`; anything else a
plain error wrapping the read's (`%w`), 503; nothing written), and
`ActivateCampaignTreeHolding` activates the rest. PAUSE cascades to every entity as before.

## Reddit ad creative change (`reddit_ad_creative.go`, cs#945)

`RedditDispatcher.ChangeRedditAdCreative` implements `service.RedditAdCreativeChanger`: point ONE
recorded ad at a new promoted post. In order, before any write: the ad id (`ErrRedditEntityInvalid`)
and the creative (`reddit.ValidateAdCreative`, `ErrRedditAdCreativeInvalid` wrapping its
`PreflightRefusal`) are checked; the ad must be one the row RECORDED (`redditRecordedParents`,
`ErrRedditEntityNotRecorded`, zero requests); an `image_asset_id` passes
`checkRedditCreativeAsset` (the stored-asset path on, a uuid, `checkRedditAsset` for this brief) and
becomes `lateAssetURL`; provenance; then `GetAdStatus` with the toggle's account, campaign and
ad-group checks, ARCHIVED/DELETED `ErrRedditEntityUnwritable`. `ChangeAdCreative` authors and
PATCHes; every minted URL is scrubbed from its error. A `reddit.AdCreativeError` becomes a
`model.RedditAdCreativeWriteError` (the new post's id, whether the PATCH is unconfirmed); a refusal
of the ad's missing click URL is `ErrRedditAdCreativeInvalid`; anything else is a plain error with
nothing changed.

## Reddit entity list (`reddit_entity_list.go`, cs#911)

`RedditDispatcher.ListRedditCampaignEntities` implements `service.RedditEntityLister`. The stored
campaign id must be valid (`ErrStoredPlatformIDInvalid`). `redditListPlanFor` lists exactly the
entities the levers accept, in creation order: each `redditAdGroups` ad group (with its recorded
`targeting`), then the ads the row records in it, then any `redditChildIDs` ad listed under no ad
group; each ad keeps the ad groups `redditRecordedParents` would give as the ones it may be reported
under, and an ad on a row recording no ad group is left out. The row is decoded once into ad-group,
recorded-ad, parent and deliberate-pause lookups (no per-entity re-decode), and planning stops at
`maxRedditListedEntities` + 1 entries. An empty plan (an adopted row) returns an empty list with a
reason and makes no request. At most `maxRedditListedEntities` (24) are listed and read
(`Truncated`). Then provenance (`verifyRedditAccountMatch`) refuses the whole read, as does an entity
read failing on an unaddressable connection account id (`redditEntityReadAccountUnusable`,
`ErrConnectionNotUsable`, #910), and
`readRedditListEntry` reads each entity with the levers' `readRedditEntityStatus` and never fails.
Each verdict matches the lever's: an invalid recorded id, an expired deadline, a failed read, a
response naming NO ad account (the lever's 503) or an unrecognised status is `unknown`; another ad
account (`redditForeignAccount`), another or NO campaign, or (for an ad) NO ad group or one outside
its recorded parents is `conflict` (the lever's 409 `ErrRedditEntityNotInCampaign` covers a missing
id as well as a differing one), carrying no field Reddit reported; a missing id has its own reason. `deliberately_paused` is the row's `userPausedAdGroupIds` / `userPausedAdIds`.

## Google Ads positive keyword add (`googleads_keyword_add.go`, G28 #926)

`GoogleAdsDispatcher.AddGoogleKeywords` implements `service.GoogleKeywordAdder`. Guards, all before
the first mutate: `GOOGLE_ADS_KEYWORD_ADD_ENABLED` exactly `"true"`; the batch
(`googleAdsKeywordAdditions` → `googleads.ValidateKeywordAdditions`); provisioning; the ad group
(`googleAdsKeywordAddAdGroup`: a named one must be recorded on the row, an omitted one is the only
recorded one); provenance and the account match; the campaign settings read (SEARCH only, a bid
needs MANUAL_CPC); the ad group's live keywords, whose ENABLED matches are `ALREADY_PRESENT` and
PAUSED matches `FAILED` `PAUSED`. Then one
`AddAdGroupKeyword` per new keyword in order: APPLIED, FAILED REJECTED (continues), FAILED NOT_SENT,
or UNCONFIRMED (stops; the rest FAILED NOT_SENT). Pinned by `googleads_keyword_add_test.go`. See
[Google Ads Positive Keyword Add](../architecture/keyword-add-google.md).

## LinkedIn per-creative pause/resume (`linkedin_creative_status.go`, cs#982)

`LinkedInDispatcher.ToggleLinkedInCreativeStatus` implements `service.LinkedInCreativeStatusToggler`.
Before any write: the creative id (`linkedin.ValidateCreativeID`) and status are checked
(`ErrLinkedInCreativeInvalid`); an adopted row is `ErrLinkedInCreativeAdopted`; provenance
(`verifyLinkedInAccountMatch`); then `GetCreativeState` must report this campaign
(`ErrLinkedInCreativeNotInCampaign`) and, when it names one, the connection's account
(`ErrCampaignAccountMismatch`). ARCHIVED, CANCELED, PENDING_DELETION or REMOVED is
`ErrLinkedInCreativeUnwritable`. A matching status is `ALREADY_IN_STATE` with nothing sent; otherwise
`beforeWrite` runs once and `SetCreativeIntendedStatus` sends the write: nil is APPLIED, unconfirmed
an `unconfirmedToggleError`, the in-review 400 `ErrLinkedInCreativeInReview`.

`ToggleStatus` ACTIVE honours the record: when the row's `userPausedCreativeIds` is not empty
(`linkedInHeldCreatives`) it calls `ActivateCampaignAndCreativesHolding`, and
`linkedInHeldActivateErr` maps its pre-write refusals to `ErrLinkedInHeldCreativeActive` and
`ErrLinkedInAllCreativesHeld` (409). PAUSE cascades to every
creative as before.

## Google Ads per-ad pause/resume (`googleads_ad_status.go`, C17 #1021)

`GoogleAdsDispatcher.ToggleGoogleAdStatus` implements `service.GoogleAdStatusToggler`, and
`ListGoogleAds` `service.GoogleAdLister`. Before any write: numeric ad group and ad ids
(`ErrGoogleAdInvalid`); creation evidence (`googleAdsCampaignCreatedHere`, else
`ErrGoogleAdNotCreatedHere`); provenance, an addressable id and the creating customer
(`googleAdsAdClient`, the bid strategy lever's order); then `ListCampaignAds` must list the ad under
the named ad group (`ErrGoogleAdNotInCampaign`). A REMOVED or Performance Max campaign, or a REMOVED ad
or ad group, is `ErrGoogleAdUnwritable`. A matching status is `ALREADY_IN_STATE` with nothing sent;
otherwise `beforeWrite` runs once and `UpdateAdStatus` sends one `adGroupAds:mutate`. The result says
whether the ad group is left with no active ad (`googleAdsGroupActiveAfter`: no other ad ENABLED, and
none a campaign resume would enable).

`ToggleStatus` ACTIVE honours the record: when the row's `userPausedAdGroupAdIds` is not empty
(`googleAdsHeldAds`), `googleAdsHoldTargets` reads the campaign's ads after the account check and
before any mutate. A held ad ENABLED on Google is `ErrGoogleHeldAdActive`, every recorded ad held is
`ErrGoogleAllAdsHeld` (409); a held ad no longer listed or REMOVED is left alone. Held ads are dropped
from the cascade, and a group left with none is enabled alone (`AdGroupStatusTarget.NoAds`). On
Search the ads left must sit in an ad group with a keyword: with recorded keyword ids, no such group is
`ErrGoogleHeldAdsLeaveNoKeywords` (409), unless `GOOGLE_ADS_KEYWORD_ADD_ENABLED` is on and a live read
finds an ENABLED keyword in a group left with an ad (`googleAdsHeldKeywordsFallback`); the #930 live keyword read runs after the hold filter and reads
only the groups left with an ad (`googleAdsServableTargets`), so it refuses with
`ErrCampaignNotProvisioned`. PAUSE cascades to every ad as before. `googleads_ad_status_test.go` pins
each case.

## Google Ads per-ad-group pause/resume (`googleads_adgroup_status.go`, C17 #1111)

`GoogleAdsDispatcher.ToggleGoogleAdGroupStatus` implements `service.GoogleAdGroupStatusToggler` with the
per-ad lever's guards in its order (numeric id, `googleAdsCampaignCreatedHere`, `googleAdsAdClient`),
then reads the campaign's ads and `ListCampaignAdGroups`: the group must be listed under the campaign,
and a REMOVED group or campaign, or Performance Max, is `ErrGoogleAdUnwritable`. A RESUME first passes
`googleAdGroupResumeGate`, the campaign resume's gates for one group: `googleAdsActivationGate`, the
geo gate (live when `googleAdsActivationNeedsLiveGeo`), and on Search an ENABLED keyword in that
group (`ListAdGroupKeywords`); a refusal is `ErrGoogleAdGroupNotServable` with a reason
(`AdGroupRefusalReason`). One `UpdateAdGroupStatus`, then a re-read of the groups: a re-read that
fails or disagrees is unconfirmed. `googleAdsCampaignActiveAfter` says whether a pause leaves the
campaign with no active group. `ToggleStatus` ACTIVE also honours `userPausedAdGroupIds`
(`googleAdsHeldAdGroups`): `googleAdsHoldTargets` reads the groups, a held group ENABLED on Google is
`ErrGoogleHeldAdGroupActive`, every group held is `ErrGoogleAllAdGroupsHeld` (409). A held group
Google reports PAUSED stays PAUSED while its unheld ads are enabled beneath it
(`AdGroupStatusTarget.AdsOnly`), so resuming the group later serves them. `googleads_adgroup_status_test.go` pins each case.

## Google Ads ad group add (`googleads_adgroup_add.go`, C17 step 3 #1116)

`GoogleAdsDispatcher.AddGoogleSearchAdGroup` implements `service.GoogleAdGroupAdder`. Before any
create: the gate (`GOOGLE_ADS_AD_GROUP_ADD_ENABLED`); `googleads.PlanSearchAdGroupAddition` (the
create's name, bid, keyword and ad rules, no copy padding) as `ErrGoogleAdGroupAddRejected`;
provenance, `googleAdsCampaignCreatedHere`, a row with an `adGroups` list (a legacy scalar-only row
would hide its first group from every reader's fallback), no recorded group carrying demographic
criteria (`googleAdsRecordedGroupsCarryDemographics`: the create copies income and parental
exclusions onto every group, which an added one would not inherit) and the creating customer. A
`cpc_bid` needs a Manual CPC campaign. Then reads:
`GetCampaignSettings` (absent or REMOVED is `ErrPlatformCampaignAbsent`, not SEARCH is
`ErrGoogleAdGroupAddUnwritable`), `ListCampaignAdGroups` (a non-REMOVED group with the same
`textfold.Key` name, or 20 non-REMOVED groups, refuses) and `ListCampaignSearchAdFinalURLs` (exactly
one URL, which the new ads copy). `AddSearchAdGroup` is sent once; a definite refusal of the group is
`ErrGoogleAdGroupAddRejected`, anything else returns the confirmed group (its `AdGroupResult` as
JSON in `Group`) beside an `Unconfirmed()` error. A refusal carries `AdGroupAddRefusalReason`.
`googleads_adgroup_add_test.go` pins each case, and that a campaign resume leaves the recorded group
PAUSED.

## LinkedIn creative add (`linkedin_creative_add.go`, cs#1035)

`LinkedInDispatcher.AddLinkedInCreative` implements `service.LinkedInCreativeAdder`. Before any
write: an adopted row is `ErrLinkedInCreativeAdopted`; the row's config snapshot must record a single
image / article create (`linkedInCreativeAddSnapshot`, a video one when its variants were videos;
any other format is `ErrLinkedInCreativeAddUnfit`); a lead gen create's form and button come back
through `linkedinLeadGen` with the new variant; `checkLinkedInVideoVariants`, the brief's
registration URL and `linkedin.ValidateCreativeAdd` refuse the request (`ErrLinkedInCreativeAddInvalid`);
`resolveLinkedInImages` loads a stored asset; provenance and the connection's org (the dark post's
author, so a fresh client with the org, not the cached lever one); `GetCampaignSettings` must pass
`linkedin.CheckCreativeAddFit`; a replaced creative is read with LC1's rules; the creatives are
counted for the variant number. A `thumbnail_asset_id` (#1059) goes onto the variant's
`ThumbnailAssetID`, so `checkLinkedInVideoVariants` gates it and `resolveLinkedInImages` resolves it
with the video into `CreativeAddInput.VideoThumbnails`. Then `AddCreative`, and with `activate` one
`SetCreativeIntendedStatus(ACTIVE)`; a failure after the first write is a
`model.LinkedInCreativeAddWriteError` (`NewLinkedInCreativeAddWriteError`, its cause unexported). A
lead gen or video campaign whose feature gate is off now is `ErrLinkedInCreativeAddUnfit` (409): the
campaign's record needs it, the request cannot omit it. The add's client caps the media waits
(`linkedInAddImageWait`, `linkedInAddVideoWait`) so the writes fit `creativeAddCallTimeout`.

## LinkedIn campaign archive (`linkedin_campaign_archive.go`, cs#1040)

`LinkedInDispatcher.ArchiveLinkedInCampaign` implements `service.LinkedInCampaignArchiver`. Before
the write: the stored id; an adopted row is `ErrLinkedInArchiveUnwritable`; provenance; then
`GetCampaignSettings` must report the connection's account, and `linkedin.DecideArchive` decides:
ACTIVE is `ErrLinkedInArchiveActive`, terminal or no status `ErrLinkedInArchiveUnwritable`, ARCHIVED
already is ALREADY_IN_STATE with nothing sent. Only then is the service's `beforeWrite` called (it
records the archive on the row; its error sends nothing). `ArchiveCampaign` sends the one write: nil is APPLIED,
unconfirmed an `unconfirmedToggleError`, a 400/422 `ErrLinkedInArchiveRefused`. `ToggleStatus`
on a row recording `linkedInArchivedAt` reads the campaign first, since any status write on an
ARCHIVED campaign un-archives it: ACTIVATE is refused unless LinkedIn reports a status other than
ARCHIVED (`ErrLinkedInArchivedActivate`, 409; a failed read changes nothing), and PAUSE on an
ARCHIVED campaign sends nothing.
