# Campaign Service — API & Platform Catalog

Reference catalog of all campaign endpoints, platform account attributes, and data structures for the Go service.

## API Design Rules

These rules apply to every endpoint below and reflect platform idioms ([entity-design.md](https://github.com/linuxfoundation/lfx-v2-helm/blob/main/docs/entity-design.md)) rather than the shape of the existing Express BFF:

1. **Everything is nested under a project.** No new top-level FGA types were introduced for this service — only new *relations against `project`*. Per [entity-design.md](https://github.com/linuxfoundation/lfx-v2-helm/blob/main/docs/entity-design.md), a resource may only be a root API path if it is a top-level FGA type. Consequently **every** campaign resource is nested under `/projects/{projectId}/…`. Briefs and campaigns are subordinate to a project (campaigns are further subordinate to a brief).
2. **Every endpoint declares its gating FGA relation.** The service defines no new object types; it relies on the marketing relations on `project` (defined in [`lfx-v2-helm/.../files/model.fga`](https://github.com/linuxfoundation/lfx-v2-helm/blob/main/charts/lfx-platform/files/model.fga#L36-L43)):
   - **`global_marketing_ops`** — the LF marketing team, written on every project. Gates the Google conversion-action, audience, user and shared negative keyword lists, the Reddit, Meta and X custom-audience lists, the Microsoft remarketing lists and conversion goals, the Meta Instant Form list, the Meta pixel list (#834), the Meta Instagram account list (#1130), the Meta custom conversion list (#1138), the Meta Page list (#1148), the Meta Publisher Block List list (#835), the Meta ad account's spending limit (#1036), the LinkedIn ad-segment and conversion-rule pickers, the Reddit retargeting audience create (#947), the LinkedIn Lead Gen Form (#1067) and conversion rule (#1073) creates, and the Meta Instant Form create (#1149) on its own.
   - **`campaign_manager`** = `executive_director or global_marketing_ops` — manages campaigns/briefs/connections for a project. Does *not* cascade from parent; scoped to the project it is granted on.

   **Every endpoint in this service is gated on `campaign_manager`** — both reads and writes — **except twenty-six**: `GET /projects/{projectId}/google-ads/conversion-actions`, `GET /projects/{projectId}/google-ads/audiences`, `GET /projects/{projectId}/google-ads/user-lists` and `GET /projects/{projectId}/google-ads/shared-negative-keyword-lists` (#714) list every foundation's conversion actions, audiences, user lists and shared negative keyword lists on the shared Google Ads customer, `GET /projects/{projectId}/reddit-ads/custom-audiences` lists every foundation's custom audiences on the shared Reddit ad account (#549), `GET /projects/{projectId}/reddit-ads/pixels` lists every foundation's conversion pixels on the same account (#549 gap 10), `GET /projects/{projectId}/linkedin-ads/adoptable-campaigns` lists every foundation's campaigns in an ad account the LF system LinkedIn connection addresses (#581), `GET /projects/{projectId}/twitter-ads/custom-audiences` lists every foundation's custom audiences on the shared X ad account (#564), `GET /projects/{projectId}/microsoft-ads/remarketing-lists` and `GET /projects/{projectId}/microsoft-ads/conversion-goals` list every foundation's remarketing lists and conversion goals on the shared Microsoft Advertising account (#563), `GET /projects/{projectId}/linkedin-ads/audiences` and `GET /projects/{projectId}/linkedin-ads/conversions` list the ad segments and conversion rules on the LinkedIn ad account a create uses, which is the LF system account for every project without its own connection (#552), `GET /projects/{projectId}/linkedin-ads/lead-forms` lists the Lead Gen Forms on that same account (#664), `GET /projects/{projectId}/linkedin-ads/campaign-groups` lists the campaign groups on that same account (#1066), `GET /projects/{projectId}/meta-ads/custom-audiences` lists every foundation's custom audiences on the shared Meta ad account (#550), `GET /projects/{projectId}/meta-ads/lead-forms` lists the Instant Forms of the Page on the Meta connection a create uses, the shared LF connection for every project without its own (#550), `GET /projects/{projectId}/meta-ads/pixels` lists every foundation's pixels on the shared Meta ad account (#834), `GET /projects/{projectId}/meta-ads/instagram-accounts` lists every foundation's Instagram accounts on the shared Meta ad account (#1130), `GET /projects/{projectId}/meta-ads/custom-conversions` lists every foundation's custom conversions on the shared Meta ad account (#1138), `GET /projects/{projectId}/meta-ads/pages` lists every foundation's Pages on the shared Meta ad account (#1148), `GET /projects/{projectId}/meta-ads/publisher-block-lists` lists every foundation's Publisher Block Lists on the shared Meta ad account (#835), `GET /projects/{projectId}/meta-ads/spending-limit` reads the shared Meta ad account's spending limit and spend, every foundation's campaigns included (#1036), `POST /projects/{projectId}/reddit-ads/retargeting-audiences` creates a custom audience on the shared Reddit ad account (#947), `POST /projects/{projectId}/linkedin-ads/lead-form-drafts` builds a Lead Gen Form on the LinkedIn account a create uses (#1067), `POST /projects/{projectId}/linkedin-ads/conversion-rules` creates a conversion rule on that same account (#1073), `POST /projects/{projectId}/meta-ads/lead-form-creations` builds an Instant Form on the Page a Meta create uses (#1149; these four writes are the gateway's `marketing-ops-write-api` rule), and `campaign_manager` also includes the project's `executive_director`, a foundation-scoped role. Those routes are gated on `global_marketing_ops` of the project instead: the LF marketing team, granted on every project (#486). There is no read-only view of campaigns: the Campaigns page is only ever accessed by campaign managers, who both read and write. The `marketing_auditor` relation applies to the separate **Marketing Insights** analytics dashboard (Snowflake-backed), which is not served by this service, so it does **not** appear in any ruleset here.
3. **Reads/lists/history come from the Query Service (briefs and campaigns).** Briefs and campaigns are indexed into the Query Service; consumers (UI, MCP) fetch their **lists** and **revision/audit history** from it, which maintains revision history on each (re)index. This service therefore exposes **no dedicated list endpoints and no bespoke audit endpoints** for them — only the canonical item CRUD needed to mutate state. `GET` on a single item is retained for ETag retrieval prior to a conditional update. **Connections are the exception: they are not indexed** (singleton per project, no listing/inventory consumer — see rule note below and [architecture.md](architecture.md) D5), so a connection is read directly via `GET /projects/{projectId}/connection-{provider}`.

   *Note on `GET /briefs?event_slug=`:* this is a **keyed item read, not a list**, so it does not breach the no-list-endpoint rule. `uq_campaign_briefs_project_event_delivery_stage` is a UNIQUE index on `(project_id, event_slug, delivery_type, stage) WHERE status <> 'archived'`, and the endpoint takes all four parts of that key (`delivery_type` and `stage` default to `paid-marketing` and `""`, the pre-000030 identity), so the lookup can match **at most one** brief — the same one-item-plus-ETag shape as `GET /briefs/{id}`, which this rule explicitly retains for conditional updates. It exists because the event slug, not the brief id, is what a caller holds when re-visiting an event page: the UI derives the slug from the pasted URL and must answer "have I already generated a brief for this event, on this surface, for this send?" before generating a new one. Since 000030 an event carries a paid brief AND an email series at once, so the slug alone no longer names one brief — which is why the delivery type and stage are part of the query rather than filters over a result set. It returns no collection, no pagination, and no filtering.
4. **Create and replace are separate; replace requires `If-Match`.** There is no "create-or-update" endpoint. A `PUT` (replace) requires an `If-Match: "<version>"` header carrying the current ETag; the caller must have fetched the current version first. Mismatches return `412 Precondition Failed`; a missing header returns `428 Precondition Required`. (Optimistic-locking pattern per [committee-service / 2026-05-CloudNativePG](https://github.com/linuxfoundation/lfx-architecture-scratch/tree/main/2026-05-CloudNativePG).)
5. **No bulk mutation endpoints.** Bulk status/budget changes are omitted: HTTP cannot cleanly express partial success/failure across a set, and a single bulk call cuts across per-target permission boundaries. Each mutation is scoped to one permission-evaluated target.
6. **A refused bearer token is `401`, and the `400`s below are never about authentication.** Every endpoint in this service carries `Authorization: Bearer <jwt>`, and the token is verified in-process against Heimdall's JWKS (signature, issuer, audience, expiry, non-empty principal) in addition to the gateway's own check — see [architecture.md](architecture.md) and `internal/infrastructure/auth`. A token that is absent, expired, wrongly signed, or accepted without naming a principal answers **`401 Unauthorized`** with a **`WWW-Authenticate: Bearer`** challenge (RFC 9110 §15.5.2). This is a per-endpoint contract, not a gateway convention: every method declares `Unauthorized`, because Goa builds each method's error encoder from its declared list and an undeclared error is encoded as a `500`.

   The split from `400` is what a client acts on. `401` says the request was well-formed and the **credential** must be replaced — refresh the token and retry the identical request. `400` says the **request** was wrong (a payload that failed validation, a `project_id` that is a UUID where the create routes require a canonical slug, a malformed campaign id) and retrying it unchanged will fail again. Every `400` documented in the tables below is of the second kind. Note also what `401` is *not*: authorization. The `campaign_manager` relation is enforced at the gateway, so a caller with a valid token but no grant is refused there and never reaches this service — no endpoint here answers `403`.

   The rejection **message is deliberately opaque and identical for every reason** a token is refused; only the status distinguishes the credential from the payload. Naming which check failed tells an attacker what to fix next, so a client must branch on the status, never on the prose. Distinct from both: when the service cannot *perform* the check — no verifier wired, or Heimdall's JWKS unreachable — nothing was established about the token, so that answers **`503`** (retry when the dependency recovers), not `401`.

7. **A repeated JSON key is logged, and refused behind a flag (cs#850).** On the briefs, audiences and audience-builder routes, a body whose object declares a key twice is logged (route, key paths, user agent and whether the caller is a system account or a user; never values or the principal); with `STRICT_JSON_DUPLICATE_KEYS_ENABLED=true` it is a `decode_payload` `400` naming the first repeated key's path, before the service runs.

Resource pseudotypes declared into the global indexer namespace: `campaign_brief` and `campaign`. **Connections are not indexed** — they are singleton per project with no cross-project listing consumer, so they are read directly (not via the Query Service). See [architecture.md](architecture.md) for the full type-name and relation catalog.

### Brief Lifecycle (Planning Phase)

Briefs are subordinate to a project. AI generation runs HERE: `generate-email-copy` answers one-shot, and the eight **email-creation wizard** routes below drive a multi-turn session. The sentence that used to sit here said generation was still in the Express BFF and would migrate later — that stopped being true when the wizard landed, and a consumer reading it would look for these routes in the wrong service.

A brief is the funnel unit: it carries the **program** (`program_type` = events / education / membership) that sets the funnel context, and one brief drives many channel campaigns (see next section), each a row under the brief with the same `brief_id`. It is shared across the **paid** platforms, not across delivery surfaces: since migration `000030`, `delivery_type` and `stage` are part of a brief's identity, so an event carries a paid brief plus one brief per email send in its series. Program is a field on the brief, not a separate resource.

**Platform selection lives on the campaign, not the brief — within one channel.** A brief may carry a *suggested* default set of platforms (a planning hint used to pre-populate the campaign form), but the binding choice of which platforms to launch on — and each platform's configuration — is made at campaign-creation time. The generation strategy is driven by `program_type`, not by which platform a brief was drafted against, so an approved brief can be launched on any subset of the platforms **belonging to its own channel**.

**`survey` is a third delivery surface, not a seventh email stage** (migration `000052`). Its brief is authored from a pasted source document and a promoted URL rather than from a scraped event page, and its stages name the asset and the send (`Survey Promo`, `Survey Reminder`, `Survey Closing`, `Report Promo`; migrations `000052` and `000053`) rather than a point on an event's lifecycle. Each surface owns its own stage vocabulary: the published `stage` enum spans both, and the delivery/stage *pair* rule — enforced at the HTTP edge by `briefIdentityPairProblem` and in the column by `campaign_briefs_delivery_stage_pair_valid` — is what refuses a cross-surface pair such as `(email, Survey Promo)`.

**`newsletter` is the fourth delivery surface** (migration `000060`): one issue of a brand's recurring HubSpot newsletter. Its brief is authored from the operator's notes (`event_details.sourceText`) with the brand (`event_details.newsletterBrand`) and the previous issues chosen as references (`event_details.referenceEmailIds`), and it has exactly one stage, `Newsletter`. The same pair rule applies: `(newsletter, Newsletter)` is the only valid pair for the surface, and `Newsletter` is refused on every other one. A newsletter issue is staged through `create-campaigns` on HubSpot, never through the email wizard.

The CHANNEL itself is not a free choice. Since migration `000030` a brief's `delivery_type` is part of its identity, and `create-campaigns` and `adopt-campaign` both reject a platform whose channel differs from it with a `400`: an email brief cannot launch paid ads, and a paid brief cannot stage a HubSpot send. The two carry different content — RSA headlines and a keyword list on one side, a subject and preheader on the other — so a cross-channel dispatch would send a payload the platform has no field for and record it against a brief that never meant it.

| Method | Path | FGA relation | Type | Description |
|--------|------|--------------|------|-------------|
| POST | `/projects/{projectId}/fetch-event-url` | `campaign_manager` | JSON | Fetch an event page and return the metadata extracted from it, for pre-filling a brief form. **Creates and persists nothing** — the caller reviews the result and submits it through `POST /briefs`. `POST` rather than `GET` because the URL is a request *body* parameter: as a query parameter it would be written verbatim into access logs, proxy logs and browser history at every hop. Answers `400` for a URL that is malformed, resolves to an address this service will not connect to, or yields no event name (see the SSRF notes in `docs/knowledge/code/internal-platform-eventurl.md`), and `503` when the origin does not answer. The result names the extraction strategy in `extracted_from` (`jsonld`, `opengraph` or `fallback`) — the whole record comes from exactly one of them. |
| POST | `/projects/{projectId}/briefs` | `campaign_manager` | JSON | Create a brief. `400` when `event_details.sourceText` (a survey brief's source document) is longer than 3000 characters, measured with whitespace runs collapsed: it is the survey's only factual basis, so it is refused rather than cut. |
| GET | `/projects/{projectId}/briefs/{brief_id}` | `campaign_manager` | JSON | Get a brief (full copy, keywords, targeting); returns ETag. |
| GET | `/projects/{projectId}/briefs?event_slug=&delivery_type=&stage=` | `campaign_manager` | JSON | Find the saved brief for one event slug **on one delivery surface, for one send**; returns ETag. `delivery_type` (`paid-marketing` \| `email` \| `survey` \| `newsletter`) and `stage` (`""` for paid, one of the six email stages for email, `Survey Promo` \| `Survey Reminder` \| `Survey Closing` \| `Report Promo` for survey, or `Newsletter` for newsletter) default to `paid-marketing` and `""` — the identity every brief written before `000030` carries, so a caller predating them addresses exactly the row it always did. All four together are the unique key, so the lookup matches at most one brief. `404` when that brief does not exist yet (the ordinary first-generation case) — note this now means *that send* has no brief, not that the event has none. The slug has no upper bound here, matching `BriefWriteInput` (the create/update payload) and the `TEXT` column, so any brief the create contract accepts is recallable; it must be non-empty, as on create. See the D5 note below. |
| PUT | `/projects/{projectId}/briefs/{brief_id}` | `campaign_manager` | JSON | Replace a brief (requires `If-Match`). The same `event_details.sourceText` 3000-character `400` as create. |
| POST | `/projects/{projectId}/briefs/{brief_id}/refresh` | `campaign_manager` | JSON | Re-run generation against latest event data, producing a new version. |
| POST | `/projects/{projectId}/briefs/{brief_id}/approve` | `campaign_manager` | JSON | Approve a brief for campaign creation (requires `If-Match`; approval is version-gated so a brief replaced since it was fetched cannot be approved on stale content). |
| POST | `/projects/{projectId}/briefs/{brief_id}/email-copy` | `campaign_manager` | JSON | Generate AI-written email copy (`subject`, `preheader`, and ordered `sections`) for the brief. **The response carries `sections`, not flat `body`/`cta` fields** — each entry is a `rich_text` (inline HTML), `button` (label plus destination) or `divider`, in display order, so a consumer assembles the body from the rich-text entries and renders the button as its own element rather than expecting it inline. Returns immediately with generated text; does NOT persist to the brief. The AI model is optional — without it configured this endpoint returns 503. **Two size bounds, two different status codes**: event details over 2400 runes are a `400` (the caller can edit them; the count covers the event name, location, dates and the brief's `url`), while a composed prompt over 20400 is a `503` — that branch is unreachable by caller input, so it can only mean a service-owned stage template has outgrown its budget, and a 400 would tell the caller to fix a brief that is not the problem. Requires valid brief event details (event name). **The model is INSTRUCTED that every `href` in the generated body must be the brief's `url`** — or a `registrationUrl` inside `event_details` when the top-level column is empty — and that with no usable URL the call to action be PLAIN TEXT with no link, rather than the `href="#"` placeholder the model invented when it was given no destination at all. The URL is supplied only to stages whose call to action is a registration ask; **CFP Launch, Post-Event and Final Countdown WITHHOLD it** (they render "Submit Your Proposal", "Share Feedback" and "See You There"), because the brief carries one `url` column and no CFP-form or survey field, so there is no correct destination to give them — those stages get the plain-text call to action instead of a button pointing at the wrong page. That is a prompt instruction, NOT an enforced guarantee: the response is validated for JSON shape and body length only, so a model that ignores it can still return an invented address or `href="#"` under a `200`, and a caller needing certainty must check the returned body itself. What IS enforced is the value that reaches the prompt: a candidate that is not an absolute `http(s)` URL counts as none, as do embedded credentials, a missing host, a malformed query escape, and anything over 2400 runes. The accepted value is NORMALISED rather than copied byte-for-byte — delimiters in the path, query and fragment are percent-encoded so it is safe inside an `href`, and the query is re-encoded (which SORTS its parameters) — so the URL in the prompt can differ from the stored column in escaping and parameter order while addressing the same destination. This is part of the stage-aware prompt only, so an absent `stage` still returns copy written without a destination. **Optional `stage` QUERY parameter** selects the event-lifecycle template: `CFP Launch`, `Schedule Announcement`, `Registration Push`, `Discount Offer`, `Final Countdown`, `Post-Event`. **The prompt surface follows the brief's `delivery_type`, not this parameter**: a `newsletter` brief is always written with the `Newsletter` template (from the operator's notes, keeping only links the notes carry) even when `stage` is absent or names an event stage, and `Newsletter` sent for any other brief is an unrecognised stage for that surface and resolves to `Registration Push`. A newsletter brief's chosen reference issues (`event_details.referenceEmailIds`) are read only from the project's OWN HubSpot connection, and only when each is a sent issue of the brief's `newsletterBrand`; on the shared LF connection they are not read, and copy is written without them. It is a query parameter rather than a body field deliberately — declared in the body it made the BODY itself required (Goa emits `requestBody.required: true` and the decoder answers `MissingPayloadError` on EOF), so every existing body-less POST began failing with a 400. **Matching is case-sensitive and there is no enum**: an UNRECOGNISED value resolves to `Registration Push` rather than erroring, per LFXV2-1940, so a misspelling returns registration copy under a `200` rather than telling the caller. An ABSENT (or blank) stage is a distinct case: it returns the exact prompt this endpoint emitted before stages existed, byte for byte, so an existing caller that never sends `stage` sees no change **in the prompt**. The RESPONSE shape did change for every caller (`sections` replaced the flat `body`/`cta` pair), and the legacy repackaging is applied only on this no-stage path — a stage-aware request whose model output regresses to the flat shape is refused rather than silently converted. The response does not report which stage was used, so a caller that needs certainty must send an exact value from the list above. **Optional `variant` QUERY parameter** requests a differently-styled draft of the same stage's copy: the only recognised value is `urgency-fomo`, which adds an urgency/FOMO-forward structure (deadline framing, social proof, a secondary CTA) to the stage-aware prompt — genuine urgency only, never an invented deadline, capacity number, attendee count or price. It follows the same lenient shape as `stage`: any other value, or absence, produces the normal stage-based copy under a `200` rather than an error, and it is consulted only on the stage-aware path, so an absent `stage` still returns the LFXV2-1940-frozen legacy prompt unaffected by `variant`. The schema has no image or card section type, so speaker photos, logos and highlight cards the variant prompt asks for are approximated as text/emoji structure inside `rich_text`, not literal images. **Optional `segment` QUERY parameter** narrows which content blocks the stage-aware prompt asks the model to keep or drop for a named audience, without changing the underlying facts, stage or variant framing: `developer` (keep session/track detail, drop sponsorship framing), `business-decision-maker` (keep ROI/sponsorship framing, drop session-level detail), `alumni` (lead with what's new since a past edition) or `prospect` (lead with what the event is, assuming no prior familiarity). Same lenient shape as `stage` and `variant`: any other value, or absence, produces the normal stage-based copy under a `200` rather than an error, it is consulted only on the stage-aware path, and it composes ADDITIVELY alongside `variant` — both may be set together, either alone, or neither. A brief whose `event_details.sourceText` is longer than 3000 characters is refused with a `400` naming the field and the limit, here and at the wizard's generate step, rather than cut. |
| POST | `/projects/{projectId}/briefs/{brief_id}/wizard/plan-start` | `campaign_manager` | JSON | Opens a wizard SESSION over the brief and returns its `session_id` plus a `progress_token`. Every later turn needs what the earlier ones decided, and sessions are a TABLE rather than process memory because this service runs multiple replicas with no session affinity — the pod answering `generate-content` is routinely not the one that answered `plan`. **A `newsletter` brief is refused with `400` here and on every wizard route that loads the session's brief**: the wizard's clone step replaces one rich-text block and applies the events UTM tagging, which would leave the previous issue's content in the draft, so a newsletter issue is staged through `create-campaigns` instead. |
| POST | `/projects/{projectId}/briefs/{brief_id}/wizard/plan` | `campaign_manager` | JSON | Decides the approach: picks a past email to clone when one matches (`mode: reference`) or writes from the stage guide (`mode: stage`). Answers 200 with a warning rather than an error on a thin brief — a brief with no event name yields thin copy, and saying so beats refusing. |
| POST | `/projects/{projectId}/briefs/{brief_id}/wizard/generate-content` | `campaign_manager` | JSON | The AI turn. **503 when no model is configured** (`AI_PROXY_URL` + `AI_API_KEY`), which is a deployment fact, not a caller error. |
| POST | `/projects/{projectId}/briefs/{brief_id}/wizard/update-sections` | `campaign_manager` | JSON | Replaces the content blocks and re-renders. Button hrefs and image sources go through `httpURL`, so a `javascript:` URL supplied by a model or a scraped page cannot reach an anchor. |
| POST | `/projects/{projectId}/briefs/{brief_id}/wizard/clone` | `campaign_manager` | JSON | **Creates a real HubSpot draft and is NOT idempotent.** 409 when the plan chose no source email. |
| POST | `/projects/{projectId}/briefs/{brief_id}/wizard/set-send-list` | `campaign_manager` | JSON | Sets the draft's recipients. Acts ONLY on the draft this session created: a supplied `email_id` that does not match the session's is a 400, because HubSpot credentials resolve through the shared LF portal and authorization here is scoped to the brief. |
| POST | `/projects/{projectId}/briefs/{brief_id}/wizard/chat` | `campaign_manager` | JSON | One conversational turn about the email being built. Prose only — it cannot edit the draft, and says which wizard step applies a change. Oldest history is dropped to stay inside the composed prompt budget. |
| GET | `/projects/{projectId}/briefs/{brief_id}/email-config` | `campaign_manager` | JSON | The brief's **email configuration** (natural-language email, Phase B): sender, copy, audience, mandatory and extra suppressions, footer, recorded schedule and template (the sender, copy, footer and template with their provenance), plus open questions, warnings and summary lines. 404 until one is resolved. The project must be the slug. See `docs/knowledge/architecture/email-configuration.md`. |
| POST | `/projects/{projectId}/briefs/{brief_id}/email-config/resolve` | `campaign_manager` | JSON | Resolve the configuration from what the caller states, merged onto earlier statements; `clear` withdraws one by field path. An action, not a replace, so it takes no `If-Match` (API Design Rule 4 covers replaces). Fills in what the server can and returns `missing[]` questions with candidates. **The mandatory standard suppressions are server-set and have no input field.** Reads HubSpot, never writes it; always returns the row to `draft`. The project must be the slug. 409 when the project has no HubSpot connection of its own (the shared LF connection reaches other projects' emails) or a stage is in progress. |
| POST | `/projects/{projectId}/briefs/{brief_id}/email-config/validate` | `campaign_manager` | JSON | Every check staging needs, without writing HubSpot, plus a recipient count and advisory QA. `200` with `ok` and `blocking[]` for every configuration check (including the brief's details having changed since resolve); `409` when the project has no HubSpot connection of its own. A pass moves it to `validated`. The project must be the slug. |
| POST | `/projects/{projectId}/briefs/{brief_id}/email-config/approve` | `campaign_manager` | JSON | Approve the validated configuration at exactly `config_version`; the approver is the caller's token. 409 when not validated, the version moved, the brief is not approved, or the brief's details changed since resolve. The project must be the slug. |
| POST | `/projects/{projectId}/briefs/{brief_id}/email-config/stage` | `campaign_manager` | JSON | **Creates a real HubSpot DRAFT and is not idempotent**: records the audience through attach-existing (which may create the standing suppression and registrants lists), then starts a `create-campaigns` job with the sender, copy, footer and lists. Never sends or schedules. `202` with the job id; 409 unless approved at `config_version` (an approval of the immediately preceding version), when the brief is not approved or its details changed since resolve, the project has no HubSpot connection of its own, the project's HubSpot portal or the standard suppression lists changed since validate, the project's standing suppression list now covers a send list, or for a second stage of one approval. The project must be the slug. |
| GET | `/projects/{projectId}/briefs/{brief_id}/wizard/session/{session_id}` | `campaign_manager` | JSON | Reads a session back, so a reload can resume a run. |
| GET | `/projects/{projectId}/briefs/{brief_id}/wizard/progress/{token}` | `campaign_manager` | **SSE** | Progress frames for a run. The ONE route here that is not a Goa method — Goa v3 has no SSE encoding — so it is mounted by hand in `cmd/campaign-service/server.go` after the generated routes, on a path no generated route claims. |
| POST | `/projects/{projectId}/briefs/{brief_id}/creative-assets` | `campaign_manager` | JSON | Upload an image (or, since #586, an MP4 video) asset for a brief so an ad creative can reference it by id. A `content_type` of `video/mp4` is checked structurally rather than decoded — an `ftyp` box with an MP4 major brand first (QuickTime and HEIF/AVIF are refused), top-level boxes that tile the file exactly (a truncated upload fails), and `moov` and `mdat` present — and stored with no `width`/`height`; the same 30 MiB ceiling and per-brief quota apply, and `400` covers an MP4 that fails those checks or a declared type that disagrees with the bytes. Only an X campaign (`twitterConfig.videoAssetId`, #564, see TwitterConfig: the authored tweet's video or the website card's media) or a LinkedIn video variant (`linkedInConfig.variants[].videoAssetId`, #586, see LinkedInConfig variant videos) or a Reddit video post (`redditConfig.videoAssetId`, #549, behind `REDDIT_VIDEO_ENABLED`, see RedditConfig `videoAssetId`) consumes a video; every image slot refuses one at dispatch. A `content_type` of `application/x-subrip` (#1068) is an SRT caption file, checked structurally (UTF-8, at most 1,000,000 bytes, cues of index, forward timing and text) and consumed only as a LinkedIn video's `captionsAssetId`. A `content_type` of `application/pdf` (#665) is, like an MP4, checked structurally — a `%PDF-` header with a 1.x or 2.x version, and the file must END with its last `%%EOF` marker, within the last 1024 bytes and followed only by whitespace (a truncated upload, including an incremental update cut off after an earlier revision's marker, fails) — and stored with no `width`/`height`; only a LinkedIn document ad (`linkedInConfig.documentAssetId`, see LinkedInConfig document ads) consumes a PDF, every image and video slot refuses one at dispatch, and a signed asset URL never serves one. Synchronous: the image is validated and stored in Postgres (`bytea`), returning a `CreativeAsset` (`id`, verified `mime_type`, `byte_size`, SHA-256 `checksum`). An optional `role` (`logo` | `image`, #716) says what the asset is for, so the asset plan keeps a logo in logo slots and an image out of them; absent is unset (placed by shape in ad-image slots, never in a logo slot, #772) and is returned as an absent `role`, any other value is `400`. A re-upload of the same bytes FILLS an unset role and never changes a set one (stored in `creative_assets.role`, migration `000063`); there is no endpoint that edits a role. The bytes are base64-encoded in the JSON body, so a request body is roughly 4/3 the image size. The field is declared a **`String`**, not a Goa `Bytes` attribute, so the published schema says `type: string` rather than `format: binary` (which in OAS3 means raw octets and would describe a wire this endpoint does not accept); the service decodes it at the boundary and answers **`400`** for malformed base64. The published `maxLength` on that field is the **encoded** ceiling (41,943,040 base64 characters = 30 MiB decoded), because OpenAPI `maxLength` counts characters of the JSON string rather than decoded bytes; the 30 MiB decoded ceiling itself is enforced in the handler and answers `400` (and is carried as a `byte_size` table CHECK by migration `000029`, for writers that never reach the handler). Bodies above `constants.MaxRequestBodyBytes` (42 MiB) are refused with `413`, by one of two arms depending on whether the size is DECLARED. A request whose `Content-Length` exceeds the cap is refused before any of the body is read. A chunked/undeclared body cannot be measured up front, so it is wrapped in `http.MaxBytesReader` and the overflow is only discovered by reading up to the cap; the decoder then fails with a generic `400` about malformed JSON, which the middleware replaces with the `413`. Both answer `413` and neither buffers more than the cap, but only the declared arm avoids reading the body at all. **Declare `Content-Length`.** Admission prices an upload from its declared size, and a chunked/undeclared body is charged the whole upload budget, so undeclared uploads run one at a time and a concurrent one is shed with `503`. goa's stock request encoder sends this body chunked; a Go caller of the generated client should pass `pkg/uploadclient.RequestEncoder` as the client encoder (#183). Re-uploading identical bytes to the same brief returns the existing asset (idempotent on `(brief_id, checksum)`), and the STATUS distinguishes the two outcomes: **`201`** when this request stored the asset, **`200`** when an identical upload already existed and the stored row was returned, unchanged except that an unset `role` is filled from this request (#716). The body is the same `CreativeAsset` either way — it also carries `created` (`"true"`/`"false"`), the field the status is derived from. An unconditional `201` would tell a retrying client it had created a resource when nothing was created. Touches **no ad platform** — the account-scoped Meta `image_hash` is resolved later, at campaign dispatch. An X campaign can also reference the asset (`twitterConfig.imageAssetId`) as the image of its authored tweet, or an MP4 (`twitterConfig.videoAssetId`) as its video; the X media key is likewise resolved at dispatch, and X accepts images up to 5 MiB. Meta and Microsoft Advertising consume stored assets: a Microsoft campaign names one by `microsoftConfig.imageAssetId`, and at dispatch it is uploaded to the ad account's media library (an account-scoped `MediaId`) and attached as a campaign image ad extension — see MicrosoftConfig below for Microsoft's tighter limits (76,800 bytes, 40x20 to 2592x2048). LinkedIn consumes them too: a `linkedInConfig` variant names one by `imageAssetId`, and at dispatch it is uploaded once through LinkedIn's Images API and used as that dark post's thumbnail — see LinkedInConfig variant images below (at most 5,000,000 bytes; per-orientation pixel bounds). `400` for an empty body, a `bytes` value that is not valid base64, bytes that are not a decodable image, a format outside the PNG/JPEG allow-list, a declared `content_type` that disagrees with the sniffed bytes, an image whose decoded pixel buffer would exceed 80 MiB or whose sides exceed 10,000 (the decompression-bomb gate, priced from the header's colour model before any decode, so a 16-bit PNG is charged the 8-bytes-per-pixel it really costs), or image data that is truncated or corrupt (proven by a full decode, so a header-only PNG cannot be stored); `413` if the request body exceeds the cap — including when the DECLARED `Content-Length` already exceeds it, which is refused before any admission permit is sought so a plainly-oversized request is never answered with a retryable `503` it can never retry past; `503` in three distinct cases: while the database is still binding (cold start) **or, in the supported no-database mode, permanently** — the repository is never bound there, so that arm is NOT a transient state a client can retry past and its wording is deliberately availability-neutral rather than promising recovery; when `UploadAdmission` cannot get wire-memory capacity within 250 ms; and when `DecodeReserver` cannot get decoded-pixel capacity within the same window. Only the last two are transient — they are CAPACITY, not failure — the request was refused without being attempted, so retrying after a short backoff is the correct client behaviour, and none of the three should be diagnosed as a database problem. Only the `UploadAdmission` case carries a `Retry-After` header: it is written by the middleware, which sits outside the mux and controls its own response. The cold-start and `DecodeReserver` cases are typed Goa errors whose generated encoder emits status and body only, so a client must not condition its retry on the header being present. A Reddit campaign can reference the same asset by id (`redditConfig.imageAssetId`, LFXV2-2665); Reddit fetches it from the signed creative-asset URL below. |
| GET | `/projects/{projectId}/briefs/{brief_id}/creative-assets/plan[?platforms=google-ads]` | `campaign_manager` | JSON | The asset plan (`get-asset-plan`): matches the brief's stored assets against the image slots each platform publishes (Google Ads only today) and returns `assignments`, `gaps`, `unclassified` and `unused`. A pure read: it stores and attaches nothing, and an unchanged library gives an identical plan. Eligibility is the slot's ratio within tolerance, pixel floor and byte cap; ranking is closest ratio, then larger, then earlier upload; an asset may fill slots on several platforms but never twice in one slot. **Role (#716):** a `logo`-role asset is eligible ONLY for a logo slot (Performance Max `LOGO` and `LANDSCAPE_LOGO`, Demand Gen `logoImages`, Display `logoImages` and `squareLogoImages`, Search `businessLogoImages`), an `image`-role asset is NEVER eligible for one, and an asset with no role is placed by shape in ad-image slots but NEVER fills a logo slot (#772): only a `logo`-role asset covers one. An asset its role keeps out of every slot is listed under `unused`. `404` for an archived or foreign brief. |
| GET, HEAD | `/_campaigns/creative-assets/{projectId}/{briefId}/{assetId}?exp=…[&kind=video]&sig=…` | **none — anonymous by design** (Heimdall rule `signed-creative-asset:get`) | raw image | **Not an API-client endpoint and not in the OpenAPI documents (LFXV2-2665).** Serves the bytes of ONE stored creative asset to Reddit, which accepts a promoted-post image only as a public URL it fetches. The URL is minted server-side by the Reddit client immediately before the promoted-post request that creates the post (never returned to a client) and is valid for `CREATIVE_ASSET_URL_TTL` (default 10 min, max 60). `sig` is HMAC-SHA256 over (project, brief, asset, exp); the signature is verified before any database access, then the asset is re-checked to still belong to that brief and project under an active brief. **Slot kind (#549):** a URL without `kind` is an IMAGE URL and serves only a stored `image/png` or `image/jpeg` (a stored video is the generic `404`); a `kind=video` URL — minted only for a Reddit video post's media — serves only a stored `video/mp4`. The kind is bound into the signature through a separate MAC label, so adding, removing or changing `kind` is the generic `404` before any database access. `200` carries only the verified stored type (`image/png`, `image/jpeg`, or `video/mp4` at a video URL), `Content-Length`, `X-Content-Type-Options: nosniff`, `Content-Disposition: inline`, `Cache-Control: no-store`. **Every rejection — feature off, malformed id or query, bad signature, expired, missing or foreign asset — is the same bodyless `404`.** `503` (bodyless) only after a signature verified, when the asset store is not yet bound or the shared asset-memory budget is exhausted. See `docs/knowledge/architecture/signed-creative-asset-urls.md`. |
| DELETE | `/projects/{projectId}/briefs/{brief_id}` | `campaign_manager` | JSON | Archive a brief (soft delete). |

> Listing briefs and viewing a brief's version history are served by the Query Service, not by dedicated endpoints here.

### Campaign Creation (Implementation Phase)

A campaign is subordinate to a brief. This is a **collection** under the brief (a brief may drive multiple campaigns across platforms). The `POST` body carries the **selected platforms** and their per-platform config (see `CampaignCreateRequest`). Creation is **asynchronous**: the upstream ad platforms take seconds-to-minutes to provision, so `POST` returns immediately with a `jobId` (a `JobCreateResponse`), and the caller polls `GET .../jobs/{jobId}` for a `JobPollResponse` until the job is terminal. One execution record is persisted per platform.

| Method | Path | FGA relation | Type | Description |
|--------|------|--------------|------|-------------|
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns` | `campaign_manager` | JSON | Create campaigns across the platforms selected in the body (async → `JobCreateResponse` with `jobId`). Persists one execution record per platform. Repeating the create is an idempotent **retry** — a platform whose latest campaign is complete returns that campaign. Set `new_version: true` to create **another** campaign alongside it instead — on **`microsoft-ads`, `google-ads`, `reddit-ads`, `meta-ads`, `linkedin-ads` and `twitter-ads`**; a request naming any other platform (`hubspot`) with `new_version` is refused with `400` before a job exists. On `google-ads` the slot is the dispatched channel, so another Search campaign is a Search slot version and Demand Gen, Performance Max, Video and Display keep their own slots (a platform with none gets its first; one whose latest campaign is still in flight or needs reconciliation gets the retry answer). The version is internal — returned as `slot_version` on the campaign — and is never a platform label or tag, except on a Google campaign named by `googleAdsConfig.campaignName` where GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED is on, whose identity label `lfx:<brief-id>:<channel>:<slot>` carries it (#786: that campaign's name has no suffix, so a second slot sent the same name is refused before any write and needs a different name); otherwise it appears only in the name of a second or later campaign (a `-<n>` suffix on Microsoft and Google, a `#<n>` token in the targeting segment on Reddit, Meta, LinkedIn and X). Two concurrent `new_version` requests that find the same complete campaign create one new campaign between them, not two. **`new_version` requires `expected_slot_versions`** — for every selected platform, the `slot_version` of the latest live campaign the caller saw **in the slot this request dispatches to** (from list-brief-campaigns or a previous job result), `0` for none — on `google-ads` that is the campaigns of the same `googleAdsConfig.channel` (Search = `variant` `default`, Demand Gen = `demand-gen`, …), not the platform's highest version, which would read as stale and return `reused: true` with nothing created — and a request without it is refused with `400`, as is `expected_slot_versions` without `new_version` or naming an unselected platform (this tightens the contract for `new_version` callers; self-serve did not send `new_version` when it landed). It is a compare-and-set: a platform gets another campaign only while its latest live campaign is still the one the caller saw; otherwise its latest campaign is returned with `reused: true` and nothing is created, so a double click, a reload, a second tab or a late replay creates exactly one campaign (one residual: if the campaign the first request created is deleted before a replay arrives, the replay's expectation matches again and it creates another). Optional **`funnel_stage`** (`top` / `mid` / `lower`) and **`tactic`** (`prospecting` / `retargeting` / `lookalike` / `keyword` / `competitor` / `content-promotion`; free text is refused) label every campaign the request CREATES — on **`microsoft-ads`, `google-ads`, `reddit-ads`, `meta-ads`, `linkedin-ads` and `twitter-ads`** (a request labelling any other platform, `hubspot`, is refused with `400`, because a label must be part of that platform's campaign name before it is stored there); they are written once, when the campaign is claimed, and an existing campaign returned by a retry or a stale `new_version` keeps the labels it was created with. On Microsoft Advertising a labelled campaign's upstream name carries the stage as its own segment (`LFX | Search Campaign | <project> | <event [year]> | ToFU | <brief id>[-<slot>] | <region>`, the year and region since #731). On Google Ads the budget and campaign names (and, on Search, the ad group name) carry the stage and the tactic, each its own segment (`LFX | Search Campaign | <project> | <event> | MoFU | retargeting | <brief id>[-<slot>]`; `content-promotion` is written `content-promo`, which keeps the data pipeline's ad-format parser from reading it as Motion), and a second campaign's `-<slot>` suffix is on those same names — Demand Gen, Display and Video ad groups keep their `<event> - <channel>` names, unique within their own campaign — so Google's duplicate-name refusals, its budget reuse and `adoptExisting` never bind it to the first; `utm_campaign` stays event-level on every slot. On Reddit and Meta the name keeps the data pipeline's exact 8 ` | ` segments: a labelled campaign carries its stage in the funnel segment (replacing the legacy `ToFU` on Reddit and `MoFU` on Meta) and its tactic in the targeting segment (`Events | <event> | <region> | <objective> | Intent retargeting | Social | <project> | MoFU`; `content-promotion` is written `content-promo` here too), and a second or later campaign appends `#<slot>` to that same targeting segment (`Intent retargeting #2`, or `Intent #2` unlabelled), so its name never equals the first's and never gains a segment (neither platform binds a campaign by name on create: Reddit never looks one up and Meta's lookup is off); a labelled or additional Meta campaign whose composed name exceeds 255 characters is refused before any Meta request (Reddit's 200-character limit already applies to every name). On LinkedIn and X the same rule holds for their 8-segment names — the stage replaces the legacy `MoFU` in the funnel segment, and the targeting segment is `Retargeting` for the retargeting tactic and `Prospecting <tactic>` for any other, with `#<slot>` appended (`Events | <event> | <region> | <objective> | Retargeting #2 | Static | <project> | MoFU`; `Events | <event [year]> | <region> | <objective> | Retargeting #2 | Promoted Post | <project> | MoFU`, the year and objective since #731). Since #587 the LinkedIn region segment is the first geo target's region (NA, EMEA, APAC, India, LATAM, or Global), as on Meta and Reddit, rather than the literal `LinkedIn` — read from its URN for the ten countries the service resolves itself and, since #720, from its `label` (the LinkedIn location name: a country, or a city or state whose name ends in the country, such as `Madrid, Community of Madrid, Spain`) for any other, so a Spain target is EMEA rather than Global; and both platforms name a retargeting campaign `Retargeting` rather than `Prospecting retargeting`. lf-dbt reads an 8-segment name by position and stores each segment as-is, so each must already be the vocabulary word. Since #726 Meta, Reddit and LinkedIn take the region from one country table (`internal/platform/nameregion`, the countries self-serve's briefs suggest), so a Spain, Portugal or Ireland target is EMEA on all three. Since #728 X does too: it names the first `geoTargets` country the table lists, and `Global` only when none is listed (before, X always wrote `Global`). Meta and Reddit name the first country the table lists (Reddit, with no country targeted, the first sub-country location's country), and `Global` only when none is listed; LinkedIn, as since #720, names its first target with a URN alone and is `Global` when the table does not know that one. The LinkedIn and, since #728, X regions come from the request's geo targets, so a retry that changes the first country's region composes a different name and is not reused by it, as a change of bidding objective already is. Since #731 Microsoft names carry the region too, as a new last segment, from the same table and with the same retry caveat (see *Microsoft and X names per edition*). A campaign created under the earlier names is still found on a retry: LinkedIn looks the earlier name up in an existing campaign group, X when the new name finds nothing, and either reuses that campaign under its earlier name. Campaigns are never renamed, so reports mix both shapes until the earlier campaigns end — and because both REUSE a campaign by that composed name on create (LinkedIn's lookup within the event's campaign group, X's on every create), a second campaign's distinct name is also what keeps it from being bound to the first, or, on LinkedIn, from having its creatives pushed onto the first; LinkedIn's and X's existing 255-character name limits apply to labelled and additional names too, before any request. An unlabelled first campaign keeps its exact legacy name on every platform except LinkedIn, whose Region segment changed for every new campaign in #587 (a LinkedIn campaign created before #587 is reused under its earlier name), X, whose Region segment is the first listed `geoTargets` country's region since #728 (an X campaign created under the earlier `Global` name is reused under it), and Microsoft and X, whose names carry the edition year and (Microsoft) the region or (X) the goal's objective since #731 (a campaign created under the pre-#731 name is reused under it). Each job platform result names its campaign row: `campaign_row_id`, `slot_version`, `variant`, `funnel_stage`, `tactic` and `reused`, and every campaign resource (and its index document) carries `variant`, `funnel_stage`, `tactic` and `created_at`. `409` with `reason=ab_test_unsupported_send_type` — **synchronous, before any job exists** — when a HubSpot email asks for an A/B test (`hubspotConfig.abTestEnabled`) but its source email (`hubspotConfig.sourceEmailId`) is set to send based on recipients' time zones, which HubSpot does not allow together. Nothing is created; choose a different source email or turn the A/B test off. The check reads the source email once and **fails open**: if HubSpot cannot be reached or does not report a type, the create proceeds as it did before the check existed. `400` — also **synchronous, before any job exists** — for a Reddit config that names a stored creative asset it cannot use, decided from the config alone (LFXV2-2665): `redditConfig.imageAssetId` together with `imageUrl` or `postUrl`, an `imageAssetId` that is not a UUID, or `imageAssetId` while signed creative-asset URLs are not configured ("stored creative assets are not enabled for Reddit; supply imageUrl"). Likewise `400` — synchronous — for a `redditConfig.videoAssetId` / `thumbnailAssetId` pair (#549) set while `REDDIT_VIDEO_ENABLED` is not `"true"`, one without the other, combined with `postUrl`, `imageUrl` or `imageAssetId`, a non-UUID or repeated id, a non-string value, two or more variants while `REDDIT_AD_PER_VARIANT_ENABLED` is on, or set while signed creative-asset URLs are not configured (see RedditConfig `videoAssetId`). A `twitterConfig.geoTargets`, `languages`, `keywords` or `interestIds` that breaks its rules, or is sent while `TWITTER_CREATE_TARGETING_ENABLED` is off, is also a synchronous `400` (#564; see TwitterConfig). `400` — synchronous — when `redditConfig.customAudienceIds` / `excludedCustomAudienceIds` is not an array of strings, holds a malformed, repeated or overlapping id or more than 100, or is set while `REDDIT_CUSTOM_AUDIENCES_ENABLED` is not `"true"` (#549). `400` — synchronous — also for a `redditConfig.subreddits` entry Reddit does not list as a community, or an `interests` entry that is not a Reddit interest id or exactly one interest name, while `REDDIT_TARGETING_RESOLUTION_ENABLED` is `"true"` (#549; the check reads Reddit, fails open when the read cannot run, and dispatch repeats it fail-closed). Likewise `400` — synchronous — for a `redditConfig.subCountryGeoTargets` that breaks its rules or is set while `REDDIT_SUBCOUNTRY_GEO_ENABLED` is not `"true"`, or that names an id Reddit's geolocation validation refuses (#549 gap 11; see RedditConfig). Likewise `400` — synchronous — when `twitterConfig.customAudienceIds` / `excludedCustomAudienceIds` is not an array of strings, holds an id that is not 1-32 letters or digits, a repeated or overlapping id, or more than 60 ids, when `geoTargets`, `languages`, `keywords`, `interestIds` and both lists together name more than 60 targeting criteria per create, or when either list is set while `TWITTER_CUSTOM_AUDIENCES_ENABLED` is not `"true"` (#564; see TwitterConfig). Likewise `400` — synchronous — for `microsoftConfig.audienceIds` / `excludedAudienceIds` / `audienceBidAdjustment` that break their rules (see MicrosoftConfig) or are set while `MICROSOFT_AUDIENCES_ENABLED` is not `"true"` (#563). Likewise for `microsoftConfig.excludedGeoTargets` / `proximityTargets` / `languages` that break their rules (see MicrosoftConfig) or are set while `MICROSOFT_CREATE_TARGETING_ENABLED` is not `"true"` (#563). Likewise for a `microsoftConfig.adGroups` that breaks its rules (see MicrosoftConfig), is sent alongside a single-group field, or is set while `MICROSOFT_AD_GROUPS_ENABLED` is not `"true"` (#563). `403` — **synchronous, before any job exists** — also when a reddit-ads create's `redditConfig`, a twitter-ads create's `twitterConfig` or a microsoft-ads create's `microsoftConfig` sets either custom audience (or remarketing) list, or the `audienceIds` / `excludedAudienceIds` of any `adGroups` entry, or a twitter-ads create sets a non-blank `twitterConfig.primaryWebEventTag` (#564 gap 5), without `global_marketing_ops` (the same single check as Google's below; each platform's fields named in its own sentence), and when `googleAdsConfig` sets any input that names an existing audience, user list, custom segment, shared negative keyword list or conversion action on the Google Ads account (any non-empty value or list, on any channel: `demandGenAudience`, any `demandGenAdGroups[].audience`, `audienceSegments` — Search's observation-only use included —, `customAudiences`, `customAffinities`, `excludedAudienceSegments`, `combinedAudiences`, the same five lists on any `displayAdGroups` entry, `audienceSegments` on any `adGroups` entry, `campaignAudienceSegments`, `performanceMaxAudienceSignal`, `sharedNegativeKeywordLists`, `conversionActions`, `demandGenDemographics.audienceSegments`, `demandGenDemographics.customAudiences`, the same two lists in any `demandGenAdGroups[].demographics` (#518); `demandGenDemographics` without either is not gated, since its Audience is new and names no existing account resource) and the caller does not hold `global_marketing_ops` on the project; the message names every gated field the request set, and one check covers them all. The same `403` (and `503`) applies to a `metaConfig.targeting` that sets `customAudiences` or `excludedCustomAudiences` (#550): custom audiences of the Meta ad account every foundation shares; age, gender and `advantageAudience` are not gated, and when both platforms set gated inputs one check covers them and the message names both. The route admits every `campaign_manager`, which includes foundation executive directors, and those resources belong to the Google Ads account, or the Meta ad account, that every foundation shares. `503` when that check cannot be made (project-service or fga-sync unreachable, or `NATS_URL` empty). A `microsoftConfig.negativeKeywords` list that breaks its rules, or is sent while `MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED` is off, is a synchronous `400` `invalid campaign config: microsoftConfig.negativeKeywords: …` (#563; see MicrosoftConfig below). The same check covers `linkedInConfig.conversions` (#552; see LinkedInConfig conversions) and `linkedInConfig.targeting`'s `audienceMatchingSegments` and `dynamicSegments` (#552, included or excluded; see LinkedInConfig targeting), and a request setting both Google and LinkedIn gated inputs is checked once and names both. A `linkedInConfig.variants[].videoAssetId` that is not a UUID, is combined with an image, is mixed with variants without one, or is sent while `LINKEDIN_ADS_VIDEO_ENABLED` is off is also a synchronous `400` (#586; see LinkedInConfig variant videos). A `linkedInConfig.dailyCapUsd` that breaks its rules is a synchronous `400` `invalid campaign config: linkedInConfig.dailyCapUsd: …` (#584; see LinkedInConfig daily cap). These, and the `bidding` refusals below, are the only synchronous refusals of a dispatch-time rule; every other dispatch failure, including an `imageAssetId` that does not exist for this brief, arrives later as the job's own result. **Bidding** (LFXV2-2665): each of `microsoftConfig`, `metaConfig`, `redditConfig`, `twitterConfig` and `linkedInConfig` takes an optional `bidding` object (`strategy` `automatic` — the default — or `manual` with `bidAmount`); an invalid one is a synchronous `400` `invalid campaign config: <configKey>.bidding: …` before any job exists; on LinkedIn the objective follows the strategy (automatic `WEBSITE_VISIT`/`MAX_CLICK`, manual `WEBSITE_CONVERSION`) unless `linkedInConfig.objective` is `conversions`, which with automatic bidding is `WEBSITE_CONVERSION`/`MAX_CONVERSION` and requires `linkedInConfig.conversions` (#582), or `traffic` with manual bidding, which is `WEBSITE_VISIT`/`CPC`/`NONE` behind `LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` (#675; an invalid `objective` is a synchronous `400` too, see LinkedInConfig objective); and `googleAdsConfig.bidding` is `400`. **DEFAULT CHANGES (omitting `bidding`)**: a Microsoft campaign created with no `bidding` and no `cpcBid` now gets `MaxClicks` instead of Microsoft's `EnhancedCpc` default, so `PATCH .../bid` answers `409` for it; a LinkedIn campaign created with no `bidding` is now `WEBSITE_VISIT` / `MAX_CLICK` / `costType` `CPM` named with the `Traffic` segment (it was `WEBSITE_CONVERSION`, `CPC`, no target — a campaign that did not deliver). **Manual-created campaigns are immediately eligible for the bid lever; eligibility follows the platform's CURRENT strategy** (an automatic campaign an operator switches to a manual per-click bid becomes eligible; the reverse becomes ineligible). See "Bidding" under Data Structures. |
| POST | `/projects/{projectId}/send-workflows` | `campaign_manager` | JSON | Create ONE HubSpot workflow that sends an already-staged SERIES, and return it **disabled** (`201`, `SendWorkflowResult`). Takes an optional `source_workflow_url` (the editor URL or bare id of the workflow to copy; it is only ever READ; omitted, the deployment's `SURVEY_SEQUENCE_WORKFLOW_ID` or its in-code default is used), a `name`, `brief_ids` in SEND ORDER (2-10, each already staged, none on the paid surface) and `send_dates` (`YYYY-MM-DD`, one per wait-until-date step, each after today (UTC) and after the one before; required whenever the source has dated steps, because its own dates belong to another campaign). The source's steps are walked from its start action through every branch (its sends, and separately its wait-until-date steps, must each fall in one order, so two on parallel branches are refused; it must also enrol by list membership and not refer to its own emails outside its send steps), and each send step is pointed at that brief's FULLY staged draft, in order; the drafts must have been staged in the audience's portal. The workflow ENROLLS the series' audience in place of the source's enrollment (every list the audience sends to) and adds the audience's suppression lists to the source's own; the result reports both (`enrollment_list_ids`, `suppression_list_ids`). The briefs must share ONE built HubSpot audience — same send lists, suppressions and portal — so a series is normally built by attaching the same lists to every brief. Before anything is created the audience's portal is checked against the credential and the project's standing standard suppression list is checked against the send lists, as staging does. 400 for a URL naming no workflow, a brief with no staged draft, a paid brief, a repeated brief, fewer than two briefs, or a malformed, past or out-of-order date; 409 when the source workflow's send-step or dated-step count does not match, when two of its sends sit on parallel branches, it loops or is otherwise unsupported, when a draft is not fully staged, is not recorded as carrying its own subject and body (`contentStaged`), or was staged in another portal, when the default workflow is missing from the project's portal, when a project on the shared LF HubSpot connection names a source other than the deployment's survey workflow, when the project has no usable HubSpot connection (a partial mapping would leave a send pointing at the SOURCE campaign's email), when the credential lacks the automation scope, when a brief has no built audience, when the briefs' audiences differ, when the audience was built in another portal, when a list is both sent to and suppressed (by the audience or by the source workflow), or when the standing list now covers a send list; 404 for an unknown brief; 500 when the create's answer could not be read (a workflow may exist); 503 when the audience store or HubSpot is unavailable. Enabling the workflow is left to the human who reviews the drafts. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/adopt` | `campaign_manager` | JSON | **Bind an ad campaign that already exists upstream** to this brief, without creating anything on the ad platform. Synchronous (no job): the platform is read for the campaign once — plus, on Reddit and X only, one read of the connection's own ad account after a campaign `404` (see below) — and on success the campaign row is written in the same request. `platform_campaign_id` is verified against the project's own connection before anything is persisted — a `404` means the platform PROVED there is no such campaign (an answer that could equally be an access, auth or account problem is never a `404`); a `503` means the campaign could not be **verified** and its existence is **unknown** — the platform may have been unreachable, or it may have answered with something untrustworthy (an unhonoured id filter, an undecodable row, an unrecognised status), which is why the message names verification rather than connectivity. `400` for a platform with no adoption support, an unapproved brief, an unknown platform, or a blank or malformed `platform_campaign_id` (**malformed IDs are validated before the connection state is checked, so a permanent input fault always returns `400` regardless of connection availability**); `409` when the brief already has a live campaign on that platform, when the campaign is of a type the platform's slot cannot hold (a non-Search Microsoft campaign), when the platform reports the campaign under a **different ad account** than the project's connection (Meta, whose node read is by id alone, and Reddit/X when their answer names its account — Google and Microsoft scope the read to the account, so a foreign campaign is simply absent there), when that upstream campaign is already bound to a **different** brief — **in any project**, because Google Ads is one shared upstream account across every foundation, so a project-scoped check would let two projects bind and then fight over one live campaign (enforced per provider by its own unique index over live rows: GLOBAL for Google Ads (000020), LinkedIn (000042) and Meta (000043), whose campaign ids are globally unique; keyed on the AD ACCOUNT too for Microsoft (000044), Reddit (000045) and X (000046), whose ids are account-scoped or not documented as global — so the same id under two different accounts binds twice, as two campaigns. A legacy row recording no account cannot block a binding, but adoption refuses an id such a row already holds); the message names the campaign but not the other project, which the caller may not be entitled to see — when the brief lost its approval during the platform read, when the project's connection is unusable, or when the project has **no connection of its own** — adoption is the one path that cannot fall back to the shared LF system account, because many projects share that one ad account and the caller names an arbitrary campaign inside it. Without `account_id` there is deliberately **no `500` for an unusable LF system connection** on this endpoint, unlike the metrics and toggle endpoints: adoption resolves the project's own scope only and never loads the LF row, so the answer for a project without its own connection is the same actionable `409` whatever state that row is in. An adopted campaign records **provenance only** — no ad group, ad or asset group ids — so the status-toggle endpoint **refuses to ACTIVATE it on every platform channel** with `409` `reason=campaign_adopted`; the adopted campaign is returned, read back and indexed with `adopted: true`; un-pause an adopted campaign in the ad platform's own UI. PAUSE is unaffected, because pausing the campaign resource alone is always safe. **LinkedIn from the LF system account (#581)**: an optional `account_id` (bare digits, `linkedin-ads` only) adopts from one of the LF system LinkedIn connection's ad accounts — its default account (538170226 in prod) or an operator-installed grant — instead of the project's own connection, so a campaign built by hand in, for example, the CNCF account can be bound to a brief and then appears in that project's scoped monitor and reaches the pause and budget levers through the same grant. It is the one adoption that reads through the LF system account, so it is gated in the service: `400` unless `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is exactly `"true"`, for a blank `account_id`, for another platform, or for an account the system row does not address (nothing is sent); `403` without `global_marketing_ops` on the project (`503` when the role cannot be checked), all before the brief is read. The campaign must report that account (`409` otherwise); a campaign already bound to any brief is still `409`; a missing or unusable LF system connection is `500` — including an expired or revoked LF system token or a rejected LF application credential on the campaign read, or the LF row's credential cannot be decrypted, which is the operator's to fix, never the `409` that asks for the project's connection to be repaired. An exact repeat (same brief, campaign and `account_id`) of an adoption that succeeded returns the bound campaign (`201`) without contacting LinkedIn, even when a later `new_version` create has put a newer campaign on the slot; the project-connection path keeps its `409` for a repeat. Candidates come from `GET .../linkedin-ads/adoptable-campaigns`. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{campaign_id}` | `campaign_manager` | JSON | Get one campaign execution; returns ETag. The campaign carries an optional, read-only **`adopted`** boolean: `true` when the campaign was bound by `POST .../campaigns/adopt` rather than created here, **absent** otherwise (never `false`). Every endpoint that returns a campaign carries it, and the indexed campaign document carries it as `adopted` (omitted when not adopted). It is read from the `adopted` marker in the row's result blob — stamped on every platform by adopt-campaign since this field was added, and by LinkedIn's adopter before that — so a campaign adopted earlier on any other platform reads absent: absent means *not recorded as adopted*, not a promise that a resume will succeed. Use it to disable Resume; `adopted: true` campaigns are paused here and resumed in the ad platform's own UI (see the status row below). The campaign also carries optional, read-only **`budget_amount`** (number) and **`budget_type`** (`daily` \| `lifetime`) (#712): the budget this service last set (the create's, then `PATCH .../budget`'s), in whole units of the ad account's own currency on Google Ads, Meta, Microsoft and X, and USD on LinkedIn and Reddit. A request, never an observation (read `.../settings` for the live value). Both are present or both absent: absent on an email campaign, an adopted one whose budget was never set here, a create that sent no budget, and one too large to record. The indexed campaign document carries both under the same names (omitted when absent). |
| PUT | `/projects/{projectId}/briefs/{briefId}/campaigns/{campaign_id}` | `campaign_manager` | JSON | Replace a campaign execution (requires `If-Match`). |
| DELETE | `/projects/{projectId}/briefs/{briefId}/campaigns/{campaign_id}` | `campaign_manager` | JSON | Delete a campaign (soft delete; requires `If-Match`). **Local only — does NOT touch the ad platform.** Frees the campaign's slot version — `(brief, platform, variant, slot_version)`, not the whole platform — so a plain create can re-dispatch that platform when it was the only live campaign there; a brief that also holds other campaigns on the platform (other channels, or other slot versions made with `new_version`) keeps them. A `new_version` create never reuses its slot version: it is numbered past every version the slot has used, so it cannot recompose the deleted campaign's upstream name. A plain create after the last live campaign on the slot is deleted claims slot 1 again. `409` if the campaign is mid-dispatch or its create was left unresolved; an unresolved row whose create has finished is cleared with `POST …/abandon` (below). |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{campaign_id}/abandon` | `global_marketing_ops` | JSON | Abandon a campaign whose create was left **unresolved** (#774): status `pending`, `group_created` or `unconfirmed`, which DELETE refuses. Accepted only once the job that claimed it has finished; a settled campaign or one whose job is still queued or running is `409`. Soft delete with `If-Match`, like DELETE: the row keeps `platform_campaign_id` and `result`. **Local only — does NOT touch the ad platform**, so whatever the failed create left there stays until removed there. The next create numbers past every slot version used. `403` without the role, `503` when it cannot be checked. Returns `204`. |
| GET | `/projects/{projectId}/jobs/{jobId}` | `campaign_manager` | JSON | Poll campaign creation job status (`JobPollResponse`). A platform whose dispatch created something upstream but lost its claim before recording it (an operator cleared the claim and another campaign, such as an adoption, took the slot) fails with a reconciliation-required error and carries `reconcile`: the identifiers of what was created (ids, names, urns, image hashes, X media keys — including those nested in the platform's result, under a dotted path such as `adGroups[0].id` — never state, platform text or URLs), the only handle on it when no `campaignId` was captured. `reconcileTruncated` is true when the upstream result held more identifiers than one job result may carry (256 strings / 32,768 characters), so `reconcile` is incomplete. Each per-platform result may carry `hubspot_url` (the email channel's draft link) and `warnings`: operator-readable sentences about a SUCCESSFUL create — on the email channel, best-effort steps that did not apply; on `google-ads`, a `display` or `demand-gen` campaign created with no location targeting (#812) and a `display` campaign bidding toward the shared account's conversion goals (#813). Today the only warning is a requested hero image the email channel could not add: the draft exists, and its banner needs checking in the HubSpot editor (it may have none, or still carry the template's). |

**Deleting a campaign.** A campaign row occupies its brief's slot for one platform — the `(brief_id, platform, variant)` uniqueness that makes dispatch idempotent (a retry cannot create a second paid campaign upstream) also means a campaign created with the wrong budget, or one whose upstream create failed ambiguously, would block that pair forever. `DELETE` frees the slot: the row is soft-deleted (`status = 'deleted'`) and excluded from the partial unique index, so a re-dispatch to the same `(brief, platform, variant)` succeeds while two *live* campaigns for the pair are still rejected. The soft-deleted row is retained deliberately — it holds `platform_campaign_id`, the only local pointer to a campaign that may still exist upstream — and becomes invisible to reads (`GET` returns `404`).

> **The ad platform is not touched.** This service has no verified campaign-delete API for any provider, so `DELETE` never deletes, pauses, or modifies the campaign on the ad platform. **A campaign already created upstream keeps running and spending until it is stopped there.** Pause it first via the status-toggle endpoint, or stop it in the platform's own console. Deleting a campaign that is mid-dispatch (`status = 'pending'`, an active dispatch claim) returns `409`: freeing the slot under an in-flight dispatch could let a concurrent claim double-create upstream.

**Adopting a campaign.** Not every campaign a foundation runs was created here: a team that launched in Google Ads' own console before onboarding, or during an outage, still needs the campaign under a brief so the per-campaign endpoints reach it: the metrics read, the settings readback, the status toggle and delete. `POST .../campaigns/adopt` is that path, and it is deliberately **not** an upsert. Adoption names an arbitrary upstream campaign, so an updating conflict arm would repoint an existing binding at a different campaign and orphan the one it used to name — which this service cannot stop, because it never deletes or pauses upstream on its own. A pair that is already bound is refused with `409`; free the slot with `DELETE` first if the binding is genuinely wrong. Note also what adoption is *not*: an ownership check. Within a shared ad account a project can name a campaign another project created, and no rule here can prevent that, because that project's stored credential already grants read and pause on everything in the account straight through the provider's API. Account tenancy is where that boundary lives; what this service enforces is its own invariant, one upstream campaign to one brief.

> **Absence and unavailability are different answers, and the distinction is load-bearing.** An operator who is told "no such campaign" reasonably goes and creates one — so a lookup that could not be verified must never be reported as absent. The service returns `404` only when the platform positively answered that the campaign is not there, and `503` for every unverifiable outcome (transport failure, an unhonoured filter, an undecodable or unrecognised response). The id written to the row is the one the **platform echoed back**, not the one requested, so a platform that ever answers with a different campaign cannot have the requested id recorded against it. The stored `status` is this service's own lifecycle value (`created`), never the platform's `ENABLED`/`PAUSED`. **The metrics read does not report the platform's run state** — it returns impressions, clicks, cost and CTR and nothing else. **The `/settings` readback is the one endpoint that does read it back**: it reports the platform's `ENABLED`/`PAUSED`/`REMOVED` as an upstream-only observation, deliberately never compared against the row's `status`, since the two are different axes. Run state is *set* through the status toggle, which persists `active`/`paused` on the row once the platform confirms, so the row reflects the last toggle this service performed; a change made in the platform's own console is **never written back to the row** and is visible only there and through the `/settings` readback.
>
> **What an adopted campaign supports.** Every per-campaign read the platform offers, plus `DELETE` and pausing through the status toggle — an adopted row is an ordinary campaign row to those endpoints, so the metrics read and the `/settings` readback work on it where the platform supports them. It is NOT true that everything else works, because adoption records only the campaign the platform was asked about (its id, name and account) and never walks the campaign's children:
>
> - **`ACTIVATE` is refused on every adopted row, on every platform** (`ErrCampaignNotProvisioned`, `409`, the message naming adoption). On Google Ads the toggle requires the ad-group, ad and keyword-criterion ids proving targeting was provisioned; on Microsoft (ad group + ad), Meta (ad set), Reddit (ad group + ad) and X (line item) it requires the child ids its cascade flips; LinkedIn records no child ids at all (its toggle discovers creatives), so an adopted LinkedIn row carries an explicit `adopted` flag that the toggle refuses `ACTIVATE` on — and its `PAUSE` flips the campaign alone, never the creatives. This service has not verified that the campaign can deliver, and the guard exists precisely to stop it reporting a successful activation of something that cannot serve. Activate it in the platform's own console, or dispatch a campaign through `POST .../campaigns` to get one this service provisioned end to end.
> - **The bid lever (`PATCH .../bid`) is refused on adopted Google Ads, Microsoft, Meta, Reddit, X and LinkedIn rows** (`ErrBidUnwritable`, `409`): on the first five the manual bid lives on the ad group, ad set or line item, and the row records none; on LinkedIn the bid is the campaign's own `unitCost`, but adoption verified identity, not the bidding setup a bid would be written into. Change the bid in the platform's own UI.
> - **The budget lever (`PATCH .../budget`) is refused on adopted Meta rows** (`409`), because a Meta budget lives on the ad set. **On Microsoft, Reddit, X and LinkedIn it works**: those platforms keep the budget on the campaign itself (a LinkedIn campaign under a campaign group's DYNAMIC budget optimization reports no budget of its own and is refused `409` by the writer's existing no-budget guard, so the shared group budget is never written), so the write reads and changes the adopted campaign's LIVE budget, behind the same provenance guard (the recorded account must match the connection) and the same shared-budget/pacing refusals as on a dispatched campaign.
> - **The Meta ad-set toggle (`POST .../meta-ad-sets/{ad_set_id}/status`) refuses `ACTIVE` on an adopted row** (`409`) for the campaign toggle's reason; `PAUSED` works, and the ad-set read (`GET .../meta-ad-sets`) works with no ad set marked `recorded`.

> **Adoption support is per-platform and optional.** It is a capability the dispatcher may implement, not part of the dispatch contract, so platforms gain it independently. **Google Ads, Microsoft Advertising, Meta, Reddit, X and LinkedIn support it** (the last five since LFXV2-2665); HubSpot answers `400`. Each reads the campaign ONCE by id under the project's own connection:
>
> | Platform | Read | Id accepted (else `400`, before any connection work) | Absent (`404`) | Adoptable status | Provenance |
> |---|---|---|---|---|---|
> | `google-ads` | GAQL `campaign.id = …` | canonical positive int64 | no row, or `REMOVED` | `ENABLED`, `PAUSED` | query scoped to the customer |
> | `microsoft-ads` | `GetCampaignsByIds` (every documented campaign type, the eight-value space-delimited v13 set incl. `ObjectiveBased`; only a **Search** campaign is adopted — any other live type is a `409` "adoption supports Microsoft Search campaigns only", never a `404`) | canonical positive int64 | `CampaignServiceInvalidCampaignId`, or `Deleted` | `Active`, `Paused`, `BudgetPaused`, `BudgetAndManualPaused`, `Suspended` | request scoped to the account (body + `CustomerAccountId`) |
> | `meta-ads` | `GET /{id}?fields=id,name,status,effective_status,account_id,objective,daily_budget,lifetime_budget,bid_strategy` | decimal node id, no leading zero, ≤32 digits | only `DELETED`/`ARCHIVED` — Graph code 100/subcode 33 is "does not exist OR cannot be loaded due to missing permissions", so it is `503`, never `404` | `ACTIVE`, `PAUSED` | answer's `account_id` must equal the connection's (`act_` normalised); absent `account_id` is unverifiable |
> | `reddit-ads` | `GET /campaigns/{id}` (top-level: Reddit serves one campaign only there, cs#800) | letters/digits/underscore, ≤64 | `404` **confirmed by a readable ad account** (`GET /ad_accounts/{account}`), or `DELETED`/`ARCHIVED` | `ACTIVE`, `PAUSED` | answer's `ad_account_id` must be reported and equal the connection's (a foreign one is `409`, an unreported one unverifiable `503`) |
> | `twitter-ads` | `GET accounts/:account_id/campaigns/:id` | alphanumeric, ≤64 | `404` **confirmed by a readable account** (`GET accounts/:account_id`), or `deleted: true` | `ACTIVE`, `PAUSED`, `DRAFT` | path-scoped; `account_id` compared when reported |
> | `linkedin-ads` | `GET adAccounts/{account}/adCampaigns/{id}` | positive int64, no leading zero (≤ 9223372036854775807) | `404` **confirmed by a readable ad account** (`GET adAccounts/{account}`), or `CANCELED`/`PENDING_DELETION`/`REMOVED` | `ACTIVE`, `PAUSED`, `DRAFT`, `ARCHIVED`, `COMPLETED` | path-scoped; the `account` URN must be reported and be the connection's (an unreported one is `409` like a foreign one) |
>
> **`404` only when the platform has PROVEN absence.** A terminal state (removed, deleted, archived) reads as absent because it cannot spend — "absent" licenses no duplicate of anything serving. A not-found answer that could equally mean an access, auth or account problem is never a `404`: Meta's 100/33 is `503`, and a Reddit, X or LinkedIn campaign `404` is followed by one read of the connection's own ad account, and is a `404` only if that account answers and is the connection's own — any other answer (account `404`, `401`/`403`, `5xx`, throttle, a body naming another account) is `503`. Any other status, a missing name, an id the platform did not echo, a body that would decode with silent substitution (malformed UTF-8, an unpaired surrogate escape, a duplicated key), a throttle that outlasted the retries, an auth failure and every transport or `5xx` failure are `503` "could not be verified".

> Listing a project's or brief's campaigns, and per-campaign change history, are served by the Query Service.

### Campaign Audiences (Implementation Phase)

A **built campaign audience** is a pointer + provenance to a platform-side audience (its master-list id, applied suppression lists, and a human-readable inclusion summary) — not the audience's contents. It is a **collection** subordinate to a brief (a brief may drive several audiences over time / per platform). Writes are gated on `campaign_manager` and use optimistic concurrency: reads return an ETag, and `PATCH` requires `If-Match` (`428` when missing, `412` on mismatch). `PATCH` is a load-then-merge — a nil field is left unchanged; a non-empty `suppression_list_ids` replaces the set, and the explicit `clear_suppression_lists` boolean removes all (an empty array can't round-trip through the generated client's `omitempty` tag, hence the flag).

**The platform list ids become immutable once the audience records the portal it was built in.** A `PATCH` that would change `platform_master_list_id` or the suppression set on such a row is refused with **409**; the remedy named in the message is to rebuild the audience. Re-sending the values a read returned is not a change and is never refused, and `status` / `inclusion_summary` stay patchable throughout.

An audience attached from several existing lists carries `include_list_ids` on the audience view (response-only — no `PATCH` can set it). Those lists, not `platform_master_list_id`, are what an email send targets; the master holds only the first of them, so a `PATCH` that would change it on such a row is refused with **409** whether or not the row records its portal. Absent `include_list_ids` means the master alone is the send list.

The reason is not a policy choice and cannot be relaxed per-caller: `built_in_portal_id` records the HubSpot portal the row's EXISTING ids were created in, and a `PATCH` carries ids rather than a credential, so the service cannot ask HubSpot which portal new ids belong to. Applying such a patch would leave the stamp vouching for ids nothing verified — and because dispatch compares the stamp against the currently resolved portal rather than against the ids, that send would be **approved**. Refusing the write is what keeps the guarantee true.

Audiences written before provenance existed record no portal and are deliberately not backfilled; their ids remain patchable, and they fail closed at dispatch instead (see `channel-connections-schema.md`). The deciding field is not exposed on the audience view, so a client that needs to know whether a row is stamped should treat the 409 as the answer rather than trying to predict it.

Because these paths nest under `/briefs/{briefId}/`, they inherit the gateway wiring already in place for briefs: the HTTPRoute `briefs(/.*)?` path match forwards them, and the single Heimdall `project-api` rule (`/projects/:projectId/briefs/**`) authorizes them on `campaign_manager` — no separate route or rule entry is needed (LFXV2-2783). The route/rule parity test pins explicit audiences paths so a future narrowing of the briefs match/rule can't silently unroute or de-authorize them.

| Method | Path | FGA relation | Type | Description |
|--------|------|--------------|------|-------------|
| POST | `/projects/{projectId}/briefs/{briefId}/audiences` | `campaign_manager` | JSON | Create a built audience under the brief; returns ETag. |
| GET | `/projects/{projectId}/briefs/{briefId}/audiences/{audienceId}` | `campaign_manager` | JSON | Get one audience; returns ETag. |
| GET | `/projects/{projectId}/briefs/{briefId}/audiences` | `campaign_manager` | JSON | List a brief's audiences (newest first). |
| PATCH | `/projects/{projectId}/briefs/{briefId}/audiences/{audienceId}` | `campaign_manager` | JSON | Partially update an audience (load-then-merge; requires `If-Match`). |
| POST | `/projects/{projectId}/briefs/{briefId}/audiences/build` | `campaign_manager` | JSON | Build the brief's HubSpot audience: derive the regional-expansion inclusion lists, create them, and record the master list (`202`). `400` when the brief is not approved or its details lack an event name/country; `500` when the brief's HubSpot connection is missing; `503` when the audience-build dependencies (brief repository, HubSpot/Snowflake builder) are unconfigured; `409` in two distinct forms, below. A project without its own HubSpot connection resolves the **LF system connection** (`system:linuxfoundation`), installed by `bootstrap-system-account -provider hubspot`. That fallback was once refused for HubSpot on the reasoning that it would write one tenant's contact lists into another's portal; every LF foundation shares the one LF portal, and list names are portal-global and disambiguated by event name plus build ref, so there is no second tenant for a list to land in. A project WITH its own connection is still served that connection, never the LF row. Snowflake enrichment is optional; builds proceed country-only if unavailable. Until an audience is `built`, the email channel cannot dispatch. |

**The two 409s on build-audience carry OPPOSITE remedies, so the status code alone is not
enough — a client that keys on it will do the wrong thing for one of them.** Key on the
`reason` field of the error body, which is a stable slug: `stale_approval`,
`audience_build_in_flight`, or `already_exists`. Do NOT key on the message text — it is
reworded whenever an operator finds it unclear, and the wording below has already changed
twice. `reason` is populated by the audiences endpoints and by six briefs-endpoint conflicts:
`create-campaigns` sets `ab_test_unsupported_send_type` (see its row above);
`toggle-campaign-status` sets `campaign_adopted` (a resume of an adopted campaign; see its row
below); `update-campaign` sets `campaign_dispatch_in_flight` (a config edit on a campaign still
`pending`, whose creation has not finished on the ad platform) and
`creative_asset_reference_missing` (a configuration that NEWLY names a stored creative asset
which no longer exists for the brief — typically one deleted between reading the campaign and
sending the request; the message names the ids that did not resolve, and the remedy is to upload
the asset again or drop the reference, then retry. References already on the stored
configuration are carried through unchanged and are never refused by this check);
`upload-creative-asset` sets
`creative_asset_quota_exceeded`; and `delete-creative-asset` sets `creative_asset_in_use`. Note
that the two creative-asset slugs are on OPPOSITE endpoints — the quota refusal is on the upload,
the in-use refusal on the delete — which is why a folder upload branching on `reason` must look
for the quota slug on its POST. `creative_asset_reference_missing` is the inverse of
`creative_asset_in_use`: both close the same delete-versus-edit window, one by refusing the
delete, the other by refusing the edit that lost the race to it. Every other briefs-endpoint conflict is still distinguished in
message prose and sets no slug. Absent means unspecified: fall back to the message there.

| `reason` | Message contains | Cause | Remedy |
|---|---|---|---|
| `stale_approval` | "the brief changed while its audience was being built; refresh and rebuild" | The brief was re-edited or re-approved between the build claiming its lease (which locks the brief and records the approved version) and the last check before the first HubSpot call. A brief that simply was NOT approved when the build started is a `400` naming its status, and a brief that is missing or archived is a `404` — neither is this. | Re-read the brief and rebuild. |
| `audience_build_in_flight` | "an audience build for this brief is already in progress" | Another build for this `(brief, platform)` holds the build lease — migration `000018`'s partial unique index over `status = 'building'`. | **Wait**, then re-read the audience list. Do NOT rebuild: the in-flight build is creating real HubSpot lists, and a second one creates a complete duplicate set that nothing downstream can tell apart. If the holding build is genuinely dead, reconcile its lists FIRST and only then `PATCH` its row to `failed` — failing it frees the lease at once, so doing it first admits the next build while the dead build's lists are still in the portal. **Do not treat an empty `inclusion_summary` as "nothing to reconcile":** the claim inserts with an empty summary and ids are recorded only after the lists are created, so the crash-mid-build case is exactly the one that leaves real lists and an empty row. Every list a build creates is suffixed with the first 8 characters of its audience row id in parentheses — search the portal for that prefix, and use `inclusion_summary` as a supplement to it. |

A build that dies mid-flight leaves its row at `building` and keeps holding the lease. That is
intentional — its lists exist upstream, so building again is exactly the duplication being
prevented. There is no automatic takeover. An operator reconciles the portal, then frees the slot
with `PATCH .../audiences/{audienceId}` setting `status` to `failed`; the next build proceeds as a
new row.

### Audience Builder (Pre-commit exploration)

The seventeen `audience-builder` endpoints are what an operator drives **before** a brief commits to an audience: find the event's candidate HubSpot lists, choose suppressions, preview how many distinct people the selection reaches, compose a master list, attach existing lists, describe and QA them, and interpret a custom audience. Most are NOT subordinate to a brief. Only `compose-master` and `attach-existing` record a `campaign_audiences` row, for the brief they name. `compose-master` and `custom/create` each create one list (a master list and a contact list; neither is idempotent). `compose-master` and `attach-existing` can also create the standing `LFX Standard Suppressions - <project>` list and one `<edition> - Current Registrants` list per edition. Nothing the Campaign Audiences endpoints above return is produced by any other member of this family. `cmd/campaign-mcp` exposes seven of these, plus `find-brief`, as nine MCP tools. The two surfaces are deliberately separate: `POST .../audiences/build` materialises the audience a brief has committed to, and a list created here is invisible to the HubSpot dispatcher, which resolves a send's audience by brief id.

**Almost every endpoint here degrades rather than fails.** A suppression term that resolved to no list, a list id that no longer exists, a discovery run that hit its inspection cap — each is reported as itself, with the gap named, because an operator exploring an audience is better served by a partial answer they can see than by a 500. `compose-master` is the exception, and it is the exception because it WRITES.

Unlike the discovery flow in the LFX One UI, `POST .../discover` is **synchronous**. Goa v3 has no SSE encoding, so this service answers once and any progress rendering is the caller's own concern.

| Method | Path | FGA relation | Type | Description |
|--------|------|--------------|------|-------------|
| GET | `/projects/{projectId}/audience-builder/capabilities` | `campaign_manager` | JSON | Whether the builder can be used at all, and if not, why. Reports `hubspot_configured` with a human-readable detail when it is false. **This endpoint returns no error for an unusable connection** — an unusable connection is its ANSWER, which is what lets a client render one explanatory banner with actions disabled instead of a broken button per endpoint. |
| POST | `/projects/{projectId}/audience-builder/discover` | `campaign_manager` | JSON | Fetch the event page behind the SSRF guard, extract the event's identity, search the portal for candidate lists, and classify each into a signal bucket. Classification is entirely DETERMINISTIC; the model is used only to read the event's name, brand and dates off the page. Returns the inspected count so a capped run is visible AS capped, and `uncertain` is a reported bucket rather than a silent drop. Suppression, master, test and staff lists (and an unclassified file-upload list) are never offered for inclusion: they are withheld from `lists` and counted in `hidden` instead. `400` for a URL the guard refuses. |
| GET | `/projects/{projectId}/audience-builder/lists/search` | `campaign_manager` | JSON | Typeahead over portal list names. `q` is required and must be non-empty — an empty term matches everything in the portal, so it is a `400` rather than an answer. |
| GET | `/projects/{projectId}/audience-builder/suppression-lists` | `campaign_manager` | JSON | Resolve the standard suppression terms (plus brand- and event-specific probes) to actual lists. Each row is keyed by the ROW, not the list, so a term that resolved to nothing is reported as unavailable instead of vanishing from the response — a missing GDPR row that silently disappeared is how a send goes out without it. With `registrants_event` (the edition, event name with year) a `current_registrants` row is added: its list id when `<edition> - Current Registrants` exists, otherwise an empty id with `will_create: true` (this read creates nothing). `standard_list` is the project's standing `LFX Standard Suppressions - <project>` list when it already exists. |
| GET | `/projects/{projectId}/audience-builder/last-sent` | `campaign_manager` | JSON | The lists a prior edition's emails actually targeted, as precedent. `event_name` is required; `limit` defaults to 3 and is capped at **10** — the endpoint fans out per email against a rate-limited API, so the ceiling is a budget, not a preference. A list id still referenced by an email whose list was deleted is returned marked missing, not omitted. Rows are ordered by SEND date, newest first; a row whose send date the portal does not report sorts last, and `sent_at` is normalised to RFC 3339 or omitted. Candidates are matched on the event's distinctive tokens across an email's name AND subject rather than on one contiguous phrase, and `brand_short` is a fallback only when nothing matched the event itself. Only emails that actually went out count — a draft and an in-flight send are excluded, and so is a send whose REPORTED date is in the future. A send the portal reports no date for cannot be distinguished from one that went out, so it is returned with `sent_at` omitted rather than dropped. A bounded sweep that yields no rows is a recoverable failure, not an empty history -- whether nothing matched, or everything that matched was a draft or a scheduled send: an operator reads an empty panel as "this event has never been emailed" — but a request carrying no searchable tokens at all — an `event_name` that is a bare year or only tokens short enough to be dropped, AND no `brand_short` that survives the same filter — is answered as an empty history without a request, because there is nothing to search on. A degenerate `event_name` with a usable `brand_short` still sweeps, and may answer from the brand fallback. The send date is read authoritatively for a shortlist of `limit + 12` candidates (capped at 22) and the per-list fan-out runs only for the `limit` survivors, so ordering holds for any portal whose most recent sends fall inside that shortlist rather than depending on the projected date arriving. The headroom is a fixed 12 rows at every `limit` rather than a multiple of it — `3*limit` capped at 12 left only two rows of slack at `limit=10`, which is where the protection is needed most. |
| GET | `/projects/{projectId}/audience-builder/events` | `campaign_manager` | JSON | The Linux Foundation's upcoming events, soonest first, for the event picker: id, name, page URL, start and end dates, city, country and a virtual flag. Read from the events site's public listing and cached for an hour, the same for every project; needs no HubSpot connection. `stale` is true when the site could not be re-read and an earlier copy is returned; with no copy held the answer is a 503 and the UI offers the URL field instead. |
| GET | `/projects/{projectId}/audience-builder/newsletter-brands` | `campaign_manager` | JSON | The brands that have SENT a HubSpot newsletter, most recently sent first, for the newsletter surface's brand picker. The brand is read from the email name (`<YY>Q<N> - <Brand> - Newsletter - <Month>`, or `<YY>Q<N> <Brand> Newsletter`); drafts and scheduled sends do not count. The listing reads the portal's most recently updated emails up to a scan bound, so on a large portal a brand whose newsletters are all older than that is not listed; a bounded read that finds no sent newsletter at all is a recoverable failure, not an empty list. Cached per project for 15 minutes. |
| GET | `/projects/{projectId}/audience-builder/brand-newsletters` | `campaign_manager` | JSON | The brand's previous SENT HubSpot newsletters, newest first, in the last-sent row shape (lists included). A newsletter is a sent email whose NAME names the brand the way `newsletter-brands` reads it: the brand parsed from the name must equal `brand` (required), ignoring case. Equality, not containment, so `LF` does not match an "LF Education" newsletter; pass a brand exactly as `newsletter-brands` returned it. `limit` defaults to 3, capped at 10. The newsletter surface clones the newest and reuses its lists; drafts and scheduled sends are never returned, and a bounded sweep that yields nothing is a recoverable failure, as for last-sent. |
| GET | `/projects/{projectId}/audience-builder/existing-master-lists` | `campaign_manager` | JSON | Master lists already in the portal for this event, newest quarter first. An undated list ranks below every dated one rather than being treated as recent. |
| POST | `/projects/{projectId}/audience-builder/preview-count` | `campaign_manager` | JSON | How many DISTINCT people the selection reaches, by unioning list memberships — summing list sizes over-counts, because registrant/speaker overlap is the normal case. `list_ids` must be non-empty and at most 50 (`400`) — the sweep is two sequential HubSpot round-trips per id, so the bound is a fan-out budget, not a form limit. **Above the 25,000-record paging cap the membership sweep is SKIPPED and the response returns the summed list sizes as an inexact estimate, never an exact number**: a truncated membership makes the union an UNDER-count, and understating how many people an email reaches is the one error direction that must never be presented as exact. When `exact` is false, `estimate` is the SUM of the selected lists' sizes — an UPPER bound on the union, since every contact in more than one list is counted once per list. It is not a floor. **If any selected list did not report a size at all, no number is returned** (`exact:false`, `count:0`, `estimate:0`, with a reason naming the cause): HubSpot omits the size property on some list shapes, and summing an absent size as zero would leave the total short by that entire list — the same under-count, arriving silently. |
| POST | `/projects/{projectId}/audience-builder/lists/describe` | `campaign_manager` | JSON | Say in plain English who each list contains, so an operator can see what an audience means before sending to it. Body `{list_ids}` (1-25). Read-only. Each list's filter tree (`GET /crm/v3/lists/{id}?includeFilters=true`) is rendered DETERMINISTICALLY — no model — into `groups` of `conditions` (a contact is in the list when it satisfies every condition of ANY group, `match: any`), plus a one-sentence `summary`. Referenced lists, contact properties (and enumeration option labels) and event types are named from the portal within a lookup budget (20 list names, 20 properties per request) and fall back to ids or humanised names past it. `status` separates `described`, `static` (MANUAL/SNAPSHOT lists have no rules to describe), `not_found` and `unreadable`; one unreadable list does not fail the batch — the request fails (through the usual status mapping) only when NO list could be read. `complete: false` means some rule had a shape this service does not model and is named generically ("a HubSpot FORM_SUBMISSION rule") rather than dropped. `size` is absent, never 0, when HubSpot reported none. |
| POST | `/projects/{projectId}/audience-builder/compose-master` | `campaign_manager` | JSON | **Creates real contact lists in the production HubSpot portal and is NOT idempotent.** Creates the master list, which excludes every requested suppression directly, and responds `201`. **Breaking change in LFXV2-2770 (not additive):** the `201` body's `suppression` used to be this compose's combined suppression list covering EVERY exclusion; it is now the project's standing standard list, present only when the full standard set was selected and covering only the standard lists. A client must read `suppression_list_ids` for every excluded list. lfx-self-serve, the only client, moves to `suppression_list_ids` in the same change. A complete set of standard suppressions is excluded through the project's standing standard list (found by name, created on first use, only ever grown in place to cover newly resolved standard lists), returned as `suppression`; other exclusions are excluded one by one. With `current_registrants_event` the edition's `<edition> - Current Registrants` list is found or created and excluded too. No per-compose suppression list is created. A list already holding either standing name that is not safe to reuse (not a DYNAMIC contact list, a standing list that must grow but is not a plain union of lists, or a registrants list that does not select all of that edition and nobody else) is a `409` naming it, before the master is created. A standing or registrants list that is also one of `list_ids` is a `400` naming it, with no master created. A selection whose master would carry more than **2,500 filter conditions** is a `400` before anything is created or grown: the master repeats every exclusion on every inclusion branch, so it needs `list_ids` × (resolved exclusions + 1) conditions, where the resolved exclusions count the standing standard list as ONE and the current-registrants list as one (e.g. 25 lists × 99 exclusions is the limit; 200 × 200 would be 40,200). The message names the counts and the limit. HubSpot's own per-list limit is not yet verified; 2,500 is a conservative bound. The master's fingerprinted name covers the RESOLVED exclusion ids, so a repeat compose reuses a master only when it excludes exactly the same lists. The `201` body carries `suppression_list_ids`: every list the master excludes, standing standard list first (when used), then each other excluded list, then the current-registrants list (absent when nothing is excluded) — the same ids, in the same order, a recording compose stores on the audience row. Takes no `event_url` — composition works from the lists and names the operator already reviewed, so a page edited since discovery cannot change what gets created. **With an optional `brief_id`, the composed master is ALSO recorded as that brief's built audience in the same call**, stamped with the portal it was composed in, and the response carries `recorded: true` plus a slim `audience` object (`id`, `status`, `version`, `platform_master_list_id`). Recording happens here, and nowhere else, because the portal must be read from the same build-scoped client that creates the lists — a portal resolved from a second credential would vouch for list ids it never saw, and `assertAudiencePortal` refuses to dispatch an audience whose portal is blank or mismatched while `refuseProvenanceBreakingPatch` makes the stamp unrepairable afterwards. Everything that can refuse a recording compose is checked BEFORE the first create: no audience/brief repository is a `503`, an unknown brief a `404`, and an unreadable brief a `503` — each with zero HubSpot lists created. `brief_id` is optional, and omitting it leaves the endpoint byte-identical to the exploratory behaviour: no portal lookup, no database write, `recorded: false`. An optional `inclusion_summary` supplies operator-written provenance for the recorded row; it is derived from the source lists when omitted. See the partial-failure contract below. |
| POST | `/projects/{projectId}/audience-builder/attach-existing` | `campaign_manager` | JSON | Record lists that ALREADY exist in the portal as a brief's built audience. The only lists it may create are the two standing suppression lists, both found by name and reused: when `suppression_list_ids` holds every resolved standard suppression list they are recorded as the project's ONE standing `LFX Standard Suppressions - <project>` list (returned as `suppression`), and with `current_registrants_event` the edition's `<edition> - Current Registrants` list is recorded as its own entry. Every other suppression is recorded as is. Body: `{"attach": {"brief_id", "master_list_id"?, "include_list_ids"?, "suppression_list_ids"?, "current_registrants_event"?, "inclusion_summary"?}}`. Send **exactly one** of `master_list_id` (one composed list) or `include_list_ids` (1–200 existing lists sent to directly, with no composed master — HubSpot's `contactIlsLists.include` is an array). Both, neither, a blank include entry, or an include id that is also in `suppression_list_ids` is a `400`; an id the portal does not have (or that is not a contact list) is a `404`. Include ids are trimmed and de-duplicated in order; the row records `platform_master_list_id` = the first and `include_list_ids` = all of them, and every email send targets all of them. Responds with `{master, suppression_list_ids, suppression?, include_list_ids?, audience: {id, status, version, platform_master_list_id, include_list_ids?}}`. **The recorded and returned `suppression_list_ids` are NOT the input ids:** when the full standard set was supplied, its ids are replaced by the ONE standing list's id (first), followed by every other suppression and then the current-registrants list's id, so a client must read the response rather than echo its request. An attach may therefore create up to TWO lists (the standing standard list on first use, the edition's registrants list on first use); both are found by name on a repeat, the standing list is only ever grown (never shrunk) to cover newly resolved standard lists, and a refused or unconfirmed create is followed by a re-lookup before failing. A list already holding either name that is not safe to reuse (not DYNAMIC, a standing list whose filter is not a plain union of lists when it must grow, or a registrants list that does not select exactly that edition) is a `409` naming it (a list that is not a contact list counts too). The include/suppression overlap check also applies AFTER resolution: when the standing list or the current-registrants list is itself one of the include lists, the attach is a `400` naming it and nothing is recorded. `current_registrants_event` is checked only for a year: an edition that is misspelt or has no registrations yet builds a list that matches nobody. |
| POST | `/projects/{projectId}/audience-builder/qa/run` | `campaign_manager` | JSON | Pre-send QA on a composed list: four checks inferred from the list's own filter branch plus the NAMES of the lists it references (the portal carries no machine-readable marker for "this is the GDPR list"). **`NEEDS VERIFY` is the honest and most common verdict, and no caller may treat a `PASS` as authorization to send.** A referenced list whose name HubSpot would not return (a throttle, a 401/403 or a 5xx, not a 404) is reported as unverified, never as absent (#399): the suppression check names those ids in the optional `checks.suppression.unverified_list_ids` and replaces its "not found" findings with one "could not verify" finding naming them (still CRITICAL, so `FAIL`, for an EU audience whose GDPR suppression is the unverified one; `NEEDS VERIFY` otherwise), and while that field is present a false `applied_gdpr` / `applied_opt_out` means the suppression could not be verified, not that it is missing. The same holds for a send-time suppression id whose read fails that way (it is never counted, and `exclusion_completeness` is `NEEDS VERIFY` naming it rather than a zero-exclusions `FAIL`), and check 4 is `NEEDS VERIFY` rather than `PASS` while an included list the send reaches could not be read. A list that 404s is still absent. Every finding carries a fix; severity ranks by legal exposure, not tidiness. Check 4 (`current_registrants`) asks whether THIS edition's own registration list is being INCLUDED rather than suppressed — a registration-push send reaches people who have NOT registered, so its own registrants belong in the combined suppression. It needs the optional `event_name` to tell this edition from a past one or a sibling region, and **is omitted from the response entirely when that is absent or cannot decide** (an event name with no year, or one made entirely of portfolio-common words, where no token rule can separate a sibling). Absent means the audit did not run, which a caller must not read as a pass. Optional `stage` takes the brief stage vocabulary (`""`, the six event stages, the four survey stages; anything else is a `400`): for `Post-Event` — a thank-you send whose intended audience IS this edition's attendees — check 4 is returned with verdict `NOT APPLICABLE`, no findings and a `note` saying why, and it does not affect `overall`; the "send would reach no one" warning still overrides it. An absent stage, or any other, runs check 4 exactly as before. `NOT APPLICABLE` is a check-4 verdict only (`overall` never takes it), and it is returned only to a caller that sent `stage: "Post-Event"`. Unknown body fields are ignored by the decoder, so a client may send `stage` before this service understands it. Optional `send_suppression_list_ids` (up to 200) names the suppression lists the send applies on top of this list — custom and directly attached lists carry none of their own, so without them check 3 fails every such list. They are counted like the list's own exclusions (an unreadable id, a non-contact list, the audited list, a list every branch of it requires membership of, or one it already excludes counts for nothing; a list only some branches include is a real exclusion): `exclusion_count` includes them and `send_time_count` reports their share, and checks 2 and 3 read their names. |
| POST | `/projects/{projectId}/audience-builder/custom/interpret` | `campaign_manager` | JSON | Turn a free-text audience request (`request`, 1–2000 chars, plus up to 12 `answers` to earlier questions) into DRAFT `criteria`, blocking `questions` with clickable options, and `notes`. Also returns `similar`: existing lists found by name search and ranked by the model (reuse / update / unrelated) so an operator can reuse one instead of creating a duplicate. Uses a model; **creates nothing**. The model never supplies list ids or property types: the brand master `gate` and any existing `speakers_list` are resolved against the portal and filled into the draft as suggestions — an existing speakers list only when its name provably fits the requested scope and editions (none is picked when the draft names no edition). Countries are canonicalized ("USA" → "United States") and every array stays within the preview contract: an event audience is not location-scoped unless the request asks for one; its default (past registrants of THIS event, the brand's course enrollees and the event page's visitors, which gets them only when interpretation explicitly marks it with `include_past_editions: true`) and a location audience both default `registered_for` to the event's past editions (kept exactly as the warehouse spells them) (the 25 most recent, with a `notes` entry naming how many were left out), but editions the request or answers name are used instead — only exact names of this event or its editions, any other dropped with a note — and an audience that excludes past registrants gets none. `503` when no model is configured — the criteria can still be filled in by hand and previewed. |
| POST | `/projects/{projectId}/audience-builder/custom/preview` | `campaign_manager` | JSON | Validate `{custom: {criteria, name?}}` against the portal and return what create would build: `name` (versioned `(v2)`… when taken, never reused; an explicit `name` is at most 200 characters, HubSpot's list-search limit, and a longer one is a `400` naming the field, never cut; a derived name is cut to fit), the criteria with property types resolved, `branch_count`, the `gate` list, `upper_bound` (the gate's size, only when every branch is gated) and `warnings` (including any country that is not one of an enumeration `country_dropdown`'s options; countries are canonicalized first, so "USA" filters on "United States"). **Creates nothing.** `400` names every contact property the portal does not define, or the criteria rule broken (e.g. an ungated contact-location branch); `404` for a gate or speakers list that is not a contact list in the portal. Criteria may include `education_topics` (the course/topic property is resolved from the portal's string event properties; a `400` when it has none) and `page_view_urls`. |
| POST | `/projects/{projectId}/audience-builder/custom/create` | `campaign_manager` | JSON | **Creates ONE contact list in the production HubSpot portal and is NOT idempotent.** Same body and validation as preview; the filter is rebuilt from the criteria, never taken from a preview. Responds `201` with the list. The list carries no suppression — it is an inclusion building block for compose-master. An unconfirmed create returns the compose partial-failure body with `master_name` set: search the portal for that name before retrying. |

**`compose-master` has TWO distinct `500`s and the status code cannot tell them apart.** Goa maps both the declared `ComposePartial` error and an ordinary internal error to `500`, discriminating with a `goa-error` response header — which a proxying BFF does not see. **The body is therefore the discriminator:** a `ComposePartial` body carries `code` and `message` plus whichever of `suppression` / `suppression_name` / `master_name` apply, while an internal error carries `code` and `message` only.

Since 2026-10-19 compose creates no suppression list of its own, so a current deployment returns exactly two shapes:

- **`master_name` set (nothing else)** — the master create is unconfirmed. Search HubSpot for the master by name before anything else.
- **`master` set (nothing else)** — the RECORDING shape (a compose carrying `brief_id`): the master was definitely created and only recording it as the brief's audience failed. Attach the master to the campaign's audience by hand; do NOT compose again, since a repeat can create a second master. `suppression` is deliberately NOT set here, even when the master excludes the project's standing standard list: that list is shared by every audience in the project and reused by any repeat, and a client built for the legacy field ("an orphaned suppression list — delete it") would tell the operator to delete it.

The other shapes are LEGACY: they describe the combined suppression list compose used to create and no current path returns them, but they stay in the contract. The distinction is the whole point of declaring the error, and it is never a bare retry: whichever list(s) the message names may already exist in the portal, and retrying either collides on a duplicate name or leaves a second list behind. All shapes the contract allows, and the field that is set tells the caller which:

- **`suppression` set, `master` and `master_name` unset** (legacy) — the suppression list was definitely created (it has a real `list_id`) and the master create definitely failed. Surface the suppression list, with a link into the portal, and let the operator decide.
- **`suppression_name` set (no `suppression`, no `master_name`)** (legacy) — the suppression *create itself* is unconfirmed: HubSpot may have created it under this deterministic name, but no id came back to confirm it. Search HubSpot by name before composing again; do not assume nothing happened.
- **`master_name` set, `suppression` and `suppression_name` unset** (current) — the master create is unconfirmed. Search HubSpot for the master by name.
- **`suppression` and `master_name` both set** (legacy) — the suppression list was definitely created and the master create is unconfirmed. Verify both before retrying.

- **`master` set, nothing else** (current) — the RECORDING shape, reachable only on a compose that carried a `brief_id`. The master was definitely created and only the attachment to the brief failed; the standing list it may exclude is never reported here (see above), so this is the one shape carrying a CONFIRMED master object rather than a `master_name`. The lists are usable: attach the master to the campaign's audience by hand. Do not compose again — composing again can mint a second master list for the same send.

`suppression` and `suppression_name` are never both set — an id is only ever reported once a create is confirmed, at which point there is no "unconfirmed name" left to report.

**`POST .../signal-list` is specified but deliberately NOT implemented, and is NOT routed.** Auto-creating a list for a missing signal needs portal-specific facts this service does not have — the internal name of the per-project subscription-type property, the `hosted_events` property, and the page-view filter shape. Guessing would create real, wrongly-filtered contact lists in a production portal. A read-only property-discovery pass against the live portal unblocks it.

Unlike the audiences endpoints above, these paths are **not** nested under `/briefs/`, so they inherit no gateway wiring: the HTTPRoute regex and the Heimdall `project-api` RuleSet each enumerate every leaf individually. That is deliberate rather than a `**` wildcard — the base path serves nothing, `signal-list` is unimplemented, and six leaves (`lists/search`, `lists/describe`, `qa/run`, `custom/interpret`, `custom/preview`, `custom/create`) are two segments deep, which a single-segment capture would miss. Heimdall is default-deny, so adding an endpoint to this family without editing both chart files makes it UNREACHABLE through the gateway (a 404 from the edge, not a permission error). `charts/lfx-v2-campaign-service/parity_test.go` carries positive rows for every leaf plus negative rows for the base path, an unknown leaf, the bare `lists` segment, and `signal-list`, so a one-sided chart edit fails the build.

### Monitoring (Insights Phase)

The reads below are scoped by project, with the provider as a path segment under the project; there are no per-platform root paths. **There is no `GET /projects/{projectId}/{provider}/metrics`.** It was sketched here so that, because a connection is singleton per project, it would mean "metrics for this project's account on that provider", but no `design/` file has ever declared it and no generated mux serves it. Metrics are served per campaign and per brief (`GET .../briefs/{briefId}/campaigns/{id}/metrics` and `GET .../briefs/{briefId}/metrics`, under [Optimization](#optimization)), and per account by the `connection-{provider}/account-monitor` reads. The chart used to route and authorize the sketch for five providers (`google-ads`, `linkedin-ads`, `meta-ads`, `reddit-ads`, `twitter-ads`) — Heimdall granted `campaign_manager` and the HTTPRoute forwarded to a service with no such route — so those entries were withdrawn from `httproute.yaml` and `ruleset.yaml` together (2026-10-13), and `charts/lfx-v2-campaign-service/parity_test.go` now pins all five as rejected on both sides. Anyone building a provider-scoped metrics read should take the closed `window` enum every shipped metrics endpoint takes (`metricsWindowEnum` in `design/brief.go`), not a `days` count, and must add the route, the rule and the parity rows in the same change.

> **Reading ONE campaign's metrics is not here.** It is `GET .../briefs/{briefId}/campaigns/{id}/metrics`, documented once in [Optimization](#optimization) below. It sits on the campaign-scoped path rather than under `{provider}/metrics` because it needs the persisted campaign row (for its platform and `PlatformCampaignID`), not a provider+project pair — so it belongs with the other campaign-scoped actions.

| Method | Path | FGA relation | Type | Description |
|--------|------|--------------|------|-------------|
| GET | `/projects/{projectId}/google-ads/keywords` | `campaign_manager` | JSON | Google Ads keyword performance (top 50 by impressions over `window`, default `last_30_days`), **across the campaigns THIS PROJECT owns**. A live read-through: nothing is persisted, and this service stores no keyword — it enumerates nothing this service holds, which is why it is not a list endpoint under rule 3 (same reasoning as `/connection-google-ads/accounts` below). **Scoped to the project's own campaigns, NOT to the connected account.** Google Ads is one customer shared across every foundation (see [architecture.md](architecture.md), "Account Tenancy"), so a read scoped only by the connection would return every other project's keyword text, campaign ids and spend. The query is confined to the `platform_campaign_id`s this service holds for the project, read with `project_id` in the SQL WHERE clause. **A project that has dispatched no Google Ads campaigns receives an empty `rows` array and `row_count: 0`, not an error** — and no upstream query is issued at all, since an empty scope is exactly when an unscoped read would expose everyone else's data. **Scope is every live campaign row this service holds for the project that carries a `platform_campaign_id`** — the scope query filters on `project_id`, `platform` and `status <> 'deleted'`, and has NO dispatch-origin predicate. **ADOPTED campaigns are therefore IN scope**: `AdoptCampaign` persists the externally-created campaign's `platform_campaign_id`, which is exactly what the query selects. What is NOT in scope is a campaign this service has no row for at all, or one claimed but never given a `platform_campaign_id` (the column is required non-empty), or a soft-deleted one. **If any campaign in scope was created under a different ad account than the project's connection now resolves to, the whole read fails with 409 rather than returning the rest** — these responses carry no omitted-campaign signal, so a filtered subset would be indistinguishable from a complete answer. The status predicate is an ALLOW-LIST (`ENABLED`, `PAUSED`) rather than an exclusion of `REMOVED` — Google's enum also carries `UNSPECIFIED`/`UNKNOWN` and an omitted field decodes to `""`, all of which an exclusion would offer as actionable rows. `status` and `match_type` are normalised onto their declared enums, with **`UNKNOWN` meaning Google reported a value this service does not recognise** — never that the field was absent; the row keeps its ids and counters either way. **The rows are capped and `truncated` reports it** — they are the TOP keywords by impressions, not the full set held by **the project's own campaigns**, so a total over them is not even this project's whole spend — and it is never the account's, since the read never covered the campaigns this project does not own. **Only POSITIVE keywords are returned.** `keyword_view` carries both polarities, so the query restricts to `ad_group_criterion.negative = FALSE` and the response is re-checked before rows are published — a NEGATIVE keyword (an exclusion) is never listed. That is what keeps the handle contract true: every row carries the `criterion_id` + `ad_group_id` pair that `keyword-actions` takes, and `keyword-actions` REFUSES a negative criterion (pausing or removing an exclusion widens delivery and spend), so publishing one would offer a handle whose only advertised use is guaranteed to fail — and it would consume one of the capped rows, making `truncated` describe a set containing unactionable entries. An absent `negative` field means POSITIVE and is kept: protobuf JSON omits a false bool, so omission is the shape of the ordinary keyword, not a missing answer. Each row also carries the ad group and campaign **display names** alongside their ids — the names are for display only and are NOT identifiers, since two ad groups in different campaigns may share a name; address a criterion by `ad_group_id` + `criterion_id`. **`conversions` is a float and keeps its fraction** (Google credits fractional conversions under data-driven and position-based attribution); an absent upstream field is a measured `0`, since the field is always selected. **`quality_score` is OPTIONAL and its absence is not a zero**: Google withholds the 1-10 rating until a keyword has accrued enough impressions, so an unrated keyword omits the field entirely — `0` is off the scale, so a consumer must render absence as unknown and never as a low score. A score outside 1-10 is likewise omitted rather than published: the response type declares the bound, so publishing an out-of-range value would fail validation for the WHOLE response rather than one row. |
| GET | `/projects/{projectId}/google-ads/audience` | `campaign_manager` | JSON | Audience demographics — age, gender and device, or the repeatable `dimensions` named (1-6 distinct of those plus `country`, `hour`, `day_of_week`, #1043; an unknown or repeated value, including an empty `dimensions=`, is 400; a list with no values cannot be sent over HTTP and reads as omitted) — over `window` (default `last_30_days`), **across the campaigns THIS PROJECT owns**. A live read-through; nothing is persisted. **Scoped to the project's own campaigns, NOT to the connected account**, for the same reason and by the same mechanism as `/google-ads/keywords` above: the shared Google Ads customer means a connection-scoped read would aggregate every project's targeting and performance distribution. **A project with no dispatched Google Ads campaigns receives an empty `buckets` array and no upstream query is issued**; scope is every live project row carrying a `platform_campaign_id`, which **includes ADOPTED (externally created) campaigns** — the scope query has no dispatch-origin predicate — and excludes only rows this service does not hold, rows with no `platform_campaign_id`, and soft-deleted ones. **A partial account mismatch fails the whole read with 409** rather than returning the matching subset, for the same reason a partial breakdown fails below. The breakdowns read arrive in ONE array discriminated by `dimension`. **Each dimension independently covers the same traffic, so every counter — impressions, clicks, `cost_micros` and `conversions` alike — totals within a dimension and never across them** — summing across them counts the same traffic once per dimension read (`country` can total less: `geographic_view` has no row for traffic Google could not place in a country). That matters most for `conversions`, which feeds CPA and ROAS: an over-counted conversion count understates the true cost per acquisition. Google's `UNDETERMINED`/`UNKNOWN` buckets are returned as-is rather than dropped: they are real unattributed traffic, and hiding them would make the buckets silently under-sum. A failure in any one breakdown fails the whole request, because a partial demographic picture presented as a whole one is how a campaign gets re-targeted on the half of the data that loaded. Each bucket carries `conversions` alongside its other counters, as a float keeping its fraction. |
| GET | `/projects/{projectId}/google-ads/geo-targets` | `campaign_manager` | JSON | Geo target constant search for the `googleAdsConfig.geoTargets` picker: `q` (name or postal code, required), optional `country_code`, `target_types` and `limit` (1-50, default 20). Live from Google's `SuggestGeoTargetConstants`, cached for 6 hours per query; nothing persisted. Each suggestion's `id` is the **numeric** constant id `geoTargets` accepts (not the `geoTargetConstants/{id}` resource name, which the config validator refuses). Public reference data, so a project with no connection of its own reads through the LF system credential, as `/connection-google-ads/accounts` does. See [google-ads-targeting-lookups](knowledge/architecture/google-ads-targeting-lookups.md). |
| GET | `/projects/{projectId}/google-ads/user-lists` | `global_marketing_ops` | JSON | User lists on a Google Ads customer for the `googleAdsConfig.audienceSegments` picker (Search observed lists, and Display): optional `account_id`, defaulting to the account a Google create for this project uses. Live GAQL on `user_list`; nothing persisted; sorted by name, capped at 500 with `truncated`. `resource_name` is the `customers/{id}/userLists/{id}` form `audienceSegments` accepts; each list carries `eligible_for_search` and `size_for_search`. Credentials resolve as a create resolves them, like the conversion-action read below: the project's own connection, else the LF system credential (also when the deployment forces the LF account). **Tenancy:** on the shared Google Ads customer the answer is EVERY foundation's user lists (HubSpot CRM lists, website visitor lists and the rest; 450 on the LF customer on 2026-11-05), so the route is gated on `global_marketing_ops`, not `campaign_manager`. It used to be a `campaign_manager` read that the service refused with 409 on the shared account; that refusal and the 409 response are gone. On the LF system credential `account_id` may only repeat the create's account; any other customer is refused with 400 before Google is called, so the route cannot list every customer the LF login reaches. Errors: 400 for a malformed `account_id`, an `account_id` other than the create's on the LF system credential, or an unusable project connection (no account selected, a non-digit account id); 404 with no connection anywhere; 500 when the LF system row is unusable; 503 for an upstream failure, including an `account_id` the credential cannot reach. |
| GET | `/projects/{projectId}/google-ads/conversion-actions` | `global_marketing_ops` | JSON | The **ENABLED** conversion actions on the Google Ads customer a create for this project uses, for the `googleAdsConfig.conversionActions` picker (#458). Live GAQL on `conversion_action` (`WHERE conversion_action.status = 'ENABLED'`, ordered by name); the only upstream call is `googleAds:search` and nothing is persisted. Returns `account_id`, `conversion_actions` (each `id`, `resource_name`, `name`, `status`, `type`, `category`, `origin` (empty when Google does not report it), `primary_for_goal`) and `conversion_action_count`; `id` and `resource_name` are the two forms `conversionActions` accepts. Credentials resolve as a create resolves them: the project's own connection, else the LF system credential (also when the deployment forces the LF account). More than 500 enabled actions is a 503, not a truncated list, and it does not clear on retry: the account holds more actions than this endpoint publishes. Errors: 404 with no connection; 400 when the project's OWN connection cannot be used as stored (no account selected, a non-digit account id); 500 when the LF system row it falls back to is unusable (including a non-digit account id on that row), when forced-system mode is on and that row is not installed, or when the stored credentials fail to decrypt; 503 for an upstream failure. **Tenancy:** the Google Ads customer is shared by every foundation, so the response lists EVERY foundation's conversion action names; `{projectId}` only selects whose connection supplies the credential. So it is gated on `global_marketing_ops` of `{projectId}`, not `campaign_manager`, which also admits the project's `executive_director` (#486). `global_marketing_ops` is the LF marketing team, granted on every project, so no ROOT project id is needed. It was ROOT-only until 2026-11-05, and denied in every environment because none set the ROOT project's UID. `user-lists` is gated the same way. |
| GET | `/projects/{projectId}/google-ads/shared-negative-keyword-lists` | `global_marketing_ops` | JSON | The **ENABLED** shared negative keyword lists (shared sets of type `NEGATIVE_KEYWORDS`) on the Google Ads customer a create for this project uses, for the `googleAdsConfig.sharedNegativeKeywordLists` picker (#714). Live GAQL on `shared_set` (`WHERE shared_set.type = 'NEGATIVE_KEYWORDS' AND shared_set.status = 'ENABLED'`, ordered by name, `LIMIT 501`); the only upstream call is `googleAds:search` and nothing is persisted. Returns `account_id`, `lists` (each `resource_name`, `id`, `name`, optional `member_count` = Google's keyword count, absent when Google sent none, and `status`, always `ENABLED`), `list_count` and `truncated`; capped at 500, with `truncated` set when the customer holds more (as the user-list read, not the conversion-action read's 503). `resource_name` is the `customers/{id}/sharedSets/{id}` form `sharedNegativeKeywordLists` accepts, which a create honours on the Search channel only. A row without its id or resource name, or naming another customer, a non-canonical id, another type or a status other than `ENABLED`, fails the read with 503 rather than being skipped. Credentials, errors and tenancy are the conversion-action read's above: it lists EVERY foundation's negative keyword lists on the shared customer, so it is gated on `global_marketing_ops`, not `campaign_manager`. The read is not behind `GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED`; that flag gates only the create field. |
| GET | `/projects/{projectId}/google-ads/audiences` | `global_marketing_ops` | JSON | The custom audiences, combined audiences, Audience resources, user interests or custom interests on the Google Ads customer a create for this project uses, one `type` per call (`custom_audience`, `combined_audience`, `audience`, `user_interest`, `custom_interest`; required), for the audience pickers (#496, `custom_interest` #517). Live GAQL on the resource of the same name; the only upstream call is `googleAds:search` and nothing is persisted. Only usable entries: `custom_audience`, `combined_audience`, `audience` and `custom_interest` with `status = 'ENABLED'`, `custom_interest` additionally `type = 'CUSTOM_AFFINITY'`, `audience` additionally `scope = 'CUSTOMER'` (an ASSET_GROUP-scoped Audience belongs to one asset group), `user_interest` restricted to the AFFINITY and IN_MARKET taxonomies. Optional `q` (1-100 characters) keeps names containing it, ignoring case. Returns `account_id`, `type`, `audiences` (each `resource_name`, `id`, `name`, `type`, optional `subtype` = Google's `custom_audience.type`, `custom_interest.type` (always `CUSTOM_AFFINITY`) or `user_interest.taxonomy_type`, optional `status`, absent for `user_interest`, which has none, optional `description`), `audience_count` and `truncated`; sorted by name ignoring case, capped at 500 after the `q` filter. `resource_name` is the form the create inputs take: `customAudiences` and `userInterests` (Display), `demandGenAudience`, `performanceMaxAudienceSignal`, and `customAffinities` (Display, campaign-level and each `displayAdGroups` entry) for a `custom_interest` (`customers/{id}/customInterests/{id}`, Google's legacy custom affinity segment; only CUSTOM_AFFINITY is listed: a validateOnly probe on 2026-11-06 accepted one in a `customAffinity` criterion and refused CUSTOM_INTENT ones with RESOURCE_NOT_FOUND, and `customAffinities` cannot tell the two apart before the create, so a CUSTOM_INTENT id typed by hand still fails after the budget; the LF customer held 28 enabled CUSTOM_AFFINITY and 29 CUSTOM_INTENT rows that day); a `combined_audience` in `combinedAudiences` (Display, campaign-level and each `displayAdGroups` entry; #972). The LF customer held 1008 AFFINITY + IN_MARKET user interests on 2026-11-05, so a `user_interest` picker should search with `q`; the `user_interest` list is cached for 6 hours per account (the account kinds are not cached), so repeated searches do not reach Google. More than 10000 entries of one type is a 503. Credentials, errors and tenancy are the conversion-action read's above: it lists EVERY foundation's audiences on the shared customer, so it is gated on `global_marketing_ops`, not `campaign_manager`. Not to be confused with the singular `/google-ads/audience`, the `campaign_manager` audience performance read above. |
| GET | `/projects/{projectId}/meta-ads/custom-audiences` | `global_marketing_ops` | JSON | The custom audiences (lookalikes included) of the Meta ad account a Meta create for this project uses, live from the ad account's `customaudiences` edge, for picking `metaConfig.targeting.customAudiences` / `excludedCustomAudiences` (#550). Optional `q` (1–100 characters, not blank) keeps names containing it, ignoring case. Each row: `id` (what the targeting lists take), `name`, `subtype` (Meta's kind, verbatim: CUSTOM, WEBSITE, LOOKALIKE, …), and `description`, `approximate_count_lower_bound` / `approximate_count_upper_bound` when Meta reports them (Meta's `-1`, size unavailable, reads as absent). Sorted by name ignoring case, capped at 500 after `q` with `truncated`. Every row must carry an audience `subtype` and the connection's account. More than 2000 audiences fails with `503` rather than truncating (it does not clear on retry). Credentials resolve as for a create. The ad account is shared by every foundation, so the list holds every foundation's audiences, which is why it needs `global_marketing_ops` (gateway `marketing-ops-api` rule). `404` no Meta connection anywhere; `400` the project's own connection is unusable as stored (no `act_<digits>` account selected), or a bad `q`; `500` when the LF system row it falls back to is unusable (including a missing or malformed account id on that row), when forced-system mode is on and that row is not installed, or when the stored credentials fail to decrypt; `503` Meta unreachable, the read unverifiable, or more than 2000 audiences. A pure read, with its own 45-second budget for the paged walk. |
| GET | `/projects/{projectId}/microsoft-ads/keywords` | `campaign_manager` | JSON | Microsoft Advertising keyword performance (top 50 by impressions over `window`, default `last_30_days`; `yesterday` and `last_14_days` are not offered), **across the campaigns THIS PROJECT owns**, in the SAME row shape as `/google-ads/keywords` (`criterion_id` = Microsoft `KeywordId`, `ad_group_id` = `AdGroupId` — the handle pair a Microsoft keyword action takes; `cost_micros` = `Spend` × 10⁶ in the account currency; `ctr` a fraction). **Served from a SAVED asynchronous report, not live**: Microsoft builds keyword reports in minutes against a 20s request, so the response carries `metrics_as_of` (when the served report was requested; absent until one finishes) and `metrics_pending` (a newer report is building), exactly as the report-backed account monitors do; the first read returns no rows with `metrics_pending: true`. A saved report is served **only while it covers every campaign the project now owns** — after a new campaign is dispatched the read returns no rows until a report over the new scope finishes, rather than a partial table. `data_incomplete: true` means Microsoft flagged the served report's last day as still aggregating. `conversions_complete: false` means Microsoft left at least one returned row's conversion count blank (published as `0`, not a measurement). **Own connection only** (no LF system-account fallback → 404 when the project has none), bound account only; the report scope is the project's campaign ids (`Campaigns`, never `AccountIds`). **409** when any campaign in scope was created under a different ad account than the connection is bound to, the project owns more than 300 distinct Microsoft campaigns (the report-scope ceiling; duplicate rows count once), or a stored campaign id is not a valid Microsoft id. **500** when Microsoft rejects the campaign-only report scope itself (error 2027) — the request shape is ours, so it is not retried as a transient failure. **400** while `MICROSOFT_METRICS_ENABLED` is off. Saved reports live in `keyword_insight_reports` (cached platform data). Age/gender demographics are the sibling `/microsoft-ads/audience` below. See [microsoft-keyword-insights](knowledge/architecture/microsoft-keyword-insights.md). |
| GET | `/projects/{projectId}/microsoft-ads/audience` | `campaign_manager` | JSON | Microsoft Advertising age/gender audience demographics (`get-microsoft-ads-audience`, LFXV2-2665) over `window` (the keyword read's five windows, default `last_30_days`), **across the campaigns THIS PROJECT owns**: one bucket per (`age_group`, `gender`) — Microsoft's values verbatim — summed over the project's campaigns, with `impressions`, `clicks`, `cost_micros` (`Spend` × 10⁶ in the account currency, no FX; the currency is not reported) and `ctr` (a fraction), ordered by impressions; buckets are disjoint, so counters total across them. **NO device breakdown**: Microsoft's `AgeGenderAudienceReportRequest` has no device dimension (a device split would need a second report and is out of scope); no conversions. **Served from a SAVED asynchronous report, exactly as `/microsoft-ads/keywords`**: `metrics_as_of`, `metrics_pending` and `data_incomplete` with the keyword read's meaning; the first read returns no buckets with `metrics_pending: true`; a saved report is served only while it covers every campaign the project now owns. A project with no Microsoft campaigns gets `buckets: []` and Microsoft is not contacted. Same trust boundary and errors as the keyword read: own connection only (**404** when the project has none), bound account only, `Campaigns`-only scope; **409** for a campaign created under another account, more than 300 distinct campaigns, or a malformed stored id (the audience read's own messages); **500** when Microsoft rejects the campaign-only scope (2027); **503** for anything unverifiable (no upstream text in the body); **400** `keyword and audience insights are not supported for this platform` while `MICROSOFT_METRICS_ENABLED` is off. Saved reports are the `age_gender` kind of `keyword_insight_reports` (migration 000041). See [microsoft-keyword-insights](knowledge/architecture/microsoft-keyword-insights.md). |
| GET | `/projects/{projectId}/google-ads/campaign-ref` | `campaign_manager` | JSON | Resolve ONE Google Ads campaign id to this service's own campaign and brief. A caller holding keyword rows has the PLATFORM's numeric campaign id (`GoogleAdsKeyword.campaign_id` is Google's, not ours), while every mutation route here is keyed by this service's campaign UUID under its brief — nothing else bridges the two, so without this a keyword table cannot act on the rows it just displayed. A pure read: it contacts no ad platform and mutates nothing, so unlike the reads above it has **no 409** — there is no connection to be unusable and no ad account to mismatch. It does declare a **503** whenever `resolveBackendWithOrch` refuses because storage and the orchestrator are not wired. That is USUALLY cold start, and retrying is then the right answer — **but 503 here is not a promise that waiting clears it**, and the endpoint cannot tell the two apart: in the supported no-database mode `NewContainer` leaves the repository and orchestrator nil deliberately, so these routes stay mounted and answer this same 503 for the life of the process. Read it as "not available", not "not available yet". A third source produces the same status on this route without being about storage at all: a JWKS outage takes the 503 disposition rather than answering 401, so an authentication-key failure is indistinguishable here from an unwired backend (`internal/service/auth_test.go` pins that disposition). All three are "cannot answer right now"; none of them licenses a client to assume a retry will succeed. A storage FAULT is a **500** instead: that is a failure in a service already up, and retrying does not help. The two are deliberately distinct, and a caller should branch on them differently. **Scoped to the project's own campaigns by the same `project_id` predicate**, which is what stops it answering whether ANOTHER foundation owns a given id on the shared Google Ads customer. **An unowned id is `200` with an empty `matches`, NOT `404`** — "this project owns no such campaign" is an answer the caller acts on by refusing the action, and it must be distinguishable from the route or project being wrong. **`matches` is an array, but a valid database can never return more than one**: migration 000020's `uq_campaigns_platform_campaign_live` is a UNIQUE index on `(platform, platform_campaign_id)` over every live Google Ads row, and it is global rather than per-project, so scoping to a project can only narrow one row to zero or one. The array is DEFENSIVE against that invariant lapsing — a dropped index, a narrowed predicate, a platform added to this read but not to the index — not a claim that duplicates occur. A single-ref contract would force some layer to pick a row, and picking would mutate a campaign nobody named; a caller receiving more than one must refuse rather than choose. Soft-deleted campaigns are invisible, matching every other read. Not a list endpoint under rule 3: a keyed lookup for one supplied id, with no collection, pagination or filtering. |
| GET | `/projects/{projectId}/microsoft-ads/campaign-ref` | `campaign_manager` | JSON | Resolve ONE Microsoft Advertising campaign id to this service's own campaign and brief (`resolve-microsoft-ads-campaign`, LFXV2-2665) — the Microsoft twin of `/google-ads/campaign-ref` above, so a row from `/microsoft-ads/keywords` (whose `campaign_id` is Microsoft's CampaignId) can address `keyword-actions` and `negative-keywords`, which are keyed by this service's campaign UUID under its brief. Same `platform_campaign_id` query parameter (digits only, no leading zero, within int64; a malformed id is **400**), same `platform-campaign-resolution` result, and the same statuses and meanings as the Google row: a pure read of this service's tables that contacts no platform (so no **409**, and not gated on `MICROSOFT_METRICS_ENABLED`), **scoped to the project's own campaigns** by the same `project_id` predicate, an unowned id is **`200` with an empty `matches`**, a storage fault is **500**, and an unwired backend (or a JWKS outage) is **503**, which is "not available", not "not available yet". The platform is fixed by the route: a Google campaign with the same digits never matches here. **One difference: more than one match is REACHABLE.** Microsoft mints campaign ids per ad account, so its binding index (migration 000044) allows one live row per (id, ad account) rather than per id: a project whose connection was re-pointed between accounts can hold one live row per account for the same id, plus legacy rows that record no account; every match is returned and a caller must refuse rather than choose. Soft-deleted campaigns are invisible. Not a list endpoint under rule 3. |
| GET | `/projects/{projectId}/microsoft-ads/conversion-goals` | `global_marketing_ops` | JSON | `list-microsoft-ads-conversion-goals` (#563 gap 7): the conversion goals on the Microsoft Advertising account a Microsoft create for this project uses, for the `microsoftConfig.conversionGoalIds` picker. Live from Campaign Management v13 `GetConversionGoalsByIds` (`POST ConversionGoals/QueryByIds` with no ids and every `ConversionGoalType`, space-delimited; no paging), the same call the create's pre-create check makes with ids, so every Active goal listed is one a create accepts (any other status is listed but refused by a create). This service never creates a goal or UET tag: marketing ops owns both. Credentials resolve as for a create. Response: `account_id`, `goals` (`id`, `name`, `status`, `type`, `scope`, Microsoft's values verbatim), sorted by name ignoring case then id, `goal_count`. The account is shared by every foundation, so the route is in the gateway's `marketing-ops-api` rule (`global_marketing_ops`). **400** "not supported" unless `MICROSOFT_CONVERSION_GOALS_ENABLED` is `"true"` (from the v13 reference, not exercised live); **503** on any answer it cannot believe (no `ConversionGoals` array, a null entry, an unusable or repeated id, more than 5,000 entries, any partial error, a partial-error entry naming no outcome, a key declared twice) with nothing partial. Nothing persisted. |
| GET | `/projects/{projectId}/microsoft-ads/remarketing-lists` | `global_marketing_ops` | JSON | `list-microsoft-ads-remarketing-lists` (#563): the remarketing lists on the Microsoft Advertising account a Microsoft create for this project uses, for the `microsoftConfig.audienceIds` / `excludedAudienceIds` picker. Live from Campaign Management v13 `GetAudiencesByIds` (`POST Audiences/QueryByIds` with no ids and `Type` `RemarketingList`, which returns every list of the type; no paging), the same call the create's pre-create check makes with ids, so every id listed is one a create accepts. System lists (All Visitors, All Converters, Smart lists) are not returned by that call. Credentials resolve as for a create (the project's own connection, or the LF system account when the deployment forces it). Response: `account_id`, `lists` (`id`, `name`, `description`, `scope` verbatim, optional `membership_duration` in days, optional `search_size`), sorted by name ignoring case then id, `list_count`. The Microsoft Advertising account is shared by every foundation, so the route is in the gateway's `marketing-ops-api` rule (`global_marketing_ops`), not `campaign_manager`. **400** "not supported" unless `MICROSOFT_REMARKETING_LISTS_ENABLED` is `"true"` (the read is from the v13 reference and has not been exercised live); **503** on any answer it cannot believe (no `Audiences` array, a null entry, an unusable or repeated id, an entry that is not a remarketing list, more than 5,000 entries, any partial error, a partial-error entry naming no outcome, a key declared twice) with nothing partial; connection defects map as for account discovery. Nothing persisted. |
| GET | `/projects/{projectId}/meta-ads/audience` | `campaign_manager` | JSON | `get-meta-ads-audience` (LFXV2-2665): Meta audience insights over `window` (all seven, default `last_30_days`) **across the campaigns THIS PROJECT owns**, live from `GET /act_{id}/insights` on the connection's ad account with `level=campaign` and a `filtering` of `campaign.id IN` the project's own ids — the account is shared, so every returned row is ALSO checked against that scope and a foreign row fails the read. By default two breakdowns in one `buckets` array discriminated by `dimension`: `age_gender` (Meta's combined `age,gender`; `age` and `gender` set) and `placement` (`publisher_platform,platform_position`; both set). **`dimensions`** (#1003; repeat it, 1 to 3 distinct values of `age_gender`, `placement`, `country`, `region`, `device`, `hour`) reads those instead, in that order; an empty, repeated or unknown value or more than 3, or a query string with an invalid escape, is **400** before any credential is looked up. `country`, `region`, `device` (`device_platform`; Meta does not allow `impression_device` alone) and `hour` (`hourly_stats_aggregated_by_advertiser_time_zone`, the ad account's time zone, summed over the window) set `value`. Each bucket: `impressions`, `clicks`, `cost_micros` (micros of `account_currency`, no FX), `ctr`. **No conversions** — Meta reports them only per action type. Each dimension covers the same traffic: total within one, never across. Breakdown values are returned verbatim when they match a safe charset (a region may be any printable place name, an hour only `HH:00:00 - HH:59:59`); any other value, a malformed or duplicated row, a key repeated anywhere in a response page (exact or case-folded — e.g. `data` twice, `data` and `Data`), an explicit `null` counter (an OMITTED counter is a measured 0), a currency disagreement, more than 20 pages per breakdown, or any upstream failure (transport, 5xx, 429 after retry, 401/403) is **503 with no partial rows**. No Meta campaigns of its own → **200 with empty `buckets`**, Meta not contacted. System scope → **404**; no connection (neither the project's own nor the LF system fallback) → **404**; the project's OWN connection inactive, its credential incomplete or no `act_<digits>` account selected → **400**, but the same defects on the **LF system fallback** connection (a project with no connection of its own) → **500** (`ErrSystemConnectionNotUsable` — only an operator can fix it); a campaign created under another ad account (any, not just all) → **409**; a stored non-canonical campaign id or more than 250 campaigns → **409**. The whole read — every breakdown read, up to 20 sequential pages each, plus any 429 backoff — runs under the orchestrator's `metricsCallTimeout` (20s), the same budget as the Google audience read, so a very large project can **503 consistently** on timeout rather than intermittently. X, Reddit and LinkedIn have their own reads, `/twitter-ads/audience`, `/reddit-ads/audience` and `/linkedin-ads/audience` (below). Microsoft serves age/gender buckets only, through its own report-backed `/microsoft-ads/audience` (below the keyword row); it has no placement breakdown. Not a list endpoint under rule 3. |
| GET | `/projects/{projectId}/twitter-ads/audience` | `campaign_manager` | JSON | `get-twitter-ads-audience` (LFXV2-2665): X Ads audience insights **across the campaigns THIS PROJECT owns** — three segmentations in one `buckets` array discriminated by `dimension`: `age`, `gender`, `platform` (X `segmentation_type` AGE, GENDER, PLATFORMS), each bucket `value` (X's segment name, verbatim when it matches a safe charset), `impressions`, `clicks`, `cost_micros` (X `billed_charge_local_micro`, micros of `account_currency`, no FX) and `ctr` (after summing). **No conversions.** Each dimension covers the same traffic: total within one, never across. **Window**: `today`, `yesterday` or `last_7_days` (default) — the X metrics read's window NAMES, but NOT its instants: this read takes the days on the ad **account's** calendar (its `timezone`), `[start of first day, start of the day after the last)`, while the X campaign metrics read takes them as UTC days, so on a non-UTC account the two cover windows offset by the zone's UTC offset and their totals are not directly comparable; any other window is **400** (`window must be one of: last_7_days, today, yesterday (X Ads reads cover at most 7 days)`; the design enum declares the same subset). An account whose timezone does not start its days on a whole UTC hour (Asia/Kolkata, …) is **409** (X takes whole hours only). **Upstream**: X serves segmented stats ONLY through its asynchronous stats-jobs API (the synchronous `GET stats/accounts/:account_id` takes no `segmentation_type`), so ONE read does `GET accounts/:account_id` (timezone, currency), then one `POST stats/jobs/accounts/:account_id` per segmentation per batch of ≤20 own campaign ids (`entity=CAMPAIGN`, `entity_ids`, `granularity=TOTAL`, `placement=ALL_ON_TWITTER`, `metric_groups=ENGAGEMENT,BILLING`, `segmentation_type`), polls `GET stats/jobs/accounts/:account_id?job_ids=…` and downloads each results file — all inside the orchestrator's 20s `metricsCallTimeout`, nothing persisted. Jobs not finished in time are **503** (retry later; the abandoned jobs expire on X). **Load bound** — each read holds stats-job slots on an ad account that every foundation on it, and the X account monitor, share (X allows 100 concurrent jobs per account): identical concurrent reads (same account, window and scope) share one set of jobs; a successful result is reused for 5 minutes while its window still names the same account-local instants; at most one audience read per ad account runs at a time, and a read waiting behind another past its deadline is **503**; a read reserves its job POSTs' write-pacer slots atomically and refuses with **503** before its first POST when they would not fit the budget; jobs a failed read leaves running count against the account (until X reports them finished, or 60 minutes) — including a create that failed AMBIGUOUSLY (5xx, transport, throttled, or a 2xx with no usable id), charged as an unnamed job that only expires — and a read that would take the account past 12 outstanding audience jobs is **503** before it creates any, keeping most of X's limit for the account monitor; a joined read across the account's midnight is re-run rather than answered with yesterday's window. **Any instance serves the read**: the 12-job outstanding budget (reads in flight on every instance, plus jobs failed reads left running) is kept per ad account in a Postgres ledger every replica shares (`x_stats_job_slots`), reserved before X is contacted, so it holds account-wide at any replica count; the result cache, the shared in-flight read, the one-read-per-account slot and the X write pacer are per instance. When that ledger cannot be asked (no database bound, database unreachable or not answering) the read is **503** (`coordination of X stats jobs is unavailable; retry`) before contacting X (fail closed). Every response is checked with `identityjson` before decoding and every file row must name a campaign of the job that produced it; a foreign row, duplicate key (any level, case-folded), repeated segment, out-of-charset value, malformed counter, int64 overflow, failed job, or any upstream failure (transport, 5xx, 429, 401/403) is **503 with no partial buckets**. Absent/null counters read 0 (X's "no activity"); `all_counters_null: true` flags a dimension whose rows carried no measured counter at all — idle delivery or X's reported all-null segmented-stats defect, which cannot be told apart — so those zeros are not a measurement. No X campaigns of its own → **200 with empty `buckets`** and no `account_currency`, X not contacted. System scope → **404**; no connection (own or LF fallback) → **404**; own connection inactive / credential incomplete / no usable `account_id` → **400**, the same on the **LF system fallback** → **500**; a campaign created under another X account (any) → **409**; a stored id that is not a valid X campaign id, or more than 40 campaigns (a local bound: at most six jobs per read) → **409**. **400 not supported** unless `TWITTER_METRICS_ENABLED` is `"true"` — the flag that gates the X account monitor, which shares this unverified stats-jobs contract (the synchronous X campaign metrics read is not gated). Microsoft, Meta, Reddit and LinkedIn have their own audience reads. Verified only against X's published documentation, not a live account. Not a list endpoint under rule 3. |
| GET | `/projects/{projectId}/reddit-ads/audience` | `campaign_manager` | JSON | `get-reddit-ads-audience` (LFXV2-2665): Reddit Ads audience insights **across the campaigns THIS PROJECT owns** — report breakdowns in one `buckets` array discriminated by `dimension`: by default `gender`, `country`, `community` (the Reddit Ads API v3 report `breakdowns` GENDER, COUNTRY, COMMUNITY — the subreddit), in that order. **`dimensions`** (#863; repeat the parameter) picks 1 to 3 distinct breakdowns instead from `gender`, `country`, `community`, `placement` (PLACEMENT: `FEED`, `COMMENTS_PAGE`), `region` (REGION: a US state or UK country, e.g. `CA`), `dma` (DMA, e.g. `641`), `interest` (INTEREST, e.g. `gaming_v2`), `date` (DATE, #878: a daily trend, one bucket per UTC day of the window that Reddit reported delivery for, oldest first; days with no rows are absent, not zero; the day as `YYYY-MM-DD` in both `value` and `date`), `ad_group` (`AD_GROUP_ID`, #890: one bucket per ad group, `value` the ad group id) or `ad` (`AD_ID`: one bucket per ad, `value` the ad id); buckets are grouped by dimension **in the request's order**. An empty, repeated or unknown value, or more than 3, is **400** (`dimensions must be 1 to 3 distinct values from: community, country, gender (and ad, ad_group, date, dma, interest, placement, region where this deployment enables them)`, or the generated decoder's validation error) before any credential is looked up; `placement`, `region`, `dma` and `interest` are **400 not supported** unless `REDDIT_AUDIENCE_EXTRA_DIMENSIONS_ENABLED` is `"true"`, `date` unless `REDDIT_AUDIENCE_DATE_DIMENSION_ENABLED` is `"true"`, and `ad_group` and `ad` unless `REDDIT_AUDIENCE_AD_DIMENSIONS_ENABLED` is `"true"` (each checked before the scope lookup, independently; the default three are not gated by any). An `ad_group` or `ad` row whose id is missing, `null` or not 1 to 64 ASCII digits fails the read (**503**). A `date` row whose day is missing, `null`, not a real `YYYY-MM-DD` calendar date or outside the window's UTC days is **503** with no partial buckets. Each bucket: `value` (Reddit's value, verbatim when it matches `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$` (gender has its own wider pattern); **absent** when Reddit reported an explicit `null` for the dimension — unattributed traffic, kept so the dimension still totals), `impressions`, `clicks`, `cost_micros` (Reddit `SPEND`, already microcurrency, in the account's own currency, which is not reported; no FX) and `ctr` (after summing). **No age dimension**: Reddit's `breakdowns` enum has no AGE. **No OS dimension**: OS_TYPE is a `breakdowns` member but not a `fields` one, so its value is never echoed onto a row. **No conversions.** Each dimension covers the same traffic: total within one, never across. **Window**: `today`, `last_7_days`, `last_30_days` (default), `this_month`, `last_month` — the Reddit campaign metrics read's UTC ranges; `yesterday`/`last_14_days` are **400**. **Upstream**: one `POST /ad_accounts/{id}/reports` per owned campaign per breakdown (`filter: campaign:id==<id>`, `breakdowns: [CAMPAIGN_ID, <DIM>]`, `fields: [CAMPAIGN_ID, IMPRESSIONS, CLICKS, SPEND, <DIM>]`) — one campaign per request because the single-term filter is the only form verified here (the spec does not say whether repeated terms are OR-ed); at most 3 in flight, pagination followed to 10 pages, all inside the orchestrator's 20s `metricsCallTimeout`, nothing persisted. **At most 8 campaigns** (at most 3 dimensions × 8 = 24 reports, the insight allowance below); more is **409**. Every requested breakdown must load or the read is **503**. **Reporting budget** (per ad account, shared by every replica, sliding 60 s): Reddit documents ONE limit for the reports operation, 60 requests per 60 s, shared by every caller; this service lets ALL its report requests on an account — this read, the Reddit campaign metrics read and the Reddit account monitor — take at most **45** of them, and this read at most **24** of those 45. Every request attempt takes a slot before it is sent, **each page and each 429 retry included**; one that cannot get a slot before the read's deadline sends nothing and the read is **503** (no partial buckets). The ledger is shared in Postgres, so the figures are account-wide at any replica count; when it cannot be asked the attempt is refused and the read is **503** (fail closed, nothing sent). **Identical concurrent reads** (same account, window, UTC day, campaign set and dimension list in order) share one upstream read, and a successful read is reused for **60 s** (never across a UTC midnight); failures are not reused. **Credential by the account monitor's rule** (#705), keyed on the ad account the scope's campaigns record: the project's own connection when it is configured for that account, otherwise the LF system connection when THAT is, otherwise the project's own connection again, so the scope's campaigns are **409** as created under another ad account (with no connection of its own, **404**: the LF system connection serves only its own account, refused before Reddit is contacted), bound account only; a scope whose campaigns record **two or more** ad accounts → **409** before any credential is looked up, whatever their order; a campaign created under another ad account (any), a campaign that **does not record** which ad account it was created under (rows written before `accountId` was stored — Reddit ids are unique only per account, so such a row cannot prove it names the same campaign on the connected account; remedy: re-dispatch), or a stored id that is not a valid Reddit campaign id → **409**, before Reddit is contacted; own connection inactive / credential incomplete / no `account_id` → **400**. Every response body is checked with `identityjson` before decoding and every row must name the requested campaign; a foreign row, duplicate key (any level, case-folded), repeated breakdown value, missing breakdown key, out-of-charset value, a missing **or explicit `null`** counter (never read as 0), a negative or non-integer counter, clicks without impressions, int64 overflow, more than 10 pages, or any upstream failure (transport, 5xx, 429 after retry, 401/403) is **503 with no partial buckets** and no upstream text. No Reddit campaigns of its own → **200 with empty `buckets`**, Reddit not contacted. System scope → **404**. **400 not supported** unless `REDDIT_METRICS_ENABLED` is `"true"` (the reporting contract is matched to Reddit's published OpenAPI document but unexercised against a live account). Not a list endpoint under rule 3. See [audience-insights-reddit](knowledge/architecture/audience-insights-reddit.md). |
| GET | `/projects/{projectId}/linkedin-ads/audience` | `campaign_manager` | JSON | `get-linkedin-ads-audience` (LFXV2-2665): LinkedIn **professional demographics** **across the campaigns THIS PROJECT owns**, live from LinkedIn's Ad Analytics API — five pivots in one `buckets` array discriminated by `dimension`: `job_function` (`MEMBER_JOB_FUNCTION`), `seniority` (`MEMBER_SENIORITY`), `industry` (`MEMBER_INDUSTRY`), `company_size` (`MEMBER_COMPANY_SIZE`), `country` (`MEMBER_COUNTRY_V2`); each bucket carries `value` — LinkedIn's pivot value **verbatim, a URN** (`urn:li:function:8`, `urn:li:seniority:5`, `urn:li:industry:4`, `urn:li:geo:103644278`; company-size values as LinkedIn reports them), never replaced by a name — plus optional `value_name` (#887): LinkedIn's display name for an **industry or country** value (`"Software Development"`, `"United States"`), looked up after the read succeeds with `GET /rest/adTargetingEntities?q=urns&urns=List(<encoded URNs>)&queryVersion=QUERY_USES_URNS` (LinkedIn's default locale, en_US; 50 URNs per request, sent once, 3 s cap), cached per URN for 6 hours (4096 entries; a URN LinkedIn does not name is cached as unnamed for 30 minutes). **Gated by `LINKEDIN_ADS_AUDIENCE_VALUE_NAMES_ENABLED`** (default `"false"`; only exactly `"true"` enables it): off, no lookup and no `value_name`. Absent on `job_function`, `seniority` and `company_size` buckets, when LinkedIn does not name the URN, and when the lookup fails — a failed lookup is logged and **never fails the read**. Also `impressions`, `clicks`, `cost_micros` (`costInLocalCurrency` × 10⁶, in micros of the ad account's own currency named by `account_currency` — the unit the LinkedIn metrics read and account monitor report, #821) and `account_currency` (ISO 4217; absent when LinkedIn was not contacted or the account's currency could not be read) and `ctr` (after summing). No conversions. Each dimension covers the same traffic: total within one, never across. **`approximate` is always `true`**: LinkedIn documents professional-demographic metrics as approximate (member privacy), drops values with fewer than 3 events, withholds values for ads reaching too few members, keeps only the top 100 values per creative per day, does not adjust demographic cost for over-delivery, and delays demographics 12–24 hours — so a dimension's total sits **below** the campaigns' own totals and must never be reconciled against the LinkedIn campaign metrics read (`GET .../briefs/{briefId}/campaigns/{id}/metrics`). **Window**: `today`, `last_7_days`, `last_30_days` (default), `this_month`, `last_month` — the LinkedIn metrics read's explicit UTC `dateRange` mapping; `yesterday` and `last_14_days` are **400** (`window must be one of: last_30_days, last_7_days, last_month, this_month, today`), as on that read. **Upstream**: LinkedIn serves `MEMBER_*` pivots only through the single-pivot Analytics finder (the multi-pivot Statistics finder's documented `pivots` enum lists none), so ONE read issues one `GET /adAnalytics?q=analytics&pivot=MEMBER_…&timeGranularity=ALL&dateRange=(start:(…),end:(…))&campaigns=List(urn:li:sponsoredCampaign:<one id>)&accounts=List(urn:li:sponsoredAccount:<bound account>)&fields=impressions,clicks,costInLocalCurrency,pivotValues` **per (pivot, campaign)** — at most 5 × 10 = 50 requests, 5 in flight at a time, single attempt each (a 429 is **503**, not retried; the first failure cancels the rest), all under the orchestrator's 20s `metricsCallTimeout` — and sums the per-campaign answers per value. Campaign attribution comes from the request (one campaign URN each, intersected with the bound account, since LinkedIn campaign ids are unique only within an ad account and one token can reach several): an Analytics element carries only the demographic value, so each must carry exactly ONE `pivotValue` of the pivot's URN type and never a campaign URN; that LinkedIn honoured the facets cannot be checked from the answer. Every response is checked with `identityjson` on the raw bytes before decoding; a value repeated within one answer, a campaign URN or wrong URN type as the value, an out-of-charset value, explicit-`null` or non-integer/negative counter (an **absent** counter reads 0; an explicit `null` is not a 0), clicks with zero impressions, malformed `costInLocalCurrency`, int64 overflow, a `next` paging link, a response at LinkedIn's documented 15,000-element ceiling, or any upstream failure (transport, 5xx, 429, 403) is **503 with no partial buckets** and fixed text (no upstream content). **Trust boundary** (#581): the one account the scope's campaigns record, read with the project's own connection when it is bound to that account, otherwise with the LF system credential (its default account or a grant). **404** when the project has no LinkedIn connection of its own and there is no LF system row, and for a project that disconnected its own connection when its campaigns record no account or one the system row cannot serve (an unusable row is never a 404: see the 400 and 500 below). **409** when any campaign in scope was created under a different LinkedIn ad account than the one the serving connection reads (the mixed case included, and a project that never had a connection of its own whose campaigns record an account the system row neither defaults to nor grants), when the LF system credential serves the read and any campaign in scope records no creation account (a `ConflictError` with no `reason`; `ErrCampaignProvenanceUnknown` is only the internal sentinel), when a stored id is not a canonical LinkedIn campaign id, or when the project owns more than **10** distinct LinkedIn campaigns (a local bound on request count — 50 per read — not a LinkedIn limit). Own connection inactive / credential incomplete / no `account_id` / token expired (401) → **400**; the same defects on the LF system row, including a project with no connection of its own and an unusable system row → **500** (operator-owned). No LinkedIn campaigns of its own → **200 with empty `buckets`**, LinkedIn not contacted. System scope → **404**. **Not gated**: LinkedIn has no metrics feature flag (its metrics read and account monitor are not gated either). Verified only against LinkedIn's published documentation (ads-reporting, ads-reporting-schema, urn-resolution on learn.microsoft.com), not a live account. Not a list endpoint under rule 3. See [linkedin-audience-insights](knowledge/architecture/linkedin-audience-insights.md). |
| GET | `/projects/{projectId}/linkedin-ads/audiences` | `global_marketing_ops` | JSON | `list-linkedin-ads-audiences` (#552): the **ad segments** (matched and retargeting audiences) on the LinkedIn ad account a create for this project uses, live from `GET /rest/adSegments?q=accounts&accounts=List(urn:li:sponsoredAccount:<a>)`, for picking `linkedInConfig.targeting` `audienceMatchingSegments` / `dynamicSegments`. Each entry: `id`, `urn` (`urn:li:adSegment:<id>`, the form targeting takes), `name`, `type` (AdSegmentType, verbatim), `status`, `facet` (`dynamicSegments` for RETARGETING; `audienceMatchingSegments` for BULK, MARKET_AUTOMATION and BUSINESS_OBJECTIVE_BASED_AUDIENCE; absent for any other type) and `approximate_member_count` (absent when LinkedIn sent none). EXPIRED and FAILED segments are left out; BUILDING, UPDATING and ARCHIVED are listed with their status. Sorted by name, ignoring case; `truncated` is always `false` (kept for parity with the Google picker; the read fails rather than truncates). Credentials resolve as for a create (the project's own connection, or the LF system account), so the ids are on the account the create uses; that account is every unconnected project's fallback, which is why the route is gated on `global_marketing_ops` (gateway `marketing-ops-api` rule), not `campaign_manager`. Paged 100 at a time and never truncated: more than 1000 segments, a page repeating an earlier one, or a segment that names another account is **503** (the account check applies when LinkedIn returns the optional `account` field; otherwise the request's own account filter is the scoping). **400** for an unusable connection, as account discovery answers. A pure read. **`account_id` (optional, `^[0-9]+$`, #581)** names the account to list instead of the one a create uses: that account itself, or, while `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is exactly `"true"`, one of the LF system account's operator-installed grants (the accounts `linkedInConfig.adAccountId` may name), read with the system credential scoped to the grant; any other account is **400** (`ErrAccountNotManagedByConnection`) with no LinkedIn call. |
| GET | `/projects/{projectId}/linkedin-ads/lead-forms` | `global_marketing_ops` | JSON | `list-linkedin-ads-lead-forms` (#664): the **Lead Gen Forms** on the LinkedIn ad account a create for this project uses, live from `GET /rest/leadForms?q=owner&owner=(sponsoredAccount:urn:li:sponsoredAccount:<a>)`, for picking `linkedInConfig.leadGenForm`. Each entry: `id` (the form `leadGenForm` takes), `urn` (`urn:li:adForm:<id>`, the creative's `leadgenCallToAction` destination), `name` and `state` (`DRAFT` or `PUBLISHED`). Archived forms are left out; a form of any other owner fails the read with 503. Sorted by name ignoring case, then id. **400** unless `LINKEDIN_ADS_LEAD_GEN_ENABLED` is exactly `"true"`, before any credential is resolved. Resolution, gating, paging, `account_id` and errors as for `/linkedin-ads/conversions`. A pure read. |
| GET | `/projects/{projectId}/linkedin-ads/campaign-groups` | `global_marketing_ops` | JSON | `list-linkedin-ads-campaign-groups` (#1066): the ACTIVE, PAUSED and DRAFT **campaign groups** on the ad account a create uses, for picking `linkedInConfig.campaignGroupId`. Each entry: `id`, `urn`, `name`, `status`, and `start` / `end` (RFC 3339; no `end` = none). Sorted by name, then id. **400** unless `LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED` is `"true"`. Otherwise as `/linkedin-ads/lead-forms`. A pure read. |
| POST | `/projects/{projectId}/linkedin-ads/lead-form-drafts` | `global_marketing_ops` | JSON | `create-linkedin-ads-lead-form` (#1067): **builds** a DRAFT Lead Gen Form on the account `/linkedin-ads/lead-forms` reads, with `POST /rest/leadForms` (`rw_ads`), for `linkedInConfig.leadGenForm`. Requires an https `privacy_policy_url`; every field is checked against LinkedIn's documented limits first (see the design). 201 `{account_id, id, urn, name, state}`. Sent once: 503 means the form may exist. Role checked at the gateway (`marketing-ops-write-api`) and in the service. **400** unless `LINKEDIN_ADS_LEAD_FORM_CREATE_ENABLED` is `"true"`. |
| POST | `/projects/{projectId}/linkedin-ads/conversion-rules` | `global_marketing_ops` | JSON | `create-linkedin-ads-conversion-rule` (#1073): **creates** a conversion rule on the account `/linkedin-ads/conversions` reads, with `POST /rest/conversions`, for `linkedInConfig.conversions`. Type, attribution, 1/7/30-day windows, value vs `value_type` and the account currency, and URL rules are checked first. 201 `{account_id, id, urn, name, type, enabled}`. Sent once: 503 means the rule may exist. Role checked at the gateway and in the service. **400** unless `LINKEDIN_ADS_CONVERSION_CREATE_ENABLED` is `"true"`. |
| GET | `/projects/{projectId}/linkedin-ads/conversions` | `global_marketing_ops` | JSON | `list-linkedin-ads-conversions` (#552): the **conversion rules** on the LinkedIn ad account a create for this project uses, live from `GET /rest/conversions?q=account&account=urn:li:sponsoredAccount:<a>`, for picking `linkedInConfig.conversions`. Each entry: `id` (the form `conversions` takes), `urn` (`urn:lla:llaPartnerConversion:<id>`), `name`, `type` and `enabled` (false when LinkedIn did not say). Disabled rules are listed. Sorted by name, ignoring case. Resolution, gating, paging and errors as for `/linkedin-ads/audiences`. A pure read. **`account_id` (optional, `^[0-9]+$`, #581)** names the account to list instead of the one a create uses: that account itself, or, while `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is exactly `"true"`, one of the LF system account's operator-installed grants (the accounts `linkedInConfig.adAccountId` may name), read with the system credential scoped to the grant; any other account is **400** (`ErrAccountNotManagedByConnection`) with no LinkedIn call. |
| GET | `/projects/{projectId}/linkedin-ads/create-account` | `campaign_manager` | JSON | `get-linkedin-ads-create-account` (#581): the **LinkedIn ad account and organization a create for the project actually uses**, so the Implement tab shows the real account rather than a list the create ignores. Resolved exactly as a create resolves (`creds.resolve`): the project's own LinkedIn connection, else the LF system connection (also for every project while `LFX_FORCE_SYSTEM_ADS_ACCOUNT` is on). Returns `{account_id, org_id, label, source: "project"\|"system", status, account_selection_enabled, selectable_accounts: [{account_id, org_id, label, default}]}`: `account_id`/`org_id` are what a create without `linkedInConfig.adAccountId` sends to, `status` is the resolved connection's stored status (a create is refused unless `active`), and `selectable_accounts` lists what `adAccountId` may name — only the default unless `source` is `system` and `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is exactly `"true"`, when the system account's grants (each with the org it pins) follow it; naming an account while the flag is on also needs `global_marketing_ops`. A database read of stored, non-secret ids: **nothing is sent to LinkedIn**, so it says nothing about billing holds or serving state. `404` when neither the project nor the LF system account has a LinkedIn connection, or the project disconnected its own; `500` for an unusable LF system connection. A pure read. |
| GET | `/projects/{projectId}/linkedin-ads/adoptable-campaigns?account_id=` | `global_marketing_ops` | JSON | `list-linkedin-ads-adoptable-campaigns` (#581): the **ACTIVE and PAUSED campaigns** in `account_id` — the LF system LinkedIn connection's default account or one of its grants (required, bare digits) — read through the LF system connection whatever connection the project has, as candidates for `POST .../campaigns/adopt` with `account_id`. Returns `{account_id, campaigns: [{id, name, status, recorded_in_project}], adoptable_count}`; `recorded_in_project` is true when this project already holds a live row for the campaign (a campaign bound in another project still answers `409` on adopt). One paged campaign-list read (100 per page, up to 50 pages), no analytics. Gated on `global_marketing_ops` by the `marketing-ops-api` rule, because it lists every foundation's campaigns in the account. `400` unless `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is exactly `"true"`, and for an account the system row does not address (nothing is sent); `500` for a missing or unusable LF system connection, including an expired or revoked LF system token or a rejected LF application credential, or the LF row's credential cannot be decrypted (only an operator can repair the LF row); `503` when LinkedIn could not be read transiently or answered a page it cannot trust. A pure read. |
| GET | `/projects/{projectId}/linkedin-ads/targeting-entities` | `campaign_manager` | JSON | `search-linkedin-ads-targeting-entities` (#585): **typeahead over LinkedIn's targeting taxonomy**, for picking `linkedInConfig.targeting` values and `linkedInConfig.geoTargets` by name instead of pasting URNs. Live from `GET /rest/adTargetingEntities?q=typeahead&facet=urn:li:adTargetingFacet:<facet>&query=<text>&queryVersion=QUERY_USES_URNS` (LinkedIn-Version 202611; LinkedIn's default locale, en_US). `facet` (required) is one of `skills`, `groups`, `titles`, `interests`, `industries`, `employers`, `schools`, `degrees`, `fieldsOfStudy`, `titlesPast`, `employersPast`, `followedCompanies` (the `linkedInConfig.targeting` keys LinkedIn's typeahead finder serves; the last six, #1015, whatever their flag), `memberBehaviors`, `buyerGroups`, `companyCategory`, `growthRate` (#1047, whatever their flag: served instead by `GET /rest/adTargetingEntities?q=adTargetingFacet&facet=…&queryVersion=QUERY_USES_URNS`, the whole list, at most 500 entries, `isTargetable: false` dropped, read once per facet per 6 hours; an optional `query` filters it by name without calling LinkedIn) or `locations` (for `geoTargets`); `seniorities`, `jobFunctions`, `staffCountRanges` and `interfaceLocales` are short fixed lists LinkedIn serves only by its `adTargetingFacet` finder, and the segment facets come from `/linkedin-ads/audiences`. `query` (required, except for the list facets of #1047, where it is optional and filters the list; see LinkedInConfig targeting) is 2-100 characters with no control characters; the limits apply to the value as sent (the decoder's `minLength`/`maxLength`/`pattern`), and the value trimmed of surrounding space must still be at least 2 characters (checked by the service, which also refuses invalid UTF-8); it is never logged or echoed. Callers should debounce: every distinct query is an `adTargetingEntities` call on the shared LF token's rate limit, and the cache serves only a repeated identical search, not each new prefix. Returns `{"facet":"skills","entities":[{"urn":"urn:li:skill:17","name":"Kubernetes"}],"entity_count":1}`: matches in LinkedIn's order (relevance, for a typeahead facet), de-duplicated by `urn`, only URNs of the shape a create accepts for the facet (`ValidateTargeting`'s patterns; `urn:li:geo:<n>` for `locations`, whose `name` is the `label` of the `geoTargets` entry). Empty `entities` when nothing matches. Gated on `campaign_manager`, unlike the two account pickers above: the answer is LinkedIn's own taxonomy, the same for every token, and names nothing any ad account holds. Credentials resolve as for a create (the project's own connection, else the LF system account, or the LF account when forced); no ad account need be selected. Typeahead answers are cached per facet and case-folded query (a list facet per facet) for 6 hours (2048 entries) after resolution; the upstream call is bounded at 10 s and sent once (a 429 is not retried in-call). 400 for an unknown facet or bad query, 404 with no connection and no LF fallback, 400/500 for an unusable project/LF connection, 503 for any LinkedIn failure (429 included). A pure read. |
| POST | `/projects/{projectId}/linkedin-ads/audience-forecast` | `campaign_manager`; ad segment facets, and `bid_pricing.ad_account_id` while `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is on, also `global_marketing_ops` (403) | JSON | `forecast-linkedin-ads-audience` (#985): **audience size before create**. Body `geo_targets` (urn:li:geo ids), `targeting`, optional `location_facet`, `employer_exclusions`, all as `linkedInConfig` takes them and checked by the create's pre-flight (400 with its sentence); unknown or repeated keys and a null `location_facet` are refused. One `GET /rest/audienceCounts?q=targetingCriteriaV2`. Answers `below_minimum`, `minimum_audience` (300) and `audience_count`, absent when under 300. Behind `LINKEDIN_ADS_AUDIENCE_FORECAST_ENABLED` (400 while off). Optional `bid_pricing` (#1005, `LINKEDIN_ADS_SUGGESTED_BID_ENABLED`) adds one `adBudgetPricing` call and answers `bid_pricing` (suggested bid, bid and daily budget limits). A pure read. |
| GET | `/projects/{projectId}/reddit-ads/keywords` | `campaign_manager` | JSON | `get-reddit-ads-keywords` (LFXV2-2665): Reddit Ads keyword performance **across the campaigns THIS PROJECT owns**, from the Reddit Ads API v3 report breakdown `KEYWORD` — one row per (`campaign_id`, `text`) with `impressions`, `clicks`, `cost_micros` (Reddit `SPEND`, already microcurrency, account currency, no FX) and `ctr` (a fraction): the Microsoft/Google keyword row's counters, ranked by impressions (then `campaign_id`, then `text`) and **capped at 50** (`truncated`). `campaign_id` is Reddit's id (map it with `/reddit-ads/campaign-ref`). `text` is Reddit's `keyword` value verbatim ("The keyword for the ad." in the spec; phrases, punctuation and non-ASCII kept; at most 200 characters, counted as Unicode code points like the removal's `MaxLength(200)`, not bytes); **absent** when Reddit reported an explicit `null` (delivery attributed to no keyword, e.g. community or interest targeting). **Read-only**: Reddit's report carries no keyword id, match type or status, so a row addresses no action — Reddit keywords are acted on through `get-keyword-targeting` / `remove-keyword-targeting` (by exact text, on one campaign's ad group), and the report text has not been verified to equal the targeting entry byte for byte. **No conversions.** **Window**, **trust boundary**, **bounds** and **failures** are the `/reddit-ads/audience` row's, through the same shared report reader: one `POST /ad_accounts/{id}/reports` per owned campaign (`filter: campaign:id==<id>`, `breakdowns: [KEYWORD]`, `fields: [CAMPAIGN_ID, IMPRESSIONS, CLICKS, SPEND, KEYWORD]`), at most 8 campaigns (**409** `this project has more campaigns on the platform than one keyword report can be scoped to`), the audience read's credential rule (#705: the connection configured for the account the scope records, the project's own first, else the LF system connection, else the project's own again (**409**, campaigns under another account), **404** with no connection of its own; campaigns recording two or more ad accounts **409** before any credential is looked up), bound account only, campaign under another account, campaign that does not record its creating account (re-dispatch) or invalid stored id **409** before Reddit is contacted, every request attempt (each page, each 429 retry) taking a slot in the ad account's reporting budget (shared by every replica; fail closed) — this read shares the audience read's 24-of-45 insight allowance — or failing whole with **503**, identical concurrent reads sharing one upstream read and a success reused for 60 s within the UTC day, fail-closed decode (duplicate keys, missing **or `null`** counter, foreign row, missing `keyword` key, blank / over-long (more than 200 characters) / control-character / invisible-formatting (Unicode Cf, e.g. zero-width or bidi controls) / line- or paragraph-separator / `<` `>` keyword, repeated keyword per campaign, page cap, upstream failure) → **503** with no partial rows and no upstream text. No Reddit campaigns of its own → **200 with empty `rows`**, Reddit not contacted. **400 not supported** unless `REDDIT_METRICS_ENABLED` is `"true"`. Not a list endpoint under rule 3. See [keyword-performance-reddit](knowledge/architecture/keyword-performance-reddit.md). |
| GET | `/projects/{projectId}/meta-ads/lead-forms` | `global_marketing_ops` | JSON | `list-meta-lead-forms` (#550): the Instant Forms of the Facebook Page on the Meta connection a create for this project uses, live from `GET /{page_id}/leadgen_forms?fields=id,name,status&limit=100` following the opaque `after` cursor, for picking `metaConfig.leadFormId`. Response: `page_id`, `forms` (`id` — what `leadFormId` takes, `name`, `status` verbatim: ACTIVE, ARCHIVED, DELETED, DRAFT, …; only ACTIVE passes a create), sorted by name ignoring case then id, and `form_count`. All or nothing: a row without a numeric id or a status token, a repeated form, a next page without a cursor or a repeated cursor fails the read, and more than 1000 forms fails it with `503` rather than truncating. Credentials and the Page resolve as for a create. The forms belong to the Page of the shared LF connection for every project without its own, so the route is in the gateway's `marketing-ops-api` rule (`global_marketing_ops`). **400** unless `META_LEAD_FORMS_ENABLED` is `"true"` (the flag that gates `leadFormId`); `404` no Meta connection anywhere; `400` the project's own connection unusable or without a `page_id`; `500` the LF system row unusable or the credentials undecryptable; `503` Meta unreachable, a refusal (the reference documents only POST on this edge; reading it may need a Page token with `pages_manage_ads` and `leads_retrieval`), or an answer it cannot believe. Nothing persisted; 30-second budget. |
| POST | `/projects/{projectId}/meta-ads/lead-form-creations` | `global_marketing_ops` | JSON | `create-meta-ads-lead-form` (#1149): **builds** an Instant Form on the Facebook Page of the connection a create for this project uses, with `POST /{page_id}/leadgen_forms`, for `metaConfig.leadFormId`. The form is **live at once** (Meta has no draft mode) and can be archived but never edited or deleted. Requires an https `privacy_policy_url` and at least one contact field; consent boxes are always unticked; the form is always hidden from people the ad did not target. An unknown, repeated or null field is a 400. Every field is checked first (limits in the design; all but the 70-character link text are this service's caps, not Meta's). The connection's credential reads the Page's access token (`GET /{page_id}?fields=id,access_token,leadgen_tos_accepted`), which is used for the one POST and never kept or shown. 201 `{page_id, id, name}`. Sent once: **503** saying the form may exist means check `list-meta-lead-forms` first; a 503 or 400 saying no form was created means nothing was sent or Meta refused it (only Meta's status and codes are given). **400** too when the Page has not accepted Meta's lead ads terms or no Page token is given (the connection's user needs the ADVERTISE task). Role checked at the gateway (`marketing-ops-write-api`) and in the service (403, or 503 when it cannot be checked). **400** unless `META_LEAD_FORM_CREATE_ENABLED` is `"true"`. From Meta's docs, never run live. |
| GET | `/projects/{projectId}/meta-ads/publisher-block-lists` | `global_marketing_ops` | JSON | `list-meta-publisher-block-lists` (#835): the Publisher Block Lists of the Meta ad account a Meta create for this project uses, live from `GET /act_{id}/publisher_block_lists?fields=id,name&limit=100` following the opaque `after` cursor, for picking `metaConfig.brandSafety.excludedPublisherListIds`. Credentials resolve as for a create. Response: `account_id`, `block_lists` (`id` — what `excludedPublisherListIds` takes; `name`, empty when Meta sent none), `block_list_count`; sorted by name ignoring case, then id. All or nothing: a row without a numeric id, a repeated list, a next page without a cursor or a repeated cursor fails the read, and more than 500 lists fails it with `503` rather than truncating. Gated on `global_marketing_ops` because the shared LF Meta ad account lists every foundation's block lists. **400** unless `META_BRAND_SAFETY_ENABLED` is exactly `"true"`; `404` no Meta connection anywhere; `400` the project's own connection unusable or without an ad account; `500` the LF system row unusable or the credentials undecryptable; `503` Meta unreachable, a refusal, or an answer it cannot believe. Nothing persisted; 30-second budget. |
| GET | `/projects/{projectId}/meta-ads/spending-limit` | `global_marketing_ops` | JSON | `get-meta-account-spending-limit` (#1036): the spending limit of the Meta ad account a Meta create for this project uses, live from `GET /act_{id}?fields=id,currency,spend_cap,amount_spent`. Response: `account_id`, `currency`, `amount_spent` (towards the limit; without one, the account's total spend), and `spending_limit` and `amount_remaining` (never below 0), both absent when the account has no limit. Amounts are in whole units of the account's currency. At the limit Meta stops every campaign on the account; it can only be changed in Meta Ads Manager. Credentials resolve as for a create. Gated on `global_marketing_ops` because the shared LF Meta ad account's figures cover every foundation's campaigns. `404` no Meta connection anywhere; `400` the project's own connection unusable or without an ad account; `500` the LF system row unusable or the credentials undecryptable; `503` Meta unreachable, a refusal, or an answer it cannot use (another account, no spend, a currency this service does not convert). Nothing persisted; 30-second budget. |
| GET | `/projects/{projectId}/meta-ads/pixels` | `global_marketing_ops` | JSON | `list-meta-pixels` (#834): the pixels of the Meta ad account a Meta create for this project uses, live from `GET /act_{id}/adspixels?fields=id,name,last_fired_time&limit=100` following the opaque `after` cursor, for picking `metaConfig.pixelId`. Credentials resolve as for a create (the project's own connection, else the LF system one). Response: `account_id`, `pixels` (`id` — what `metaConfig.pixelId` takes; `name`, empty when Meta sent none; `last_fired_time`, RFC 3339 UTC, absent for a pixel that never fired), `pixel_count`; sorted by name ignoring case, then id. All or nothing: more than 500 pixels, a malformed row or broken paging is a 503 rather than a partial list. Gated on `global_marketing_ops` because the shared LF Meta ad account lists every foundation's pixels. No flag; a pure read. |
| GET | `/projects/{projectId}/meta-ads/instagram-accounts` | `global_marketing_ops` | JSON | `list-meta-instagram-accounts` (#1130): the Instagram accounts of the Meta ad account a Meta create for this project uses, live from `GET /act_{id}/instagram_accounts?fields=id,username&limit=100` following the opaque `after` cursor, for picking `metaConfig.instagramUserId`. Credentials resolve as for a create (the project's own connection, else the LF system one). Response: `account_id`, `instagram_accounts` (`id` — what `instagramUserId` takes; `username`, empty when Meta sent none), `instagram_account_count`; sorted by username ignoring case, then id. Not verified against a live account; an account connected only to the Facebook Page may be missing. All or nothing: more than 500 accounts, a row without a numeric id, or broken paging is a 503 rather than a partial list. Gated on `global_marketing_ops` because the shared LF Meta ad account lists every foundation's Instagram accounts. No flag; a pure read. |
| GET | `/projects/{projectId}/meta-ads/custom-conversions` | `global_marketing_ops` | JSON | `list-meta-custom-conversions` (#1138): the custom conversions of the Meta ad account a Meta create for this project uses, live from `GET /act_{id}/customconversions?fields=id,name,custom_event_type,pixel{id},last_fired_time,is_archived,is_unavailable&limit=100` following the opaque `after` cursor. Credentials resolve as for a create (the project's own connection, else the LF system one). Response: `account_id`, `custom_conversions` (`id`; `name`, empty when Meta sent none; `custom_event_type`, Meta's value even when this service does not know it, absent when Meta sent none or not an upper-case token of at most 64 characters; `pixel_id`, absent when Meta sent no pixel; `last_fired_time`, RFC 3339 UTC, absent when Meta reported none; `is_archived` and `is_unavailable`, each absent when Meta did not say, which is unknown, not false), `custom_conversion_count`; sorted by name ignoring case, then id. Archived and unavailable custom conversions are listed with their state. Not verified against a live account. All or nothing: more than 500 custom conversions, a malformed row or broken paging is a 503 rather than a partial list. Gated on `global_marketing_ops` because the shared LF Meta ad account lists every foundation's custom conversions. No flag; a pure read. |
| GET | `/projects/{projectId}/meta-ads/pages` | `global_marketing_ops` | JSON | `list-meta-pages` (#1148): the Facebook Pages Meta reports for the ad account a Meta create for this project uses, live from `GET /act_{id}/promote_pages?fields=id,name,is_published&limit=100` following the opaque `after` cursor. Credentials resolve as for a create (the project's own connection, else the LF system one). Response: `account_id`, `page_id` (the connection's Page; absent when it has none), `pages` (`id`; `name`, empty when Meta sent none; `is_published`, absent when Meta did not report it, which means unknown, not false; `connected`, true for the connection's Page), `page_count`; sorted by name ignoring case, then id. A `page_id` with no `connected` row is a connected Page Meta did not list. An unpublished Page is listed with its state. Taken from Meta's reference and not verified against a live account; the reference does not say whether unpublished Pages are included. All or nothing: more than 500 Pages, a row without a numeric id, or broken paging is a 503 rather than a partial list. Page access tokens are never requested or returned. Gated on `global_marketing_ops` because the shared LF Meta ad account lists every foundation's Pages. No flag; a pure read. |
| GET | `/projects/{projectId}/meta-ads/targeting-search` | `campaign_manager` | JSON | `search-meta-targeting-options` (#550): Meta's targeting taxonomy by name, for picking `metaConfig.targeting.interests` / `behaviors` / `workPositions` / `locales` / `regions` / `cities` / `zips`. Required `type` (`interest` → `GET /search?type=adinterest&q=&limit=50`; `behavior` → `GET /search?type=adTargetingCategory&class=behaviors`, which Meta serves as one browse of the whole class, so the options whose name contains the query, ignoring case, are kept; `work_position` → `GET /search?type=adworkposition&q=&limit=50`; `locale` → `GET /search?type=adlocale&q=&limit=50`; `location` → `GET /search?type=adgeolocation&q=&location_types=["region","city"]&limit=50`, regions and cities only; `postal_code` → the same with `location_types=["zip"]`, for `zips`) and `query` (2–100 characters as sent, at least 2 after trimming, no control characters; callers should debounce). Response: `type`, `options` (`id` — what the matching targeting list takes, `name`, optional `path`, `description` (a work position's subtext), `audience_size_lower_bound` / `audience_size_upper_bound` (interests, behaviors; Meta's negative "not computed" reads as absent), `coverage` (work positions), and for `location` only `location_type` (`region` → `regions`, `city` → `cities`), `country_code` and `region` (a city's region name); for `postal_code` also `country_code`, `region` and, as `description`, its main city), de-duplicated by id (for `location`, by `location_type` and id: a region and a city may share a key, so a picker must key on both), at most 50, and `option_count`. A `locale`, `location` or `postal_code` row is read by Meta's `key`: a locale's key comes back as a decimal string, which `locales` takes as an integer. A `postal_code` row is kept only when its type is `zip` and its key is one `zips` takes, like `US:94304`. For every other type, rows without a numeric id are dropped; rows without a name always are, and so are a locale or location key that is not a positive whole number without a leading zero (what create takes) and a location that is not a region or a city (counted in a log line that never carries the query). Meta's taxonomy names no ad account resource, so it is a `campaign_manager` read (gateway `project-api` rule), and credentials resolve as for a create, the LF system account included; no ad account need be selected. Cached up to an hour by type and query (behaviors by type). The request is sent once: a throttle answers `503` without a retry. **400** unless `META_TARGETING_SEARCH_ENABLED` is `"true"`, and for a bad `type` or `query`; `404` no Meta connection anywhere; `400`/`500` connection defects as for the other Meta reads; `503` Meta unreachable, throttling or an answer without `data`. The query is never logged or echoed. Nothing persisted; 10-second budget. |
| POST | `/projects/{projectId}/meta-ads/audience-estimate` | `campaign_manager`; `targeting.customAudiences`, `targeting.excludedCustomAudiences`, `leadFormId`, `customConversionId`, `brandSafety.excludedPublisherListIds` and the `pixelId` of `leads` with a `conversionEvent` (and of `conversions` while `META_CONVERSIONS_PIXEL_ROLE_ENABLED` is on) also `global_marketing_ops` (403; 503 when the role cannot be checked) | JSON | `estimate-meta-ads-audience` (#1128): **audience size before create**. Body `metaConfig`, the create's own object, checked and built by the create's code: a refusal is the create's 400, an option whose create flag is off included. Only the fields that decide the audience are used (`geoTargets`, `targeting`, `placements`, `advantagePlacements`, `objective`, `optimizationGoal`, `pixelId`, `conversionEvent`, `customConversionId`, `leadFormId`, `specialAdCategories`, `specialAdCategoryCountries`, `brandSafety`), but a field of the wrong type anywhere is a 400, and so is a repeated key or any key beside `metaConfig`. The EU DSA disclosures are not required. The create's validation reads run, then one `GET /act_<id>/delivery_estimate`. Answers `account_id`, `status`, `countries` (the whole countries targeted, so a dropped or defaulted one shows) and, only when `status` is `available`, `audience_size_lower_bound` and `audience_size_upper_bound` (people active in the past month). `not_ready`: Meta is still filling the audience, ask again later. `unavailable`: Meta gives no size, which does not mean nobody matches. An answer that is neither is a 503, never a 0. Credentials resolve as for a create. Behind `META_AUDIENCE_ESTIMATE_ENABLED` (400 while off). A pure read; 30-second budget. |
| GET | `/projects/{projectId}/reddit-ads/custom-audiences` | `global_marketing_ops` | JSON | `list-reddit-ads-custom-audiences` (#549): the custom audiences on the Reddit ad account a Reddit create for this project uses, for the `redditConfig.customAudienceIds` / `excludedCustomAudienceIds` picker. Live from Reddit Ads API v3 `GET /ad_accounts/{ad_account_id}/custom_audiences`, following `pagination.next_url` (same origin and resource only) for at most 10 pages, with `truncated` set when more remained. Credentials resolve as for a create (the project's own connection, or the LF system account when the deployment forces it). Response: `account_id`, `audiences` (`id`, `name`, `type`, `status` verbatim, optional `size_lower` / `size_upper`), sorted by name ignoring case then id, `audience_count`, `truncated`. Every status is listed, so a picker can show why an audience is not usable yet. The Reddit ad account is shared by every foundation, so the route is in the gateway's `marketing-ops-api` rule (`global_marketing_ops`), not `campaign_manager`. **400** "not supported" unless `REDDIT_CUSTOM_AUDIENCES_ENABLED` is `"true"` (the shape is from Reddit's public OpenAPI document and has not been exercised live); **503** on any answer it cannot believe (no data list, an unusable or repeated id) with nothing partial; connection defects map as for account discovery. Nothing persisted. |
| GET | `/projects/{projectId}/reddit-ads/pixels` | `global_marketing_ops` | JSON | `list-reddit-ads-pixels` (#549 gap 10): the conversion pixels on the Reddit ad account a Reddit create for this project uses, for the `redditConfig.conversionPixelId` picker. Live from Reddit Ads API v3 `GET /ad_accounts/{ad_account_id}/pixels` (`list_pixels_by_ad_account`), following `pagination.next_url` (same origin and resource only) for at most 10 pages, with `truncated` set when more remained. Credentials resolve as for a create. Response: `account_id`, `pixels` (`id`, `name`, optional `business_id`), sorted by name ignoring case then id, `pixel_count`, `truncated`. Shape from Reddit's public OpenAPI (`components_schema_pixel`); only those three fields are decoded. The shared Reddit ad account lists every foundation's pixels, so the route is in the gateway's `marketing-ops-api` rule (`global_marketing_ops`). **400** "not supported" unless `REDDIT_PIXEL_LIST_ENABLED` is `"true"` (not yet exercised live); **503** on any answer it cannot believe (no data list, an unusable or repeated id) with nothing partial; connection defects map as for account discovery. Nothing persisted. |
| POST | `/projects/{projectId}/reddit-ads/retargeting-audiences` | `global_marketing_ops` | JSON | `create-reddit-ads-retargeting-audience` (#947): **creates** a Reddit custom audience on the ad account a Reddit create for this project uses, with Reddit Ads API v3 `POST /ad_accounts/{ad_account_id}/custom_audiences`, so its id can go into `redditConfig.customAudienceIds` / `excludedCustomAudienceIds`. Body: `name` (1-100 characters after trimming), `type` (`PIXEL_RETARGETING` or `ENGAGEMENT_RETARGETING`), `lookback_window_days` (1-90 pixel, 1-180 engagement); for a pixel audience `conversion_events` (Reddit's standard conversion events except `CUSTOM`), always on the connection's `conversion_pixel_id` (never the caller's; none is a 400); for an engagement audience `tracking_types` and `campaign_ids` (1-500). Every input is checked before Reddit is contacted. 201 `{account_id, id, name, type, status?}`. Never retried: a 503 says the audience may exist (check the list first); a definite Reddit refusal is a 400 naming only Reddit's status, error code and refused fields. Off (400 not supported) unless `REDDIT_AUDIENCE_CREATE_ENABLED` is `"true"`. Gateway rule `marketing-ops-write-api` (POST only). |
| GET | `/projects/{projectId}/reddit-ads/targeting-search` | `campaign_manager` | JSON | `search-reddit-ads-targeting` (#870): Reddit locations and interests by name, for picking `redditConfig.subCountryGeoTargets` / `excludedSubCountryGeoTargets` (and, for a whole country, `geoTargets`) and `redditConfig.interests` instead of typing Reddit ids. Required `type` (`location` or `interest`); `country` (ISO 3166-1 alpha-2, any case) required for `location` and refused (400) for `interest`; optional `query` (1–100 characters after trimming, no control characters, matched against names ignoring case); `limit` (1–100, 25 when omitted). An explicitly empty `query=`, `country=` or `limit=` is a 400 naming the parameter, not read as omitted, and so is a query string with an invalid percent escape (`query=%zz`), which would otherwise be dropped silently; both are the route's typed `BadRequestError` with fixed text that echoes nothing. A query with a control character is refused even where trimming would remove it. `location` reads Reddit Ads API v3 `GET /targeting/geolocations?country=` (the country listing, once per 10 minutes per country per replica, #884; a listing cut at the page cap is not cached) and, with a query, also `?country=&cities_search=<query>`: the listing's country, regions and DMAs whose name contains the query come first, in Reddit's order, then only the city rows Reddit matched, de-duplicated by id (Reddit has no region-name search). With no query it is the country listing. `postal_code` is never sent and postal-code entries are never returned; every followed next page must keep the same `country` and `cities_search` and carry no `postal_code`. `interest` reads `GET /targeting/interests` once per 10 minutes per replica (one cache entry: the list is not scoped to an ad account; concurrent misses share one read and its outcome, except that a caller whose shared read failed on the starting caller's credential (token refused, or a 401; a 403 is shared) reads with its own) and keeps the names containing the query, sorted by name ignoring case, then id. Response: `type`, `options` (`id` — exactly what the create takes, `name`, and for `location` only `kind` (`country`, `region`, `dma` or `city`, read from the id's shape), `country`, optional `region` and `dma`), at most `limit`, `option_count`, and `truncated` (more matched than `limit`, or, for `location` only, a geolocation read still paging at its 10-page cap; an interest list still paging there is not truncated but fails the read with 503, because it would be cached cut). Case is ignored by Unicode case folding (so final and medial sigma match). The picker only finds ids: a region, city or DMA id is still refused by the create unless `REDDIT_SUBCOUNTRY_GEO_ENABLED` (for `subCountryGeoTargets`) or `REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED` (for `excludedSubCountryGeoTargets`) is on, so Self Serve should expose those pickers only where the gates are on. Reddit's taxonomy names no ad account resource, so it is a `campaign_manager` read (gateway `project-api` rule); credentials resolve as for a create, the LF system account included. **400** "not supported" unless `REDDIT_TARGETING_LOOKUP_ENABLED` is `"true"` (not yet exercised live; checked before any backend is resolved), and for a bad parameter before any Reddit call; **503** on any answer it cannot believe (a duplicated key, no data list, an id that is not a Reddit country, region, DMA, city or interest id, a repeated id, a name with no visible character (blank, or only spaces, format characters and variation selectors), a DMA whose `dma` field disagrees with its id, an over-long name, a name or region with a control character, a location outside the country asked for, a next page that changes the filters or repeats an earlier page, in any parameter order) with nothing partial and no Reddit text; connection defects map as for account discovery. The query is never logged or echoed. Nothing persisted; a total search budget of 10 seconds, one deadline covering credential resolution and every Reddit read (each paginated walk, 429 waits included); 20 seconds for a location search with a query, which makes up to two reads (the country listing may be cached). |
| GET | `/projects/{projectId}/twitter-ads/custom-audiences` | `global_marketing_ops` | JSON | `list-twitter-ads-custom-audiences` (#564): the custom audiences on the X ad account an X create for this project uses, for the `twitterConfig.customAudienceIds` / `excludedCustomAudienceIds` picker. Live from X Ads API v12 `GET accounts/:account_id/custom_audiences` (`count=1000`), following `next_cursor` for at most 10 pages, with `truncated` set when more remained. Credentials resolve as for a create (the project's own connection, or the LF system account when the deployment forces it); the funding instrument a create needs is not required. Response: `account_id`, `audiences` (`id`, `name`, `audience_type` verbatim, `targetable`, optional `audience_size`, `reasons_not_targetable` with enum-shaped values only), sorted by name ignoring case then id, `audience_count`, `truncated`. Deleted audiences are left out; every other one is listed, targetable or not, so a picker can show why one is not usable yet. The X ad account is shared by every foundation, so the route is in the gateway's `marketing-ops-api` rule (`global_marketing_ops`), not `campaign_manager`. **400** "not supported" unless `TWITTER_CUSTOM_AUDIENCES_ENABLED` is `"true"` (the shape is from X's published reference and has not been exercised live); **503** on any answer it cannot believe (no data list, an unusable or repeated id, a full page with no usable cursor, a repeated cursor) with nothing partial; connection defects map as for account discovery. Nothing persisted. |
| GET | `/projects/{projectId}/meta-ads/campaign-ref`, `/projects/{projectId}/reddit-ads/campaign-ref`, `/projects/{projectId}/twitter-ads/campaign-ref`, `/projects/{projectId}/linkedin-ads/campaign-ref` | `campaign_manager` | JSON | **This row stands for four endpoints** — `resolve-meta-ads-campaign`, `resolve-reddit-ads-campaign`, `resolve-twitter-ads-campaign` and `resolve-linkedin-ads-campaign` (LFXV2-2665), the Meta, Reddit, X and LinkedIn twins of `/microsoft-ads/campaign-ref` above. Same `platform_campaign_id` query parameter, same `platform-campaign-resolution` result, same statuses and meanings as the Microsoft row: a pure read of this service's tables that contacts no platform (no **409**), **scoped to the project's own campaigns** by the `project_id` predicate, an unowned id is **`200` with an empty `matches`**, the reserved system scope is **404**, a storage fault is **500**, and an unwired backend (or a JWKS outage) is **503**. The platform is fixed by the route. **More than one match is reachable on Reddit and X** (their binding indexes, 000045/000046, allow one live row per (id, ad account), so a re-pointed connection leaves one row per account for the same id, and legacy rows recording no account are unconstrained); on Meta and LinkedIn the global indexes (000043, 000042) keep a valid database to one, but the route returns every match regardless and a caller must still refuse more than one; a caller must refuse rather than choose. What differs is the id rule, checked by the Goa decoder AND again in the service before any lookup (each platform package's `ValidateCampaignID`), so a malformed id is **400** whichever door it came in by: Meta — digits only, no leading zero, at most 32; Reddit — letters, digits and underscores, at most 64; X — letters and digits, at most 64; LinkedIn — a positive int64, no leading zero (the decoder Pattern checks the shape, `^[1-9][0-9]{0,18}$`; the service also refuses an id past 9223372036854775807 with **400**). Not a list endpoint under rule 3. |

> **Umbrella roll-up (TLF across child foundations).** This service never aggregates across projects: `campaign_manager` does not cascade from parent to child (see rule 2), and each project owns only its own connection. A TLF-wide view of, say, all Google Ads spend would be assembled by the **UI backend**. Note this is harder than the sentence here used to imply: it named a per-provider read that is not implemented (see the note at the top of this section), and **no project-wide metrics read exists either** — both shipped reads require a `brief_id` (`GET .../briefs/{briefId}/metrics` and `GET .../briefs/{briefId}/campaigns/{id}/metrics`). A roll-up built today therefore needs TWO levels of fan-out per child foundation: the brief ids first, then one brief-metrics call each. **The ids do not come from this service** — `GET /projects/{projectId}/briefs` is `find-brief`, which REQUIRES `event_slug` and returns a single brief, and rule 3 assigns brief lists to the Query Service deliberately. So the enumeration is a Query Service read, and only the per-brief metrics calls land here. One call per child omits every brief but one. Whether that is acceptable at TLF's brief count, or is the argument for building the project-scoped route, is a decision for whoever needs the roll-up — this note only records that the one-call-per-child shape does not exist. Keeping aggregation out of this service preserves the strict per-project permission boundary and avoids the service resolving project hierarchy.

> There are no `/{provider}/accounts` listing endpoints **under this Monitoring surface**. A project has at most one connection per provider, read directly via `GET /projects/{projectId}/connection-{provider}` (connections are not indexed into the Query Service — see the Platform Connections section). This is a statement about *stored* connections and does not forbid `GET /projects/{projectId}/connection-google-ads/accounts`, which is a different thing: a live, credential-scoped read of the accounts reachable **upstream at the provider**, used to choose which account the single connection should point at. It enumerates nothing this service stores.

### HubSpot UTM Integration

HubSpot campaigns are a **PORTAL-WIDE namespace**, not an LF-global one. A HubSpot connection is stored per project with its own token and `portal_id`, and a project with none resolves the LF system connection — so two projects share a namespace when they are configured against the SAME portal, which is the ordinary case for foundations under the LF umbrella since they share the one LF portal. This service does **not** scope UTM search within that portal: a lookup searches every campaign the connection's portal holds, and a created campaign is visible to everyone working in it. The `{projectId}` in the path gates the permission lookup AND selects which portal is visible (the caller must be a `campaign_manager` on **that** project — both OpenFGA arms in `ruleset.yaml` bind the relation to the project captured from this path, whether it arrives as a slug or a uuid); it does not filter results within the portal.

Lookup is a query by event name, passed as the `q` query parameter (loose name match over HubSpot's default searchable properties, NOT relevance-ranked — see [Platform-Specific Gotchas](#hubspot)). Because the namespace is portal-wide — every campaign in the HubSpot portal the project's connection authenticates against, which is not necessarily the LF's own — the UI **must caveat at create time** that a new UTM will be visible to everyone working in that portal, so users do not put anything project-sensitive in a UTM name. Projects configured against different portals do not see each other's campaigns.

| Method | Path | FGA relation | Type | Description |
|--------|------|--------------|------|-------------|
| GET | `/projects/{projectId}/connection-hubspot/campaigns?q={name}` | `campaign_manager` | JSON | Look up HubSpot campaigns by name across the **entire HubSpot portal the project's connection authenticates against** (portal-wide namespace, not project-scoped). `projectId` gates permission AND selects which portal is visible — HubSpot connections are stored per project with their own token and `portal_id`, and a project with none resolves the LF system connection — so two projects see the same campaigns when they share a portal, which today is the ordinary case for LF foundations. Reads back each campaign's `hs_utm` token. The match is HubSpot's own `query` search over its default searchable properties — NOT an exact-name lookup, and **NOT relevance-ranked**: the CRM v3 search API has no relevance sort and no `sorts` is sent, so rows arrive in HubSpot's default order (unspecified — no `sorts` is sent and HubSpot documents no default) and **the first row is not the best match**. Every match is returned rather than narrowed to one, because choosing between similar names needs a human; any ranking a caller displays is its own. **An empty `campaigns` array is a `200`, not a `404`**: "no campaign is named that" is the answer a caller acts on by offering to create one, and it must stay distinguishable from a search that failed. A campaign with no `utm` is a real result; an absent token does **not** mean the campaign was not found, and treating it so would prompt a duplicate create. **The result set is CAPPED at 200 with no paging**: a campaign ranked below the cap is not returned, and a caller reads an absent campaign as licence to create one — so an operator who cannot find one should search a narrower term rather than assume it is absent. 200 is HubSpot's own per-request maximum (raised from 100 in September 2024). **`capped` reports when the gap is actually open**, derived from HubSpot's own total rather than the returned count. An id-less hit fails the whole response rather than being dropped, for the same fail-closed reason the missing-`results` case does. |
| POST | `/projects/{projectId}/connection-hubspot/campaigns` | `campaign_manager` | JSON | Create a portal-wide HubSpot campaign and return the `hs_utm` HubSpot assigns it, **when the create response carries one**. The token is OPTIONAL in the result: HubSpot's marketing create is not documented to return `hs_utm`, and this route deliberately does no follow-up search to fetch it — a second call after a non-idempotent write is another failure point, and its failure would make a campaign that EXISTS look like a create that did not happen. A tokenless success is a valid response, not a contract violation; the token becomes visible through the ordinary lookup on a later read. **Visible to everyone working in the HubSpot portal the project's connection authenticates against** — not necessarily the LF's own, since connections are per project with their own token and `portal_id`. The UI must warn before creating. **It always creates and performs no duplicate check**, deliberately: a search-then-create inside one call still races a concurrent caller and cannot prevent a duplicate, so the check belongs with the operator who can read the candidate names. Search first, show the matches, create only on confirmation. `hs_utm` is assigned by HubSpot and read back from the create response, never supplied here. A `2xx` carrying no id is reported as an **error**, because the campaign may or may not exist and cannot be addressed either way — check HubSpot rather than retrying into a second copy. Other failures fall into **four classes**, told apart by status. **`400` — nothing was created, and the request is correctable**: either HubSpot rejected it on the merits (a definite non-429 4xx), or the stored connection EXISTS but is not usable as configured; a `401`/`403` says so in its own words, because retrying another *name* cannot fix a permission problem. This holds for a connection the PROJECT owns. When the project has none and the request ran on the shared LF connection, the same rejection is a **`500`** instead: the system scope is unaddressable over HTTP (`rejectSystemScope`), so a 400 would tell the caller to repair a row they cannot reach and invite a retry that cannot succeed until an operator rotates the LF credential — which the 500 logs at ERROR to page. The response says nothing credential-specific, matching `classifyDiscoveryError`'s system arm. **`404` — no HubSpot connection is configured for this project**, which is a different remedy from the 400 above: connect HubSpot, rather than fix a credential. **`500` — the SHARED LF connection was refused, or the stored credential could not be decrypted**, or the service is otherwise faulted BEFORE the request went out; not the operator's to fix. All three prove nothing reached HubSpot, which is why they are reported as themselves rather than as an unconfirmed outcome — sending an operator to hunt for a campaign that was never attempted hides the real remedy. **`500` is reserved for that pre-send position**: a fault discovered AFTER the create returned without error is a `503`, not a `500`, because at that point the campaign may exist and only the service's reading of the outcome failed. **`503` — the outcome could not be confirmed, OR the request never left this service**: those share a status because both are retryable-when-things-recover rather than correctable by the caller, and the *message* distinguishes them — a pre-send failure (DNS, dial, an already-cancelled context) can promise nothing was created, which the unconfirmed case cannot. Everything else lands here too, *including any failure this service cannot positively classify*, because a non-idempotent write into a shared namespace fails closed. HubSpot marks mutating transport/429/3xx/5xx failures possibly-committed, and so is a 2xx whose body could not be decoded. |

### Optimization

Each optimization action is scoped to a single campaign under its brief and is individually permission-evaluated. Bulk cross-campaign endpoints are intentionally omitted (see rule 5).

| Method | Path | FGA relation | Type | Description |
|--------|------|--------------|------|-------------|
| PATCH | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/status` | `campaign_manager` | JSON | Toggle campaign ACTIVE/PAUSED (Reddit, Meta, LinkedIn, X/Twitter, Google Ads, Microsoft Ads). On Meta, ACTIVE leaves a recorded ad set that was deliberately paused through `POST .../meta-ad-sets/{ad_set_id}/status` PAUSED (its ads and the campaign are activated). The record is the service's, not Meta's, so that ad set is READ first and nothing is written unless Meta reports it `PAUSED` (or `DELETED`/`ARCHIVED`): reported `ACTIVE` → **409** (pause it, or resume it to clear the record, through the ad-set endpoint first); unreadable → **503**, campaign not modified. **409** when the change is refused before the platform is contacted: the campaign is unprovisioned, or the connection row itself is unusable — no stored credential blob, or one too short for the encryptor to authenticate. Those are non-retryable, which is why none of them is a 503. **A RESUME (`status: active`) of an ADOPTED campaign (campaign `adopted: true`) is `409` with `reason=campaign_adopted`** — adoption records none of the serving entities an activation needs, so every platform refuses it, and the remedy is to resume the campaign in the ad platform's own UI, not to finish or recreate it. Branch on the `reason`, not the message (fixed text naming nothing upstream). Every other not-provisioned `409` is unchanged and carries no `reason`. PAUSE of an adopted campaign works as on any other campaign. **What counts as provisioned is channel-specific on Google Ads**, because the five channels it resolves do not have the same serving resources: a `default` (Search) campaign needs an ad group, an ad AND at least one keyword criterion; a `demand-gen` campaign needs the ad group and ad but NOT keywords — this service refuses keywords on that channel, so requiring one would be unsatisfiable by construction and the operator would be told to supply the very field the create path rejects; a `video` campaign takes the same gate as `demand-gen` and for the same reason, since keywords are refused there too, as does a `display` campaign (on `display` and `demand-gen` ACTIVATE also needs location targeting, decided in order: (1) a recorded set of bounding location criteria (targeted locations and radius targets; every create since #812 records it, empty when no geo was asked) decides alone, non-empty activates and empty (no geo, or exclusions only) gets the 409, whatever the config now says; (2) otherwise (a row from before #812, or whose geo step failed) a config with no usable `geoTargets` array activates on a row created before 2026-09-01, and on a newer row gets a 409 saying its targeting cannot be confirmed (not that it has none) whatever criteria were recorded, since those include exclusions (saving the campaign's locations again restores `geoTargets` and hands the call to step 3); (3) otherwise no positive `geoTargets`/`proximityTargets` entry gets the 409, and one asked activates on any recorded location criterion and otherwise gets the 409 (step 3 counts exclusions too, since those rows do not record which is which); with `GOOGLE_ADS_LOCATION_UPDATE_ENABLED` on, a `display` row recording no bounding criterion is checked against its live locations instead and activates on one ENABLED target or radius, #1075; PAUSE is unaffected, #812); and a `performance-max` campaign has no ad groups and no ads at all, so the gate is its ASSET GROUP and the 409 says so in those words rather than describing an ad-group failure that cannot have happened. **Four of the five are created here; `video` is resolved by this gate but never created** — the Google Ads API has no call that creates a Video campaign, so a `video` row reaching this endpoint was ADOPTED, and adoption records no serving resources, which is the `targets` is empty arm. **On `performance-max` an asset group id alone is not enough**: the group and its asset links are created in one atomic request, so a refusal leaves no group at all, but a 2xx whose links cannot all be confirmed keeps the group id with a link count of zero, and rows written before that change can hold a group whose link step failed outright — an empty asset group looks finished in the Google Ads UI and cannot serve. A RECORDED link count of zero therefore refuses with a 409 naming the group. A count of `nil` does not: a row written before the count was recorded cannot distinguish "no links" from "not recorded", and refusing those would break activation on correctly provisioned campaigns. The arm is keyed on the campaign's variant, which is part of its identity rather than its config, and a row written before variants existed keeps the Search rules it was created under. **Activation also cascades to the resource that actually serves**: asset groups are created PAUSED like every other resource this service creates, so an ACTIVATE flips the asset group first and the campaign last — the campaign never reports ENABLED before the thing that delivers does — while a PAUSE flips the campaign first and the asset group after, stopping spend immediately even if the second mutate then fails. **Four further 409 reasons come from the adapter's own pre-flight**, each tagged with `ErrConnectionNotUsable`: `reason=connection_inactive` (the row's status is not `active`), `reason=credentials_undecodable` (the decrypted blob is not valid JSON), `reason=credentials_incomplete` (a required credential field is empty) and `reason=account_not_selected` (credentials stored, no ad account chosen yet). **Google Ads, Reddit, X/Twitter and Microsoft Ads emit all four.** **Meta emits the first three** (`resolveMetaCredentials`, `internal/dispatch/meta.go`) **and deliberately not the fourth**: a status update targets the campaign node by platform id and never reads `AccountConfig.AccountID`, so an account cleared after creation must not block pausing or resuming. That guard is `requireMetaAccountID`, and it is reached only from Dispatch. **LinkedIn emits all four as of LFXV2-3196** — `resolveLinkedInCredentials` mirrors `resolveMetaCredentials`, replacing the inline checks that previously fell through to 503. **A fifth adapter pre-flight reason is LinkedIn-only as of LFXV2-3281**: `reason=credentials_expired` (the stored access token has expired and could not be renewed — either no refresh token is stored, since LinkedIn issues them only to approved Marketing Developer Platform partners, or the refresh token is itself expired/revoked). It is tagged with `ErrConnectionNotUsable` like the others, so it is a 409 rather than the 500 an expired token produced before, and it is distinct from `credentials_incomplete`: nothing is missing from the row, what was saved simply aged out, and only a member re-authorization repairs it. Unlike Meta it DOES emit `account_not_selected` on this path: LinkedIn's client is constructed with a `RuntimeConfig` naming the account, so an empty account id cannot reach the platform at all, whereas Meta targets the campaign node by platform id and never reads the account. **Two further LinkedIn-only reasons come from the SAME token exchange, and neither is `credentials_expired`** — `ToggleStatus` routes every token-exchange defect through the same `linkedinConnectionDefect`/`linkedinExpiry` pair, so this row's vocabulary is identical to the metrics row's below. Only RFC 6749 §5.2 `invalid_grant` (and a body the client cannot read) means the grant itself died. `invalid_client` and `unauthorized_client` name the APPLICATION registration and carry `reason=application_credentials_invalid`: no member re-authorization repairs them, and an operator must correct the connection's stored application credentials. `invalid_request`, `unsupported_grant_type` and `invalid_scope` carry `reason=token_request_rejected`, and they are the one reason in this whole vocabulary that names NO operator remedy: LinkedIn refused the SHAPE of the request this service built, so neither stored credential was evaluated, and editing a credential cannot make a malformed refresh request well-formed. (This client sends no `scope` parameter on a refresh grant at all.) Report it as a service defect. **An account mismatch — the campaign belongs to a different ad account than the connection now resolves to — is raised by every paid-ads adapter**: Google Ads and Microsoft Ads, and as of LFXV2-3050 LinkedIn, Meta, Reddit and X/Twitter too. Campaign ids are unique only WITHIN an ad account, so a connection re-pointed between create and toggle would address an unrelated campaign, and this path changes delivery. Each adapter checks it BEFORE its own narrower provisioning guard, so a foreign-account campaign answers the mismatch rather than describing the wrong campaign's provisioning. **Absent provenance is not a mismatch**: a row created before its adapter stamped the account records none, and is waved through as "unknown" rather than being made un-pausable until a re-dispatch. **One reason stays Google-Ads-only on this path**: `reason=provider_config_invalid` (the stored `login_customer_id` is not digits-only, so no manager id can be sent) — Meta raises `ErrProviderConfigInvalid` too, but only from Dispatch, never from a toggle. **500** is reserved for defects the caller cannot act on: the project has no connection of its own, fell back to the LF system row, and THAT row is unusable; a defect in THIS SERVICE (`ErrServiceDefect` — LinkedIn refused the SHAPE of the refresh request, carrying `reason=token_request_rejected`, so no stored credential was evaluated and no operator has anything to repair either); or the stored credential blob failed GCM authentication (`ErrCredentialDecryptionFailed`), meaning the application's encryption key no longer matches it — a rotated `CREDENTIAL_ENCRYPTION_KEY` or a corrupted row, and this path cannot tell them apart — re-saving credentials repairs the corrupted row, but no reconnect touches a rotated key, so the answer is the conservative one. **404** is the third permanent answer, added alongside them: no connection row exists for this project and provider at all, and the shared system row did not cover it either — there is nothing to repair, so the caller is told to connect rather than to fix. It is deliberately not a 409 — a 409 tells the caller to repair "this project's connection", which is a scope they do not own and cannot address. The `reason` token is logged, never returned. **One request succeeds without persisting anything**: pausing a campaign in `created_degraded` pauses it upstream and returns **200** with the status and ETag UNCHANGED, no version bump and no index event. `created_degraded` records that the campaign's wiring was never verified and the row has a single status column, so writing `paused` would spend the reconciliation marker to record a run state the ad platform already holds authoritatively — and pausing reconciles nothing, it stops spend. Activating such a campaign is refused with **409**. A caller that needs to confirm the pause reads it from the ad platform, not from this row. Likewise every ad deliberately paused through `POST .../meta-ad-sets/{ad_set_id}/ads/{ad_id}/status` is left PAUSED; each is read first and one Meta reports ACTIVE refuses the resume with `409` (#550). **Reddit (cs#900):** ACTIVE leaves every ad group and ad deliberately paused through `toggle-reddit-ad-group-status` / `toggle-reddit-ad-status` PAUSED while it activates the rest; each held one is read first (`GET /ad_groups/{id}` or `/ads/{id}`) — `409` when Reddit reports it ACTIVE or under another campaign, `503` when it cannot be read, nothing written either way. **LinkedIn (cs#982):** ACTIVE leaves every creative deliberately paused through `toggle-linkedin-creative-status` as it is and activates the rest; `409` when a held one is ACTIVE on LinkedIn or every creative is held, `503` when one cannot be read. PAUSE cascades to every entity. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/reddit-ad-groups/{ad_group_id}/status` | `campaign_manager` | JSON | **Pause or resume ONE ad group of a Reddit campaign (cs#900, `toggle-reddit-ad-group-status`).** `400` before anything else unless `REDDIT_ENTITY_STATUS_ENABLED` is exactly `"true"` (off by default). Body `{"status": "ACTIVE"\|"PAUSED"}`; `If-Match` with the campaign row's ETag (`428`/`412`). The id is 1–64 letters, digits or underscores (`400`). Only an id the create RECORDED on the row is accepted (`409` otherwise, nothing sent; an adopted campaign records none). The entity is read first (top-level `GET`, cs#800) and must be under the connection's ad account, this campaign (`409`); ARCHIVED/DELETED is `409`. Optional body `expected_status` (`ACTIVE`\|`PAUSED`, exact; #910): when sent, that read must report exactly it, else `409` (changed since the caller's read; re-read `list-reddit-campaign-entities`) with nothing sent and the record and ETag untouched; a failed or unrecognised read keeps its own answer. Already at the requested status: `ALREADY_IN_STATE`, nothing sent; else one `PATCH {configured_status}`: `200` `APPLIED`, a definite refusal or failed read `503` (nothing changed), an unknown outcome `503` UNCONFIRMED with the write lock held for a cooldown. A pause is recorded on the row before it is sent (withdrawn on a definite refusal) and `toggle-campaign-status` ACTIVE then leaves the ad group PAUSED; a confirmed resume clears it. `200` body: `campaign_id`, `entity`, `entity_id`, `requested_status`, `previous_status`, `outcome`, `deliberately_paused`, `etag` (header `ETag`). No Reddit connection `404`; any platform but Reddit `400`. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/reddit-ads/{ad_id}/status` | `campaign_manager` | JSON | **Pause or resume ONE ad of a Reddit campaign (cs#900, `toggle-reddit-ad-status`).** `400` before anything else unless `REDDIT_ENTITY_STATUS_ENABLED` is exactly `"true"` (off by default). Body `{"status": "ACTIVE"\|"PAUSED"}`; `If-Match` with the campaign row's ETag (`428`/`412`). The id is 1–64 letters, digits or underscores (`400`). Only an id the create RECORDED on the row is accepted (`409` otherwise, nothing sent; an adopted campaign records none). The entity is read first (top-level `GET`, cs#800) and must be under the connection's ad account, this campaign and the ad group the row records it in (`409`); ARCHIVED/DELETED is `409`. Optional body `expected_status` (`ACTIVE`\|`PAUSED`, exact; #910): when sent, that read must report exactly it, else `409` (changed since the caller's read; re-read `list-reddit-campaign-entities`) with nothing sent and the record and ETag untouched; a failed or unrecognised read keeps its own answer. Already at the requested status: `ALREADY_IN_STATE`, nothing sent; else one `PATCH {configured_status}`: `200` `APPLIED`, a definite refusal or failed read `503` (nothing changed), an unknown outcome `503` UNCONFIRMED with the write lock held for a cooldown. A pause is recorded on the row before it is sent (withdrawn on a definite refusal) and `toggle-campaign-status` ACTIVE then leaves the ad PAUSED; a confirmed resume clears it. `200` body: `campaign_id`, `entity`, `entity_id`, `requested_status`, `previous_status`, `outcome`, `deliberately_paused`, `etag` (header `ETag`). No Reddit connection `404`; any platform but Reddit `400`. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/linkedin-creatives/{creative_id}/status` | `campaign_manager` | JSON | **Pause or resume ONE creative of a LinkedIn campaign (cs#982, `toggle-linkedin-creative-status`).** `400` unless `LINKEDIN_ADS_CREATIVE_STATUS_ENABLED` is exactly `"true"`. Body `status` (`ACTIVE`/`PAUSED`), `If-Match` required. The creative is read first and must be under this campaign (`409`); one intendedStatus PARTIAL_UPDATE, never retried. A creative in review cannot be paused (`409`); unconfirmed is `503`. A pause is recorded so a campaign resume leaves it PAUSED; the 200 reports `deliberately_paused`. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/linkedin-creatives` | `campaign_manager` | JSON | **Add ONE creative to a LinkedIn campaign (cs#1035, `add-linkedin-creative`).** `400` unless `LINKEDIN_ADS_CREATIVE_ADD_ENABLED` is exactly `"true"`. Body `intro_text`, `headline`, optional `description`, `call_to_action`, `name`, `image_asset_id` or `video_asset_id`, `thumbnail_asset_id` (#1059: the new video's custom thumbnail, checked as `variants[].thumbnailAssetId` is at create, behind `LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED`), `captions_asset_id` (#1068: the new video's English SRT captions, checked as `variants[].captionsAssetId` is at create, behind `LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED`), `activate`, `replaces_creative_id`; `If-Match` required. Built as the create builds a variant and must match the campaign's format (409 otherwise); a replace pauses the old creative through the status lever once the new one is ACTIVE. Every write sent once; unclear outcomes are 503 UNCONFIRMED naming what exists. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/linkedin-archive` | `campaign_manager` | JSON | **Archive ONE LinkedIn campaign (cs#1040, `archive-linkedin-campaign`).** `400` unless `LINKEDIN_ADS_CAMPAIGN_ARCHIVE_ENABLED` is exactly `"true"`. `If-Match` required, no body. Read first: ACTIVE is 409 (pause it first), terminal 409, ARCHIVED sends nothing. One `status: ARCHIVED` write, sent once; unclear is 503 UNCONFIRMED. Records `linkedInArchivedAt` on the row once the read decides to send, before the write (a refusal the read decides never touches the row or its ETag); while it stands a campaign resume is 409 unless LinkedIn reports it un-archived, and a pause of an ARCHIVED campaign sends nothing. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/reddit-entities` | `campaign_manager` | JSON | **List the ad groups and ads this service recorded for a Reddit campaign (cs#911, `list-reddit-campaign-entities`). STRICTLY READ-ONLY.** `400` before anything else unless `REDDIT_ENTITY_STATUS_ENABLED` is exactly `"true"` (the levers' flag); any platform but Reddit `400`; no platform campaign id or an invalid stored Reddit id `409`. Lists exactly the entities the two levers above accept, in creation order (each ad group, then the ads the row records in it), each read with the top-level `GET /ad_groups/{id}` or `/ads/{id}` and the levers' ownership checks; at most 24 (`truncated` reports more). Body: `campaign_id`, `platform_campaign_id`, `read_at`, `entities[]`, `entity_count`, `truncated`, and `reason` when `entities` is empty (an adopted campaign records none: `200`, Reddit not contacted). Per entity: `id`, `kind` (`ad_group`\|`ad`), `name` (Reddit's), `parent_ad_group_id` (an ad), `targeting` (`communities`\|`keywords`, an ad group of a split create), `read_state` (`read`\|`unknown`\|`conflict`), `configured_status` (only when `read`), `deliberately_paused` (the row's record), `reason` (when not `read`). One entity never fails the read (only a connection whose stored ad account id cannot address a Reddit request refuses the whole list: 409 for a project connection, 500 for the LF system connection): an unreadable one, or one Reddit names no ad account for, is `unknown`; one Reddit reports under another ad account, or under another or no campaign or ad group, is `conflict` (its lever's `409`) with nothing Reddit reported. A campaign created under another ad account than the connection's `409`; no Reddit connection `404`. The `ETag` header is the row version the records were read from, the `If-Match` for the levers. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/reddit-ads/{ad_id}/creative` | `campaign_manager` | JSON | **Change the creative of ONE ad of a Reddit campaign (cs#945, `change-reddit-ad-creative`).** `400` before anything else unless `REDDIT_AD_CREATIVE_UPDATE_ENABLED` is exactly `"true"` (off by default; unverified live). Body `{"headline", "call_to_action"?, "image_url"? \| "image_asset_id"?, "click_url"?}`; `If-Match` with the campaign row's ETag (`428`/`412`). Every input is validated before any request with the create path's rules (`400`, nothing sent): headline required, at most 300 characters; a Reddit CTA label (default Learn More); exactly one of an http(s) image URL or an image asset stored for this brief; an http(s) `click_url`, sent as given. The design bounds the same fields at decode time (`headline` 1 to 300 characters, `image_url` and `click_url` at most 2048, `image_asset_id` a UUID). Only an ad the create RECORDED on the row is accepted (`409` otherwise; an adopted campaign records none). The ad is read first (`GET /ads/{id}`: connection's account, this campaign, the recorded ad group; ARCHIVED/DELETED `409`). Then ONE new IMAGE post is authored (always an image post with comments off and no display URL, whatever the original create set; `POST /profiles/{account}/posts`, destination `click_url` or else the ad's current click URL) and ONE `PATCH /ads/{id} {post_id[, click_url]}` points the ad at it. `200` with `post_id`, `previous_post_id` (that post is not deleted, and other ads of a split create may still use it), `click_url_changed` and the ETag. A post refused → `503` nothing changed; a post unconfirmed → `503`, a post may exist, ad unchanged; a PATCH refused → `503` naming the new post, the ad still shows its old one; a PATCH unconfirmed → `503` naming the new post, ad may show either, write lock held for a cooldown. On a one-ad-per-variant create the row's `variantAds` record of the ad's post is updated (ETag changes). Any platform but Reddit `400`. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/metrics` | `campaign_manager` | JSON | Read live performance metrics (impressions, clicks, cost, CTR, and conversions where the channel reports them) for one campaign directly from the channel that runs it — an ad platform, or HubSpot for the email channel. **`conversions` is OPTIONAL: it is present ONLY when `conversions_status` is `reported`, and absent for every other status** — read `conversions_status` for why, never the absence itself. `conversion_value` and `roas` follow the same rule: they too are present only with `reported`. Absence is not a measured zero: a consumer must not render it as `0` or fold it into a conversion total. **Every response also carries the REQUIRED `conversions_status` (#175), which names the case instead of leaving it to be inferred from absence**: `reported` (a complete measurement — the ONLY status that carries `conversions`), `unavailable` (the channel, or this account on it, reports no campaign-level count: X, email; Reddit unless the campaign was created by this service with the conversions objective and `REDDIT_CONVERSIONS_METRICS_ENABLED` is `"true"` (#857) — then the report also requests `CONVERSION_<EVENT>_CLICKS` for the recorded event (`PURCHASE` when none was recorded) and reports its integer sum as `conversions`, the event being the one the create recorded on the campaign's result, never the editable config, and an empty report a measured zero (which resolves to `no_conversions` when the window also had no clicks) and a row without the value or with `null` leaving it `unavailable`; Meta unless the campaign was created by this service with the conversions objective or as a website leads campaign (#1134) and `META_CONVERSIONS_METRICS_ENABLED` is `"true"` (#550) — then the Insights read also requests `actions` and reports the value of the recorded event's action type (`offsite_conversion.fb_pixel_purchase`, `…_complete_registration`, `…_lead`, `…_submit_application`, or `subscribe_website` for SUBSCRIBE; `offsite_conversion.custom.<id>` for a recorded `customConversionId`, #1139) as `conversions`, a row with no matching entry being a measured zero, and two entries for the type, an entry without a readable `action_type` or an unreadable value failing the read; LinkedIn when no element carried `externalWebsiteConversions`; Microsoft without the `ConversionsQualified` column or with every cell blank), `incomplete` (LinkedIn or Microsoft reported the metric for part of the response only) and `no_conversions` (the window had no clicks and no conversion was reported, on any channel — a Google window with no result rows, a Microsoft report of zero-click rows, a LinkedIn window with no activity, each of which used to be a measured `0`; it carries no total, and the `no_conversions` action item never fires on it, `zero_delivery` being the finding for a campaign that delivered nothing). Where it is present (Google Ads, LinkedIn, Microsoft, Meta under its gated #550 read, and Reddit under its gated #857 read) it is carried on the same `float64` wire type, but only three of them can be **fractional**: Google Ads and Microsoft both type their conversion metric as a double and credit partial conversions under data-driven, position-based and offline attribution, and Meta's Insights action `value` is a decimal string that can carry a fraction, so a campaign can genuinely hold `0.4` — for those three, do not round it, and in particular do not treat a value below 1 as zero. **LinkedIn is an integer count widened onto that shared type**: `externalWebsiteConversions` is typed `long` in the Ads Reporting schema, so it never carries a fraction — a LinkedIn value below 1 is always exactly `0`. Reddit's `conversion_<event>_clicks` is likewise an integer in its report schema, so the same holds for a Reddit value. **Meta extended metrics (#987):** while `META_EXTENDED_METRICS_ENABLED` is `"true"`, a Meta campaign with delivery in the window also carries `reach` and `frequency` (Meta's estimates), `landing_page_views` (absent when Meta lists none, which also happens without a pixel) and, when its create recorded an instant form, `leads` (on-Facebook leads; `0` is measured; absent on a campaign created before #987, which records no form). A value that cannot be read is absent, but a repeated key in the response answers **503**. **Reddit extended counters (#868):** while `REDDIT_EXTENDED_METRICS_ENABLED` is `"true"` (and `REDDIT_METRICS_ENABLED`), the Reddit report also requests `REACH`, `FREQUENCY`, `ENGAGED_CLICK`, `VIDEO_STARTED`, `VIDEO_WATCHED_3_SECONDS` and `VIDEO_WATCHED_25/50/75/100_PERCENT`, and the response carries the OPTIONAL `reach`, `frequency` (Meta sets these two as well) and Reddit-only `engaged_clicks`, `video_started`, `video_watched_3_seconds` and `video_watched_25/50/75/100_percent` (no existing attribute carried these meanings, so none is reused). The counters are summed over the report rows and are ABSENT when any row omits the value or sends `null` (an empty report is a measured `0`); a negative or non-integer counter, an overflowing total or a repeated key answers **503**. `reach` and `frequency` (Reddit's own average, never derived here) do not add up, so they are present only when the report is a single row for the campaign over the window; a `frequency` that is not a non-negative number is absent. Off, the request and response are unchanged. Pure read — never persisted, unlike `GET .../campaigns/{id}`. `window` query param (`today`, `yesterday`, `last_7_days`, `last_14_days`, `last_30_days`, `this_month`, `last_month`; default `last_30_days`, except X Ads which defaults to `last_7_days` since its stats endpoint caps queryable ranges at 7 days) is a closed, platform-agnostic vocabulary — each dispatcher maps it to its own platform's date-range dialect. A platform with no `MetricsReader` wired returns 400. **409 covers two different moments, and the distinction is operational, not "was the channel ever contacted."** The first group is refused before the TENANT-SCOPED METRICS REQUEST — the read that would actually return numbers — is attempted, and waiting will not change that. Every platform returns it when the campaign is unprovisioned (empty `PlatformCampaignID`), and when the connection row is unusable in one of the two ways the SHARED resolver detects — no stored credential blob (`reason=credentials_absent`) or a blob too short to authenticate (`reason=credential_blob_malformed`). These are genuinely pre-contact: nothing is called at all. **Google Ads, Reddit and X/Twitter** additionally tag the four defects their own pre-flight detects with `ErrConnectionNotUsable`, so those are 409 too: `reason=connection_inactive` (the row's status is not `active`), `reason=credentials_undecodable` (the decrypted blob is not valid JSON), `reason=credentials_incomplete` (a required credential field is empty) and `reason=account_not_selected` (a connection created with credentials only, whose ad account has not been chosen yet). **HubSpot tags the first three but not the fourth** — there is no ad account in an email connection to choose. **Meta tags the first three and not `account_not_selected`** — `ReadMetrics` resolves through `resolveMetaCredentials`, the same helper `ToggleStatus` uses, and like the toggle it targets an existing campaign by platform id via `GET /{campaignID}/insights` without reading `AccountConfig.AccountID`, so an account cleared after creation must not block reading metrics. **LinkedIn emits all four as of LFXV2-3196** — `ReadMetrics` resolves through `resolveLinkedInCredentials`, the same helper `ToggleStatus` uses. It emits `account_not_selected` here too, for the same reason: the client cannot be constructed without an account id. **A fifth adapter pre-flight reason is LinkedIn-only as of LFXV2-3281**: `reason=credentials_expired` (the stored access token has expired and could not be renewed — either no refresh token is stored, since LinkedIn issues them only to approved Marketing Developer Platform partners, or the refresh token is itself expired/revoked). `ReadMetrics` routes it through the same `linkedinConnectionDefect`/`linkedinExpiry` pair the toggle uses, so it is tagged with `ErrConnectionNotUsable` and answers 409 rather than the 500 an expired token produced before. It is distinct from `credentials_incomplete`: nothing is missing from the row, what was saved simply aged out, and only a member re-authorization repairs it. **A token-endpoint rejection that names an RFC 6749 §5.2 code describing the CLIENT or the REQUEST — `invalid_client`, `invalid_request`, `unauthorized_client`, `unsupported_grant_type` or `invalid_scope` — is NOT this reason**: only `invalid_grant` (and a body the client cannot read) means the grant itself died. Those five split across TWO further reasons, by who can act. `invalid_client` and `unauthorized_client` name the APPLICATION registration and carry `reason=application_credentials_invalid`: no member re-authorization repairs them, and an operator must correct the connection's stored application credentials. `invalid_request`, `unsupported_grant_type` and `invalid_scope` carry `reason=token_request_rejected` instead — LinkedIn refused the SHAPE of the request this service constructed, so neither stored credential was ever evaluated and there is no field on a connection whose editing repairs it (this client does not even send a `scope` parameter on a refresh grant). It is the one reason token in this vocabulary that points at the service rather than at the caller's configuration: report it as a bug, not as a connection to repair. Reporting these three as `application_credentials_invalid`, as this service briefly did, sends an operator to audit a correct configuration — the same actionable-but-useless remedy the `credentials_expired` split exists to retire. **`reason=provider_config_invalid` remains Google-Ads-only** — the stored `login_customer_id` is not digits-only, so no manager id can be sent. **Account-identity mismatch is emitted by every adapter that verifies tenant identity — Google Ads, Microsoft Ads, LinkedIn, Meta, Reddit and X/Twitter for an ad account, and HubSpot for a portal — and the ad adapters and HubSpot verify different things.** For the ad adapters the campaign was created under a different ad account than the connection now resolves to; platform campaign ids are account-scoped, so reading one under the wrong account silently yields zeros or another account's numbers, and the fix is to reconnect the original account. Those checks resolve entirely from locally-stored account ids, so they are pre-contact in the strict sense. **Absent provenance is not a mismatch on the ad adapters**: a row created before its adapter stamped the account records none and is waved through as "unknown", since failing closed would make every pre-existing row unreadable until a re-dispatch. HubSpot is the deliberate exception — see the narrower `ErrCampaignProvenanceUnknown` below. HubSpot's is not: a HubSpot email id is a bare numeric unique only within its portal, so the dispatcher records the portal the private-app token authenticates against at create time — read by POSTing the token to `/oauth/v2/private-apps/get/access-token-info`, not from the optional operator-supplied `portal_id` config, which a credential swap leaves untouched — and `ReadMetrics` calls `AuthenticatedPortalID` against that same endpoint to learn the token's CURRENT portal before it can compare. The channel IS reached, just not for the tenant-scoped metrics themselves. **The two HubSpot remedies differ, and the response message is what carries the distinction:** a recorded-but-different portal is `ErrCampaignAccountMismatch` and can be repaired by reconnecting the original portal; a row with no recorded portal at all — which is every campaign staged before this landed — is the narrower `ErrCampaignProvenanceUnknown`, and since there is nothing to reconnect to its message says to re-dispatch instead. That second case IS strictly pre-contact, unlike the mismatch: an absent recorded portal is decided from the row alone, so it is refused before `AuthenticatedPortalID` is called at all. The order matters operationally — checked after the lookup, a legacy row read while token-info was throttled would surface as the transient 503 below rather than this 409, offering "try later" for a row that only re-dispatch can fix. The refusal is deliberate rather than a best guess, because reading across a re-point is wrong in both directions — a same-numeric collision reports another portal's opens and clicks as this campaign's, and no collision reports "not sent yet" for an email that was sent. The second moment belongs to HubSpot alone: `GetEmailMetrics` — the tenant-scoped metrics call itself — succeeds and matches no sent email in the window, which `internal/dispatch/hubspot.go` tags with `domain.ErrNoMetricsInWindow` so it lands on 409 rather than the 503 default. Nothing is broken — a staged draft nobody has sent yet is the ordinary state of this channel between `Dispatch` and the send — so read this 409 as "no data", not as "repair your connection". The response body does not separate these cases (`ConflictError` carries only `code` and `message`), so the message text is what distinguishes them: the first group names the connection, the provisioning state, or (for HubSpot's identity checks) the portal; this one names the window. **500**, as on the status toggle, covers the defects on a scope the caller cannot address, so none is a 409: the project has no connection, fell back to the LF system row, and that row is unusable; a defect in THIS SERVICE (`ErrServiceDefect`, `reason=token_request_rejected` — the refresh request this service built was malformed, so neither stored credential was evaluated and there is nothing for an operator to repair); or the stored credential blob failed GCM authentication (`ErrCredentialDecryptionFailed`) — a rotated `CREDENTIAL_ENCRYPTION_KEY` or a corrupted row, and this path cannot tell them apart — re-saving credentials repairs the corrupted row, but no reconnect touches a rotated key, so the answer is the conservative one. **404**, also as on the toggle, is the third permanent answer: no connection row exists for this project and provider and the shared system row did not cover it, so there is nothing to repair and the caller is told to connect. Both were 503 before LFXV2-3065, which invited a retry that could never succeed. Support is per-platform (see below). **HubSpot (since LFXV2-2665):** the statistics response is checked on its raw bytes before decoding, so a duplicate key (case-folded duplicates on the envelope and `aggregate` levels only — the open maps are keyed exactly), malformed UTF-8, an unpaired surrogate escape, or an explicitly `null` counter now answers **503** rather than decoding to one of the values. |
| GET | `/projects/{projectId}/briefs/{briefId}/metrics` | `campaign_manager` | JSON | **Read every campaign on a brief in one request.** Same read-through as the campaign-scoped row above, fanned out across the brief's campaigns concurrently. `window` accepts the same closed vocabulary and applies to every campaign, with the same per-platform default fallback (X Ads cannot serve `last_30_days`, so with no window named its rows are read over `last_7_days` while the others use 30 — **each row reports the window IT was read over in `metrics.window`; the top-level `window` is the requested one and does not claim to cover every row**). **A per-campaign failure does NOT fail the request.** Every campaign gets a row, including unreadable ones, and each carries its own `status`: `ok` (the only status carrying `metrics`), `unsupported` (no `MetricsReader` for the platform, or the window exceeds what it can serve — the 400s of the campaign-scoped endpoint), `not_ready` (unprovisioned, or the platform reported no data in the window — includes the ordinary state of a staged email draft nobody has sent yet), `connection_problem` (unknown provenance, account mismatch, or an unusable connection — the operator must repair the connection; retrying will not help), and `failed` (the platform read itself failed; transient, retrying may help). **A non-`ok` row omits `metrics` entirely rather than carrying zeroes** — a zero is a measurement, and substituting one for a campaign that could not be read is indistinguishable from a campaign that genuinely served nothing. `reason` carries a fixed, consumer-safe sentence, never the adapter's error text, which can embed a platform response body or an operator-supplied account id. `ok_count` reports how many rows carry a measurement, so a consumer can see that a cross-campaign total covers 2 of 6 campaigns before presenting it. **There is no cross-channel cost total**: `cost_micros` is micro-units of each platform's own native currency and this service performs no FX conversion, so summing them would produce a figure with no currency. Each `ok` row also carries `pacing`: spend against what the flight expects **by now**, not against the whole budget — a campaign three days into a thirty-day flight is expected to have spent a tenth of it. `pacing.label` places `pct` on the same 50/90/100 ladder as the account monitors (product decision D2, 2026-10-13): below 50 `underspending`, 50–90 `normal`, above 90 up to and including exactly on plan `constrained`, above 100 `overspending`. **Before D2 this endpoint ran 50/100/130**, so a consumer will see values above 90% through 100% (exactly 100% included; exactly 90% stays `normal`) move from `normal` to `constrained` (now raising a `budget_constrained` item whose issue reads "Budget constrained"), and values above 100% through 130% move from `constrained` to `overspending` ("Spending ahead of plan"). Expected spend is prorated over the OVERLAP of the row's window with the campaign's flight, so a 7-day read is compared against 7 days of plan rather than the whole elapsed flight — and a window that precedes the flight (`last_month` for a campaign that started last week) yields `unknown` rather than pacing a correct zero spend as underspending. **The flight's `end_date` is INCLUSIVE — the campaign runs through the end of that day**, matching how every ad platform is asked for the same range, so a flight of `2026-08-17`..`2026-08-18` is two days of plan and one whose start equals its end is a valid single day. Before LFXV2-3314 this endpoint treated the end date as an exclusive midnight, which cut the last day off every flight: a two-day flight was priced as one (an on-plan campaign reported 200% and `overspending`), and on the final date the window/flight overlap collapsed to zero so `pacing` read `unknown` for that whole day. **A consumer that reconciled its own pacing against this endpoint will see figures move on short flights and on every flight's last day.** **A campaign in its first day is also `unknown`**: a minute into a 30-day $1000 flight the expected spend is two cents, so a zero would raise a HIGH-priority underspending item against a campaign whose only property is being new — and platform reporting lag means the measured spend is not trustworthy that early either. **`pacing.pct` is ABSENT, not zero, when pacing cannot be derived** (no budget, no usable flight, an unreadable budget), with `pacing.label` reading `unknown` — a `0` there would be indistinguishable from a campaign that spent nothing. Pacing is **per campaign only**: like `cost_micros` it is denominated in the platform's own currency, so pacing figures must never be totalled or averaged across rows. `action_items` is derived service-side from the readable rows, so every consumer applies the same thresholds rather than each deriving its own; each item carries a stable `rule` token (`zero_delivery`, `underspending`, `budget_constrained`, `low_ctr`, `no_conversions`) to group or link on, since the `issue` prose is free to be reworded. **`zero_delivery` waits for the flight to begin** — a campaign dispatched days before its start date has delivered nothing for the same reason it has spent nothing, and it uses the same one-elapsed-day floor as pacing so both agree on when an absence is evidence. It is also **paid-ads only** — the email channel bills nothing per send and its adapter always reports `cost_micros: 0` while mapping opens onto `impressions`, so absent spend there is the normal state and carries no delivery signal; an email delivered to every recipient but opened by none would otherwise be reported as a campaign that never ran. **It also suppresses the pacing items for that campaign**: something that never started is trivially at 0% of plan, and emitting both would hand the operator two `HIGH` findings with opposite remedies — one saying no budget change will fix it, the other saying to adjust the budget. **Every rule is gated on the campaign's status**, which carries both a provisioning state and the run state the toggle sets: a `paused` campaign raises nothing, because zero spend is the intended outcome of pausing it, and neither does a `pending` one, which has not necessarily reached the platform. **`no_conversions` flags real traffic that converts nobody** — zero MEASURED conversions over enough clicks to mean anything. It is gated on the platform reporting conversions **at all**: `metrics.conversions` is ABSENT (not `0`) for X and the email channel, none of which expose a campaign-level conversion count, and for Meta and Reddit unless their conversions reads apply (#550 and #857, see the campaign-scoped row), and the rule never fires on an absent count — a rule that fired because data is missing would flag every campaign on those platforms forever. Like `low_ctr`'s impression floor, it carries a click floor below which zero conversions is variance rather than a broken funnel. It fires only when the row's `metrics.conversions_status` is `reported` (#175): `unavailable`, `incomplete` and `no_conversions` carry no total and never fire it. **A row whose window does not overlap the flight raises no items either** — `last_month` for a campaign that started this month is a correct zero that means "not running yet". **Rows that could not be read raise no items**, so an empty `action_items` means nothing was flagged *among the readable rows* — check `ok_count` against the row count before presenting it as an all-clear. Request-level errors remain: `400` for an invalid `window` (refused before any platform is contacted), `404` for a missing or archived brief — a brief with no campaigns is **not** an error and returns an empty `rows` array, since that is what every brief looks like before it is dispatched. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/keyword-actions` | `campaign_manager` | JSON | Pause or remove Google Ads or Microsoft Advertising keywords on this campaign. **Google Ads is ALL-OR-NOTHING**: its batch is one atomic `adGroupCriteria:mutate` with partial failure disabled, so every action applied or none did — a caller stopping a budget leak is never left working out which half took effect, and on Google Ads `applied_count` therefore always equals the number requested (Microsoft Advertising is NOT atomic — see below). **`REMOVE` is IRREVERSIBLE** — Google cannot re-enable a removed criterion, only create a new one with a new id. There is deliberately no `ENABLE`: this surface only ever reduces what serves. Google Ads and Microsoft Advertising only; any other platform is **400**, as is a malformed batch (non-numeric ids, an unsupported action, a duplicated criterion, or a criterion outside this campaign's ad group). **409** when the change is refused before the ad platform is contacted — the campaign is unprovisioned (no platform campaign id, or no ad group), it belongs to a different ad account than the connection now resolves to, **it records no creating ad account at all** (`ErrCampaignProvenanceUnknown`: unlike the metrics reads, which proceed on an unrecorded tenant, this path FAILS CLOSED on both platforms — Google Ads is one customer shared across foundations and criterion ids are account-scoped bare numerics, so an unprovable tenant plus an irreversible `REMOVE` is not a risk worth taking; the message says re-dispatch, not reconnect, because there is no account to reconnect to), or the connection row is unusable; none is a 503 because waiting fixes none of them. **500** for the two operator-only defects the toggle also reports (an unusable LF system fallback, or a credential blob that failed GCM authentication), and **404** when no connection exists at all. **503** covers two DIFFERENT outcomes and the message is what separates them, so a client must read it rather than branch on the status alone: a DEFINITE upstream failure (nothing was applied — retry is the right remedy), and an **UNCONFIRMED** one where the mutate may ALREADY have been applied (a short or mismatched `adGroupCriteria:mutate` response, a 5xx, a timeout). The unconfirmed message says so and tells the caller to **verify the campaign's keywords in the platform before retrying** — retrying an irreversible `REMOVE` that already ran cannot undo it and only creates noise, so an ambiguous outcome deliberately does not get the same answer as a definite one. This mirrors the status toggle's unconfirmed arm. A malformed batch reports **400 even when the campaign is also unprovisioned**: a permanent input fault the caller must fix dominates a contingent state fault they can only wait on, matching the order both adapters validate in. Unlike the status toggle this takes **no `If-Match` and no write lock**: it persists nothing, so there is no version to bump and no index event — the keywords live upstream. **Microsoft Advertising (LFXV2-2665) is NOT atomic**, and the row says so per result rather than pretending otherwise: `PAUSE` is one `UpdateKeywords` (`PUT Keywords`, `{AdGroupId, Keywords:[{Id, Status:"Paused"}]}`) and `REMOVE` one `DeleteKeywords` (`DELETE Keywords`, `{AdGroupId, KeywordIds}`), PAUSE sent first, and Microsoft applies each item independently, naming the ones it rejected by `Index` in `PartialErrors`. The same guards run first and in the same order (batch, provisioning, ad group taken from the row, provenance FAILING CLOSED, account match), plus an ownership READ — `GetKeywordsByAdGroupId` (`POST Keywords/QueryByAdGroupId`) — that refuses (**400**, nothing changed) any keyword id that is not a live, non-deleted keyword of THIS campaign's ad group. The **200** then carries exactly one result per action in request order (`results[i]` answers `actions[i]`), each with `outcome` `APPLIED` / `FAILED` (with `error_code`) / `UNCONFIRMED`, no `resource_name` (Microsoft has none), and `applied_count` counts only `APPLIED`. An error Microsoft did not pin to an index makes every un-named item `UNCONFIRMED`; a refusal that follows a retried 429 is `UNCONFIRMED`, never `FAILED`. A Microsoft request answers **503** only when no call was answered item by item — unconfirmed for a 5xx, timeout, retried-429 refusal or unreadable 200, definite otherwise. Google Ads responses are unchanged: `resource_name` on every result, no `outcome`, `applied_count` equal to the request. **⚠️ Known limitation (Microsoft, documented, not fixed): a keyword PAUSED here is re-enabled by the next ACTIVATE of the campaign** (`PATCH …/status` → active), because the status cascade enables every keyword the campaign was created with and this endpoint persists nothing that would let it tell an operator's pause from the Paused state keywords are created in. There is no `ENABLE` action; to keep a keyword paused across a campaign pause/resume, pause it again after activating (or pause it in Microsoft Advertising), and to un-pause one, activate the campaign or enable it in Microsoft Advertising. A REMOVED keyword is NOT re-created — the cascade skips keywords no longer live. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/negative-keywords` | `campaign_manager` | JSON | **Add negative keywords to a live campaign (LFXV2-2665). Google Ads, Microsoft Advertising, Reddit and X** — any other platform is **400** before anything is contacted. Body `negative_keywords`: 1–60 (1–20 on X) of `{text, match_type}`; `match_type` is per platform and anything else is **400**: Google Ads `Broad`/`Phrase`/`Exact`, Microsoft `Exact` or `Phrase` ("The supported values for a negative keyword are Exact and Phrase"), X `Broad`/`Phrase`/`Exact`, Reddit `Broad` only (see the Reddit and X paragraph at the end of this row); `text` at most 100 characters (Microsoft's NegativeKeyword.Text limit) — **at most 80 on Google Ads**, its own `KeywordInfo.text` limit, refused with the same **400** before anything is contacted rather than reported as a platform rejection — of letters, digits, spaces and `& ' - .` with no two punctuation characters together (Microsoft's text policy refuses symbols such as `@ < > = { } [ ] \ ¤ §` and consecutive non-alphanumerics), the same text+match type at most once (refused, not de-duplicated, because results are positional). One `AddNegativeKeywordsToEntities` call (`POST EntityNegativeKeywords`, `EntityType: "Campaign"`, the campaign id taken from the row). Same guards as keyword-actions: batch first (a malformed batch is **400** even on an unprovisioned campaign), then provisioning, provenance (**fails closed**), account match — all **409** before Microsoft is contacted. **NOT ATOMIC**: the **200** carries one result per requested keyword in request order with `outcome` `APPLIED` (+ `negative_keyword_id`), `ALREADY_PRESENT` (Microsoft answered `CampaignServiceNegativeKeywordAlreadyExists`, 4335 — the requested state holds, so it counts toward `applied_count`), `FAILED` (+ `error_code`), or `UNCONFIRMED` (Microsoft answered but not about this keyword). A campaign-level (entity) error is a definite **503**. **NOT retried on 429** (an add with no idempotency key): a 429, 5xx, timeout or unreadable 200 is the **unconfirmed 503** — verify the campaign's negative keywords before retrying. Like keyword-actions it persists nothing, so **no `If-Match`, no write lock, no ETag, no index event**. **Reddit and X (LFXV2-2665)** — *Reddit*: appends to `targeting.excluded_keywords` of the ONE ad group this service created — a plain string list with no match type or id, at most 2,000 (Reddit v3 OpenAPI, read from a SHA-256-pinned copy) — through the same whole-targeting `PATCH` as `remove-keyword-targeting`, behind `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` (anything but exactly `true` is **400** before Reddit is contacted). Body `revision` is REQUIRED (from `get-keyword-targeting`; an empty or blank one is **400**) and a changed targeting is **409**; the read-compare-PATCH-re-read runs under the removal's per-ad-group lock (below), so another LFX write to the same ad group still in progress after a 10 s wait is **409** too, nothing sent; a keyword already excluded (exact text) is `ALREADY_PRESENT` and not resent, and when none is new nothing is written; a total over 2,000 array elements (null elements kept from the read count) is **409**. The same flag gates `remove-keyword-targeting`, so enabling it enables both. One PATCH, sent once (a 429 is UNCONFIRMED), then a re-read must show exactly the excluded list written and every other member unchanged, or the **unconfirmed 503**; new keywords share the write's outcome (`APPLIED`, `FAILED` with `REJECTED` or `NOT_SENT`, or `UNCONFIRMED`) and carry no `negative_keyword_id`, while `ALREADY_PRESENT` items keep theirs — a batch with any `ALREADY_PRESENT` item always gets the per-item **200**, and the 503 is reserved for a batch whose every item rode on an UNCONFIRMED write (a definite `REJECTED`/`NOT_SENT` write is answered per item). *X*: one `POST accounts/:account_id/targeting_criteria` per keyword (`line_item_id`, `operator_type=NE`, `targeting_type` `BROAD_KEYWORD`/`PHRASE_KEYWORD`/`EXACT_KEYWORD` for `Broad`/`Phrase`/`Exact`; `UNORDERED_KEYWORD` is deprecated and not offered; the 40-item batch endpoint is all-or-nothing so is not used), on the ONE line item this service created, through the account write pacer, sent once and never retried on 429; `revision` must be absent (**400** whenever the field is present, even as `""` — the handler refuses it by presence for Microsoft Advertising and X before any dispatcher is reached). The X add holds the same per-line-item lock as `add-keyword-targeting` (another LFX keyword add to the line item still in progress after a 10 s wait is **409**, nothing sent) and shares its cap: the line item's live criteria of every type plus the negatives this request would send over 60 is **409**, nothing sent. Before any POST the line item must be live and reported under THIS campaign and its criteria listed completely (else **409**); a keyword already negated with the same type (text compared under one Unicode simple-case-fold key, the same one used for request duplicates and the echo check) is `ALREADY_PRESENT` and not sent. Each item is `APPLIED` (+ `negative_keyword_id` = X's criterion id), `FAILED` with `error_code` `NOT_SENT` or `REJECTED` (X's own text is never returned), or `UNCONFIRMED` (transport, 3xx, 5xx, 429, or a 2xx not echoing the negated keyword sent); the call is a 503 only when every item is `UNCONFIRMED` (`NOT_SENT` is a definite outcome). Both platforms fail closed on provenance, as Microsoft does. **Google Ads (LFXV2-2665)** — negative `campaign_criterion` KEYWORD criteria at CAMPAIGN level, through the same `campaignCriteria:mutate` the create path attaches an exclusion list through; `revision` must be absent (**400** by presence, as on Microsoft and X). Same guard order: batch, provisioning, provenance (**fails closed**), account match — all before anything is written. **The mutate is ATOMIC** (`partialFailure` is never set on this path), which drives two differences from Microsoft. First, a READ of the campaign's live negatives (`campaign_criterion` with `negative = TRUE` and `type = 'KEYWORD'`; GAQL excludes `REMOVED` rows by default, so it returns exactly the live set) runs BEFORE the mutate: a keyword already excluded under the same Google match type — text compared under the same Unicode simple-case-fold key used for request duplicates — is `ALREADY_PRESENT`, carries the criterion id the campaign already holds, and is never sent, because one duplicate would fail the whole batch and take every acceptable keyword with it. That read is a pure read, so its failure is a definite **503** and the request stops rather than proceeding blind. Second, every keyword actually SENT shares ONE outcome: all `APPLIED` (+ `negative_keyword_id` = Google's criterion id), all `FAILED` with `REJECTED` or `NOT_SENT`, or all `UNCONFIRMED`; there is no partial result and none is invented. The call is a **503** only when NO item has a definite outcome — a batch that was entirely `ALREADY_PRESENT` never errors even though nothing was sent. Like the create path's exclusion list, nothing is persisted. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/ad-strength` | `campaign_manager` | JSON | **Read Google's Ad Strength for a Google Ads campaign (#768, `get-campaign-ad-strength`).** This service creates Google campaigns PAUSED, so this is how an operator sees the rating before enabling one. Read live and never persisted. First `campaign` itself, `ENABLED` or `PAUSED`: a campaign Google no longer holds, or one removed there, is **404** (`it may have been removed or deleted upstream`), never an empty rating — removing a campaign leaves its ads' status unchanged. Then two GAQL searches: `ad_group_ad` (`ad_strength`, `action_items`, `policy_summary.approval_status` and `policy_summary.review_status`, ad id and type, ad group id and name) for every `ENABLED`/`PAUSED` ad in an `ENABLED`/`PAUSED` ad group — Search RSA, Display RDA, Demand Gen — and `asset_group` (`ad_strength`) for every live Performance Max asset group; each ordered, capped at **50** (`truncated`). Both filter on the campaign's own Google id and **every returned row must name it** (the customer is shared across foundations), or the whole read fails **503**. `ad_strength` is Google's enum (`UNSPECIFIED`, `UNKNOWN`, `PENDING`, `NO_ADS`, `POOR`, `AVERAGE`, `GOOD`, `EXCELLENT`; a value outside it is reported `UNKNOWN`) and is **absent** when Google returned none — not rated, never `POOR`. Each ad's `approval_status` (`PolicyApprovalStatusEnum`: `DISAPPROVED`, `APPROVED_LIMITED`, `APPROVED`, …) and `review_status` (`PolicyReviewStatusEnum`) are Google's v23 policy summary (#814): a value outside the enum is reported `UNKNOWN`, and each is **absent** when Google returned none. `action_items` are Google's own suggestions, verbatim, blanks dropped, at most 20 per ad; asset groups carry none. Guards: any platform but Google Ads **400**; unprovisioned **409**; a row that does not record its creating customer **409** (re-dispatch) and a different customer than the connection **409**, both before Google is contacted; no connection **404**; unusable connection or no ad account selected **409**; LF system connection unusable or missing, or undecryptable credentials, **500**; any upstream or untrustworthy answer (foreign row, duplicate key, malformed UTF-8, missing id) **503** with no platform text. See [ad-strength-google](knowledge/architecture/ad-strength-google.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/search-terms` | `campaign_manager` | JSON | **Read a Google Ads campaign's search terms (#935, `get-campaign-search-terms`).** One `search_term_view` GAQL query filtered on the campaign's Google id, after a check that Google still holds the campaign ENABLED or PAUSED, over the account monitor's trailing `days` (7..90, default 30) UTC days. Per term: `search_term`, `ad_group_id`, `status` (ADDED, EXCLUDED, ADDED_EXCLUDED, NONE or UNKNOWN), `added`, `excluded`, `impressions`, `clicks`, `cost_micros` (in `currency`, the customer's own, absent when not named consistently) and `conversions`; at most 200 by impressions, `truncated` when there were more. A Performance Max campaign is read from `campaign_search_term_view` (#1022): `source` names the view, and `missing_fields` names `ad_group_id`, `status`, `added` and `excluded`, which its rows omit; those four row fields are optional since #1022, so typed clients must handle their absence. Google withholds low-volume queries, so the terms need not add up to the campaign. Read live, never persisted, no flag. Add a term as a negative with `POST .../negative-keywords`. Guards: any platform but Google Ads **400**; unprovisioned, no recorded customer, another customer than the connection, no account selected or connection not usable **409**; no connection, or Google holds no live campaign with this id, **404**; LF system connection missing or unusable, or undecryptable credentials, **500**; any upstream or untrusted answer (a campaign with no channel type, a row for another campaign, a missing term, a non-canonical ad group id on `search_term_view`, a repeated term in one ad group or, for Performance Max, in the campaign, an unreadable or negative metric) **503**. See [search-terms-google](knowledge/architecture/search-terms-google.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-bid-strategy` | `campaign_manager` | JSON | **Read a Google Ads campaign's bid strategy (G27, #954, `get-google-bid-strategy`).** One GAQL read: `channel_type`, `google_type` (bidding_strategy_type), `strategy` in the create path's vocabulary, `target_cpa`, `target_roas`, `portfolio`, and `allowed_strategies` (the channel's create-path set; empty for an adopted, removed or portfolio campaign). Not gated. 400 for a non-Google campaign. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-ads` | `campaign_manager` | JSON | **List a Google Ads campaign's ads (C17, #1021, `list-google-ads`).** Each ad's `ad_group_id`, `ad_group_name`, `ad_group_status`, `ad_id`, `ad_type`, `status`, `deliberately_paused` and `ad_group_deliberately_paused` (#1111), plus the row ETag (for both Google status levers). Not gated. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-ad-groups/{ad_group_id}/ads/{ad_id}/status` | `campaign_manager` | JSON | **Pause or resume ONE Google ad (C17, #1021, `toggle-google-ad-status`).** `If-Match`; body `status` ACTIVE or PAUSED. Reads first, one `adGroupAds:mutate`; reports `ad_group_left_without_active_ad`. A pause is recorded so a campaign resume leaves the ad PAUSED. 400 while `GOOGLE_ADS_AD_STATUS_ENABLED` is not `true`; 409 for an ad not in the campaign, removed, PMax or adopted; 503 when unconfirmed. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-ad-groups/{ad_group_id}/status` | `campaign_manager` | JSON | **Pause or resume ONE Google ad group (C17, #1111, `toggle-google-ad-group-status`).** `If-Match`; body `status`. One `adGroups:mutate`, then a re-read. A resume passes the campaign resume's gates; a pause is recorded so a campaign resume leaves the group PAUSED. 400 while `GOOGLE_ADS_AD_GROUP_STATUS_ENABLED` is not `true`; 409 for a gate refusal or a group not in the campaign; 503 when unconfirmed. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-ad-groups` | `campaign_manager` | JSON | **Add ONE ad group to a live Google Ads Search campaign (C17 step 3, #1116, `add-google-ad-group`).** `If-Match`; body `name`, `cpc_bid`, `keywords[]`, `ads[]` (1-3). Created PAUSED by the create's cascade, ads copying the campaign's one final URL; recorded on the row as deliberately paused, so it goes live through `toggle-google-ad-group-status`. 201. 400 while `GOOGLE_ADS_AD_GROUP_ADD_ENABLED` is not `true` or for the create's rules; 409 for a non-Search campaign, a duplicate name, no single final URL, a `cpc_bid` without Manual CPC, or groups carrying demographic exclusions; 503 when incomplete or unconfirmed. |
| PATCH | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-bid-strategy` | `campaign_manager` | JSON | **Change a live Google Ads campaign's bid strategy and/or target (G27, #954, `update-google-bid-strategy`).** Body: `strategy` (manual-cpc, maximize-clicks, maximize-conversions, target-cpa, maximize-conversion-value, target-roas) and optional `target_cpa` / `target_roas`, under the create path's rules for the campaign's channel. One `campaigns:mutate`; nothing persisted. 400 while `GOOGLE_ADS_BID_STRATEGY_UPDATE_ENABLED` is not `true`, or for a strategy or target the channel refuses; 409 for an adopted, removed or portfolio campaign; 503 when unconfirmed. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-locations` | `campaign_manager` | JSON | **Read a Google Ads campaign's locations (C18, #1060, `get-google-locations`).** Targeted and excluded geo target constant ids, radius target count, `editable`. Not gated. |
| PUT | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-locations` | `campaign_manager` | JSON | **Set a live Google Ads campaign's locations (C18, #1060, `update-google-locations`).** Body: `geo_targets` (full list) and optional `excluded_geo_targets` (absent keeps them; `clear_excluded_geo_targets: true` clears them). One `campaignCriteria:mutate`. 400 while `GOOGLE_ADS_LOCATION_UPDATE_ENABLED` is not `true` or the change leaves no location; 409 for an adopted, removed, Demand Gen or other-channel campaign; 503 when unconfirmed. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-campaign-assets` | `campaign_manager` | JSON | **Read a Google Ads campaign's sitelinks, callouts and structured snippets (C19, #1069, `get-google-campaign-assets`).** Campaign-level links with content and status, `automatic_links`, `editable_types`. Not gated. |
| PUT | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-campaign-assets` | `campaign_manager` | JSON | **Set a live Google Ads campaign's sitelinks, callouts and/or structured snippets (C19, #1069, `update-google-campaign-assets`).** Body: `sitelinks`, `callouts`, `structured_snippets` (each the full new list; absent keeps it) and `clear`. Create path's asset rules; one `googleAds:mutate`, adds before removes. 400 while `GOOGLE_ADS_ASSET_UPDATE_ENABLED` is not `true` or for a refused list; 409 for an adopted, removed or other-channel campaign or a paused link; 503 when unconfirmed. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-search-themes` | `campaign_manager` | JSON | **Read a PMax campaign's asset groups and search themes (C20, #1076, `get-google-search-themes`).** Not gated. |
| PUT | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-asset-groups/{asset_group_id}/search-themes` | `campaign_manager` | JSON | **Set one asset group's search themes (C20, #1076, `update-google-search-themes`).** Body `search_themes` (full list, max 50) or `clear_search_themes`. One `assetGroupSignals:mutate`. 400 while `GOOGLE_ADS_PMAX_SEARCH_THEMES_UPDATE_ENABLED` is not `true`; 503 when unconfirmed. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-ad-schedules` | `campaign_manager` | JSON | **Read a Google Ads campaign's ad schedule (C18, #1079, `get-google-ad-schedules`).** Not gated. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-ad-groups/{adGroupId}/ads/{adId}/text` | `campaign_manager` | JSON | **Read one Google ad's text (C17, #1101, `get-google-ad-text`).** Not gated. |
| PUT | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-ad-groups/{adGroupId}/ads/{adId}/text` | `campaign_manager` | JSON | **Change one live Google ad's text in place (C17, #1101, `update-google-ad-text`).** One `ads:mutate`. 400 while `GOOGLE_ADS_AD_TEXT_UPDATE_ENABLED` is not `true`; 409 for an adopted or removed campaign or ad, or an ad type it does not edit; 503 when unconfirmed. |
| PUT | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-ad-schedules` | `campaign_manager` | JSON | **Set a live Google Ads campaign's ad schedule (C18, #1079, `update-google-ad-schedules`).** Body `ad_schedules` (full list) or `clear_ad_schedules`. One `campaignCriteria:mutate`. 400 while `GOOGLE_ADS_AD_SCHEDULE_UPDATE_ENABLED` is not `true`; 409 for an adopted, removed or other-channel campaign; 503 when unconfirmed. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/conversions-by-action` | `campaign_manager` | JSON | **Read a Google Ads campaign's conversions by conversion action (#952, `get-campaign-conversions-by-action`).** After the search terms read's live-campaign check, one GAQL query on `campaign` segmented by `segments.conversion_action` and one unsegmented query for view-through conversions, both filtered on the campaign's Google id, over the account monitor's trailing `days` (7..90, default 30) UTC days. Per action: `conversion_action_id`, `conversion_action_name` (absent when Google returned none), `conversions`, `all_conversions` and `conversions_value` (in `currency`, the customer's own, absent when not named consistently); at most 100 by conversions, `truncated` when there were more. `view_through_conversions` is campaign-level, because Google cannot segment it by action. Read live, never persisted, no flag. Guards and statuses are the search terms read's; **503** also for an action owned by neither this customer nor its conversion-tracking owner, a repeated action, an unusable figure or more than one view-through row. See [conversions-by-action-google](knowledge/architecture/conversions-by-action-google.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/results-by-channel` | `campaign_manager` | JSON | **Read a Google Ads Performance Max or Demand Gen campaign's results by channel (#1026, `get-campaign-results-by-channel`).** One `campaign` GAQL query segmented by `segments.ad_network_type` over the trailing `days` (7..90, default 30). Per network: `network` (Google's value, open set), `label`, `impressions`, `clicks`, `cost_micros` (in `currency`) and `conversions`; plus `campaign_type`. Read live, no flag. **400** for another platform or campaign type; **409**/**404**/**500** as the search terms read; **503** for an untrusted answer (no campaign type, another campaign, a repeated network, more than 50 rows, a bad metric). See [results-by-channel-google](knowledge/architecture/results-by-channel-google.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/asset-results` | `campaign_manager` | JSON | **Read a Google Ads Search, Demand Gen or Performance Max campaign's results per asset (#1034, `get-campaign-asset-results`).** `ad_group_ad_asset_view` (per ad: `performance_label`, `pinned_field`, `enabled`) or, for PMax, `asset_group_asset` (per asset group: `status`); each row has the asset, its `field_type`, impressions, clicks, `cost_micros` and conversions; fields the view lacks are absent and named in `missing_fields`. Trailing `days` (7..90, default 30), at most 200 (`truncated`). Read live, no flag. **400** for another platform, Display (no per-asset data for responsive display ads) or another type; other statuses as the results by channel read. See [asset-results-google](knowledge/architecture/asset-results-google.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/placements` | `campaign_manager` | JSON | **Read a Google Ads Display, Demand Gen or Performance Max campaign's placements (#1028, `get-campaign-placements`).** `detail_placement_view` (per ad group: impressions, clicks, `cost_micros`, conversions) or, for PMax, `performance_max_placement_view` (impressions only; the rest absent and named in `missing_fields`), over the trailing `days` (7..90, default 30), at most 200 (`truncated`). Read live, no flag. **400** for another platform or campaign type; other statuses as the results by channel read. See [placements-google](knowledge/architecture/placements-google.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/recommendations` | `campaign_manager` | JSON | **Read a Google Ads campaign's recommendations and optimization score (#1098, `get-campaign-recommendations`).** Any campaign type. `optimization_score` (0..1) and its weight, then per recommendation `resource_name`, `type` (open set), `dismissed` and `impact` `{base, potential}` (impressions, clicks, `cost_micros` in `currency`, conversions, conversions_value); absent when Google gave none. At most 100 (`truncated`). Read live, no flag. **400** for another platform; other statuses as the placements read. See [recommendations-google](knowledge/architecture/recommendations-google.md). |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/recommendations/changes` | `campaign_manager` | JSON | **Apply or dismiss one Google recommendation (#1098 part 2, `change-google-recommendation`).** Body `{recommendation_resource_name, action: apply|dismiss}`. Apply: KEYWORD only, on a Search campaign that bids automatically (manual CPC is 409), into an ad group this service created, no bid, also needs `GOOGLE_ADS_KEYWORD_ADD_ENABLED`; dismiss: any type. One call, then a read back. Response `{resource_name, type, action, outcome: APPLIED|DISMISSED|ALREADY_DISMISSED, keyword?}`. 400 while `GOOGLE_ADS_RECOMMENDATIONS_APPLY_ENABLED` is not `true` or for another type; 409 for an adopted or removed campaign; 404 when gone or another campaign's; 503 when unconfirmed. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/google-negatives` | `campaign_manager` | JSON | **Read a Google Ads campaign's negatives (G29, #955, `get-google-campaign-negatives`).** `negative_keywords` (`criterion_id`, `text`, `match_type` Exact/Phrase/Broad: the campaign-level negative KEYWORD criteria) and `shared_negative_lists` (`resource_name`, `id`, `name`: ENABLED links to NEGATIVE_KEYWORDS shared sets), every row checked to name this campaign and customer. Read live, never persisted, no flag. It does not check that the campaign still exists or is not REMOVED in Google Ads: a campaign id Google returns no rows for reads as empty lists, not an error. Any platform but Google Ads **400**; unprovisioned, no recorded customer, another customer or an unusable connection **409**; no connection **404**; LF system connection unusable **500**; upstream or untrusted answer **503**. See [negative-edits-google](knowledge/architecture/negative-edits-google.md). |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/negative-keywords/removals` | `campaign_manager` | JSON | **Remove negative keywords from a live Google Ads campaign (G29, #955, `remove-google-negative-keywords`).** Gate `GOOGLE_ADS_NEGATIVE_KEYWORD_REMOVE_ENABLED` (exact `"true"`, off **400**). Body `{"criterion_ids": ["4012345678"]}` (1-60, distinct). Guards as for the read, then every id must be a negative keyword criterion the campaign holds (**400**, nothing removed). One atomic `campaignCriteria:mutate` of REMOVE operations, sent once: every result `APPLIED`, `FAILED` (`NOT_SENT`/`REJECTED`), or the unconfirmed **503**. Response `{campaign_id, results: [{criterion_id, outcome, error_code?}], removed_count}`. Persists nothing. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/shared-negative-lists` | `campaign_manager` + global_marketing_ops | JSON | **Attach or detach shared negative keyword lists on a live Google Ads campaign (G29, #955, `change-google-shared-negative-lists`).** Same gate. Body `{"attach": [...], "detach": [...]}` of `customers/{id}/sharedSets/{id}` (at most 20 each, at least one in all, none twice). global_marketing_ops on the project is required (**403**; **503** when it cannot be checked), as at create. Attaches must be ENABLED NEGATIVE_KEYWORDS sets of the campaign's customer and detaches attached to the campaign (**400**); an attach already there is `ALREADY_PRESENT`, not sent; more than 20 lists afterwards **409**. One atomic `campaignSharedSets:mutate`, sent once. Response `{campaign_id, results: [{resource_name, action, outcome, error_code?}], applied_count}`. Persists nothing. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/creative-performance` | `campaign_manager` | JSON | **Read a LinkedIn campaign's delivery per creative (#917, `get-campaign-creative-performance`).** One Ad Analytics `pivot=CREATIVE` request filtered by the campaign and its recorded ad account, over the account monitor's trailing `days` (7..90, default 30) UTC days, or `start_date`..`end_date` (#984: UTC days, both inclusive, at least 2, within the last 6 months, not after today; 400 otherwise), projecting the monitor's field set: per creative `impressions`, `clicks`, `ctr` (percent), `spend` (costInLocalCurrency, in `currency`, the ad account's), `conversions`, `leads`, `lead_form_opens`, and `engagement` (#931: `video_views`, `video_completions`, `landing_page_clicks`, `total_engagements`, `document_first_quartile_completions`, `document_completions`, `reach` / `frequency` where `LINKEDIN_ADS_REACH_ENABLED` is `"true"`, and `member_follows` / `member_profile_clicks` (#1008) where `LINKEDIN_ADS_MEMBER_METRICS_ENABLED` is `"true"`; each absent when not measured, the object absent when nothing was). `spend` is **absent** when LinkedIn's value is an explicit null or would not parse, and `conversions`, `leads` and `lead_form_opens` when LinkedIn did not report them, never a stand-in 0 (an omitted `costInLocalCurrency` reads as 0 spend, as on the account monitor). A creative with no delivery is absent. Read live, never persisted; the read itself has no flag, but `engagement.reach` and `engagement.frequency` need `LINKEDIN_ADS_REACH_ENABLED` and are absent without it; `member_follows` / `member_profile_clicks` (#1008) likewise need `LINKEDIN_ADS_MEMBER_METRICS_ENABLED`. Guards: any platform but LinkedIn **400**; unprovisioned, no recorded account, another account than the connection, no account selected or connection not usable **409**; no connection **404**; LF system connection missing or unusable, or undecryptable credentials, **500**; any upstream or untrusted answer (repeated key, next page, 15,000 elements, an element naming no creative, more than one, or one twice, a null or negative count or clicks without impressions) **503** with no platform text. See [linkedin-creative-performance](knowledge/architecture/linkedin-creative-performance.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/conversion-performance` | `campaign_manager` | JSON | **Read a LinkedIn campaign's conversions per conversion rule (#938, `get-campaign-conversion-performance`).** One Ad Analytics `pivot=CONVERSION` request filtered by the campaign and its recorded ad account, over the account monitor's trailing `days` (7..90, default 30) UTC days, or `start_date`..`end_date` (#984: UTC days, both inclusive, at least 2, within the last 6 months, not after today; 400 otherwise), projecting only documented conversion fields. Per rule: `rule_id`, `rule_name` (best-effort from the account's conversion rules), `conversions`, `post_click_conversions`, `post_view_conversions` and `conversion_value` in the account's `currency`; an unreported count or value is absent, never 0, and a rule with nothing to report is absent. Read-only, no flag. **400** other platforms; **409** unprovisioned, provenance or account mismatch, or connection unusable; **404** no connection; **500** system connection or credentials; **503** LinkedIn failed or its answer could not be trusted (repeated key, next page, element ceiling, an element naming no rule or one twice, a count that is not a whole non-negative number). See [LinkedIn Conversion Performance](knowledge/architecture/linkedin-conversion-performance.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/daily-performance` | `campaign_manager` | JSON | **Read a LinkedIn or Meta campaign's delivery per day (#984, #1009, `get-campaign-daily-performance`).** LinkedIn: one Ad Analytics `pivot=CAMPAIGN`, `timeGranularity=DAILY` request filtered by the campaign and its recorded ad account, over trailing `days` (7..90, default 30) or `start_date`..`end_date` (the creative read's range rules; within LinkedIn's 6 months of daily data). Meta: one Insights `time_increment=1` read, over the same `days` or a range that may be one day and may start up to 37 months back; the days are the ad account's own, and `leads` and `lead_form_opens` are never set. `daily`: one row per day with delivery, oldest first: `date`, `impressions`, `clicks`, `ctr`, `spend`, `conversions`, `leads`, `lead_form_opens` (absent when not measured). Read-only, no flag of its own; Meta `conversions` need `META_CONVERSIONS_METRICS_ENABLED`. Any platform but LinkedIn and Meta **400**. **503** when the platform's answer could be partial (LinkedIn: 15,000-element ceiling, next page; Meta: paging that does not end) or cannot be trusted (another campaign, a day outside the window, repeated or not a single day; on Meta also an unreadable account, counter, spend or currency). **409** also when the stored Meta campaign id is not valid or Meta reports the campaign under another ad account. Other statuses as the creative read. See [linkedin-daily-performance](knowledge/architecture/linkedin-daily-performance.md) and [meta-daily-performance](knowledge/architecture/meta-daily-performance.md). |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/keyword-targeting` | `campaign_manager` | JSON | **Read the keyword TARGETING of a Reddit or X campaign (LFXV2-2665, `get-keyword-targeting`).** On these two platforms a keyword is an entry in the targeting of the ONE ad group (Reddit) or line item (X) this service created, not a criterion with a status, so it cannot be paused — only removed. Read live, never persisted. Response: `platform`, `targeting_entity_id` (the ad group / line item), `keywords` (positive keywords only, in the platform's order; each `{keyword}` on Reddit, `{keyword, criterion_id, match_type}` on X), and on Reddit `revision` — a `sha256:` fingerprint of the ad group's WHOLE targeting, which a removal must send back. **Reddit** keywords come from `redditConfig.keywords` at create. **X: the create path sets NO targeting criteria**, so a campaign this service created reads as an empty list until an operator adds keywords in X Ads Manager. Before anything is returned the row must record the ad group / line item, the campaign's ad account must match the connection, and the platform must report the ad group / line item under THIS campaign. Any other platform is **400**. **409** unprovisioned, no recorded ad group / line item, a different ad account, the ad group / line item gone or reporting another campaign, or a targeting that is not a legible keyword list. **503** when the platform could not be read. No per-keyword metrics: see `docs/knowledge/architecture/keyword-targeting-reddit-x.md`. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/keyword-targeting/removals` | `campaign_manager` | JSON | **Remove keywords from a Reddit or X campaign's keyword targeting (LFXV2-2665, `remove-keyword-targeting`).** Body `keywords`: 1–20 items — `{keyword}` on Reddit (compared and echoed exactly as sent — no trimming or case folding; all-whitespace is 400), `{criterion_id}` on X — and on Reddit `revision` from the read (must be absent on X). Persists nothing: no `If-Match`, no ETag. Guards, all before anything changes: the batch; provisioning; provenance FAILS CLOSED (a row recording no creating account is 409, re-dispatch); the account match; the ad group / line item is read and must report THIS campaign; every named keyword must be in its current targeting (an X criterion id from any other line item, a negated keyword or a non-keyword criterion is 400). **Refused (409) when it would remove every keyword** — the ad group / line item would stop being keyword-targeted and serve to its other targeting alone, a widening. **Reddit**: one PATCH of the ad group carrying the WHOLE targeting object exactly as read with the named keywords taken out (Reddit replaces targeting as a whole), only if the targeting's fingerprint still equals `revision` (else **409**, nothing written); the fresh read, the compare, the PATCH and the confirming re-read run under a per-ad-group lock shared by every replica (a Postgres advisory lock), so two LFX writes on one ad group — a removal and a negative add, say — cannot both pass the revision check before either PATCH lands, and one that cannot get the lock within 10 s is **409** with nothing sent (retry after reading the targeting again); after an UNCONFIRMED write (PATCH sent, outcome not confirmed — including a negative add answered per item with an UNCONFIRMED keyword) the lock is kept a further 15 s, detached from the request and released at shutdown, because Reddit may still apply the write and would then overwrite the next LFX write from its stale snapshot — a finite cooldown narrows that window but cannot guarantee the upstream write has finished; an edit made OUTSIDE LFX between the read and the PATCH is not excluded — Reddit offers no conditional write — and is overwritten without the re-read noticing; then a re-read must show exactly the written keywords and no other targeting member changed, or the outcome is UNCONFIRMED. All items share one outcome. **Default-OFF** behind `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED="true"` (otherwise **400**): the whole-object round trip has not been exercised against a live ad account. **X**: one `DELETE targeting_criteria/{id}` per item, in request order, never retried on a 429, each with its own `outcome` (APPLIED / FAILED / UNCONFIRMED) and `error_code` (`NOT_SENT`, `NOT_FOUND`, `REJECTED`, `WOULD_EMPTY`); the targeting is re-listed before EACH delete, and an item whose criterion has meanwhile gone (`NOT_FOUND`) or that is now the last keyword (`WOULD_EMPTY`) is not sent, so a concurrent removal cannot combine with this one to empty the line item (the moment between that re-list and the DELETE remains); `applied_count` counts APPLIED. **503** only when no item got a definite answer; its MESSAGE separates a definite failure (retry) from an UNCONFIRMED one (read the targeting again first). Platform text is never returned. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/keyword-targeting/additions` | `campaign_manager` | JSON | **Add POSITIVE keywords to an X or Reddit campaign's keyword targeting (#564 gap 12, #891, `add-keyword-targeting`), or to an ad group of a live Google Ads Search campaign (G28, #926)** — the counterpart of the removal above. **Google Ads:** gate `GOOGLE_ADS_KEYWORD_ADD_ENABLED` (exact `"true"`, off is `400`). Body `{"keyword_entries": [{"text": "kubernetes security", "match_type": "Exact"|"Phrase"|"Broad", "cpc_bid"?: 1.5}], "ad_group_id"?: "158201342877"}` — `keywords` is refused (`400`), and `keyword_entries`/`ad_group_id` are refused on X and Reddit. The create path's keyword rules: each text trimmed with whitespace runs collapsed, 1–80 characters of letters, digits, spaces and `& ' . -` (the negative add's characters), match type Exact/Phrase/Broad, `cpc_bid` 0.01–100000 in the account currency (0/absent = none), a case-insensitive repeat of text + match type dropped and one naming a different bid `400`; 1–20 distinct keywords. `ad_group_id` must be an ad group the campaign row records (`400` otherwise); omitted, the campaign's only recorded ad group is used (several: `409`). Provenance FAILS CLOSED and the account must match the connection. The campaign is read: gone `404`, not `SEARCH` `409`, a `cpc_bid` under anything but `MANUAL_CPC` `409`. The ad group's live positive keywords are read; one with the same text (case and repeated whitespace ignored) and match type is `ALREADY_PRESENT` with its `criterion_id` and not sent (a `cpc_bid` sent with it is not applied); one there PAUSED is `FAILED` `PAUSED`, also not sent — it does not serve. Each other keyword is its OWN `adGroupCriteria:mutate` (one ENABLED keyword criterion, `cpcBidMicros` when a bid was given), sent once, in order: `APPLIED` + `criterion_id`; `FAILED` `REJECTED` when Google refused it (the next keyword is still sent); `FAILED` `NOT_SENT` when it never left the service; `UNCONFIRMED` when the answer is ambiguous, after which the rest are `FAILED` `NOT_SENT`. Results carry `match_type`; the response carries `ad_group_id`. `503` only when no keyword got a definite answer. **Not exercised against a live Google Ads account.** **X and Reddit:** body `{"keywords": ["kubernetes", "cloud native"]}` with the create-time `twitterConfig.keywords` rules (#574) — each trimmed, 1–80 characters, no control character, a case-insensitive repeat dropped (first spelling kept) — and 1–20 distinct keywords per request. Persists nothing: no `If-Match`, no ETag. Any platform but Google Ads, X and Reddit is `400`; provisioning and provenance (FAILS CLOSED) and the ad account against the project's connection are checked before anything changes. Response `{"campaign_id", "results": [{"keyword", "criterion_id"?, "outcome": "APPLIED"|"ALREADY_PRESENT"|"FAILED"|"UNCONFIRMED", "error_code"?: "NOT_SENT"|"REJECTED"}], "applied_count"}` — one result per DISTINCT normalized keyword in request order; `applied_count` counts APPLIED and ALREADY_PRESENT. A keyword already targeted (case and repeated whitespace ignored) is `ALREADY_PRESENT` and not sent. A 429 is UNCONFIRMED, never retried. `503` only when no keyword got a definite answer, worded as unconfirmed (read the targeting before retrying). Role gating is the removal's: `campaign_manager` via the `/briefs/**` rule. **X:** the gate `TWITTER_KEYWORD_ADD_ENABLED` (exact `"true"`, off by default — off is `400`). Each keyword becomes one `BROAD_KEYWORD` targeting criterion with `operator_type` `EQ` (`POST accounts/:account_id/targeting_criteria`, each its own paced POST inside the 45 s mutation timeout) on the ONE line item this service created, read live and reported under THIS campaign, its criteria listed completely. The line item may hold at most **60 targeting criteria** (the per-create cap) counting every live criterion plus the keywords this request would send (`409`, nothing sent). An already-targeted keyword carries that criterion's id. A per-line-item lock shared by every replica is held from the criteria read through the last POST (kept 15 s after an UNCONFIRMED POST); a second LFX add still waiting after 10 s is `409`. **Not exercised against a live X account.** **Reddit:** both `REDDIT_KEYWORD_ADD_ENABLED` and `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` exact `"true"` (off is `400`). The keywords are appended to the campaign's keyword ad group (the keyword group of a split create, else its one ad group) in ONE whole-targeting PATCH that keeps every other member, under the per-ad-group lock the removal uses, then confirmed by a re-read. A campaign with no keyword-targeted ad group is `409` (none is created); more than **1000** keywords in total is `409`, nothing sent. No `criterion_id`. See docs/knowledge/architecture/keyword-targeting-reddit-x.md. **Not exercised against a live Reddit account.** |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/meta-ad-sets` | `campaign_manager` | JSON | **Read the AD SETS of a Meta campaign live (LFXV2-2665, `list-meta-ad-sets`).** Optional `window` (the metrics vocabulary; default `last_30_days`, anything else `400`). A pure read, never persisted, no ETag. Per ad set: `id`, `name`, `status` (configured), `effective_status`, `bid_strategy`, its OWN budget as `budget_type` (`daily`/`lifetime`) + `budget_amount` (whole units of `currency`, two decimals, from Meta's minor units with the account currency's own offset — the settings readback's rendering; ABSENT under Campaign Budget Optimization, or when the currency's scale is not in the supported map, never guessed), and `impressions`, `clicks`, `cost_micros`, `ctr` over the window, plus `recorded: true` on the one ad set this service created (the row's recorded ad set id; none on an adopted row) and `deliberately_paused: true` on that ad set when the campaign row holds a deliberate pause of it made through the ad-set toggle — this service's record, not Meta's: a campaign resume leaves it PAUSED until it is resumed through the ad-set toggle (normally also true after an UNCONFIRMED pause, but not guaranteed: after a `503` saying the record could not be confirmed or the write lock was lost, re-read it and pause again if it is false). An ad set that delivered in the window but that Meta's listing no longer returns (deleted/archived since) is reported with `listed: false` and its counters only, so the campaign's spend is never under-reported. Per ad set also `issues` (Meta brief E4): its `issues_info` entries (`error_code`, `error_summary`, `error_message`, `error_type` HARD_ERROR/SOFT_ERROR, `level`; Meta's free text bounded and stripped of control characters, at most 10), absent when Meta reports none. And `learning_phase` (#993, `learning_stage_info`): `status` LEARNING, SUCCESS or FAIL, and `conversions` since the last significant edit (absent on SUCCESS, where Meta always sends 0); absent when Meta sends none, which it does for ad sets that are not active, Dynamic Creative ad sets and some ad accounts, or when the status cannot be read. Upstream: `GET /{campaign_id}/adsets?fields=id,name,status,effective_status,issues_info,learning_stage_info,daily_budget,lifetime_budget,bid_strategy,campaign_id,account_id&limit=100` (cursor paging, at most 10 pages), `GET /act_{id}?fields=currency`, and ONE `GET /act_{id}/insights?level=adset&fields=adset_id,campaign_id,impressions,clicks,spend,account_currency&filtering=[campaign.id EQUAL {id}]&date_preset=…&limit=500` (cursor paging, at most 20 pages). Every page is checked as RAW BYTES (`identityjson`: duplicated keys incl. case-folded ones, malformed UTF-8, unpaired surrogates) before it is decoded; every listed ad set must report THIS campaign and the connection's account; every Insights row must name this campaign, a canonical ad set id at most once, and the account's currency; an explicit `null` counter is refused while an absent one is `0`. All or nothing. **`400`** for a non-Meta campaign or a bad window. **`409`** when the row has no platform campaign id, does not record the ad account it was created under, records a different account than the connection, or Meta reports an ad set under another account; also for an unusable Meta connection or one with no ad account selected, and for a stored platform campaign id that is not a valid Meta id (decided locally). **`404` for a missing campaign ROW or a project with no Meta connection** — nothing Meta says is ever a `404`: its 100/33 on the campaign is a `503` (the settings readback's rule). `500` for the LF system connection, credential decryption or a service defect. **`503`** for anything unverifiable; the message is fixed text, never Meta's. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/meta-ad-sets/{ad_set_id}/ads` | `campaign_manager` | JSON | **Read the ADS under ONE ad set of a Meta campaign live (decision D7 first step, `list-meta-ads`). STRICTLY READ-ONLY** — an ad is paused or resumed with `POST .../meta-ad-sets/{ad_set_id}/ads/{ad_id}/status` (below); each ad also carries `deliberately_paused`, that lever's record (true only for an ad of the recorded ad set paused through it). Optional `window` (the metrics vocabulary; default `last_30_days`, anything else `400`); `ad_set_id` 1–32 digits without a leading zero (`400`, before any connection work). A pure read, never persisted, no ETag. Per ad: `id`, `name`, `status` (configured), `effective_status`, `creative_id`, `creative_name`, and `impressions`, `clicks`, `cost_micros`, `ctr` over the window; `review_reasons` (Meta brief E4: the `ad_review_feedback` entries, `scope` global or a placement, `key`, `description`, at most 10), `issues` (its `issues_info`, as on the ad-set read) and `quality_ranking`, `engagement_rate_ranking`, `conversion_rate_ranking` (Meta brief E5: verbatim Insights tokens such as ABOVE_AVERAGE or BELOW_AVERAGE_35; Meta ranks an ad only once it has enough impressions), each absent when Meta reports none — a malformed review, issue or ranking value is dropped, never failing the read; an ad that delivered but that the listing did not return is reported with `listed: false` and its counters only. `truncated: true` when the ad LISTING hit its cap (5 pages of 100) — `ads` then holds the ads read so far; delivery is never truncated (the Insights read is all or nothing). Upstream: `GET /{ad_set_id}?fields=id,campaign_id,account_id,status` FIRST — it must report THIS campaign under the connection's account (`409` otherwise, nothing else read); then `GET /{ad_set_id}/ads?fields=id,name,status,effective_status,ad_review_feedback,issues_info,creative{id,name},adset_id,campaign_id,account_id&limit=100` (cursor paging), `GET /act_{id}?fields=currency`, and ONE `GET /act_{id}/insights?level=ad&fields=ad_id,adset_id,campaign_id,impressions,clicks,spend,account_currency,quality_ranking,engagement_rate_ranking,conversion_rate_ranking&filtering=[adset.id EQUAL {ad_set_id}]&date_preset=…&limit=500` (cursor paging, at most 20 pages). Every page is checked as RAW BYTES (`identityjson`) before it is decoded; every ad must report THIS ad set, THIS campaign and the connection's account; every Insights row must name this ad set and campaign, a canonical ad id at most once, and the account's currency; an explicit `null` counter is refused while an absent one is `0`. **`400`** for a non-Meta campaign, a bad window or ad set id. **`409`** when the ad set is not this campaign's under the connection's account, the row has no platform campaign id, does not record its ad account, records a different account than the connection, or Meta reports an ad under another account; also for an unusable Meta connection or one with no ad account selected, and an invalid stored platform campaign id. **`404` for a missing campaign ROW or a project with no Meta connection** — never for anything Meta says. `500` for the LF system connection, credential decryption or a service defect. **`503`** for anything unverifiable (Graph 100/33 included); the message is fixed text, never Meta's. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/meta-ad-sets/{ad_set_id}/ads/{ad_id}/preview?format=` | `campaign_manager` | JSON | **Read Meta's preview of ONE existing ad in one format (#1132, `get-meta-ad-preview`). STRICTLY READ-ONLY**, no flag, no ETag. `format` is required: `facebook_feed` (Meta's `MOBILE_FEED_STANDARD`), `facebook_feed_desktop` (`DESKTOP_FEED_STANDARD`), `facebook_stories` (`FACEBOOK_STORY_MOBILE`), `facebook_reels` (`FACEBOOK_REELS_MOBILE`), `instagram_feed` (`INSTAGRAM_STANDARD`), `instagram_stories` (`INSTAGRAM_STORY`) or `instagram_reels` (`INSTAGRAM_REELS`); anything else is `400`, as is an `ad_set_id` or `ad_id` that is not 1–32 digits without a leading zero, before any connection work. Upstream: `GET /{ad_id}?fields=id,adset_id,campaign_id,account_id,status`, which must report that ad set, this campaign and the connection's account (`409` otherwise, no preview read), then `GET /{ad_id}/previews?ad_format=…`. Adopted campaigns are allowed. Response `{campaign_id, platform_campaign_id, ad_set_id, ad_id, format, preview_url, width, height, read_at}`; `width` and `height` are absent when Meta gave no usable pixel count. Meta's HTML is never returned: it must be exactly one iframe whose `src` is `https` on `www.facebook.com` with no userinfo or port, and `preview_url` is that `src`. **`preview_url` may grant access to the preview: the response carries `Cache-Control: no-store` and must not be cached, stored or logged.** Meta documents it as valid for 24 hours and visible only to people with a role on the ad account. Any other Meta answer, and an ad Meta cannot preview in the format, is `503`; the other `404`, `409` and `500` answers are the ad listing's above. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/meta-ad-sets/{ad_set_id}/status` | `campaign_manager` | JSON | **Pause or resume ONE ad set of a Meta campaign (LFXV2-2665, `toggle-meta-ad-set-status`).** Body `{"status": "ACTIVE"\|"PAUSED"}`; requires `If-Match` with the campaign row's ETag exactly like `toggle-campaign-status` (`428` missing, `412` stale — checked against the loaded row before anything else), and holds the campaign's write lock for the call. `ad_set_id` must be 1–32 digits without a leading zero (`400`, before any connection work). Before anything is written: the campaign must record its ad account and match the connection (`409`, zero requests); **`ACTIVE` is allowed only on the ad set this service created for the campaign** (`409` otherwise — a hand-added ad set's targeting was never verified here) and is refused on an ADOPTED campaign (`409`, the campaign toggle's rule); `PAUSED` is allowed on any of the campaign's ad sets; the campaign toggle's row-state rule applies (pending/orphan `409`, `created_degraded` may only pause); then `GET /{ad_set_id}?fields=id,campaign_id,account_id,status` must report THIS campaign under THAT account (`409`) and `ACTIVE`/`PAUSED` (`DELETED`/`ARCHIVED` `409`). Already there → `200` `ALREADY_IN_STATE`, **nothing sent**. Otherwise ONE `POST /{ad_set_id}` `{"status": …}`, **never retried**: `200` `APPLIED` (with `previous_status`) when Meta answers `{"success":true}`. **Failures:** a failed pre-write read, a write never sent, or a definite refusal (a parsed Graph error that is not `is_transient`, not code 1/2, not 408, not a throttle) → `503` "nothing was changed"; anything else after send (throttle, 5xx, 3xx, 408, transient/unknown/HTML error, timeout, a 2xx without `success:true`) → **`503` "the ad set status change is unconfirmed — it may or may not have been applied on Meta; read the ad sets before retrying"**, no ETag, write lock held for the 30 s cooldown — exactly as the campaign toggle, budget and keyword levers answer it. No Meta connection `404`; unusable connection / no ad account `409`; LF system connection, decryption or service defect `500`. If the write was APPLIED but the campaign row changed or was deleted meanwhile, `409` stating the ad set's status **was changed on Meta** (a verification error is `503` saying the same). **A deliberate pause of the RECORDED ad set survives a campaign pause/resume** (product decision 2026-10-13): pausing it records the pause in the campaign row's `result` JSON (`UserPausedAdSetID`, no migration), and `toggle-campaign-status` ACTIVE then activates the ads and the campaign but leaves that ad set PAUSED. The record is written BEFORE the pause is sent (a failure there sends nothing: `503`, or `409` if the row changed) — so an UNCONFIRMED pause normally stays on record (unknown is treated as paused — not guaranteed when the `503` says the record could not be confirmed or the write lock was lost; re-read `deliberately_paused`) — or after `ALREADY_IN_STATE`; it is withdrawn when Meta definitely refused the pause, and CLEARED only by a confirmed resume here (`APPLIED`/`ALREADY_IN_STATE`; an UNCONFIRMED resume keeps it). If the record cannot be written after Meta's definite answer, the `503`/`409` says what Meta now holds and that it was not recorded, with operation-specific advice: after a pause, re-read `deliberately_paused` and pause again if it is `false`; after a resume, `false` means the clear succeeded, and only a flag still `true` needs another resume (the ad set is ACTIVE, and until the stale record is cleared a campaign resume is refused with `409`). Every such answer also says to re-read the campaign for a fresh ETag before retrying, since the ad-set read returns none. When the record changes, the row's version is bumped and the `200`'s ETag is the new one. An error carries no ETag (Goa writes it on the `200` only), yet some `503` paths may still have bumped the version, so after any error re-read the campaign before retrying; otherwise the row is not written and the `200` ETag is its UNCHANGED version (the paused-`created_degraded` precedent). A hand-added ad set and any ad set of an ADOPTED campaign record nothing (the cascade never touches them). Non-Meta `400`. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/meta-ad-sets/{ad_set_id}/ads/{ad_id}/status` | `campaign_manager` | JSON | **Pause or resume ONE ad of one ad set of a Meta campaign (#550, `toggle-meta-ad-status`).** The per-ad sibling of the ad-set toggle above, with the same guards, outcomes, failures and lock. `400` before anything else unless `META_AD_PAUSE_ENABLED` is exactly `"true"` (off by default). Body `{"status": "ACTIVE"\|"PAUSED"}`; `If-Match` with the campaign row's ETag (`428`/`412`). `ad_set_id` and `ad_id` are each 1–32 digits without a leading zero (`400`, before any connection work). Before anything is written: provenance (`409`), then `GET /{ad_id}?fields=id,adset_id,campaign_id,account_id,status`, which must report `ad_set_id`, this campaign and the connection's account (`409` otherwise); `ACTIVE` only for an ad of the campaign's recorded ad set (`409` otherwise — a campaign resume never activates any other ad; on an ADOPTED row the campaign toggle's `409`); `PAUSED` on any of the campaign's ads; `DELETED`/`ARCHIVED` is `409`. Already at the status: `200 ALREADY_IN_STATE`, nothing sent. Otherwise ONE `POST /{ad_id} {status}`, never retried: `200 APPLIED`, a definite failure `503` "nothing was changed", an unknown outcome `503` UNCONFIRMED with the lock held for a cooldown. Response `{campaign_id, ad_set_id, ad_id, requested_status, previous_status, outcome}`, with the campaign row's new version in the `ETag` response header, for the next `If-Match`. **A deliberate pause of an ad of the recorded ad set is kept on the campaign row** (`UserPausedAdIDs` in the result blob): recorded before the pause is sent, withdrawn if Meta definitely refused it, cleared only by a CONFIRMED resume here; a campaign resume then leaves that ad PAUSED, after reading it to prove Meta reports it PAUSED (an ad Meta reports ACTIVE refuses the resume with `409`). The ETag changes only when the record does. |
| POST | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/meta-ads` | `campaign_manager` | JSON | **Add ONE ad to the ad set this service created for a Meta campaign (#1105, `add-meta-ad`).** `400` unless `META_AD_ADD_ENABLED` is exactly `"true"`. Body `primary_text`, `headline`, optional `description`, `image_asset_id`, `video_asset_id` (the image is then its thumbnail), `activate` (default false: the ad stays PAUSED), `replaces_ad_id` (needs `activate` and `META_AD_PAUSE_ENABLED`); `If-Match` required. Built as the create builds a variant, with the button, lead form, Instagram identity and Advantage+ creative setting the campaign records. Adopted, carousel, boost and dynamic creative campaigns, and a campaign, ad set or replaced ad that is not this campaign's or is deleted or archived, are `409` before anything is written. A replace pauses the old ad through the ad status lever once the new one is ACTIVE. The brief must be approved (`400`). On a campaign created with `optimizationGoal` `THRUPLAY` the ad must be a video, and with `AD_RECALL_LIFT` the kind (image or video) its other ads are (`400`). On a lead form campaign a video needs `META_LEAD_FORM_MEDIA_ENABLED` (`400`, #1166). Every write is sent once; a Meta failure after the first is `503` naming what exists, UNCONFIRMED when its outcome is unknown. A `409` whose message says the ad WAS added (the campaign row was modified or deleted meanwhile, or the replaced ad's pause was refused) must not be retried: a repeat adds another ad. **Several ad sets (#1163):** `ad_set_id` names the one the ad goes into; see "Meta several ad sets". |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/settings` | `campaign_manager` | JSON | **Read the campaign's CURRENT configuration from the platform and report where it diverges from what the campaign row recorded.** A pure read — never persisted — and the one read `.../metrics` cannot be: impressions, clicks, cost and CTR do not describe a campaign's *configuration*. The row records what a dispatch **asked for**; nothing pushes the recorded config upstream, and more than one path lets the recorded settings and the live campaign drift apart, so the two can legitimately disagree. **This endpoint never writes back onto the row** — doing so would change those columns' meaning from request to observation and let one transient bad read destroy the only record of the request — and it never issues a mutating upstream call. There is deliberately **no stored status and no polling**: a status that goes stale is worse than none, so divergence is answered on demand. Each entry in `fields` carries `recorded`, `upstream` and a `comparison` of `match`, `diverged` or `unknown`. `budget_amount`, `budget_type`, `campaign_name`, `advertising_channel_type`, `start_date` and `end_date` are COMPARED; `status`, `budget_delivery_method`, `budget_explicitly_shared` and `bidding_strategy_type` are reported **upstream-only** with no `recorded` counterpart, so they always carry `unknown`. Their reasons differ. `budget_delivery_method` and `budget_explicitly_shared` have no recorded side because nothing this service records expresses them, and they are reported anyway because a budget that reads as expected while being `ACCELERATED` or shared across campaigns is exactly what explains a spend anomaly the compared fields cannot. `bidding_strategy_type` is upstream-only for a third reason: `googleAdsConfig.biddingStrategy` DOES record one, but comparing it would mean mapping this service's caller vocabulary onto Google's OUTPUT_ONLY `BiddingStrategyTypeEnum`, and that mapping is unverified exactly where it is ambiguous — `target-cpa` and `maximize-conversions` are both sent as `maximize_conversions` (except on Demand Gen and Display, which send the standalone `targetCpa`, #474, #578) — while on the adopt path the recorded strategy was never pushed upstream and the two sides are expected to disagree. A guessed mapping would report a false divergence on a campaign set exactly as asked, so the field stays `unknown` until a live readback settles the enum. `status` is different: the campaign row DOES record a status, and it is upstream-only because that lifecycle status and Google's delivery status are different axes — see the dedicated paragraph below. Flight dates are normalised to `YYYY-MM-DD` before comparison — Google returns `yyyy-MM-dd HH:mm:ss` in the ad account's timezone, so a raw comparison would flag every campaign that actually agrees. **`match` and `diverged` both require BOTH sides to have been read; a side that could not be read is ABSENT from the response — never zero-filled — and its verdict is `unknown`, never `match`**, because agreement asserted from an observation nobody made is a fabricated match. `diverged_count` and `unknown_count` are reported separately so "2 differ" is not read without "and 5 were not compared". **`unknown_count` is NOT a read-failure count**: it counts every field that was not compared, which on a fully healthy readback is most of them — `status` plus the three other fields that remain upstream-only, are permanently `unknown` by construction — `status` is itself one of the upstream-only fields and is not an extra one on top of them. On Google Ads that floor is four on a row whose `config_snapshot` records a channel and five on a legacy row that has none. The floor is per platform, counted on a healthy CREATED row that recorded a window: **Microsoft 3** of 6 (`status`, `budget_explicitly_shared`, `bidding_strategy_type`), **Meta 2** of 7 (`status`, `bidding_strategy_type`), **Reddit 3** of 8 (`status`, `bidding_strategy_type`, `is_campaign_budget_optimization`), **X 3** of 8 (`status`, `bidding_strategy_type`, `budget_optimization`); a row created without a window adds its two dates. Those floors assume the platform reports the budget mode the comparison needs; a HEALTHY read can sit two higher when it does not, because both budget fields are then `unknown` by construction rather than unread: **X 5** when X reports `budget_optimization` as `LINE_ITEM` or omits it (which X's current reference makes the default for campaigns this service creates), **Reddit 5** when `is_campaign_budget_optimization` is off, and **Meta 4** when the budget lives on the campaign (CBO) instead of the ad set. Read the per-field `comparison` and the upstream-only budget-mode field to tell this from a failed read. An ADOPTED row on these four records no budget and no window, so its floor is every field but `campaign_name`: **Microsoft 5**, **Meta 6**, **Reddit 7**, **X 7**. The two flight dates USED to sit in that floor, because `googleAdsConfig` carried no dates and their recorded side was always empty; they now compare for real when a campaign was created with a window, and remain `unknown` only where there is nothing to compare — a campaign created before the fields existed, or one created without them (both are optional). An ADOPTED campaign is not automatically in that set: adoption records the window the dispatch asked for, so if the adopting request supplied dates the recorded side exists and the comparison is real — which is the point, since adoption pushes nothing upstream and the readback is the only thing that can say whether the campaign actually carries it. A consumer watching this number for read failures would see a constant floor it cannot distinguish from a real one; the per-field `comparison` is what says which is which. `status` is reported with no `recorded` counterpart and is deliberately never compared — and NOT because the row lacks a column for it. The campaign row HAS a `status` column; it simply does not hold the same axis. That column carries this service's own lifecycle vocabulary, which is mostly provisioning state (`pending`, `created`, `created_degraded`, the retained-partial orphan markers, the soft-delete `deleted`) and only sometimes a run state, whereas Google's `ENABLED`/`PAUSED`/`REMOVED` is purely delivery state. A `created` campaign is not more or less `ENABLED` than a `created_degraded` one, so comparing the two columns would report a permanent, meaningless divergence on nearly every campaign while saying nothing about whether the campaign is actually serving. The upstream value is reported on its own so an operator can see the delivery state directly. **Wired for Google Ads, Microsoft Advertising, Meta, Reddit, X (Twitter) Ads and LinkedIn**; every other platform (HubSpot) returns **400**, as it does for any unwired capability. **LinkedIn** (one account-scoped `GET adAccounts/{account}/adCampaigns/{id}` — budget, flight and bid all live on the campaign): COMPARES `budget_amount` and `budget_type` (`dailyBudget` → daily, `totalBudget` → lifetime; read exactly as micro-units, never through a float, and compared only when exactly one is reported in USD — both (a lifetime budget with a daily cap, #584, which the recorded single amount cannot describe), neither (e.g. under a campaign group's DYNAMIC budget optimization) or another currency reads both `unknown`), `campaign_name`, `start_date` and `end_date` (`runSchedule` epoch-ms as UTC dates; the start through the nudge rule, since the create path nudges a begun start day like Meta and Reddit); reports `status`, `bidding_strategy_type` (`optimizationTargetType`), `cost_type`, `unit_cost` (the bid amount), `unit_cost_currency` (`unitCost.currencyCode` — the amount is shown only with it, so an adopted campaign bidding in EUR reads `EUR` beside it, and a unitCost with no currency reports no amount at all) upstream-only; `objective_type` is COMPARED against the objective the row's recorded `bidding_strategy` implies (automatic `WEBSITE_VISIT`, manual `WEBSITE_CONVERSION`; `unknown` when none is recorded); `audience_expansion_enabled` and `offsite_delivery_enabled` (#667: `audienceExpansionEnabled` and `offsiteDeliveryEnabled`, `true` or `false`, absent when LinkedIn does not report them) are upstream-only. Floor on a healthy created row: **7** of 13 (**8** on a row created before LFXV2-2665, which records no `bidding_strategy`, so `objective_type` is `unknown`); an adopted row **12**. A `404` is absent only once the ad account is confirmed readable; an `account` URN naming another account is the upstream-identity **409**. The field set above is Google's; the other four report only what their platform can answer honestly, in the same vocabulary, and each compares like with like in the units its own create path wrote. **Microsoft Advertising** (one account-scoped `GetCampaignsByIds` read, every campaign type requested): COMPARES `budget_amount` (`DailyBudget`, a plain decimal in the ad account's currency — the unit the create path sends — rendered at two places when whole cents and at full precision otherwise, and read ONLY when `BudgetType` is a daily type, since under `LifetimeBudgetStandard` it is not a daily rate), `budget_type` (`DailyBudgetStandard`/`DailyBudgetAccelerated` → daily, `LifetimeBudgetStandard` → lifetime, anything else `unknown`) and `campaign_name`; reports `status`, `budget_explicitly_shared` (a `BudgetId` attaches a shared Budget; an unreadable one is absent, never `false`) and `bidding_strategy_type` (`BiddingScheme.Type`, suffix stripped) upstream-only; reports NO flight dates, because a Microsoft campaign has none and the create path records none. **Meta** (`GET /{campaign_id}` plus the ad set the row recorded, and the ad account's currency only when there is an amount to render): COMPARES `campaign_name` (campaign) and `budget_amount`, `budget_type`, `start_date`, `end_date` (ad set — the create path puts budget and flight there); reports `status` (campaign) and `bidding_strategy_type` (ad set) upstream-only. Budgets are minor units: both sides are reduced to minor units with the account currency's own offset — the recorded side EXACTLY as the create path's encoder now encodes it (`meta.MinorUnitsExact`: exact decimal arithmetic, no float product), so it is the integer create actually sent — and rendered back by one function. Create has refused a fraction of a minor unit since #235 (a JPY `1000.40` request is refused, not sent as 1000), so a fractional recorded amount can only be a row from before #235; for that row alone the recorded side falls back to that era's `round(amount × offset)` — what was sent then, so a JPY row recorded as 1000.40 compares as the 1000 it sent; a currency outside the supported map leaves the amount `unknown`. A Campaign Budget Optimization campaign holds no ad-set budget, so both budget fields are `unknown` (the shared campaign budget is not the recorded ad-set budget's counterpart). While `META_TARGETING_READBACK_ENABLED` is `"true"` (#550) the ad set read adds `targeting,adset_schedule` and three more fields are COMPARED: `regions` and `cities` (the `targeting.geo_locations` region and city keys against the snapshot's `metaConfig.targeting.regions` / `cities`, de-duplicated in numeric order and comma-joined) and `ad_schedule` (`adset_schedule` against `metaConfig.adSchedule`, rendered `days=<d,…> HH:MM-HH:MM <timezone_type>`, blocks joined by `; `). None on either side is `""`, so a create that asked for no regions matches an ad set that holds none. A row without a config snapshot (adopted, or pre-snapshot) has no recorded side, and an ad set whose targeting or schedule cannot be read has no upstream side; both read `unknown` and never fail the rest of the read. The Meta floors above then rise by three on an adopted row; on a created row with a snapshot they are unchanged. Because `GET /{id}` is NOT account-scoped, the `account_id` Meta reports is compared with the recorded account too, and an ad set recorded on the row that belongs to another campaign upstream is refused as well (see the upstream-identity **409** below). For the same reason Graph's code 100 / subcode 33 on the campaign — documented as "does not exist, cannot be loaded due to missing permissions, or does not support this operation" — is **503** on every HTTP status, exactly as on the adoption lookup: no further read can tell a deleted campaign from one this token cannot load, so no account probe is attempted. **Meta's readback therefore never answers 404 for the platform campaign**: a campaign Meta has deleted or archived still answers with that status and is reported with it (200), and 100/33 is 503. On Meta the only 404s are the ones that never reach Meta — no such campaign row, and no connection for the channel. **Reddit** (one account-scoped campaign read — the create path sets budget, flight and bid strategy on the campaign, so no ad group is read): COMPARES `budget_amount` (`goal_value` micros, rendered like Google's), `budget_type` (`LIFETIME_SPEND` → lifetime, `DAILY_SPEND` → daily), `campaign_name`, `start_date` and `end_date`; reports `status` (`configured_status`), `bidding_strategy_type` and `is_campaign_budget_optimization` upstream-only. The budget is read only when `is_campaign_budget_optimization` is true — with it off (or unreported) `goal_value` is not the recorded budget, and both budget fields are `unknown`; the flag itself is reported so the operator can see why. An `ad_account_id` naming another account is the upstream-identity **409**. **X** (account-scoped campaign read plus the line item the row recorded): COMPARES `budget_amount` (the campaign's `daily_budget_amount_local_micro`, or the total when only a total is set), `budget_type`, `campaign_name` (campaign) and `start_date`, `end_date` (line item — X takes the flight there); reports `status` (`entity_status`), `bidding_strategy_type` (line item) and `budget_optimization` upstream-only. The budget is compared only when X reports `budget_optimization` `CAMPAIGN`: under `LINE_ITEM` (or unreported) each line item governs its own spend and a campaign-level total cap is not the recorded daily amount, so both budget fields are `unknown`. This holds for campaigns this service created as well: the create path sends no `budget_optimization` (X's current reference lists `LINE_ITEM` as its only POST value), and which value X reports for such a campaign is unverified — X's v11 announcement says `CAMPAIGN` is the default, its current reference says `LINE_ITEM` — so a created campaign may legitimately read its budget `unknown`; the readback never assumes `CAMPAIGN`. A line item recorded on the row that belongs to another campaign, or an `account_id` naming another account, is the upstream-identity **409**. Flight dates on Meta, Reddit and X are compared as **UTC calendar dates** of what the platform echoes (whatever timezone it renders in), because every create path sends them as UTC instants. Meta and Reddit nudge a start whose day has already begun forward to dispatch time + a buffer; when that nudge lands on a later UTC day that is the row's creation day or the day after, `start_date` is shown with BOTH sides and an `unknown` verdict — the readback cannot tell that nudge from a later edit — rather than a false `diverged`. A flight timestamp that does not parse against the documented layout is absent, never passed through raw. On all four, an **adopted** row (provenance only, no child ids) reads at the campaign level: fields that need a child the row never recorded (Meta's ad set, X's line item) and sides the row never recorded (an adopted row records no budget or window on these platforms) are absent and `unknown`, never an error. A `DELETED`/`ARCHIVED` Meta or Reddit campaign is reported with its status, not as absent; a deleted X campaign and a Microsoft id the account does not hold are **404**; Meta's 100/33 is **503**, never 404. Provenance is held exactly as strictly as on Google: unknown provenance is refused **409** BEFORE any connection is resolved, and an account mismatch is **409** before the campaign is read. A platform answer that contradicts the recorded identity while the connection IS the recorded account (Meta/Reddit/X reporting the campaign under another account, a recorded Meta ad set or X line item now in another campaign) is a separate **409** (`ErrCampaignUpstreamIdentityMismatch`) whose fixed message says the platform's record no longer matches what this service created and the campaign should be re-dispatched — "reconnect the original account" would be unactionable there. None of the four persists the readback or issues a mutating call. **404** when the platform holds no such campaign (it may have been deleted upstream — kept out of the 503 default, which would invite retrying a read that will keep reporting nothing), and when the project has no connection for the channel. **409** for an unprovisioned campaign (no platform campaign id, so nothing to compare), an account mismatch (the campaign belongs to a different ad account than the connection now resolves to — reading it there could return another campaign's configuration and report it as this one's divergence), unknown provenance, and an unusable connection. **Unknown provenance IS a 409 here, deliberately** — and this endpoint is STRICTER than the metrics read and the status toggle, which wave an unstamped row through. `ReadSettings` fails closed BEFORE the platform call when the row records no creating customer, returning `ErrCampaignProvenanceUnknown` joined with `ErrCampaignAccountMismatch` so existing mismatch callers keep matching while the handler's dedicated arm can tell the two apart. The reason the convention diverges here: the stored platform campaign id is unique only WITHIN a customer, so querying it under an unverified account can, on an id collision, return ANOTHER account's campaign — and this endpoint would then report a divergence between this campaign's recorded budget and a different campaign's actual one. A confidently wrong report about somebody else's account is precisely what a readback must not produce, and an absent creating account is a purely LOCAL fact no answer from Google could change. The remedies differ too: a mismatch has an original account to reconnect to, whereas unknown provenance has none, so the row must be re-dispatched. **500** for an unusable LF system connection or undecryptable credentials. **503** when the settings could not be read — which covers BOTH a platform that could not be reached AND one that answered with a response this service refused to trust (more than one row for a unique id, an unhonoured id filter, disagreeing identity fields, mutually exclusive budget amounts, a period contradicting its amount). The message names neither cause, because the two are indistinguishable to the caller and a connectivity claim would be false for the second; the specific refusal is logged. |
| PATCH | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/budget` | `campaign_manager` | JSON | **Change how much a campaign may spend on its ad platform, then persist the new amount.** **Google Ads, LinkedIn, Meta, Microsoft Advertising, Reddit and X** today; any other platform is **400**. The refusal list below is the UNION of the six budget models — a platform whose model has no analogue of a given refusal simply never raises it, and which platforms support the capability is decided solely by whether their dispatcher implements it, never by an allowlist in the service. Also **400** is a `budget` that is not a finite number, is not strictly greater than zero, is below the contract floor of 0.000001 (the LOOSEST floor any supported platform has: Google bills in micros, LinkedIn in whole cents, Meta in the account currency's minor unit — refused by request validation before the service runs; a direct caller below it is refused only when the amount rounds to zero micros, i.e. under half a micro; the design's `Minimum` is that micro, not zero: 0.000001 is the intentionally stricter HTTP (Goa) contract floor, while the service's own guard refuses only what rounds to zero micros), or exceeds 1,000,000,000, and a `budget_type` outside `daily`/`lifetime`. **A platform's OWN minimum is also a 400, not a 503**: the checks above are only the bounds that hold for every platform at once, and an adapter holding a stricter floor — LinkedIn's `$10` daily / `$100` lifetime, or Meta's one minor unit of the account currency — refuses the amount before anything is written, and Microsoft's own definite refusal of the amount (`CampaignServiceInvalidDailyBudget` — below the minimum, or not a settable amount, in the account currency — or a daily budget below what the campaign has already spent) leaves the campaign unchanged the same way; either is a permanent request fault and is answered as one, with the adapter's own explanation of what was wrong. **The amount is in the AD ACCOUNT's own currency, not USD** — this service never converts. **AMOUNT ONLY: the pacing model is never changed here.** A request whose `budget_type` differs from the campaign's CURRENT upstream pacing is refused **409** rather than translated — daily and lifetime write different fields on every platform (`amount_micros` vs `total_amount_micros` on Google's budget resource; `dailyBudget` vs `totalBudget` on the LinkedIn campaign — a LinkedIn campaign reporting BOTH is a lifetime budget with a daily cap (#584) and is lifetime-paced: a `lifetime` request writes `totalBudget` alone and leaves the cap in force (**400** if the new total is below the cap), and a `daily` request is this 409, since it would rewrite the cap; `daily_budget` vs `lifetime_budget` on the Meta ad set; Microsoft Search campaigns have only a daily `DailyBudget`, so a `lifetime` request for one is always this 409; `goal_type` `DAILY_SPEND` vs `LIFETIME_SPEND` on the Reddit campaign; X campaigns are written as a daily amount only, so a `lifetime` request for one is always this 409), and silently switching one for the other would change the campaign's whole spend model behind a request that only named a number. **Each platform models a budget differently, and that decides which guards even have a subject.** *Google:* the budget is a SEPARATE RESOURCE from the campaign (`campaign_budget`), so three facts are read from the platform before anything is written: which budget resource is attached, whether it is `explicitly_shared`, and its period. **A SHARED budget is refused (409) before any mutate**: writing it through one campaign moves the spend of every other campaign attached to it, including campaigns this service does not own and cannot see — the create path pins `explicitly_shared: false`, so only ADOPTED campaigns can reach this refusal, and the remedy is a human one in the ad platform. An unreadable shared flag is refused the same way rather than assumed unshared. *LinkedIn:* the budget is a pair of FIELDS ON THE CAMPAIGN (`{amount, currencyCode}` with a two-decimal string amount), so a campaign id fully addresses its budget and **there is nothing to share** — that refusal has no analogue and is deliberately absent rather than forgotten. In its place is a CURRENCY guard (**409**): the minimums are USD-specific and this service only ever SENDS `currencyCode "USD"`, so a campaign denominated in anything else — including one whose currency LinkedIn did not report at all — would be silently redenominated by writing over it. *Meta:* the budget is on the AD SET, in the account currency's MINOR UNITS, and **Campaign Budget Optimization is Meta's form of a shared budget** — the campaign holds one amount and distributes it across every ad set beneath it, so an ad-set write there either fails or converts the campaign off CBO, and both change spend this request never named; it is refused **409**. An ad account whose currency has no known minor-unit scale is also **409**, not 400: the amount is fine and the remedy is in Meta Ads Manager, not in the request. **An amount finer than one minor unit of the account currency is 400, never rounded** (#235): `1.4` on a JPY account ("enter whole amounts for this currency") or `25.505` on a USD one ("enter at most 2 decimal places") is refused before anything is written — it used to be rounded and written as ¥1 / $25.51 with a 200. The check is decimal (the amount's shortest decimal form may carry at most as many fractional digits as the currency has), so `19.99` is not refused for its binary representation, and the conversion to minor units is exact. **An amount above 999,999,999,999,999 minor units (15 digits) is 400 "too large to represent exactly"**: the amount arrives as a decoded float64, which keeps a decimal exactly only up to 15 significant digits, so past that the caller's digits may already be gone (JSON `9007199254740992.4` decodes to `9007199254740992`; `90071992547409.91` USD decodes to `…409.9`). The same encoder and limit apply to Meta budgets at create and on this endpoint, and to Meta bids. *Microsoft:* the budget is a pair of FIELDS ON THE CAMPAIGN (`DailyBudget`, a plain decimal in the account currency sent unrounded, and `BudgetType`) — **unless the campaign is attached to a shared Budget** (`BudgetId` set), Microsoft's form of a shared budget, which is refused **409** from the read before any write; Microsoft's own `CampaignServiceCannotUpdateSharedBudget` on the write (a budget attached between the read and the write) is the same 409, and nothing changed. An unreadable `BudgetId` is refused **409** rather than assumed unshared, and so is an **experiment campaign**, whose budget is inherited from its base campaign and cannot be set on it. The campaign's `BudgetType` must be `DailyBudgetStandard`, and the write sends it back unchanged, so only the amount moves; a Search campaign reporting `DailyBudgetAccelerated` — which Microsoft documents as available only to Audience campaigns — is a contradictory response and is refused **409** before any write rather than echoed back. *Reddit:* the budget is the CAMPAIGN's `goal_value`, in micro-units of the account currency — the create path sets `is_campaign_budget_optimization: true` with `goal_type: LIFETIME_SPEND` unless the create set `redditConfig.budgetType: "daily"` (behind `REDDIT_DAILY_BUDGET_ENABLED`, #549 gap 9), which sends `DAILY_SPEND`; the budget PATCH keeps whichever pacing the campaign carries, so a `daily` request against a lifetime campaign, or a `lifetime` request against a daily one, is the pacing **409** above. Only `goal_value` is written. A campaign whose budget optimization is OFF has its spend governed per ad group; that is refused **409** rather than allocated across ad groups, as is one whose budget-optimization flag or `goal_type` Reddit does not report. There is no shared-budget or currency analogue. *X:* only the CAMPAIGN's own `daily_budget_amount_local_micro` is written, in micro-units of the account currency, and only when X reports campaign budget optimization (`budget_optimization` `CAMPAIGN`). That campaigns created here have that shape is INFERRED from the create path (a daily amount on the campaign, no `budget_optimization` sent, no line-item budget) and is unverified against a live account — X's current reference lists `LINE_ITEM` as the only value. A `lifetime` request is always **409**: under campaign budget optimization X requires the daily budget, so the campaign is paced daily. Only the daily amount is PUT; `budget_optimization`, `entity_status` and `total_budget_amount_local_micro` are never sent. A campaign reporting `LINE_ITEM` or omitting `budget_optimization`, one with no daily budget (total-only or neither), one that also carries a total cap, or one with an unreadable amount is refused **409** before any write. X publishes no per-currency budget minimum, so only the service's own bounds are checked before the PUT; an amount X itself refuses comes back as X's definite 4xx, answered **503** "not modified" as for Reddit. A refusal that follows a retried 429 is instead the UNCONFIRMED **503** (verify before retrying), because the 4xx answers only the last attempt. There is no shared-budget analogue. **409** likewise when the campaign is unprovisioned, belongs to a different ad account than the connection now resolves to, records no creating ad account at all (re-dispatch, not reconnect), or the connection row is unusable; **404** when the platform holds no such campaign, or no connection exists at all; **500** for the two operator-only defects the toggle also reports. Requires `If-Match` (**428** missing, **412** mismatch) and takes the campaign write lock, since it persists. **503 covers two outcomes and the message separates them**: a DEFINITE failure (nothing changed) and an **UNCONFIRMED** one where the mutate may already have applied — unlike `keyword-actions`' irreversible `REMOVE`, re-applying a budget CONVERGES (the mutate is sent idempotent), so a retry is safe once verified, but the caller is still told to verify because this service's stored amount and the platform's may differ until they do. **UNCONFIRMED also covers a mutate Google ACCEPTED but did not acknowledge usably** — a 2xx naming no budget resource, or naming a different one: the request reached the platform, so "nothing was modified" is precisely the claim that cannot be made. **Only the budget is written** (the budget columns, and for one of several Meta ad sets that ad set's amount in the result): `status` in particular is left exactly as found, which is what lets a `created_degraded` campaign — one that definitely exists upstream and may be spending — have its budget cut without losing its reconciliation marker. **Several Meta ad sets (#1163):** `ad_set_id` names the one to change; see "Meta several ad sets". |
| PATCH | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/bid` | `campaign_manager` | JSON | **Set a campaign's MANUAL max cost-per-click bid on its ad platform, then persist it** (LFXV2-2665). Body: `bid` (Float64 > 0, in the AD ACCOUNT's own currency, contract range one micro to 1,000,000) and optional `bid_type` (only `cpc`; defaults to `cpc` when omitted — applied by the service, not a Goa default, so the generated CLI accepts a body without it). Requires `If-Match` (**428** missing, **412** stale). **Google Ads, Microsoft Advertising, Reddit, Meta, X and LinkedIn** today; the email channel is **400**. The bid goes where the create path put it: Google Ads — the `cpc_bid_micros` of the ad group this service created (its keywords carry no bids, so they inherit it), and it is the ONE platform whose row can record SEVERAL ad groups — siblings carry independent max CPC bids, so a row recording more than one is **409** (the ad group ids go to the service log, not to the caller), not resolved by picking one; a row whose recorded ad group id is not a Google ad group id is the same **409**, refused before anything is sent rather than falling to a 503 no retry could fix; Microsoft — the default `CpcBid` of the ONE ad group this service created (its keywords carry no bids, so they inherit it); Reddit — the `bid_value` of the ONE ad group this service created; Meta — the `bid_amount` (a bid cap in the account currency's minor units) of the ONE ad set this service created; X — the `bid_amount_local_micro` of the ONE line item this service created; LinkedIn — the campaign's own `unitCost` (a decimal string at whole cents, written in the currency the campaign's current `unitCost` reports — its ad account's, #821; a sub-cent bid is **400**, never rounded). A row recording none (an adopted campaign — and on LinkedIn any adopted row, answered with its own **409** "this campaign was adopted … its bid is managed in the ad platform's own UI — for LinkedIn, Campaign Manager", `ErrBidAdoptedCampaign`) is **409**: the endpoint does not choose among ad groups, ad sets or line items. **409 when the bid would be ignored, and the strategy is NEVER switched**: Google Ads writes only when a `GetCampaignSettings` readback reports `campaign.bidding_strategy_type` exactly `MANUAL_CPC` (every automated or target strategy — `TARGET_CPA`, `TARGET_ROAS`, `TARGET_SPEND`, `MAXIMIZE_CLICKS`, `MAXIMIZE_CONVERSIONS`, `MAXIMIZE_CONVERSION_VALUE`, `TARGET_IMPRESSION_SHARE` — `MANUAL_CPM`/`MANUAL_CPV`, and an unreported one are refused; Google offers no PORTFOLIO `MANUAL_CPC`, so a campaign on a shared strategy never reports it and the same check covers that case with no second query). **A SEARCH campaign this service creates defaults to `MANUAL_CPC`**, so the Google leg is expected to pass with no operator change — while its Demand Gen, Performance Max, Video and Display defaults are automated and are refused. Microsoft writes only under the campaign's own `EnhancedCpc` or `ManualCpc` (any automated scheme — MaxClicks, MaxConversions, TargetCpa, TargetRoas, MaxConversionValue, TargetImpressionShare, CostPerSale — any portfolio strategy, or an unreported scheme is refused); Reddit writes only to a `MANUAL_BIDDING`, `CPC` ad group that reports this campaign as its owner, and only when the campaign's own strategy allows it (with Campaign Budget Optimization on — as the create path sets it without `adGroupBudgets` — the campaign itself must be `MANUAL_BIDDING`); Meta writes only to an ad set of this campaign under `LOWEST_COST_WITH_BID_CAP` with `billing_event` AND `optimization_goal` both `LINK_CLICKS` (a Meta cap is per optimization event, and per 1,000 impressions when billed on impressions, so only that pairing is a max CPC — `LOWEST_COST_WITHOUT_CAP`, `COST_CAP`, `LOWEST_COST_WITH_MIN_ROAS`, impression- or `CLICKS`-billed caps are refused); X writes only to a line item of this campaign with `bid_strategy` `MAX` and `pay_by` `LINK_CLICK` (`AUTO`, `TARGET`, impression-charged, deleted or unreported are refused); LinkedIn writes only to a campaign reporting the connection's `account`, `costType` `CPC` and `optimizationTargetType` `NONE` or `ENHANCED_CONVERSION` — the two LinkedIn documents as manual bidding — with a legible `unitCost` that reports a well-formed ISO 4217 currency (`MAX_*` automated, `TARGET_COST_PER_*`, `CAP_COST_AND_*`, CPM/CPV, a canceled/removed campaign, or any unreported value is refused). **Bid-lever eligibility follows the platform's CURRENT strategy, not how the campaign was created** (LFXV2-2665): manual-created campaigns are immediately eligible; an automatic one becomes eligible once an operator switches it to a manual per-click bid, and a manual one switched to automatic becomes ineligible. Since the default changes, a Microsoft campaign created with no `bidding` is `MaxClicks`, so `409` until switched (such campaigns created before LFXV2-2665 got `EnhancedCpc` and are still accepted), and a LinkedIn one is `WEBSITE_VISIT` + `MAX_CLICK`. **Campaigns this service creates**: one dispatched with `bidding.strategy` `manual` is created in exactly the shape accepted here on its platform — Microsoft `EnhancedCpc` with the ad group `CpcBid`; Meta a link-click bid cap; Reddit `MANUAL_BIDDING` `CPC` on the ad group (Campaign Budget Optimization is off, so the campaign carries no strategy, #881); X `MAX` per link click; LinkedIn `CPC` with `optimizationTargetType` `NONE` — so it can be re-bid (a Reddit manual CPM or CPV15 bid, #943, is not: it is recorded with no `max_cpc_bid` and the lever refuses its bid type). One dispatched with automatic bidding (the default) is refused (**409**) until an operator switches it to a manual per-click bid in the platform's own UI: Microsoft `MaxClicks`, Meta `LOWEST_COST_WITHOUT_CAP` or `COST_CAP` billed on `IMPRESSIONS`, Reddit `BIDLESS`, X `AUTO`, LinkedIn `WEBSITE_VISIT` + `MAX_CLICK`. Rows created before LFXV2-2665 were all automatic on Meta, Reddit and X, and on Microsoft `EnhancedCpc` (accepted). Either way the guard decides on what the platform reports, never on what was created. Also **409**: unprovisioned, unknown or mismatched creating ad account, an unusable connection. **400**: a non-finite, non-positive or out-of-range bid, an unknown `bid_type`, or a bid the platform refuses on its own floor/ceiling (Google Ads: the create path's `minCPCBid`–`maxCPCBid` bounds, 0.01–100,000 in the ad account's currency — checked before anything is sent, and a band the service layer's own 1,000,000 ceiling and sub-half-micro cutoff cannot express; Microsoft: the create path's 0.01–1000 bounds, and Microsoft's floor/ceiling/invalid-bid refusals; Reddit: a 400 carrying a structured field error on `bid_value`, and only when no 429 was retried first; Meta: under one minor unit of the account currency, finer than one (a fraction of a yen or of a cent — refused, never rounded, #235), or above 999,999,999,999,999 minor units ("too large to represent exactly" — the most a decoded float64 carries exactly), or a definite refusal whose `error_data.blame_field_specs` names `bid_amount`; X: a definite `INVALID_PARAMETER` 400 whose `parameter` is `bid_amount_local_micro`; LinkedIn: a definite 400 whose FULL body is LinkedIn's structured error envelope — accepted by the duplicate-key identity check, decoded cleanly, its `status` equal to the HTTP status, every input error naming `/Campaign/unitCost/amount` with an amount code (`FIELD_VALUE_TOO_LOW`/`_HIGH`, `CONDITIONAL_VALUE_TOO_LOW`/`_HIGH`, `INVALID_VALUE_FOR_FIELD`) and each echoing a `decimalValue` equal to the bid sent (an omitted echo is not a rejection)) — the message names the reason. **404**: the platform holds no such campaign. **503**: the platform could not be reached or did not confirm (including any Microsoft or Reddit refusal after a retried 429, and any Meta, X or LinkedIn throttle — those writes are never retried in-call) — the row is unchanged; verify the bid in the platform before retrying. Persisted to `campaigns.max_cpc_bid` (migration `000039`), the bid lever's twin of `budget_amount`: a confirmed request, never an observation; a campaign created with manual bidding starts with its create-time bid there. **Several Meta ad sets:** `409`, because they share one bid. |
| GET | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/targeting` | `campaign_manager`; + `global_marketing_ops` for every non-Reddit row (none for Reddit) | JSON | `get-campaign-targeting` (#851): **read a LinkedIn campaign's current audience targeting in `update-campaign-targeting`'s request shape**, for the Optimize editor. One `GET /rest/adAccounts/{account}/adCampaigns/{id}`; nothing is written. Response: `campaign_id`, `platform_campaign_id`, `version` (and the `ETag` header; send it as `If-Match` on the PATCH), `geo_targets` and `location_facet` (`locations`/`profileLocations`) from the location clause, `targeting` (`include`: the other clauses in LinkedIn's order, an `interfaceLocales` clause included; `exclude`: `exclude.or` without the staff exclusions), `interface_locales`, `campaign_locale` (`en_US`), `employer_exclusions` (the row's recorded staff exclusions, which every update merges back), `editable` and `not_editable_reason` (update gate off, row provisioning or needing reconciliation, adopted, no recorded exclusions, unknown recorded facet, LinkedIn omitting account/status or reporting the campaign terminal, upstream facet other than the recorded one, or a facet/combination the update's rules refuse). 403/503: role refused or uncheckable, after the row is loaded and before anything else (every non-Reddit row; a caller without the role therefore sees 404 for a missing campaign). 400: neither LinkedIn nor Reddit. 409: unprovisioned, no recorded ad account, another ad account, no ad account selected or connection not usable, or a `targetingCriteria` shape the update cannot represent. 404: deleted upstream or no connection. 500: LF system connection or credentials. 503: LinkedIn unreadable. No flag for LinkedIn. **Reddit (#912):** a Reddit row answers `campaign_id`, `platform_campaign_id`, `version`/`ETag`, `editable`, `not_editable_reason` and `reddit_targeting` (none of the LinkedIn members): `communities` (names without `r/`) and `interests` (ids) from the subreddit ad group or the single ad group, `geolocations` and `excluded_geolocations` (upper-cased codes/ids) as the union over every recorded ad group, `geolocations_differ`/`excluded_geolocations_differ` when the ad groups disagree, `communities_editable`, `interests_editable`, `geolocations_editable`, `excluded_geolocations_editable` and `not_editable_reasons` (member → reason); `editable` is true when any member is; a campaign status other than exactly ACTIVE or PAUSED (ARCHIVED, DELETED, omitted, blank or unrecognised) makes every member not editable. One `GET /campaigns/{id}` and one `GET /ad_groups/{id}` per recorded ad group; nothing is written. Behind `REDDIT_TARGETING_UPDATE_ENABLED` (400 while off, before Reddit is read). 409: unprovisioned (no platform campaign id yet), no recorded ad account or ad group (adopted), unaddressable ids, another ad account, an ad group gone/under another campaign or account/illegible, no ad account selected or connection not usable. 404: campaign deleted upstream or no Reddit connection. 500: LF system connection or credentials. 503: Reddit unreadable. No `global_marketing_ops` check for Reddit rows: `update-campaign-targeting` applies none to `reddit_targeting`. ARCHIVED/DELETED or status unreported: every member not editable. |
| PATCH | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/targeting` | `campaign_manager` (+ `global_marketing_ops` for segment facets and Meta custom audiences) | JSON | `update-campaign-targeting` (#666, #552 gap 10): **replace a LinkedIn campaign's audience targeting after create, then record it on the row's config snapshot.** Requires `If-Match`. Body: `targeting` (`{"include": [{<facet>: [urn, ...]}], "exclude": {<facet>: [urn, ...]}}`, `linkedInConfig.targeting`'s shape and `ValidateTargeting`'s rules, `include` 1-10 clauses) and `geo_targets` (1-100 `urn:li:geo:<id>`), both REQUIRED: the whole audience, never a delta, because LinkedIn's `PARTIAL_UPDATE` `$set` of `targetingCriteria` replaces it wholesale. Sent as one `POST /rest/adAccounts/{account}/adCampaigns/{id}` with `X-Restli-Method: PARTIAL_UPDATE` and `{"patch":{"$set":{"targetingCriteria":...}}}` built by the create's builder (geo clause first, then the include clauses, `exclude.or` with the create-time `employerExclusions` merged, read from the row's service-owned `result.employerExclusions`, never the caller-editable `config_snapshot`); nothing else is sent. When no clause names `interfaceLocales` the update adds `{interfaceLocales: [urn:li:locale:en_US]}` (the locale every create sends); ten clauses without one are refused. `audienceMatchingSegments`/`dynamicSegments` anywhere need `global_marketing_ops` (403; 503 when the check cannot be made). Behind `LINKEDIN_ADS_TARGETING_UPDATE_ENABLED` (off by default; 400 while off). 400: gate off, targeting/geo refused (message names the rule), non-LinkedIn platform, or LinkedIn's definite 400/422 (service-authored sentence). 409: unprovisioned or provisioning, adopted, no recorded ad account or no recorded `result.employerExclusions` (rows created before #666, or whose create reused a same-name campaign, which keeps the targeting it had), another ad account, LinkedIn reports it terminal or omits account/status, or (#837) the row's result records a `locationFacet` key that is neither `locations` nor `profileLocations` (`null`, `""`, another word or type; own message). The update keeps the recorded facet, and an absent key means the default `locations`. 404: LinkedIn holds no campaign with the stored id, or no connection for the channel. 500: LF system connection missing/unusable or credentials undecryptable. 503: LinkedIn unreachable or unconfirmed (sent once; verify before retrying). On success the snapshot's `targeting`/`geoTargets`/`employerExclusions` are replaced with what was sent and `targetingProfile`, `targetingProfiles` and `jobFunctions` dropped. Not probed live: before enabling, PATCH a paused probe campaign and confirm `GET .../adCampaigns/{id}` reports the new `targetingCriteria` including `interfaceLocales`. **Reddit (#903):** send `reddit_targeting` INSTEAD of `targeting`/`geo_targets` (LinkedIn takes only those two, both required; Reddit only `reddit_targeting`; mixing is **400**; the rest of this entry before **Reddit** is LinkedIn's). Members: `communities` (1-100 subreddit names, `r/` stripped), `interests` (0-200 ids, each at most 100 characters; `[]` clears), `geolocations` (1+ ISO countries, and region/city/DMA ids behind `REDDIT_SUBCOUNTRY_GEO_ENABLED`), `excluded_geolocations` (countries behind `REDDIT_TARGETING_EXCLUSIONS_ENABLED`, sub-country ids behind `REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED`; `[]` clears). `null` is read as absent; the generated Go client sends an empty list as `[]` and a nil one as `null`. An absent member is left as Reddit holds it. `communities`/`interests` go to the subreddit ad group of a split create (#804) or the single ad group; geography to every recorded ad group. Each ad group is one `PATCH /ad_groups/{id}` of its whole `targeting` object (every other member sent back as read; a cleared member left out), under the per-ad-group targeting lock, then re-read to confirm. No `global_marketing_ops` check. Behind `REDDIT_TARGETING_UPDATE_ENABLED` (off; 400). 400: gate off, a member the rules refuse (create's geography rules), a value Reddit does not offer (resolution behind `REDDIT_TARGETING_RESOLUTION_ENABLED`, sub-country validation), a community in the ad group's `excluded_communities`, or Reddit's definite refusal of the first write. 409: still provisioning or needing reconciliation, or no platform campaign id yet (the guards both platforms share), no recorded creating ad account (re-dispatch first), no recorded ad group (adopted), a recorded campaign or ad group id that cannot address a Reddit request, the campaign created or reported under another ad account than the connection, no ad account selected or a connection not usable, a campaign status other than exactly ACTIVE or PAUSED (ARCHIVED, DELETED, unreported, blank or unrecognised), an ad group gone, under another campaign or account or unreadable, communities/interests with no subreddit ad group, communities for a single ad group that targets none, another targeting write in progress. 404: Reddit holds no such campaign. 503: unconfirmed, or a failure after a write applied (partially applied). Values every ad group already holds are recorded without a write. On success the snapshot's `subreddits`, `interests`, `geoTargets`/`subCountryGeoTargets`, `excludedGeoTargets`/`excludedSubCountryGeoTargets` record what was sent. Not probed live. **Meta (#981):** body `meta_targeting` (`age_min`, `age_max`, `genders`, `custom_audiences`, `excluded_custom_audiences`, `advantage_audience`, `locales`, `interests`, `behaviors`, `work_positions`, `countries`, `regions`, `cities`) INSTEAD of the other platforms' members. A named member replaces, an absent one is left as Meta holds it, an empty list clears. The ad set the create recorded is read, the members merged in, and its whole `targeting` sent in one `POST /{ad_set_id}`, never retried in-call; everything not named goes back as read. Behind `META_TARGETING_UPDATE_ENABLED` (default `"false"`; 400 while off), and each non-empty member behind the flag create gates it with. 400: a gate off, a member the create's rules refuse, no location left, overlapping locations, an EU location without both DSA disclosures on the ad set, another ad account's audience, `advantage_audience` turned on over held custom audiences without naming `custom_audiences`, an id Meta no longer offers, on a campaign in a special ad category (#1029, read from Meta) any location change, or targeting or an audience the category does not allow, or Meta's definite refusal. 409: no recorded ad account, no recorded ad set (adopted) or one whose id cannot address Meta, another ad account, a connection with no ad account selected or not usable, the ad set gone or not under this campaign, campaign or ad set DELETED or ARCHIVED or its status not reported, detailed targeting that is narrowed, at create or in Ads Manager (when a detailed list is named), a kind of location this service does not send (when a location is named), an unreadable targeting, or one changed on Meta during the checks. 503: a failed read (nothing changed) or an unconfirmed write. Targeting already held is recorded without a write. Not probed live. **Several Meta ad sets (#1163):** `meta_targeting.ad_set_id` names the one to change; see "Meta several ad sets". |
| PATCH | `/projects/{projectId}/briefs/{briefId}/campaigns/{id}/schedule` | `campaign_manager` | JSON | `update-campaign-schedule` (#873, LinkedIn brief row L20): **change a LinkedIn, Reddit, Google Ads or Meta campaign's end date after create (and a Google Ads campaign's start while it has not started), then record it on the row (`end_date`, snapshot `endDate`; `start_date`, `startDate`).** Requires `If-Match`. Body: `end_date` (`YYYY-MM-DD`, REQUIRED), `start_date` (`YYYY-MM-DD`, optional, Google Ads only: 400 on any other platform); a LinkedIn campaign runs through 23:59:59.999 UTC of that day, a Reddit campaign until 00:00 UTC of it (both as at create). LinkedIn, Reddit, Google Ads and Meta only; **Google Ads (#925)** and **Meta (#979)** are described at the end; the rest of this entry up to **Reddit (#903)** is LinkedIn's. LinkedIn: sent as one `POST /rest/adAccounts/{account}/adCampaigns/{id}` with `X-Restli-Method: PARTIAL_UPDATE` and `{"patch":{"$set":{"runSchedule":{"start":<the campaign's own start>,"end":<new end>}}}}`: LinkedIn's "Create and Manage Campaigns" makes `runSchedule.start` immutable, so it is sent back as LinkedIn reported it; nothing else is sent. When the campaign group ends before the new end, the group's `runSchedule.end` is widened first (a nested `$set`, the create path's `ensureCampaignGroupCoversEnd`, under the event's group lock); a shorter end leaves the group alone. An end the campaign already has is recorded without a write. Behind `LINKEDIN_ADS_SCHEDULE_UPDATE_ENABLED` (off by default; 400 while off). 400: gate off, not a calendar date, already past, not after the campaign's start, a lifetime total the longer flight puts under LinkedIn's $10-a-day fixed-schedule floor (#633), a platform other than LinkedIn, Reddit, Google Ads or Meta, or LinkedIn's definite 400/422 (service-authored sentence). LinkedIn's docs name no rule against shortening a lifetime budget's schedule, so shorter ends are accepted. 409: the project's own LinkedIn connection has no ad account selected or is not usable (an LF system connection fault is 500), unprovisioned or provisioning, adopted, no recorded ad account, another ad account, ended, `ARCHIVED`/`COMPLETED`/terminal, a daily-capped lifetime campaign (LinkedIn runs a total plus daily budget only on a continuous schedule; change its group's end in Campaign Manager), LinkedIn omits account/status/start/group or a readable budget (or reports none), the group would need widening for a campaign with no end of its own (its group's end stops it) or one LinkedIn reports without a name, a lifetime budget not reported in USD (the floor is USD-only), or the group ends earlier and holds another campaign that can still serve with no end of its own or one later than the group's (any budgets, daily-only included) whose flight widening would lengthen, or the campaign's own end is later than its group's end (the group's end stops it, so widening would extend it first). The same end the campaign already has skips the status/ended/past checks (identity checks still run), so a retry after a confirmed write whose row update failed reconciles. 404: LinkedIn holds no campaign with the stored id, or no connection for the channel. 500: LF system connection missing/unusable or credentials undecryptable. 503: LinkedIn unreachable, the group could not be confirmed to cover the end (campaign not modified), or the campaign write unconfirmed (sent once; verify before retrying). Not probed live: before enabling, PATCH a paused probe campaign and confirm `GET .../adCampaigns/{id}` and its group report the new end. **Reddit (#903):** `end_time` (00:00 UTC of `end_date`, as at create) is PATCHed on `/campaigns/{id}` and on every ad group the create recorded (`/ad_groups/{id}`, both groups of a split create), `{"data":{"end_time":...}}` only, after an ownership read of each; a later end goes to the campaign first, an earlier one to the ad groups first, and entities already at the end are skipped. Behind `REDDIT_SCHEDULE_UPDATE_ENABLED` (off; 400). 400: gate off, not a date, past, not after the start, a LIFETIME_SPEND budget the longer flight puts under $5 a day, or Reddit's definite 400/422 on the first write. 409: no recorded ad group (adopted), ARCHIVED/DELETED, ended, CBO off or unreported, status or start unreported, an ad group gone or not under this campaign, or for a longer flight a `goal_type` unreported or not `LIFETIME_SPEND`/`DAILY_SPEND` or a lifetime `goal_value` unreported or not positive. 503: a write unconfirmed (including a 2xx response with a duplicated key or an explicitly null `end_time` echo), or any failure after one was applied (partially applied). An end every entity already has is recorded without a write. Not probed live. **Google Ads (#925)**: one `campaigns:mutate` of `end_date_time` (23:59:59 of `end_date` in the ad account's time zone, read from `customer.time_zone`, as at create) and, with `start_date`, `start_date_time` (00:00:00), only while the campaign has not started. Behind `GOOGLE_ADS_SCHEDULE_UPDATE_ENABLED` (default `"false"`; 400 while off). 400: the gate off, not a calendar date, end before start, an end or new start already past in the account's time zone, or Google's definite refusal. 409: REMOVED, already ended, a start change on a started campaign, status or start not reported, or an unknown time zone. 503: unconfirmed write. Dates already held are recorded without a write. **Meta (#979)**: one `POST /{ad_set_id}` of `end_time` (23:59:59 UTC of `end_date`, as at create) on the ad set the create recorded, never retried in-call. Behind `META_SCHEDULE_UPDATE_ENABLED` (default `"false"`; 400 while off). 400: the gate off, not a calendar date, past, not after the start, or Meta's definite refusal. 409: no recorded ad set (adopted), the ad set gone or not under this campaign, the campaign or the ad set DELETED or ARCHIVED, already ended, or a status or start not reported. Only a 2xx with `success: true` counts as applied. 503: unconfirmed write. An end already held is recorded without a write. Not probed live. **Several Meta ad sets (#1163):** the end date goes to each; see "Meta several ad sets". |

**Per-campaign metrics-read support by platform**: this row documents the shared `MetricsReader` capability and endpoint; the remaining per-platform `ReadMetrics` adapters land in their own PRs.

| Platform | Supported windows |
|----------|-------------------|
| Google Ads | All seven. The adapter maps each window to the matching GAQL date literal (`last_30_days` → `LAST_30_DAYS`, and so on) behind an allow-list, so the platform-agnostic value never reaches the query as caller-supplied text. |
| Meta Ads | All seven. Each maps to a Graph Insights `date_preset` (`last_30_days` → `last_30d`, and so on) through a fixed allow-list, so an unrecognized literal fails locally rather than reaching Meta. |
| X (Twitter) Ads | `today`, `yesterday`, `last_7_days` only — the stats endpoint caps a queryable range at 7 days, so the wider windows return `400`. This is why X defaults to `last_7_days` rather than `last_30_days`. |
| LinkedIn Ads | `today`, `last_7_days`, `last_30_days`, `this_month`, `last_month`. `yesterday` and `last_14_days` return `400` — the Ad Analytics finder takes an explicit date range and these two have no mapping today. |
| Reddit Ads | `today`, `last_7_days`, `last_30_days`, `this_month`, `last_month`. `yesterday` and `last_14_days` return `400` — no date-range mapping today. |
| HubSpot (email) | All seven — but the window does NOT scope the counters. HubSpot's statistics span selects WHICH EMAILS are in scope by SEND date; the counters returned are that email's totals to date. `today` and `last_30_days` on an email sent this morning return the SAME numbers, and a window not containing the send date returns nothing at all (a **409**, not zeros). `window` in the response records what was ASKED, not a period the counters are scoped to. |

Reddit Ads is wired but **default-OFF**: the contract now follows Reddit's official public OpenAPI document (LFXV2-3282), but no request has been made against a live ad account, so the adapter returns the same 400 as an unsupported platform unless the deployment sets `REDDIT_METRICS_ENABLED=true`. That is deliberate — behaviour a schema cannot express (zero-activity rows, the account's attribution window) is still unconfirmed, and a 200 would look authoritative to every consumer while the caveats are not carried in the response. Every Reddit report request — this metrics read's, the Reddit account monitor's per-campaign reports and the audience read's, each page and each 429 retry — takes a slot in the ad account's reporting budget (45 per 60 s of Reddit's documented 60, shared by every replica) before it is sent; a request that cannot get one before its deadline is not sent and fails (a metrics read then answers 503, a monitor row is `fetch_failed`).

The **email channel adds an optional `email` object** to the response, present only for HubSpot campaigns and absent for every ad platform. It carries `sent`, `delivered`, `opens`, `clicks`, `bounces`, `unsubscribes`. The parent object's `impressions`/`clicks` mirror `opens`/`clicks`, and its `cost_micros` is always `0` — HubSpot bills no per-send cost, so that `0` is "not billed here", not "free". **It must never be blended into a cross-channel cost-per-acquisition**, which would divide real ad spend across email conversions and understate CPA.

Email adds one more **409** case, and it is the ORDINARY one rather than an edge: `Dispatch` stages the cloned email as a DRAFT for a human to send, so every read between staging and the send finds no sent email in the window. Three states arrive in that one upstream shape and cannot be told apart — sent outside the window, never sent, or no such email — so the message names all three instead of guessing. A 503 here would report an outage on a healthy integration.

Microsoft Ads is supported but **default-OFF**: its only reporting surface is the Reporting API v13, which is REST/JSON but **asynchronous** (submit → poll → download). The adapter absorbs that behind one bounded call — a 15s submit+poll budget, under `metricsCallTimeout` — and answers `ErrReportNotReady` rather than hanging when a report is still building. Because the contract follows Microsoft's published docs but has not been verified against a live account, reads answer **400** until `MICROSOFT_METRICS_ENABLED="true"`; see `docs/knowledge/code/internal-dispatch.md`.

**Tentative** (later phases, same nesting + `campaign_manager` gating): budget adjust, bid-strategy change, per-keyword bid, ad/creative rotation, ad-copy edit, geo-target edit, audience edit, bid modifiers, scheduling, flight-date change. Adding keyword targeting on Reddit or X is supported upstream but deliberately not built: every keyword lever here only reduces what serves. Cross-platform budget reallocation, if built, is modeled as a first-class per-project resource with its own single-target mutations — not a bulk endpoint.

### Platform Connections (new — typed per provider, singleton per project)

A connection is **singleton per provider per project**: a project holds at most one connection of any given provider (one Google Ads account, one LinkedIn ad account, …). Multiplicity of accounts across the Linux Foundation lives at the **project** level, not inside a project — CNCF, OpenSearch, and TLF are each their own project, each owning its own single connection per provider. (TLF is both an umbrella over child-foundation projects *and* its own project with its own account; it owns only its own connection. Cross-foundation roll-up is a read concern handled by the UI backend — see the Monitoring note below — not by holding multiple connections on one project.)

Because the connection is a singleton, there is **no service-generated `{id}` in the path** — the provider name *is* the identity within the project. The path token is the **same provider key used everywhere else in this service** (`google-ads`, `linkedin-ads`, …, and `hubspot` for the non-ads provider), so the mapping is consistent end-to-end: path `connection-google-ads` → table `google_ads_connections`. Connections are strongly typed per provider (see [channel-connections-schema.md](channel-connections-schema.md)). The table below shows the pattern for `google-ads`; every provider (`linkedin-ads`, `meta-ads`, `reddit-ads`, `twitter-ads`, `microsoft-ads`, `hubspot`) exposes the identical shape with its own typed payload.

| Method | Path | FGA relation | Type | Description |
|--------|------|--------------|------|-------------|
| POST | `/projects/{projectId}/connection-google-ads` | `campaign_manager` | JSON | Create the project's Google Ads connection (`409 Conflict` if one already exists). `projectId` MUST be a canonical slug, not a UUID (see the slug note below). **`LFX_FORCE_SYSTEM_ADS_ACCOUNT` adds a conditional 400 to this row.** While that deployment-wide env var is set to exactly `true`, a write that would newly set or CHANGE the connection's `account_id` is refused with **400** for the six PAID-ADS providers (`google-ads`, `linkedin-ads`, `meta-ads`, `reddit-ads`, `twitter-ads`, `microsoft-ads`). **HubSpot is untouched** — its `account_id` is a marketing list id that no ad-account discovery ever produced, and the guard asks `Provider.IsPaidAds()` precisely so the email channel is never caught by it. The reason is reversibility: while the flag is on, account discovery resolves the LF SYSTEM credential, so every id the picker can offer names an LF-owned account; persisting one onto a project's own row outlives the flag, leaving credentials from one account and a target from another once it is turned off. The guard reads the env var per request (the dispatch layer caches its copy at construction, so the two are not in step until a restart). On create there is no prior row by construction, so **every non-empty `account_id` in the body is newly set and is refused**. The consequence is deliberate and worth planning around: `linkedin-ads` and `reddit-ads` both declare `account_id` **required** on their create payloads (`design/connection.go`), so a body omitting it does not decode — **those two cannot be connected at all while the flag is on**. `google-ads`, `meta-ads`, `twitter-ads` (as of LFXV2-3319) and `microsoft-ads` (as of issue #181) are credentials-first (no `Required("account_id")`), so they can still be created and then pointed at an account after the flag is cleared. |
| GET | `/projects/{projectId}/connection-google-ads` | `campaign_manager` | JSON | Get the connection (credentials redacted); returns ETag. |
| PUT | `/projects/{projectId}/connection-google-ads` | `campaign_manager` | JSON | Replace connection config (requires `If-Match`; does not set credentials). **`LFX_FORCE_SYSTEM_ADS_ACCOUNT` adds a conditional 400 to this row.** While that deployment-wide env var is set to exactly `true`, a write that would newly set or CHANGE the connection's `account_id` is refused with **400** for the six PAID-ADS providers (`google-ads`, `linkedin-ads`, `meta-ads`, `reddit-ads`, `twitter-ads`, `microsoft-ads`). **HubSpot is untouched** — its `account_id` is a marketing list id that no ad-account discovery ever produced, and the guard asks `Provider.IsPaidAds()` precisely so the email channel is never caught by it. The reason is reversibility: while the flag is on, account discovery resolves the LF SYSTEM credential, so every id the picker can offer names an LF-owned account; persisting one onto a project's own row outlives the flag, leaving credentials from one account and a target from another once it is turned off. The guard reads the env var per request (the dispatch layer caches its copy at construction, so the two are not in step until a restart). The comparison is against the STORED value and is exact apart from a surrounding-whitespace trim, so **re-sending the id already on the row is allowed** (the write moves nothing) and **clearing a selection is allowed** (an absent/empty `account_id`, since PUT is a full replace and refusing it would trap a connection in whatever state the flag found it in). Only a change to a different non-empty id is refused. **Omitting a stored optional config field is refused with 400 (issue #300).** PUT stays a full replace for every field the caller sends, but on `meta-ads` (`app_id`), `reddit-ads` (`conversion_pixel_id`), `twitter-ads` (`as_user_id`), `microsoft-ads` (`customer_id`) and `hubspot` (`portal_id`, `sender_email`, `sender_name`, `brand_kit`) a body that leaves out a field the row has a non-empty value for is refused with **400** naming every such field (`config.<key>`), before any write. Send the current value to keep it, or `""` to clear it deliberately; JSON `null` counts as omitted, and omitting a field the row has no value for is fine. The check reads the row and judges it at the `If-Match` version: if the row has already moved, the answer is **412** (checked before both this guard and the force-system guard, so a stale `If-Match` is never answered with either guard's 400), and a writer that moves it after the read makes the write itself fail with 412, so the guard opens no race. A body that sends every optional field pays no extra read. `linkedin-ads` has no optional config field (`org_id` is Required). **`google-ads` (`login_customer_id`) is not guarded yet**: an omitted `login_customer_id` still clears it. |
| DELETE | `/projects/{projectId}/connection-google-ads` | `campaign_manager` | JSON | Remove the connection (soft delete). |
| POST | `/projects/{projectId}/connection-google-ads/test` | `campaign_manager` | JSON | **This row stands for six endpoints** — `{provider}` = `google-ads`, `meta-ads`, `reddit-ads`, `twitter-ads`, `microsoft-ads` or `hubspot`; LinkedIn's `/test` is the row below. Verify the stored credential **against the provider** (LFXV2-2665). Until that ticket, all six answered `OK: true` the moment a credential blob existed in the row — never decrypting it, never authenticating, never touching the configured account — so a refresh token revoked months earlier tested clean and failed at campaign creation. Each now runs a live read with the stored credential (`Orchestrator.ProbeConnection` → the platform dispatcher's `ProbeConnection`): Google Ads `ProbeAccountReach`, Meta `GET /me/adaccounts`, Microsoft `ListAdAccounts`, Reddit `GET /ad_accounts/{id}`, X `GET` on the account root, HubSpot the private-app token-info endpoint. Where the platform enumerates accounts, the configured `account_id` must appear in the answer; Reddit and X read the configured account **directly**, which is the stronger check. **Google Ads is the exception, and answers about REACH rather than membership** (LFXV2-2665): without a login-customer id it calls `ListAccessibleCustomers` and the configured id must be in that list, but in manager mode it walks `customer_client` **unfiltered** — the same projection the account picker uses with the picker's `WHERE` removed — and then reads the account's own `manager` and `status` fields. That is deliberate: the picker filters to `status = 'ENABLED'` non-manager rows, so presence in the picker's list proves dispatch capability while ABSENCE from it proves nothing, and reusing the filtered walk would report a disabled or manager account as unreachable. The walk therefore yields four verdicts, three of them failures with distinct remedies: reachable (`OK: true`), reached but a **manager account** (a manager cannot host campaigns — point the row at a client account), reached but **not enabled** (cancelled, suspended or closed at Google — the id is right and the account is not usable), and not present in the hierarchy at all. A configured id that is not a usable customer id is rejected before the call, because the dashed form the Google Ads UI displays can never match Google's undashed answer. As of LFXV2-2665 `account_id` also carries a `Pattern` (`^([0-9]+)?$`) and a `MaxLength` at the design layer, so an HTTP caller can no longer store the dashed form at all; the runtime check stays because Goa validates only the HTTP transport, and bootstrap, migrations and rows written before that pattern existed never passed through it. HubSpot checks no account at all, because `portal_id` is not one: nothing routes on it (its only readers build `app.hubspot.com` deep links for assets that already exist) and the portal a campaign lands in is the token's own. So a HubSpot `portal_id` that is blank, stale or mismatched still answers `OK: true` — a mismatch is logged as a warning, since it builds deep links into a portal the operator is not looking at, but failing the test would report a working connection as broken. An unconfigured **ad** `account_id` is a failure, since such a connection cannot run a campaign, and it is decided **before** the upstream call on all five: letting the enumeration run first meant an unrelated `5xx` could classify inconclusive and answer with a platform that could not be reached — an outage to wait out — for a connection naming no account. A configured id the platform's own request builder refuses (Reddit's path guard) fails the same way, and deliberately does NOT report the credential as rejected — the platform never evaluated it, and the remedy is the account id on the row. Credentials are resolved through the project's **own** connection only, never the `LFX_FORCE_SYSTEM_ADS_ACCOUNT` system-row fallback — the same trust boundary as the LinkedIn row below, and for the same reason: a test answered from a borrowed row reports a connection the project does not have as healthy. `internal/dispatch/probe_owned_resolver_test.go` pins that as a source-derived guard, because the mistake compiles and only misbehaves for projects with no connection of their own. Outcomes match the LinkedIn row's shape. A confirmed rejection by the platform (an authentication or authorization refusal, a token-refresh request the platform refused on the merits, or the configured account absent from a complete enumeration — for Google Ads also a reached account that is a manager or is not enabled) is an ordinary **FAILED test** (`OK: false`) and is the ONE class whose message is echoed — and that message is authored by this service, never copied from the platform, because several of these clients render request URLs and raw response bodies and three of them carry the client secret and refresh token in the request body they would quote. A failure that proves nothing about the credential (rate limit, `5xx`, a transport or pre-send failure, an unreadable response envelope, or any error the platform adapter does not recognise) also answers `OK: false` — `ok` is declared as a conjunction, the credential authenticated AND the configured account passed that provider's own check, and an incomplete probe establishes neither half of it (deliberately not justified as "the credential did not authenticate": on the two-leg providers a refresh can SUCCEED before the account read fails) — but its message says the platform could not be reached and says nothing about the stored credential, so it is never confused with a refusal. An error that is neither — the platform refusing a request this service BUILT, which is not a verdict on the credential — is a typed **500** carrying `domain.ErrServiceDefect` (`reason=probe_request_rejected`), as is a build where the platform's dispatcher is unregistered or cannot run the probe (`reason=probe_unwired`); the alternative, treating either as inconclusive, would silently stop testing anything the day an endpoint moves. A credential that fails authenticated decryption is likewise a **500** that echoes nothing (`domain.ErrCredentialDecryptionFailed`). A connection that cannot be used as configured (inactive, or an incomplete or undecodable credential blob) fails the test with a FIXED remedy message quoting no part of the error, since one of those conditions is found by decoding the decrypted blob. A failure to READ the connection row is a **503** — nothing was learned, and it is the one outcome here retrying can fix. With no credential stored at all the platform is never contacted: the test fails naming the absent credential, because "authorize this connection" and "re-authorize this connection" are different remedies. |
| POST | `/projects/{projectId}/connection-linkedin-ads/test` | `campaign_manager` | JSON | **LinkedIn is the one provider whose `/test` departs from the row above.** It does not go through `ProbeConnection` at all: its upstream verification predates LFXV2-2665 and is strictly stronger, so it was left where it is rather than re-pointed at a weaker check. Beyond authenticating and walking the ad-account enumeration, it additionally cross-checks the connection's stored `org_id` against LinkedIn's own `reference` field on the configured ad account (`Orchestrator.VerifyAccountOrg` → `LinkedInDispatcher.VerifyAccountOrg` → `linkedin.Client.VerifyAccountOrgReference`), resolved from the project's OWN connection only — never the LF system-account fallback, same trust boundary as the `account-monitor` row below. One consequence worth stating: when `LFX_FORCE_SYSTEM_ADS_ACCOUNT` is set, campaign CREATION dispatches through the LF system row while this endpoint still verifies the project's own row, so a passing `/test` in that mode is not a prediction about which account a create will run on — it answers only "is this project's stored pairing correct". A confirmed org mismatch, the configured account being absent from a complete ad-account enumeration, or a credential/authorization failure surfaced while walking the enumeration (expired or invalid credentials, an application-authorization rejection, or a `403` from LinkedIn — a refusal LinkedIn reached on the merits against this token, which will not start succeeding on its own) is folded into an ordinary **FAILED test** (`OK: false`) — each proves the credential cannot perform the verification, so it is reported the same as any other bad connection. A non-authentication failure of the enumeration walk itself (a connection failure, a mid-flight transport error, a `429` rate limit, a `5xx`, or a pagination fault — not a credential problem and not a refusal) is different: it proves nothing about the account/org agreement, so while it too answers `OK: false` — an incomplete walk establishes neither half of the conjunction `ok` names, and the message may therefore claim neither half — not that the credential failed, and equally not that it succeeded, since the baseline gating entry to the walk is local (the row exists and carries a credential) and a walk that failed before send left LinkedIn with nothing to evaluate — its message names the unreachability and says nothing about the stored pairing, keeping it distinct from a confirmed mismatch. Several failure classes escape both of those and return a typed **500** instead: a credential that fails authenticated decryption (`domain.ErrCredentialDecryptionFailed`, service-side, never echoes cipher material into the response), and three carrying `domain.ErrServiceDefect` — a defect in this service's own token handling (a refresh request LinkedIn refused on protocol grounds, `reason=token_request_rejected`), a **non-`429`, non-`403` `4xx`** refusal of the ad-account discovery request itself (`reason=account_discovery_rejected` — that request embeds neither the stored account id nor the configured org id, so refusing it is not a verdict about the pairing), and a build in which LinkedIn's dispatcher is unregistered or cannot run the cross-check at all (`reason=org_verification_unwired`). None is evidence the stored connection is broken, so none is reported as a failed test; each names in its log the party who can actually act, which for all four is this service's owners rather than the operator. A stored `account_id` or `org_id` that is not a numeric platform id — the empty string included — also fails the test (`OK: false`), and is decided without contacting LinkedIn at all: `targeting.go` refuses the same values when binding the account and building the organization URN, so such a connection cannot create a campaign regardless of what the enumeration would have said. Two further classes never reach a verdict at all. A stored connection that cannot be used as configured (inactive, or an incomplete or undecodable credential blob) fails the test (`OK: false`) with a FIXED remedy message that quotes no part of the underlying error, because one of those conditions is detected by decoding the decrypted credential blob. And a failure to READ the connection row — a datastore outage — is a **503**, not a failed test: nothing was learned about the connection, and it is the one outcome here that retrying can fix; so is this endpoint's own orchestrator being unwired (`resolveBackendWithOrch`), which is the "this endpoint is unavailable" sense of 503 rather than anything about the connection. Every outcome above is reached by MATCHING a sentinel, including the failed verdicts (`domain.ErrOrgVerificationFailed`), which are the only class whose own message is echoed into the response — anything unrecognised also fails the test (`OK: false`) but with fixed text, its detail going to the server log instead, so a class added later cannot inherit the echo by falling through. `OK: true` on its own does not distinguish a confirmed match from an inconclusive comparison (LinkedIn has no reference on the account to compare against) — see [`internal-service.md`](knowledge/code/internal-service.md) for why that distinction is not this endpoint's to make. |
| POST | `/projects/{projectId}/connection-google-ads/set-credential` | `campaign_manager` | JSON | Replace the stored (encrypted) credential. Split out from `PUT` so credential replacement is independently permissioned/audited. Not "rotate" — the service does not generate/swap secrets upstream. |
| GET | `/projects/{projectId}/connection-{provider}/accounts` | `campaign_manager` | JSON | **This row stands for all six `AccountLister` providers** — `google-ads`, `meta-ads`, `linkedin-ads`, `microsoft-ads`, `twitter-ads` and `reddit-ads` (`list-reddit-ads-accounts`, LFXV2-2665: every business the credential can access via `GET /api/v3/me/businesses`, then each business's `GET /api/v3/businesses/{business_id}/ad_accounts`, following `pagination.next_url` with page and item caps; all or nothing — an upstream failure, a 429 that outlasts the bounded retry, a malformed body or a cap overrun is **503**, never a short or empty list; an account reachable through two businesses is listed once; label `name [currency] (business)`; the two Reddit operations are taken from Reddit's published v3 reference and not yet exercised against a live account); the Meta row below records only where Meta's own behaviour differs. Enumerate the ad accounts **reachable upstream with the stored credential**, so an operator can pick which one the connection should point at. Live read against the provider (Google Ads `customers:listAccessibleCustomers`); never persisted. Available for every provider whose dispatcher implements `AccountLister` — Google Ads, Meta Ads, LinkedIn Ads, Microsoft Ads, X/Twitter Ads and Reddit Ads today. The capability is optional per dispatcher, like `MetricsReader`, and **all of them share one handler implementation**, so the status mapping below cannot drift apart between them. Stated as the shape rather than a fixed list: the membership grows, and an enumeration is falsified by the next provider added without anything failing. **Status codes** (all four published by the Goa design): **400** when the platform has no account-discovery capability wired, **or** the stored connection exists but is not usable as it stands (inactive, incomplete credential blob, malformed stored config, or a credential blob too short to be valid ciphertext — none improve with time, so a 503 would be a false promise). **404 in two setup states, neither of them an outage.** The first is that NEITHER the project nor the LF system account has a connection — a project with no connection of its own falls back to the system row and gets a `200` listing the accounts the LF credential reaches, which is deliberate: those are the accounts its campaigns would actually run on. The second is that the project once connected and **explicitly disconnected**: `Delete` soft-deletes and `Get` filters the tombstone out, so a disconnect would otherwise be indistinguishable from never having connected and would silently earn the project the LF credential. `credsSource.systemConn` therefore probes `ConnectionRepo.Disconnected` first and refuses the fallback, so a disconnected project gets 404 **even when the LF system row exists and is perfectly usable**. That is the intended answer, not a gap: absence of a statement is what the fallback is for, and a statement to the contrary is not absence. A 503 in either case would tell the caller to retry something that cannot succeed until a connection exists. **500 for the defects no caller and no operator can edit their way out of**: a well-formed credential blob that fails authenticated decryption (a wrong/rotated application key, or a corrupted row — indistinguishable to GCM, and neither is something the caller can edit); a fallback onto a system row that is itself unusable; and a defect in THIS SERVICE (`ErrServiceDefect`, `reason=token_request_rejected`), which is matched ABOVE the 400 below precisely because that 400 names stored fields to go and check and every one of them is correct here. Stated as the property rather than a count: the previous wording fixed a number that the next sentinel routed here falsified. The second is 500 rather than the 400 above because the 400 tells the caller to fix "the stored connection" and this caller HAS none — the reserved scope is unaddressable, so only an operator can act, and the failure is deployment-wide rather than about their project. **503** when the provider call fails — and also **before Google is called at all**, when the disconnect probe or the system-row fallback read fails against the database. That probe fails CLOSED: an unanswered "did this project disconnect?" is not a no, so the request is refused rather than resolved onto the LF credential. Those are genuine retryables, which is why they are 503 rather than the 404 above. **Serves first-time setup as well as re-pointing.** `GoogleAdsConnectionConfig` no longer declares `Required("account_id")` (nor does `MetaAdsConnectionConfig`, as of LFXV2-3061, nor `TwitterAdsConnectionConfig`, as of LFXV2-3319, nor `MicrosoftAdsConnectionConfig`, as of issue #181 — Google Ads, Meta, X and Microsoft are the four providers whose connection can be created credentials-first. LinkedIn gained the discovery endpoint in LFXV2-3064 but is not yet credentials-first, and it takes MORE than one change to make it so — naming only the bootstrap map would send the next change to do half the work. It still declares `Required("account_id")` on its PUBLIC payload (`LinkedInAdsConnectionConfig` in `design/connection.go`), so an account-less connection cannot even be created over HTTP; `accountDiscoveryProviders` in `internal/bootstrap/sysacct.go` separately gates whether an account-less SYSTEM row is installable; and LinkedIn additionally needs its create path to tag the missing choice, which `Dispatch` does not do today. All three gates, not just the map. X (LFXV2-3319) and Microsoft (issue #181) each held both halves and were carried across BOTH config gates together in one change, which is what "half the work" warns against doing one at a time. Reddit has both halves since LFXV2-2665 but still declares `Required("account_id")` on `RedditAdsConnectionConfig` and is not in the bootstrap map), so the bootstrap is `POST .../connection-{provider}` with credentials only → `GET .../accounts` → `PUT .../connection-{provider}` with the chosen id. A connection between those steps stays `status=active` (discovery refuses a non-active connection, so any other status would dead-end the flow) and reports `account_id` as `""`. Operations that actually need an account report it non-retryably rather than as a 503, because waiting cannot fix a choice only a human can make — but the shape differs by endpoint, and **this paragraph describes Google Ads; Meta differs, see the row below**. For Google Ads the **status toggle** and **metrics read** need the account id (they share `validateGoogleAdsConnection` with create) and answer a synchronous **409** whose message names the missing account specifically (matched ahead of the general unusable-connection arm). **Campaign create** is asynchronous for both providers: it answers **202**, and the dispatcher error's TEXT is never rendered into the job result — since issue #208 `dispatchPlatform` reports it by classification only (`DispatchFailureMessage`) — so on the create path the reason token reaches an operator through the dispatch-failure **log line** and as the polled result's `(reason: account_not_selected)` suffix. No endpoint exposes a machine-readable `reason` field — `ConflictError` carries only `code` and `message` — so `account_not_selected` is a log/reason token, not part of the HTTP contract. The two mechanisms compose: a project that has connected nothing at all falls back to the LF system row, while a project that HAS connected credentials but has selected no account is served by its own row and never falls back — its connection exists, so there is nothing to fall back from. |
| GET | `/projects/{projectId}/connection-meta-ads/accounts` | `campaign_manager` | JSON | The same thing for Meta: enumerate the ad accounts reachable with the stored credential, so an operator can pick which one the connection points at. Live read against Graph `GET /me/adaccounts`; never persisted. Ids come back in `act_<digits>` form, ready to store as the connection's `account_id` verbatim. **Status mapping is literally the same code** — both handlers call one `listAccounts` helper parameterized by provider, so 400/404/500/503 cannot drift apart between them; only the caller-facing remedy text differs (Meta's names `access_token`, the field its set-credential payload carries, not `login_customer_id`). Two Meta-specific behaviours: (1) accounts Meta reports as **disabled, unsettled, pending review/settlement, in grace period or closed are RETURNED**, with the reason appended to the label (`"LF Events (disabled)"`), not filtered out — dropping them would answer "your token reaches no ad accounts" about an account sitting right there and send the operator hunting a permissions problem that does not exist; refusing to *create a campaign* on such an account stays where it already is, in the client's preflight. (2) An **incomplete enumeration is an error, never a short list**: a 2xx body with no `data` field, a `next` link with no cursor, a repeated cursor, or more than 2000 accounts all return a failure rather than what was collected, because a truncated list is indistinguishable from a complete one at the boundary and the caller acts on the absence. Meta's `paging.next` is never followed — it carries `access_token` and `appsecret_proof` as query parameters, so each page's path is rebuilt from the opaque `after` cursor instead, keeping the credential out of request URLs and error text. **Serves first-time setup as well as re-pointing, as of LFXV2-3061**: `MetaAdsConnectionConfig` no longer declares `Required("account_id")`, so the same `POST` (credentials + `page_id`) → `GET .../accounts` → `PUT` bootstrap Google Ads has is available here. What gated that was not the discovery endpoint but the other half — Meta's **campaign create**, the one Meta path that requires an account id (the status toggle and metrics read target the campaign node by id and need none), used to answer an empty account id with a generic error. `requireMetaAccountID` now tags it `ErrAccountNotSelected` + `ErrConnectionNotUsable`, so `unusableConnectionReason` names the missing choice as `account_not_selected`. **Where that reaches an operator is the log and, since issue #208, the job result's classification** — create is queued work, and `dispatchPlatform` reports a dispatcher error only as a fixed sentence per class (`DispatchFailureMessage`), here naming `account_not_selected`. Meta gets no synchronous 409 from this sentinel the way Google Ads does, because Meta's status toggle and metrics read do not need an account id at all (they target the campaign node by id), so create is Meta's only account-needing path and it is the asynchronous one. |
| GET | `/projects/{projectId}/connection-{provider}/account-monitor?account_id=&days=&scope=` | `campaign_manager` | JSON | **This row stands for six endpoints** — `{provider}` = `google-ads`, `linkedin-ads`, `meta-ads`, `reddit-ads`, `microsoft-ads` or `twitter-ads`. **Project-scoped on Google Ads, Meta, Reddit and X; account-scoped on LinkedIn and Microsoft** (lfx-self-serve-ops#897): those four platforms each run ONE ad account shared by every foundation ([architecture.md § Account Tenancy](architecture.md#account-tenancy)), so their monitors return only the campaigns this service recorded for `{projectId}` (its `campaigns.platform_campaign_id`s on that platform), for every caller — the account read is filtered before the rules and `totals` run, so action items and totals describe only those campaigns. A project with no campaigns recorded on the platform gets **200 with an empty monitor and no upstream call** (on X no saved-report read, list or submission either) — before the connection is resolved, so such a project without a connection also gets 200 rather than 404. A malformed `account_id`, and on X a monitor switched off by `TWITTER_METRICS_ENABLED`, are still **400** whatever the project has recorded: each platform's credential-free precheck (`MonitorScopePrecheck`) runs before the scope is read. A recorded campaign that is not deleted, whose stored provenance names a different account than `account_id` (or, on Google Ads, Reddit and X, names none) fails the read with **409** rather than returning a partial picture: `AccountMonitorScopeConflictError` on Google, Meta and Reddit and `AccountMonitorConflictError` on X, each with a required `reason` — `campaign_account_mismatch`, or `campaign_scope_invalid` for a recorded campaign id the platform cannot read. Campaigns deleted in this service stay in the monitor, because a local delete does not stop the upstream campaign, unless one does not fit `account_id` — recorded under a different account (on Google Ads, Reddit and X, also recording none), or carrying an id the platform cannot read — or another project has since taken it over (holds it live, or recorded it later even if since deleted); such a campaign is omitted, never a 409. X's saved report still covers the whole account; only the response is scoped. **Microsoft and X are report-backed and differ as follows; everything after this paragraph describes the other four unless it names them.** Its delivery metrics come from Microsoft's asynchronous Reporting service, which takes minutes, so the campaign list is read live and the metrics come from the last report that finished: the response adds `metrics_as_of` (when that report was requested from Microsoft — the point in time the metrics describe; absent before the first finishes), `metrics_pending` (a newer report is building), and `metrics_window_start` / `metrics_window_end` (`YYYY-MM-DD`, the first and last calendar day the metrics cover, both inclusive, taken from the saved report's own window; absent before the first report finishes and omitted on the four live-read platforms, which cover exactly the requested days). `days` is the REQUESTED window echoed back; the covered days are what these two fields state. On Microsoft they are the report's `CustomDateRangeStart`/`End` UTC dates, aggregated in the report's GMT (Europe/London) time zone. On the first read for an account and window every campaign is `fetch_failed` and excluded from pacing and action items. `account_id` must match `^[1-9][0-9]{0,17}$` (re-checked by `microsoft.ValidateMonitorAccountID`), the same own-connection-only and bound-account rules apply (`ErrAccountNotManagedByConnection` → 400), and the endpoint answers 400 while `MICROSOFT_METRICS_ENABLED` is not `true`. See [Account-Monitor Endpoints](knowledge/architecture/account-monitor-endpoints.md#microsoft-a-report-backed-monitor). **X** (`twitter-ads`) works the same way for every `days` value — its synchronous stats are capped at 7 days per request — with the metrics coming from X's asynchronous stats jobs (active campaigns found via `active_entities`, one job per 20, the jobs' ids saved as one composite report id); the campaign list, budgets (`*_local_micro`, account currency) and line-item flights (account-timezone dates) are read live. `account_id` must match `^[A-Za-z0-9]+$` with at most 64 characters, the connection's own rule (re-checked by `twitter.ValidateMonitorAccountID`), the same own-connection-only and bound-account rules apply, `conversions` is never reported, the rules judge the saved report's own account-local window (not the service's UTC "today"), results files are fetched only from X's documented `ton.twimg.com` host, the rules judge only the days a line item is actually scheduled on (the union of the line items, so a gap between them is not "scheduled"), amounts in action-item text are printed as "in account currency" with no currency symbol (the response's `currency` names it when X reported one), and the endpoint answers 400 while `TWITTER_METRICS_ENABLED` is not `true` — the stats-jobs contract is unverified against a live account, as Microsoft's is; the flag gates both features on X's stats-jobs contract — this monitor and the X audience read (`/twitter-ads/audience`) — and excludes only X's synchronous per-campaign metrics read. **X limits, answered 409 `AccountMonitorConflictError` (this method's own body; `reason` is always present):** more than **200 campaigns active in the window** on the whole shared account, every project's campaigns counted and not only this project's (one report is at most ten stats jobs of 20) → `account_too_many_active_campaigns`; an account timezone whose local midnight is not a whole UTC hour (e.g. Asia/Kolkata, +05:30) → `account_timezone_unsupported`, because X takes whole-hour window bounds only and the service never queries a shifted window under the account's own days. Both are permanent, so they fail the read rather than being retried (a still-fresh saved report is served). A 90-day window that crosses a DST fall-back covers the trailing 89 whole local days (90 such days exceed X's 90-day cap by an hour); the response still echoes `days: 90` and states the 89 covered days in `metrics_window_start` / `metrics_window_end`, which on X are the account's local days (a day whose midnight a DST spring-forward skips starts at its first existing instant). See [Account-Monitor Endpoints](knowledge/architecture/account-monitor-endpoints.md#x-a-second-report-backed-monitor). The four live reads were ported from the LFX One BFF's four independently-maintained `/api/campaigns/*/monitor` routes (`campaign-metrics.service.ts`, `linkedin-ads.service.ts`, `meta-ads.service.ts`, `reddit-ads.service.ts`), migrated so this drifting business logic lives in one service instead of four copies in the presentation tier. `account_id` is the caller-resolved platform account id (already picked, e.g. via the `accounts` row's picker), and `{projectId}` in the URL resolves the platform client from **the project's OWN connection only, never the LF system-account fallback chain** (round-16/17 review; see the Trust boundary section of [Account-Monitor Endpoints](knowledge/architecture/account-monitor-endpoints.md)) — **except on Google Ads (since #591), Meta and Reddit (since #615)**: there `account_id` is read with the project's own connection when that is configured for it, or when the LF system row is not; otherwise with the LF system credential, which reads only the account it is configured for (a project with no usable connection of its own naming any other account gets 404). LinkedIn, Microsoft and X still refuse the fallback. On Google Ads `account_id` is also **optional**: omitted, it is the customer the project's recorded campaigns were created under, named in the response's `account_id`; no campaigns gives 200 with an empty monitor and an empty `account_id`, and live campaigns under more than one customer, or none recording one, give the same 409 `campaign_account_mismatch` naming either would (soft-deleted ones, used only when there are no live ones, never cause a 409). On LinkedIn and Microsoft that is all it does — every campaign the resolved credential can see in that account is read and evaluated, unfiltered by this project's own campaign rows. On Google Ads, Meta, Reddit and X it also selects which campaigns come back (see the project-scoping paragraph at the top of this row). `days` is a plain integer (7–90; out-of-range values are rejected with 400, not clamped), NOT `MetricsWindow` — that enum cannot express arbitrary values and this window must match the BFF's original explicit-range behavior (every provider's range is today-(days-1) through today, inclusive of today — Reddit's report range ends at today's 23:00 hour rather than the BFF's midnight, which dropped today). `account_id`'s shape is enforced per provider at the design layer with a Goa `Pattern` — `^[0-9]+$` for Google Ads and LinkedIn, `^act_[0-9]+$` for Meta, `^[A-Za-z0-9_]+$` for Reddit — so a malformed id is rejected with a clean 400 at the HTTP boundary before the handler ever runs, same as everywhere else this repo validates ids this way. Every provider's dispatcher also re-validates the same shape itself (`googleads.ValidateCustomerID`, `linkedin.ValidateAccountID`, `meta.ValidateAccountID`, `reddit.ValidateAccountID`), mapped to the same 400 via `domain.ErrAccountIDMalformed` — pure defense-in-depth for a non-HTTP caller that bypasses Goa entirely (see [Account-Monitor Endpoints](knowledge/architecture/account-monitor-endpoints.md)); for an ordinary HTTP request it is Goa's `Pattern` that answers first. `internal/apivalidation/monitor_account_id_drift_test.go` guards the two independent copies of each shape against drifting apart. Returns each campaign's raw metrics plus a computed pacing label (`normal`/`underspending`/`constrained`/`overspending`) and a sorted list of prioritized action items (`HIGH`/`MED`/`LOW`), plus account-level totals. **`currency`** (optional, `^[A-Z]{3}$`, all six endpoints including Microsoft and X) is the ad account's ISO 4217 currency: spend and budget amounts are in it, unconverted; absent when the platform didn't report it, so a renderer formats with a symbol when it is present and without one when it is not. Where it comes from, per platform: **Meta** — the `account_currency` field of the insights read the monitor already makes (no extra call; every row must name the same code, so it is absent when the rows disagree; when the window has no insights rows at all — no delivery yet — the ad account's `?fields=currency` read the budgets are converted in is published instead), and published for every currency whose minor-unit offset the service knows, zero-decimal ones (JPY, KRW, …) included, since budgets are converted with the account currency's own offset (see the Meta budgets note below); absent for a currency outside that map (its budgets are left unconverted) and when the insights rows' code is not the ad account's currency the budgets were converted in; **LinkedIn** — the `currencyCode` on the budgets in the campaign list it already reads: **LinkedIn's monitor spend is in the account's own currency** (Ad Analytics `costInLocalCurrency`, no longer `costInUsd`), the currency its budgets are in, so on any account spend, budgets and pacing are in one currency and `currency` names it; a USD account's numbers are unchanged; when the budgets disagree about the currency `currency` is absent and those campaigns carry `pacing_unknown=true`; **Reddit** — ONE extra `GET /ad_accounts/{id}`, run beside the per-campaign reports on its own 3s budget and never retried on a 429; **X** — the `GET accounts/:account_id` the monitor already makes for the account timezone (cached with it for a minute, so no extra call); **Microsoft** — ONE extra Customer Management `Account/Query` (`GetAccount`), not retried on a 429, whose `CurrencyCode` is a three-letter code from Microsoft's v13 value set, published only when it is a current ISO 4217 code — the value set's withdrawn or non-ISO codes (AZM, BGL, BYB, EEK, LTL, LVL, ROL, RUR, SIT, SKK, VEF, YUN, ZWD) leave it absent, HRK is published; a recognised code is cached on the account's client for 6 hours and an answer with none for 5 minutes (failures are not cached), so it is normally one call per account per 6 hours; **Google Ads** — `customer.currency_code`, selected on the monitor's own campaign GAQL query (no extra call; absent when the rows carry none or disagree; #454). The placeholder-budget (≤ about 1 USD/day; Google, Microsoft, X), high-CPC (> about 5 USD; Google, Microsoft) and paused-with-real-budget (> about 10 USD lifetime or > about 1 USD/day; LinkedIn, #547) action items are sized in this currency through a fixed table of rounded units-per-dollar magnitudes, and fire on no amount in a currency the table does not list or when `currency` is absent (a zero daily budget is still a placeholder on Google and Microsoft); the response then carries one account-wide `LOW` action item, with no `campaign_id`, saying those checks were skipped — on LinkedIn only when a measured, budgeted, paused campaign was there to check, since LinkedIn's currency comes from the budgets and an account with none reports no currency for a reason that skipped nothing. Every new read is identity-checked (`identityjson` over the raw body, and the body must name the requested account), keeps upstream text out of its errors, and is best-effort: a failed, untrusted or malformed answer leaves `currency` absent and never fails the monitor. The Microsoft and X reads run through the same own-connection and bound-account checks as the rest of their monitor, after the report steps and capped at 3s of their own, and are recorded as the upstream operation `read_account_currency`; a failure or timeout there is logged as a warning. **The four rule engines were unified after the port** (see [Account-Monitor Endpoints](knowledge/architecture/account-monitor-endpoints.md)). What they genuinely share now has exactly one implementation in `internal/service/rules/monitor_shared.go` — the 50/90/100 pacing ladder (`pacingLabelFor`, placing on `StandardLadder` in `ladder.go` — the same ladder and `PacingLadder.Label` the brief view uses, per product decision D2), the `HIGH`/`MED`/`LOW` ordering (`priorityRank`) and the budget-less row (`unknownPacingRow`) — so a change to any of the three lands on all four platforms at once. The quirks each engine carried over verbatim from its BFF source were fixed rather than preserved: LinkedIn's `MED`-vs-`MEDIUM` sort-key mismatch (`linuxfoundation/lfx-self-serve#3018`), Google's and Reddit's local pacing literals (`#3019`), Reddit's hardcoded `conversions: 0` (`#3020`), Reddit's `<40` underspend threshold labelled `<50` (`#3021`), Reddit's independently-fetched account totals (`#3022`), Google's `zz`-prefix filter dropping any campaign whose name merely began with those letters, a budget-less campaign reported as underspending, and LinkedIn's low-CTR rule excluding a 0% CTR — the worst case of the very condition it detects. What stays per-platform stays because a reason is written on the constant: Meta's low-CTR pair is 0.5%/500 impressions against 0.3%/1000 on the other three, and the clicks-without-conversions floors are 20/50/100 because the click volumes they sit on differ. **Meta budgets are read where the campaign keeps them, in the account currency** (LFXV2-2665): a campaign with its own `daily_budget`/`lifetime_budget` (Campaign Budget Optimization) is paced on that; one with neither — every campaign this service creates, whose budget is on the ad set — is paced on the sum of its ad sets' budgets, read in ONE account-level `/adsets` call (at most 20 pages of 500; past that, or on a body that is not valid JSON or fails the identity check, those campaigns read `pacing_unknown`, never a partial sum, and the metrics are still returned). Every one of those ad sets must be `ACTIVE`: an ABO campaign with ANY ad set in another `effective_status` (paused, campaign-paused, archived, in review, …) is `pacing_unknown`, because its Insights spend still includes what that ad set spent in the window before it stopped and when it stopped is not on the read. Ad sets mixing daily and lifetime budgets, an active ad set with no budget or an explicit-null one, and a currency outside the supported map are all `pacing_unknown`. The same read supplies the flight, which `CreateCampaign` also writes on the ad set: the ad sets' shared `start_time`/`end_time` window becomes the campaign's `start_date`/`end_date` and the budget is paced on it. Daily and lifetime ABO budgets alike need that one shared, readable window — a timestamp that is not a whole Graph (`2006-01-02T15:04:05-0700`) or RFC 3339 timestamp is unreadable — and ad sets with differing or unreadable windows leave the campaign `pacing_unknown`, daily or lifetime. **A budget edited inside the spend window is `pacing_unknown`**: pacing applies today's budget to every day of the window, and Meta's reads carry no budget history, so a campaign-level budget whose campaign `updated_time`, or an ad-set budget any of whose ACTIVE ad sets' `updated_time`, falls on or after the day before the window's first day (one day of margin for the account timezone) — or is absent, null or malformed — leaves that campaign `pacing_unknown`, UNLESS that object was created inside the window and never edited: both reads also take `created_time`, and an `updated_time` within 60 seconds of a readable `created_time` (Meta stamps both at creation) is not an edit, so a campaign created this week is paced. An absent or unreadable `created_time` keeps the conservative verdict. The CAMPAIGN's own guard also covers the ad-set fallback: a campaign edited in the window (e.g. paused and resumed in Ads Manager, which leaves its ad sets' `updated_time` and ACTIVE status untouched) gets no ad-set budget and is `pacing_unknown`. `updated_time` moves on any edit, so this is conservative. An explicit `null` campaign-level budget (or a non-string one) is unreadable: the row is `fetch_failed`, never sent to the ad-set fallback. A campaign reporting both a daily and a lifetime budget (documented as mutually exclusive) is `pacing_unknown`. Meta's action-item text prints money as "N.NN in account currency", never `$`. A Meta lifetime budget is paced over the requested window: the budget spread evenly over the flight (end date inclusive) times the window's days the flight ran on, against the window's spend; a window the flight does not overlap is `pacing_unknown`, and so is an open-ended lifetime flight (no end date). A Meta daily budget is expected only on the window's days the flight ran on (start and end inclusive), not on every requested day. Both are computed over the exact `since`/`until` the Insights read sent. Minor units are converted with the account currency's own offset (one `?fields=currency` read per request), so a JPY or KRW budget is no longer read 100x too small. A row some part of whose upstream data could not be trusted carries `FetchFailed=true` — which part is not conveyed, and it is not always the metrics: a campaign metrics read that failed, or whose returned metrics could not be parsed, leaves that read's delivery metrics (spend, impressions, clicks, ctr) at zero, or partial where the Google Ads client sums repeated rows for a campaign and one fails, while fields sourced from a different call — a budget read from the campaign list, as Reddit's monitor does — may still be real, while a budget or flight that was present but unparseable (on any platform reporting one, not only Google Ads), or a spend that could not be parsed while impressions and clicks are real (LinkedIn), leaves genuinely-read figures beside the untrusted one; it is still returned but excluded from pacing/action-item evaluation, since running an untrusted field through the rule engine would fabricate a finding against data never actually read reliably — but `pacing_label` on that row is NOT cleared: it keeps the `"normal"` placeholder (a required enum with no "unknown" member) alongside `pacing_unknown=true`, mirroring `pacing_pct`'s own "meaningless when pacing_unknown is true" convention; a consumer must gate on `pacing_unknown`/`fetch_failed`, not trust `pacing_label` at face value. Status mapping follows the shared discovery-error classifier (`classifyDiscoveryError`): 400 when the platform has no metrics-read capability, the stored connection is unusable, `account_id` fails shape validation (`domain.ErrAccountIDMalformed` — every provider's dispatcher validates the shape itself before resolving a credential, and for an ordinary HTTP caller a malformed id is additionally refused earlier still, at the Goa layer, before this classifier or even the dispatcher ever runs), or `account_id` is well-formed but names an account the project's own resolved connection does not manage (`domain.ErrAccountNotManagedByConnection`, answerable by the Reddit, LinkedIn, Meta, Microsoft and X reads, since a connection is bound to exactly one ad account — Reddit checked it first and Google Ads is the remaining deliberate gap, being one shared customer id across every foundation — project scoping bounds what naming another customer can return; the check is live on LinkedIn, which runs an account per foundation, defensive on Meta, Reddit and X, which share one account, and unasserted on Microsoft, whose tenancy is not yet recorded (see [architecture.md § Account Tenancy](architecture.md#account-tenancy)) — checked ahead of the "stored connection is unusable" case above, since the stored credential is fine here and only the requested account is wrong, round-18 review; on Meta, Reddit and X the guard needs the stored connection, so it runs only after project scoping — a wrong `account_id` there gets 200 empty when the project has no campaigns recorded on the platform and 409 when its recorded campaigns belong to another account), 404 when the project has no connection of its own (the LF system-account fallback is refused outright on this endpoint, round-16/17 review, except on Google Ads, Meta and Reddit as described above; on the four project-scoped platforms only once the project has campaigns recorded there), 409 on Google Ads, Meta, Reddit and X when the project's recorded campaigns do not all belong to `account_id` (see above), 500 for undecryptable credentials or a service-side defect, 503 when the per-campaign metrics read itself fails. `totals` is the sum of the `campaigns` array in the same response, on every platform, computed after the rule engine runs — so the aggregate and the list can never describe different populations, and there is no separate account-totals read left to fail (`#3022`). The `derived_from_rows` response field went with it: it existed to distinguish Reddit's platform-native figure from a row sum standing in for one that failed, and a required field that can now only ever report `false` implies a distinction the response no longer makes. `totals.unmeasured_campaigns` (required, integer ≥ 0, #218) is how many of the `campaign_count` campaigns have `fetch_failed=true`: the sums include those rows at what they carry — zero, or partial delivery, for a row whose metrics could not be fully read — so a non-zero value says the totals may UNDERSTATE the returned campaigns by up to that many campaigns' delivery. It is an upper bound rather than an exact count of rows missing from the sum, because `fetch_failed` also marks a row whose budget or flight alone was unreadable while its metrics were summed; `pacing_unknown=true` alone does not count a row; on Microsoft and X every row counts before the first report finishes. Why a row failed is not in the response: each non-Google platform client classifies it into a closed set (`auth`, `throttle`, `upstream_5xx`, `decode`, `no_report`, `other`; Google's rows arrive unclassified and count as `other`), and the service logs ONE warning per request with the per-class counts, project id and platform — no account id, no upstream text, and none when every failed row is only `no_report` — and adds the counts to `campaign_monitor_unmeasured_rows_total{platform,class}` (#220). **`scope=account` (#672, off by default):** on all six monitors (Microsoft since #751) it returns every campaign enabled now on the account, whether or not it served in the window, whoever created it, and no paused one (#751: `ENABLED` on Google Ads, which also leaves out a campaign whose `serving_status` is `ENDED`; `ACTIVE` on LinkedIn, Meta, Reddit and X; `Active` on Microsoft), each row carrying `recorded_project_id` (absent when no project records it). On Microsoft, omitting `scope` still lists every live campaign on the account. It is 400 while `ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED` is not `true` or `scope` has another value, and otherwise admitted for any `campaign_manager` of the project (#748; it also required `global_marketing_ops` before that, at the gateway and in the service). **LinkedIn ad review (#874):** where `LINKEDIN_ADS_MONITOR_CREATIVES_ENABLED` is `"true"`, the same creatives finder call that gives `creative_count` also gives each creative's `review` (status, rejection reasons), `isServing`, `servingHoldReasons` and `intendedStatus` (Creatives API, LinkedIn-Version 202611), and each ACTIVE campaign row with at least one creative carries `creative_review`: a stable `serving_state` (`serving`, `all_rejected`, `ads_held`, `ads_paused`, `campaign_hold`, `unknown`), counts per creative state, and up to 20 not-serving creatives with stable fields beside LinkedIn's raw values. An ACTIVE campaign with every ad rejected or held raises a HIGH action item (MED when every ad is only in review), one with no ad serving and some paused a MED one (naming any rejected, held or in-review ads too), and any other with rejected ads a MED one naming the reasons; the not-serving items replace Underspending. No extra call; absent when not read. **Reddit ad review (#858):** where `REDDIT_MONITOR_AD_REVIEW_ENABLED` is `"true"`, the Reddit read also lists the account's ads Reddit's review rejected or still holds (`GET /ad_accounts/{id}/ads?effective_status=REJECTED,PENDING_APPROVAL`, every page) and each campaign row carries `ads_rejected`, `ads_pending_review` (a campaign with none is a measured `0`) and `ad_rejection_reasons` (Reddit's `rejection_reason` values, sorted, at most 10, `OTHER` for one that is not an enum token); an ACTIVE campaign with rejected ads raises a HIGH action item naming them (beside the zero-delivery item when that fires too: the read counts rejected ads, not all of them). The read is best-effort and bounded: it gets at most 5s of the call's 20s and is skipped when less than 13s is left, so the account-wide totals and currency reads after it keep their time; a page with a repeated JSON key or a missing, null or non-array `data` fails it. When it fails, is skipped, or the flag is off, the three fields are absent and the rest of the read is unchanged. |
| GET | `/projects/{projectId}/connection-hubspot/account-monitor?days=` | `campaign_manager` | JSON | **HubSpot email account monitor** (`monitor-hubspot-account`, LFXV2-2665) — the seventh monitor, and the only one with no `account_id`: a HubSpot portal is shared across projects, so the monitor is **PROJECT-scoped** (as the Google Ads, Meta, Reddit and X ad monitors are) and the scope is the marketing emails THIS SERVICE recorded for the project (each campaign row's email plus its recorded A/B variant; only the 50 most recently recorded campaigns are checked, and `emails_truncated: true` whenever there are more — any unchecked email, even one recorded long ago, could have been sent inside the window as a late draft; campaigns deleted in this service are INCLUDED and marked `deleted: true`, because a local delete neither stops nor deletes the HubSpot email). `days` 7–90 (400 outside), today inclusive, UTC; it selects emails by SEND date, and each email's counters are its totals as of when that email was read, no later than `metrics_as_of` (when the LAST HubSpot response of the read arrived — an upper bound), with `metrics_window_start`/`_end` stating the send-date span. Upstream: one token-info call (the token's portal) then `GET /marketing/v3/emails/statistics/list` per email id, never portal-wide, at most two in flight; a read is at most 101 logical calls (100 emails + token-info), each retried at most 3 times on a 429, so at most 404 HTTP attempts; HubSpot's rate limits are per app and shared with every caller of the token, so a throttled portal (a 429 that outlasts the client's retries) answers **503** with no partial result. Rows carry `sent`, `delivered`, `opens`, `clicks`, `bounces`, `unsubscribes`, `spam_reports` and fraction rates (open/click/unsubscribe/spam over delivered, bounce over sent) that are ABSENT on a zero denominator; `totals` sums the rows and computes rates from the sums. **No cost fields** — HubSpot bills nothing per send. `emails_checked` = rows + `emails_not_sent_in_window` (HubSpot reported no send inside the span — never zeros); `emails_unattributable` counts recorded emails not read because the row records no creating portal, another portal than the token reaches, or a malformed id. `action_items` use the shared `AccountMonitorActionItem` with `campaign_id` = this service's campaign UUID (as on the rows) and an `email_id` (HubSpot email id, absent on the ad monitors) to join each finding to its row with heuristic thresholds: sent but 0 delivered HIGH; bounce >5% HIGH / >2% MED; spam ≥0.3% with ≥5 reports HIGH / >0.1% with ≥3 reports MED; unsubscribe >1% MED; open <15% MED; click <1% LOW (volume floor 100). Connection resolved like the per-campaign metrics read — the project's own, else the LF system one (404 with neither) — with every email checked against its creating portal; an unusable connection is 400 when it is the project's own and 500 when it is the LF system fallback's (an operator-owned row the caller cannot edit), a decryption failure 500; a project with no recorded HubSpot email gets 200 empty **without HubSpot being called**. Any upstream failure — transport, 5xx, 429 after retries, malformed, null counter, or bytes `identityjson` refuses — is **503 with no partial result** and no upstream text; a **401/403** on token-info or statistics (revoked token, missing scope) is a connection that cannot be used as configured: **400** for the project's own token, **500** when it is the LF system fallback's, also with no partial result. See [Account-Monitor Endpoints](knowledge/architecture/account-monitor-endpoints.md#hubspot-a-project-scoped-email-monitor). |
| GET | `/projects/{projectId}/connection-hubspot/emails` | `campaign_manager` | JSON | Search the marketing emails reachable through the stored HubSpot connection, most-recently-updated first, so a caller can choose which one an email campaign will CLONE. Optional `q` matches name OR subject case-insensitively; **omitting it lists rather than fails**, which is the useful first screen for a picker nobody has typed into yet. Live read against HubSpot; never persisted. **This is a TEMPLATE picker, not an account picker** — and that is the one way it departs from the two rows above. A HubSpot connection is already scoped to the portal its private-app token authenticates against (`Client.AuthenticatedPortalID`), so there is no account to choose; what has no default is `hubspotConfig.SourceEmailID`, which campaign create REQUIRES, so without this endpoint the email channel cannot be driven from the UI at all. **Status mapping is the same code** — `classifyDiscoveryError`, lifted out of `listAccounts` unchanged, so 400/404/500/503 cannot drift between account discovery and this; only the operation noun differs ("email search could not be completed", not "account discovery"), and the 400's remedy names `private_app_token`, the PUBLISHED wire field of the set-credential payload — not `privateAppToken`, the Go/JSON shape the blob is persisted under, which no caller can send. One arm is NOT shared: a dispatcher with no `EmailSearcher` yields `ErrEmailSearchUnsupported` → 400, a separate sentinel from `ErrAccountsUnsupported` because the two capabilities are independent — HubSpot searches emails and has no ad accounts to enumerate, while the ad platforms are the reverse (they implement `AccountLister` and search no emails; Reddit implements neither, having no `ListAdAccounts` in its client). **Draft emails are RETURNED**, with `state` on each row, for the same reason Meta returns disabled accounts: hiding the row the user is looking for answers "your portal has no such email" about an email sitting right there. **Archived emails are a different case and are simply absent** — HubSpot models archival as a separate `archived` flag rather than a lifecycle state, and the search does not request archived rows, so no `state` value can describe them. `state` is REQUESTED via `includedProperties`; the list endpoint does not return it by default, so a consumer promised a lifecycle state would otherwise have received an empty string from every row. The caller sees the state and decides. An empty result marshals as `[]`, never `null`, and a searcher returning `(nil, nil)` is rejected as a contract violation rather than reported as an empty portal. **A FILTERED search is a PAGINATED WALK** — the client follows `paging.next.after` so a match beyond the first page is not missed, up to `maxListPages` (200) sequential upstream requests, and the whole walk shares one 40s deadline (`emailSearchCallTimeout`; the old shared 20s ceiling failed real filtered walks, which take 15-16s on the LF portal). It is deliberately NOT truncated: a short list would answer "no such email" about an email on a later page, and the caller cannot tell a missing template from an absent one, so a 503 (recoverable) is preferred. **An UNFILTERED listing — an omitted or blank `q` — is BOUNDED to at most 500 rows.** An empty query matches every row, which makes the picker's default screen the walk's worst case, so it stops once it has collected the cap. Those 500 are taken in SERVER order (`sort=-updatedAt` is requested as a hint) and then sorted client-side, so the response is correctly ordered within itself but is NOT a guarantee of the newest 500 in the portal — under a bound the two cannot both hold. There are no pagination fields on this endpoint: a caller that needs an older template must SEARCH for it rather than page to it. **`match` (repeatable, at most 8 phrases of at most 120 characters)** is the template picker's brand-and-event scope: an email is returned when ANY phrase appears in its name or subject as WHOLE WORDS, case- and punctuation-insensitively (`KubeCon+CloudNativeCon` matches `kubecon`; `KubeConference` does not). One walk serves every phrase, with the same scan bound and the same 503 when the bound is reached with nothing matched. `match` and `q` are mutually exclusive (`400`), and a phrase set that normalises to nothing — punctuation only — is a `400` rather than the unfiltered listing it would otherwise become. |
| POST | `/projects/{projectId}/connection-hubspot/images` | `campaign_manager` | JSON | Re-host one image in the HubSpot file manager of the connection this project resolves and return the public URL it is served from (`201`, `HubspotImage`: `url`, `content_type`, `byte_size`, `width`, `height`). It exists so a user can supply the **hero image of a survey or report email as a file**: the returned `url` is what the staging request then carries as `hubspotConfig.heroImageUrl`, and the staged draft renders it at the top of the email. The body is `{content_type, bytes}` with `content_type` one of `image/png`, `image/jpeg`, `image/gif` and `bytes` the image **base64-encoded** (JSON, not multipart, for the reason `upload-creative-asset` gives); the DECODED image is at most **2 MiB**, which keeps the encoded body inside the 4 MiB cap every non-upload route is held to. **The bytes are checked, not trusted**: the header is decoded and a `400` answers an image that is empty, over the limit, not a decodable PNG/JPEG/GIF, a different one of those than declared, or outside 1 to 8192 pixels a side; nothing reaches HubSpot in any of those cases. **The file is PUBLIC** (HubSpot serves it to anyone with the address) and is stored in `/email-staging` under `email-hero-<12 hex of the content hash>.<ext>`, never a caller-chosen name. **Safe to retry**: the same bytes always land on the same file and URL, so an unconfirmed outcome is a retryable `503`, unlike the campaign create above. Failures: `400` (image refused, or HubSpot refused the upload; a permission refusal names the missing **files write scope** and is the project's own token to fix), `404` (no HubSpot connection), `500` (the shared LF token was refused on permissions, or the stored credential could not be decrypted), `503` (never reached HubSpot, or unconfirmed). |

> **Create requires a canonical slug `projectId`.** The connection is stored keyed by `project_id`, which is the EXACT-MATCH key for the dispatch lookup, and brief/campaign create already require a canonical slug — so a UUID-keyed connection could never be joined to a dispatched campaign. `POST` (create) therefore rejects a UUID `projectId` with `400` (Pattern `^[a-z0-9]+(-[a-z0-9]+)*$`, MaxLength 35). The generated HTTP request decoder validates the pattern/length for these create routes, and the service applies the same guard for direct/non-HTTP callers (belt-and-suspenders). `GET`/`PUT`/`DELETE`/`test`/`set-credential` stay permissive (UUID-or-slug) to keep historical UUID-keyed rows reachable.
>
> **LinkedIn refresh credentials are ALL-OR-NONE.** `POST .../connection-linkedin-ads` and `POST .../connection-linkedin-ads/set-credential` accept three OPTIONAL refresh fields alongside the required `access_token` — `refresh_token`, `client_id` and `client_secret` — and reject a PARTIAL set with **400**. Supply all three, or none for a bearer-only connection. They are optional because LinkedIn issues refresh tokens only to approved Marketing Developer Platform partners, so a bearer-only connection is the common case and keeps working exactly as before. The rule is enforced in the service layer rather than by Goa's `Required`, which cannot express a conditional group — so it is a runtime rejection with no OpenAPI counterpart. Without it a connection storing, say, a `refresh_token` and `client_id` but no `client_secret` would save cleanly, silently fail `CanRefresh()`, and degrade to bearer-only — reappearing ~60 days later as the expired-token outage the refresh support exists to prevent.
>
> **The reserved `system:linuxfoundation` scope is not addressable.** It holds the LF-owned credentials a project falls back to when it has connected no account of its own, and every one of the **seven** endpoints taking a caller-supplied `projectId` refuses it: `POST` with `400` (the colon cannot satisfy the slug pattern above), and `GET`/`PUT`/`DELETE`/`test`/`set-credential`/`accounts` with `404`. `404` rather than `403` — the reserved scope is not a project this API exposes, and answering "forbidden" would confirm to an unauthorized caller that something is there. Account discovery is the seventh and the only one that does not reach storage through a shared helper, so it needs its own guard: left open, `GET /projects/system:linuxfoundation/connection-google-ads/accounts` would decrypt the LF credential and enumerate the Linux Foundation's own ad accounts. A project that has no connection of its own still sees the system account's accounts through *its own* `projectId`, deliberately — it is shown the accounts its campaigns would actually run on. Dispatch reaches the reserved scope internally; nothing reaches it over HTTP.
>
> **Installing the system account is out-of-band, by construction.** Because no request can address the reserved scope, the credentials are installed with the service binary's `bootstrap-system-account` subcommand, which speaks to the repository and encryptor directly: `DATABASE_URL=… CREDENTIAL_ENCRYPTION_KEY=… campaign-service bootstrap-system-account -provider google-ads [-account-id …] [-config login_customer_id=…] < creds.json`. Keys use the documented snake_case form, and `-provider` accepts EVERY valid provider — the six paid-ads platforms and HubSpot. HubSpot was once refused here, while the reserved-scope fallback was classification-gated to paid ads: a HubSpot system row installed cleanly, reported success, and was then reachable by nothing. The fallback now serves the email channel, so the row this installs is the credential every foundation's HubSpot operations resolve. `-config` accepts only the keys the SELECTED provider stores (`login_customer_id` for Google Ads, `org_id` for LinkedIn, `page_id`/`app_id` for Meta, `funding_instrument_id`/`as_user_id` for X, `customer_id` for Microsoft, `portal_id`/`sender_email`/`sender_name`/`brand_kit` for HubSpot, none for Reddit — `model.Provider.ConfigKeys`). Anything else is refused rather than accepted: storage has one column per key, so an unrecognised one has nowhere to go, and the earlier behaviour dropped it while still exiting 0 — telling the operator a setting was installed that nothing held. It is idempotent (a second run rotates the credential rather than violating the singleton index), reads the credential from stdin rather than a flag, requires the `-config` keys an adapter refuses to create without (LinkedIn `org_id`, Meta `page_id`, X `funding_instrument_id`), and `-account-id` may be omitted **for Google Ads, Meta, X (as of LFXV2-3319) and Microsoft (as of issue #181)**, leaving the row credentials-only, and **for HubSpot**, which is a different exemption with a different reason: the four ad providers have account DISCOVERY to finish the row later, while an email connection has no ad account to select at all — `requireAccountID` exempts it by asking `!IsPaidAds()`, and nothing in the HubSpot adapter reads `AccountID`. The remaining two ad providers require it, and the reason is worth stating precisely, because **discovery capability and credentials-first bootstrap are not the same thing** and conflating them hides which half is actually missing. Two halves are needed: an endpoint that can enumerate the accounts a credential reaches, AND a failure on the path that needs the id which NAMES the missing choice, so an operator is told to go and use that endpoint. The two still require it, but for DIFFERENT reasons, and the difference is what tells you how far each is from eligibility. **This whole framework is about PAID-ADS providers, and HubSpot sits outside it entirely.** The two halves answer "can this row be finished later?", which presumes there is an account to choose. An email connection has none: nothing in the HubSpot adapter reads `AccountID`, `hubspot.AccountConfig` carries only an optional `PortalID`, and the adapter is documented above as the one that never answers `reason=account_not_selected`. So `requireAccountID` exempts it by asking `!IsPaidAds()` rather than by adding it to `accountDiscoveryProviders` — it is not a provider whose row can be finished later, it is a provider with nothing to finish. Read every clause below as applying to the six paid-ads providers; where HubSpot is named alongside them (installable, clearable), it is for this reason and not because it acquired the two halves. **Reddit now has BOTH halves** as of LFXV2-2665, which added `reddit.ListAdAccounts` and `RedditDispatcher.ListAccounts` (`GET /projects/{projectId}/connection-reddit-ads/accounts`, `list-reddit-ads-accounts`); the second half it already had, because `resolveRedditClientWithCredsCache`, which `Dispatch` calls, tags an empty account id with `ErrConnectionNotUsable` and `ErrAccountNotSelected`. It is eligible and deliberately NOT in `accountDiscoveryProviders`, so `-account-id` is still required for it: Reddit's public connection config still `Required`s `account_id` (`design/connection.go`), so admitting it to the CLI alone would make it credentials-first for bootstrap and not over HTTP — the half-flow X's admission avoided by relaxing both gates together. **X now has BOTH halves** as of LFXV2-3319, which added `twitter.ListAdAccounts` and `TwitterDispatcher.ListAccounts`; the second half it already had, because `validateTwitterConnection` tags an empty account id with `ErrAccountNotSelected` and `Dispatch` calls that validator itself rather than validating inline — the Microsoft shape, not the LinkedIn one. X's toggle and metrics paths share the same validator and answer synchronously, so the naming is not log-only there. It JOINED `accountDiscoveryProviders` in LFXV2-3319, in the same change that dropped its `Required("account_id")` — the two gates were relaxed together deliberately, because relaxing one alone leaves a provider credentials-first for the CLI and not over HTTP, or the reverse. `funding_instrument_id` is unaffected and still required at both gates: it has no discovery endpoint, so an account-less X row is finishable from inside this API but a funding-instrument-less one is not. **Microsoft has BOTH halves** as of LFXV2-3064, which added its discovery endpoint; `MicrosoftDispatcher.Dispatch` resolves through `validateMicrosoftConnection`, which tags a missing account with `domain.ErrAccountNotSelected`. It JOINED `accountDiscoveryProviders` in issue #181 — a change to what the bootstrap CLI accepts, kept out of the endpoint ticket for that reason — in the same change that dropped `Required("account_id")` from `MicrosoftAdsConnectionConfig`, both gates together as X's were. `customer_id` is not a second deferred choice: it was already optional at both gates, discovery walks every customer the credential reaches without it, and the client omits the `CustomerId` header when it is empty; an operator who uses one passes `-config customer_id=…` on either run, and a later `-account-id` rotation keeps it. **LinkedIn gained only the FIRST half** in the same ticket, and this document previously claimed otherwise by naming `resolveLinkedInCredentials` — a function that does tag `ErrAccountNotSelected`, but which the CREATE path never reaches. `LinkedInDispatcher.Dispatch` resolves the connection inline and answers a missing account id with a bare `notCreated`, so adding LinkedIn to `accountDiscoveryProviders` today would still produce an unclassified create failure that never names the missing choice. Routing `Dispatch` through the shared resolver — preserving its `notCreated` semantics — is the remaining work, and it is what earns LinkedIn the second half. Stating which half is missing matters because the halves are earned separately. Meta is the one provider where the halves ever came apart: it gained enumeration in LFXV2-3062 (the row above) and was still refused here, because its `Dispatch` answered an empty account id with a generic error. LFXV2-3061 supplied the second half — `requireMetaAccountID` tags it `ErrAccountNotSelected` + `ErrConnectionNotUsable`, which `unusableConnectionReason` reports as `account_not_selected`, so the dispatch-failure log line names the missing choice from a fixed vocabulary instead of carrying an unclassified error. State that precisely: create is queued work, and since issue #208 `dispatchPlatform` reports a dispatcher error in the job result only by classification (`DispatchFailureMessage`), so the reason token reaches both the log line and the polled result's `(reason: …)` suffix — for Google Ads too — and the error's own text reaches neither. LFXV2-3061 also dropped `Required("account_id")` from `MetaAdsConnectionConfig` to match. Meta is in `accountDiscoveryProviders` as of that ticket. Both halves, not either alone, are the bar for adding the next provider. The account-discovery endpoint above then LISTS the accounts those credentials can reach, but it is a GET and assigns nothing: selecting one means re-running `bootstrap-system-account` with `-account-id`, which rotates onto the same row. On that rotation an omitted flag means KEEP, not clear — restating the whole row should not be required — so removals are said explicitly: `-clear-account-id` returns a Google Ads, Meta, X, Microsoft or HubSpot row to credentials-only — the first four because discovery can re-select an account, HubSpot because it never needed one — and `-config login_customer_id=` (empty value) drops a config column. Both are refused where the state they would produce is one the installer already refuses to create: clearing LinkedIn's `org_id` or its account id fails exactly as omitting them at install time does, and a clear issued before the row exists is refused rather than dropped. Finally, an UNRECOGNISED first argument now exits 2 instead of falling through to server startup — `campaign-service bootstrap-system-acount …` used to parse cleanly and bring up an idle HTTP server, leaving the Job green with nothing installed.
>
> Because the connection is a singleton, `GET /projects/{projectId}/connection-google-ads` *is* the read — there is no collection listing and no Query Service index for connections. There is no present use case for a cross-project inventory of connections (the UI reads a project's connection directly), so the connection tables are intentionally not indexed; if such an inventory is ever needed, indexing can be added then.
>
> **Meta ad review on the account monitor (#919, Meta brief E4).** This extends the `connection-{provider}/account-monitor` row above for `meta-ads`: every Meta row carries `effective_status` (the campaign's, read on the campaign list the monitor already makes: ACTIVE, PAUSED, DELETED, ARCHIVED, IN_PROCESS, WITH_ISSUES); `status` stays the configured one. Where `META_MONITOR_AD_REVIEW_ENABLED` is `"true"`, the Meta read also lists the account's ads Meta has disapproved, still reviews or reports with issues (`GET /act_{id}/ads?fields=id,campaign_id,account_id,effective_status,ad_review_feedback,issues_info&effective_status=["DISAPPROVED","PENDING_REVIEW","WITH_ISSUES"]&limit=500`, at most 20 pages, all or nothing, at most 5 s and skipped when less than 8 s of the call's deadline is left) and each campaign row carries `ads_rejected` (DISAPPROVED), `ads_pending_review`, `ads_with_issues` (a campaign with none is a measured `0`), `ad_rejection_reasons` (the disapproved ads' review reason keys, sorted, at most 10) and `ad_issue_summaries` (their `issues_info` summaries, sorted, at most 10). An ACTIVE campaign raises a HIGH item for disapproved ads, a MED one for ads in review, and a MED one for ads with issues or, when no ad with issues was counted, a campaign `effective_status` of WITH_ISSUES; none replaces the zero-delivery item. A read that fails or is skipped leaves the fields absent and never fails the monitor.

---

## Platform Account Attributes

Per-provider account identifiers, config fields, and encrypted credential shapes are defined once in [channel-connections-schema.md](channel-connections-schema.md#per-provider-tables) and are not duplicated here.

---

## Campaign Platforms

Status refers to the **existing TypeScript BFF** (the migration source — see [build-summary.md](build-summary.md)); no provider code exists in this repo yet. All "Implemented" providers are migration targets for this service.

| Platform | Key | Status (current TS BFF) | Auth Type |
|----------|-----|-------------------------|-----------|
| Google Ads | `google-ads` | Implemented | OAuth 2.0 |
| LinkedIn Ads | `linkedin-ads` | Implemented | OAuth 2.0 |
| Meta Ads | `meta-ads` | Implemented | Bearer token |
| Reddit Ads | `reddit-ads` | Implemented | OAuth 2.0 |
| X/Twitter Ads | `twitter-ads` | Implemented | OAuth 1.0a (HMAC-SHA1) |
| Microsoft Ads | `microsoft-ads` | Not yet implemented | — |

---

## Campaign Types

### Program Types

| Type | Description |
|------|-------------|
| `events` | Conference/summit campaigns (e.g., KubeCon, All Systems Go) |
| `education` | Training/certification campaigns (e.g., CKA, LFCS) |
| `membership` | Membership recruitment and renewal campaigns |

The program type determines the AI brief generation strategy (copy tone, targeting approach, keywords, UTM structure) and feeds into the campaign naming convention.

### Google Ads Campaign Types

| Type | Description |
|------|-------------|
| `search` | Search (RSA, responsive search ads) |
| `demand-gen` | Demand Gen (YouTube, Discover, Gmail) |
| `performance-max` | Performance Max (every Google inventory from one asset group) |
| `video` | Video / YouTube — **adoption and reporting only; CREATE IS REFUSED**, because the Google Ads API cannot create or mutate Video campaigns ([Google's Video overview](https://developers.google.com/google-ads/api/docs/video/overview)) |
| `display` | Display network (responsive display ad, no channel sub-type) |

### Campaign Goals

| Goal | Description |
|------|-------------|
| `event-registration` | Drive registrations for conferences and summits |
| `training-certification` | Drive enrollment for training courses and certification exams |
| `membership-growth` | Drive new membership sign-ups and renewals |

---

## Character Limits (Per Platform)

### Google Search (RSA)

| Element | Max Chars | Max Count |
|---------|-----------|-----------|
| Headline | 30 | 15 |
| Description | 90 | 4 |

### Google Display (Demand Gen)

| Element | Max Chars | Max Count |
|---------|-----------|-----------|
| Headline | 40 | 5 |
| Long headline (video ad) | 90 | 5 |
| Description | 90 | 5 |
| Business name | 25 | 1 |

The video ad's 40-character headline was confirmed by a validateOnly probe (2026-11-03); the
image ad (`demandGenCreative`) is capped at 30 by this service, its own limit not probed.

### LinkedIn Sponsored Content

| Element | Max Chars |
|---------|-----------|
| Intro text | 600 |
| Headline | 200 |

### Meta Ads

| Element | Max Chars |
|---------|-----------|
| Primary text | 125 |
| Headline | 40 |
| Description | 30 |

### Reddit Promoted Posts

| Element | Max Chars |
|---------|-----------|
| Headline (post title) | 300 |
| Body (optional) | 500 |

### X/Twitter Promoted Tweets

| Element | Max Chars |
|---------|-----------|
| Tweet text | 280 |

---

## Campaign Naming Convention

Format: `Program | Base Name | Region | Objective | Targeting | Ad Format | Project | Funnel | Date`

Example: `Events | KubeCon NA 2025 | EMEA | Conversions | Intent | Search | cncf | MoFU | 2025-06-01`

The **`Project`** segment must be the project's **canonical LFX slug** (the same value used as `{projectId}`/slug elsewhere in LFX — e.g. `cncf`, `opensearch`, `tlf`), **not** a display name or an ad-hoc abbreviation. This is what the data pipeline joins on to attribute a campaign to the correct foundation, so it must match the LFX project source-of-truth exactly and deterministically.

> **Slug correctness caveat.** The correct slug is not always obvious from the display name — notably the Linux Foundation itself is `tlf`, *not* `LF` or `the-linux-foundation`. Campaigns are named by humans today, so historical/in-flight campaigns may carry an incorrect segment. Two mitigations: (1) when this service creates a campaign it should stamp the `Project` segment from the authenticated `{projectId}` rather than trusting free-text input, and (2) existing campaigns should be audited for slug drift before the naming segment is used as a hard join key. Until (2) is done, treat the segment as best-effort for legacy data.

### LinkedIn group and campaign names per edition (#721)

A LinkedIn create finds or creates its campaign group by name, then finds or creates the campaign by
its full name inside that group; the names are the retry key. Since #721 both are tied to the brief,
so one edition of an event never reuses another edition's group or campaign:

- The group is `Events | <event> | <project> | <brief id>`, where `<brief id>` is the brief's first 12
  hex characters (the short id #697 gave Google's names). Each brief, one per edition, has its own
  group, and the campaign lookup is scoped to the group.
- When the event name names no year, the edition year is appended to the event in both names
  (`Events | KubeCon Europe 2027 | EMEA | Traffic | Prospecting | Static | cncf | MoFU`). The year is
  the year segment of the brief's `event_slug`, else the first year in `event_details.dates`; with
  neither, no year is added. The campaign name keeps the 8 segments lf-dbt parses.
- Both come from the stored brief, not the request, so a retry of an in-flight create composes the
  same names and finds its own group and campaign.
- Campaigns and groups created before #721 keep their names. A later slot (`new_version`) of a brief
  created before #721 is created in a new group named the new way.

### Microsoft and X names per edition (#731)

Microsoft Ads and X campaign names carry the edition year the same way LinkedIn's do (the year
segment of the brief's `event_slug`, else the first year in `event_details.dates`, appended to the
event when the event name names none). No existing segment moves, since lf-dbt reads names by
position:

- **Microsoft:** `LFX | Search Campaign | <project> | <event [year]> [| <stage>] [| <brief id>[-<n>]] |
  <region>`. The region is a new LAST segment: the region of the first `geoTargets` country the
  shared country table lists (NA, EMEA, APAC, India, LATAM), `Global` when none is. A Madrid
  edition: `LFX | Search Campaign | cncf | KubeCon Europe 2027 | 3f2a9c1b-… | EMEA`.
- **X:** `Events | <event [year]> | <region> | <objective> | <targeting> | Promoted Post | <project> |
  <funnel>`. The Objective segment follows the line item's goal instead of a fixed `Awareness`:
  `Conversions` for `WEBSITE_CONVERSIONS`, else `Traffic` (the line item's objective is
  `WEBSITE_CLICKS`), the words LinkedIn, Meta and Reddit names use. A Madrid edition:
  `Events | KubeCon Europe 2027 | EMEA | Traffic | Prospecting | Promoted Post | cncf | MoFU`.
- **Retries.** Both platforms reuse a campaign by its name, and the year comes from the stored brief,
  but the region and the X objective come from the request. When the current name finds nothing:
  - Microsoft checks, in the same account read, the name under every other region (NA, EMEA, APAC,
    India, LATAM, Global), then the name a campaign got before #731, and reuses the first that
    exists under that name. A campaign found under another region is then held to the requested
    countries by the exact-set geo check, which refuses rather than silently re-targets.
  - X looks up the name with the other objective word, then the pre-#731, pre-#728 and pre-#587
    names, newest first, and reuses the first that exists.
- **What still splits.** An X retry whose first listed country moved to another region composes a
  different name and creates a new campaign, as since #728 (each X lookup is a request of its own,
  so X does not try every region). A retry that changes the event's edition year is a different
  edition and is meant to get its own campaign.
- **Length.** A name only the year and region (Microsoft) or the year and objective (X) push past
  the platform's limit (128 / 255 characters) keeps its pre-#731 shape, so no create that went
  through before is refused now.

---

## Data Structures

### CampaignBriefRequest (brief generation input)

```
url: string                     — Event/course page URL
platforms?: CampaignPlatform[]  — ['google-ads', 'linkedin-ads', ...]
programType?: 'events' | 'education' | 'membership'
campaignGoal?: 'event-registration' | 'training-certification' | 'membership-growth'
targetAudience?: string         — User-provided audience description
valueProp?: string              — Key value propositions
totalBudget?: number            — Total campaign budget (USD)
refineFeedback?: string         — For refine endpoint
previousCopy?: object           — For refine endpoint
```

### CampaignCreateRequest (campaign creation input)

```
eventName: string
eventSlug: string
countryCode: string
registrationUrl: string
hsToken?: string                — HubSpot UTM token
campaignTypes: CampaignType[]   — ['search'], ['demand-gen'], or both
budgetUsd: number
searchBudgetPct: number         — 70 = 70%
startDate: string               — YYYY-MM-DD
endDate: string                 — YYYY-MM-DD
keywords: CampaignKeyword[]
headlines: string[]             — Search RSA headlines (15 max)
descriptions: string[]          — Search RSA descriptions (4 max)
displayHeadlines?: string[]
displayDescriptions?: string[]
displayBusinessName?: string
displayCallToAction?: string
geoTargets: string[]            — ISO country codes ['US', 'JP']
project?: string                — Canonical LFX project slug (e.g. 'cncf', 'tlf'); used verbatim in the campaign-name Project segment. Should be derived from the authenticated {projectId}, not free-typed.
driveFolderUrl?: string
platforms?: CampaignPlatform[]
googleAdsConfig?: object        — Google Ads-specific params (see GoogleAdsConfig below)
linkedInConfig?: object         — LinkedIn-specific params (see the LinkedInConfig sections below: variant images, variant name, call to action and description, job functions, targeting, conversions, ad account, objective and daily cap)
redditConfig?: object           — Reddit-specific params (see RedditConfig below)
metaConfig?: object             — Meta-specific params (see MetaConfig below)
twitterConfig?: object          — X/Twitter-specific params (see TwitterConfig below)
microsoftConfig?: object        — Microsoft Ads-specific params (see MicrosoftConfig below)
hubspotConfig?: object          — HubSpot (email channel) params (see HubSpotConfig below)
```

#### Bidding (the `bidding` object, on every lane platform's config)

`microsoftConfig`, `metaConfig`, `redditConfig`, `twitterConfig` and `linkedInConfig` each accept
an optional `bidding` object choosing, per campaign and at create time, how it bids (LFXV2-2665).
Field names are camelCase like the rest of the config envelope.

```
bidding?: {
  strategy?: "automatic" | "manual"   — OMITTED (or the whole object omitted) = automatic: the
                                        platform sets every bid. Exact lowercase; anything else
                                        is refused. Only an ABSENT field defaults: an explicit
                                        `"strategy": null` or `""`, `"bidAmount": null`, or
                                        `"bidding": null` is a 400, as is a wrong JSON type.
                                        Keys are exact: `bidding`, `strategy`, `bidAmount` —
                                        a case variant (`Bidding`, `Strategy`) or an unknown key
                                        is a 400. An invalid bidding is a 400 even when another
                                        config field is also broken.
  bidAmount?: number                  — REQUIRED with "manual", REFUSED with "automatic" (even 0).
                                        The starting max cost-per-click bid in the AD ACCOUNT's
                                        own currency, major units, no FX (LinkedIn: USD, like its
                                        budget). > 0, at most 1,000,000, and a whole number of
                                        micro-units (at most six decimals). Never rounded: an
                                        amount the platform cannot take exactly is refused.
}
```

`microsoftConfig.bidding` alone also takes the conversion strategies (#563 gap 7), behind
`MICROSOFT_CONVERSION_GOALS_ENABLED`: `{"strategy": "maxConversions"}` and
`{"strategy": "targetCpa", "targetCpa": 25}`, exact spelling. Both are sent as the campaign's
`MaxConversionsBiddingScheme` (the second with `TargetCpa`; Microsoft converts a new Target CPA
strategy to MaxConversions with the target anyway), with no ad group `CpcBid`. Each needs at least
one `microsoftConfig.conversionGoalIds` entry and refuses `bidAmount` and `cpcBid`; `targetCpa` is
required for `"targetCpa"` and refused for `"maxConversions"`, > 0, at most 1,000,000, at most two
decimals, in the account currency. Both are recorded as `automatic` (the platform sets every bid),
so `PATCH .../bid` answers 409. The `targetCpa` key is an unknown field on every other platform.

`linkedInConfig.bidding` alone also takes an optional **`targetAmount`** (#674), behind
`LINKEDIN_ADS_TARGET_COST_ENABLED` (default off): automatic bidding's target, in USD like the
budget, e.g. `{"strategy": "automatic", "targetAmount": 17.88}` (`strategy` may be omitted). It is
sent as the campaign's `unitCost` `{amount, currencyCode: "USD"}` beside the automated
`optimizationTargetType` — `MAX_CLICK`, or `MAX_CONVERSION` with `linkedInConfig.objective`
`conversions` — and `costType` stays `CPM`; objective, name segment and conversions rules are
unchanged. Omitted, the create is exactly as before. This mirrors Campaign Manager campaigns that
carry a target (CNCF account, KubeCon NA 2026: 873501596 `MAX_CONVERSION` + `CPM` + `unitCost` 10;
912330026 `MAX_CLICK` + `CPM` + 17.88). LinkedIn's "Create and Manage Campaigns" (li-lms-2026-10)
defines `unitCost` for manual, target-cost and cost-cap bidding and does not describe it on a
`MAX_*` campaign (auto-bidding `unitCost` "defaults to 0" with "no validations"); its
`TARGET_COST_PER_CLICK` and `CAP_COST_AND_MAXIMIZE_CLICKS` targets are allowed for `WEBSITE_VISIT`
only, never `WEBSITE_CONVERSION` ("Ad Budget Type Allowable Combinations"). So the flag stays off
until a paused live probe confirms LinkedIn holds the amount as the target. Refused with a
synchronous `400` before any job exists, each as `invalid campaign config: linkedInConfig.bidding: …`:
`targetAmount is disabled on this deployment until an operator sets LINKEDIN_ADS_TARGET_COST_ENABLED
to "true"; …` while the flag is off (named before any amount problem); `targetAmount is only
accepted with automatic bidding; a manual campaign's bid is bidAmount, …` with `"manual"`; `null`,
a string or another JSON type; and `targetAmount: the target cost …` for an amount that is not
finite and above zero, exceeds 1,000,000, or is not a whole number of cents (never rounded); and
`targetAmount is accepted only for website visits … or website conversions …` with objective
`"lead_generation"` (MAX_LEAD), `"engagement"` (#836, MAX_CLICK under ENGAGEMENT) or format
`"document"` (MAX_REACH), whose automated targets were never checked with a `unitCost`. The
campaign is recorded `automatic` with no `max_cpc_bid`, so `PATCH .../bid` answers 409 and never
rewrites the target (changing a target after create is not offered); the settings readback shows
it as the upstream-only `unit_cost`. The `targetAmount` key is an unknown field on every other
platform.

`redditConfig.bidding` alone also takes two campaign bid strategies (#880), behind
`REDDIT_BID_STRATEGIES_ENABLED` (default off): `{"strategy": "targetCost", "bidAmount": 2.5}`
(Reddit `TARGET_CPX`, "optimize toward a target cost per action") and
`{"strategy": "costCap", "bidAmount": 4}` (`MAXIMIZE_VOLUME`, "maximize result volume" with
`bid_value` as the cost cap), exact spelling. `bidAmount` is REQUIRED with either: the target cost
or cost cap per result in the ad account's currency, with the same rules as a manual bid (> 0, at
most 1,000,000, whole micro-units, never rounded). Every Reddit campaign without `adGroupBudgets` uses campaign
budget optimization, and Reddit's Ads API v3 spec puts bidding on the campaign under CBO (campaign
`bid_strategy` "Required when `is_campaign_budget_optimization` is `true`", enum `BIDLESS`,
`MAXIMIZE_VOLUME`, `TARGET_CPX`; campaign `bid_value` "If set at campaign level, it can't be set at
ad group level"; an ad group's `bid_strategy` and `bid_type` must match the campaign's). So the
campaign gets `bid_strategy`, the objective's `bid_type` (`CPC` for `traffic`, or `CPM` with
`trafficGoal` `LANDING_PAGE_VISIT`; `CPM` for `awareness` and `conversions`) and `bid_value` in micro-units; every ad group, both of a split
subreddit + keyword create included, gets the same `bid_strategy` and `bid_type` and no
`bid_value`. Objectives `awareness`, `traffic` and `conversions` (the default) only: `video_views`
is refused because no live create has sent a video target (a `VIDEO_VIEW_15S` campaign bids
`CPV15`, #882). The campaign is recorded `automatic` with no `max_cpc_bid`, so
`PATCH .../bid` answers 409. Refused with a synchronous `400` `invalid campaign config:
redditConfig.bidding: …` before any job exists, and again at dispatch before any Reddit call:
either strategy while the flag is not `"true"` (named before any amount problem); no `bidAmount`;
an amount breaking the rules above; objective `video_views`. With the flag on, an unknown strategy
(`"TARGET_CPX"`, `"TargetCost"`) names all four accepted spellings. Omitted, or `automatic`, the
request is byte-for-byte as before.

`{"strategy": "manual", "bidAmount": …}` needs campaign budget optimization off (`adGroupBudgets`,
#902, so `REDDIT_ADGROUP_BUDGETS_ENABLED` must be `"true"`): `MANUAL_BIDDING` is not in the spec's campaign `bid_strategy` enum, and Reddit refused a paused
manual CPC create that sent it on a CBO campaign (2026-12-29, #881). Without `adGroupBudgets` it is
the synchronous **400** `invalid campaign config: redditConfig.bidding: …` on every objective. On
`traffic` it bids `CPC`. It also works beyond traffic (#943), behind `REDDIT_MANUAL_CPM_CPV_ENABLED` (default off): objective
`awareness` bids `CPM` (Reddit's ad-group `bid_value` "Must be between $3.50 and $100 USD when
`bid_type` is `CPM`", so 3.50 to 100) and `video_views` with `videoGoal` `VIDEO_VIEW_15S` bids
`CPV15`. Each ad group gets `MANUAL_BIDDING`, that `bid_type` and `bid_value`; the campaign carries
no bidding. With `VIDEO_VIEW_6S`, another objective, or a CPM amount out
of range it is the same **400**; with the
flag off the CPC-only refusal stands. The bid lever (`PATCH .../bid`) still changes CPC bids only.
Such a campaign is recorded `bidding_strategy` `manual` with no `max_cpc_bid`. Separately, behind
`REDDIT_VIDEO_CPV15_ENABLED` (default off), a `video_views` create with `videoGoal`
`VIDEO_VIEW_15S` sends `bid_type` `CPV15` on the campaign and the ad groups, automatic bidding
included, as Reddit's spec requires (#882); off it keeps `CPM`, as before. A manual CPV15 bid sends
`CPV15` either way. `VIDEO_VIEW_6S` keeps `CPM`.

What each platform is sent — `manual` is exactly the shape `PATCH .../bid` accepts, so the bid can
be changed later; `automatic` is refused there (409) until an operator switches the strategy:

| Platform | automatic (default) | manual | extra manual rules |
| --- | --- | --- | --- |
| Microsoft | campaign `BiddingScheme` `MaxClicks`, ad group without `CpcBid` | campaign `BiddingScheme` `EnhancedCpc`, ad group `CpcBid` = bid (Microsoft silently converts `ManualCpc` to `EnhancedCpc` on Search campaigns) | 0.01–1,000 (the bid lever's bounds); at most two decimals (a zero-decimal account currency is Microsoft's to judge — the currency is not known before dispatch) |
| Meta | ad set `LOWEST_COST_WITHOUT_CAP` (`COST_CAP` with `metaConfig.costCap`), `billing_event` `IMPRESSIONS` | ad set `LOWEST_COST_WITH_BID_CAP`, `billing_event` `LINK_CLICKS`, `bid_amount` in minor units | objective `traffic` or `leads` (without `leadFormId`, `conversionEvent` or `customConversionId`) only; at most two decimals; a whole minor unit of the account currency (checked against the currency Meta reports, at dispatch, before anything is created); a DAILY budget of at least 5 × the bid (Meta's Ad Set reference: "Clicks/Actions: 5x the bid_amount"), compared in the account currency's ENCODED minor units at dispatch, before anything is created (in JPY a 4.6 budget encodes to 5 and satisfies 5 × 1) |
| Reddit | campaign and ad group `BIDLESS` (unchanged) | ad group `MANUAL_BIDDING`, `bid_type` `CPC` and `bid_value` in micro-units; the campaign carries no bidding | needs `adGroupBudgets` (#881); objective `traffic` (CPC); `manual` is refused with `trafficGoal` `LANDING_PAGE_VISIT` (#1175); with `REDDIT_MANUAL_CPM_CPV_ENABLED` also `awareness` (CPM, 3.50–100) and `video_views` + `VIDEO_VIEW_15S` (CPV15), recorded `manual` with no `max_cpc_bid` and not re-biddable (#943); `targetCost` / `costCap` (#880): see above |
| X | line item `bid_strategy` `AUTO` (unchanged), named `… \| AUTO` | line item `bid_strategy` `MAX`, `pay_by` `LINK_CLICK`, `bid_amount_local_micro`, named `… \| MAX` | the bid may not exceed the daily `budgetAmount` (X: a line item's bid "should not exceed daily_budget_amount_local_micro … of the parent campaign"), compared in micro-units |
| LinkedIn | `objectiveType` `WEBSITE_VISIT`, `optimizationTargetType` `MAX_CLICK`, `costType` `CPM`, no `unitCost`; name segment `Traffic` | `objectiveType` `WEBSITE_CONVERSION`, `costType` `CPC`, `optimizationTargetType` `NONE`, `unitCost` = bid (USD); name segment `Conversions` | whole cents; the OBJECTIVE follows the strategy (see below) unless `linkedInConfig.objective` names one: `conversions` with automatic is `WEBSITE_CONVERSION` / `MAX_CONVERSION` / `CPM`, named `Conversions`, and requires `conversions` (#582); `traffic` with manual is `WEBSITE_VISIT` / `CPC` / `NONE` / `unitCost` = bid, named `Traffic`, behind `LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` (#675; LinkedInConfig objective) |

**Refusals are synchronous**: a bad `bidding` is a **`400`** from `POST .../campaigns` before any
job exists, with the message `invalid campaign config: <configKey>.bidding: <reason>` (for
example `invalid campaign config: metaConfig.bidding: manual bidding is a cost-per-link-click bid
cap, which needs the traffic or leads objective; ...`). The two rules that need the account
currency — Meta's whole minor unit in a zero-decimal currency and Meta's 5 × bid daily-budget
minimum in encoded minor units — fail the platform job at dispatch instead, still before anything
is created. `googleAdsConfig.bidding` is refused with `400` (Google Ads sets
its strategy with `googleAdsConfig.biddingStrategy` and a manual max CPC bid with
`googleAdsConfig.cpcBid`; the 400 names both).

**LinkedIn's objective follows the strategy** unless `linkedInConfig.objective` names one (#582;
see LinkedInConfig objective) (decision 2026-10-13, Misha: automatic LinkedIn
campaigns optimise for clicks via `WEBSITE_VISIT`/`MAX_CLICK` because `MAX_CONVERSION` needs a
conversion association; #582 offers it as `objective` `conversions`, only with `conversions`). LinkedIn "Ad Budget Type Allowable
Combinations" (li-lms-2026-09), Objective Type Descriptions: row `WEBSITE_VISIT` allows `NONE`,
`MAX_CLICK`, `ENHANCED_CONVERSION`, `TARGET_COST_PER_CLICK`, `CAP_COST_AND_MAXIMIZE_CLICKS`; row
`WEBSITE_CONVERSION` allows only `NONE`, `ENHANCED_CONVERSION`, `MAX_CONVERSION`. "Create and
Manage Campaigns" (Optimization of Campaigns), Website Traffic table, row `STANDARD_UPDATE | AUTO |
MAX_CLICK`: `costType` `CPM`, Bid Type `CPC`, no conversion tracking required — so automatic sends
`CPM` (LinkedIn charges auto-bidding by impressions while optimising for clicks), not `CPC`; and
"Campaigns optimizing for MAX_CONVERSION must have a conversion associated with it to be
activated". Manual keeps the objective every campaign had before, `WEBSITE_CONVERSION`, unless
`objective` is `traffic` (#675, behind its flag): `WEBSITE_VISIT` allows `NONE`, so a manual CPC is
created there with the same fields. The campaign
name's Objective segment follows (`Traffic` / `Conversions`), which also changes the `utm_term` of
automatic campaigns; a same-name campaign in the group that reports a DIFFERENT `objectiveType` is
never reused (the create aborts). The settings readback COMPARES `objective_type` against the
objective the recorded strategy implies (and, since #582, the `objectiveType` the create recorded
in the campaign's result, which a campaign update cannot change; a row written before #582 reads
`WEBSITE_VISIT`, the only automatic objective then). Before LFXV2-2665 a LinkedIn create sent
`WEBSITE_CONVERSION`, `costType` `CPC` and no `optimizationTargetType`, which LinkedIn defaults to
manual bidding at `unitCost` 0 — a campaign that does not deliver.

**Microsoft default changed**: a Microsoft campaign created with no `bidding` and no `cpcBid` used
to get Microsoft's Search default, `EnhancedCpc` (with the account-currency minimum ad group bid),
which the bid lever accepted. It now gets `MaxClicks` — automatic, so the lever refuses it (409).
MaxClicks is a documented Search strategy that needs no conversion tracking (unlike MaxConversions,
TargetCpa and TargetRoas; "Budget and Bid Strategies"), and its optional `MaxCpc` — withdrawn for
new campaigns from 2027-01-12 — is not sent. Microsoft's location limits for automated bid
strategies are in a help article that could not be retrieved; no known constraint is violated.

**Recorded on the campaign**: `bidding_strategy` (`automatic` | `manual`, migration `000050`) and,
for `manual`, the starting bid in `max_cpc_bid` — both returned on the campaign resource
(`bidding_strategy`, `max_cpc_bid`). **Recorded only when the create actually applied the bid**: a
successful dispatch whose run CREATED the entity carrying it (Microsoft campaign + ad group, Meta ad
set, Reddit campaign + ad group, X line item, LinkedIn campaign). An entity REUSED by name keeps its
existing bidding — the job's steps carry "bid NOT applied to reused <entity>; its existing bidding
is unchanged" — and a partial (unconfirmed) create records nothing; both leave the fields absent.
Absent too on rows created before the column, on adopted campaigns, and on Google Ads and email
campaigns. A request, not an observation.

#### RedditConfig (the `redditConfig` object)

Reddit Ads per-platform config. The dispatcher creates a PAUSED campaign -> ad group ->
ad (promoted post). Targeting is communities (subreddits) + keywords + geo, plus optional
custom audiences to target or exclude; a conversion
pixel is required on EVERY objective. The ad's creative comes from EITHER a supplied
`postUrl` (promote an existing post) OR, when `postUrl` is absent, an `imageUrl` the client
uses to AUTHOR a promoted image post itself (the brief->servable-ad path, parity with
`googleAdsConfig`/`metaConfig`). With neither, the campaign + ad group are created but the ad
is left for manual creation in Reddit Ads Manager. **Budget is in USD** (a LIFETIME spend cap
by default; a per-day cap with `budgetType: "daily"`, behind REDDIT_DAILY_BUDGET_ENABLED).

```
budgetUsd: number               — LIFETIME spend cap in USD (a per-day cap with budgetType "daily").
                                  Must be finite and POSITIVE and
                                  round to at least one micro-dollar; NaN/Inf/non-positive is
                                  rejected during dispatch (a pre-create job failure, since
                                  CreateCampaigns is async). Omitting it fails the platform job.
                                  Reddit's $5 daily minimum (#703): a lifetime budget must be at
                                  least $5 x the flight in fractional days, from the effective
                                  start (00:00 UTC of startDate, or now plus the start buffer once
                                  that has passed) to 00:00 UTC of endDate, so endDate itself is
                                  not a day of the flight; a budgetType "daily" budget must be at
                                  least $5. Below that is a synchronous **400** before any job
                                  exists ("invalid campaign config: redditConfig.budgetUsd: ...");
                                  the sentence names the smallest budget that passes.
budgetType?: string             — OPTIONAL pacing of budgetUsd (#549 gap 9): "lifetime" (the default,
                                  goal_type LIFETIME_SPEND) | "daily" (goal_type DAILY_SPEND),
                                  case-insensitive. The campaign row records the same budget_type.
                                  Accepted only while REDDIT_DAILY_BUDGET_ENABLED is "true". An
                                  unknown value, null, an empty or non-string value, a case variant
                                  of the key, or the field (either value) with the flag off is a
                                  synchronous **400** ("invalid campaign config:
                                  redditConfig.budgetType: ..."), re-checked at dispatch before any
                                  Reddit request. Not yet sent live.
startDate: string               — YYYY-MM-DD (required, calendar-valid).
endDate: string                 — YYYY-MM-DD (required, must be AFTER startDate).
objective?: string              — awareness | traffic | conversions | video_views |
                                  lead_generation. Defaults to conversions. lead_generation (#946)
                                  is Reddit's LEAD_GENERATION objective as an offsite lead campaign
                                  (no lead form; Reddit retired form create): optimization_goal LEAD
                                  on the account pixel, bid type CPM, and Monitor counts LEAD
                                  conversions. Behind REDDIT_LEAD_GENERATION_ENABLED: while it is
                                  not "true" the objective is a synchronous **400** ("invalid
                                  campaign config: redditConfig.objective: ..."), re-checked at
                                  dispatch. Not yet sent live.
geoTargets?: string[]           — ISO 3166-1 alpha-2 country codes (e.g. ['US','JP']), spelled as
                                  in `metaConfig`/`googleAdsConfig`. Uppercased/de-duplicated; an
                                  invalid code is rejected before any create. Defaults to ['US'].
subCountryGeoTargets?: string[] — OPTIONAL Reddit geolocation ids below country level (#549 gap 11):
                                  a region ('US-CA', ISO 3166-2), a city ('CA:6167865', country and
                                  numeric id) or a DMA ('662', a US media market), as
                                  `GET /targeting/geolocations` lists them. Trimmed, uppercased,
                                  de-duplicated, and sent in the ad group's
                                  `targeting.geolocations` after the countries. With no
                                  `geoTargets` the 'US' default is dropped, so only these locations
                                  are targeted, and the campaign's Region segment comes from the
                                  first one's country. The ad group name lists the countries, then
                                  the first id and a count of the rest ('US-CA+2 more'), so any
                                  allowed list fits Reddit's 200-character name. Refused: a blank entry, a bare country
                                  (put it in `geoTargets`), a postal code or any other shape, an
                                  unassigned country, more than 50 entries, an id inside a country
                                  `geoTargets` targets (the country already covers it), and an id
                                  inside a country `excludedGeoTargets` excludes. A rule breach, a
                                  value that is not an array of strings (null reads as absent), or
                                  the field while REDDIT_SUBCOUNTRY_GEO_ENABLED is not "true" is a
                                  synchronous **400** "invalid campaign config:
                                  redditConfig.subCountryGeoTargets: ..." before any job exists.
                                  While on, every id is confirmed with one
                                  `POST /targeting/geolocations_validations`: an id Reddit answers
                                  with an error is a synchronous 400 naming the entry; the
                                  pre-check fails OPEN when the read cannot run, and dispatch
                                  repeats it fail-CLOSED before anything is created (an
                                  unconfirmed id, or a country other than the one the id names,
                                  fails the job with nothing created). Not role-gated. Built from
                                  Reddit's published v3 schema; no live call has sent it yet.
subreddits?: string[]           — Community targeting as subreddit NAMES ('r/golang' or 'golang';
                                  the 'r/' prefix is stripped). Sent as `communities` names, not
                                  t5_ IDs. A name Reddit rejects is dropped with a warning step
                                  (never orphans the campaign). With
                                  REDDIT_TARGETING_RESOLUTION_ENABLED "true" (#549 gap 8) each name
                                  is first confirmed with `GET /targeting/communities?names=…`
                                  (exact names, at most 50 per call, pages followed on the API
                                  origin) and sent in Reddit's own spelling; a name Reddit does not
                                  list is a synchronous 400 "invalid campaign config:
                                  redditConfig.subreddits: entry N …" (N counts the list as sent),
                                  and again a job failure with nothing created at dispatch. At most
                                  100 distinct communities while resolving (a config-only 400).
interests?: string[]            — Interest targeting. Reddit wants opaque interest IDs while briefs
                                  produce human labels, so these are commonly dropped with a warning
                                  (label->ID resolution tracked in LFXV2-3261). With
                                  REDDIT_TARGETING_RESOLUTION_ENABLED "true" (#549 gap 4) each entry
                                  is resolved against `GET /targeting/interests` before anything is
                                  created: an entry equal to an interest id (ignoring case) is that
                                  id, otherwise it must equal exactly one interest name (trimmed,
                                  ignoring case) and that interest's id is sent; duplicates after
                                  resolution are dropped. A blank entry, one matching nothing, or a
                                  name two interests share is a synchronous 400 "invalid campaign
                                  config: redditConfig.interests: entry N …"; at most 200 entries
                                  while resolving. A malformed catalogue (a repeated id, a row with
                                  no name) is an unreadable lookup, not a refusal. For BOTH: the
                                  synchronous pre-check fails OPEN when the lookup cannot run
                                  (connection or Reddit unavailable; the create proceeds), and
                                  dispatch repeats the lookups fail-CLOSED, so an unknown value or
                                  an unreadable lookup fails the job with nothing created. The
                                  ad-group 400 fallback stays as a last resort. Off (the default):
                                  values are sent as given.
keywords?: string[]             — Keyword targeting attached to the ad group.
negativeKeywords?: {text, matchType}[] — OPTIONAL negative keywords (#901), 1 to 60, sent as
                                  `targeting.excluded_keywords` of the create's one ad group (and
                                  its retry). Needs `keywords` and NO `subreddits`: with subreddits
                                  the create splits into a subreddit and a keyword ad group (#804),
                                  and exclusions are per ad group, so the subreddit one would keep
                                  serving on the excluded terms.
                                  `matchType` must be 'Broad' (any casing): Reddit's member is a
                                  plain string list with no match type. `text` follows the
                                  add-negative-keywords rules (trimmed, inner whitespace collapsed,
                                  at most 100 characters of letters, digits,
                                  spaces and & ' - . only, no two punctuation characters adjacent,
                                  no control character). Refused: no `keywords`, any `subreddits`,
                                  Exact or Phrase,
                                  a text repeated case-insensitively, a text also in `keywords`,
                                  null, [], a value that is not an array of objects, a case variant
                                  of the key, or the field while
                                  REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED is not "true" — a
                                  synchronous **400** "invalid campaign config:
                                  redditConfig.negativeKeywords: ..." before any job exists,
                                  re-checked at dispatch. The config snapshot keeps each text
                                  sanitized like `keywords`. Not role-gated; no live create has
                                  sent one yet.
excludedSubreddits?: string[]   — OPTIONAL brand-safety exclusions (#549), sent as the ad group's
                                  `targeting.excluded_communities`, by NAME like `subreddits` (an
                                  optional 'r/' prefix stripped, case-insensitive duplicates dropped,
                                  first spelling kept). Each name must be 2–21 letters, digits or
                                  underscores; a blank entry, a malformed name, a name also in
                                  `subreddits`, or more than 100 entries is refused. Sent on EVERY
                                  ad-group attempt: the retry that drops rejected communities and
                                  interests keeps the exclusions, so a Reddit refusal of one fails
                                  the ad group (campaign left PAUSED) rather than silently widening
                                  the campaign. OFF unless REDDIT_TARGETING_EXCLUSIONS_ENABLED is
                                  exactly "true".
excludedGeoTargets?: string[]   — OPTIONAL ISO 3166-1 alpha-2 country codes to exclude (#549), sent as
                                  `targeting.excluded_geolocations` (uppercased, de-duplicated). A
                                  blank entry, an unassigned code, a code also targeted (`geoTargets`,
                                  or the 'US' default when it and `subCountryGeoTargets` are empty), or more than 50 entries is
                                  refused. Same flag and same every-attempt rule as
                                  `excludedSubreddits`. Both lists are checked synchronously: a rule
                                  breach, a value that is not an array of strings (null reads as
                                  absent), or either list while the flag is off is a **400**
                                  "invalid campaign config: redditConfig.<field>: ..." before any job
                                  exists, and is re-checked at dispatch before any Reddit call.
                                  Built from Reddit's published v3 targeting schema; no live create
                                  has sent either field yet.
excludedSubCountryGeoTargets?: string[] — OPTIONAL Reddit region ('US-CA'), city ('CA:6167865') or
                                  DMA ('662') geolocation ids to exclude INSIDE a country the create
                                  targets as a whole (#865): `geoTargets`, or the 'US' default when it
                                  and `subCountryGeoTargets` are empty. Trimmed, uppercased,
                                  de-duplicated (first kept), at most 50, and sent in
                                  `targeting.excluded_geolocations` after the `excludedGeoTargets`
                                  countries, on every ad-group attempt. Refused: a blank entry, a bare
                                  country (put it in `excludedGeoTargets`), a postal code or any other
                                  shape, an unassigned country, an id also in `subCountryGeoTargets`,
                                  an id inside a country `excludedGeoTargets` already excludes, and an
                                  id inside a country the create does not target as a whole
                                  (including one reached only through `subCountryGeoTargets`). A rule
                                  breach, null, [], a value that is not an array of strings, a case
                                  variant of the key, or the field while
                                  REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED is not "true" is a synchronous
                                  **400** "invalid campaign config:
                                  redditConfig.excludedSubCountryGeoTargets: ..." before any job
                                  exists, re-checked at dispatch. While on, the ids are confirmed in
                                  the same single `POST /targeting/geolocations_validations` as
                                  `subCountryGeoTargets` (fail-open in the pre-check, fail-closed at
                                  dispatch before anything is created); an id Reddit marks
                                  untargetable is refused naming the entry. The config snapshot keeps
                                  the ids as sent (sanitized like `subCountryGeoTargets`). Not
                                  role-gated; no live create has sent one yet.
placements?: string[]           — OPTIONAL ad placements (#549 gap 7): FEED | COMMENTS_PAGE, sent as the
                                  ad group's `targeting.locations`. Omitted or empty = both (the
                                  long-standing default).
platforms?: string[]            — OPTIONAL devices (#549 gap 7): DESKTOP | MOBILE_NATIVE | MOBILE_WEB,
                                  sent as `targeting.platforms`. Omitted or empty = ALL ('ALL' itself
                                  is not an accepted entry).
expandTargeting?: boolean       — OPTIONAL (#549 gap 7), sent as `targeting.expand_targeting`. Omitted =
                                  true. Set false for a community-only test. For all three: values are
                                  case-insensitive, de-duplicated and sent upper-case in the fixed
                                  order above; they are sent on EVERY ad-group attempt (the
                                  communities/interests retry keeps them). A blank or unknown entry, a
                                  list that is not an array of strings, an expandTargeting that is not
                                  a boolean (null reads as absent), or any of the three while
                                  REDDIT_PLACEMENT_TARGETING_ENABLED is not "true" (expandTargeting:
                                  true included) is a synchronous **400** "invalid campaign config:
                                  redditConfig.<field>: ..." before any job exists, re-checked at
                                  dispatch before any Reddit call. No live create has sent a
                                  non-default value yet.
allowComments?: boolean         — OPTIONAL (#852), sent as the `allow_comments` of the post this
                                  service authors for the ad (imageUrl, imageAssetId, a video or a
                                  carousel). Omitted = false (comments off, as before). Refused with
                                  postUrl (the existing post is not changed). A value that is not a
                                  boolean (null reads as absent), or the field set while
                                  REDDIT_ALLOW_COMMENTS_ENABLED is not "true" (false included), is a
                                  synchronous **400** "invalid campaign config:
                                  redditConfig.allowComments: ..." before any job exists, re-checked
                                  at dispatch before any Reddit call.
attributionWindow?: string      — OPTIONAL (#854), objective "conversions" only: "SEVEN_DAY_CLICKS" or
                                  "SEVEN_DAY_CLICKS_ONE_DAY_VIEW", case-insensitive, sent as the
                                  campaign's view_through_conversion_type (the ad groups inherit it
                                  under campaign budget optimization). Omitted =
                                  SEVEN_DAY_CLICKS_ONE_DAY_VIEW, as before. Reddit does not let it
                                  change after publish. A value that is not a string, null, blank,
                                  another value, any other objective, a case variant of the key, or
                                  the field set while REDDIT_ATTRIBUTION_WINDOW_ENABLED is not "true"
                                  (either value) is a synchronous **400** "invalid campaign config:
                                  redditConfig.attributionWindow: ..." before any job exists,
                                  re-checked at dispatch before any Reddit call.
trafficGoal?: string            — OPTIONAL (#942), objective "traffic" only: "CLICKS" or
                                  "LANDING_PAGE_VISIT", case-insensitive, sent as the campaign's and
                                  the ad group's optimization_goal. Omitted = CLICKS, as before.
                                  LANDING_PAGE_VISIT bids CPM (#1175), so bidding "manual", a cost
                                  per click, is a **400** with it.
                                  A value that is not a string, null, blank, another value, any
                                  other objective, a case variant of the key, or the field set while
                                  REDDIT_TRAFFIC_GOAL_ENABLED is not "true" (either value) is a
                                  synchronous **400** "invalid campaign config:
                                  redditConfig.trafficGoal: ..." before any job exists, re-checked at
                                  dispatch before any Reddit call.
adGroupBudgets?: object         — OPTIONAL (#902), turns campaign budget optimization OFF. Amounts in
                                  the ad account's currency (like budgetUsd), keys exact:
                                  {"communities": n, "keywords": n} when the create has BOTH
                                  subreddits and keywords (the split "| Communities" and
                                  "| Keywords" ad groups), else {"adGroup": n}. budgetUsd must equal
                                  their total (to the micro-unit) and stays the row's budget. The
                                  campaign is sent is_campaign_budget_optimization false and NO
                                  goal_type, goal_value, bid_strategy, bid_type, start_time,
                                  end_time, optimization_goal, conversion_pixel_id or
                                  view_through_conversion_type (#1173); each ad group carries those,
                                  with goal_type from budgetType and goal_value in micro-units. Each amount: > 0, at most
                                  1,000,000,000, rounds to >= 1 micro-unit, and clears Reddit's $5
                                  daily minimum for the flight on its own. Refused with
                                  attributionWindow, schedule or bidding targetCost/costCap (Reddit
                                  documents those only under CBO); a manual bid needs this field (#881)
                                  and goes on the ad groups. PATCH .../budget answers 409 for such a campaign (it will
                                  not split an amount across ad groups). If Reddit refuses a split
                                  create's communities, that ad group is skipped as before and its
                                  budget is not spent. null, not an object, {}, an unknown or
                                  case-variant key, a non-number, keys that do not match the ad
                                  groups, a total other than budgetUsd, an amount under the floor, a
                                  forbidden combination, or the field set while
                                  REDDIT_ADGROUP_BUDGETS_ENABLED is not "true" is a synchronous
                                  **400** "invalid campaign config: redditConfig.adGroupBudgets: ..."
                                  before any job exists, re-checked at dispatch before any Reddit call.
spendCap?: number               — OPTIONAL (#902), the campaign's spend cap in the ad account's
                                  currency, sent as the campaign's `spend_cap` in micro-units (named in
                                  Reddit's v3 spec, not yet accepted live). Without adGroupBudgets
                                  it needs budgetType "daily": Reddit does not take a cap on a
                                  campaign with one lifetime budget (#1176). > 0,
                                  at most 1,000,000,000, a whole number of micro-units (never
                                  rounded). null, not a number, a bad amount, a cap without either,
                                  a case variant of the key, or the field set while
                                  REDDIT_SPEND_CAP_ENABLED is not "true" is a synchronous **400**
                                  "invalid campaign config: redditConfig.spendCap: ..." before any
                                  job exists, re-checked at dispatch before any Reddit call.
displayUrl?: string             — OPTIONAL (#856), sent as the `display_url` of every content item of
                                  the post this service authors for the ad (imageUrl, imageAssetId, a
                                  video or a carousel); Reddit shows it in place of the destination URL.
                                  Omitted = none (the destination URL shows, as before). It must be an
                                  absolute http(s) URL with no credentials, on the domain of the
                                  registration URL (or of every carousel card's destination; a leading
                                  "www." is ignored). Refused with postUrl (the existing post is not
                                  changed). null, blank, not a string, a bad URL, a case variant of the
                                  key, or the field set while REDDIT_DISPLAY_URL_ENABLED is not "true"
                                  is a synchronous **400** "invalid campaign config:
                                  redditConfig.displayUrl: ..." before any job exists. The domain match
                                  needs the brief, so a display URL off the destination's domain fails
                                  the job at dispatch, before any Reddit call.
eventTrackers?: {type, url}[]   — OPTIONAL (#861), at most 10, sent as the `event_trackers` of every
                                  ad the create makes: `type` CLICK or VIEW (case-insensitive), `url`
                                  an absolute https URL with no credentials, at most 2048 characters. Omitted = none. null, [],
                                  not an array, a bad type or URL, a case variant of the key, or the
                                  field set while REDDIT_EVENT_TRACKERS_ENABLED is not "true" is a
                                  synchronous **400** "invalid campaign config:
                                  redditConfig.eventTrackers: ..." before any job exists. Before any
                                  write the job reads Reddit's accepted tracker domains (GET
                                  /third_party_trackers) and fails, creating nothing, when a tracker's
                                  host is not one of them (or a subdomain of one) for its type. The
                                  config snapshot keeps each tracker's type and only its URL's scheme and host.
gender?: string                 — OPTIONAL (#549 gap 13): "female" | "male", case-insensitive, sent
                                  upper-case as the ad group's targeting.gender. Omit for every gender.
languages?: string[]            — OPTIONAL (#549 gap 13): ISO 639-1 codes from Reddit's enum (AR CS DA
                                  DE EL EN ES FI FR HU IT JA KO NL NO PL PT RO SV VI ZH),
                                  case-insensitive, de-duplicated, sent upper-case as the ad group's
                                  targeting.languages. Empty or omitted is every language.
schedule?: [{startDay, startHour, endDay, endHour}]
                                — OPTIONAL dayparting (#549 gap 13): recurring weekly delivery
                                  windows, days 0 (Sunday)-6, hours 0-23 in the campaign's time zone,
                                  sent as the CAMPAIGN's schedule (start_day/start_hour/end_day/
                                  end_hour), which under campaign budget optimization replaces every
                                  ad group's. At most 50 windows; every field required; a window that
                                  starts where it ends, or an exact repeat, is refused. Sent as given
                                  (whether the end hour is inclusive is not documented).
                                  Gender and languages are sent on EVERY ad-group attempt (the
                                  communities/interests retry keeps them). Accepted only while
                                  REDDIT_GENDER_LANGUAGE_DAYPARTING_ENABLED is "true". A wrong JSON
                                  type, a bad value, or any of the three while the flag is off is a
                                  synchronous **400** "invalid campaign config: redditConfig.<field>:
                                  ..." before any job exists, re-checked at dispatch before any
                                  Reddit call. Not role-gated. Not yet sent live.
variants?: [{headline, body}]   — Ad copy variants. When no `postUrl`/`imageUrl` drives an ad, one
                                  "ready" instruction per variant is emitted (headline + display UTM
                                  URL) for manual ad creation. On the author-a-post path the FIRST
                                  variant's headline is the authored post's headline.
                                  ONE AD PER VARIANT (#549 gap 6): while REDDIT_AD_PER_VARIANT_ENABLED
                                  is "true", an author-a-post create (`imageUrl` or `imageAssetId`, no
                                  `postUrl`) with 2-5 variants authors one post per variant (its
                                  headline, destination utm_content=variant-N) and one ad per post in
                                  the single ad group. Every confirmed ad id is recorded in the
                                  campaign row's result as `adIds` (variant order; `adId` stays the
                                  first) plus `variantAds: [{variant, postId?, adId?, outcome?}]` (`outcome` absent on a variant a cancelled create never reached). A
                                  variant whose post or ad fails does not roll back the others: the
                                  campaign is `created_degraded` and a step names the failed
                                  variant(s). More than 5 variants, or a blank or >300-character
                                  variant headline, is a synchronous **400** "invalid campaign config:
                                  redditConfig.variants...: ..." before any job exists, re-checked at
                                  dispatch before any Reddit call. Pause/activate cascade over every
                                  ad. With a `postUrl`, fewer than 2 variants, or the flag off, the
                                  create makes one ad exactly as before. Not yet sent live.
postUrl?: string                — OPTIONAL existing Reddit post to promote. Accepts a t3_ id, a
                                  reddit.com/comments/<id> URL, or a redd.it short link; validated
                                  against reddit.com/redd.it hosts. When set it TAKES PRECEDENCE and
                                  `imageUrl`/`callToAction` are ignored. The stored config snapshot keeps
                                  only its scheme and host — path, query and fragment are all stripped,
                                  because any of the three may carry a secret; an http(s) value that
                                  cannot be reduced to a scheme and host is dropped entirely.
imageUrl?: string               — OPTIONAL public absolute http(s) image URL. When set and `postUrl`
                                  is absent, the client AUTHORS a promoted ("dark") IMAGE post from it
                                  (Reddit ingests and re-hosts the image at create time; there is no
                                  LINK post type and no separate upload step) and attaches it as the
                                  ad's creative. A malformed URL / embedded userinfo / non-http(s)
                                  scheme is rejected before any create. The stored config snapshot keeps
                                  only its scheme and host (a signed URL may carry a secret in its path
                                  as readily as in its query).
imageAssetId?: string           — OPTIONAL id of a creative asset uploaded against THIS brief (POST
                                  .../briefs/{brief_id}/creative-assets), the alternative to `imageUrl`
                                  (LFXV2-2665). Reddit has no upload endpoint, so the service mints a
                                  short-lived signed URL at which it serves the stored image and authors
                                  the promoted post from it exactly as for `imageUrl` (same degraded /
                                  UNCONFIRMED handling). Supply EXACTLY ONE of `imageUrl` / `imageAssetId`,
                                  and not with `postUrl` — any combination is refused with a synchronous
                                  **400**. Also **400** when signed asset URLs are not configured
                                  ("stored creative assets are not enabled for Reddit; supply imageUrl")
                                  or the id is not a UUID. An asset that does not exist for this brief
                                  (or has no bytes) fails the platform job BEFORE any Reddit call and
                                  releases the claim. The config snapshot keeps the asset id, never the
                                  signed URL.
videoAssetId?: string           — OPTIONAL (#549) id of a creative asset of THIS brief stored as
                                  `video/mp4`. With `thumbnailAssetId` (REQUIRED with it: Reddit requires
                                  a thumbnail for a video post, and the service does not derive one), the
                                  client AUTHORS a promoted VIDEO post before the campaign:
                                  {"type":"VIDEO","headline":..,"allow_comments":false,
                                   "thumbnail_url":<thumbnail URL>,"content":[{"media_url":<video URL>,
                                   "call_to_action":..,"destination_url":<UTM'd registration URL>}]}
                                  on POST /profiles/{account}/posts. Both URLs are short-lived signed
                                  creative-asset URLs minted immediately before that request: the
                                  video's is a `kind=video` URL that serves only `video/mp4`, the
                                  thumbnail's an image URL that serves only PNG/JPEG. Headline and CTA
                                  as for an image post. Always ONE post and one ad, headlined by the
                                  first variant: one ad per variant applies to image posts only, so
                                  while `REDDIT_AD_PER_VARIANT_ENABLED` is on, a video create with two
                                  or more variants is a synchronous **400**. A refused post leaves the campaign and ad group
                                  with no ad (`created_degraded`); an in-flight cancellation is an
                                  UNCONFIRMED partial. A definite refusal of the campaign AFTER the
                                  post, or after an UNCONFIRMED post, returns a partial result naming
                                  the unattached (or possibly existing) post (claim kept), like one ad per variant, so a retry does not author another
                                  post. OFF unless
                                  `REDDIT_VIDEO_ENABLED` is exactly `"true"`: the post shape comes from
                                  Reddit's public OpenAPI document (components_schema_post) and has not
                                  been sent live. Synchronous **400** "invalid campaign config:
                                  redditConfig: ..." for either field while the flag is off, one without
                                  the other, a mix with `postUrl` / `imageUrl` / `imageAssetId`, a
                                  non-UUID id, the same id in both, or signed asset URLs not configured;
                                  re-checked at dispatch. An asset missing for this brief, empty, a
                                  `videoAssetId` that is not `video/mp4` or a `thumbnailAssetId` that is
                                  not PNG/JPEG fails the job BEFORE any Reddit call (claim released). The
                                  snapshot keeps both ids, never a URL.
thumbnailAssetId?: string       — OPTIONAL (#549) id of a stored PNG or JPEG of THIS brief: the video
                                  post's thumbnail. Only with `videoAssetId` (see above).
carouselCards?: [{imageAssetId: string, headline: string, destinationUrl: string}]
                                — OPTIONAL (#661) 2 to 6 cards authored as ONE promoted CAROUSEL post
                                  before the campaign, on POST /profiles/{account}/posts, with one
                                  content entry per card in order:
                                  {"type":"CAROUSEL","headline":..,"allow_comments":false,
                                   "content":[{"media_url":<card image URL>,"caption":<card headline>,
                                   "call_to_action":..,"destination_url":<card URL + UTM>}, ...]}
                                  Each card URL gets the post's UTM parameters with
                                  `utm_content=card-<k>` (1-based card position).
                                  `imageAssetId` is a stored PNG/JPEG of THIS brief, served at a
                                  short-lived signed image URL minted immediately before the request;
                                  `headline` (required, at most 180 characters: the schema's caption
                                  limit) is the card caption; `destinationUrl` (required, absolute
                                  http/https, no userinfo) gets the post's UTM parameters. Post
                                  headline and CTA as for an image post. One post and one ad: while
                                  `REDDIT_AD_PER_VARIANT_ENABLED` is on, two or more variants are a
                                  **400**. Outcomes as for a video post (refused post →
                                  `created_degraded`; campaign refused after the post → partial
                                  result, claim kept). OFF unless `REDDIT_CAROUSEL_ENABLED` is exactly
                                  `"true"`: the shape is from Reddit's public OpenAPI document and has
                                  not been sent live. Synchronous **400** "invalid campaign config:
                                  redditConfig: ..." for the flag off, a wrong JSON type, fewer than 2
                                  (an explicit `[]` included; only omitted or `null` is absent)
                                  or more than 6 cards, a card field outside those limits, a non-UUID
                                  id, a mix with `postUrl` / `imageUrl` / `imageAssetId` /
                                  `videoAssetId` / `thumbnailAssetId`, or signed asset URLs not
                                  configured; re-checked at dispatch. A card asset missing for this
                                  brief, empty or not PNG/JPEG fails the job BEFORE any Reddit call
                                  (claim released). The snapshot keeps the ids, sanitizes headlines and
                                  reduces destinations to scheme+host, never a signed URL.
callToAction?: string           — OPTIONAL button label for an AUTHORED post (see `imageUrl`).
                                  Case-insensitive, resolved to Reddit's exact title-case label (e.g.
                                  'Learn More', 'Sign Up', 'Buy Tickets'); an unknown value is rejected
                                  before any create. Defaults to 'Learn More'. Ignored when `postUrl`
                                  is set.
conversionPixelId?: string      — OPTIONAL per-campaign override of the connection's conversion pixel.
                                  A pixel is REQUIRED for every objective; normally it comes from the
                                  Reddit connection, and a create with none configured is refused
                                  before any upstream call. Ids from GET .../reddit-ads/pixels
                                  (#549 gap 10).
videoGoal?: string              — REQUIRED when objective is video_views: VIDEO_VIEW_6S | VIDEO_VIEW_15S
                                  (Reddit has no bare VIDEO_VIEWS goal). Ignored for other objectives.
conversionEvent?: string        — OPTIONAL pixel event a CONVERSIONS campaign optimizes toward (#549):
                                  PURCHASE | SIGN_UP | LEAD | PAGE_VISIT | VIEW_CONTENT | ADD_TO_CART |
                                  ADD_TO_WISHLIST | SEARCH (case-insensitive). Sent as optimization_goal
                                  on BOTH the campaign and the ad group (budget optimization requires
                                  them to match). Omitted = PURCHASE, unchanged. Accepted only with
                                  objective conversions (or objective omitted, whose default is
                                  conversions) and only while REDDIT_CONVERSION_EVENT_ENABLED is "true".
                                  An unknown value, another objective, null, an empty or non-string
                                  value, a case variant of the key, or the field with the flag off is
                                  a synchronous **400** ("invalid campaign config:
                                  redditConfig.conversionEvent: ..."), and Dispatch re-checks it
                                  before any Reddit request.
customAudienceIds?: string[]    — OPTIONAL Reddit custom audiences to TARGET (#549): retargeting, e.g. a
                                  pixel or engagement audience. Ids from GET .../reddit-ads/custom-audiences.
                                  Sent as the ad group's targeting.custom_audience_ids on EVERY ad-group
                                  attempt (the communities/interests retry keeps them). Each id is 1-64
                                  letters, digits, underscores or single dots between them, sent exactly
                                  as given; at most 100; no
                                  repeats. Requires global_marketing_ops on the project (403 otherwise; the
                                  audiences live on the ad account every foundation shares) and
                                  REDDIT_CUSTOM_AUDIENCES_ENABLED="true" (400 otherwise).
excludedCustomAudienceIds?: string[]
                                — OPTIONAL Reddit custom audiences to EXCLUDE (#549): suppression, e.g. a
                                  customer list of registrants. Sent as targeting.excluded_custom_audience_ids,
                                  on the same terms as customAudienceIds; an id in both lists is refused.
                                  Every rule above is a synchronous 400 "invalid campaign config:
                                  redditConfig.<field>: ..." before any job exists, a wrong JSON type included.
```

The connection supplies the ad account id and OAuth2 credentials — not this campaign config.

#### MicrosoftConfig (the `microsoftConfig` object)

Microsoft Advertising (Bing) per-platform config. The dispatcher creates a PAUSED Search
campaign with an ad group + a responsive search ad (auto-composed copy), then attaches the
`keywords` supplied here — without them the ad group has nothing to match a query against and the
campaign can never serve, even once a human enables it (which is why `ToggleStatus` refuses to
activate a campaign whose keywords were never provisioned). **Budget is in whole units of the ad
ACCOUNT's currency**, not USD — the client does no FX conversion (mirroring `metaConfig`).

```
budget: number                  — Whole units of the account currency (e.g. 2500 = 2500 USD/JPY/…),
                                  applied as the campaign's DAILY budget. Must be a finite, POSITIVE
                                  number; NaN/Inf or a non-positive value is rejected by the client
                                  during dispatch (a pre-create job failure, since CreateCampaigns is
                                  async). Omitting it fails the platform job — supply it explicitly.
timeZone?: string               — OPTIONAL Microsoft Campaign.TimeZone enum value. Microsoft marks
                                  the field deprecated but still requires it on Add; when omitted the
                                  client uses its default.
keywords?: [{text, matchType}]  — Positive Search keywords attached to the created ad group. text is
                                  capped at 100 characters (Microsoft's limit; Google Ads caps the
                                  same field at 80) and matchType is Exact | Phrase | Broad —
                                  Microsoft's PascalCase spelling, though the SCREAMING_CASE Google
                                  Ads spelling is accepted and canonicalized. At most 60; duplicates
                                  (case-insensitive, per match type) are dropped; an empty text, an
                                  over-long one, a control character, or an unrecognized match type
                                  is REJECTED before anything is created, not silently dropped.
                                  Keywords are created PAUSED and enabled by the status toggle.
                                  OMITTING THIS CREATES A CAMPAIGN THAT CAN NEVER SERVE and that
                                  the status toggle will refuse to activate (409).
cpcBid?: number                 — LEGACY spelling of a manual starting bid (see Bidding above): the
                                  ad-group max cost-per-click, in whole units of the account currency
                                  (no micros, no FX), within [0.01, 1000]. Without `bidding` it means
                                  manual bidding at this amount (an EnhancedCpc campaign whose ad
                                  group bids cpcBid — what it always meant), recorded as manual. With
                                  `bidding.strategy` "manual" it must be omitted or equal bidAmount;
                                  with "automatic" it is refused (MaxClicks ignores it). Omitted with
                                  no `bidding` = automatic (MaxClicks). A REUSED ad group keeps its
                                  existing bid rather than being re-bid on a retry.
bidding?: object                — Per-campaign bidding choice; see "Bidding" above.
geoTargets?: string[]           — OPTIONAL ISO 3166-1 alpha-2 country codes the campaign should serve
                                  in, attached as CAMPAIGN-level location criteria. At most 30. OMITTED
                                  means NO location criteria, i.e. Microsoft serves the campaign
                                  everywhere. An unsupported or unresolvable code REFUSES the create
                                  before anything is created rather than silently serving everywhere.
imageAssetId?: string           — OPTIONAL id of a creative asset uploaded to THIS brief
                                  (upload-creative-asset), attached to the campaign as a
                                  campaign-level Image ad extension (LFXV2-2665). Resolved, sized and
                                  validated BEFORE anything is created: an asset of another brief or
                                  project, a malformed id, more than 76,800 bytes (Microsoft's
                                  102,400-character base64 ceiling, refused on byte_size before the
                                  bytes are loaded), or an image outside 40x20..2592x2048 pixels
                                  fails the job with nothing created. At dispatch the image is
                                  uploaded once (AddMedia → account-scoped MediaId), wrapped in an
                                  ImageAdExtension and associated with the campaign; the ids are
                                  recorded in the result as imageMediaId / imageAdExtensionId. If
                                  the campaign already has an image extension (a retry that reused
                                  it) nothing is uploaded. A failed attach leaves the campaign
                                  created_degraded with a step saying "NOT attached" (definite) or
                                  "UNCONFIRMED" (verify before re-attaching).
imageAltText?: string           — OPTIONAL extension AlternativeText, at most 35 characters, no
                                  control characters; defaults to the event name cut to 35. Refused
                                  without imageAssetId.
sitelinks?: [{text, description1?, description2?, finalUrl}]
                                — OPTIONAL campaign-level sitelink ad extensions (#563), 1–20, the
                                  googleAdsConfig.sitelinks keys. text is required: at most 25
                                  characters when a description is set, else 35. description1 and
                                  description2 are set together or not at all, at most 35 each.
                                  finalUrl is an absolute http/https URL of at most 2,048
                                  characters (code points), with no user credentials, sent as
                                  given (no UTM is added). Text holding any
                                  double-width character (CJK, emoji) is held to 11 / 15 (text with
                                  / without a description) and 15 (description). Trimmed; a control
                                  character or a repeated text (case-insensitive) is refused.
callouts?: string[]             — OPTIONAL campaign-level callout ad extensions (#563), 2–20 (one
                                  callout never serves, so one is refused), each 1–25 characters
                                  (12 with a double-width character), trimmed, no control
                                  character, no case-insensitive repeat.
                                  BOTH are created after the campaign is confirmed, one extension per
                                  call (AddAdExtensions → SetAdExtensionsAssociations, Campaign
                                  level), and recorded in the result as sitelinkAdExtensionIds /
                                  calloutAdExtensionIds. A campaign that already has an extension of
                                  a type (a retry that reused it) gets none of that type added; a
                                  campaign left with fewer than 2 callouts (none serve) is
                                  created_degraded. An
                                  extension NOT attached (definite) or UNCONFIRMED (verify before
                                  re-attaching) leaves the campaign created_degraded with a step
                                  saying which; the job never fails for it. OFF unless
                                  MICROSOFT_AD_EXTENSIONS_ENABLED is exactly "true"; a rule breach,
                                  a wrong JSON type (null reads as absent), or either list while the
                                  flag is off is a synchronous 400 "invalid campaign config:
                                  microsoftConfig.<field>: …" before any job exists.
startDate?: string              — OPTIONAL flight start, YYYY-MM-DD (the `metaConfig` key and
                                  format). Sent as the AD GROUP's StartDate — Microsoft schedules
                                  delivery on the ad group, not the campaign. Must be a real
                                  calendar date and not already past in every time zone (today is
                                  taken at UTC-12, with or without `timeZone`). Microsoft reads the
                                  date in the campaign's zone and is the final judge. Omitted,
                                  Microsoft's default applies: eligible to serve from today.
endDate?: string                — OPTIONAL flight end, YYYY-MM-DD, sent as the ad group's EndDate.
                                  Must be after startDate, or after today when startDate is
                                  omitted. Omitted, the ad group runs until stopped.
headlines?: string[]            — OPTIONAL caller copy of the responsive search ad (#563): 3-15
                                  headlines, each at most 30 characters (15 with a double-width
                                  character), sent as the RSA's Headlines TextAssets in order.
                                  Omitted, headlines are auto-composed from the event name.
descriptions?: string[]         — OPTIONAL, 2-4 descriptions, each at most 90 characters (45 with a
                                  double-width character). Omitted, auto-composed.
path1?: string                  — OPTIONAL display-URL path segment, at most 15 characters (7 with a
                                  double-width character), no "/", sent as the RSA's Path1.
path2?: string                  — OPTIONAL second segment, same rules, sent as Path2; requires path1.
negativeKeywords?: [{text, matchType}]
                                — OPTIONAL campaign-level negative keywords (#563), attached right
                                  after the campaign is created through the call
                                  add-negative-keywords makes (AddNegativeKeywordsToEntities,
                                  EntityType Campaign), under the same rules: 1–60 entries;
                                  matchType Exact | Phrase, any casing (Broad is refused); text
                                  whitespace-collapsed, at most 100 characters, letters, digits,
                                  spaces and & ' - . only, no two punctuation characters adjacent;
                                  no (text, matchType) pair twice (refused, not dropped). Each
                                  outcome — APPLIED, ALREADY_PRESENT, FAILED or UNCONFIRMED — is
                                  recorded positionally in the result as negativeKeywords. A
                                  FAILED or UNCONFIRMED keyword, or a failed call, leaves the
                                  campaign created_degraded with a step ("NOT attached" or
                                  "UNCONFIRMED"); it never fails the job. Repeating the create does
                                  NOT re-attach them: a created or created_degraded campaign is
                                  returned as it is, without another dispatch, so fix a shortfall
                                  with add-negative-keywords (or in Microsoft Advertising). Only a
                                  dispatch that reuses an existing campaign by name — one whose
                                  earlier attempt was never confirmed — re-sends the list, and
                                  Microsoft then reports each one already there as
                                  ALREADY_PRESENT. OFF unless
                                  MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED is exactly "true". A
                                  rule breach, a value that is not an array of {text, matchType}
                                  objects (null reads as absent), or a non-empty list while the
                                  flag is off is a synchronous 400 "invalid campaign config:
                                  microsoftConfig.negativeKeywords: ..." before any job exists.
audienceIds?: string[]          — Remarketing lists to OBSERVE on the ad group (#563 gap 4).
                                  Each is a decimal Microsoft audience id (ids from GET
                                  .../microsoft-ads/remarketing-lists). Sent as a
                                  BiddableAdGroupCriterion with an AudienceCriterion and a
                                  BidMultiplier of audienceBidAdjustment (POST AdGroupCriterions,
                                  CriterionType Audience). This service sends no TargetSetting, so
                                  the ad group keeps Microsoft's default for audiences, BID ONLY:
                                  ads still serve to everyone the keywords and locations match,
                                  and the adjustment applies to list members only.
excludedAudienceIds?: string[]  — Remarketing lists to EXCLUDE (e.g. registrants), sent as
                                  NegativeAdGroupCriterion in their own call BEFORE the observed
                                  lists.
audienceBidAdjustment?: number  — Whole percent, -90 through 900, on every observed list.
                                  Omitted means 0 (observe only). Accepted only with audienceIds.
                                  For all three: each id is the canonical spelling of a positive
                                  int64 (no sign, leading zero or padding), at most 50 per list,
                                  with no repeat and no id in both lists. Before anything is
                                  created, ONE GetAudiencesByIds call (POST Audiences/QueryByIds,
                                  Type RemarketingList) must return every id as a RemarketingList:
                                  a missing id, a partial error or another audience type fails the
                                  job with nothing created, naming the id and Microsoft's code or
                                  type. Microsoft documents that GetAudiencesByIds does not return
                                  the system lists (All Visitors, All Converters, Smart lists), so
                                  those cannot be used here. The lists are attached to the
                                  confirmed ad group after the keywords; each outcome (APPLIED,
                                  ALREADY_PRESENT when Microsoft refuses it only as a duplicate of a
                                  criterion the ad group already carries (4152), FAILED or
                                  UNCONFIRMED) is recorded in the result as audiences, exclusions
                                  first. On an ad group REUSED from an earlier attempt NO list is
                                  sent (FAILED, NOT_SENT_REUSED_AD_GROUP): its status and audience
                                  setting are not read, it may already be serving, and
                                  target-and-bid would turn an observed list into a restriction. An
                                  error array that was truncated, or an error with no usable index,
                                  leaves every list without an error of its own UNCONFIRMED; a zero
                                  or empty code is a default, not an error. A lookup answer with no Audiences array
                                  is an unreadable answer, not a refusal of the ids. Anything but
                                  APPLIED or ALREADY_PRESENT leaves the campaign created_degraded
                                  with a step, plus "do not enable the campaign until the exclusion
                                  is attached" when an exclusion is short; it never fails the job,
                                  and a campaign this run created stays PAUSED (a campaign reused by
                                  name keeps whatever status it has upstream). The lists
                                  belong to the LF Microsoft Advertising account every foundation
                                  shares, so either list requires global_marketing_ops on the
                                  project (403; 503 when the check cannot be made). OFF unless
                                  MICROSOFT_AUDIENCES_ENABLED is exactly "true". A wrong JSON type
                                  (null reads as absent), a rule breach, or any of the three while
                                  the flag is off is a synchronous 400 "invalid campaign config:
                                  microsoftConfig.<field>: ..." before any job exists.
excludedGeoTargets?: string[]   — Countries to EXCLUDE (#563 gap 5): ISO 3166-1 alpha-2, the
                                  geoTargets rules (trimmed, uppercased, Microsoft-supported,
                                  de-duplicated, at most 30). Resolved to LocationIds from the same
                                  geographical-locations file BEFORE anything is created (a code
                                  that does not resolve fails the job with nothing created), then
                                  attached as NegativeCampaignCriterion / LocationCriterion right
                                  after the positive geoTargets. A code also in geoTargets is
                                  refused: Microsoft applies exclusions after inclusions.
proximityTargets?: object[]     — Radius targets (#563 gap 5), at most 10:
                                  {latitude (-85..85, required), longitude (-180..180, required; a
                                  missing or null coordinate is refused, an explicit 0 accepted),
                                  radius (whole number,
                                  1-500 Miles or 1-800 Kilometers), unit ("Miles" | "Kilometers",
                                  any casing), name? (at most 50 characters, no control
                                  characters)}, attached as BiddableCampaignCriterion /
                                  RadiusCriterion after the exclusions. They add to geoTargets
                                  (Microsoft serves the union); with no geoTargets the campaign
                                  serves only inside the radii.
languages?: string[]            — The campaign's ad languages (#563 gap 6), 1-10 of Microsoft's
                                  Search Campaign.Languages values (Albanian, Bulgarian, Croatian,
                                  Czech, Danish, Dutch, English, Estonian, Finnish, French, German,
                                  Greek, Hungarian, Italian, Japanese, Latvian, Lithuanian, Maltese,
                                  Norwegian, Polish, Portuguese, Romanian, Slovak, Slovenian,
                                  Spanish, Swedish, TraditionalChinese), or ["All"] alone; matched
                                  ignoring case and sent in Microsoft's spelling. Set as the new
                                  campaign's Languages, and the ad group is then created with NO
                                  Language (an ad group language overrides the campaign's).
                                  Omitted: no campaign languages and the ad group English, as
                                  before. Microsoft notes that some languages (Japanese among
                                  them) are not yet available to every account; a language the
                                  account cannot use is refused by Microsoft on the campaign create,
                                  which then fails with nothing created.
                                  For all three: the exclusion and radius attaches are fail-closed
                                  like geoTargets — a failed, partial or unconfirmed attach stops
                                  the create before the ad group and the job reports the PAUSED
                                  campaign (UNCONFIRMED or rejected, retained for reconciliation).
                                  They apply ONLY to a campaign this run creates: a create that
                                  finds its campaign by name stops before the ad group with a step
                                  naming them, retained for reconciliation. OFF unless
                                  MICROSOFT_CREATE_TARGETING_ENABLED is exactly "true". A wrong
                                  JSON type (null reads as absent), a rule breach, or any of them
                                  while the flag is off is a synchronous 400 "invalid campaign
                                  config: microsoftConfig.<field>: ..." before any job exists. Not
                                  role-gated.
searchPartners?: boolean        — The new ad group's search network (#563 gap 11), sent as
                                  AdGroup.Network: true = OwnedAndOperatedAndSyndicatedSearch
                                  (Microsoft's sites and syndicated search partners), false =
                                  OwnedAndOperatedOnly. Omitted: no Network is sent, Microsoft's
                                  default (partners included) applies, as before. Set only on an
                                  ad group this run creates; a reused ad group keeps its network
                                  and a warning step says so. OFF unless
                                  MICROSOFT_SEARCH_NETWORK_ENABLED is exactly "true". A non-boolean
                                  (null reads as absent), or the field while the flag is off (false
                                  included), is a synchronous 400 "invalid campaign config:
                                  microsoftConfig.searchPartners: ..." before any job exists. Not
                                  role-gated.
adSchedules?: object[]          — Dayparting (#563 gap 10), at most 7 windows per day (49 total):
                                  {day (Monday..Sunday, any casing), startHour (whole hour 0-23,
                                  required), endHour (whole hour 1-24, after startHour, required),
                                  bidAdjustment? (whole percent -90..900, default 0)}. Windows on
                                  the same day may touch (9-12, 12-17) but not overlap. Sent as
                                  BiddableCampaignCriterion / DayTimeCriterion (minutes Zero) with
                                  a BidMultiplier, in one call right after the radius targets and
                                  before the ad group. The hours are read in the Microsoft
                                  Advertising ACCOUNT's time zone, NOT the campaign's timeZone
                                  (the create omits AdScheduleUseSearcherTimeZone); they are sent
                                  as given, never translated, so convert campaign-local hours to
                                  the account's zone first. Once any
                                  window exists the ads serve only inside the windows. Fail-closed
                                  like geoTargets: a failed, partial or unconfirmed attach stops
                                  the create before the ad group (PAUSED campaign reported and
                                  retained); a create that finds its campaign by name stops before
                                  the ad group. The ids are recorded as adScheduleCriterionIds in
                                  the result. OFF unless MICROSOFT_AD_SCHEDULE_ENABLED is exactly
                                  "true". A wrong JSON type (null reads as absent), a missing or
                                  fractional hour, an explicit null bidAdjustment (omit it for 0),
                                  more than 7 windows on one day, a rule breach, or the list while
                                  the flag is off is a synchronous 400 "invalid campaign config:
                                  microsoftConfig.adSchedules: ..." before any job exists. Not
                                  role-gated.
deviceBidAdjustments?: object   — Bid adjustments (#563 gap 8), each an object of segment name
ageBidAdjustments?: object        (any casing, each segment once) to a whole percent.
genderBidAdjustments?: object     Device keys Computers, Smartphones, Tablets, -100..900 (-100
                                  stops serving on that device). Age keys EighteenToTwentyFour,
                                  TwentyFiveToThirtyFour, ThirtyFiveToFortyNine, FiftyToSixtyFour,
                                  SixtyFiveAndAbove (ThirtyFiveToFortyNine is sent in Microsoft's
                                  AgeRange spelling, ThirtyFiveToFourtyNine); gender keys Male,
                                  Female; both -90..900. Set
                                  on the CAMPAIGN as BiddableCampaignCriterion with a
                                  DeviceCriterion / AgeCriterion / GenderCriterion and a
                                  BidMultiplier, in one call right after the ad schedule and before
                                  the ad group; the ids are recorded as bidAdjustmentCriterionIds.
                                  Microsoft requires all three devices in one add, so any device
                                  adjustment sends Computers, Smartphones and Tablets, an
                                  unrequested one at 0 (no change); every result is checked and
                                  all three ids are recorded, and the step names the requested
                                  ones and the devices sent at +0%.
                                  Fail-closed like the other campaign criteria (a failed, partial
                                  or unconfirmed attach stops the create before the ad group); a
                                  create that finds its campaign by name stops before the ad
                                  group. OFF unless MICROSOFT_BID_ADJUSTMENTS_ENABLED is exactly
                                  "true". A value that is not an object of numbers (a null field
                                  reads as absent; a null segment value is refused), an unknown or
                                  repeated segment, an out-of-range or
                                  fractional percent, or any of them while the flag is off is a
                                  synchronous 400 "invalid campaign config:
                                  microsoftConfig.<field>: ..." before any job exists. Not
                                  role-gated.
sharedNegativeKeywordListIds?:  — EXISTING account-level negative keyword lists to associate with
  string[]                        the campaign (#563 gap 9). At most 20 (Microsoft's per-campaign
                                  limit), each the canonical decimal spelling of a positive int64,
                                  no repeat. Checked before anything is created: one
                                  GetSharedEntities read (POST SharedEntities/Query,
                                  NegativeKeywordList, Account scope) must hold every id as a
                                  negative keyword list, or the job fails with nothing created
                                  (an unknown id, or another shared entity type, is named in the
                                  refusal). After the campaign is confirmed (created, or reused by
                                  name: a negative list only narrows serving) they are associated
                                  in one SetSharedEntityAssociations call (POST
                                  SharedEntityAssociations/Set, EntityType Campaign). Each list's
                                  outcome (APPLIED, FAILED with Microsoft's code, UNCONFIRMED) is
                                  recorded positionally as sharedNegativeKeywordLists
                                  [{listId, outcome, errorCode?}] in the result; anything but
                                  APPLIED leaves the campaign created_degraded with a step, and the
                                  job never fails at this stage. OFF unless
                                  MICROSOFT_SHARED_NEGATIVE_LISTS_ENABLED is exactly "true". A
                                  wrong JSON type (null reads as absent), a bad, repeated or
                                  over-cap id, or the list while the flag is off is a synchronous
                                  400 "invalid campaign config:
                                  microsoftConfig.sharedNegativeKeywordListIds: ..." before any
                                  job exists. The lists belong to the shared LF account, so the
                                  field needs global_marketing_ops on the path project (403, or
                                  503 when the check cannot be made).
structuredSnippets?:            — Structured snippet extensions (#563 gap 13), at most 10. `header`
  {header, values[]}[]            is one of Microsoft's English headers, matched ignoring case and
                                  sent in Microsoft's spelling: Amenities, Brands, Courses, Degree
                                  programs, Destinations, Featured hotels, Insurance coverage,
                                  Models, Neighborhoods, Service catalog, Shows, Styles, Types; a
                                  header may appear once. `values` holds 3-10 entries, each
                                  trimmed, 1-25 characters (12 with a double-width character), no
                                  control character, no case-insensitive repeat. Created as
                                  StructuredSnippetAdExtension entries (POST AdExtensions, one per
                                  snippet) and associated with the CONFIRMED campaign
                                  (AdExtensionsAssociations/Set, Campaign), the sitelink/callout
                                  transport: a campaign that already has a structured snippet (a
                                  retry) gets none added, with a step; a requested snippet whose
                                  header and values are not among the existing ones is then a
                                  failed (or, when their contents were not reported, UNCONFIRMED)
                                  snippet, so the campaign is created_degraded, not created. Ids are recorded as
                                  structuredSnippetAdExtensionIds; a failed or UNCONFIRMED snippet
                                  leaves the campaign created_degraded with a step and never fails
                                  the job. OFF unless MICROSOFT_STRUCTURED_SNIPPETS_ENABLED is
                                  exactly "true". A wrong JSON type (null reads as absent), a rule
                                  breach, or the list while the flag is off is a synchronous 400
                                  "invalid campaign config: microsoftConfig.structuredSnippets:
                                  ..." before any job exists. Not role-gated.
logoAssetId?: string,           — Campaign logo extension (#563 gap 13), the two set together.
logoBusinessName?: string         logoAssetId is a stored creative asset of THIS brief
                                  (upload-creative-asset), a UUID; logoBusinessName is the
                                  BusinessName shown beside the logo, trimmed, 1-25 characters, no
                                  control or format character. Before anything is created the asset is
                                  loaded and must be PNG or JPEG (any other type, video/mp4 included, is
                                  refused), square (1:1), 128-2048 pixels a side and at most 76,800
                                  bytes (Image.Data takes at most 102,400 base64 characters); a
                                  missing asset or a breach fails the job with nothing created.
                                  After the campaign is confirmed: AdExtensionsAssociations/Query
                                  for a LogoAdExtension on it (Microsoft allows one per campaign;
                                  a campaign that has one, such as a retry, gets nothing uploaded
                                  or added, with a step; the read shows that logo's business name
                                  and media id but not its image, so one with another business
                                  name is NOT attached and one that may be the requested logo is
                                  UNCONFIRMED, both created_degraded), then AddMedia (POST Media, one Image,
                                  MediaType Image1x1), AddAdExtensions (one LogoAdExtension
                                  {BusinessLogo: the media id, BusinessName}) and
                                  AdExtensionsAssociations/Set (Campaign). The ids are recorded as
                                  logoMediaId / logoAdExtensionId; a logo that is not, or may not
                                  be, attached leaves the campaign created_degraded with a "NOT
                                  attached" or "UNCONFIRMED" step and never fails the job. OFF
                                  unless MICROSOFT_LOGO_EXTENSION_ENABLED is exactly "true". A
                                  value that is not a string (null reads as absent), an id that is
                                  not a UUID, one field without the other, a bad business name, or
                                  either field while the flag is off is a synchronous 400 "invalid
                                  campaign config: microsoftConfig.<field>: ..." before any job
                                  exists, re-checked at dispatch. Not role-gated: the image is
                                  uploaded new for the campaign and names no shared resource.
adGroups?: object[]             — Up to 5 ad groups under the campaign instead of the single one
                                  (#563 gap 12). Each: {nameSuffix, keywords, negativeKeywords?,
                                  audienceIds?, excludedAudienceIds?, audienceBidAdjustment?,
                                  headlines?, descriptions?, path1?, path2?}. nameSuffix is
                                  required, 1-40 characters with a letter or digit, no control
                                  character or "|", no leading/trailing space, no URL or
                                  credentials (it is stored and logged as given),
                                  unique ignoring case and spacing; the ad group is named like the single one plus
                                  " | <nameSuffix>". keywords: at least one. A group's display URL
                                  (the brief url's domain plus its path1/path2) must fit
                                  Microsoft's 67 characters (33 with a double-width character),
                                  checked against the brief before any job exists (a synchronous
                                  400 naming the entry). Every per-group field
                                  has its single-group twin's rules AND flag: copy behind
                                  MICROSOFT_AD_COPY_ENABLED; negativeKeywords behind
                                  MICROSOFT_CREATE_NEGATIVE_KEYWORDS_ENABLED, sent at the AD GROUP
                                  level (EntityType AdGroup); lists behind
                                  MICROSOFT_AUDIENCES_ENABLED and global_marketing_ops, checked
                                  with one GetAudiencesByIds read per group before anything is
                                  created, never written to a reused ad group. The single-group
                                  keywords, headlines, descriptions, path1, path2, audienceIds,
                                  excludedAudienceIds and audienceBidAdjustment are refused with
                                  adGroups; every campaign-level field (budget, bidding,
                                  conversionGoalIds, cpcBid, dates, searchPartners, the campaign
                                  negativeKeywords, ...)
                                  applies to every group. Groups are built in order. The FIRST
                                  failing is today's failure (partial reported and retained); a
                                  LATER one failing leaves the earlier ones, the rest are still
                                  built, and the campaign is created_degraded with a step naming
                                  each group not created (no rollback; a repeat does not retry
                                  them). The result records adGroups [{nameSuffix, adGroupName,
                                  adGroupId, adGroupReused?, adId, keywordIds, status
                                  created|failed|not_attempted, error?, unconfirmed? (a failed
                                  group whose create was ambiguous and recorded no id),
                                  stepUnconfirmed? (a failed group whose ad group id was recorded
                                  but whose ad or keyword step was ambiguous: they may exist, so
                                  verify in Microsoft Advertising before adding them),
                                  negativeKeywords?, audiences?}]; the top-level adGroupId/adId/keywordIds are the
                                  first group's. Pause/resume address every created group (resume
                                  opens each group, with its live keywords, before the campaign;
                                  pause closes the campaign first; a failed group is never
                                  opened), PATCH .../bid re-bids every group whose adGroupId was
                                  confirmed, a failed one included (a failure after the first is
                                  UNCONFIRMED; a group unconfirmed with no id is first looked up by
                                  its recorded name — found, its id is recorded and it is re-bid;
                                  definitely absent, it stops blocking, but only once the campaign
                                  row was last written at least 1 hour ago (a timed-out create can
                                  still commit; inside that window absence keeps the 409, whose
                                  message says the refusal is temporary and names the entry and
                                  the time to retry after); both
                                  persisted with the bid — and when the lookup cannot establish it
                                  the write is refused with 409 naming the entry, whose message
                                  says the refusal is usually temporary and to retry later; a
                                  legacy group with no recorded or recomposable name is refused
                                  with 409 saying retrying will not help — set the bid in
                                  Microsoft Advertising or recreate the campaign), and
                                  keyword actions may name any such group, one
                                  per request. The
                                  monitor and reports are campaign-level and unaffected. OFF unless
                                  MICROSOFT_AD_GROUPS_ENABLED is exactly "true"; a wrong JSON type
                                  (null reads as absent), a rule breach, or the list while the flag
                                  is off is a synchronous 400 "invalid campaign config:
                                  microsoftConfig.adGroups...". A group's audienceIds or
                                  excludedAudienceIds need global_marketing_ops (403, or 503).
conversionGoalIds?: string[]    — EXISTING conversion goals the new campaign tracks and bids toward
                                  (#563 gap 7), at most 20, each the canonical decimal spelling of
                                  a positive int64, no repeat (ids from GET
                                  .../microsoft-ads/conversion-goals). LFX creates no UET tag and no
                                  goal: marketing ops owns both. Checked before anything is
                                  created: one GetConversionGoalsByIds read (POST
                                  ConversionGoals/QueryByIds, every ConversionGoalType) must return
                                  every id, each Active, or the job fails with nothing
                                  created (the id is named in the refusal). Set as the new
                                  campaign's GoalIds; a campaign found by name keeps its goals, with
                                  a warning step. The goals this run set are recorded as
                                  conversionGoalIds in the result. Required by bidding strategies
                                  "maxConversions" and "targetCpa" (see Bidding). OFF unless
                                  MICROSOFT_CONVERSION_GOALS_ENABLED is exactly "true". A wrong JSON
                                  type (null reads as absent), a bad, repeated or over-cap id, or
                                  the list while the flag is off is a synchronous 400 "invalid
                                  campaign config: microsoftConfig.conversionGoalIds: ..." before
                                  any job exists. The goals belong to the shared LF account, so the
                                  field needs global_marketing_ops on the path project (403, or 503
                                  when the check cannot be made).
```

**Caller ad copy (#563).** `headlines`, `descriptions`, `path1` and `path2` replace the
auto-composed copy; each list may be sent without the other. Every entry is trimmed and must
contain a letter or digit and no control character; case-insensitive repeats are refused; an
empty entry is refused rather than padded with a placeholder. The registration URL's host plus
`/path1/path2` must fit Microsoft's 67-character display-URL limit (33 with a double-width
character); that one is checked at dispatch (it needs the brief's URL), before anything is created.
A retry that reuses the ad by its final URL keeps that ad's copy and records a warning step. All
four are off unless `MICROSOFT_AD_COPY_ENABLED` is exactly `"true"`: off, or for a wrong JSON type
or any rule above, the create is refused **synchronously** with `400 invalid campaign config:
microsoftConfig.<field>: …` before any job exists. Not role-gated.

Omitting both dates creates the campaign exactly as before they existed. Either date may be sent
alone. An invalid date fails the platform job BEFORE anything is created (claim released), the
same job-time failure an invalid `metaConfig` date gives — not a synchronous 400. Supplied dates
are recorded on the campaign row (`start_date`/`end_date`), so the brief view paces the campaign
over its flight — but only when this run created the ad group that carries them. A retry that
REUSES an existing ad group leaves its schedule unchanged, records no dates on the row and adds a
warning step. Microsoft interprets the dates in the campaign's `timeZone` (default Pacific).
The up-front past-date check is deliberately lenient (UTC-12), so a start already past in the
campaign's own zone but not yet at UTC-12 passes it and can still be refused by Microsoft when
the ad group is created — after the campaign exists, reported as an ad-group rejection.

`geoTargets` is accepted (LFXV2-3279), using the SAME ISO 3166-1 alpha-2 vocabulary as
`redditConfig`/`metaConfig`/`linkedInConfig`. Microsoft's location criteria take numeric
`LocationId` values rather than ISO codes, so the service resolves each code against Microsoft's
own geographical-locations file at create time — no ISO→LocationId table is hardcoded.

**Omitting it means the campaign serves EVERYWHERE**, which is the pre-existing behaviour and is
why an unusable value is refused rather than dropped. A code that is not a Microsoft-supported
country, or that cannot be resolved against the locations file, fails the create **before any
campaign is created** — nothing is left behind to clean up. Resolution is all-or-nothing: one
unresolvable code fails the whole set rather than targeting a subset nobody approved. Because
`CreateCampaigns` is asynchronous, that surfaces as a failed job rather than a synchronous 4xx.

A campaign REUSED by a retry has its existing location criteria read and reconciled, so only
missing locations are attached; if that read fails, the create refuses rather than risk
duplicating criteria or reporting an untargeted campaign as targeted.

The connection supplies the ad account id (`account_id`, the digits-only `CustomerAccountId`) and
an OPTIONAL manager/MCC id (`customer_id`, the `CustomerId` header) via the Microsoft connection
config — not this campaign config.

#### LinkedInConfig variant images (`linkedInConfig.variants[].imageAssetId`)

Each LinkedIn variant becomes one dark post (an article post: `introText` is the commentary,
`headline` the article title) wrapped in a DRAFT creative. A variant's thumbnail may come from
a stored creative asset (LFXV2-2665):

```
variants[].imageAssetId?: string — OPTIONAL id of a creative asset uploaded to THIS brief
                                  (upload-creative-asset). Resolved, sized and validated
                                  BEFORE anything is created: a malformed id, an asset of
                                  another brief or project, more than 5,000,000 bytes (refused
                                  on byte_size before the bytes are loaded), or an image outside
                                  640x360..7680x4320 (horizontal), 360x360..4320x4320 (square)
                                  or 360x640..2430x4320 (vertical) fails the job with nothing
                                  created. After the campaign exists and before the first dark
                                  post, each DISTINCT asset is uploaded once through LinkedIn's
                                  Images API (initializeUpload -> PUT -> wait until AVAILABLE,
                                  bounded) and its urn:li:image is the dark post's article
                                  thumbnail. The minted URNs are recorded in the result as
                                  imageUrns (asset id -> URN). If an image fails, no dark post
                                  is created: the campaign is created_degraded with zero
                                  creatives, the claim is retained (nothing re-uploads it), and
                                  the step says "NOT uploaded" (definite) or "UNCONFIRMED" (an
                                  unreferenced image may exist; it serves nothing).
variants[].imageUrn?: string     — OPTIONAL existing urn:li:image used verbatim as the
                                  thumbnail. MUTUALLY EXCLUSIVE with imageAssetId.
```

#### LinkedInConfig conversions (`linkedInConfig.conversions`, #552)

Conversion rule ids on the campaign's ad account, associated with the campaign once it exists,
behind `LINKEDIN_ADS_CONVERSIONS_ENABLED` (off by default; while off, any `conversions` is a
synchronous `400` naming the flag).

```jsonc
"conversions": ["104012", "107620"]
```

After the campaign is created (or reused by name, when `linkedInConfig.targeting` is not set) and
before the first dark post, each distinct id gets one Campaign Conversions record. With `targeting`
set, a campaign reused by name stops before the conversions (see LinkedInConfig targeting), so
none is associated:

```
PUT /rest/campaignConversions/(campaign:urn%3Ali%3AsponsoredCampaign%3A<c>,conversion:urn%3Alla%3AllaPartnerConversion%3A<id>)
{"campaign":"urn:li:sponsoredCampaign:<c>","conversion":"urn:lla:llaPartnerConversion:<id>"}  → 204
```

The PUT is idempotent, so a retry re-associates safely and a `429` on it is retried with the
client's bounded backoff. A failed association does not stop the create: the row is
`created_degraded`, the result lists `conversionsAssociated` and `conversionsFailed`, and a step
names each failed id with the HTTP status only, never LinkedIn's text. A campaign this run created
is PAUSED, so the step says to associate it in Campaign Manager before activating; a campaign
reused by name (only without `targeting`) keeps its own status, which may be ACTIVE, so the step says it may already be
serving without the conversion.

Refused with a synchronous `400 invalid campaign config: linkedInConfig.conversions: …`: a
`conversions` that is not an array of JSON strings (send `["104012"]`, not `[104012]`; an explicit `null` is refused too), more than 40 entries (checked before any per-entry work), a URN
instead of the numeric id, an id that is not a positive integer without a leading zero, an empty
list (omit the field), more than 20 ids. Conversion rules belong to the ad account, so
create-campaigns also requires `global_marketing_ops` on the project for `conversions` (`403`;
`503` when the check cannot be made), as for `googleAdsConfig.conversionActions`.

#### LinkedInConfig variant videos (`linkedInConfig.variants[].videoAssetId`, #586)

Video Sponsored Content, behind `LINKEDIN_ADS_VIDEO_ENABLED` (off by default; while off, any
`videoAssetId` is a synchronous `400` naming the flag). A config without `videoAssetId` creates
exactly what it did before.

```
variants[].videoAssetId?: string — OPTIONAL id of an MP4 creative asset uploaded to THIS brief
                                  (upload-creative-asset, content_type video/mp4). ALL OR NONE:
                                  every variant carries one or none does, because the campaign
                                  is created with format SINGLE_VIDEO, which takes only video
                                  creatives; a video variant carries no imageUrn/imageAssetId.
                                  A value that is not a string (null included), a non-UUID id,
                                  an image or a description alongside, or a mix is a synchronous
                                  400. Resolved before anything is created: an asset of another
                                  brief, outside 76,800..500,000,000 bytes (on byte_size), or not
                                  video/mp4 fails the job with nothing created. After the
                                  campaign exists and before the first dark post, each DISTINCT
                                  video is uploaded once through LinkedIn's Videos API
                                  (initializeUpload -> each part PUT -> finalizeUpload with the
                                  part ETags -> wait until AVAILABLE, at most 60 s). Each
                                  variant's dark post carries it as content.media (headline as
                                  title, introText as commentary) with the UTM-tagged
                                  registration URL as contentLandingPage and the variant's
                                  callToAction (#588), or REGISTER when it names none. The minted URNs are recorded in the result as
                                  videoUrns (asset id -> URN). On a failure no dark post is
                                  created: the campaign is created_degraded with zero creatives,
                                  the claim is retained (nothing re-uploads or re-posts), and the
                                  step says "NOT uploaded", "UNCONFIRMED" or "Videos NOT used".
```

The campaign name's Ad Format segment is `Motion` (LF's word for video ads) instead of `Static`
(`Events | <event> | <region> | <objective> | Prospecting | Motion | <project> | MoFU`). A same-name
campaign in the group that LinkedIn reports with the other format (image vs `SINGLE_VIDEO`) is
refused rather than reused, before any video is uploaded. Objectives
and bidding are unchanged (automatic `WEBSITE_VISIT`, manual `WEBSITE_CONVERSION`; LinkedIn allows
`SINGLE_VIDEO` under both). A video variant's `name` names its creative as for an image
variant; its `description` is refused (a synchronous `400`), because the description is the
article's and a video post has no article. Captions: see `captionsAssetId` below.

`variants[].thumbnailAssetId?: string` (#1044, behind `LINKEDIN_ADS_VIDEO_THUMBNAIL_ENABLED`; off,
a synchronous `400` naming the flag) is a PNG or JPEG creative asset of this brief, at most
2,000,000 bytes, uploaded as the thumbnail of the variant's video (`uploadThumbnail: true`, PUT to
`thumbnailUploadUrl` before `finalizeUpload`). Only on a video variant, and variants sharing a
video must name the same one or none (a synchronous `400`). Omitted, the video is uploaded as
before.

`variants[].captionsAssetId?: string` (#1068, behind `LINKEDIN_ADS_VIDEO_CAPTIONS_ENABLED`; off, a
synchronous `400` naming the flag) is an SRT creative asset of this brief (upload it with
`content_type` `application/x-subrip`; at most 1,000,000 bytes, UTF-8 cues of index, timing and
text), uploaded as the English captions of the variant's video (`uploadCaptions: true`, PUT to
`captionsUploadUrl` before `finalizeUpload`). One file per video, English only. The same rules as
the thumbnail: video variants only, one per shared video. The add-creative route takes it as
`captions_asset_id`. Omitted, the video has no captions.

#### LinkedInConfig variant name, call to action and description (`linkedInConfig.variants[]`, #588, #589)

Three optional strings per variant. Omitted (or `""`), each sends exactly what was sent before (a
video variant's dark post still carries REGISTER; see LinkedInConfig variant videos).

```
variants[].name?: string         — OPTIONAL name of this variant's creative in Campaign Manager
                                  and reporting. Whitespace runs collapse to one space, the ends
                                  are trimmed, and it is cut to LinkedIn's 255 characters; dashes
                                  are kept ("OSSNA 2026 – Skill Up"). Omitted keeps
                                  "<event> | variant-N". Two variants whose names match once
                                  normalized are refused: their creatives could not be told apart.
variants[].callToAction?: string — OPTIONAL button on the dark post, sent as
                                  contentCallToActionLabel with contentLandingPage set to the
                                  variant's UTM-tagged registration URL. Exactly one of APPLY,
                                  DOWNLOAD, VIEW_QUOTE, LEARN_MORE, SIGN_UP, SUBSCRIBE, REGISTER,
                                  JOIN, ATTEND, REQUEST_DEMO, SEE_MORE, BUY_NOW, SHOP_NOW (Posts
                                  API ContentCallToActionLabel at LinkedIn-Version 202611;
                                  case-sensitive). Omitted sends no button on an image
                                  variant; a video variant (videoAssetId) gets REGISTER.
                                  Behind LINKEDIN_ADS_CALL_TO_ACTION_ENABLED (off by default).
variants[].description?: string  — OPTIONAL article description (content.article.description).
                                  Normalized like introText (trimmed, em/en dashes to commas) and
                                  cut to 300 characters, LinkedIn's single-image ad maximum.
                                  Omitted sends "".
```

Refused **synchronously** with `400 invalid campaign config: linkedInConfig.variants…` before any
job exists: a value that is not a JSON string (an explicit `null` included; omit the key instead),
an unknown `callToAction`, a repeated `name` (including one equal to an unnamed variant's
`<event> | variant-N` default), and any `callToAction` while
`LINKEDIN_ADS_CALL_TO_ACTION_ENABLED` is not exactly `"true"`. `name` and `description` are not
gated. The stored `config_snapshot` redacts a link pasted into `name` or `description` like
`introText`; LinkedIn receives the full text.

#### LinkedInConfig profile targeting and job functions (`linkedInConfig.jobFunctions`, #585)

Without `targeting`, the campaign's `targetingCriteria.include.and` is three clauses:

```text
locations  AND  (profile skills OR profile groups)  AND  jobFunctions
```

This is the "narrow audience" structure of LF's own Campaign Manager campaigns. The first clause is
`locations`, or `profileLocations` when `linkedInConfig.locationFacet` asks for it (#837, below). Until #585 the job
functions sat in one `or` with the skills and groups, so every member in those functions qualified
whatever their skills or groups. The `(skills OR groups)` clause is left out when the profile has
neither. The fixed employer and seniority exclusions are unchanged.

```text
jobFunctions?: string[]  — job function URNs (urn:li:function:<id>), at most 100, duplicates
                           dropped. Replaces the default three: urn:li:function:8, 13 and 16.
```

Refused with a synchronous `400 invalid campaign config: …` before any job exists: a value that is
not an array of strings (`null` included), an empty list (omit it for the default), a malformed
value, and `jobFunctions` together with `targeting`, which brings its own clauses and would leave it
unread. Not role-gated (job functions are LinkedIn's taxonomy, not an ad-account resource) and not
flag-gated (the request shape is the one the default has always sent).

Like `targeting`, `jobFunctions` reaches only a campaign the create makes. A campaign found by name
in the event's campaign group keeps its existing criteria, so a create with `jobFunctions` set stops
before any conversion, image, dark post or creative, exactly as the next section describes for
`targeting` (`linkedin targeting NOT applied to reused campaign <id>`, row left `pending`). A create
with the default job functions reuses the campaign as before.

#### LinkedInConfig targeting (`linkedInConfig.targeting`, #552)

The caller's own LinkedIn `targetingCriteria`, behind `LINKEDIN_ADS_TARGETING_ENABLED` (off by
default; while off, any `targeting` is a synchronous `400` naming the flag). Omitted, the campaign
is targeted by its profile, as the previous section describes.

```jsonc
"targeting": {
  "include": [                                  // 1-10 clauses, ANDed after the geoTargets clause
    { "titles": ["urn:li:title:1234"], "skills": ["urn:li:skill:17"] },  // facets in a clause are ORed
    { "industries": ["urn:li:industry:4"] },
    { "dynamicSegments": ["urn:li:adSegment:16182906"] }
  ],
  "exclude": {                                  // ORed
    "audienceMatchingSegments": ["urn:li:adSegment:11462646"],
    "seniorities": ["urn:li:seniority:1"]
  }
}
```

| facet key | value | include | exclude |
|---|---|---|---|
| `skills` | `urn:li:skill:<id>` | yes | yes |
| `groups` | `urn:li:group:<id>` | yes | no |
| `industries` | `urn:li:industry:<id>` | yes | yes |
| `titles` | `urn:li:title:<id>` | yes | yes |
| `seniorities` | `urn:li:seniority:<id>` | yes | yes |
| `jobFunctions` | `urn:li:function:<id>` | yes | yes |
| `employers` | `urn:li:organization:<id>` / `urn:li:company:<id>` | yes | yes |
| `staffCountRanges` | one of LinkedIn's nine, e.g. `urn:li:staffCountRange:(201,500)` | yes | yes |
| `interfaceLocales` | `urn:li:locale:<ll>_<CC>` | yes | no |
| `interests` | `urn:li:interest:<id>` (member interests, #585) | yes | yes |
| `audienceMatchingSegments` | `urn:li:adSegment:<id>` (contact/company lists) | yes | yes |
| `dynamicSegments` | `urn:li:adSegment:<id>` (website/engagement retargeting) | yes | yes |

Each key becomes `urn:li:adTargetingFacet:<key>`. Set, `targeting` REPLACES `targetingProfile`
(which is then not read) and the fixed job functions and seniority exclusions; the config's
`employerExclusions` are still merged into `exclude.employers`. Duplicates in a list are dropped;
in `employers` a `urn:li:company:<n>` and a `urn:li:organization:<n>` of one id are one employer,
so the first URN of each id is kept and the 200 cap counts employers, not spellings.

A campaign found by name in the event's campaign group (an earlier attempt's, or a hand-made one)
is NOT given `targeting`: it is written only into a campaign the create makes, and the found
campaign's existing criteria are not read back. With `targeting` set, such a create stops before
any conversion, image, dark post or creative and fails with the campaign recorded for
reconciliation (`linkedin targeting NOT applied to reused campaign <id>`); check its targeting in
Campaign Manager and finish it there. The campaign row is left `pending` with the campaign id (and
`targetingNotApplied: true` in its result), so repeating the request does not report success: it
answers `a prior dispatch left an incomplete campaign upstream; reconciliation required` without
contacting LinkedIn. A create without `targeting` reuses the campaign as before.

Refused with a synchronous `400 invalid campaign config: linkedInConfig.targeting…` or
`400 invalid campaign config: linkedInConfig.employerExclusions…` before any job exists: a
`targeting` whose JSON shape is wrong (an unknown key such as a misspelled `exclude`, explicit `null`, `include` not an array of objects of string arrays, `exclude` not an object of string arrays); an unknown facet; a malformed or wrong-namespace value (ids are numeric, no leading
zero); a blank or padded value; an empty clause, empty facet, no clause or more than 10; more than
100 values in a facet (200 for `employers`, LinkedIn's caps); `groups` or `interfaceLocales` under
`exclude`; a value both included and excluded (`audienceMatchingSegments` and `dynamicSegments`
count as one facet here, so one `urn:li:adSegment:<id>` included under either and excluded under
the other is refused); an `employerExclusions` that is not an array of strings or holds a `null`
(only when `targeting` is set); an included employer that is in `employerExclusions`, a malformed `employerExclusions` value (held to the `employers` rule, so
numeric ids with no leading zero, like `exclude.employers`), or more than 200 employers in
`exclude.employers` once `employerExclusions` is merged (employers compare by id, so
`urn:li:company:<n>` and `urn:li:organization:<n>` are one employer); `staffCountRanges` both included and excluded;
`titles` included with included `seniorities` or `jobFunctions`, and `employers` included with
included `industries` or `staffCountRanges` (LinkedIn forbids ANDing them; refused even inside
one clause until a live probe shows that is accepted).

`audienceMatchingSegments` and `dynamicSegments`, anywhere in `targeting`, name ad segments on the
ad account, so create-campaigns also requires `global_marketing_ops` on the project for them
(`403` naming each, `503` when the check cannot be made). The other facets are LinkedIn
taxonomies and are not role-gated.

##### Probe before enabling

No LinkedIn call was made to build `targeting`, so keep `LINKEDIN_ADS_TARGETING_ENABLED` off until
this probe passes. Create a PAUSED campaign on a test campaign group in the LF Events ad account (or
set `status: DRAFT`), then archive it:

```
POST https://api.linkedin.com/rest/adAccounts/<acct>/adCampaigns
LinkedIn-Version: <current> ; X-Restli-Protocol-Version: 2.0.0
{"account":"urn:li:sponsoredAccount:<acct>","campaignGroup":"urn:li:sponsoredCampaignGroup:<test group>",
 "name":"probe 552 targeting","status":"PAUSED","type":"SPONSORED_UPDATES","objectiveType":"WEBSITE_VISIT",
 "costType":"CPM","optimizationTargetType":"MAX_CLICK","locale":{"country":"US","language":"en"},
 "offsiteDeliveryEnabled":false,"politicalIntent":"NOT_POLITICAL",
 "dailyBudget":{"amount":"10.00","currencyCode":"USD"},"runSchedule":{"start":<now+1d ms>,"end":<now+8d ms>},
 "targetingCriteria":{"include":{"and":[
   {"or":{"urn:li:adTargetingFacet:locations":["urn:li:geo:103644278"]}},
   {"or":{"urn:li:adTargetingFacet:titles":["urn:li:title:<id>"],"urn:li:adTargetingFacet:skills":["urn:li:skill:<id>"]}},
   {"or":{"urn:li:adTargetingFacet:dynamicSegments":["urn:li:adSegment:<a READY retargeting segment>"]}}]},
  "exclude":{"or":{"urn:li:adTargetingFacet:audienceMatchingSegments":["urn:li:adSegment:<a READY list>"],
   "urn:li:adTargetingFacet:employers":["urn:li:company:33275771","urn:li:company:12893459"]}}}}
```

Expect `201` and an `x-restli-id`. A second probe with `titles` and `seniorities` in the same ORed
clause would tell whether that stricter refusal can be relaxed.

#### LinkedInConfig location facet (`linkedInConfig.locationFacet`, #837)

```text
locationFacet?: "locations" | "profileLocations"
```

The facet `geoTargets` are sent under, as the first `targetingCriteria.include.and` clause of both
the profile and the custom (`targeting`) criteria. LinkedIn, "Targeting Criteria Facet URNs":
`locations` — "either a member's current IP location or his/her profile location can be used for
matching" (Campaign Manager's "Recent or permanent location"); `profileLocations` — "The values are
the same as 'locations' facet … only the member's profile location should be used for matching"
(Campaign Manager's "Permanent location"). Omitted is `locations`, what every create sent before
#837. Exactly one facet is sent, never both, and `geoTargets` follow the same URN rules either way;
`locations` or `profileLocations` inside a `targeting` clause is refused (locations come from
`geoTargets`). Refused with a synchronous `400` (`linkedInConfig.locationFacet must be the string
"locations" … or "profileLocations" …`) for `null`, `""`, another word or casing, or an array, and
(`more than one locationFacet key`) for two case-variant keys. A
permanent-only create records `"locationFacet":"profileLocations"` in the row's result, so
`update-campaign-targeting` sends the update's locations under the same facet. A campaign found by
name in the group is not given an explicit facet, either value (the name does not tell the facets
apart; an omitted facet keeps the earlier reuse): the create stops before the creatives, as for
`targeting`, with `linkedin targeting NOT applied to reused campaign <id>
(linkedInConfig.locationFacet …)`. Not gated: no new request type, only the facet key.

#### LinkedInConfig ad account (`linkedInConfig.adAccountId`, #581)

`adAccountId` (optional, a bare LinkedIn account number) chooses the ad account the campaign is
created in. Omitted, it is the connection's account: the project's own LinkedIn connection, else
the LF system account. Naming that same account passes the account check, but while
`LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is on any `adAccountId` (the default included) also
needs `global_marketing_ops`, because the create gate cannot tell the default account from a
grant. A caller that means the default account should omit `adAccountId`.

Any other account is accepted only when all three hold:

- `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is exactly `true` on the deployment;
- the create resolves to the LF system account (the project has no LinkedIn connection of its own,
  or the deployment forces the system account);
- the account is one of the system account's operator-installed grants
  (`bootstrap-system-account -linkedin-grant account:org[:label]`).

The campaign is then created in that account under the **grant's** organization page: the caller
never names the org, so a mismatched pair cannot be expressed. Its row records that account, so
pause, budget, bid, settings and metrics follow it. While the flag is on, any `adAccountId`
requires `global_marketing_ops` on the project (403 otherwise; an executive director omits it and
creates in the default account). Every other value is refused with a synchronous
`400 invalid campaign config` before a job exists. Pick the account from `selectable_accounts` of
`GET /projects/{projectId}/linkedin-ads/create-account` (the default first; it lists exactly what
this check accepts) and pass the same `account_id` to the audiences and conversions pickers.
`GET .../connection-linkedin-ads/accounts` matches it only when the create resolves to the LF
system account with the flag on; otherwise it is every account the token reaches.

```jsonc
{ "platforms": ["linkedin-ads"],
  "config": { "linkedInConfig": {
      "adAccountId": "500928401",
      "conversions": ["<rule id from GET .../linkedin-ads/conversions?account_id=500928401>"],
      "targeting": { "include": [ { "audienceMatchingSegments": ["urn:li:adSegment:<id from .../linkedin-ads/audiences?account_id=500928401>"] } ] }
  } } }
```

#### LinkedInConfig objective (`linkedInConfig.objective`, #582)

The campaign's optimisation goal, so a caller can offer LinkedIn's **Website conversions** objective
with **Maximum delivery** (automatic bidding). Optional; exact lowercase strings.

```jsonc
// Website conversions, Maximum delivery (automatic): needs at least one conversion rule
"linkedInConfig": { "objective": "conversions", "conversions": ["104012"], ... }
// Website conversions, manual bid (same create as `bidding` manual without `objective`)
"linkedInConfig": { "objective": "conversions", "bidding": {"strategy": "manual", "bidAmount": 4.5}, ... }
// Website visits, automatic (same create as omitting both)
"linkedInConfig": { "objective": "traffic", ... }
// Website visits, manual bid (#675; needs LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED)
"linkedInConfig": { "objective": "traffic", "bidding": {"strategy": "manual", "bidAmount": 45}, ... }
```

| `objective` | `bidding` | `objectiveType` | `optimizationTargetType` | `costType` | `unitCost` | name segment | needs `conversions` |
| --- | --- | --- | --- | --- | --- | --- | --- |
| omitted / `traffic` | automatic (default) | `WEBSITE_VISIT` | `MAX_CLICK` | `CPM` | — | `Traffic` | no |
| `conversions` | automatic (default) | `WEBSITE_CONVERSION` | `MAX_CONVERSION` | `CPM` | — | `Conversions` | **yes** |
| omitted / `conversions` | manual | `WEBSITE_CONVERSION` | `NONE` | `CPC` | bid (USD) | `Conversions` | no |
| `traffic` | manual, `LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` on (#675) | `WEBSITE_VISIT` | `NONE` | `CPC` | bid (USD) | `Traffic` | no |
| `traffic` | manual, flag off (the default) | refused `400` | | | | | |
| `lead_generation` (#664) | automatic (default) | `LEAD_GENERATION` | `MAX_LEAD` | `CPM` | — | `Leads` | no (needs `leadGenForm`) |
| `lead_generation` | manual | refused `400` | | | | | |
| `engagement` (#836), image, video or carousel | automatic (default) | `ENGAGEMENT` | `MAX_CLICK` | `CPM` | — | `Engagement` | no |
| `engagement` with a manual bid, `targetAmount`, or `format: "text"` / `"boost"` / `"document"` | | refused `400` | | | | | |
| omitted, with `format: "document"` (#665) | automatic (default) | `ENGAGEMENT` | `MAX_REACH` | `CPM` | — | `Engagement` | no |
| `traffic` / `conversions` with `format: "document"`, or a manual bid | | refused `400` | | | | | |

The rows above `format: "document"` describe every other format; a document create takes only an
omitted objective (ENGAGEMENT) or `lead_generation` with a form (see LinkedInConfig document ads).

`engagement` (#836) is LinkedIn's Engagement objective for image, video and carousel ads, with its
"Engagement clicks" goal: "Campaign Objectives", Campaign Objective API Mapping, Engagement
(li-lms-2026-11) lists Image, Carousel and Video with optimization goal Engagement clicks, MAX
bidding `MAX_CLICK`, "CPM if MAX CLICK"; "Ad Budget Type Allowable Combinations" lists `ENGAGEMENT`
for Standard, Carousel and Video with `MAX_CLICK` among its targets. LinkedIn also offers manual and
target-cost bidding under Engagement; neither is offered here until a probe has checked it.

LinkedIn rules, from li-lms-2026-02 (unchanged through li-lms-2026-10; the service pins `202611` since #639),
consulted 2026-11-13: "Ad Budget Type Allowable Combinations" — `WEBSITE_CONVERSION` allows `NONE`,
`ENHANCED_CONVERSION`, `MAX_CONVERSION`, and `MAX_CONVERSION` is an auto-bidding target allowed for
`WEBSITE_CONVERSION`; "for auto-bidding campaigns … the `costType` is always `CPM`". "Create and
Manage Campaigns" — row `STANDARD_UPDATE | AUTO | MAX_CONVERSION`: `costType` `CPM`, Bid Type `CPC`,
conversion tracking **Required**; "Campaigns optimizing for `MAX_CONVERSION` must have a conversion
associated with it to be activated. Campaigns of this type should be created and then associated
with a conversion before activating."

**No conversion attached (decision #582)**: automatic `conversions` without a non-empty
`linkedInConfig.conversions` is refused with a synchronous `400` — this service does not create a
campaign LinkedIn would never let it activate. The campaign is created `PAUSED` and the
conversions are associated right after it (see LinkedInConfig conversions), which is LinkedIn's
documented order. So this choice inherits the conversions gates: `LINKEDIN_ADS_CONVERSIONS_ENABLED`
(the `400` names it when it is off) and `global_marketing_ops` (`403`). If an association then
fails, the row is `created_degraded` with a step to associate the conversion in Campaign Manager
before activating; LinkedIn refuses to activate the campaign until then. Manual `conversions`
needs no conversion, as the manual create never did.

Also refused with a synchronous `400 invalid campaign config: linkedInConfig.objective …`: an
explicit `null`, `""`, a non-string, any other value or casing (`"Conversions"`, `"leads"`), and
`traffic` with manual bidding while `LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` is not exactly
`"true"` (`linkedInConfig.objective "traffic" is offered with automatic bidding only; a manual bid
is created under the website conversions objective, so choose objective "conversions" (or omit it)
for manual bidding`).

**Manual website visits (#675)**, behind `LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` (off by
default): `traffic` with a manual bid creates `WEBSITE_VISIT`, `costType` `CPC`,
`optimizationTargetType` `NONE` and the bid as `unitCost` — the manual create's fields under the
Website visits objective, which "Ad Budget Type Allowable Combinations" allows (`WEBSITE_VISIT`:
`NONE`, …), and the setup of LF's KubeCon NA 2026 Text Ads campaign (894070046). `NONE` is
LinkedIn's manual mode, as on the manual conversions create. It is named `Traffic`, works for Text
Ads too, and the bid lever re-bids it like any manual campaign. Because automatic and manual
traffic share the `Traffic` name, the create's by-name reuse compares the bidding mode under
`WEBSITE_VISIT` too: a same-name campaign of the other mode is never reused, and one that reports
no `optimizationTargetType` is reused by neither a manual nor an automatic create — it could bid
either way, whatever `costType` or `unitCost` it reports, so the create aborts and names it to
check in Campaign Manager. The settings readback's
`objective_type` for a manual row is `WEBSITE_VISIT` when the create recorded it (with target
`NONE`). Not yet probed
live from this service.

Bid updates: an automatic `conversions` campaign has no manual bid, so `PATCH .../bid` answers
`409`, as for `MAX_CLICK`. Name reuse: both `conversions` shapes are named `Conversions`, so the
create's by-name reuse also compares the bidding mode — a same-name campaign reporting a manual
`optimizationTargetType` (`NONE`, `ENHANCED_CONVERSION`) is never reused for `MAX_CONVERSION`, nor
the reverse, and a same-name `WEBSITE_CONVERSION` campaign that reports no `optimizationTargetType`
is not reused for `MAX_CONVERSION` either (the create aborts; a manual create still reuses it). The settings readback's `objective_type` reads the
`objectiveType` the create recorded in the campaign's result (automatic + `conversions` →
`WEBSITE_CONVERSION`, `lead_generation` → `LEAD_GENERATION`, a `format: "document"` create with no objective →
`ENGAGEMENT` (#665), otherwise `WEBSITE_VISIT`; manual → `WEBSITE_CONVERSION`, or `WEBSITE_VISIT`
for manual `traffic`, #675), never the config snapshot, which a campaign
update can replace.

#### LinkedInConfig Audience Expansion and Audience Network (#667)

```
audienceExpansionEnabled?: boolean — OPTIONAL. Sent as the campaign's audienceExpansionEnabled.
                                     Omitted: not sent (LinkedIn's default, off).
offsiteDeliveryEnabled?: boolean   — OPTIONAL. Sent as the campaign's offsiteDeliveryEnabled
                                     (the LinkedIn Audience Network). Omitted: false, as every
                                     create has sent since #133.
```

Both are behind `LINKEDIN_ADS_DELIVERY_OPTIONS_ENABLED` (off by default). Refused with a
synchronous 400 before any job exists: either field, `false` included, while the flag is not
exactly `"true"`; a value that is not a JSON boolean (`null` reads as omitted); and
`offsiteDeliveryEnabled: true` with `format: "text"`, because the Audience Network serves
Sponsored Content only. Dispatch repeats every check and the client checks the format rule
again, so a refused value creates nothing. They are written only into a campaign the create
makes: a campaign reused by name keeps its own settings, and the result carries a warning step.
The settings readback reports both upstream-only (`audience_expansion_enabled`,
`offsite_delivery_enabled`). Not yet sent as `true` to a live account; the probe is in the PR.

#### LinkedInConfig creative rotation (#963)

```
creativeSelection?: "OPTIMIZED" | "ROUND_ROBIN" — OPTIONAL. Sent as the campaign's
                                     creativeSelection: OPTIMIZED shows the best-performing
                                     creatives more, ROUND_ROBIN rotates them evenly.
                                     Omitted (null or "" too): not sent (LinkedIn's default,
                                     OPTIMIZED).
```

Behind `LINKEDIN_ADS_CREATIVE_ROTATION_ENABLED` (off by default). Refused with a synchronous 400
before any job exists: any value while the flag is not exactly `"true"`; a value that is not a
JSON string; and any other value (the spelling is exact). LinkedIn (li-lms-2026-11) refuses
OPTIMIZED only on Message, Conversation and Connected TV campaigns, none of which this service
creates, so no format or objective is refused. Dispatch repeats every check and the client checks
the value again, so a refused value creates nothing. It is written only into a campaign the
create makes: a campaign reused by name keeps its own rotation, and the result carries a warning
step.

#### LinkedInConfig chosen campaign group (#1066)

`campaignGroupId?: string` is an existing campaign group of the ad account (its id, or
`urn:li:sponsoredCampaignGroup:<id>`) the campaign is created in instead of the event's own group.
Requires `global_marketing_ops` (403), like `leadGenForm`.
Behind `LINKEDIN_ADS_CAMPAIGN_GROUP_SELECTION_ENABLED` (off: a synchronous `400` naming the flag;
so is a non-string or malformed value). Before anything is created the group is read and refused
if it is not in the account, is not ACTIVE, PAUSED or DRAFT, or starts after the campaign. Its end
is then checked and widened like a reused event group's, daily-capped guards included. The
campaign name ends with the brief's short id, so another brief's campaign in that group is never
reused. Omitted, the event's group is found or created as before.

#### LinkedInConfig brand awareness objective (#983)

```
objective: "brand_awareness"           — BRAND_AWARENESS, costType CPM, automatic only. Name segment Awareness.
awarenessGoal: "reach" | "impressions" — REQUIRED with brand_awareness: MAX_REACH or MAX_IMPRESSION.
                                         Refused with any other objective.
```

Behind `LINKEDIN_ADS_BRAND_AWARENESS_ENABLED` (off by default). Synchronous 400 before any job:
either field while the flag is off; a missing or misspelled goal; a non-string goal; carousel with
`reach`; text, document or boost; a manual bid or `targetAmount`. Not yet sent to a live account
(probe on #983).

#### LinkedInConfig video views objective (#1000)

```
objective: "video_views" — VIDEO_VIEW / MAX_VIDEO_VIEW, costType CPV, automatic only. Video creates
                           only (every variant a videoAssetId). Name segment Video Views.
```

Behind `LINKEDIN_ADS_VIDEO_VIEWS_ENABLED` (off by default). Synchronous 400 before any job: the
objective while the flag is off; an image, carousel, text, document or boost create; a manual bid
or `targetAmount`. Not yet sent to a live account (probe on #1000).

#### LinkedInConfig bidding options (#1014)

```
manualCostType?: "CPM"            — with strategy manual + bidAmount: costType CPM, NONE, unitCost = bid.
                                     Objective traffic or conversions (or omitted); not text or document.
costCapUsd?: number               — USD, whole cents, > 0, automatic only: CAP_COST_AND_MAXIMIZE_CLICKS
                                     (traffic, image/video/carousel engagement), _IMPRESSIONS (brand
                                     awareness, goal impressions), _VIDEO_VIEWS (video views); costType
                                     CPM, unitCost = cap.
leadOptimization?: "qualified_leads" — always refused (MAX_QUALIFIED_LEAD setup cannot be checked).
```

Behind `LINKEDIN_ADS_BID_OPTIONS_ENABLED` (off by default). Synchronous 400 before any job: any of
them while the flag is off; a wrong JSON type or null; `costCapUsd` with a manual bid, with
`targetAmount`, under conversions, lead generation, a document or brand awareness goal reach;
`manualCostType` without a manual bid or under another objective. Every create, these or not, is
checked against LinkedIn's allowable objective and optimization-target combinations, and a manual,
target cost or cost cap plan needs a unitCost above zero, before any request. Not yet sent to a live
account (probe on #1014).

#### LinkedInConfig targeting: age, gender and years of experience (#975)

```
targeting.include[] / targeting.exclude may also name, at create only:
  ageRanges               — urn:li:ageRange:(18,24), (25,34), (35,54) or (55,2147483647). Include only.
  genders                 — urn:li:gender:FEMALE or urn:li:gender:MALE. Include only.
  yearsOfExperienceRanges — at most 2 of urn:li:yearsOfExperience:1 to :12. One value is a lower
                            limit with no upper limit; two different values set a lower and an
                            upper limit, sent lowest first.
```

Behind `LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED` (off by default). While the flag is not exactly
`"true"`, a create naming any of them, under include or exclude, is refused with a synchronous 400
before any job exists; Dispatch repeats the check. Values outside the fixed sets, ageRanges or genders
under exclude, more than two yearsOfExperienceRanges values, and a repeated one, are refused the same way. The
targeting update lever (`PATCH .../targeting`) does not accept them: there they are unknown facets,
as before, and the targeting read reports a campaign carrying any of them as not editable, saying
why. Values follow LinkedIn's "Targeting Criteria Facet URNs"; not yet sent to a live account.

```
targeting.include[] / targeting.exclude may also name, at create and on PATCH .../targeting (#1015):
  schools, employersPast, followedCompanies — urn:li:organization:<id>
  degrees                                  — urn:li:degree:<id>
  fieldsOfStudy                            — urn:li:fieldOfStudy:<id>
  titlesPast                               — urn:li:title:<id>
```

Behind `LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED` (off by default). While it is not exactly
`"true"`, a create or an update naming any of them is refused with a 400 before anything is sent,
and the targeting read reports a campaign carrying any of them as not editable. Included
`titlesPast` and `employersPast` follow the `titles` and `employers` combination rules. The
typeahead (`facet=`) serves all six whatever the flag. Not yet sent to a live account.

```
targeting.include[] / targeting.exclude may also name, at create and on PATCH .../targeting (#1047):
  memberBehaviors — urn:li:memberBehavior:<id>
  buyerGroups     — urn:li:standardizedProductCategory:<id>
  companyCategory — urn:li:organizationRankingList:<id>
  growthRate      — urn:li:growthRate:(-2147483647,0) | (0,3) | (3,10) | (10,20) | (20,2147483647)
```

Behind `LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED` (off by default), with the same refusals and
read rule as the #1015 facets. `GET .../linkedin-ads/targeting-entities?facet=<one of the four>`
lists the whole facet from LinkedIn's `q=adTargetingFacet` finder whatever the flag; `query` is
optional for these four and filters the cached list by name. `revenue` is not accepted yet (no
documented value shape). Not yet sent to a live account.

#### LinkedInConfig Lead Gen Form campaigns (#664)

```
objective: "lead_generation"   — a LEAD_GENERATION campaign optimising for leads (MAX_LEAD, costType
                                 CPM). Automatic bidding only: a manual bid is refused.
leadGenForm: string            — REQUIRED with "lead_generation". The Lead Gen Form's numeric id, or
                                 urn:li:adForm:<id>; the form is built in Campaign Manager on the
                                 create's ad account (GET .../linkedin-ads/lead-forms lists them).
leadGenCallToAction?: string   — OPTIONAL button label, default REGISTER: APPLY, DOWNLOAD,
                                 VIEW_QUOTE, LEARN_MORE, SIGN_UP, SUBSCRIBE, REGISTER, REQUEST_DEMO,
                                 JOIN, ATTEND, UNLOCK_FULL_DOCUMENT, SHOP_NOW, BUY_NOW, SEE_MORE.
                                 On a format "document" create with
                                 LINKEDIN_ADS_GATED_DOCUMENT_CTA_ENABLED exactly "true" (#886) the
                                 button is always UNLOCK_FULL_DOCUMENT and this label is not sent.
```

Every creative is created DRAFT with `leadgenCallToAction: {destination: "urn:li:adForm:<id>",
label}`, so its button opens the form; the dark post itself is unchanged. All three are behind
`LINKEDIN_ADS_LEAD_GEN_ENABLED` (off by default), and `leadGenForm` names a resource of the ad
account, so it requires `global_marketing_ops` like `conversions`. Refused with a synchronous 400
before any job exists: any of them while the flag is not exactly `"true"`; `lead_generation`
without `leadGenForm`, or `leadGenForm`/`leadGenCallToAction` without it; a manual bid; a
`leadGenForm` or `leadGenCallToAction` that is not a JSON string; an id that is not a canonical
positive integer; an unknown label; `format: "text"`, `"carousel"` or `"boost"` (a `"document"` create may be lead generation, #665); `offsiteDeliveryEnabled: true` (LinkedIn:
"You cannot set offsiteDeliveryEnabled to True when using Lead Gen"); and a
`variants[].callToAction` (on a lead gen creative the form's button is the call to action).
Dispatch repeats every check, and the client then reads the form (`GET /rest/leadForms/{id}`)
before the campaign group exists: a form another owner holds, an archived one, or one LinkedIn
answers 404 for fails the job with nothing created (any other read failure, a 403 included, fails it too, as an upstream error). The campaign name's Objective segment is
`Leads`, and the settings readback compares `objective_type` against the recorded
`LEAD_GENERATION`. Not yet created on a live account; the paused probe is in the PR.

#### LinkedInConfig daily cap (`linkedInConfig.dailyCapUsd`, #584)

LF often runs a LinkedIn ad set with a lifetime budget AND a daily cap (Open Source Summit Japan
2026: a $1,000 lifetime budget with a $20 daily cap). LinkedIn takes both on one campaign.

```
budgetUsd: number                — the budget, as before. With lifetimeBudget, the total.
lifetimeBudget?: boolean         — true → budgetUsd is a lifetime total (totalBudget);
                                  false/absent → budgetUsd is the daily amount (dailyBudget).
dailyCapUsd?: number             — OPTIONAL daily spending cap beside a LIFETIME budget, in USD.
                                  Sent as the campaign's dailyBudget next to its totalBudget,
                                  on LinkedIn's continuous schedule: the campaign gets a start
                                  and NO end, and the event's campaign group carries the end.
                                  Refused with a synchronous 400 before any job exists when it:
                                  - is set without lifetimeBudget: true (on a daily budget,
                                    budgetUsd already is the daily amount);
                                  - is not a JSON number (a string or an explicit null);
                                  - breaks a daily-budget rule: not finite, not above zero
                                    (an explicit 0 included), or under LinkedIn's $10 daily
                                    minimum, checked at two-decimal wire precision;
                                  - is more than the lifetime total.
                                  Dispatch repeats every check, and the client checks again
                                  before the campaign group is created, so a refused cap creates
                                  nothing. Omitted: a lifetime budget with no cap, as before.
```

- **Schedule.** LinkedIn documents both budgets together only as "a Daily Budget and a Total
  Budget with a Continuous Schedule" (Lifetime Pacing), so a capped campaign is sent with
  `runSchedule.start` and no `end`. The end date moves to the campaign group, and LinkedIn stops
  the campaign when the group ends. A campaign without a cap keeps its own end, as before.
- **Shared campaign group.** The group is shared by every campaign of the event, so two guards
  keep a capped campaign ending on its own end date. Each refuses the create
  before anything is written, and the reason is the platform's error in the job result:
  - a capped create that reuses a group ending LATER than the campaign, or never, is refused
    ("Set the campaign group's end to … in Campaign Manager, or drop dailyCapUsd"). A group
    ending earlier is widened to exactly the campaign's end;
  - any create that would widen a group holding a capped campaign (both budgets, no end, not
    cancelled or removed) is refused, because widening the group would extend that campaign.
    The check is one `adCampaigns` search of the group, made only when a widening write is about
    to happen; a failed search is an error, with nothing written.

  The search only sees campaigns that already exist, so creates of one event hold the group
  from its find-or-create through the campaign POST, one at a time, within a service process.
  NOT guarded: a create on another replica landing in that window (LFXV2-2665), and a hand
  edit of the group's end in Campaign Manager.
- **Monitor.** The account monitor paces a capped campaign with no end against
  min(cap × window days, what remains of the total when the window opens), not the total
  spread over the flight to date. What remains comes from one more analytics read of the
  spend before the window. If that read fails, the whole total is used. A campaign whose
  total was spent before the window has unknown pacing.
- **Not yet verified live.** The two-field shape and the continuous schedule follow LinkedIn's
  documentation. The first live LinkedIn create (cs#579) will confirm them.
- **Recorded:** the campaign row records the lifetime total as its budget, and the config
  snapshot carries `dailyCapUsd`.
- **Readback:** the settings readback reports such a campaign's budget fields `unknown`, because
  one recorded amount cannot describe two upstream amounts. Its `end_date` is `unknown` too: the
  campaign has no end of its own.
- **Editing** (`PATCH .../budget`): a `lifetime` amount change writes `totalBudget` alone and
  leaves the cap in force. It is refused (400) when the new total is below the cap. A `daily`
  change is 409: change the cap in LinkedIn Campaign Manager.

#### LinkedInConfig text ads (`linkedInConfig.format: "text"`, #586)

An opt-in TEXT_AD campaign — LinkedIn Text Ads, the headline-plus-description ads on the right
rail (and top banner) of LinkedIn desktop pages — behind `LINKEDIN_ADS_TEXT_ADS_ENABLED` (off by
default; while off, `format: "text"` is a synchronous `400` naming the flag). Omitted `format`, or
`"single_image"`, is the single-image/article Sponsored Content create, unchanged.

```jsonc
"linkedInConfig": {
  "format": "text",
  "bidding": { "strategy": "manual", "bidAmount": 5.04 },   // REQUIRED: Text Ads have no automated bidding
  "textAds": [                                              // 1-100, replaces variants
    { "headline": "KubeCon NA 2099",                        // required, at most 25 characters
      "description": "Join cloud native engineers in Atlanta.",  // required, at most 75 characters
      "imageAssetId": "<brief creative asset id>" },        // optional: 100x100 PNG/JPEG, <= 2 MB
    { "headline": "KubeCon NA 2099", "description": "Early pricing ends Friday.",
      "imageUrn": "urn:li:image:C4E22AQGX" }                // optional existing image; not with imageAssetId
  ],
  "budgetUsd": 100, "startDate": "2099-01-01", "endDate": "2099-02-01",
  "geoTargets": [ ... ], "targetingProfile": "...", "targeting": { ... }, "conversions": [ ... ]
}
```

The campaign is `type: TEXT_AD` on the manual plan — objectiveType `WEBSITE_CONVERSION`,
costType `CPC`, optimizationTargetType `NONE`, unitCost = `bidAmount` — the only bidding LinkedIn
offers Text Ads for Website conversions (with `objective: "traffic"` and
`LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` on, #675, objectiveType `WEBSITE_VISIT` instead, named
`Traffic`); `offsiteDeliveryEnabled` stays `false`. Its name's Ad
Format segment is `Text` (`Events | <event> | <region> | Conversions | <targeting> | Text |
<project> | <funnel>`), so it never shares a name — and the by-name reuse lookup — with a
single-image campaign of the same event; a same-name campaign of the other type is refused rather
than reused. Each text ad is one DRAFT creative, with no dark post:

```
POST /rest/adAccounts/<acct>/creatives
{"campaign":"urn:li:sponsoredCampaign:<c>","intendedStatus":"DRAFT","name":"<event> | text-<n>",
 "content":{"textAd":{"headline":"…","description":"…","landingPage":"<registration URL + UTMs>","image":"urn:li:image:…"}}}
```

The landing page is the brief's registration URL with ad `n`'s UTM parameters, as a single-image
variant's article link. Headline and description are trimmed and dash-normalised as variant copy
is, then counted in characters; over-long copy is refused, never truncated. A stored image is
uploaded through the Images API exactly as a variant's, after the campaign exists and before the
first creative. Targeting, conversions, budget, schedule, the monitor, metrics, pause/resume (the
creatives finder discovers text ads like any creative) and the bid and budget levers work on a
text campaign as on a single-image one.

Refused with a synchronous `400 invalid campaign config: linkedInConfig: …` before any job exists:
a `format` other than `"single_image"`, `"text"`, `"carousel"`, `"document"` or `"boost"` (or not a string); `textAds` without
`format: "text"`; `format: "text"` with automatic or omitted bidding, with `variants`, with no
`textAds` or more than 100; a `textAds` that is not an array of objects whose fields are the four
strings above (`null`, a number, an unknown key such as a misspelled `description`); a headline or
description missing, blank or dash-only after normalisation, or over 25 / 75 characters; a
malformed `imageUrn`; both image fields; `objective: "traffic"` while
`LINKEDIN_ADS_TRAFFIC_MANUAL_BID_ENABLED` is off (a text create is manual; with the flag on, #675,
it is a `WEBSITE_VISIT` / `CPC` / `NONE` Text Ads campaign named `Traffic`). A stored image that is not a 100x100 PNG/JPEG of at most
2 MB fails the job before anything is created.

#### LinkedInConfig carousel ads (`linkedInConfig.format: "carousel"`, #665)

An opt-in CAROUSEL Sponsored Content campaign — one sponsored post of 2 to 10 swipeable image
cards, each with its own headline and landing page — behind `LINKEDIN_ADS_CAROUSEL_ENABLED` (off by
default; while off, `format: "carousel"` is a synchronous `400` naming the flag). Omitted `format`
is the single-image create, unchanged.

```jsonc
"linkedInConfig": {
  "format": "carousel",
  "carouselIntroText": "Meet the KubeCon 2099 keynote speakers",  // required, at most 255 characters
  "carouselCards": [                                              // 2-10, replaces variants
    { "imageAssetId": "<brief creative asset id>",                // required: square PNG/JPEG, <= 10 MB, <= 4320x4320
      "headline": "Keynote: Jane Doe" },                          // required, at most 45 characters
    { "imageAssetId": "<brief creative asset id>", "headline": "Panel: Platform teams",
      "destinationUrl": "https://events.example.org/schedule" }    // optional, default the registration URL
  ],
  "budgetUsd": 100, "startDate": "2099-01-01", "endDate": "2099-02-01",
  "geoTargets": [ ... ], "targetingProfile": "...", "bidding": { ... }, "objective": "...", "conversions": [ ... ]
}
```

The campaign is `type: SPONSORED_UPDATES`, `format: CAROUSEL`, with the bidding, objective and
delivery options every other create gets (automatic `WEBSITE_VISIT` / `MAX_CLICK`, `conversions`,
manual; `offsiteDeliveryEnabled` `false` unless chosen). Its name's Ad Format segment is
`Carousel`, so it never shares a name with a single-image, text or video campaign of the event; a
same-name campaign of another format is refused rather than reused. Each card image is uploaded
once through the Images API after the campaign exists, then ONE dark post and ONE DRAFT creative:

```
POST /rest/posts
{"author":"urn:li:organization:<org>","commentary":"<carouselIntroText>","visibility":"PUBLIC",
 "distribution":{"feedDistribution":"NONE",...},"lifecycleState":"PUBLISHED","adContext":{"dscAdAccount":"..."},
 "content":{"carousel":{"cards":[{"media":{"id":"urn:li:image:…","title":"<headline>"},"landingPage":"<destination + UTMs, utm_content=card-1>"}, …]}},
 "contentLandingPage":"<card 1's landing page>"}
POST /rest/adAccounts/<acct>/creatives
{"campaign":"urn:li:sponsoredCampaign:<c>","intendedStatus":"DRAFT","name":"<event> | carousel-1","content":{"reference":"<post urn>"}}
```

Each card's landing page is its `destinationUrl` (or the brief's registration URL) with the
create's UTM parameters and `utm_content=card-<k>`, `k` the card's 1-based position, so each card
is attributed on its own. The config snapshot keeps each card's canonical asset id and headline,
and only the scheme and host of its `destinationUrl`.

Refused with a synchronous `400 invalid campaign config: linkedInConfig: …` before any job exists:
`carouselCards` or `carouselIntroText` without `format: "carousel"`; `format: "carousel"` with
`variants` or `textAds`; fewer than 2 or more than 10 cards; a `carouselCards` that is not an
array of objects whose fields are the three strings above (`null`, a number, an unknown key), or a
`carouselIntroText` that is not a string; a card without a uuid `imageAssetId`; a headline or the
intro text blank or dash-only after normalisation, or over 45 / 255 characters (refused, never
truncated); a `destinationUrl` that is not an absolute `http(s)` URL, carries userinfo or a
malformed query, or is over 2,000 characters; and `objective: "lead_generation"` (a lead gen
carousel is not built yet); and a card image whose recorded dimensions are not exactly square
(1:1; decision 2026-11-25, LinkedIn recommends 1:1 and documents no tolerance). An asset that does
not exist for the brief, is a video, or is not a square PNG/JPEG within the limits above (checked
from the image itself when no dimensions are recorded) fails the job before anything is created;
so does a tagged landing page over 2,000 characters.

**Probe before enabling (owed):** one paused create in the shared ad account with two cards;
confirm the campaign is accepted with `format: CAROUSEL`, the post with `content.carousel` and
`contentLandingPage`, and the creative referencing it; then archive it.

#### LinkedInConfig document ads (`linkedInConfig.format: "document"`, #665)

An opt-in LinkedIn document ad — a PDF (a sponsor prospectus, a report) members page through in
the feed — behind `LINKEDIN_ADS_DOCUMENT_ENABLED` (off by default; while off, `format: "document"`
is a synchronous `400` naming the flag). The PDF is a stored creative asset uploaded with
`content_type: "application/pdf"` (see the upload's structural check).

```jsonc
"linkedInConfig": {
  "format": "document",
  "documentAssetId": "<brief creative asset id>",   // required: a stored PDF
  "documentTitle": "KubeCon 2099 sponsor prospectus", // required, at most 70 characters
  "documentIntroText": "Sponsor KubeCon 2099",        // required, at most 600 characters
  // optional: "objective": "lead_generation", "leadGenForm": "<form id>" — a gated document
  "budgetUsd": 100, "startDate": "2099-01-01", "endDate": "2099-02-01",
  "geoTargets": [ ... ], "targetingProfile": "..."
}
```

**Objective (decision 2026-11-25):** a document create is **ENGAGEMENT** by default (automatic
bidding, `optimizationTargetType: MAX_REACH`, `costType: CPM`, name segment `Engagement`) — the
Campaign Objectives row LinkedIn lists for documents. With `objective: "lead_generation"` and a
`leadGenForm` (behind `LINKEDIN_ADS_LEAD_GEN_ENABLED`, `global_marketing_ops`) it is a gated
document: `LEAD_GENERATION` / `MAX_LEAD`, the form on the creative. `"traffic"` and
`"conversions"` are refused: LinkedIn offers document ads neither. Bidding is automatic only.

The campaign is `SPONSORED_UPDATES`, created **without** `format` (LinkedIn documents no campaign
format for documents and takes it from the first creative); its name's Ad Format segment is
`Document`. After the campaign exists the PDF is uploaded once through the Documents API, then ONE
dark post and ONE DRAFT creative:

```
POST /rest/documents?action=initializeUpload  {"initializeUploadRequest":{"owner":"urn:li:organization:<org>"}}
PUT  <uploadUrl>  (the PDF, application/pdf)
GET  /rest/documents/<urn>  until AVAILABLE (shared 60 s wait)
POST /rest/posts  {..."commentary":"<documentIntroText>","content":{"media":{"title":"<documentTitle>","id":"urn:li:document:…"}}}
POST /rest/adAccounts/<acct>/creatives  {"campaign":…,"intendedStatus":"DRAFT","name":"<event> | document-1","content":{"documentAd":{"reference":"<post urn>"}}[,"leadgenCallToAction":{…}]}
```

Unlike every other creative, a document creative nests the post under `content.documentAd`
(LinkedIn's Document Ads API). `gatedLeadgenPreviewPageCount` is not sent, so a gated document gets
LinkedIn's default preview. A document has no landing page, so no UTM parameters are sent and the brief needs no registration
URL (every other format still requires one). The minted URN is recorded on the
result (`documentUrns`); a failure after the campaign exists leaves it `created_degraded` with the
claim retained. The snapshot keeps the canonical `documentAssetId` (so the asset-deletion guard
sees it) and the title and intro text redacted like other copy.

Refused with a synchronous `400 invalid campaign config: linkedInConfig: …` before any job exists:
`documentAssetId`, `documentTitle` or `documentIntroText` without `format: "document"` (or not a
string); `format: "document"` with `variants`, `textAds` or `carouselCards`; `objective`
`"traffic"` or `"conversions"`; a manual bid; a `documentAssetId` that is not a uuid; a title or
intro text blank, dash-only, or over 70 / 600 characters. An asset that does not exist for the
brief or is not a PDF fails the job before anything is created. The 300-page limit is LinkedIn's to
judge (a document it cannot use ends `PROCESSING_FAILED` before any post).

**Probe before enabling (owed):** one paused engagement create and one gated (lead gen) create in
the shared ad account with a stored PDF; confirm the campaign is accepted without `format` under
`ENGAGEMENT` / `MAX_REACH`, the Documents API upload reaches AVAILABLE, the post accepts
`content.media` with the document URN, and the creative (with `leadgenCallToAction` on the gated
one) references it; confirm whether LinkedIn needs a preview page count for a gated document; then
archive both.

#### LinkedInConfig boost an existing post (`linkedInConfig.format: "boost"`, #673)

An opt-in create that sponsors a post the organization already published, instead of a dark post
per variant, behind `LINKEDIN_ADS_BOOST_POST_ENABLED` (off by default; while off,
`format: "boost"` is a synchronous `400` naming the flag).

```jsonc
"linkedInConfig": {
  "format": "boost",
  "boostPost": "urn:li:share:7001",   // REQUIRED: exactly urn:li:share:<digits> or urn:li:ugcPost:<digits>
  "budgetUsd": 100, "startDate": "2099-01-01", "endDate": "2099-02-01",
  "geoTargets": [ ... ], "targetingProfile": "...", "targeting": { ... },
  "bidding": { ... }, "objective": "...", "conversions": [ ... ]   // as for any create
}
```

The campaign group and the SPONSORED_UPDATES campaign are the ordinary ones: bidding, objective,
targeting, conversions, budget and schedule work exactly as for a single-image create. The
campaign name's Ad Format segment is `Boost` (`Events | <event> | <region> | <objective> |
<targeting> | Boost | <project> | <funnel>`), so a boost never shares a name, or the by-name reuse,
with a dark-post campaign. A video post read before the create gets `Boost Motion` instead: its
campaign is `SINGLE_VIDEO`, and LinkedIn mixes video and non-video creatives on no campaign, so the
two kinds never meet by name. Without the post read the media type is unknown and the segment stays
`Boost`; a same-name campaign LinkedIn reports as `SINGLE_VIDEO` is then refused by the reuse check
before anything is posted. No dark post is authored; the campaign gets ONE DRAFT creative:

```
POST /rest/adAccounts/<acct>/creatives
{"campaign":"urn:li:sponsoredCampaign:<c>","intendedStatus":"DRAFT","name":"<event> | boost <post id>",
 "content":{"reference":"urn:li:share:7001"}}
```

**Before the campaign group is created**, the job reads the post once
(`GET /rest/posts/{percent-encoded URN}`, Posts API) and refuses it, with nothing created, unless:

- `id` is the requested URN;
- `author` is the organization the ad account serves (`urn:li:organization:<connection org>`);
- `lifecycleState` is `PUBLISHED`;
- `visibility` is `PUBLIC` (LinkedIn's `UGC_INVALID_VISIBILITY_SETTING`);
- it has no `reshareContext` (LinkedIn's `UGC_RESHARE_CANNOT_BE_SPONSORED`);
- `distribution.feedDistribution` is `MAIN_FEED` — an organic post, not a dark post (`NONE`);
- its content is text only, an `article`, or `media` with one `urn:li:image:` or `urn:li:video:`.
  Poll, multi-image and celebration posts are refused because LinkedIn does not sponsor them, and
  documents, carousels and other content because this service does not build them yet. A video
  post's campaign is created with `format: SINGLE_VIDEO`, which LinkedIn requires on a video
  campaign; otherwise no campaign `format` is sent.

A 404 is refused as "not found". A 401 is the connection's expiry. Any other read failure but a
403 fails the job with nothing created, and a retry reads again. These refusals fail the job, not
the request: the post is read by the job, not by the synchronous check.

A 403 on the read means the connection cannot read posts (its token lacks
`r_organization_social`), not that the post is ineligible. The checks above are then skipped
(logged, and a result step says so), no campaign `format` is sent (LinkedIn infers it from the
creative), and the group, PAUSED campaign and creative are created, letting LinkedIn decide. The
job then reads the creative back (`GET /rest/adAccounts/<acct>/creatives/<urn>`, which answers
`content.standardUpdateAd.contentAuthor` and `.reference`) and, unless it sponsors the requested post
and the post's author is the account's organization, deletes the DRAFT creative (`DELETE` on the
same path, on a context detached from the job's so a cancelled job still cleans up; a DRAFT cannot
be archived) and fails the job. The answer's `id` must be the creative asked for; a failed read, an
untrusted answer or an answer about another creative means the creative could not be checked, and
is handled the same way, with the read's own error (a 401 stays the connection's expiry), never as an
ineligible post.

Which state the row is left in follows the dispatcher's rule: no result only when the job changed
nothing on LinkedIn (the claim is released and a retry repeats the step), a partial whenever it did
(the claim is kept). So a creative the job posted that fails, or cannot be checked, leaves the row
`pending` with the campaign id kept (result `boostCreativeUnverified`), as for targeting not
applied: a retry answers "reconciliation required" rather than posting and deleting another
creative. The exception is a creative that could not be checked and was deleted again in a campaign
the job did not create: nothing remains, so there is no result and a retry checks again.

On every campaign found by name, whether or not the post was read, every creative it already holds
is checked for the author before one is added (one GET each; LinkedIn caps a campaign at 100), since a
boost of another post for the same event shares the campaign and activation flips every creative.
That listing must pass `identityjson`, as the post's lookup does. One that fails is named, never
deleted (it may be serving), nothing is posted, and the row is `pending`; a check that cannot finish
posts nothing and leaves no result. If LinkedIn refuses the creative, the row is `created_degraded` with the group and campaign, as for a
failed image creative; `UGC_FORBIDDEN` reads "LinkedIn refused to sponsor post X from ad account Y
(UGC_FORBIDDEN): the connection's LinkedIn member needs a sponsoring role (ADMINISTRATOR,
DIRECT_SPONSORED_CONTENT_POSTER or CONTENT_ADMIN) on the organization page that authored it", and
the reshare, visibility and feed-distribution `UGC_*` codes get their own sentences. Granting
`r_organization_social` is optional: it turns those post problems into refusals before anything
is created instead of a degraded create. One case is unverified: without the read, a video post's
campaign is not sent `format: SINGLE_VIDEO` (the post's media is unknown). The 2026-11-26 probe
covered a share only; until a video post is probed on this path, boost a video post only from a
connection whose token has `r_organization_social`.

On a campaign found by name (a retry), the creatives finder is asked for a creative of that
campaign already referencing the post (`contentReferences=List(<post>)`); one found is reused and
no second ad is created. The row's result records `boostedPostUrn`; its snapshot records `format`
and `boostPost`. The post's own links are not UTM-tagged: the registration URL is still required
by the create but reaches no creative. The monitor, metrics, pause/resume and the bid and budget
levers work on a boost campaign as on a single-image one.

Refused with a synchronous `400 invalid campaign config: linkedInConfig: …` before any job exists:
`format: "boost"` while the flag is off; `boostPost` without `format: "boost"`; `boostPost` that is
not a string (`null`, a number); `format: "boost"` with no or an empty `boostPost`, with a
`boostPost` that is not exactly a share or ugcPost URN (a feed URL, an `urn:li:activity:`, padding),
with `variants` or with `textAds`; with `carouselCards`, `carouselIntroText` or a document field
(each accepted only with its own format, #665); and with `objective: "lead_generation"` (a lead gen
boost is not built yet).

#### LinkedIn lifetime budget on a fixed schedule (#633)

LinkedIn spreads an uncapped lifetime budget (`lifetimeBudget: true`, no `dailyCapUsd`) over every
day of its fixed schedule and needs at least $10 a day. A smaller total creates a campaign that
cannot be activated (prod campaign 930195766: $100 over 31 days, $3.23/day). So the total must be
at least **max($100, $10 × flight days)**.

- **Days** run from the start date through the end date, inclusive, in UTC: the campaign's
  schedule is sent as 00:00 UTC of the start day and 23:59:59.999 UTC of the end day. A start
  that has already begun counts from the UTC day of now plus the start buffer (the instant sent
  to LinkedIn), so a request just before UTC midnight counts from tomorrow. 18 Nov–18 Dec is 31 days, so the minimum is $310.
- **Refused** with a synchronous 400 before any job exists. The sentence names the minimum
  for the given dates. The check uses the two-decimal wire value, so 309.996 ("310.00") passes.
  Dispatch and the client repeat the check before anything is created.
- **Editing** (`PATCH .../budget`): a `lifetime` amount change on a campaign whose schedule has
  an end is held to the same floor over its whole schedule (400).
- **Not affected:** a lifetime budget with a daily cap (#584). It runs on a continuous schedule
  and its cap is held to $10.

#### GoogleAdsConfig (the `googleAdsConfig` object)

Google Ads per-platform config. Which campaign is created depends on `channel`. The default
(`search`) is a PAUSED search campaign with an ad group + a Responsive Search Ad (GA-3), then
keyword/audience targeting attached to that ad group (GA-4) — without it, the ad group has zero
criteria and the campaign can never serve, even once a human enables it. `demand-gen` creates a
Demand Gen campaign with an ad group and (given `demandGenCreative` or `demandGenVideoCreative`)
one ad, or several given `demandGenAds` — or one ad group per `demandGenAdGroups` entry, each
with its own ad or ads; `performance-max`
creates a Performance Max campaign with NO ad group and NO ad at all — its creative is an ASSET
GROUP built from `performanceMaxCreative`; `video` CREATES NOTHING — the Google Ads API
supports fetching and reporting on Video campaigns but cannot create or mutate them, so a
`video` create is REFUSED before the first budget mutate rather than stranding a paid
budget at the campaign step (`adoptExisting` still works, and so does monitoring, because
only creation is impossible); `display` creates a DISPLAY campaign with NO channel
sub-type, an ad group of type `DISPLAY_STANDARD` targeted at the audiences named in
`audienceSegments`/`customAudiences`/`customAffinities`/`userInterests` (the first three
only where the deployment sets GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED), campaign-level
`excludedPlacements` and `excludedAudienceSegments` (the latter under the same flag), and
(given `displayCreative`) one
responsive display ad built from images this service fetches and uploads — or, given
`displayAdGroups`, several named ad groups, each with its own audiences and ad (#475). **Budget is in whole units of the ad ACCOUNT's
currency**, not USD — the service does no FX conversion (mirroring `metaConfig`).

Every field below is OPTIONAL except `budget`, and every one of them is additive: a config
that names none of them produces exactly the single-ad-group, single-ad campaign this
service created before they existed. Additive does NOT mean channel-independent — the
entries below marked SEARCH ONLY are REFUSED, not ignored, on any other `channel`. Each
entry states which channels accept it, because the channels do not refuse the same set:
`performance-max` takes proximity that `demand-gen` refuses, takes the sitelink, callout and
structured-snippet extensions at the campaign level (#461), takes device exclusions
(`bidModifier` 0) but refuses any other device modifier (#500), refuses gender exclusions, and
takes `excludedAgeRanges` only where GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED is exactly "true" (C10,
#1010; excluding every age range is refused); `demand-gen` takes languages on its ad group, ad schedules,
device exclusions and sitelinks at the campaign level (#474), refuses demographic
exclusions, and is the only channel that takes `demandGenAudience`. Each is validated
BEFORE the first budget mutate, so a refused value cannot strand a paid campaign — and the
same validation runs on the `adoptExisting` path, so a config is refused identically whether
it creates or adopts.

**Click tracking (#476, #828), on every channel and with no config field.** No campaign create
sets the campaign custom parameter `utmcampaign` that the account-level tracking template reads
as `utm_campaign={_utmcampaign}` (#476 set it; #828 removed it): every final URL already carries
its own `utm_campaign`, which comes first on a click, so the parameter only gave each click a
second, different `utm_campaign`. The template's key still appears, empty, after the final
URL's. An adopted campaign is not changed. The final URLs this service tags — the ad's, on Search each sitelink,
promotion and price-offering destination, and on Performance Max each sitelink destination
(#461) — carry `utm_source=google` and a per-channel
`utm_medium`: `paid-search` on Search, `display` on Demand Gen, Display and Video, and `cpc` on
Performance Max (it was `cpc` on every channel before). Both are set unconditionally,
replacing any `utm_source` or `utm_medium` the caller's URL carried. Since #736 they also
carry the request's top-level `hsToken` (else the brief's) as `utm_campaign`, written as sent
(encoded once) and replacing any `utm_campaign` the caller's URL carried; with no token
`utm_campaign` is the event slug, as before, and keeps a non-empty value the caller's URL
already has (an empty one is replaced, #828).
`utm_term` is the composed campaign name with each ` | ` as `_` and other whitespace as `-`,
lower-cased (LinkedIn's rule), and `utm_content` is `events-<event slug>-conv` on the ad and
`sitelink-`, `promotion-` or `price-<event slug>` on an extension; both keep a value the
caller's URL already has.

```
budget: number                  — Whole units of the account currency (e.g. 2500 = 2500 USD/JPY/…),
                                  applied as the campaign's DAILY budget. Must be a finite, POSITIVE
                                  number; NaN/Inf or a non-positive value is rejected by the client
                                  during dispatch (a pre-create job failure, since CreateCampaigns is
                                  async). Omitting it leaves the shell with no budget, which fails the
                                  platform job asynchronously — supply it explicitly.
channel?: string                — OPTIONAL which Google Ads campaign type to create: `search` (the
                                  default), `demand-gen`, `performance-max`, `video` or `display`. ABSENT
                                  MEANS `search`,
                                  deliberately: every caller predating this field omits it and means
                                  Search, so absence must not repoint them. An unrecognised value is
                                  REFUSED, never defaulted — defaulting a typo'd `demandgen` to Search
                                  would spend the Demand Gen budget on Search ads and report success.
                                  `video` is accepted and VALIDATED like any other channel but its
                                  CREATE is refused: Google cannot create Video campaigns. It remains a
                                  legal value because `adoptExisting` and monitoring do work on Video.
campaignName?: string           — OPTIONAL name in the marketing convention (#697), e.g. `Events |
                                  KubeCon + CloudNativeCon Europe 2027 | EMEA | Conversions | Prospecting |
                                  Search | CNCF | BoFU`. Caller-owned text: self-serve composes it, and the
                                  service does not check its segments (the foundation segment included)
                                  against the brief. When it is set, every name this create composes is
                                  built from it in place of the `LFX | <kind> | <project> | <event>` head:
                                  since #786, where the deployment sets
                                  GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED to exactly "true" (off by
                                  default until the label calls are probed; off, every name below,
                                  the campaign's included, keeps `| <suffix>` and no label is
                                  written, as before #786, but a create or adoptExisting whose bare
                                  `campaignName` is held by a live campaign is refused before any
                                  write, so turning the flag off never runs a second campaign), the campaign is `<campaignName>` exactly (the convention's 8
                                  segments, no suffix, and `utm_term` follows it), its budget
                                  `<campaignName> | <budget kind> | <suffix>` and the single Search ad group
                                  `<campaignName> | Ad Group | <suffix>`. The campaign's identity is a Google
                                  Ads label, `lfx:<brief-id>:<channel>:<slot>`, attached right after it is
                                  created. A campaign name already held by any campaign that does not carry
                                  this brief, channel and slot's label (a hand-built one, another channel's
                                  or another slot's) is refused before any write, naming that campaign, so
                                  two channels or a `new_version` slot of one event need names that differ
                                  (e.g. by targeting). A campaign created before #786 under
                                  `<campaignName> | <suffix>` is still found by a retry and by
                                  `adoptExisting` when it carries no LFX label or this slot's; a
                                  `campaignName` whose last segment has that suffix's shape (12 hex
                                  characters, optional `-<channel>` and `-<n>`) or is a full brief id
                                  (optional `-<n>`) is refused. A NAMED ad group (`adGroups`, `demandGenAdGroups`,
                                  `displayAdGroups`) is its label alone, e.g. `Event` (#766): ad group names
                                  need be unique only within their campaign. The suffix is the brief id's
                                  first 12 hex characters, then `-<channel>` on every channel but Search (two channels of one brief
                                  never share a budget name, whatever the text), then `-<n>` on a later slot. The
                                  stage and tactic labels are not appended: the convention's funnel and
                                  targeting segments carry them. Each `|`-separated segment is cleaned as
                                  every other name part is and empty ones are dropped; a value that cleans
                                  to nothing keeps the earlier names and suffix, byte for byte. Read from
                                  the request, not the claimed row: a slot whose earlier create is pending
                                  or partial answers "reconciliation required" and is never re-sent, so an
                                  edited name can only follow a create that failed cleanly (and
                                  `adoptExisting` looks up the edited name).
headlines?: string[]            — Optional Responsive Search Ad headlines (≤30 WEIGHTED chars
                                  each, CJK/full-width counting double; 3-15 after padding). Trimmed,
                                  blanks skipped. A headline over 30 is REFUSED before anything is
                                  created, never cut (#441), wherever this copy is sent: on Search,
                                  unless every `adGroups` entry brings its own `ads`, which replace
                                  it. Duplicates and rows past 15 are dropped, and fewer than 3 are
                                  padded with deterministic eventName-derived lines; each of those
                                  changes is reported in the result's steps ("Ad copy: …").
descriptions?: string[]         — Optional Responsive Search Ad descriptions (≤90 WEIGHTED chars
                                  each, 2-4 after padding). Same rules as headlines: over 90 is
                                  refused, duplicates and entries past 4 are dropped, fewer than 2
                                  are padded, and each change is reported in the steps.
headlinePins?:                  — OPTIONAL pins of responsive search ad lines to positions (G11,
  {text, pinnedField}[]           #869), sent as each AdTextAsset's `pinnedField`. `text` names a
descriptionPins?:                 headline (or description) by its exact text after trimming;
  {text, pinnedField}[]           `pinnedField` is `HEADLINE_1`..`HEADLINE_3` for a headline pin and
                                  `DESCRIPTION_1`..`DESCRIPTION_2` for a description pin
                                  (case-insensitive). Several lines may share a position (Google
                                  rotates them). REFUSED before anything is created: a pin naming no
                                  line, a field of the wrong kind or any other value, one line pinned
                                  to two positions, or pins that leave a position nothing can fill —
                                  Google's rule that every position must be fillable by a line pinned
                                  to it or by a distinct unpinned line (Responsive Search Ads guide),
                                  so e.g. all three headlines pinned to `HEADLINE_1` is refused.
                                  Omitted, no line is pinned and the ad is the bytes sent before.
                                  SEARCH ONLY, refused on every other `channel`; dropped with the
                                  campaign-level copy when every `adGroups` entry brings its own
                                  `ads`, which take their own pins.
headlineCountdown?:             — OPTIONAL headline counting down to the event (G12, #916). Object
  {eventStartDate, text?,         `{eventStartDate, text?, daysBefore?, global?}`. cs builds
   daysBefore?, global?}          Google's ad customizer `{COUNTDOWN(yyyy-MM-dd 00:00:00,N)}` (or
                                  `{GLOBAL_COUNTDOWN(...)}` with `global: true`) from
                                  `eventStartDate` (YYYY-MM-DD, must be after today UTC) and puts it
                                  where `text` has `{COUNTDOWN}` (exactly once; default
                                  "Starts in {COUNTDOWN}"; no other `{` or `}`). `daysBefore` is
                                  when the countdown starts showing, default Google's 5; negative is
                                  refused. Length is counted as Google documents: the text around
                                  the marker plus 8 for the countdown must fit 30 weighted
                                  characters. The line is ADDED, unpinned, to every responsive
                                  search ad of the create (campaign-level and each `adGroups[].ads[]`
                                  entry), so each ad keeps its own 3+ headlines without a countdown
                                  (Google's rule); an ad already at 15 headlines is refused, and so is
                                  an ad whose pins fill HEADLINE_1..3 (Google serves only pinned lines
                                  in a pinned position, so the countdown could never show). Every
                                  refusal is before anything is created. SEARCH ONLY. Refused
                                  outright, `{}` included, unless the deployment sets
                                  GOOGLE_ADS_COUNTDOWN_ENABLED to exactly "true".

                                  WEIGHTED, not plain runes: matching Google Ads' own counting,
                                  CJK and full-width characters (Hangul, Kana, CJK ideographs,
                                  Fullwidth Forms) each count as TWO. All-wide-character copy
                                  therefore fits 15 headline / 45 description characters, not
                                  30 / 90, and anything wider is refused. Latin text is
                                  unaffected — one character, one unit.
path1?: string                  — OPTIONAL Responsive Search Ad display paths (#473): the segments
path2?: string                    shown after the final URL's domain, as in `example.com/kubecon`.
                                  Each is ≤15 WEIGHTED chars (the headline counting above; a
                                  validateOnly probe on 2026-11-03 accepted 15 and refused 16 with
                                  `TOO_LONG`) and may not contain whitespace (any Unicode space), a
                                  control character or `/?#&=` — the same characters
                                  `performanceMaxCreative` paths refuse. `path2`
                                  without `path1` is refused: Google shows `path2` only after
                                  `path1`. They go on the campaign-level ad and on every
                                  `adGroups[].ads[]` entry that sets neither path. Each ad's path is
                                  reported in the steps ("Ad display path: /kubecon"). SEARCH ONLY,
                                  REFUSED on every other `channel` before any request.
keywords?: {text, matchType,    — OPTIONAL positive Search keyword criteria (GA-4), attached to the
  cpcBid?}[]
                                  ad group created above. `text` ≤80 runes; `matchType` one of EXACT,
                                  PHRASE, BROAD (case-insensitive). At most 20 entries; duplicates
                                  (same matchType+text) are silently deduped, but an empty text or
                                  unsupported matchType fails the job BEFORE any Google Ads request is
                                  made. Left empty/omitted, the ad group has no criteria and can never
                                  serve — supply at least one for a campaign that should actually run.

                                  `cpcBid` (G8, #869) is the keyword's own manual max CPC, sent as the
                                  criterion's `cpcBidMicros`, in whole units of the account currency
                                  under the `cpcBid` rules below (0.01..100000; 0 or omitted bids the
                                  ad group's bid, as before). REFUSED under any `biddingStrategy`
                                  other than `manual-cpc`, on any `negativeKeywords` entry, and when
                                  two entries that dedupe to one keyword name different bids.

                                  SEARCH ONLY, and REFUSED rather than ignored on every other
                                  `channel`: keyword criteria are attached only on the Search cascade,
                                  Demand Gen has no keyword criteria (its ad group takes location,
                                  language and one Audience criterion), and Performance Max has no
                                  ad group to hang them on. Accepting them elsewhere would
                                  validate every term and then discard the lot.
audienceSegments?: string[]     — OPTIONAL Google Ads resource names of EXISTING Customer Match /
                                  remarketing user lists (`customers/{id}/userLists/{id}`; on Search with
                                  the C26 flag, also user interests and custom audiences) to attach to
                                  the ad group. This client does not create audiences. At most 20
                                  entries; duplicates are deduped. Each id must be in canonical form
                                  — `userLists/011` is refused rather than deduped against
                                  `userLists/11` (#475); this holds for every Display audience and
                                  exclusion list too. SEARCH and DISPLAY, and the two use them
                                  differently:

                                  On `search` (GA-4) they are OBSERVATION-only — bid/report on the
                                  segment without narrowing delivery to it. The client sets the ad
                                  group's `targetingSetting.targetRestrictions` (AUDIENCE, bidOnly) on
                                  the ad group create so these segments stay observation-only rather
                                  than Google's default of restricting delivery to the audience alone.
                                  Only `.../userLists/{id}` is accepted; any other shape is rejected,
                                  except that where GOOGLE_ADS_SEARCH_SEGMENTS_ENABLED is exactly
                                  `"true"` (C26, #1091; not yet probed) `.../userInterests/{id}`
                                  (affinity, in-market) and `.../customAudiences/{id}` (custom
                                  segments) are observed the same way, here and on `adGroups[]`.

                                  On `display` (#462) they are attached as TARGETING, the point on a
                                  channel with no keywords: when any Display audience list is given,
                                  the ad group is created with `targetingSetting.targetRestrictions`
                                  AGE_RANGE, GENDER, PARENTAL_STATUS and INCOME_RANGE bidOnly true
                                  (Google's default for those, restated unchanged; never false, which
                                  Google refuses, whatever `displayDemographics` holds) then AUDIENCE
                                  bidOnly false, accepted with these criteria by a validateOnly
                                  probe. Optimized targeting stays off (the read-back state of
                                  LFX Display ad groups) unless `displayOptimizedTargeting` is
                                  true (#830). Each entry must be a user list on the campaign's OWN
                                  account: a malformed name, another customer's list, or a
                                  well-formed name of another kind is refused before anything is
                                  created, the last with the field it belongs in. The connected
                                  account (same customer id) is the boundary. That account is shared
                                  by every foundation, so on EVERY channel, Search's observation-only
                                  use included, a non-empty list requires global_marketing_ops on the
                                  project at create (403 without it, 503 when the check cannot be
                                  made; see the create row), as does `audienceSegments` on any
                                  `adGroups` entry. On `display` the field is also
                                  a per-deployment opt-in, OFF by default: unless the deployment
                                  sets GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED to exactly "true", a create
                                  naming it is refused before the budget mutate, whatever the value.
                                  Search's observation-only use is not behind that flag.

                                  REFUSED rather than ignored on every other `channel`: audience
                                  criteria are attached only on the Search and Display cascades, so an
                                  audience named on any other channel would be validated and then
                                  dropped, leaving a campaign that reads as targeted and is not. On
                                  `demand-gen` the refusal is Google's own (#459): a Demand Gen ad group
                                  is AUDIENCE-GROUPED, and Google refuses a user list or custom audience
                                  attached to it directly, even with `useAudienceGrouped=false`
                                  (validateOnly probe, 2026-11-03). Put the segments in a Google Ads
                                  Audience and name it in `demandGenAudience` instead.
campaignAudienceSegments?:      — OPTIONAL, SEARCH ONLY (#513). EXISTING user lists,
  string[]                        `customers/<this account>/userLists/<id>`, observed at the
                                  CAMPAIGN level, as the live KubeCon NA 2026 Search campaign does,
                                  so they cover every ad group, including one added later. The
                                  campaign create carries `targetingSetting.targetRestrictions
                                  [{targetingDimension: AUDIENCE, bidOnly: true}]` (observation
                                  only, never restricting delivery), and each list is a positive
                                  ENABLED `campaignCriterion.userList` in one
                                  `campaignCriteria:mutate` after the other campaign criteria and
                                  before any ad group. Ids: `campaignAudienceCriteriaIds`. A
                                  definite refusal of that mutate fails the job with the campaign
                                  recorded; an ambiguous one is UNCONFIRMED.

                                  REFUSED before any request: on every channel but `search`;
                                  beside `audienceSegments` or any `adGroups[].audienceSegments`
                                  (a list is observed at one level); an entry that is not a user
                                  list on this account with canonical ids (Google refuses a custom
                                  audience as a Search campaign criterion,
                                  `OPERATION_NOT_PERMITTED_FOR_CONTEXT`); more than 20. Duplicates
                                  are dropped. Needs `global_marketing_ops` on the project at
                                  create (403/503; see the create row). No deployment flag: the
                                  exact create, criteria and ad group bodies were accepted by a
                                  validateOnly probe on 2026-11-06, beside an ad group's own
                                  `targetingSetting` (`observedDemographics`). No bid modifiers.
demandGenDemographics?:         — OPTIONAL, DEMAND GEN ONLY (#498). Demographic TARGETING for a
  {ageRanges?, genders?,          Demand Gen campaign, built into ONE NEW Google Ads Audience that
   incomeRanges?,                 every Demand Gen ad group (the single one, or each
   parentalStatuses?,             `demandGenAdGroups` entry) references with its `audience` criterion.
   audienceSegments?,             Each list uses its `excluded*` counterpart's vocabulary
   customAudiences?}              (`ageRanges` 18-24 … 65+; `genders` MALE/FEMALE; `incomeRanges`
                                  INCOME_RANGE_0_50 … INCOME_RANGE_90_UP; `parentalStatuses` PARENT /
                                  NOT_A_PARENT), case-insensitive and deduped, at most 20 entries each.
                                  `UNDETERMINED` adds the users Google could not classify and needs a
                                  real value beside it. An empty or absent list does not restrict
                                  that dimension; an object with every list empty is refused.
                                  A list naming EVERY value of its dimension plus `UNDETERMINED`
                                  restricts nobody, and Google drops such a dimension from the
                                  stored Audience (#519, real create read back 2026-11-06), so it is
                                  left out of the request too; an object whose every set dimension
                                  is like that and that names no segment is refused ("restricts
                                  nobody").
                                  `audienceSegments` are EXISTING user lists,
                                  `customers/<this account>/userLists/<id>`, at most 20, put in the
                                  same Audience. C28 (#974), behind
                                  GOOGLE_ADS_DG_AUDIENCE_SEGMENTS_ENABLED (off: refused before the
                                  budget; not yet probed): `userInterests`
                                  (`customers/<this account>/userInterests/<id>`), `lifeEvents`
                                  (`.../lifeEvents/<id>`) and `detailedDemographics`
                                  (`.../detailedDemographics/<id>`), Google-defined segments put in
                                  the same dimension after the custom audiences; not marketing-ops
                                  gated; at most 20 segments of every kind together when any is set.
                                  `customAudiences` (#516) are EXISTING custom
                                  audiences, `customers/<this account>/customAudiences/<id>`, at
                                  most 20, deduped, put in the SAME `audienceSegments` dimension
                                  after the user lists (`{customAudience: {customAudience}}`), as
                                  the live "CNCF - KubeCon NA - High Intent" Audience holds its
                                  custom-intent segment; `customAudiences` alone is a complete
                                  Audience. A user list there is refused (it belongs in
                                  `audienceSegments`, and a custom audience in `audienceSegments`
                                  is refused toward `customAudiences`), as are an Audience, a
                                  legacy `customInterests/…` (Google refuses it inside an Audience,
                                  `RESOURCE_NAME_MALFORMED`), a `userInterests/…`, another
                                  customer's resource and a non-canonical id.

                                  Before the budget, `audiences:mutate` creates
                                  `{name: "<campaign name> | Demographics <hash>", description,
                                  dimensions: [{age: {ageRanges: [{minAge, maxAge?}],
                                  includeUndetermined}}, {gender: {genders, includeUndetermined}},
                                  {householdIncome: {incomeRanges, includeUndetermined}},
                                  {parentalStatus: {parentalStatuses, includeUndetermined}},
                                  {audienceSegments: {segments: [{userList: {userList}}, …,
                                  {customAudience: {customAudience}}]}}]}`, one
                                  dimension per non-empty list. Adjacent age brackets merge into one
                                  segment (25-34 + 35-44 + 45-54 is `{minAge: 25, maxAge: 54}`, as the
                                  live KubeCon NA 2026 Audience stores it); 65+ has no `maxAge`. The
                                  name hashes the campaign name and the dimensions, so a retry gets
                                  Google's `NAME_ALREADY_IN_USE` and REUSES that Audience, read-only,
                                  when it is ENABLED, CUSTOMER-scoped, has no exclusions and holds
                                  these dimensions in any order (any other is refused and left as it
                                  is). The step runs before the budget, so nothing billable exists
                                  if it fails; a create that may have landed (5xx, timeout, unusable
                                  2xx) returns a partial result naming the planned Audience, and a
                                  budget failure after it names the Audience too.
                                  Result: `demandGenDemographicAudience` (the resource name),
                                  `demandGenDemographicAudienceName` (its planned name, set even
                                  when the create is UNCONFIRMED), a step
                                  saying created or reused, and each ad group's
                                  `audienceCriteriaIds`.

                                  REFUSED before any request beside `demandGenAudience` or any
                                  `demandGenAdGroups[].audience` (an ad group takes one Audience, and
                                  this service does not edit an existing one), and on every channel
                                  but `demand-gen`.

                                  PER AD GROUP (#518): each `demandGenAdGroups` entry may set its
                                  own `demographics`, the same object under the same rules, gates
                                  and role check (403 names e.g. `demandGenAdGroups entry 2
                                  demographics.audienceSegments`). That group then gets a NEW
                                  Audience of its own, named `<campaign name> | <entry name> |
                                  Demographics <hash>` (the hash covers the campaign name, the
                                  entry name and the dimensions), created before the budget after
                                  the campaign-level one, in entry order, with the same
                                  NAME_ALREADY_IN_USE reuse. It OVERRIDES the campaign-level
                                  `demandGenDemographics` for that group; every group without its
                                  own still gets the campaign-level Audience. REFUSED: an entry's
                                  `demographics` beside that entry's `audience`; `{}`; and a
                                  campaign-level `demandGenDemographics` when every entry sets its
                                  own (it would be attached to no ad group). A failed group
                                  Audience create returns `(nil, err)` only when nothing came
                                  before it; otherwise, and whenever the create may have landed,
                                  a partial names every Audience so far. Result:
                                  `demandGenAdGroupAudiences: [{adGroupName, demographicAudience,
                                  demographicAudienceName}]`, one per entry that sets
                                  `demographics`, in entry order (an UNCONFIRMED entry carries the
                                  name and no `demographicAudience`). The `excluded*` demographic fields stay refused
                                  on Demand Gen. Every create body shape was accepted by a
                                  validateOnly probe on 2026-11-05 (the custom-audience bodies on
                                  2026-11-06: age + user lists + a custom audience, a custom
                                  audience alone, and the first attached by temporary id to a
                                  Demand Gen ad group); a persisted create and its
                                  read-back (what reuse compares) are not yet verified. Gates: the whole field is refused unless
                                  GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED is exactly "true";
                                  `audienceSegments` and `customAudiences` name account resources,
                                  so each also needs GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED and, on
                                  create-campaigns, `global_marketing_ops` on the project (403/503),
                                  as `demandGenAudience` does. Demographics without either do not
                                  need the role: the Audience is new and names no existing
                                  account resource.
demandGenAudience?: string      — OPTIONAL one EXISTING Google Ads Audience,
                                  `customers/<this account>/audiences/<id>`, attached to the Demand
                                  Gen ad group as an `audience` criterion (#459). This client never
                                  creates this Audience; its custom segments and user lists are built
                                  in the Google Ads UI (`demandGenDemographics`, above, is the one
                                  Audience it creates). One, not a list: Google admits exactly one
                                  Audience per Demand Gen ad group and refuses a second
                                  (`ONE_AUDIENCE_ALLOWED_PER_AD_GROUP`, validateOnly probe,
                                  2026-11-03). Any other shape, a non-canonical id, or a resource
                                  under ANOTHER customer is REFUSED before the budget mutate — Google
                                  refuses the foreign one too, but only after the budget.

                                  The connected Google Ads account (same customer id) is the
                                  boundary that check enforces. That account is shared by every
                                  foundation, and campaign_manager includes foundation executive
                                  directors, so create-campaigns also requires global_marketing_ops
                                  on the project for this field and every
                                  `demandGenAdGroups[].audience`: 403 without it, 503 when the
                                  check cannot be made. The field is a per-deployment opt-in,
                                  OFF by default: unless the deployment sets
                                  GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED to exactly "true" (set in
                                  lfx-v2-argocd), a create naming it is refused before the budget
                                  mutate, whatever the value. The same flag gates every
                                  `demandGenAdGroups[].audience` (#460).

                                  DEMAND GEN ONLY, and REFUSED on every other `channel`. It shares
                                  one atomic `adGroupCriteria:mutate` with `languages`, after the geo
                                  one; the criterion id is reported in `audienceCriteriaIds`. With
                                  `demandGenAdGroups` it must be empty: each group names its own
                                  `audience` instead (#460).
customAudiences?: string[]      — OPTIONAL Display audience segments (#462), each an EXISTING resource
customAffinities?: string[]       name on the campaign's OWN account: `customAudiences` takes
userInterests?: string[]          `customers/{id}/customAudiences/{id}`, `customAffinities` takes
                                  `customers/{id}/customInterests/{id}` (Google's API name for a custom
                                  affinity segment), and `userInterests` takes
                                  `customers/{id}/userInterests/{id}` (Google's affinity and in-market
                                  categories). This client creates no audience. Pickers list all
                                  three with `GET .../google-ads/audiences` (`type=custom_audience`,
                                  `custom_interest` (#517) and `user_interest`). DISPLAY ONLY, and
                                  REFUSED on every other `channel`.

                                  Attached with `audienceSegments` as TARGETING criteria on the Display
                                  ad group, in ONE atomic `adGroupCriteria:mutate` — user lists, custom
                                  audiences, custom affinities, then user interests — after the ad group
                                  is created; the ids are returned in the result's
                                  `audienceCriteriaIds`, in that order. At most 20 entries per list,
                                  deduped. A malformed name, a name on another customer, or a name of
                                  the wrong kind (a user interest in `customAudiences`, say) is refused
                                  before the budget mutate, the last with the field it belongs in. An
                                  Audience resource (`customers/{id}/audiences/{id}`) is refused in any
                                  of the four lists (and in `combinedAudiences`, #972): a Display ad group is not audience-grouped, takes
                                  segments directly, and Google refuses an `audience` criterion on it.
                                  `customAudiences` and `customAffinities` are per-deployment
                                  opt-ins, OFF by default, like Display `audienceSegments`: unless
                                  the deployment sets GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED to exactly
                                  "true", a create naming either is refused before the budget mutate.
                                  Either also requires global_marketing_ops on the project at create
                                  (403 without it). `userInterests` are not gated: they are Google's own categories,
                                  the same ids on every account, so no foundation owns one. The ad
                                  group is created with AUDIENCE bidOnly false whenever any of the
                                  four lists is given.
                                  A definite refusal of the criteria mutate fails the job with the
                                  campaign and ad group recorded; an ambiguous one is UNCONFIRMED, so a
                                  retry does not attach them twice.
combinedAudiences?: string[]    — OPTIONAL Display combined audiences (#972), each an EXISTING
                                  `customers/{id}/combinedAudiences/{id}` on the campaign's OWN account,
                                  listed by `GET .../google-ads/audiences?type=combined_audience`; also
                                  on each `displayAdGroups` entry. DISPLAY ONLY, REFUSED on every other
                                  `channel`, under the same shape, account, 20-entry and dedupe rules as
                                  `customAudiences`. Sent as `combinedAudience` targeting criteria in the
                                  same ad group criteria mutate, after the user interests (ids in
                                  `audienceCriteriaIds`). REFUSED before any request (a 400 at create,
                                  before a job exists), on any channel and at either level, unless the
                                  deployment sets GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED to exactly
                                  `"true"`; requires global_marketing_ops on the project (403 without
                                  it). Omitted/empty sends nothing, as before.
excludedPlacements?: string[]   — OPTIONAL websites a Display campaign must never appear on (#462), as
                                  BARE DOMAINS (`example.com`, `news.example.com`). DISPLAY ONLY, and
                                  REFUSED on every other `channel`. Attached at the CAMPAIGN level as
                                  negative placement criteria, so they cover every ad group, in ONE
                                  atomic `campaignCriteria:mutate` after the audience criteria; the ids
                                  are returned in `excludedPlacementCriteriaIds`. At most 500 entries.

                                  Entries are refused rather than rewritten: a scheme (`https://…`),
                                  a path, query, fragment, port or credentials, a wildcard, a
                                  trailing dot, an underscore, a single-label name, an IPv4 literal,
                                  or a non-ASCII name (write an internationalised domain in its
                                  `xn--` form). Errors for a scheme or path never echo a query or
                                  credentials. The only change made is lower-casing, and duplicates
                                  after it are dropped. `www.example.com` and `example.com` are both
                                  sent as written; neither is folded into the other (whether
                                  Google's exclusion of one covers the other is Google's rule, not
                                  checked here). A definite refusal of the mutate fails the job with
                                  the campaign recorded; an ambiguous one is UNCONFIRMED.
displayPlacements?: string[]    — OPTIONAL Display content targeting (C25, #1088): websites (bare
displayTopics?: string[]          domains, the `excludedPlacements` rules, at most 100), Google topics
displayKeywords?: string[]        (`topicConstants/{id}`, at most 50) and contextual keywords (Search
                                  keyword text rules, at most 60, sent BROAD), each a positive
                                  criterion on the single Display ad group in one
                                  `adGroupCriteria:mutate`; ids in `contentCriteriaIds`. DISPLAY ONLY,
                                  refused beside `displayAdGroups`, and refused before the budget
                                  unless GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED is exactly
                                  `"true"`. A domain both targeted and excluded is refused. Not probed.
excludedAudienceSegments?:      — OPTIONAL user lists excluded from the whole Display (#475) or Search
  string[]                        (#762) campaign, each an EXISTING `customers/{id}/userLists/{id}` on
                                  the campaign's OWN account. DISPLAY AND SEARCH, REFUSED on every
                                  other `channel`. On Search the same negative criteria go in one
                                  mutate after the observed `campaignAudienceSegments` and before any
                                  ad group, a list the campaign or an ad group also observes is
                                  refused, and the field is NOT behind
                                  GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED (global_marketing_ops still
                                  applies). What follows is Display's.
                                  Attached at the CAMPAIGN level as negative user-list criteria, so
                                  they cover every ad group, in ONE atomic `campaignCriteria:mutate`
                                  after the placement exclusions and before any ad; the ids are
                                  returned in `excludedAudienceCriteriaIds`. At most 20 entries,
                                  deduped. Only user lists can be excluded — the exclusion a
                                  validateOnly probe established — so a custom audience, custom
                                  affinity, user interest or Audience name is refused, as are a
                                  malformed name and another customer's list. A list also targeted by
                                  `audienceSegments` or by any `displayAdGroups` entry, or also
                                  excluded by an entry, is refused: name it once. The field is a
                                  per-deployment opt-in, OFF by default, like Display
                                  `audienceSegments`: unless the deployment sets
                                  GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED to exactly "true", a Display
                                  create naming it is refused before the budget mutate,
                                  whatever the value. It also requires global_marketing_ops on the
                                  project at create (403 without it). A definite refusal of the mutate fails the job
                                  with the campaign recorded; an ambiguous one is UNCONFIRMED.
geoTargets?: string[]           — OPTIONAL locations the campaign should serve in (LFXV2-3283). Each
                                  entry is EITHER an ISO 3166-1 alpha-2 country code, spelled as in
                                  `metaConfig`/`redditConfig`, OR a raw numeric geo target constant id
                                  from Google's published geo-targets table (LFXV2-2665) — which is how
                                  a caller addresses a CITY, region, metro or postal code, none of which
                                  a country code can express. The two spellings mix freely in one list
                                  and are told apart by SHAPE (two letters vs all digits), so nothing is
                                  ambiguous and no flag says which kind an entry is.

                                  Each is resolved to Google's numeric geo target constant and attached
                                  as a location criterion at the level the CHANNEL requires: campaign
                                  level for Search and Performance Max, AD GROUP level for Demand Gen
                                  (which rejects campaign-level location criteria) — on EVERY Demand
                                  Gen ad group when `demandGenAdGroups` names several (#460).
                                  Case/whitespace-insensitive and de-duplicated by the RESOLVED
                                  id — "US" and "2840" are one criterion; at most 500 entries (#515;
                                  it was 60, and the live KubeCon NA 2026 Demand Gen YouTube
                                  campaign targets 63: US states plus Canadian provinces). Each
                                  list still goes in ONE criteria mutate; 500 inclusions, 500
                                  exclusions and 20 radius targets in one request passed a
                                  validateOnly probe (2026-11-06).

                                  A numeric id is checked for SHAPE only, but that shape check is
                                  stricter than "all digits": the entry must be the CANONICAL base-10
                                  spelling of a POSITIVE int64, which is the type Google exposes these
                                  ids as. `0` names nothing, `02840` is a non-canonical spelling of
                                  2840, and a 21-digit run overflows the type — all three fail the job
                                  BEFORE any Google Ads request, alongside the country codes.

                                  What the shape check cannot do is tell you the id EXISTS. This client
                                  cannot know whether 1014044 names a real place without asking Google,
                                  and a lookup would make the pre-create validation send a request. A
                                  well-formed id naming nothing is therefore refused by Google at the
                                  criteria mutate, AFTER the campaign exists — the cost of reaching past
                                  the curated country map, and the one way a geo target can fail late.
                                  Country codes are verified locally in full and so always fail early.

                                  Every channel create sets `geoTargetTypeSetting.positiveGeoTargetType`
                                  to PRESENCE unless `geoTargetType` (below) asks for
                                  PRESENCE_OR_INTEREST. Google's default is PRESENCE_OR_INTEREST, under which a
                                  user anywhere in the world who merely shows INTEREST in the targeted
                                  country stays eligible — so criteria alone would attach targeting
                                  that does not restrict spend. It is set unconditionally, so a
                                  campaign that gains criteria later (by adoption, or by hand in the
                                  Google Ads UI) restricts by presence rather than reverting to the
                                  permissive default.

                                  An unsupported code (including a plausible typo like "USA") fails the
                                  job BEFORE any Google Ads request is made, rather than being dropped —
                                  a dropped code would create a campaign that spends worldwide while
                                  reporting success.

                                  Omitted/empty, NO location criteria are created and the campaign
                                  serves wherever the ad ACCOUNT's defaults allow — usually worldwide.
                                  That is the pre-LFXV2-3283 behaviour, preserved so callers predating
                                  this field keep working; the dispatcher logs a WARN when it happens.
                                  Supply it for any campaign with a target region.
geoTargetType?: string          — OPTIONAL. Who the location criteria reach: `presence` (the default,
                                  also when omitted or empty) serves only people IN the targeted
                                  locations; `presence-or-interest` also serves people elsewhere who
                                  show interest in them, sent as PRESENCE_OR_INTEREST (Google Ads
                                  review finding I8). Every channel. Any other value fails the job
                                  BEFORE any Google Ads request, so a misspelling never falls back to
                                  PRESENCE while the caller believes the campaign was widened.
excludedGeoTargets?: string[]   — OPTIONAL locations the campaign must NOT serve in (LFXV2-2665).
                                  Exactly the vocabulary, caps, case rules and dedupe of `geoTargets`
                                  above (country codes or raw constant ids, at most 500), attached as
                                  NEGATIVE location criteria at the same channel-dependent level. The
                                  two lists are bounded and de-duplicated independently — a parent
                                  region may legitimately be targeted while a city inside it is
                                  excluded.

                                  Listing the SAME resolved location in both fails the job BEFORE any
                                  Google Ads request. Google resolves that contradiction by letting the
                                  exclusion win, so the campaign would silently not serve where the
                                  caller plainly asked it to.

                                  Applies to EVERY `channel` — unlike proximity below, an excluded
                                  location is the same criterion at either level, and Performance Max
                                  attaches it at the campaign level like Search. Omitted/empty, no
                                  exclusions are attached.
proximityTargets?:              — OPTIONAL radius targeting: "everyone within N of this point"
  {latitude, longitude,           (LFXV2-2665). `latitude`/`longitude` are decimal degrees (e.g.
   radius, radiusUnit}[]          37.7749, -122.4194), converted to the microdegrees Google's GeoPoint
                                  carries. `radius` must be > 0 and within Google's ceiling for the
                                  unit: 500 MILES or 800 KILOMETERS. `radiusUnit` is REQUIRED and must
                                  be "MILES" or "KILOMETERS" — there is deliberately no default, since
                                  a radius of 50 means two very different campaigns depending on the
                                  unit and guessing would silently buy ~2.5x (or 0.4x) the intended
                                  area. At most 20 entries, counted as SUBMITTED; a non-finite
                                  coordinate, an out-of-range radius or an unknown unit fails the job
                                  before any request.

                                  De-duplicated by the RENDERED criterion — microdegree coordinates,
                                  radius and normalised unit — so a trailing zero on a coordinate or a
                                  differently-cased unit does not produce the duplicate criterion Google
                                  rejects. As with `geoTargets`, a repeat COLLAPSES rather than failing
                                  the job: a proximity target carries no bid modifier, so two identical
                                  entries cannot disagree about anything. Units are NOT converted — 10
                                  MILES and 16.09 KILOMETERS stay two criteria.

                                  REFUSED rather than ignored on `demand-gen` ALONE: that channel takes
                                  location criteria on the ad group, where this client has not verified
                                  proximity against a real account. Dropping it silently would create a
                                  campaign serving nationwide when the caller asked for a 25-mile
                                  radius. `performance-max`, `video` and `display` take campaign-level
                                  geo exactly as Search does, so radius targets are accepted on all
                                  three.
searchPartners?: boolean        — OPTIONAL. true also serves a Search campaign on the Search
                                  partner network (`networkSettings.targetSearchNetwork`), beside
                                  Google Search (#457). Omitted or false keeps Google Search only,
                                  exactly as every create before this field. SEARCH ONLY, and
                                  REFUSED on every other `channel` before any request.
negativeKeywords?:              — OPTIONAL keyword EXCLUSIONS (Search, PMax), at CAMPAIGN level (not
  {text, matchType}[]             ad group), so they keep applying to any ad group a human adds later.
                                  Same `text`/`matchType` rules as `keywords` above (≤80 runes; EXACT,
                                  PHRASE or BROAD, case-insensitive), at most 60 entries, deduped
                                  independently of the positive list — a term may legitimately appear
                                  in both. An empty text or unsupported matchType fails the job BEFORE
                                  any Google Ads request is made.

                                  SEARCH, and `performance-max` while the deployment sets
                                  GOOGLE_ADS_PMAX_NEGATIVE_KEYWORDS_ENABLED to exactly "true" (C7,
                                  #999; otherwise a PMax create naming them is refused before any
                                  request). REFUSED rather than ignored on every other
                                  `channel`, as `keywords` now is (and `audienceSegments` everywhere
                                  but `display`). An
                                  exclusion exists to STOP spend, so dropping it quietly would leave
                                  the campaign paying for exactly the queries you named. Omitted/empty, no
                                  exclusions are attached and the campaign is eligible for every query
                                  its positive keywords match.
sharedNegativeKeywordLists?:    — OPTIONAL EXISTING shared negative keyword lists to attach to the
  string[]                        campaign (#477), as `customers/<id>/sharedSets/<id>` resource
                                  names (a positive int64 id in canonical form: no leading zero, not
                                  0, not past int64). This service ATTACHES
                                  them through `campaignSharedSets:mutate` and never creates, edits
                                  or removes a shared set or a keyword in one. Each name must belong
                                  to the connected account: Google refuses another customer's set
                                  (`INVALID_CUSTOMER_ID`) only at the attach, after the budget and
                                  campaign exist, so it is refused before any request. Trimmed and
                                  de-duplicated, then at most 20 DISTINCT lists. The attach runs
                                  right after the campaign-level `negativeKeywords`, in one atomic
                                  request; the confirmed set ids are in
                                  `sharedNegativeKeywordListIds`. A failure keeps the campaign
                                  (partial result), and an ambiguous or mismatched response is
                                  UNCONFIRMED.

                                  The account check holds each list to the connected Google Ads
                                  account, which every foundation shares, so a non-empty list
                                  requires global_marketing_ops on the project at create (403
                                  without it, 503 when the check cannot be made). The field is a per-deployment opt-in, OFF by default: unless the
                                  deployment sets GOOGLE_ADS_SHARED_NEGATIVE_LISTS_ENABLED to exactly
                                  "true", a create naming any list is refused before the budget
                                  mutate, whatever the value and whatever the `channel`. `searchAssets`
                                  (the caller's own images and text) is not gated.

                                  SEARCH ONLY, and REFUSED on every other `channel` before any
                                  request. The 2026-11-03 validateOnly probe accepted a
                                  campaignSharedSet naming an existing NEGATIVE_KEYWORDS set and
                                  refused another customer's set. A live create on 2026-11-06
                                  (#536) attached two NEGATIVE_KEYWORDS sets to paused campaign
                                  24433949469 in one multi-operation `campaignSharedSets:mutate`,
                                  and GAQL read both links back ENABLED. Google does NOT refuse
                                  a set of another type (validateOnly accepted a
                                  NEGATIVE_PLACEMENTS and a BRANDS set on a Search campaign), so
                                  this service checks the TYPE itself (#548). Before the budget
                                  mutate it reads `shared_set.type` and `shared_set.status` for
                                  every named list in ONE read-only GAQL query on the connected
                                  account. It refuses, naming the list (by its set id, since the full
                                  resource name is withheld from the job result) and what it is, any list that is not `NEGATIVE_KEYWORDS`
                                  (`NEGATIVE_PLACEMENTS`, `BRANDS`,
                                  `ACCOUNT_LEVEL_NEGATIVE_KEYWORDS`, `WEBPAGES`, or a type this
                                  service does not recognise), is not `ENABLED`, or is not in the
                                  account. Example job error: `google-ads: shared negative keyword
                                  list (value withheld) (shared set "1558651517") is a shared set
                                  of type NEGATIVE_PLACEMENTS, not NEGATIVE_KEYWORDS; ...`.
                                  Nothing is created. A read that fails stops the create too,
                                  before anything is created ("answered HTTP n before anything was
                                  created" for a 5xx or 429). A list is never attached unchecked.

                                  To populate a picker, `GET .../google-ads/shared-negative-keyword-lists`
                                  (#714) lists the ENABLED NEGATIVE_KEYWORDS shared sets on the
                                  account the create uses, each with its resource name in exactly
                                  this field's form, read by
                                  `googleads.ListSharedNegativeKeywordLists`.
cpcBid?: number                 — OPTIONAL manual CPC bid for the ad group, in whole units of the ad
                                  ACCOUNT's currency (the same no-FX-conversion caveat `budget`
                                  carries). Accepted range 0.01..100000.0 inclusive; NaN/Inf or a
                                  value outside it fails the job before any Google Ads request. The
                                  range is deliberately loose — it exists to catch a micros-vs-units
                                  mistake, not to mirror a Google limit, and the ceiling is sized for
                                  the weakest currency an account can be opened in (1000 JPY is under
                                  $7) rather than for USD, because the value is never converted.

                                  0 (or omitted) means UNSET: no bid field is sent and the ad group
                                  inherits whatever Google derives, which is what every campaign
                                  created before this field existed did. An explicit 0 is NOT sent as
                                  a zero bid. SEARCH only, plus Display under `manual-cpc` where the
                                  deployment sets GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED to exactly
                                  "true" (C9, #1006): there it is REQUIRED and is every Display ad
                                  group's bid unless a `displayAdGroups` entry sets its own `cpcBid`.
                                  Every other channel has no manual bidding
                                  strategy, and a non-zero bid on one of them is REFUSED before
                                  anything is created, not dropped: their ad-group payloads carry no
                                  bid field at all (Performance Max has no ad group whatsoever), so
                                  accepting it would discard it silently.

                                  Also REFUSED under any `biddingStrategy` other than `manual-cpc`:
                                  an automated strategy sets the bids itself, so a CPC bid supplied
                                  with one is never bid. The refusal covers a per-group `cpcBid` in
                                  `adGroups` as well as this campaign-level one.
biddingStrategy?: string        — OPTIONAL how the campaign bids. Named with the Google Ads UI's own
                                  labels, lower-cased and hyphenated, because the operator choosing one
                                  is reading that UI and not the proto:

                                    manual-cpc                 you set the bid (see `cpcBid`)
                                    maximize-clicks            most clicks the budget allows
                                    maximize-conversions       most conversions the budget allows
                                    target-cpa                 ..., at a target cost per conversion
                                    maximize-conversion-value  most conversion VALUE the budget allows
                                    target-roas                ..., at a target return on ad spend
                                    target-impression-share    show in a page location (Search, flag; C27)
                                    manual-cpm                 you set a viewable CPM bid (Display, flag; C27 part 2)

                                  `target-cpa`/`target-roas` are the UI's names for
                                  `maximize-conversions`/`maximize-conversion-value` WITH a target
                                  set; both spellings are accepted and resolve to the same Google
                                  strategy, except on Demand Gen and Display, which send the
                                  standalone `targetCpa` (below). The only difference is that the target is
                                  REQUIRED under the target-bearing name and optional under the
                                  maximize- one.

                                  Omitted, the channel default is used and the payload is byte-identical
                                  to what this service sent before the strategy was selectable:
                                  `manual-cpc` on Search, `maximize-clicks` on Demand Gen,
                                  `maximize-conversions` on Performance Max. An unknown name is refused
                                  and the error lists the supported set.

                                  On `demand-gen` (#474) the accepted set is `maximize-clicks`,
                                  `maximize-conversions`, `target-cpa` and
                                  `maximize-conversion-value`, each accepted by a `validateOnly`
                                  probe (2026-11-03, v23) with the non-shared budget every LFX
                                  create makes. A target CPA there — under `target-cpa`, or a
                                  `targetCpa` under `maximize-conversions` — is sent as the
                                  standalone `targetCpa: {targetCpaMicros}` strategy, because the
                                  same probe refused `maximizeConversions.targetCpaMicros` on that
                                  channel. `target-roas`, and a `targetRoas` under
                                  `maximize-conversion-value`, are REFUSED there unless the
                                  deployment sets GOOGLE_ADS_DG_TARGET_ROAS_ENABLED to exactly
                                  "true" (C8, #1002; not yet probed), which sends them as the
                                  standalone `targetRoas: {targetRoas}`, at create and on
                                  update-google-bid-strategy. (Until #474 the channel took
                                  `maximize-clicks` alone, on a 2026-08-14 refusal,
                                  BIDDING_STRATEGY_TYPE_INCOMPATIBLE_WITH_SHARED_BUDGET, that was
                                  about a shared budget rather than the channel.) A conversion
                                  strategy with no `conversionActions` bids toward the account's
                                  conversion goals, as on every channel.

                                  On `performance-max` the accepted set is the four conversion-oriented
                                  strategies — `maximize-conversions`, `target-cpa`,
                                  `maximize-conversion-value`, `target-roas`. Performance Max has no
                                  manual form at all, so `manual-cpc` and `maximize-clicks` are refused
                                  there before the budget mutate.

                                  On `video` the accepted set is the NARROWEST of the four:
                                  `maximize-conversions` and `target-cpa`, and nothing else. That is
                                  not a Google limit either — it is the pair Google's published
                                  VIDEO_ACTION documentation names, and unlike every other channel's
                                  set it has NOT been checked against the live API, because the only
                                  reachable account is a production one and a `validateOnly` mutate is
                                  still a POST to it. The refusal message says so in those words
                                  rather than claiming a verification that never happened. Widening
                                  the set is a live-API question: run a `validateOnly`
                                  `campaigns:mutate` for VIDEO/VIDEO_ACTION on a non-production
                                  account and record the result in `videoBiddingStrategies`.

                                  On `display` the accepted set is the five AUTOMATED strategies —
                                  `maximize-clicks`, `maximize-conversions`, `target-cpa`,
                                  `maximize-conversion-value` and `target-roas`, each accepted by a
                                  validateOnly probe on 2026-11-11 (#578). A target CPA is sent as the
                                  standalone `targetCpa`: the probe found Display refuses it folded into
                                  `maximizeConversions`, as Demand Gen does.
                                  `manual-cpc` is accepted only where GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED
                                  is exactly "true" (C9, #1006; not yet probed), with a REQUIRED
                                  `cpcBid` sent as each ad group's `cpcBidMicros`; a group with no bid
                                  is refused before the budget. Otherwise it is refused, as before.
                                  The live bid strategy change never switches Display to it.
                                  `manual-cpm` (viewable CPM) is accepted only where
                                  GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED is exactly "true" (C27 part 2,
                                  #1104; not yet probed), sent as `manualCpm: {}`, with a REQUIRED
                                  `cpmBid` (below). Refused off Display and on update-google-bid-strategy.
targetCpa?: number              — OPTIONAL target cost per conversion, in whole units of the ad ACCOUNT's
                                  currency (same no-FX caveat as `budget`). Accepted range
                                  0.01..1000000.0; 0 or omitted means UNSET and no target is sent.
                                  REQUIRED with `target-cpa`; optional with `maximize-conversions`;
                                  REFUSED with any other strategy rather than dropped, since a target
                                  the strategy cannot carry is an instruction that would vanish.
targetRoas?: number             — OPTIONAL target return on ad spend. A RATIO, NOT a percentage: 4.0
                                  means "four units of conversion value per unit spent", i.e. 400%.
                                  Accepted range 0.01..1000.0 — Google's own documented bounds; 0 or
                                  omitted means UNSET. REQUIRED with `target-roas`; optional with
                                  `maximize-conversion-value`; REFUSED with any other strategy.

                                  Note 400 IS inside the accepted range even though it is also how
                                  400% is commonly mis-typed. Refusing it would refuse a target Google
                                  accepts, so the ratio spelling is documented here and named in the
                                  out-of-range error rather than guessed at.
impressionShareLocation?: string — C27 (#1093), Search only, behind
impressionSharePercent?: number    GOOGLE_ADS_TARGET_IMPRESSION_SHARE_ENABLED (off: the strategy is
maxCpcBidLimit?: number            refused before the budget; not yet probed). All three REQUIRED with
                                  `biddingStrategy: "target-impression-share"`, refused with any other:
                                  location `anywhere-on-page` | `top-of-page` | `absolute-top-of-page`;
                                  percent 1..100 of auctions; limit the CPC ceiling in account
                                  currency (cpcBid bounds). Sent as `targetImpressionShare`. A
                                  `cpcBid` is refused with it. Not offered on update-google-bid-strategy.
cpmBid?: number                 — C27 part 2 (#1104), Display only, behind
                                  GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED (off: refused before the
                                  budget; not yet probed). The bid per thousand viewable impressions in
                                  account currency (cpcBid bounds), sent as each Display ad group's
                                  `cpmBidMicros`; `displayAdGroups[].cpmBid` overrides it per group.
                                  REQUIRED on every group with `biddingStrategy: "manual-cpm"`, refused
                                  with any other strategy. A `cpcBid` is refused with `manual-cpm`.
conversionActions?: string[]    — OPTIONAL the conversion actions THIS campaign optimizes toward,
                                  overriding the account-level conversion goals. Each entry is either a
                                  bare numeric id (`987654321`) or the full resource name
                                  (`customers/<customer-id>/conversionActions/<id>`); bare ids are
                                  qualified with the campaign's own account. In both spellings the
                                  id must be a positive int64 in canonical form (no leading zero,
                                  not 0, not past int64). Duplicates across the two spellings are
                                  deduplicated, not refused, and then at most 100 DISTINCT actions.

                                  A full resource name naming a DIFFERENT customer is refused — a
                                  conversion action cannot be shared across accounts, and the create
                                  would otherwise fail after the budget mutate. Omitted/empty, no goal
                                  is written and the campaign bids toward the account's own conversion
                                  goals, which is what every campaign created before this field existed
                                  did.

                                  The actions belong to the Google Ads account every foundation shares,
                                  so a non-empty list, on any channel, requires global_marketing_ops on
                                  the project at create (403 naming `conversionActions` without it, 503
                                  when the check cannot be made; see the create row). Until 2026-11-05
                                  any campaign_manager could send it.

                                  ACCEPTED on every channel (#436). When the actions are exactly one
                                  account goal's enabled primary actions (one category and origin,
                                  such as PURCHASE / WEBSITE), the campaign bids toward that account
                                  goal (#763): its campaign goal for the pair is set biddable and
                                  every other one not, in one write, with no custom goal and no
                                  `ConversionGoalCampaignConfig` write. It then follows that goal as
                                  the shared account changes which actions are primary for it. A
                                  refused write says NOT applied, and an unknown outcome says
                                  UNCONFIRMED, as below. Any other pick, or a campaign with no goal
                                  for the pair, takes the custom goal path: after the campaign is
                                  created the actions become a campaign-level conversion goal: one
                                  `CustomConversionGoal` per action set (named
                                  `LFX | conversion goal | <hash>` and shared by every campaign naming
                                  the same set), and, in one atomic write, the campaign's
                                  `ConversionGoalCampaignConfig` set to `goal_config_level` CAMPAIGN
                                  with that goal and every account goal it inherited set not
                                  biddable, so it bids only toward the chosen actions. When a goal
                                  made by hand already holds exactly that set, Google refuses a
                                  second one, and that goal is reused. No goal in use is ever
                                  written: one edited by hand is left as it is, and a new goal is
                                  created under the set's second name. A removed goal holding the
                                  set is re-enabled, which is safe because a goal linked to a
                                  campaign cannot be removed; if Google definitely refuses to
                                  re-enable the removed goal holding the set (found when the set's
                                  own name is held by a goal that cannot be reused; an unknown
                                  outcome is UNCONFIRMED), a goal is created under the second name
                                  instead. That create can still be refused when Google counts the
                                  removed goal as holding the list, and the goal is then NOT
                                  applied. A create refused because a removed goal holds the list
                                  (`DUPLICATE_CONVERSION_ACTION_LIST`) takes no second-name
                                  fallback: a create under any name would be refused the same way.
                                  Under a strategy that
                                  bids for clicks (manual CPC, maximize clicks — Demand Gen's
                                  default) the goal decides what the campaign counts as a
                                  conversion, not what it bids for, and the step line says so.

                                  The goal is the first step after the campaign create and the create
                                  stops on its failure, so a failure is a PARTIAL result: the campaign
                                  exists, PAUSED, with nothing else built, and the error says so. A
                                  definite refusal says the goal was NOT applied and the campaign bids
                                  toward the account's goals; a write whose outcome is unknown (a 5xx,
                                  a timeout, an exhausted 429) says UNCONFIRMED. The earlier
                                  create-time field, `campaign.selective_optimization`, is no longer
                                  sent: Google documents it for App campaigns only.

                                  To populate a picker, `GET .../google-ads/conversion-actions`
                                  (#458) lists the ENABLED actions on the account the create uses
                                  — id, resource name, name, status, type, category and whether each
                                  is primary for the account goal — read by
                                  `googleads.ListConversionActions`. Creating a
                                  conversion action is deliberately NOT offered: it is half a
                                  measurement setup (the other half is a site tag), and one created
                                  without its tag reports as configured while recording nothing.
startDate?: string              — OPTIONAL campaign flight window as `YYYY-MM-DD` (spelled as in
endDate?: string                  `metaConfig`/`redditConfig`). Each is INDEPENDENTLY optional: an
                                  omitted `startDate` leaves Google's default (the campaign starts
                                  today) and an omitted `endDate` leaves it running until someone
                                  stops it. When both are present, the end must not be BEFORE the
                                  start — the same day on both sides is accepted and is a full 24-hour
                                  flight.

                                  The format is strict: `2026-8-1` is refused, because Go's date parse
                                  would otherwise accept it and silently render back a date the caller
                                  never wrote. There is deliberately no "start date is in the past"
                                  check — Google interprets these in the ad ACCOUNT's timezone, which
                                  this service does not know, so a UTC "today" would refuse a start
                                  date Google accepts for an account several hours behind.

                                  Applies to EVERY `channel`: a flight window is a property of the
                                  campaign, not of the channel — all three create payloads carry these
                                  fields, resolved by the one shared preflight. Sent as v23's
                                  `startDateTime`/`endDateTime` with the account-timezone day
                                  boundaries (`00:00:00` / `23:59:59`) — the pre-v23 `startDate`/
                                  `endDate` request fields were REMOVED and are rejected. The
                                  `23:59:59` end boundary is what makes `endDate` INCLUSIVE: the
                                  campaign serves through the end of the day named. Both are
                                  validated before the budget mutate, so a malformed date fails
                                  without orphaning a paid campaign. Unlike `redditConfig`, both
                                  are OPTIONAL here.
languages?: string[]            — OPTIONAL languages the campaign targets (LFXV2-2665), as campaign-level
                                  language criteria. Each entry is EITHER an ISO 639-1 code (EN, DE, JA)
                                  OR a raw numeric language constant id from Google's language-constants
                                  table, told apart by shape exactly as `geoTargets` does, deduped by the
                                  resolved id; at most 40 entries. Targets the user's Google INTERFACE
                                  language, not the ad copy's language — Google does not translate.

                                  On `channel: "search"` the list is validated but NOT SENT: Google ends
                                  language targeting on Search campaigns in January 2027 and refuses the
                                  criterion (#977). The create goes on, and its steps say the languages
                                  were not applied.

                                  Omitted/empty, NO language criteria are created and the campaign is
                                  eligible in every language, which is what every campaign created
                                  before this field existed did.

                                  ACCEPTED on `demand-gen` since #459, but as AD-GROUP language
                                  criteria: Demand Gen refuses a CAMPAIGN-level language and its ad
                                  group accepts `language` criteria next to its audience
                                  (validateOnly probe, 2026-11-03). They share one atomic
                                  `adGroupCriteria:mutate` with `demandGenAudience` (with each
                                  group's `audience`, on every `demandGenAdGroups` group, #460), and
                                  their ids are reported in `targetingCriterionIds` as
                                  adGroupCriterion ids. `adSchedules` and `deviceBidModifiers` are
                                  CAMPAIGN criteria there (#474), sent in one
                                  `campaignCriteria:mutate` after the conversion goal and before the
                                  ad groups, with their ids in `campaignTargetingCriterionIds`; only
                                  the shapes a `validateOnly` probe (2026-11-03) accepted pass — a
                                  schedule with no `bidModifier`, a device with `bidModifier` 0.
                                  `excludedAgeRanges` and `excludedGenders` stay REFUSED there:
                                  Google refuses demographic criteria on the audience-grouped Demand
                                  Gen ad group
                                  (CANNOT_ADD_AUDIENCE_SEGMENT_CRITERION_WHEN_AUDIENCE_GROUPED_IS_SET),
                                  so they belong INSIDE an Audience: `demandGenDemographics` (#498)
                                  builds one, or `demandGenAudience` (or a group's `audience`)
                                  references one built in the Google Ads UI.

                                  ACCEPTED on `performance-max`, which Google documents as taking
                                  LANGUAGE, LOCATION and AD_SCHEDULE campaign criteria. Only
                                  `excludedGenders` is refused there, and `excludedAgeRanges` unless
                                  GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED is "true" (C10), plus
                                  any `deviceBidModifiers` entry whose `bidModifier` is not 0 (#500);
                                  refusing languages too would be an over-refusal of something
                                  Google accepts.

                                  ACCEPTED on `video` AND on `display`, along with `adSchedules`,
                                  `deviceBidModifiers`, `excludedAgeRanges` and `excludedGenders` — the
                                  whole set, `languages` included, which Search does not send. A VIDEO or DISPLAY campaign carries
                                  all five as CAMPAIGN criteria and each cascade attaches all five, so
                                  none of them is dropped. One NAMED GAP inside `deviceBidModifiers`:
                                  Google supports a TV-screen device on these two channels and this
                                  client sends it on none, because whether that criterion carries a bid
                                  modifier is not settled by the documentation and guessing lands at a
                                  mutate that runs after the budget. That is this client's limitation,
                                  not Google's.
adSchedules?:                   — OPTIONAL dayparting (LFXV2-2665): the intervals in the ad ACCOUNT's
  {dayOfWeek, startHour,          timezone during which the campaign may serve. `dayOfWeek` is
   startMinute, endHour,          MONDAY..SUNDAY (case-insensitive). `startHour` is 0..23 and `endHour`
   endMinute, bidModifier?}[]     1..24 (24 being midnight at the END of the day, and then only with
                                  minute 0). Minutes are 0, 15, 30 or 45 — Google models them as an
                                  enum, not a number. The end must be strictly after the start. At most
                                  42 entries, AND at most 6 per day of the week — 42 is 6x7, so the
                                  list cap alone would admit seven Monday intervals, which Google
                                  refuses. Both limits are Google's own, so neither refuses anything
                                  upstream would have accepted; they only move the refusal to before
                                  the budget mutate.

                                  Intervals on one day must NOT overlap, and an overlap fails the job
                                  before any Google Ads request. The window is HALF-OPEN, so
                                  09:00-12:00 and 12:00-17:00 do not overlap and an ordinary split-day
                                  schedule is accepted; 09:00-12:00 and 11:00-13:00 do, and are
                                  refused. An exact repeat is not an overlap — it is one criterion
                                  written twice, and collapses (or is refused for a conflicting
                                  `bidModifier`, below). Intervals on DIFFERENT days never interact.

                                  `bidModifier` is OPTIONAL PER INTERVAL: absent means no adjustment;
                                  present, it must be between 0.1 and 10.0 (-90%..+900%). An
                                  explicit 0 is REFUSED before any Google Ads request: Google's
                                  CampaignCriterion contract admits only 0.1..10.0 for an ad-schedule
                                  modifier and reserves 0 for a DEVICE exclusion, so a 0 would fail
                                  the criteria mutate after the budget and campaign exist. Omit
                                  `bidModifier` to serve at the normal bid in that window; to stop
                                  serving in it, remove the interval and keep at least one other
                                  (an empty schedule serves around the clock — there is no
                                  schedule-level "never serve").

                                  Omitted/empty, no schedule criteria are created and the campaign is
                                  eligible around the clock. Supplying ANY interval restricts the
                                  campaign to the intervals listed — Google treats the set as
                                  exhaustive, so a single Monday interval means a Monday-only campaign.

                                  ACCEPTED on `demand-gen` (#474) at the campaign level, but WITHOUT
                                  a `bidModifier` — only an unmodified schedule was probed there, so
                                  a modifier is refused. Accepted on `performance-max`, `video` and
                                  `display`; see `languages` for the levels.
deviceBidModifiers?:            — OPTIONAL per-device bid adjustments (LFXV2-2665). `device` is one of
  {device, bidModifier}[]         MOBILE, DESKTOP, TABLET (case-insensitive), plus CONNECTED_TV on
                                  `demand-gen` and `performance-max`; at most one entry per device
                                  the channel takes (3, or 4 on `demand-gen` and `performance-max`)
                                  and a device may appear only ONCE — two
                                  criteria for the same device are a conflict Google rejects after
                                  the campaign exists, and the caller plainly meant one of the two
                                  values.

                                  CONNECTED_TV is accepted on `demand-gen` (#474) and
                                  `performance-max` (#500) ONLY: `validateOnly` probes (2026-11-03,
                                  2026-11-05) accepted its exclusion on each. Google
                                  documents TV screens for Display and Video campaigns, so on those
                                  two the omission is this client's limitation rather than Google's,
                                  and is named as one: the documentation does not settle whether a
                                  TV-screen criterion there carries a bid modifier, and a wrong
                                  guess is rejected at the criteria mutate, after the campaign is
                                  paid for.

                                  `bidModifier` is REQUIRED here (unlike on `adSchedules`, where the
                                  absent case means "listed but unadjusted"; a device entry with no
                                  modifier would say nothing at all). Same 0.1..10.0 range, plus
                                  exactly 0 — the -100% opt-out that stops the campaign serving on
                                  that device. Unlike `adSchedules`, a device takes that 0.

                                  Omitted/empty, no device criteria are created and the campaign bids
                                  equally on every device.

                                  ACCEPTED on `demand-gen` (#474) at the campaign level with
                                  `bidModifier` 0 ONLY — the device exclusion is what the probe
                                  verified, so any other modifier is refused. ACCEPTED on `video`
                                  and `display`; see `languages` for the levels.

                                  ACCEPTED on `performance-max` (#500) with `bidModifier` 0 ONLY,
                                  for DESKTOP, MOBILE, TABLET and CONNECTED_TV. Google creates
                                  those four device rows on every Performance Max campaign itself
                                  (criterion ids 30000, 30001, 30002, 30004: Google's fixed platform
                                  ids), so the exclusion is an UPDATE of
                                  `customers/{customerId}/campaignCriteria/{campaignId}~{id}` with
                                  `updateMask: bid_modifier`, sent after the campaign exists in the
                                  same `campaignCriteria:mutate` as the language and schedule
                                  creates; `targetingCriterionIds` reports the updated rows' ids.
                                  REFUSED before any Google Ads request: any `bidModifier` other
                                  than 0 (a probe saw Google refuse 1.2 with
                                  OPERATION_NOT_PERMITTED_FOR_CAMPAIGN_TYPE; 1 adjusts nothing and
                                  is refused with its own message), and excluding all four devices
                                  (the campaign could not serve). If Google definitely REJECTS that
                                  mutate, the campaign is left PAUSED with its device rows
                                  unexcluded and none of the language or schedule criteria, and the
                                  error says so. If the outcome is UNCONFIRMED (a transport failure,
                                  a malformed 2xx response, or a result naming a different row), the
                                  batch may already have applied: the error says UNCONFIRMED, and
                                  the operator must check the campaign in Google Ads before retrying.

                                  Example: `"deviceBidModifiers": [{"device": "CONNECTED_TV",
                                  "bidModifier": 0}]` on `channel: "performance-max"`.
excludedAgeRanges?: string[]    — OPTIONAL demographic EXCLUSIONS (LFXV2-2665), attached as negative
excludedGenders?: string[]        campaign criteria on `search` and `video`, and as negative AD GROUP
                                  criteria on every `display` ad group (#829), beside
                                  `excludedIncomeRanges` and `excludedParentalStatuses` in the same
                                  mutate: the ad-group shape is the one Google documents and probes
                                  accepted for Display, the campaign-level one was never probed
                                  there. On `display` their ids are in
                                  `adGroupDemographicCriteriaIds` (and `adGroups[].demographicCriteriaIds`),
                                  not `targetingCriterionIds`. Age ranges are 18-24, 25-34, 35-44, 45-54, 55-64,
                                  65+ or UNDETERMINED (Google's own AGE_RANGE_* enum names are accepted
                                  too); genders are MALE, FEMALE or UNDETERMINED. At most 20 entries
                                  each, bounded independently.

                                  EXCLUSIONS only — positive demographic TARGETING exists on Display
                                  alone, as `displayDemographics` (#499), and Search can OBSERVE a
                                  dimension through `observedDemographics` (#497), both below. Google
                                  targets demographics by excluding the buckets you do not want, and
                                  UNDETERMINED covers every user whose demographic Google has not
                                  inferred, which on Search is a large share of traffic: excluding it
                                  narrows reach far more than the other buckets do.

                                  Omitted/empty, no demographic criteria are created and the campaign
                                  is eligible for every bucket.

                                  REFUSED rather than ignored on `demand-gen` (the message says to
                                  put them inside the Audience; see `languages`); ACCEPTED on `video`
                                  and `display`. On `performance-max` `excludedGenders` is REFUSED, and
                                  `excludedAgeRanges` is accepted as negative campaign criteria (ids in
                                  `targetingCriterionIds`) only where the deployment sets
                                  GOOGLE_ADS_PMAX_AGE_EXCLUSIONS_ENABLED to exactly "true" (C10,
                                  #1010; not yet probed), and refused otherwise. Excluding every age
                                  range, UNDETERMINED included, is refused there.
excludedIpAddresses?:           — OPTIONAL (C14, #1100): IPv4/IPv6 addresses or CIDR ranges (network
  string[]                        address only, never `/0`) sent as negative `IP_BLOCK` campaign
                                  criteria; repeats collapse, at most 500. SEARCH, DISPLAY and PERFORMANCE MAX only;
                                  refused on Demand Gen and Video. REFUSED unless
                                  GOOGLE_ADS_IP_EXCLUSIONS_ENABLED is exactly `"true"`.
excludedMobileAppCategories?:   — OPTIONAL (C14, #1100): positive mobile app category constant ids in
                                  canonical base-10 form, no leading zeros (or
  string[]                        `mobileAppCategoryConstants/<id>`) sent as negative
                                  `MOBILE_APP_CATEGORY` campaign criteria; repeats collapse, at most
                                  500. DISPLAY ONLY. REFUSED unless
                                  GOOGLE_ADS_APP_CATEGORY_EXCLUSIONS_ENABLED is exactly `"true"`.
excludedContentLabels?:         — OPTIONAL content suitability (G15, #966): Google content labels the
  string[]                        campaign's ads stay away from, each sent as a negative
                                  `CONTENT_LABEL` campaign criterion in the campaign's targeting
                                  criteria mutate (ids in `targetingCriterionIds`). One of
                                  SEXUALLY_SUGGESTIVE, BELOW_THE_FOLD, PARKED_DOMAIN, JUVENILE,
                                  PROFANITY, TRAGEDY, VIDEO, VIDEO_RATING_DV_G, VIDEO_RATING_DV_PG,
                                  VIDEO_RATING_DV_T, VIDEO_RATING_DV_MA, VIDEO_NOT_YET_RATED,
                                  EMBEDDED_VIDEO, LIVE_STREAMING_VIDEO or SOCIAL_ISSUES (Google's
                                  ContentLabelType names; case-insensitive, repeats collapse, at most
                                  20). DISPLAY and DEMAND GEN ONLY: REFUSED before any request on
                                  every other `channel` (Google's Performance Max criteria guide does
                                  not list content labels; new Video campaigns take them at account
                                  level only). Brand lists and brand-safety placement lists are not
                                  offered. Omitted/empty sends nothing, as before. REFUSED before
                                  any request, on any channel, unless the deployment sets
                                  GOOGLE_ADS_CONTENT_SUITABILITY_ENABLED to exactly `"true"`.
excludedIncomeRanges?:          — OPTIONAL demographic EXCLUSIONS (#473), attached as negative AD
  string[]                        GROUP criteria on every ad group the campaign gets — not campaign
excludedParentalStatuses?:        criteria like the two above off Display, because the ad group is the level the
  string[]                        2026-11-03 validateOnly probes verified. Income ranges are Google's
                                  `IncomeRangeType` enum: INCOME_RANGE_0_50, INCOME_RANGE_50_60,
                                  INCOME_RANGE_60_70, INCOME_RANGE_70_80, INCOME_RANGE_80_90,
                                  INCOME_RANGE_90_UP or INCOME_RANGE_UNDETERMINED (bare UNDETERMINED is
                                  accepted too); the numbers are household-income percentiles, not
                                  amounts. Parental statuses are PARENT, NOT_A_PARENT or UNDETERMINED.
                                  Case-insensitive, deduped, at most 20 entries each.

                                  `excludedIncomeRanges` is accepted on `search` and `display`.
                                  `excludedParentalStatuses` is accepted on `display` ONLY: Google
                                  refuses a parental-status criterion on a Search ad group
                                  (`OPERATION_NOT_PERMITTED_FOR_CONTEXT`), so `search` refuses it
                                  before any request. Both are REFUSED on every other `channel`.

                                  On `search` they ride in each ad group's criteria mutate with its
                                  keywords; on `display` they are one mutate after each ad group is
                                  created, before its audience criteria (#462), on every
                                  `displayAdGroups` entry when that list is set (#475). Their ids
                                  are in `adGroupDemographicCriteriaIds` (the first ad group's on
                                  both channels; every group's own are in
                                  `adGroups[].demographicCriteriaIds`).

                                  Positive demographic TARGETING on Display is `displayDemographics`;
                                  observation on Search is `observedDemographics`; both below.
observedDemographics?:          — OPTIONAL, SEARCH ONLY (#497). Puts whole demographic dimensions in
  string[]                        OBSERVATION mode on every Search ad group: `AGE_RANGE`, `GENDER`
                                  and/or `INCOME_RANGE` (case-insensitive, deduped). Each named
                                  dimension is declared `{targetingDimension, bidOnly: true}` in the
                                  ad group's `targetingSetting.targetRestrictions` (after `AUDIENCE`
                                  when `audienceSegments` are set), and every value of it — including
                                  UNDETERMINED — gets a positive ENABLED ad-group criterion
                                  (`ageRange` / `gender` / `incomeRange`) in the group's criteria
                                  mutate, for reporting and bid adjustments without narrowing reach.

                                  An exclusion in the same dimension keeps working: values in
                                  `excludedAgeRanges` / `excludedGenders` / `excludedIncomeRanges` get
                                  no observed criterion, so no value is both positive and negative. A
                                  dimension whose every value is excluded is refused.
                                  `PARENTAL_STATUS` is refused (Google refuses a parental-status
                                  criterion on a Search ad group, `OPERATION_NOT_PERMITTED_FOR_CONTEXT`),
                                  as is any other value. REFUSED before any request on every channel
                                  but `search`. Ids: `adGroups[].observedDemographicCriteriaIds` and
                                  `adGroupObservedDemographicCriteriaIds` (the first group's).

                                  validateOnly probes on 2026-11-06 (#497) accepted the ad group
                                  restrictions (AGE_RANGE, GENDER, INCOME_RANGE `bidOnly: true`) and
                                  the positive criteria (7 age, 3 gender, 7 income values, also
                                  beside a negative income value) on a paused LFX Search ad group;
                                  no such campaign has been created live yet. The field stays
                                  REFUSED before any request unless the deployment sets
                                  GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED to exactly `"true"`
                                  (off by default until lfx-v2-argocd turns it on).
sitelinks?:                     — OPTIONAL sitelink extensions (LFXV2-2665): extra links shown under the
  {text, description1?,           ad. `text` ≤25 runes, required and unique within the list.
   description2?, finalUrl}       `description1`/`description2` are ≤35 runes each and ALL-OR-NOTHING —
                                  one without the other is refused, because Google renders a sitelink
                                  with a single description line as if it had none, silently discarding
                                  copy the caller wrote. `finalUrl` is required and must be a servable
                                  http(s) URL; it is UTM-tagged by the same builder as the ad's own
                                  destination and must be ≤2084 bytes AFTER tagging. At most 20.

                                  ACCEPTED on `demand-gen` too (#474) — the one extension type that
                                  channel takes, verified by a `validateOnly` probe (2026-11-03) of
                                  a sitelink asset and its SITELINK campaign asset. Created and
                                  linked exactly as on Search, after the campaign criteria and
                                  before the ad groups; the ids are reported in `extensionAssetIds`
                                  / `extensionLinkIds`. Its `finalUrl` is tagged with Demand Gen's
                                  `utm_medium=display`, as the ads are (#476), not Search's
                                  `paid-search`.

                                  Lengths are RUNE counts, not the double-width WEIGHT the RSA copy
                                  uses, and over-long text is REFUSED rather than truncated: generated
                                  ad copy may be cut because this service wrote it, but extension text
                                  is written by a human for a reason.
callouts?: string[]             — OPTIONAL callout extensions (LFXV2-2665): short non-clickable phrases
                                  ("Free workshops"). ≤25 runes each, de-duplicated, at most 20.
structuredSnippets?:            — OPTIONAL structured-snippet extensions (LFXV2-2665): a header and the
  {header, values[]}[]            list it labels ("Courses: Kubernetes, Observability, Security").
                                  `header` ≤25 runes and unique within the list; 3..10 distinct `values`
                                  of ≤25 runes each — fewer than 3 is refused because Google will not
                                  serve the snippet. At most 10 snippets.

                                  The header is checked for SHAPE only, not against Google's published
                                  header vocabulary: the valid set is LANGUAGE-DEPENDENT and Google
                                  revises it, so a local list would refuse headers Google accepts. An
                                  unrecognised header is rejected upstream, after the campaign exists.

callExtensions?:                — OPTIONAL call extensions (LFXV2-2665): a phone number shown with the
  {countryCode, phoneNumber}[]    ad. `countryCode` is an ISO-3166-1 alpha-2 code (upper-cased before
                                  sending). `phoneNumber` may carry digits, spaces and `+-().` only —
                                  LETTERS are refused, because Google rejects vanity numbers such as
                                  1-800-FLOWERS — and must hold at least 4 digits and be ≤35 runes.
                                  De-duplicated on country plus digits-only number. At most 20.
promotions?:                    — OPTIONAL promotion extensions (LFXV2-2665): a discount shown with the
  {promotionTarget,               ad. `promotionTarget` (the thing discounted) is required, ≤25 runes
   discountPercent?,              and unique case-insensitively within the list.
   discountAmount?,
   ordersOverAmount?,             EXACTLY ONE discount arm is required — `discountPercent` (0 < p ≤ 100)
   currencyCode?,                 or `discountAmount`; supplying both or neither is refused, because
   promotionCode?, occasion?,     Google models them as a oneof and would pick for you. A percentage is
   languageCode?,                 sent as micros of a FRACTION (Google's 1,000,000 = 100%), so 25 becomes
   startDate?, endDate?,          250,000. `discountAmount` and `ordersOverAmount` each require
   redemptionStartDate?,          `currencyCode` (ISO-4217, three upper-case letters).
   redemptionEndDate?,
   finalUrl}[]                    At most ONE eligibility arm: `promotionCode` (≤20 runes) or
                                  `ordersOverAmount` — a promotion cannot be both code-gated and
                                  spend-gated.

                                  `occasion` is checked for SHAPE only (`^[A-Z][A-Z0-9_]*$`), not
                                  against Google's published occasion list, for the same reason
                                  structured-snippet headers are: the list is revised upstream and a
                                  local copy would refuse values Google accepts.

                                  The two date windows are ordered INDEPENDENTLY: an offer may be
                                  redeemable after the ad stops running, so `redemptionEndDate` is not
                                  required to fall inside `startDate`..`endDate`. Each window is
                                  `YYYY-MM-DD` and each requires its own start before its own end.

                                  `finalUrl` is required, UTM-tagged by the same builder as the ad's
                                  destination, and ≤2084 bytes after tagging. At most 20.
prices?:                        — OPTIONAL price extensions (LFXV2-2665): a table of offerings shown
  {type, priceQualifier?,         with the ad. `type` (e.g. `EVENTS`), `priceQualifier` (e.g. `FROM`)
   languageCode,                  and each offering's `unit` (e.g. `PER_DAY`) are SHAPE-checked only,
   offerings: {header,            like `occasion` above. `languageCode` is required.
     description, amount,
     currencyCode, unit?,         3..8 `offerings` — fewer than 3 is refused because Google will not
     finalUrl}[]}[]               serve the table. Per offering: `header` and `description` ≤25 runes
                                  each, `amount` with an ISO-4217 `currencyCode`, and a required
                                  `finalUrl` tagged and bounded exactly as above — EVERY row is its own
                                  clickable destination. Headers are de-duplicated case-insensitively;
                                  Google serves one row per header. At most 10 price extensions.

leadForms?:                     — OPTIONAL lead form (LFXV2-2665). The one extension that changes WHERE
  {businessName, headline,        THE LEAD GOES: the user's details are collected inside Google rather
   description,                   than at the registration URL, so a campaign that sets one is changing
   callToActionType,              what a conversion means for it. AT MOST ONE per campaign — Google
   callToActionDescription,       links a single lead form, so a second is refused here rather than
   privacyPolicyUrl,              created as an account-level asset and then rejected at the link.
   fields: string[],
   postSubmitHeadline?,           Required: `businessName` (≤25 runes), `headline` (≤30),
   postSubmitDescription?,        `description` (≤200), `callToActionDescription` (≤30),
   postSubmitCallToActionType?,   `callToActionType` (the button label, e.g. `SIGN_UP`),
   desiredIntent?,                `privacyPolicyUrl`, and at least one entry in `fields` — a form that
   customDisclosure?}[]           collects nothing cannot generate a lead. 1..12 `fields`, each an
                                  input-type name (`FULL_NAME`, `EMAIL`, …), de-duplicated on the type
                                  because Google renders one input per type.

                                  `privacyPolicyUrl` is required BY GOOGLE and is the one caller URL
                                  this client validates but does NOT UTM-tag: it is a link Google
                                  renders inside the form, not an ad destination, so tagging it would
                                  attribute a policy read as an ad click. It is otherwise held to the
                                  same checks as every destination — http(s) only, host required, no
                                  embedded credentials, ≤2084 bytes — and is reduced to scheme+host in
                                  `config_snapshot`.

                                  `postSubmitHeadline` (≤25 runes) and `postSubmitDescription` (≤200)
                                  are ALL-OR-NOTHING: one without the other renders a half-written
                                  thank-you screen. `postSubmitCallToActionType` stands alone — Google
                                  renders it on its own default screen too.

                                  `callToActionType`, `postSubmitCallToActionType`, `desiredIntent`
                                  (e.g. `HIGH_INTENT`) and every `fields` entry are SHAPE-checked only
                                  (`^[A-Z][A-Z0-9_]*$`), like `occasion` above. `customDisclosure`
                                  (≤200 runes) is only permitted on accounts Google has allow-listed
                                  for it, which this client cannot check — an account without the
                                  allow-list is refused at the mutate.

                                  `sitelinks`, `callouts` and `structuredSnippets` are accepted on
                                  `search` AND on `performance-max` (#461), where they are created and
                                  linked to the campaign by the same two requests and the same rules
                                  as on Search; `sitelinks` alone is accepted on `demand-gen` too
                                  (above). The other four extension fields are SEARCH ONLY, except
                                  that each is also accepted on `performance-max`, linked the same
                                  way, while its own flag is exactly "true" (C15, #1102):
                                  GOOGLE_ADS_PMAX_{CALL,PROMOTION,PRICE,LEAD_FORM}_ASSETS_ENABLED.
                                  Off, that type is refused on PMax naming its flag. All
                                  seven are REFUSED, not ignored, on every channel that does not take
                                  them. Omitted/empty, no assets are created and the ad serves with
                                  no extensions — the pre-LFXV2-2665 behaviour.

                                  IMAGE and LOCATION extensions, and the lead form's optional
                                  BACKGROUND IMAGE, are NOT supported. Each of the first two carries
                                  bytes — as does the background image — which would give the Search
                                  create path a network fetch phase it does not have today; a location
                                  extension cannot be created through this API at all — it is derived
                                  from a Business Profile linked to the account. A lead form without a
                                  background image renders on Google's default and is servable.
adGroups?:                      — OPTIONAL multiple themed ad groups (LFXV2-2665), each with its own
  {name, cpcBid?, keywords?,      keywords and up to 3 Responsive Search Ads. SEARCH ONLY and REFUSED on
   audienceSegments?,             every other `channel`: Demand Gen takes `demandGenAdGroups`
   negativeKeywords?,             instead, Display takes its own list (`displayAdGroups`), and
   ads?: {headlines?,             Performance Max has no ad groups at all. At most 20 groups, at
          descriptions?,          most 3 ads per group.
          path1?, path2?,
          headlinePins?,          An ad's `headlinePins`/`descriptionPins` pin its own lines by the
          descriptionPins?}[]}[]  campaign-level rules above and never inherit the campaign's pins.
                                  `negativeKeywords` (#473) are the group's OWN exclusions, attached as
                                  negative ad-group criteria in the same mutate as its keywords. They
                                  are added beside the campaign-level `negativeKeywords`, never
                                  inherited from them, and follow the same `text`/`matchType` rules
                                  and 60-entry cap. An ad's `path1`/`path2` follow the campaign-level
                                  rules above; an ad that sets neither takes the campaign-level pair.
                                  `name` is REQUIRED per group and is a THEME LABEL, not the full name:
                                  the created ad group is named `<composed campaign name> | <label>`,
                                  or `<label>` alone when `campaignName` is set (#766).
                                  Names must be distinct under simple case folding (Go's
                                  `strings.EqualFold`) — Google rejects duplicates at the mutate, by
                                  which point the earlier groups already exist.

                                  Every other key except `negativeKeywords` is a PER-FIELD override of
                                  the campaign-level value, and inheritance is per field rather than
                                  all-or-nothing: a group that sets only `keywords` keeps the
                                  campaign's `cpcBid`, audiences and ad copy. Omitting a key
                                  inherits; `cpcBid: 0` also inherits, since 0 already means "unset"
                                  on the campaign-level field. Each override is
                                  validated by the same rules as its campaign-level counterpart
                                  (`keywords`, `audienceSegments`, `cpcBid`, `headlines`,
                                  `descriptions` above), with the group's name in the error.

                                  Duplicate ad copy across two ads in a group is NOT refused — Google
                                  accepts it; it is wasteful, not invalid.

                                  Omitted/empty, exactly ONE ad group with ONE ad is created from the
                                  campaign-level fields, byte-for-byte what this config produced before
                                  the field existed. The groups are created in the order listed, and a
                                  failure partway through leaves the groups before it in place — the
                                  error names which group of how many failed and how many were created.
demandGenCreative?:             — OPTIONAL Demand Gen ad (LFXV2-2665). DEMAND GEN ONLY, and REFUSED on
  {marketingImages?: ImageRef[],  Search — the mirror of every SEARCH ONLY entry above. Supplying it is
   squareMarketingImages?:        what turns a Demand Gen campaign from a shell into one that can serve:
     ImageRef[],                  omitted, the campaign is still created with NO AD, exactly as before
   portraitImages?: ImageRef[],   this field existed, and a human must add creative in the Google Ads UI.
   tallPortraitImages?: ImageRef[],
   logoImages?: ImageRef[],       Each image entry is EITHER an https URL string OR an object
   headlines?: string[],          {"imageAssetId": "<uuid>"} naming a creative asset already stored for
   descriptions?: string[],       this brief; Google is handed uploaded image assets and never the URL.
   businessName?: string,         A URL is fetched by THIS SERVICE anonymously (no credentials are
   callToActionText?: string}     sent), following no redirects, refusing any address that is not a
                                  public IP, and accepting only PNG, JPEG and GIF; an animated GIF is
                                  REFUSED, because Google takes static images only (#808). An `imageAssetId` is
                                  NOT fetched — its bytes come from this service's own asset store — but
                                  runs through the identical format, decode, size and shape checks. Each
                                  body is capped at 5 MiB and the sum of every image in one creative at
                                  64 MiB, both counting stored assets. Every image is resolved and
                                  checked BEFORE the first budget mutate, so neither a bad URL nor an
                                  unreadable asset can strand a paid campaign. The 64 MiB total is a
                                  separate refusal from the per-image cap: images that each pass 5 MiB
                                  and every count and shape bound can still be refused on the sum.
                                  Fetching is sequential and bounded per image AND as a phase: it may
                                  spend at most HALF the request's remaining deadline, so a set of slow
                                  image hosts is refused here rather than leaving the campaign mutates
                                  to run out of time after something has been created.

                                  Each list has its own shape, checked against the decoded image:
                                    marketingImages          1.91:1, min 600x314
                                    squareMarketingImages    1:1,    min 300x300
                                    portraitImages           4:5,    min 480x600
                                    tallPortraitImages       9:16,   min 600x1067
                                    logoImages               1:1,    min 128x128
                                  Aspect ratios are allowed Google's documented +-1%. A URL must be
                                  https with a host, and an `imageAssetId` must name a creative asset
                                  stored for this brief. No entry may repeat within its list. A URL
                                  may also be written as an object, {"url": "<https url>"}. Two
                                  entries of ONE list may not carry identical bytes either (two URLs
                                  serving one file, or a URL and a stored asset), checked after the
                                  fetch and before the budget: Google stores identical content as
                                  one asset, so the list would hold it twice and be refused after
                                  the campaign exists. The refusal names both positions. The same
                                  image in two DIFFERENT lists (a square marketing image that is
                                  also the logo) is accepted.

                                  At most 20 marketing images COMBINED across the four marketing lists
                                  (not 20 each), and at least one `marketingImages` OR one
                                  `squareMarketingImages` — Google requires each when the other is
                                  absent, so neither alone is mandatory and the pair is. Logos are
                                  counted separately: 1-5, at least one REQUIRED.

                                  `headlines` 1-5 (<=30 weighted chars) and `descriptions` 1-5 (<=90).
                                  These are NOT the RSA counts above (3-15 / 2-4) even though the width
                                  limits coincide. `businessName` is REQUIRED, <=25 weighted chars;
                                  `callToActionText` is optional; when set it must be one of Learn more, Sign up,
                                  Apply now, Book now, Visit site, Contact us, Download, Subscribe, See more,
                                  Shop now, Get quote, Get offer, Call now or Donate now (`demandGenCallToActions`;
                                  NOT the Display set). Matched ignoring case and spacing and sent in that spelling;
                                  anything else (e.g. Register) is refused before any write. Over-long copy is
                                  REFUSED, not truncated — unlike the RSA `headlines`/`descriptions`
                                  above, because a Demand Gen ad is created from exactly what you named.

                                  The ad is created PAUSED, like every other resource this service
                                  creates. The result carries `creativeAssetIds` and `adId`; a failure
                                  after the assets upload still reports the asset ids, so a retry does
                                  not lose them. The same validation runs on the `adoptExisting` path.
demandGenVideoCreative?:        — OPTIONAL Demand Gen VIDEO responsive ad (#460). DEMAND GEN ONLY,
  {youtubeVideoIds?: string[],    and REFUSED on every other `channel`. The ALTERNATIVE to
   logoImages?: ImageRef[],       `demandGenCreative` on the same ad group: setting both is
   headlines?: string[],          REFUSED, since the pair describes one ad (use `demandGenAds`, or
   longHeadlines?: string[],      a group's `ads`, for an image ad and a video ad side by side).
   descriptions?: string[],       Not the `video` channel's `videoCreative`: that is a different
   businessName?: string,         ad type on a channel the API cannot create.
   callToAction?: string}
                                  `youtubeVideoIds` 1-5, bare ids — a URL is refused, as on
                                  `videoCreative`. `logoImages` exactly ONE, 1:1 and at least
                                  128x128, taking both `demandGenCreative` image shapes and
                                  fetched or loaded and checked BEFORE the budget mutate under the
                                  same rules. `headlines` 1-5 (<=40 weighted chars — a
                                  validateOnly probe on 2026-11-03 accepted 40 and refused 41; NOT
                                  the image ad's 30), `descriptions` 1-5 (<=90) and
                                  `longHeadlines` 1-5 (<=90), REQUIRED; the probe accepted 90 for
                                  both. `businessName` REQUIRED, <=25. `callToAction` is optional
                                  and must be one of SIGN_UP, LEARN_MORE, BOOK_NOW, VISIT_SITE,
                                  WATCH_NOW, APPLY_NOW, CONTACT_US, DOWNLOAD, GET_QUOTE, SUBSCRIBE,
                                  SHOP_NOW — exactly the values a validateOnly probe on 2026-11-14
                                  (#604) accepted, in that spelling; anything else is REFUSED,
                                  including a lower-case or label spelling ("Sign up" is not a
                                  value: Google answers 400 "Invalid value"), and REGISTER and
                                  GET_STARTED, which are not CallToActionType values at all. One logo and a
                                  required long headline are this service's conservative reading
                                  of the shape the probe accepted, not Google limits cited
                                  elsewhere.

                                  Built as the logo by `assets:mutate`, then ONE atomic
                                  `googleAds:mutate` creating the YouTube and call-to-action
                                  assets and the PAUSED ad that names them; the ad's `name` (which
                                  Google requires for this ad type) is
                                  `<ad group name> - Video ad`, at most 255 characters (Google's
                                  Ad.name limit, probed: 256 is TOO_LONG), refused before the
                                  budget mutate when longer. The result carries
                                  `creativeAssetIds` (logo, videos, call to action) and `adId`; a
                                  failure of the atomic request means none of its assets or the ad
                                  exist, an ambiguous one is UNCONFIRMED. A short 2xx is UNCONFIRMED
                                  and still records each same-account asset id it carried, and so
                                  does a full-length 2xx with an unusable asset result: every
                                  same-account id in it is recorded once, wherever the bad result
                                  sits, and the error names the first bad index.
demandGenAds?:                  — OPTIONAL several ads in the single Demand Gen ad group (#474).
  {name: string,                  DEMAND GEN ONLY, and REFUSED on every other `channel`. INSTEAD of
   creative?:                     `demandGenCreative` / `demandGenVideoCreative`, which must then be
     <demandGenCreative>,         empty; with `demandGenAdGroups`, set each group's `ads` instead.
   videoCreative?:                At most 5 (a service bound, as for ad groups: every ad's images
     <demandGenVideoCreative>}[]  are held before the budget mutate and every ad adds mutates after
                                  the campaign exists). Two video ads in one Demand Gen ad group
                                  were accepted by a `validateOnly` probe (2026-11-03). Several
                                  IMAGE ads, or a mix of image and video ads, in one group were NOT
                                  probed; the service admits them all the same, so that multiplicity
                                  is unverified against the live API. They are admitted because each
                                  extra image ad sends exactly the requests the single image ad
                                  sends (its own assets, then its own ad); only the count per group
                                  is new. A refusal of ad 2+ lands after the campaign and ad group
                                  exist and is reported per ad.

                                  `name` is REQUIRED and a label, unique ignoring case within the
                                  group. Each ad takes EXACTLY ONE of `creative` / `videoCreative`,
                                  under those fields' rules. A video ad's `name` is
                                  `<ad group name> - <name>`, at most 255 characters (refused before
                                  the budget mutate when longer); an image ad sends no ad name, as
                                  before, and the label only names it in the step lines.

                                  The ads are created in order, each by its own requests exactly as
                                  the single ad is. With TWO OR MORE ads the ad group is reported in
                                  `adGroups`: every created ad's id in `adIds`, `plannedAds` (how
                                  many were asked for), and `ads` — one `{name, id,
                                  creativeAssetIds}` per ad attempted, each with its OWN assets.
                                  With one ad nothing changes from the single ad: no `adGroups`
                                  entry, only the scalar `adId`. Either way `adId` and
                                  `creativeAssetIds` are the FIRST ad's. A failure on ad j returns
                                  ads 1..j-1 complete, ad j in `ads` with no `id` and whatever
                                  assets it got (the orphans to reconcile), and the error
                                  (UNCONFIRMED when the outcome is unknown).

                                  Launch flips every ad in `adIds`. A group with fewer `adIds`
                                  than `plannedAds` is incomplete: its created ads are still
                                  flipped, and the group is logged as `incomplete_ad_groups`
                                  rather than read as complete.
demandGenAdGroupName?: string   — OPTIONAL name of the SINGLE Demand Gen ad group (#781), such as
                                  its targeting type (`Prospecting`, `Retargeting`). DEMAND GEN
                                  ONLY, REFUSED on every other `channel` and beside
                                  `demandGenAdGroups` (which names each group itself). Sanitized
                                  like every name part; blank after that is REFUSED (omit it for
                                  the default). The group is named `<name>` alone when
                                  `campaignName` is set (#766), else `<event name> - Demand Gen |
                                  <name>`, at most 255 characters; the single ad's name is built
                                  on it. Omitted, the group is `<event name> - Demand Gen`
                                  (`<event name> - Display` before #781; existing campaigns keep
                                  theirs). Every refusal lands before the budget mutate. No
                                  deployment flag.
demandGenAdGroups?:             — OPTIONAL several Demand Gen ad groups (#460). DEMAND GEN ONLY,
  {name: string,                  and REFUSED on every other `channel`. At most 5 (a service
   audience?: string,             bound: every group's images are held before the budget mutate,
   demographics?:
     <demandGenDemographics>,
   creative?:                     and every group adds mutates after the campaign exists).
     <demandGenCreative>,
   videoCreative?:                `name` is REQUIRED and a label: the ad group is named
     <demandGenVideoCreative>,    `<event name> - Demand Gen | <name>` (`- Display` before #781; `<name>` alone when `campaignName`
                                  is set, #766), at most 255 characters; names
   ads?: <demandGenAds>}[]        equal under simple case folding (Go's `strings.EqualFold`, as on
                                  Search's `adGroups` and `displayAdGroups`) are REFUSED (Google
                                  refuses `DUPLICATE_ADGROUP_NAME`, but only after the earlier
                                  groups exist). Each group takes EXACTLY ONE of
                                  `creative` / `videoCreative`, under those fields' rules, or an
                                  `ads` list under `demandGenAds`' rules (#474), and an optional
                                  `audience` under `demandGenAudience`'s, gate included: unless the
                                  deployment sets GOOGLE_ADS_DEMAND_GEN_AUDIENCE_ENABLED to exactly
                                  "true", a create naming any group's `audience` is refused before
                                  the budget mutate, naming the entries to clear; a group
                                  without one is unaffected. An optional `demographics` (#518)
                                  builds that group a NEW Audience of its own, the same object and
                                  rules as `demandGenDemographics` (gates and `global_marketing_ops`
                                  for its `audienceSegments`/`customAudiences` included); see
                                  `demandGenDemographics` for the per-group rules. `geoTargets`,
                                  `excludedGeoTargets` and `languages` apply to EVERY group. With
                                  this list, `demandGenCreative`, `demandGenVideoCreative`,
                                  `demandGenAds` and `demandGenAudience` must be empty. Every image
                                  across every group and ad is fetched in one pre-budget phase that
                                  shares the 64 MiB total.

                                  Omitted/empty, the single ad group is created exactly as before.
                                  The groups are created in order; each is reported in `adGroups`
                                  (`name`, `id`, `adIds`, `plannedAds`, `ads`,
                                  `audienceCriteriaIds`, `geoCriterionIds`,
                                  `targetingCriterionIds`, and `creativeAssetIds` — the group's
                                  first ad's; `ads` holds each ad's), appended before its mutate,
                                  so a failure on group k returns groups 1..k-1 complete and what
                                  exists of k. `adGroupId`/`adId` and the other scalar fields are
                                  the FIRST group's. Launch flips every group's ads, and logs a
                                  group with fewer `adIds` than `plannedAds` as incomplete.
                                  Every ad in every group carries the same tagged final URL
                                  (`utm_medium=display`) and its own `utm_campaign`; the campaign
                                  sets no `utmcampaign` custom parameter (#476, #828).
performanceMaxCreative?:        — OPTIONAL Performance Max ASSET GROUP (LFXV2-2665). PERFORMANCE MAX
  {marketingImages?: ImageRef[],  ONLY, and REFUSED on every other `channel`. Performance Max has no ad
   squareMarketingImages?:        groups and no ads: this field IS its creative. Omitted, the campaign
     ImageRef[],                  is still created, with no asset group — reconcilable in the Google Ads
   portraitImages?: ImageRef[],   UI, and the same shape `adoptExisting` needs for a campaign whose asset
   logoImages?: ImageRef[],       group was built by hand.
   landscapeLogoImages?:
     ImageRef[],                  Image entries take both shapes `demandGenCreative` defines — an https
   headlines?: string[],          URL THIS SERVICE fetches, or {"imageAssetId": "<uuid>"} naming a stored
   longHeadlines?: string[],      creative asset, not fetched but checked identically — under exactly
   descriptions?: string[],       that field's rules (anonymous, no redirects, public IPs only, 5 MiB per
   businessName?: string,         image, 64 MiB per creative, PNG/JPEG/GIF only, every image resolved and
                                  checked BEFORE the first budget mutate). Google never gets the URL.
                                  Two entries of one image list may not carry identical bytes (see
                                  `demandGenCreative`).
   youtubeVideoIds?: string[],
   assetGroupName?: string,       Each list has its own shape, checked against the decoded image:
   path1?: string,                  marketingImages          1.91:1, min 600x314
   path2?: string}                  squareMarketingImages    1:1,    min 300x300
                                    portraitImages           4:5,    min 480x600
                                    logoImages               1:1,    min 128x128
                                    landscapeLogoImages      4:1,    min 512x128
                                  Ratios are allowed Google's documented ±1%.

                                  BOTH a `marketingImages` and a `squareMarketingImages` entry are
                                  REQUIRED — unlike Demand Gen, where either satisfies the other. At
                                  most 20 marketing images COMBINED across the three marketing shapes.
                                  `logoImages` 1-5, at least one REQUIRED; `landscapeLogoImages`
                                  optional, at most 5.

                                  The text counts are Performance Max's OWN and are NOT Demand Gen's:
                                  `headlines` 3-15 (≤30 weighted chars) against Demand Gen's 1-5,
                                  `longHeadlines` 1-5 (≤90) as a SEPARATE field type, `descriptions`
                                  2-5 (≤90) of which at least ONE must fit ≤60 weighted chars for the
                                  short slot Google renders on constrained surfaces — checked as ANY
                                  entry, not the first. `businessName` is REQUIRED, ≤25 weighted chars.
                                  Over-long copy is REFUSED, not truncated.

                                  `youtubeVideoIds` are optional, at most 5, and are IDs — a YouTube
                                  URL is refused rather than parsed, because guessing which part of a
                                  URL is the id is how the wrong video gets attached. `assetGroupName`
                                  defaults to `<eventName> - Asset Group`. `path1`/`path2` are the
                                  display-path segments rendered after the domain, ≤15 runes each,
                                  refusing whitespace, control characters and `/?#&=`; `path2`
                                  without `path1` is REFUSED rather than promoted or dropped.

                                  The asset group is created PAUSED, matching the campaign. It takes
                                  TWO mutates — the assets, then the group TOGETHER WITH the links
                                  that carry each asset's field type, in one atomic request, because
                                  Google refuses an asset group created apart from its links; the
                                  links use the resource names Google RETURNED, never rebuilt ones.
                                  The result carries `creativeAssetIds` and `assetGroupId`, so a
                                  failure after the assets upload does not lose them. The same
                                  validation runs on the `adoptExisting` path.
performanceMaxSearchThemes?:    — OPTIONAL search themes for the asset group (#461): free text naming
  string[]                        searches the campaign is for ("kubecon", "kubecon agenda"). A HINT
                                  to Google, not keyword targeting. Each is trimmed and must be
                                  non-empty and ≤80 characters (Google refuses longer); duplicates,
                                  compared case-insensitively, are REFUSED rather than collapsed, so
                                  the count in the Google Ads UI is the count sent. At most 50 per
                                  asset group — verified by a validateOnly probe on 2026-11-03 (a
                                  51st is refused with RESOURCE_LIMIT); Google's help page still
                                  says 25.
performanceMaxAudienceSignal?:  — OPTIONAL ONE audience signal for the asset group (#461): an EXISTING
  string                          Google Ads audience, as a numeric id or a
                                  `customers/<id>/audiences/<id>` resource name, the id a positive
                                  canonical number ("0" and "007" are REFUSED, as on
                                  `demandGenAudience`). This service does not build audiences. A
                                  resource name naming ANOTHER customer is REFUSED — an audience
                                  belongs to the account that built it — and so is a value that is
                                  only whitespace. One, because Google allows one audience signal
                                  per asset group.

                                  The check holds the Audience to the connected Google Ads account,
                                  which every foundation shares, so a signal requires
                                  global_marketing_ops on the project at create (403 without it, 503
                                  when the check cannot be made). The field
                                  is a per-deployment opt-in, OFF by default: unless the deployment
                                  sets GOOGLE_ADS_PMAX_AUDIENCE_SIGNAL_ENABLED to exactly "true", a
                                  create naming it is refused before the budget mutate, whatever
                                  the value and whatever the `channel`. `performanceMaxSearchThemes`
                                  (free text) and the Performance Max extensions (text and the
                                  campaign's own URLs) name no account resource and are not gated.

                                  Both are PERFORMANCE MAX ONLY and REFUSED on every other `channel`,
                                  and REFUSED on `performance-max` too when `performanceMaxCreative` is
                                  absent: a signal attaches to the asset group, and without the
                                  creative none is created. Every check runs BEFORE the first budget
                                  mutate, and on the `adoptExisting` path.

                                  The signals are created AFTER the asset group and its links, in ONE
                                  atomic request: themes in the order given, then the audience. A
                                  refusal there means none exists; an ambiguous outcome is reported
                                  UNCONFIRMED. Either way the campaign, the asset group and its links
                                  are already in place and the result carries them. The result's
                                  `assetGroupSignalIds` are the created signals' criterion ids.
performanceMaxFinalUrlExpansion?: — OPTIONAL, PERFORMANCE MAX ONLY (#830). true opts the campaign IN
  boolean                         to final-URL expansion: `campaign.assetAutomationSettings` carries
                                  FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION as OPTED_IN, and a step
                                  says so (Google may then send traffic to other pages of the site,
                                  whose URLs need not carry the final URL's UTM parameters). Omitted
                                  or false keeps the OPTED_OUT every Performance Max create has sent.
                                  true on any other `channel` is REFUSED before anything is created;
                                  false is accepted anywhere. A value that is not a JSON boolean
                                  fails the config decode, before anything is created. No
                                  deployment flag.
performanceMaxUrlExclusions?:   — OPTIONAL, PERFORMANCE MAX ONLY (C11, #1085), and only with
  [{url: string,                  `performanceMaxFinalUrlExpansion: true`. Pages expansion must not
    match?: string}]              reach, sent as negative `webpage` campaign criteria with the other
                                  campaign criteria (ids in `targetingCriterionIds`). `match` is
                                  "contains" (default; a path or substring) or "equals" (a full
                                  http(s) URL). At most 100. REFUSED unless
                                  GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED is exactly "true". Not yet
                                  probed.
performanceMaxPageFeed?:        — OPTIONAL, PERFORMANCE MAX ONLY (C11 part 2, #1092). The pages
  {pages: [{url: string,          Google should use: PAGE_FEED assets in one asset set linked to the
    labels?: string[]}]}          campaign, before the asset group (ids in `pageFeedAssetIds` and
                                  `pageFeedAssetSetId`; the set is named "LFX page feed <campaign
                                  id>"). Each url is a full http(s) URL of at most 2048 characters,
                                  with no whitespace, control characters or user info, named once
                                  (a repeat is refused). At most 100 pages. Labels: at most 10 a
                                  page, each non-empty, at most 100 characters and free of control
                                  characters; exact repeats collapse. REFUSED unless
                                  GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED is exactly "true". Not yet
                                  probed.
videoCreative?:                 — OPTIONAL Video RESPONSIVE VIDEO AD (LFXV2-2665). VIDEO ONLY, and
  {youtubeVideoIds?: string[],    REFUSED on every other `channel`.
   headlines?: string[],
   longHeadlines?: string[],      **THE GOOGLE ADS API CANNOT CREATE A VIDEO CAMPAIGN, so this field is
   descriptions?: string[],       reached only on the `adoptExisting` path.** Google's Video overview
   callToActions?: string[]}      says so without qualification; a `channel: "video"` CREATE is refused
                                  by `CreateVideoCampaign`'s first statement, before any request is
                                  sent, so no budget is left behind. FETCHING, reporting, adoption, the
                                  activation gate and monitoring are all unaffected — only creation is
                                  impossible. Everything described below is the validation this field
                                  gets on adoption, and the cascade it describes is retained in the
                                  code, unexported and deliberately unreachable, so that the channel
                                  can be created the day Google supports it.

                                  Omitted, an adopted campaign and its ad group carry NO AD —
                                  reconcilable in the Google Ads UI, and the shape `adoptExisting`
                                  needs for a campaign whose ad was built by hand. The closing step
                                  says NO AD in those words so an operator is never told a campaign is
                                  ready when nothing can serve.

                                  Unlike every other creative field here, this one carries NO URLs and
                                  this service fetches NOTHING. A YouTube video stays on YouTube and is
                                  referenced by its BARE id: `youtubeVideoIds` are ids, not watch URLs,
                                  and a URL is REFUSED rather than parsed — guessing which part of a URL
                                  is the id is how the wrong video gets attached. 1-5 ids, each checked
                                  against YouTube's id alphabet. Because there is no fetch phase at all,
                                  the Video cascade has no network I/O before its first budget mutate.

                                  The text counts and widths are Video's OWN and are NOT Demand Gen's or
                                  Performance Max's: `headlines` 1-5 at ≤15 WEIGHTED chars (not 30 —
                                  VIDEO_ACTION renders a short headline), `longHeadlines` 1-5 at ≤90 as
                                  a SEPARATE field type, `descriptions` 1-5 at ≤70 (not 90), and
                                  `callToActions` 0-5 at ≤10. Headlines, long headlines and descriptions
                                  are each REQUIRED when a creative is supplied; `callToActions` is
                                  optional and ABSENT means Google supplies its own default — an empty
                                  list is never sent, because that would mean "no call to action".
                                  Over-long copy is REFUSED, not truncated.

                                  The ad group is type `VIDEO_RESPONSIVE` and is created PAUSED, as
                                  every channel's ad group is (#535); the AD is created PAUSED, as is
                                  the campaign. Nothing serves until the status toggle's ACTIVATE
                                  cascade enables the ad group and ad, then the campaign. It
                                  takes TWO mutates — the video assets, then the ad that references the
                                  resource names Google RETURNED, never rebuilt ones. The result carries
                                  `creativeAssetIds` and `adId`, so a failure after the assets are
                                  created does not lose them, and an AMBIGUOUS failure (5xx, timeout, a
                                  malformed or short 2xx, a resource name naming another account or
                                  another ad group) is reported UNCONFIRMED rather than failed, so a
                                  retry does not create a second ad. The same validation runs on the
                                  `adoptExisting` path.
displayCreative?:               — OPTIONAL Display RESPONSIVE DISPLAY AD (LFXV2-2665). DISPLAY ONLY, and
  {marketingImages?: ImageRef[],  REFUSED on every other `channel`. Omitted, the campaign and its ad
   squareMarketingImages?:        group are still created with NO AD — reconcilable in the Google Ads
     ImageRef[],                  UI, and the shape `adoptExisting` needs for a campaign whose ad was
   logoImages?: ImageRef[],       built by hand. The closing step says NO AD in those words so an
   squareLogoImages?: ImageRef[], operator is never told a campaign is ready when nothing can serve.
   headlines?: string[],
   longHeadline?: string,         Image entries take both shapes `demandGenCreative` defines — an https
   descriptions?: string[],       URL THIS SERVICE fetches, or {"imageAssetId": "<uuid>"} naming a stored
   businessName?: string,         creative asset, not fetched but checked identically — under exactly
   callToActionText?: string,     that field's rules (anonymous, no redirects, public IPs only, 5 MiB per
                                  image, 64 MiB per creative, PNG/JPEG/GIF only, every image resolved and
                                  checked BEFORE the first budget mutate). Google never gets the URL.
                                  Two entries of one image list may not carry identical bytes (see
                                  `demandGenCreative`).

   youtubeVideoIds?: string[],    C13 options (#1096), all OPTIONAL and REFUSED unless
   mainColor?: string,            GOOGLE_ADS_DISPLAY_CREATIVE_OPTIONS_ENABLED is "true" (here and
   accentColor?: string,          on each `displayAdGroups[].creative`): `youtubeVideoIds` bare ids,
   allowFlexibleColor?: boolean,  at most 5, no repeats; `mainColor` and `accentColor` "#RRGGBB",
   formatSetting?: string}        both or neither; `allowFlexibleColor` false only with both
                                  colours, and sent as true when colours are set without it;
                                  `formatSetting` ALL_FORMATS, NON_NATIVE or NATIVE.

                                  FOUR image slots, and they are neither Demand Gen's five nor
                                  Performance Max's five — there is no portrait shape here, and
                                  `squareLogoImages` exists on neither sibling:
                                    marketingImages          1.91:1, min 600x314
                                    squareMarketingImages    1:1,    min 300x300
                                    logoImages               4:1,    min 512x128
                                    squareLogoImages         1:1,    min 128x128
                                  Ratios are allowed Google's documented ±1%.

                                  The two MARKETING arrays are EACH required — at least one
                                  `marketingImages` AND at least one `squareMarketingImages`, as on
                                  `performanceMaxCreative` and unlike `demandGenCreative`, whose pair
                                  is reciprocal — and a creative missing either is refused by name.
                                  At most 15 marketing images COMBINED across the two shapes. BOTH
                                  logo arrays are OPTIONAL and share ONE ceiling of 5 combined: a
                                  ceiling with no floor, unlike Demand Gen, which refuses an ad with
                                  no logo.

                                  `longHeadline` is a SINGLE STRING, not a list — the one place this
                                  channel's shape departs from Performance Max and Video, which both
                                  take a list of long headlines. It is REQUIRED when a creative is
                                  supplied, ≤90 weighted chars. `headlines` 1-5 (≤30), `descriptions`
                                  1-5 (≤90), `businessName` REQUIRED ≤25 — all weighted chars.
                                  `callToActionText` is OPTIONAL, and ABSENT means Google supplies its own
                                  button text. When set it must be one of Learn more, Sign up, Apply now, Book now,
                                  Visit site, Contact us, Download, Subscribe, See more, Shop now, Get quote, Get
                                  offer, Call now, Install, Order now, Try now, Read more or Explore
                                  (`displayCallToActions`; NOT the Demand Gen set), matched ignoring case and
                                  spacing and sent in that spelling; anything else (e.g. Register) is refused
                                  before any write. Over-long copy is REFUSED, not
                                  truncated.

                                  Google's EDITORIAL rules are refused before the budget mutate too
                                  (#833), because Google enforces them only at the ad, the last
                                  mutate: no emoji (a plain ✓, ★, ♯ or ↗ is fine; ↗️ with its emoji
                                  selector is not) or half-width katakana
                                  in any field; no `!` in a
                                  headline or the long headline (a description may carry one); no
                                  bullets or `*word*` emphasis; no punctuation or symbol repeated
                                  back to back (`!!`, `??`, `$$`), and no `..` or `....` (`...` is
                                  fine); no letters separated by periods (`F.L.O.W.E.R.S`); no
                                  all-caps word of six letters or more (AGNTCY, CAMARA, CHAOSS,
                                  NVIDIA and SPIFFE excepted; ELISA, FINOS, OPNFV and SPIRE are
                                  listed names too),
                                  no line written entirely in capitals — three or more words, 15 or
                                  more capitals and at least one word of five letters or more, the
                                  listed names and any word carrying a digit, such as a coupon
                                  code ("SUMMER26"), not counted (so "CNCF LFX OSPO SPDX" and "FINOS ONAP
                                  CNCF SPDX" pass, "CNCF LFX OSPO EVENT" does not) — and no
                                  alternating case
                                  (`FlOwErS`). `businessName` gets only the character rule. The
                                  refusal names the field, e.g. "headline 2". If Google still
                                  refuses the ad on policy, the job result names the field and
                                  Google's policy topic: "Google Ads policy refused headline 2
                                  [TOPIC]", prefixed "ad group 2 of 3: " when
                                  `displayAdGroups` is set.

                                  The ad group (every `displayAdGroups[]` entry included) is type
                                  `DISPLAY_STANDARD` and is created PAUSED, as every channel's ad group
                                  is (#535); the AD is created PAUSED, as is the campaign, and the
                                  status toggle's ACTIVATE cascade enables them children first. The campaign
                                  carries NO `advertisingChannelSubType` — the deliberate contrast with
                                  Video, which pins `VIDEO_ACTION`. It takes TWO mutates — the image
                                  assets, then the ad that references the resource names Google
                                  RETURNED, never rebuilt ones. The result carries `creativeAssetIds`
                                  and `adId`, so a failure after the assets are created does not lose
                                  them, and an AMBIGUOUS failure is reported UNCONFIRMED rather than
                                  failed, so a retry does not create a second ad. The same validation
                                  runs on the `adoptExisting` path.
displayAdGroupName?: string     — OPTIONAL name of the SINGLE Display ad group (#810), such as its
                                  targeting type (`Prospecting`, `Retargeting`), as
                                  `demandGenAdGroupName` is for Demand Gen. DISPLAY ONLY, REFUSED on
                                  every other `channel` and beside `displayAdGroups` (which names
                                  each group itself). Sanitized like every name part; blank after
                                  that is REFUSED (omit it for the default). The group is named
                                  `<name>` alone when `campaignName` is set (#766), else `<event
                                  name> - Display Network | <name>`, at most 255 characters.
                                  Omitted, the group is `<event name> - Display Network`, which is
                                  held to 255 characters too (#809). Every refusal lands before the
                                  budget mutate. No deployment flag.
displayAdGroups?:               — OPTIONAL several named Display ad groups (#475), each with its own
  {name, creative,                responsive display ad and audiences — the shape of a Display campaign
   audienceSegments?,             split into, say, Retargeting and Prospecting. DISPLAY ONLY, and
   customAudiences?,              REFUSED on every other `channel`. At most 5 groups.
   customAffinities?,
   userInterests?,                `name` is REQUIRED and is a label: the ad group is named
   combinedAudiences?,            `<event> - Display Network | <name>` (`<name>` alone when
   excludedAudienceSegments?,     `campaignName` is set, #766), at most 255 characters, and
   cpcBid?, cpmBid?}[]
                                  two names equal under simple case folding (Go's
                                  `strings.EqualFold`, so `ſ` matches `s` and KELVIN SIGN matches
                                  `k`) are refused, as on Search's `adGroups`. `creative` is
                                  REQUIRED and takes the `displayCreative` shape and rules, images
                                  included. The five audience lists take the shapes and rules of the
                                  campaign-level fields of the same names and are attached as
                                  TARGETING on that group alone; every group with audiences is
                                  created with the AUDIENCE bidOnly false targeting setting.
                                  `excludedAudienceSegments` excludes user lists from that group
                                  alone, as negative ad-group criteria; a list a group both targets
                                  and excludes, or that the campaign already excludes, is refused. A
                                  refusal names the group — by its position when the name itself is
                                  what is refused. `cpcBid` is that group's manual CPC bid, under the
                                  campaign-level `cpcBid` rules and flag (C9, #1006); omitted, the group
                                  inherits the campaign-level one.
                                  `cpmBid` is that group's viewable CPM bid, under the campaign-level
                                  `cpmBid` rules and flag (C27 part 2, #1104); omitted, it inherits too.

                                  A group's `audienceSegments`, `customAudiences`,
                                  `customAffinities` and `excludedAudienceSegments` sit behind the
                                  same flag as the campaign-level lists: unless the
                                  deployment sets GOOGLE_ADS_DISPLAY_AUDIENCES_ENABLED to exactly
                                  "true", a create naming any of them, on any group, is refused
                                  before the budget mutate, naming each one
                                  (`displayAdGroups entry 2 excludedAudienceSegments`). Each also
                                  requires global_marketing_ops on the project at create, and the 403
                                  names it the same way. A group's
                                  `userInterests`, name and creative are not gated. A group's
                                  `combinedAudiences` (#972) sits behind its own flag,
                                  GOOGLE_ADS_COMBINED_AUDIENCES_ENABLED, refused the same way while
                                  it is not exactly "true", and also requires global_marketing_ops.

                                  With the list set, `displayCreative`, `audienceSegments`,
                                  `customAudiences`, `customAffinities`, `userInterests` and
                                  `combinedAudiences` must be empty — they describe the single group the list replaces — while
                                  geo, the other campaign criteria, `excludedPlacements` and
                                  `excludedAudienceSegments` stay campaign-level and cover every group.
                                  Every group's images are fetched in ONE pass before the budget mutate,
                                  under one 64 MiB total for the whole campaign.

                                  Each group's ad group, income and parental exclusions
                                  (`excludedIncomeRanges` / `excludedParentalStatuses`, applied to
                                  every group), audience criteria and user-list exclusions are
                                  created in order, then the campaign-level exclusions, then each
                                  group's image assets and ad, so every criteria step runs before
                                  any ad. Every ad's final URL carries the Display tracking
                                  (`utm_medium=display`). The result lists every group in
                                  `adGroups` ({name, id, adIds, demographicCriteriaIds,
                                  audienceCriteriaIds, excludedAudienceCriteriaIds,
                                  creativeAssetIds}); the scalar `adGroupId`, `adId`,
                                  `adGroupDemographicCriteriaIds`, `audienceCriteriaIds` and
                                  `creativeAssetIds` are the FIRST group's. A failure returns what exists: a group whose ad group
                                  create failed is listed with no id; a failure in the ad pass
                                  leaves that group and every later one listed with its id and no
                                  `adIds`, and the error names the later groups. An ambiguous
                                  outcome is UNCONFIRMED. A status toggle cascades over every
                                  group's ad. Omitted, the campaign gets the single ad group it
                                  always had, byte-for-byte. The same validation runs on the
                                  `adoptExisting` path.

displayDemographics?:           — OPTIONAL, DISPLAY ONLY (#499). Positive demographic TARGETING on
  {ageRanges?, genders?,          every Display ad group (the single one, or every `displayAdGroups`
   incomeRanges?,                 entry): each non-empty list restricts the ad to the values it
   parentalStatuses?}             names. Vocabulary is the exclusion fields' own (`excludedAgeRanges`,
                                  `excludedGenders`, `excludedIncomeRanges`,
                                  `excludedParentalStatuses`), case-insensitive, deduped, at most 20
                                  per list.

                                  Google requires every demographic dimension to target all (a
                                  validateOnly probe on 2026-11-05 refused `bidOnly: false` with
                                  `TARGETING_SETTING_DEMOGRAPHIC_CRITERION_TYPE_GROUPS_MUST_BE_SET_TO_TARGET_ALL`),
                                  so the ad group's `targetingSetting` is exactly what it is without
                                  this field. A targeted dimension is sent instead as one positive
                                  ENABLED ad-group criterion per named value plus one NEGATIVE
                                  criterion for every other value of that dimension (UNDETERMINED
                                  included unless named; values an `excluded*` list already excludes
                                  are not repeated), in the same atomic mutate as the income/parental
                                  exclusions. The probe accepted positives beside a negative in one
                                  mutate. A value both targeted and
                                  in its `excluded*` list is REFUSED before any request; excluding a
                                  different value of a targeted dimension is accepted. REFUSED on
                                  every channel but `display`. It names no account resource, so no
                                  audience gate applies. Ids: `adGroups[].demographicTargetingCriteriaIds`
                                  and `adGroupDemographicTargetingCriteriaIds` (the first group's),
                                  positives then complement negatives.

                                  REFUSED before any request unless the deployment sets
                                  GOOGLE_ADS_DEMOGRAPHIC_TARGETING_ENABLED to exactly `"true"`.

displayOptimizedTargeting?:     — OPTIONAL, DISPLAY ONLY (#830). true sends
  boolean                         `optimizedTargetingEnabled: true` on every Display ad group,
                                  letting Google widen reach beyond the named audiences, and a step
                                  on each ad group says so. Omitted or false sends no field, as
                                  before; a read-back of three LFX Display ad groups created that
                                  way showed optimized targeting off, so the named audiences decide
                                  reach. true on any other `channel` is REFUSED before
                                  anything is created; false is accepted anywhere. A value that is
                                  not a JSON boolean fails the config decode, before anything is
                                  created. No deployment flag.
demandGenOptimizedTargeting?:   — OPTIONAL, DEMAND GEN ONLY (C16, #1106). true sends
  boolean                         `optimizedTargetingEnabled: true` on every Demand Gen ad group,
                                  and a step on each ad group says so. Omitted or false sends no
                                  field, as before. true is REFUSED before any request unless the
                                  deployment sets GOOGLE_ADS_DEMAND_GEN_OPTIMIZED_TARGETING_ENABLED
                                  to exactly `"true"`, and on any other `channel`; false is
                                  accepted anywhere.
demandGenChannels?:             — OPTIONAL, DEMAND GEN ONLY (G14, #965). The channels every Demand
  string[]                        Gen ad group serves on, sent as each ad group's
                                  `demandGenAdGroupSettings.channelControls.selectedChannels`. Each
                                  value is exactly `YOUTUBE_IN_STREAM`, `YOUTUBE_IN_FEED`,
                                  `YOUTUBE_SHORTS`, `DISCOVER`, `GMAIL` or `DISPLAY`. Omitted sends no
                                  field, so Google serves on all channels as before. A step per ad
                                  group names the channels. REFUSED before any request on every
                                  other `channel`, empty, with an unknown or repeated value, or when
                                  it selects only `YOUTUBE_IN_STREAM` and any ad group has an image
                                  ad (image ads have no in-stream format). REFUSED before any
                                  request, `[]` included and on any channel, unless the deployment
                                  sets GOOGLE_ADS_DEMAND_GEN_CHANNELS_ENABLED to exactly `"true"`.
frequencyCap?:                  — OPTIONAL, DISPLAY ONLY (G13, #918), and DEMAND GEN while the
                                  deployment also sets GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED
                                  to exactly `"true"` (C16, #1106). At most `impressions` ads
  {impressions: number,           of this campaign shown to one user per `timeUnit`, sent as the
   timeUnit: "day"|"week"|        campaign's `frequencyCaps`: one entry keyed level `CAMPAIGN`,
     "month"}                     eventType `IMPRESSION`, timeLength 1. `impressions` is 1 to 1000;
                                  `timeUnit` is exactly `day`, `week` or `month`. A step names the
                                  cap. Omitted sends no field, as before. REFUSED before any request
                                  on every other `channel` (Demand Gen without its C16 flag), out of range,
                                  or with another unit. A Display resume (#839) with a cap reads the
                                  campaign's `frequency_caps` and is refused unless they are this
                                  cap. REFUSED before any request, `{}` included and on any
                                  channel, unless the deployment sets
                                  GOOGLE_ADS_FREQUENCY_CAP_ENABLED to exactly `"true"`.
lifetimeBudget?: boolean         — OPTIONAL (G16, #956). `true` makes `budget` the campaign TOTAL
                                  for the whole flight: the budget is created with `period`
                                  `CUSTOM_PERIOD` and `totalAmountMicros` instead of a daily
                                  `amountMicros`, and the row's `budget_type` is `lifetime`. False or
                                  omitted keeps the daily budget, byte for byte. SEARCH, PERFORMANCE
                                  MAX and DEMAND GEN only; REFUSED before any request on `display` and
                                  `video`, without both `startDate` and `endDate`, or for a flight
                                  (both days counted) under 3 days or over 90 (365 on Demand Gen).
                                  Google allows no change of budget type later. A total-budget
                                  create never reuses an existing budget of the same name (a
                                  DUPLICATE_NAME retry is refused): remove the left-over budget in
                                  Google Ads before retrying. REFUSED before any
                                  request, on any channel, unless the deployment sets
                                  GOOGLE_ADS_TOTAL_BUDGET_ENABLED to exactly `"true"`.
trackingUrlTemplate?: string    — OPTIONAL, every channel (G34, #953). The campaign's tracking
                                  template. Starts with `{lpurl}` (or another final-URL tag) or
                                  https://, contains a final-URL tag, at most 2048 characters, no
                                  spaces, and sets none of utm_source, utm_medium, utm_campaign,
                                  utm_term, utm_content (LFX sets those on every final URL),
                                  percent-encoded or not. A parameter name may not hold a `{tag}`.
                                  No `{unescapedlpurl}` anywhere, no user[:pass]@ before an
                                  https:// host, and valid UTF-8 only.
finalUrlSuffix?: string         — OPTIONAL, every channel (G34). key=value pairs joined by `&`, no
                                  leading `?` or `&`, no `#`, no spaces, at most 2048 characters,
                                  and none of the LFX utm_ keys above (same name rules). No
                                  `{lpurl}`-family tag or `{ignore}` (Google rejects them in a
                                  suffix), valid UTF-8 only. config_snapshot keeps only its
                                  parameter count.
urlCustomParameters?:           — OPTIONAL, every channel (G34). At most 8; each key 1 to 16
  [{key, value}]                  letters or digits, unique, and not `utmcampaign` (any case: the
                                  account template fills utm_campaign from it, #828); each value 1
                                  to 200 bytes, valid UTF-8, with no spaces, `&`, `=`, `?`,
                                  `#` or `{unescapedlpurl}`, nor `@`, `/`, `\` or a
                                  `{tag}` when the template's authority uses it. Used in a
                                  template as `{_key}`. A step names what was set.
                                  All three omitted send no field, as before. Malformed values are
                                  REFUSED before any request. A Display resume (#839) with any of
                                  them is refused: it writes no campaign field. All three are
                                  REFUSED before any request, an empty list included, unless the
                                  deployment sets GOOGLE_ADS_TRACKING_ENABLED to exactly `"true"`.
searchAssets?:                  — OPTIONAL Search campaign image, logo and name assets (#477), each
  {adImages?: ImageRef[],         linked to the CAMPAIGN. SEARCH ONLY, and REFUSED on every other
   landscapeAdImages?:            `channel` before any request (the other channels carry their own
     ImageRef[],                  business name and logo on their own creative). Every field is
   businessLogoImages?:           optional and independent:
     ImageRef[],                    adImages             AD_IMAGE,      1:1,    min 300x300
   businessName?: string}           landscapeAdImages    AD_IMAGE,      1.91:1, min 600x314 (#538)
                                    businessLogoImages   BUSINESS_LOGO, 1:1,    min 128x128, at most 1
                                    businessName         BUSINESS_NAME, ≤25 weighted chars
                                  `adImages` and `landscapeAdImages` are at most 20 TOGETHER: both
                                  link under the one AD_IMAGE field type and Google counts them as
                                  one. Every ratio is ±1%, the boundary included.
                                  Image entries take both ImageRef shapes `demandGenCreative`
                                  defines — an https URL this service fetches, or {"imageAssetId":
                                  "<uuid>"} naming a stored creative asset — under that field's
                                  rules, every image resolved and checked BEFORE the first budget
                                  mutate. Two entries of one image list may not carry identical
                                  bytes (see `demandGenCreative`).

                                  The assets and their campaign links are created in ONE atomic
                                  `googleAds:mutate` (each asset under a temporary id the link
                                  names), after the extensions and before the ad group, so a refusal
                                  leaves no unlinked asset. The asset ids are in `searchAssetIds`
                                  (square ad images, landscape ad images, then the logo, then the name). A failure keeps the
                                  campaign (partial result); an ambiguous outcome, or a 2xx that
                                  does not describe every asset and link, is UNCONFIRMED and keeps
                                  the asset ids the response did describe.

                                  The 2026-11-03 validateOnly probes accepted AD_IMAGE and
                                  BUSINESS_LOGO links to EXISTING square image assets, and a
                                  BUSINESS_NAME link to a text asset created by temporary id in the
                                  same request. A 2026-11-06 validateOnly probe (#514) accepted
                                  the exact request sent: two named AD_IMAGE images, a named
                                  BUSINESS_LOGO image and a BUSINESS_NAME text asset created by
                                  temporary id, and their four links, in one `googleAds:mutate`.
                                  A live create on 2026-11-06 (#520, paused campaign 24444541804)
                                  persisted it, and GAQL read back the four campaign_asset rows
                                  (2 AD_IMAGE, BUSINESS_LOGO, BUSINESS_NAME), all ENABLED.
                                  Every geometry and count above was probed at its boundary by
                                  validateOnly on 2026-11-06 (#538): Google refuses one pixel under
                                  a minimum (mediaUploadError DIMENSIONS_NOT_ALLOWED or
                                  IMAGE_CONSTRAINTS_VIOLATED), past ±1% (ASPECT_RATIO_NOT_ALLOWED),
                                  the 21st AD_IMAGE whatever its shape and a 2nd BUSINESS_LOGO
                                  (RESOURCE_LIMIT). One exception, on purpose: Google's API takes a
                                  BUSINESS_LOGO down to 16x16, and this service keeps 128x128, the
                                  size Google's business-logo specification documents.
adoptExisting?: boolean         — OPTIONAL, default FALSE (LFXV2-3042). When true, the dispatcher first
                                  looks the composed campaign name up on the account and, if a single
                                  live campaign already carries it, ADOPTS that campaign instead of
                                  creating one: the row is persisted with the existing
                                  platform_campaign_id and status `created_degraded`, no budget/ad
                                  group/ad is created, and this request's budget and config are recorded
                                  on the row but NOT pushed upstream. Use it to bind a campaign that
                                  already exists on the account to a brief. Leave it off otherwise: the
                                  composed name is deterministic and survives a campaign DELETE, so an
                                  unconditional lookup would silently re-attach a re-dispatch to the
                                  still-live campaign the delete walked away from. With the flag off,
                                  that dispatch does not create: the client's pre-write check finds the
                                  live campaign of the composed name, sends no write (so no orphan
                                  budget, #540), and the job fails as `campaign_name_taken` carrying the
                                  existing campaign's budget id, requiring reconciliation.
                                  On `display` with GOOGLE_ADS_DISPLAY_RESUME_ENABLED on (#839), a
                                  campaign that read-only checks prove is this brief's stuck create
                                  (PAUSED, its named ad groups, budget and criteria matching, an ad missing)
                                  is finished instead: the missing responsive display ad is added to
                                  the existing ad group and the job succeeds with a warning naming it.
                                  A plain retry reaches this (#898): once the failed create's job has
                                  finished, the retry takes over its pending row at the same slot
                                  version instead of answering "reconciliation required", and the
                                  campaign id is reserved on that claim before any write, so a
                                  campaign another brief has adopted is refused with nothing sent.
                                  `abandon-campaign` (#774) still moves the slot version on.
                                  Since #786 (GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED on), with
                                  `campaignName` set, a campaign of the composed name
                                  is ADOPTED (or reported `campaign_name_taken`) only when it carries this
                                  brief, channel and slot's label `lfx:<brief-id>:<channel>:<slot>`; any
                                  other holder is refused before any write, so binding a hand-built
                                  convention-named campaign needs that label attached in Google Ads first.
                                  On Google the adopted campaign also takes the brief SLOT its
                                  `campaign.advertising_channel_type` maps to, and the slot is keyed on
                                  that TYPE alone — the lookup does not read
                                  `advertising_channel_sub_type`. So ANY `VIDEO` campaign fills the
                                  `video` slot, including a YouTube reach, bumper or sequence campaign
                                  this service cannot itself create, after which a later `video`
                                  dispatch on that brief finds the slot taken, and ANY `DISPLAY`
                                  campaign fills the `display` slot on the same terms. One slot per
                                  channel type is the model — `SEARCH` has sub-types too and behaves
                                  the same way — not a Video- or Display-specific gap. A channel type this service does not
                                  create (`SHOPPING`, `HOTEL`, an unrecognised future value, or an
                                  absent field) is REFUSED rather than defaulted into a slot.
```

#### HubSpotConfig (the `hubspotConfig` object)

HubSpot (email channel) per-platform config. Unlike the ad platforms (which CREATE a campaign),
the HubSpot dispatcher STAGES a marketing email: it CLONES a template email as a DRAFT and points
its send list at the brief's already-**built** audience (the `campaign_audiences` resource,
populated by the audience-building step). No budget/schedule — email has none.

```
sourceEmailId: string           — REQUIRED. The HubSpot marketing-email id to CLONE as this
                                  campaign's email. There is no default template. The clone is
                                  created as a DRAFT (a human reviews and sends it), so staging is
                                  safe. Generated copy is applied by `subject`/`bodyHtml` below.
subject: string                 — OPTIONAL. Replaces the cloned draft's subject line. Unset leaves
                                  the template's own subject, which is what every campaign did
                                  before LFXV2-2775. Applied BEST-EFFORT: a failure here logs and
                                  leaves the template's subject rather than failing the dispatch,
                                  because the email is already cloned and correctly targeted.
fromName: string                — OPTIONAL. The draft's sender name. Blank keeps the cloned template's.
                                  Written after the send list (STEP 2B), BEST-EFFORT: a refusal
                                  leaves the template's sender and adds the job warning "The sender
                                  could not be set on the draft...". Not persisted to config_snapshot.
                                  The email configuration's stage sends it; any caller may.
replyTo: string                 — OPTIONAL. The draft's reply-to address, which HubSpot also shows as
                                  the from address. Same rules as fromName; never logged or
                                  persisted to config_snapshot.
expectedAudienceId: string      — OPTIONAL. Binds the dispatch to one recorded audience row (the email
expectedAudienceVersion: int      configuration's stage sends the row its attach recorded). When set,
                                  a different newest HubSpot audience on the brief is refused before
                                  anything is created: the recipients changed after approval.
                                  Unset, the dispatch reads the newest audience as before.
bodyHtml: string                — OPTIONAL. Replaces the content of the cloned draft's FIRST
                                  rich-text block in the template's own layout order, leaving
                                  every other block as the template wrote it. A draft with no
                                  rich-text block at all is left untouched, and so is one
                                  with no LAYOUT: a classic (non-drag-and-drop) template
                                  records no reading order, so its blocks come back in
                                  opaque key order and the "first" is as likely the
                                  unsubscribe footer as the lede. The write requires a
                                  layout-PLACED first block for that reason; without one
                                  the draft keeps its template body. HubSpot templates
                                  may carry several (header blurb, body, footer note) and the
                                  API exposes no marker for which is "the" body; first in the
                                  template's own layout order is the closest thing to one, and
                                  it is where a template's body copy sits. Writing only ONE
                                  block keeps every other one recoverable by hand. Before this,
                                  nothing was written at all unless the draft had exactly ONE
                                  rich-text widget, so every multi-block template staged with
                                  the template's own placeholder copy instead of the campaign's.
                                  Applied BEST-EFFORT like `subject`, and BEFORE utm tagging, so
                                  the tags land on this body and survive. NOTE there is no
                                  preheader field: Marketing Emails v3 exposes no preheader
                                  property, so accepting one would report success while HubSpot
                                  ignored it.
                                  An operator edit made to the draft between staging and dispatch
                                  may be REVERTED: the write re-sends the whole content object from
                                  a snapshot read moments earlier, and HubSpot exposes no ETag or
                                  revision on the draft endpoints to condition the write on. The
                                  window is one PATCH after one GET, but it covers the ENTIRE draft
                                  rather than only the block being written.
utmCampaign: string             — OPTIONAL. Overrides the utm_campaign applied to every ELIGIBLE
                                  link in the staged email — that is, every untagged web link.
                                  Links that already carry a non-empty utm_campaign keep it (an
                                  author's deliberate campaign is never overwritten), and
                                  mailto:/tel:/#anchor targets are left alone entirely.
                                  When unset the campaign is DERIVED from the
                                  deterministic email name, so links are always attributable —
                                  set this only to make several briefs' emails roll up to one
                                  campaign in reporting. utm_source is always `email` and
                                  utm_medium always `LF-Events`.
heroImageUrl: string             — OPTIONAL. Hosted hero image rendered as its own module. For a
                                  survey or report email it sits directly under the LF Research logo
                                  band, above the body. A user-supplied FILE is hosted first through
                                  `POST /projects/{projectId}/connection-hubspot/images`, which
                                  returns the URL to send here. Staging re-hosts whatever URL it is
                                  given; HubSpot's CDN may serve a losslessly optimised copy of an
                                  uploaded PNG, in which case the re-host is a second, smaller file
                                  under `/email-staging` and the email uses that one (at most two
                                  small public files per hero).
heroLinkUrl: string               — OPTIONAL. Link target for the hero image; ignored without
                                  `heroImageUrl` or `heroAssetId`.
heroImageAlt: string             — OPTIONAL. Alt text for `heroImageUrl`. Trimmed; when blank or
                                  absent the dispatcher falls back to the generic "Event banner",
                                  so a caller should send the event's own name here to give
                                  screen-reader listeners something more specific than that.
                                  Ignored without `heroImageUrl` or `heroAssetId`.
heroAssetId: string              — OPTIONAL. A creative asset stored for this brief
                                  (upload-creative-asset) to use as the hero image or, for a
                                  newsletter, as the header image. Takes priority over
                                  `heroImageUrl`, which is then ignored; `heroLinkUrl` and
                                  `heroImageAlt` apply to it. A newsletter writes it INTO the
                                  previous issue's header module, so the brand's header layout is
                                  kept. REFUSED before anything is created when it is not a UUID,
                                  names no asset of this brief, names a non-image or oversized
                                  asset, or the asset store is not configured; the refusal arrives
                                  as the job's result (CreateCampaigns is async). A failed UPLOAD
                                  of an accepted asset is best-effort: a newsletter keeps the
                                  previous issue's header, any other email is staged without a
                                  hero, and a warning says which.
bodyImages: object[]              — OPTIONAL, newsletter only, at most 10 entries. A newsletter
                                  issue's own images for its content's image slots, in slot order:
                                  entry i fills slot i+1, the previous issue's (i+1)th content
                                  image, which the generated copy names as `[Image i+1]`. Each
                                  entry is `{imageUrl?, assetId?, alt?, link?}`: `assetId` (a
                                  creative asset stored for this brief) takes priority over
                                  `imageUrl` (re-hosted in HubSpot). An entry naming neither, and
                                  every slot past the last entry, keeps the previous issue's image.
                                  More than 10 entries, or an `assetId` refused under
                                  `heroAssetId`'s rules, is REFUSED before anything is created.
                                  Ignored, and never checked or loaded, for any other email and for
                                  a newsletter whose `bodyHtml` has no copy: no visible text and no
                                  `[Image N]` line. Such a newsletter is not staged (the clone is
                                  left as the previous issue, `contentStaged` false) and the result
                                  warns that no copy was supplied, and, when `bodyImages` were
                                  given, that they were not added. A `bodyHtml` of `[Image N]`
                                  lines alone is copy: the issue is its images.
abTestEnabled: boolean           — OPTIONAL. Creates a native HubSpot A/B variant of the staged
                                  email, with `subjectB` and, where set, `bodyHtmlB` and
                                  `previewTextB`. For a newsletter, the variant is created from the
                                  clone before the issue's content is written and is then given the
                                  issue's own write between the previous issue's header and footer,
                                  so it keeps the brand's chrome and its `[Image N]` slots resolve
                                  as the issue's do; where `subjectB`, `bodyHtmlB` or
                                  `previewTextB` is unset the variant takes the issue's (a
                                  `bodyHtmlB` with no text and no `[Image N]` line counts as
                                  unset). Variant B's own outcome draws the same warnings the
                                  issue's does (images it keeps from the previous issue, slots it
                                  leaves out), named as B's; a warning both halves share, such as
                                  a kept issue-specific header, is given once. An A/B variant whose
                                  creation HubSpot did not confirm adds a warning to check the
                                  draft before sending, and is never created a second time. A newsletter
                                  variant that is created but cannot be finished stays in the
                                  result (`abTestVariant`) with a warning that it may still hold
                                  the previous issue's content.
```

The connection supplies the HubSpot private-app token (credentials) and `portal_id` (provider
config); the send-list audience comes from the built `campaign_audiences` row for the brief, not
this config.

#### MetaConfig (the `metaConfig` object)

Meta (Facebook/Instagram) per-platform config. **Budget is in the ad ACCOUNT's currency**, not USD — the service does no FX conversion.

```
budget: number                  — Whole units of the account currency (e.g. 2500 = 2500 USD/JPY/…).
                                  Must be POSITIVE, at least one minor unit of the account
                                  currency, and a WHOLE number of minor units: a fraction of one
                                  (25.505 on a USD account, 1.4 on a JPY one) is REFUSED, never
                                  rounded (#235) — "enter at most 2 decimal places" / "enter
                                  whole amounts for this currency". It is converted to minor
                                  units EXACTLY (no float product) and must be at most
                                  999,999,999,999,999 minor units (15 digits) — "too large
                                  to represent exactly" above that, since the decoded
                                  float64 keeps a decimal exactly only to 15 significant
                                  digits (9007199254740992.4 decodes to …992). The same
                                  encoder serves PATCH .../budget, so create and edit refuse the
                                  same amounts. A budget that fails this is rejected by the
                                  client during dispatch (a pre-create job failure, since
                                  CreateCampaigns is async).
lifetimeBudget?: boolean        — true → lifetime budget over the flight; false/absent → daily budget
startDate: string               — YYYY-MM-DD. Must NOT be before today (UTC).
endDate: string                 — YYYY-MM-DD. Must be STRICTLY AFTER startDate. (Both date rules are
                                  enforced by the client during dispatch — a violation fails the
                                  platform job pre-create, not a synchronous 4xx.)
adSets?: object[]               — OPTIONAL several ad sets (#1161) in place of `budget`, `geoTargets`
                                  and `targeting`; see "Meta several ad sets" below. Refused with a
                                  400 unless META_AD_SETS_ENABLED is exactly "true".
objective?: string              — awareness | traffic | engagement | leads | conversions.
                                  Omitted or blank → defaults to `traffic`.
                                  NOTE: `leads` WITHOUT `leadFormId`, `conversionEvent` or
                                  `customConversionId` is INTERIM — it runs a
                                  website-traffic campaign (OUTCOME_TRAFFIC optimizing for
                                  LINK_CLICKS to the registration URL). With `leadFormId` (below)
                                  it is a real Instant Form lead ad (OUTCOME_LEADS). A campaign
                                  create never creates a form. With `conversionEvent` and `pixelId` it is a
                                  website leads campaign (OUTCOME_LEADS, #1134; see conversionEvent),
                                  and so it is with `customConversionId` (#1139; see there).
geoTargets?: string[]           — ISO country codes, e.g. ['US', 'JP']. Optional: omitted or an
                                  empty list defaults to ['US'] (unless targeting.regions or
                                  targeting.cities is set; see there). Supplied entries are uppercased,
                                  trimmed, and filtered to valid ISO-2 codes; if entries were
                                  supplied but NONE survive validation the request is REJECTED
                                  (it does not silently fall back to US). The client also DROPS
                                  Meta-ineligible countries: comprehensively sanctioned ones (IR,
                                  CU, KP, RU, …) are removed by validation, and regulated markets
                                  (SG, TW, KR) are filtered out during dispatch with a note — so a
                                  request naming only ineligible/regulated countries is rejected,
                                  and a mixed list proceeds with just the eligible entries.
pixelId?: string                — Meta pixel id. REQUIRED (non-empty, NUMERIC) for the
                                  `conversions` objective — it becomes the promoted-object pixel; a
                                  missing or non-numeric pixelId fails the dispatch job pre-create.
                                  While META_CONVERSIONS_PIXEL_ROLE_ENABLED is exactly "true" (#1171,
                                  default off) it also needs global_marketing_ops there (403/503).
                                  Not required, and refused, with `customConversionId`.
                                  Also REQUIRED for `leads` with a `conversionEvent`, where a missing
                                  or malformed one is a synchronous 400 and any value needs
                                  global_marketing_ops (403, or 503 when the role cannot be checked).
                                  Otherwise ignored.
currencyOffset?: number         — Account minor-unit scale (1 for zero-decimal currencies like JPY,
                                  100 for most). Must be a NON-NEGATIVE INTEGER: it is decoded as an
                                  int64, so a fractional value fails config decoding and a negative
                                  value is rejected as malformed. 0/omitted → derived by the client.
                                  This is a FALLBACK, not an unconditional override:
                                  the client's preflight derives the offset from the account's ISO
                                  currency and that is AUTHORITATIVE — a supplied value is used only
                                  when the currency can't be determined, and a supplied value that
                                  CONFLICTS with a recognized account currency is REJECTED by the
                                  client during dispatch rather than trusted. Since CreateCampaigns
                                  is async (a 202 is returned first), that rejection fails the
                                  platform job BEFORE any mutating Meta call — a pre-create dispatch
                                  failure, not a synchronous 4xx on the campaign request. Omit it
                                  unless the account currency is unrecognized.
placements?: object             — Which feeds to run on; ALL keys optional booleans. Keys are the
                                  Go field NAMES (no lowercase json aliases): FacebookFeed,
                                  InstagramFeed, Stories, Reels, AudienceNetwork, MessengerInbox.
                                  Omitted → the client's default (both feeds enabled).
                                  At least ONE supported placement must remain enabled after your
                                  overrides — e.g. `{FacebookFeed:false, InstagramFeed:false}` with
                                  nothing else enabled is REJECTED (the dispatch job fails pre-create).
                                  NOTE: `MessengerInbox: true` is REJECTED — Meta removed the
                                  Messenger Inbox placement (Nov 2025), so the client fails the
                                  dispatch job pre-create if it is enabled. Leave it false/omitted.
                                  AudienceNetwork as the ONLY placement on is a synchronous 400: Meta
                                  does not accept it alone. So is a value that is not a boolean (null
                                  is absent). An unknown key is ignored.
                                  More keys (#1145), all off by default and each a 400, true or
                                  false, while META_MORE_PLACEMENTS_ENABLED is not exactly "true":
                                  FacebookRightColumn    → facebook_positions right_hand_column.
                                    A 400 on awareness, engagement or a leadFormId, and as the only
                                    placement of a video ad.
                                  FacebookMarketplace    → marketplace (needs FacebookFeed)
                                  FacebookVideoFeeds     → video_feeds
                                  FacebookSearch         → search (needs FacebookFeed)
                                  FacebookInstreamVideo  → instream_video (needs FacebookFeed); a 400
                                    on conversions.
                                  FacebookReelsOverlay   → facebook_reels_overlay
                                  FacebookProfileFeed    → profile_feed (needs FacebookFeed)
                                  FacebookNotification   → notification (needs FacebookFeed)
                                  InstagramExplore       → instagram_positions explore
                                  InstagramExploreHome   → explore_home
                                  InstagramProfileFeed   → profile_feed
                                  InstagramSearch        → ig_search. Meta is still rolling it out, so
                                    an ad account may not have it: Meta then leaves it out, or fails
                                    the ad set (code 100, subcode 5234001) when nothing else is left.
                                  InstagramProfileReels  → profile_reels
                                  ThreadsFeed            → threads_positions threads_stream (needs
                                    InstagramFeed)
                                  A needed feed that is turned off is a 400; both feeds are on by
                                  default, so `{FacebookMarketplace:true}` alone is valid.
                                  Not verified against a live account, and left to Meta: a carousel
                                  on Instagram placements other than feed, stories and search, an
                                  image ad in in-stream or on Reels overlay, and website leads in the
                                  right column or in-stream.
advantagePlacements?: boolean  — OPTIONAL Advantage+ placements (#1037). true sends the ad set
                                  without any placement field, so Meta chooses among all its
                                  placements, Instagram included. A synchronous 400: with any
                                  `placements` entry (on or off), while
                                  META_ADVANTAGE_PLACEMENTS_ENABLED is not exactly "true", or when
                                  it is not a boolean. false or absent keeps `placements`.
instagramUserId?: string        — Instagram account id (IGSID, numeric) bound to each ad creative as
                                  the top-level `instagram_user_id` adcreative field (Meta Graph
                                  v22.0+; legacy `instagram_actor_id`). Sent only when an Instagram
                                  placement is enabled (InstagramFeed, Stories, Reels or an Instagram* key — the default
                                  `placements` enable Instagram Feed — or advantagePlacements). Meta will not PUBLISH an
                                  Instagram placement without it ("Please add Instagram account"),
                                  though the ad is created. A non-numeric value is a synchronous 400.
                                  A non-string JSON type (for any of instagramUserId, dsaBeneficiary,
                                  dsaPayor) is a 400 too; null counts as absent.
                                  `/meta-ads/instagram-accounts` lists ids to pick from.
                                  An ABSENT value is NOT refused (Facebook-only callers, and callers
                                  not yet collecting it, keep working). Blank/whitespace = absent.
dsaBeneficiary?: string         — EU Digital Services Act "advertiser" (who the ads benefit), set on
                                  the ad set as `dsa_beneficiary`. At most 256 characters, one line: no control,
                                  line/paragraph-separator or bidi-control characters.
dsaPayor?: string               — EU DSA "payer" (who pays for the ads), set on the ad set as
                                  `dsa_payor`. Same limits. Supply BOTH or NEITHER — a one-sided pair
                                  is a 400. When `geoTargets` include ANY EU country (the 27 member
                                  states, plus AX, GF, GP, MQ, RE, YT, MF and the EEA's IS, LI, NO; not GB/CH), BOTH are
                                  REQUIRED — Meta: "For ad sets targeting the EU and/or associated
                                  territories, the dsa_payor and dsa_beneficiary fields are required" —
                                  and a create without them is refused with a synchronous 400 naming
                                  the EU countries, before any job exists, rather than creating an ad
                                  set Meta will not publish. Blank/whitespace = absent.
callToAction?: string           — OPTIONAL button on every ad (#550), case-insensitive: LEARN_MORE
                                  (default — the only button before #550), SIGN_UP, BUY_TICKETS,
                                  APPLY_NOW, BOOK_NOW, SUBSCRIBE, DOWNLOAD, WATCH_MORE, CONTACT_US,
                                  GET_OFFER, GET_DETAILS, FIND_OUT_MORE (#832)
                                  → `link_data.call_to_action.type`. Anything else (REGISTER_NOW
                                  and INTERESTED are not Meta buttons) is a synchronous 400.
                                  Refused with a 400 unless META_CALL_TO_ACTION_ENABLED is
                                  exactly "true". Not verified per objective: whether every
                                  objective accepts every button.
conversionEvent?: string        — OPTIONAL `promoted_object.custom_event_type` for the
                                  `conversions` objective (#550), case-insensitive: PURCHASE
                                  (default — the only event before #550), COMPLETE_REGISTRATION,
                                  LEAD, SUBMIT_APPLICATION, SUBSCRIBE. Refused with a 400 unless
                                  META_CONVERSION_EVENT_ENABLED is exactly "true".
                                  On `leads` (#1134) it makes a website leads campaign: `objective:
                                  OUTCOME_LEADS`, and an ad set with `optimization_goal:
                                  OFFSITE_CONVERSIONS`, `billing_event: IMPRESSIONS`,
                                  `destination_type: WEBSITE` and `promoted_object: {"pixel_id",
                                  "custom_event_type"}`. LEAD, COMPLETE_REGISTRATION,
                                  SUBMIT_APPLICATION or SUBSCRIBE; no default (omitted, `leads` keeps
                                  its other forms). A missing or malformed `pixelId`, a `leadFormId`
                                  or manual `bidding` with it is a synchronous 400. Refused with a 400
                                  unless META_WEBSITE_LEADS_ENABLED is exactly "true";
                                  META_CONVERSION_EVENT_ENABLED does not apply on `leads`. Not
                                  verified against a live ad account.
                                  On any other objective, or outside the list, a synchronous 400.
customConversionId?: string     — OPTIONAL custom conversion of the ad account to optimize for (#1139),
                                  a numeric string of at most 20 digits, on the `conversions` and
                                  `leads` objectives. The ad set gets `optimization_goal:
                                  OFFSITE_CONVERSIONS`, `billing_event: IMPRESSIONS` and
                                  `promoted_object: {"custom_conversion_id"}` alone; on `leads` the
                                  campaign is OUTCOME_LEADS with `destination_type: WEBSITE`. A
                                  synchronous 400: on another objective, malformed, with `pixelId`,
                                  `conversionEvent`, `leadFormId`, manual `bidding` or `format:
                                  "boost"`, or unless META_CUSTOM_CONVERSION_ENABLED is exactly
                                  "true", the only flag it needs. `costCap` is allowed, and
                                  `attributionSetting` on `conversions`. Any value needs
                                  global_marketing_ops (403, or 503 when the role cannot be checked).
                                  Meta's docs do not confirm that the id is accepted alone; third
                                  parties report it. Not verified against a live ad account.
optimizationGoal?: string       — OPTIONAL ad set `optimization_goal`, case-insensitive; omitted,
                                  the objective's own goal. By objective, its own goal first:
                                    traffic: LINK_CLICKS, LANDING_PAGE_VIEWS (#550: people likely to
                                      load the page, not just click), REACH, IMPRESSIONS;
                                    awareness: REACH, IMPRESSIONS, AD_RECALL_LIFT (people likely to
                                      remember the ad), THRUPLAY (people likely to play a video to its
                                      end or for 15 seconds);
                                    leads with `leadFormId`: LEAD_GENERATION, QUALITY_LEAD.
                                  Any other pairing is a synchronous 400, and so is: any goal but
                                  LINK_CLICKS with manual `bidding` (a link-click bid cap);
                                  IMPRESSIONS or AD_RECALL_LIFT with `frequencyCap`; REACH or
                                  IMPRESSIONS with `costCap`; THRUPLAY unless every variant has a
                                  `videoAssetId` and the format is single; AD_RECALL_LIFT with images
                                  and videos mixed. add-meta-ad applies the last two to the new ad.
                                  LINK_CLICKS and LANDING_PAGE_VIEWS are refused with a 400 unless
                                  META_OPTIMIZATION_GOAL_ENABLED is exactly "true"; every other goal
                                  (#1159) unless META_MORE_OPTIMIZATION_GOALS_ENABLED is. The #1159
                                  goals are not verified against a live ad account.
frequencyCap?:                  — OPTIONAL impressions-per-person cap on the ad set (#550), for
  {maxImpressions: integer,       the `awareness` objective only (Meta takes a frequency cap only
   intervalDays: integer}         on a REACH or THRUPLAY ad set): at most `maxImpressions`
                                  impressions per person every `intervalDays` days, each 1–90 →
                                  `frequency_control_specs: [{"event": "IMPRESSIONS",
                                  "interval_days", "max_frequency"}]`. Another objective,
                                  `optimizationGoal` IMPRESSIONS or AD_RECALL_LIFT, a
                                  missing or out-of-range field, or a non-object is a synchronous
                                  400. Refused with a 400 unless META_FREQUENCY_CAP_ENABLED is
                                  exactly "true". null/absent → no cap.
attributionSetting?:            — OPTIONAL attribution window of the ad set (#964), for the
  {clickThroughDays: integer,     `conversions` objective only (not a website leads campaign
   viewThroughDays?: integer,     either): `clickThroughDays` 1 or 7, `viewThroughDays` 0 or 1,
   engagedViewDays?: integer}     `engagedViewDays` 0 or 1 and 1 only with `viewThroughDays` 1 →
                                  `attribution_spec: [{"event_type": "CLICK_THROUGH",
                                  "window_days"}, …VIEW_THROUGH, …ENGAGED_VIDEO_VIEW]` (0 omits
                                  the entry). Another objective (leads included), another
                                  combination or a non-object is a synchronous 400. Refused with a
                                  400 unless META_ATTRIBUTION_SETTING_ENABLED is exactly "true".
                                  null/absent → Meta's default window. A reused ad set keeps its
                                  own window (a warning step says so).
adSchedule?:                    — OPTIONAL ad scheduling (#550): the ad set runs only on `days`
  {days: integer[],               (0 Sunday … 6 Saturday, de-duplicated) between `startMinute` and
   startMinute: integer,          `endMinute` of the day, in the AD ACCOUNT's time zone →
   endMinute: integer}            `adset_schedule: [{"start_minute", "end_minute", "days",
                                  "timezone_type": "ADVERTISER"}]` plus `pacing_type:
                                  ["day_parting"]`. Requires `lifetimeBudget: true` (Meta
                                  schedules only lifetime budgets). Whole hours only:
                                  multiples of 60 with 0 ≤ startMinute < endMinute ≤ 1440. A
                                  daily budget, no day, a day outside 0–6, bad minutes or a
                                  non-object is a synchronous 400. Refused with a 400 unless
                                  META_AD_SCHEDULE_ENABLED is exactly "true". null/absent → runs
                                  all day.
spendCap?: number               — OPTIONAL campaign spend limit (#835), in whole units of the AD
                                  ACCOUNT's currency like `budget` → the CAMPAIGN's `spend_cap`
                                  in minor units (Meta: "integer value of subunit in your
                                  currency with a minimum value of $100 USD (or approximate local
                                  equivalent)"; the ad set create has no spend_cap). Not a
                                  positive number, or not a number, is a synchronous 400. On a
                                  USD account under 100, or on any account finer than the
                                  currency's minor unit, the job fails before anything is created;
                                  for other currencies Meta judges the minimum at the campaign
                                  POST, the first write. One that encodes to 922337203685478 minor
                                  units or more (Meta's "remove the spend cap" value) fails the
                                  same way. A campaign reused by name keeps its own
                                  cap, so its spend_cap is read first and the job fails before
                                  any write unless it is exactly the requested cap. Refused with a 400 unless META_SPEND_CAP_ENABLED is exactly
                                  "true". null/absent → no cap.
specialAdCategories?: string[]  — OPTIONAL special ad category (#1029) → the CAMPAIGN's
                                  `special_ad_categories`: `HOUSING`, `EMPLOYMENT` or
                                  `FINANCIAL_PRODUCTS_SERVICES`, case-insensitive,
                                  de-duplicated. `CREDIT` (replaced by
                                  FINANCIAL_PRODUCTS_SERVICES), `ISSUES_ELECTIONS_POLITICS` (not
                                  supported) and any other value are a synchronous 400. Meta
                                  restricts a category's targeting, so these are a 400 beside
                                  it: an ageMin other than 18 or ageMax other than 65, one
                                  gender, interests, behaviors, workPositions, narrow, cities without a
                                  cityRadius of at least 15 miles or 25 kilometers, zips,
                                  excludedRegions, excludedCities, or advantageAudience true.
                                  The rules apply in every country. A
                                  lookalike, or another audience Meta reports as not eligible
                                  for the category, in customAudiences or
                                  excludedCustomAudiences fails the job before anything is
                                  created. A campaign reused by name
                                  must already hold exactly these categories and countries.
                                  Refused with a 400 unless META_SPECIAL_AD_CATEGORIES_ENABLED
                                  is exactly "true". null/absent/empty → no category, as before.
specialAdCategoryCountries?:    — OPTIONAL ISO alpha-2 codes → `special_ad_category_country`
  string[]                        (#1029). Omitted, the targeted countries (a region's or city's country
                                  included). A code that is not a country, or countries without
                                  a category, is a synchronous 400; a list that leaves out a
                                  targeted country fails the job before anything is created.
                                  Same flag.
costCap?: number                — OPTIONAL average cost per result to aim for (#1038), in whole
                                  units of the AD ACCOUNT's currency like `budget` → the AD
                                  SET's `bid_strategy: "COST_CAP"` and `bid_amount` in minor
                                  units, billed on impressions. A result is what the ad set
                                  optimizes for: for traffic a link click, or a landing page
                                  view with `optimizationGoal: "LANDING_PAGE_VIEWS"`. It is an
                                  average Meta aims for, not a maximum bid, so
                                  update-campaign-bid refuses the campaign. Not a number, not positive, above
                                  1,000,000, not below `budget`, or sent with manual `bidding`, an
                                  `adSchedule` (Meta requires standard pacing), the awareness
                                  objective or `optimizationGoal` REACH or IMPRESSIONS is a
                                  synchronous 400. Finer than the currency's
                                  minor unit, the job fails before anything is created. An ad
                                  set reused by name keeps its own bidding. The campaign is
                                  recorded with bidding_strategy "automatic". Refused with a 400
                                  unless META_COST_CAP_ENABLED is exactly "true". null/absent →
                                  the `bidding` choice.
brandSafety?:                   — OPTIONAL ad set brand safety (#835), sent in the ad set's
  {contentFilterLevels?:          `targeting`: `contentFilterLevels` →
     string[],                    `brand_safety_content_filter_levels` (FACEBOOK_, AN_ or FEED_
   excludedPublisherListIds?:     with RELAXED, STANDARD or STRICT; case-insensitive,
     string[]}                    de-duplicated, at most one per tier) and
                                  `excludedPublisherListIds` → `excluded_publisher_list_ids`
                                  (numeric Publisher Block List ids from
                                  `/meta-ads/publisher-block-lists`, de-duplicated, at most 200).
                                  An unknown level, two levels in one tier, a non-numeric id or a
                                  non-object is a synchronous 400. A non-empty
                                  excludedPublisherListIds needs global_marketing_ops (403), and
                                  the ad account's block lists are read before anything is
                                  created: an id that is not one of them fails the job with
                                  nothing created. Refused with a 400 unless
                                  META_BRAND_SAFETY_ENABLED is exactly "true", even when empty.
                                  null/absent → nothing sent; with the flag on, an empty block
                                  sends nothing either.
advantageCreative?: boolean     — OPTIONAL Advantage+ creative opt-in (#831). While
                                  META_ADVANTAGE_CREATIVE_ENABLED is exactly "true", every
                                  creative sends `degrees_of_freedom_spec.creative_features_spec`
                                  with adapt_to_placement, enhance_cta, text_optimizations and
                                  (image) image_animation, image_touchups or (video)
                                  video_auto_crop, video_filtering (a carousel: those of the
                                  media its cards carry, both when mixed) each `enroll_status` OPT_IN
                                  when true, OPT_OUT when false/absent, plus
                                  `contextual_multi_ads: {"enroll_status": "OPT_OUT"}` always.
                                  Flag off: neither is sent (the ad account's defaults apply) and
                                  true is a synchronous 400. A non-boolean is a synchronous 400.
                                  Create only; existing creatives are never changed.
leadFormId?: string             — OPTIONAL existing Meta Instant Form id (#550), for the `leads`
                                  objective only. The form is on the connection's Page, made in Meta
                                  Ads Manager or with `POST .../meta-ads/lead-form-creations`
                                  (#1149), and the Page's lead terms are already accepted; a campaign
                                  create never creates a form, and this service never accepts terms.
                                  With it the
                                  campaign is `objective: OUTCOME_LEADS`, the ad set
                                  `optimization_goal: LEAD_GENERATION` (or QUALITY_LEAD, chosen
                                  with `optimizationGoal`), `billing_event:
                                  IMPRESSIONS`, `destination_type: ON_AD`, `promoted_object:
                                  {"page_id"}`, and every creative's
                                  `link_data.call_to_action.value` is `{"lead_gen_form_id"}`
                                  (the link stays the tracked registration URL). With a video
                                  variant or a carousel it also needs META_LEAD_FORM_MEDIA_ENABLED
                                  (#1166; see `videoAssetId` and the carousel's `leadFormId`).
                                  Refused with a
                                  synchronous 400 on any other objective, when not a numeric
                                  string of at most 20 digits, with manual `bidding` (a
                                  link-click cap), with a `callToAction` a form cannot carry
                                  (only LEARN_MORE, SIGN_UP, APPLY_NOW, SUBSCRIBE, DOWNLOAD), with
                                  a non-string type, and unless META_LEAD_FORMS_ENABLED is
                                  exactly "true". Before anything is created the form is read
                                  (`GET /{form}?fields=id,page,status`): a form of another Page
                                  or not ACTIVE, a read that fails, or an answer without the form
                                  and its Page fails the job with nothing created. Any value
                                  but null or "" needs global_marketing_ops on the project (403;
                                  503 when the check cannot be made): for a project without its
                                  own connection the Page is the shared LF Page, which holds
                                  every foundation's forms, so it is gated like the form list.
format?: string                 — OPTIONAL creative format (#550 gap 10), case-insensitive:
                                  `single` (default — one ad per variant, as before) or
                                  `carousel` — ONE ad whose cards are the variants, in order
                                  (`object_story_spec.link_data.child_attachments`) — or
                                  `boost` — ONE ad promoting `boostPost`. Anything
                                  else is a synchronous 400; a non-string is a 400. While
                                  META_CAROUSEL_ENABLED is not exactly "true", every value but
                                  `single` and `boost` is refused with a 400 naming the flag. See "Meta carousel" below the AdVariant block.
boostPost?: string              — the existing post a `boost` promotes (#1136), as
                                  `<page id>_<post id>`, both numeric, of the connection's own
                                  Page. Required with format `boost`, a 400 with any other. While
                                  META_BOOST_POST_ENABLED is not exactly "true", format `boost` or
                                  a boostPost is a 400 naming the flag. See "Meta boost" below the
                                  AdVariant block.
dynamicCreative?: object        — ONE ad of several images and texts, from which Meta picks the
                                  combination (#1154), in place of `variants`. A 400 naming the flag
                                  while META_DYNAMIC_CREATIVE_ENABLED is not exactly "true". Null is
                                  absent. See "Meta dynamic creative" below the AdVariant block.
targeting?: object              — OPTIONAL audience targeting on the ad set (#550). Refused
                                  with a 400 before any job exists unless the deployment sets
                                  META_AUDIENCE_TARGETING_ENABLED to exactly "true" (not yet
                                  live-verified); a block that sets only keys with their own
                                  flag (locales, devicePlatforms, interests, regions, cities,
                                  behaviors, workPositions, userOs, zips, excludedRegions,
                                  excludedCities, cityRadius, narrow) needs only those keys' flags.
                                  null/absent → targeting
                                  unchanged. Keys:
  ageMin?, ageMax?: integer      — 18–65 each, ageMin ≤ ageMax → `age_min` / `age_max`. null or
                                  absent is Meta's default; an explicit 0 is out of range (400).
  genders?: string[]             — subset of male, female (case-insensitive, de-duplicated);
                                  one gender → `genders: [1|2]`; both or none sends nothing.
  customAudiences?: string[]     — numeric Meta custom-audience ids (lookalikes included), at
                                  most 25 distinct → `custom_audiences: [{"id"}]`.
  excludedCustomAudiences?: string[] — same rules → `excluded_custom_audiences`; an id may not
                                  be in both lists.
  advantageAudience?: boolean    — `targeting_automation.advantage_audience`. When any INCLUSION
                                  is set (an age other than 18/65, one gender, customAudiences,
                                  interests, behaviors, workPositions)
                                  the flag is always sent, defaulting to 0 so the chosen
                                  targeting is a hard constraint (Meta v23+ errors on a
                                  non-default inclusion without it); otherwise it is sent only
                                  when given. true is refused with ageMin > 25 or ageMax < 65
                                  (Meta's Advantage+ limits).
  locales?: integer[]            — Meta locale keys (the Targeting Search `adlocale` type, e.g.
                                  6 English (US), 1001 English (All)), positive, de-duplicated,
                                  at most 50 distinct → `locales`. A language is a hard
                                  constraint even with Advantage+ on, so it is not an inclusion.
                                  Refused with a 400 unless META_LOCALE_TARGETING_ENABLED is
                                  exactly "true"; not gated by global_marketing_ops.
  devicePlatforms?: string[]     — subset of mobile, desktop (case-insensitive, de-duplicated);
                                  one device → `device_platforms: ["mobile"|"desktop"]`; both
                                  or none sends nothing. Not an inclusion. ["desktop"] with
                                  placements.audienceNetwork true is a synchronous 400 (Audience
                                  Network is mobile only), and so is ["desktop"] with only
                                  Instagram placements other than InstagramFeed. Refused with a 400 unless
                                  META_DEVICE_TARGETING_ENABLED is exactly "true"; not gated by
                                  global_marketing_ops.
  interests?: string[]           — numeric Meta detailed-targeting interest ids (the Targeting
                                  Search `adinterest` type), de-duplicated, at most 25 →
                                  `flexible_spec: [{"interests": [{"id"}]}]` (any one matches).
                                  An INCLUSION: the advantageAudience rule above applies. Before
                                  anything is created every id is checked in one
                                  `GET /search?type=adinterestvalid&interest_fbid_list=[…]`; an
                                  id Meta marks invalid, or a read that fails or leaves an id
                                  unanswered, fails the job with nothing created. Refused with a
                                  400 unless META_INTEREST_TARGETING_ENABLED is exactly "true";
                                  not gated by global_marketing_ops.
  regions?, cities?: string[]    — numeric Meta geo-location keys (the Targeting Search
                                  `adgeolocation` type, e.g. region 3847 California), each list
                                  de-duplicated, at most 25 → ADDED to the country targeting as
                                  `geo_locations.regions` / `geo_locations.cities`
                                  (`[{"key"}]`). With no geoTargets supplied the US default is
                                  NOT applied: the regions and cities are the whole targeting,
                                  and the campaign name's region segment follows their country.
                                  Not an inclusion. Before anything is created every key is
                                  looked up in one `GET /search?type=adgeolocationmeta&regions=[…]
                                  &cities=[…]`; a key in a sanctioned or ineligible country (the
                                  geoTargets list's), a regulated market (SG, TW, KR), a country
                                  geoTargets already targets (Meta refuses overlapping
                                  locations), a city inside one of the regions listed, or an
                                  EU territory without dsaBeneficiary and
                                  dsaPayor, a key of the other type, a read that fails, or a key
                                  left unanswered or without a country fails the job with
                                  nothing created. Refused with a 400 unless
                                  META_REGION_TARGETING_ENABLED is exactly "true"; not gated by
                                  global_marketing_ops.
  zips?: string[]                — Meta postal code keys (#1039), country code, colon, code
                                  ("US:94304"; `search-meta-targeting-options` type
                                  `postal_code`), upper-cased and de-duplicated, at most 100 →
                                  ADDED to the targeting as `geo_locations.zips`, under every
                                  rule of `regions` and `cities` above, including the dropped US
                                  default. A postal code inside a listed region, or whose main
                                  city is listed, also fails the job as an overlap.
  excludedRegions?, excludedCities?: string[] — numeric Meta geo-location keys left OUT of the
                                  targeting (#1039), each list de-duplicated, at most 25 →
                                  `excluded_geo_locations.regions` / `.cities`. Looked up in the
                                  same read; an excluded region must be in a geoTargets country,
                                  an excluded city in one or in a listed region, and not in an
                                  excluded region, or the job fails with nothing created. zips
                                  and both exclusions are refused with a 400 unless
                                  META_LOCATION_OPTIONS_ENABLED is exactly "true", and on a
                                  campaign in a special ad category; not gated by
                                  global_marketing_ops. None of the three can be changed after
                                  the create: update-campaign-targeting refuses new locations
                                  on an ad set that targets postal codes or excludes places, and
                                  otherwise leaves these lists as they are.
  cityRadius?: {distance: integer, unit: "mile" | "kilometer"} — how far around EVERY city in
                                  `cities` the ad set reaches (#1048) → each
                                  `geo_locations.cities` entry's `radius` / `distance_unit`. 10 to
                                  50 miles or 17 to 80 kilometers; a 400 outside that, without a
                                  city, or unless META_LOCATION_OPTIONS_ENABLED is exactly
                                  "true". Absent → Meta's own default radius.
                                  update-campaign-targeting keeps the radius of a city that
                                  stays; a city it adds gets Meta's default, and the recorded
                                  config then drops cityRadius. The country rules (sanctions,
                                  DSA, special ad category countries) look at the city's own
                                  country, not at one its radius reaches into.
  behaviors?, workPositions?: string[] — numeric Meta detailed-targeting ids (the Targeting
                                  Search `adTargetingCategory` class `behaviors` and the
                                  `adworkposition` type), each list
                                  de-duplicated, at most 25 → `behaviors` / `work_positions`
                                  (`[{"id"}]`) in the SAME `flexible_spec` entry as interests, so
                                  matching any one interest, behavior or work position qualifies.
                                  INCLUSIONS: the advantageAudience rule above applies. Before
                                  anything is created every id is checked in one
                                  `GET /act_<id>/targetingvalidation?targeting_list=[{"type":
                                  "behaviors"|"work_positions","id"}]`; an id Meta marks invalid,
                                  or a read that fails, leaves an id unanswered or omits `valid`,
                                  fails the job with nothing created. Refused with a 400 unless
                                  META_BEHAVIOR_TARGETING_ENABLED is exactly "true"; not gated by
                                  global_marketing_ops.
  narrow?: {interests?, behaviors?, workPositions?: string[]}[] — groups a person must ALSO match
                                  (#1052, "narrow further" in Ads Manager), 1 to 3 → each is one
                                  more `flexible_spec` entry, which Meta ANDs with the first; inside
                                  a group any one listed item matches. The lists follow the rules
                                  of the top-level ones, and their ids join the same validation
                                  reads; the limit of 25 counts the different ids of the top-level
                                  list and all groups together. An empty group, or narrow without a top-level interest,
                                  behavior or work position, is a 400. Refused with a 400 unless
                                  META_NARROW_TARGETING_ENABLED is exactly "true", and each list
                                  also needs the flag of the top-level list of that name; not
                                  gated by global_marketing_ops. null/absent/empty → no narrowing.
                                  Not changeable after the create: update-campaign-targeting
                                  refuses new interests, behaviors or work positions on a narrowed
                                  ad set.
  userOs?: string[]              — Meta `user_os` values (Advanced Targeting, Mobile): iOS,
                                  Android, <OS>_ver_<x.x>_and_above or <OS>_ver_<x.x>_to_<y.y>
                                  (x.x below y.y; iOS 2.0 3.0 4.0 4.3 5.0 6.0 7.0 8.0 9.0, Android
                                  2.0–8.0 as Meta lists them), case-insensitive, sent in Meta's
                                  spelling, de-duplicated, at most 10 → `user_os`. Not an
                                  inclusion. Synchronous 400s: a value outside those formats; a
                                  version of one family with any value of the other (Meta: "You
                                  cannot target the minimum version of one platform with the
                                  other platform"; iOS with Android unversioned is fine); userOs
                                  with devicePlatforms ["desktop"] (an OS list matches mobile
                                  devices only); an OS version on the awareness objective (Meta
                                  allows only iOS or Android there). Refused with a 400 unless
                                  META_OS_TARGETING_ENABLED is exactly "true"; not gated by
                                  global_marketing_ops.
                                  Every invalid value is a synchronous 400 ("invalid campaign
                                  config: metaConfig.targeting: …"). Before anything is created
                                  each audience is read (`GET /{id}?fields=id,account_id,subtype`);
                                  one outside the connected ad account, or a node with no audience
                                  `subtype` (a same-account campaign, ad set or ad id), fails the
                                  job with nothing created. customAudiences / excludedCustomAudiences name
                                  resources of the shared Meta ad account and need
                                  global_marketing_ops on the project (403/503).
variants: AdVariant[]           — One ad per variant (one ad in all for a carousel); at least one is
                                  required, except with `format: "boost"` or `dynamicCreative`,
                                  which take none (400).
```

`AdVariant` (an entry in `variants`):

```
primaryText: string             — Required; non-empty; at most 125 runes
headline: string                — Required; non-empty; at most 40 runes
description?: string             — At most 30 runes
imageUrl?: string               — OPTIONAL https URL to a single image for this variant.
                                  When set, the ad renders as a SINGLE-IMAGE ad: the URL is
                                  sent as `object_story_spec.link_data.picture`, the
                                  documented by-URL field, and META fetches the image
                                  server-side — this service never fetches it. Omitted/empty
                                  yields the previous bare-link creative, so the field is
                                  purely additive. No separate upload call is made.
                                  Validated pre-create: must be absolute, https, and carry NO
                                  embedded userinfo (Meta fetches it, so credentials in the
                                  URL would be handed to Meta). A malformed value fails the
                                  platform job before any paid resource is created.
                                  The image must be reachable by Meta's fetchers; a creative
                                  Meta rejects over the image fails only THAT variant's ad
                                  (non-fatal), and is reported in the result Steps with the
                                  URL's query/fragment stripped (it may be pre-signed).
imageAssetId?: string            — OPTIONAL id of a creative asset previously uploaded against
                                  THIS brief (see POST .../briefs/{brief_id}/creative-assets).
                                  The alternative to `imageUrl`: instead of Meta fetching a
                                  URL, the service resolves the asset to its stored bytes at
                                  dispatch, POSTs them to `/act_<id>/adimages`, and attaches
                                  the returned account-scoped hash as
                                  `object_story_spec.link_data.image_hash`.
                                  Must be a valid UUID naming an asset that exists FOR THIS
                                  BRIEF — an asset belonging to another brief or project is
                                  rejected, as is an asset with no stored bytes. Every such
                                  failure fails the platform job BEFORE any paid resource is
                                  created (no campaign, no ad set, no spend) and RELEASES the
                                  dispatch claim; a bad reference never degrades to a
                                  link-only ad, because the caller asked for an image and
                                  silently creating an imageless ad would spend budget on a
                                  creative nobody approved.
                                  Resolution is bounded: variants naming the SAME asset id
                                  resolve once and share one buffer, and a config naming more
                                  than 240 MiB of DISTINCT assets is refused pre-create.
                                  MUTUALLY EXCLUSIVE with `imageUrl`. Meta documents
                                  `link_data.picture` as "Specify this field or `image_hash`
                                  but not both", so a variant supplying BOTH has no correct
                                  interpretation and is REFUSED — locally, before any
                                  upstream call is made, rather
                                  than discovered at the per-variant creative step where the
                                  campaign and ad set already exist. Supply one or neither;
                                  neither still yields the bare-link creative.
storyImageAssetId?: string       — OPTIONAL second image, shown in Stories (#1167); the variant's
storyImageUrl?: string             own image is used in its other placements. At most one of the two,
                                  each as `imageAssetId` / `imageUrl`. See "Meta Stories image"
                                  below. A synchronous 400 unless META_STORY_IMAGE_ENABLED is
                                  exactly "true".
videoAssetId?: string            — OPTIONAL id of an MP4 creative asset uploaded against THIS
                                  brief (content_type video/mp4), #550 gap 9. The variant
                                  becomes a VIDEO ad. Refused with a synchronous 400 unless
                                  META_VIDEO_ENABLED is exactly "true"; a non-UUID id, or an
                                  `imageUrl` alongside it, is a synchronous 400 too. An
                                  `imageAssetId` alongside it is the video's THUMBNAIL (#1031),
                                  resolved like any image and sent as `video_data.image_hash`;
                                  without one Meta uses a thumbnail it generates. It is a
                                  synchronous 400 unless META_VIDEO_THUMBNAIL_ENABLED is exactly
                                  "true", or when it is not a UUID. A 400 too
                                  is a video variant on a `leadFormId` create unless
                                  META_LEAD_FORM_MEDIA_ENABLED is exactly "true" (#1166). Its
                                  `video_data.call_to_action.value` is then {"link":
                                  "http://fb.me/", "lead_gen_form_id"}, so that ad carries no
                                  registration URL.
                                  Image and video variants may mix in one ad set. Resolved
                                  before anything is created like `imageAssetId` (same brief
                                  scope, same 240 MiB distinct-asset bound and reservation);
                                  an asset that is not video/mp4 fails the job with nothing
                                  created. After the ad set exists and before the first
                                  creative, each DISTINCT video is uploaded ONCE to
                                  `/act_<id>/advideos` (multipart `source`, never retried —
                                  every upload creates a new video; an upload starts only while
                                  the provider deadline holds a request timeout beyond the 20 s
                                  reserve, else that video fails its variants), then `GET /{video_id}
                                  ?fields=status` is polled every 3 s until `video_status` is
                                  `ready`, within ONE 60 s wait shared by every video (cut
                                  short so 20 s of the provider call's deadline remain for the
                                  creatives and ads), and the
                                  preferred auto-generated thumbnail (`GET /{video_id}/thumbnails`)
                                  becomes the creative's image, unless the variant has its own
                                  (no read then). The creative carries
                                  `object_story_spec.video_data` {video_id, image_url or image_hash, message =
                                  primaryText, title = headline, link_description = description,
                                  call_to_action {type, value.link = the UTM-tagged URL}}. A video
                                  that fails to upload, ends `error`, is still processing when
                                  the wait ends, or has no thumbnail fails only its variants
                                  (Steps say why; nothing is re-uploaded — the campaign persists
                                  as created_degraded and is reused as-is). Every uploaded video
                                  id is recorded in the result's `VideoIDs` (asset id -> video
                                  id) and on each ad as `VideoID`.
```

**Meta carousel** (`metaConfig.format: "carousel"`, #550 gap 10). Each variant is one card:

```
cards                           — 2-10 variants (else a synchronous 400). Each card REQUIRES
                                  either an image — `imageUrl` (→ card `picture`) or
                                  `imageAssetId` (uploaded once per distinct image → card
                                  `image_hash`) — or a video (`videoAssetId`, below). Card fields: `headline` → `name`,
                                  `description` → `description`, its own UTM-tagged link
                                  (`utm_content=variant-N`) → `link`, and the ad's
                                  `callToAction` button with that link. The link opens the
                                  registration page, or the card's own `linkUrl`.
videoAssetId?: string           — OPTIONAL per card (#1144): the card plays this stored MP4 (1:1 is
                                  Meta's recommendation, not checked) instead of showing an image.
                                  The rules are a video variant's: no `imageUrl`, and an
                                  `imageAssetId` is its thumbnail. The card sends `video_id` with
                                  `image_hash` (its own thumbnail) or `picture` (the one Meta
                                  generates). Image and video cards may mix. Refused with a
                                  synchronous 400 unless META_CAROUSEL_VIDEO_ENABLED is exactly
                                  "true", besides META_CAROUSEL_ENABLED, META_VIDEO_ENABLED and, for
                                  a thumbnail, META_VIDEO_THUMBNAIL_ENABLED. Not verified live, on
                                  Instagram above all, where Meta's pages disagree on video cards.
linkUrl?: string                — OPTIONAL per card (#1032): an absolute https URL without
                                  credentials, the page this card opens instead of the
                                  registration page, with the same UTM parameters. A bad URL, or
                                  a linkUrl on any other format, is a synchronous 400. Refused
                                  with a 400 unless META_CAROUSEL_CARD_LINKS_ENABLED is exactly
                                  "true". The config snapshot keeps its scheme and host only.
message                         — variant 1's `primaryText` (required) is the ad's one
                                  `link_data.message`; every later card's `primaryText` must be
                                  empty or identical (nothing is silently dropped) — else a 400.
link                            — `link_data.link` (the end card and message destination) is the
                                  registration page with card 1's UTM parameters, whatever card
                                  1 opens. Meta's card ordering default is left as is.
leadFormId                      — a synchronous 400 with a carousel unless
                                  META_LEAD_FORM_MEDIA_ENABLED is exactly "true" (#1166). The same
                                  form is then on `link_data.call_to_action` and on every card's
                                  `call_to_action` ({type, value: {lead_gen_form_id}}); `link_data.link`
                                  and each card's `link` stay the registration page. A 400 too is a
                                  video card or a card's `linkUrl` beside it. Not verified live.
```

The creative is named `<eventName> - Carousel` and the ad `<eventName> - Carousel Ad`; the
campaign and ad set are unchanged. One ad is the full count: the result has `AdCount` 1,
`Format` `"carousel"` and the ad's per-card `CardImageHashes` and, with a video card, `CardVideoIDs`.
Card images upload first, then the videos upload and are waited for as for video ads, then the
creative is sent. A card image the upload refuses, or a video that does not upload, become ready or
have a thumbnail, creates no creative, and a creative or ad Meta refuses creates no ad — either leaves the
campaign `created_degraded` with the reason in Steps (nothing is retried by a re-dispatch).

**Meta dynamic creative** (`metaConfig.dynamicCreative`, #1154). One campaign, one ad set
(`is_dynamic_creative`) and one ad, all PAUSED; the creative carries every image and text
(`asset_feed_spec`):

```
images: object[]                — 1-10, each with exactly one of `imageAssetId` (a stored image of
                                  this brief) and `imageUrl` (https), as on a variant.
primaryTexts: string[]          — 1-5, each at most 1024 characters.
headlines: string[]             — 1-5, each at most 255 characters.
descriptions?: string[]         — up to 5, each at most 255 characters. With none, Meta takes the
                                  text from the linked page.
the campaign                    — objective conversions, or leads with a conversionEvent or
                                  customConversionId. The one button is `callToAction`, the one link
                                  the registration page with `utm_content=variant-1`.
refused beside it               — variants (so also video), a format other than `single`, boostPost,
                                  leadFormId, advantageCreative true, an optimizationGoal.
```

A blank or repeated value, a value of the wrong type and everything above are synchronous 400s. Two stored
images with the same bytes fail the job before anything is created. The result has `DynamicCreative` true,
`AdCount` 1 and the ad's `DynamicImageHashes` (`""` for an `imageUrl`). `add-meta-ad`, with or without
`replaces_ad_id`, answers `409` on such a campaign, because Meta allows one ad in its ad set. Meta does not let
that ad be deleted or archived by itself; its page names no limit on pausing it. The audience estimate ignores the
option. Not verified against a live ad account.

**Meta Stories image** (`metaConfig.variants[].storyImageAssetId` or `storyImageUrl`, #1167). The variant's
creative carries both images in an `asset_feed_spec` with two placement rules: Stories gets this image, and every
other placement of the ad set gets the variant's own. The texts, link and button are shared. Variants without one keep
their ordinary creative, and several ad sets (`adSets`) work as usual.

```
needs                           — the variant's own image; `placements.Stories` true (off by default) and at least
                                  one other placement; objective traffic, awareness, conversions or leads.
other placements allowed        — FacebookFeed, InstagramFeed, FacebookRightColumn,
                                  FacebookMarketplace, FacebookVideoFeeds, FacebookSearch, FacebookNotification,
                                  InstagramExplore, InstagramExploreHome, InstagramProfileFeed, InstagramSearch,
                                  under their own flags and rules.
refused beside it               — every other placement (AudienceNetwork, whose positions Meta's pages do
                                  not agree on, Reels and Threads included), advantagePlacements,
                                  objective engagement, leadFormId, a video variant, a format other than
                                  `single`, dynamicCreative, advantageCreative true.
```

Everything above, both fields together, a malformed value and the variant's own image sent again are synchronous
400s. Two stored images with the same bytes fail the job before anything is created. The ad's result has
`StoryImageHash` (absent for a `storyImageUrl`). `add-meta-ad` has no such field: an ad it adds shows one image
everywhere. Not verified against a live ad account.

**Meta several ad sets** (`metaConfig.adSets`, #1161). One campaign, 2 to 5 ad sets that differ only in
these fields, and the same ads in each: every creative is made once and one ad per ad set carries it. All
PAUSED.

```
name: string                    — the ad set's name on Meta: 1-100 printable characters, different from
                                  the other entries' (case ignored).
budget: number                  — as the campaign-level `budget`; daily or lifetime as
                                  `lifetimeBudget` says.
geoTargets?: string[]           — as the campaign-level `geoTargets`; omitted, US.
targeting?: object              — as the campaign-level `targeting`, with the same flags and the same
                                  global_marketing_ops rule for its audience lists.
refused beside it               — `budget`, `geoTargets` and `targeting` at the campaign level, a format
                                  other than `single`, `dynamicCreative`.
```

An unknown or wrong-typed field and everything above are synchronous 400s, and so is whatever the checks of the
campaign-level fields refuse in any entry; the message names it ("metaConfig.adSets entry 2: …"). `costCap`, a manual bid
and `specialAdCategories` apply to every ad set and are checked against each one. The rest is checked for every
ad set before the campaign is created. A refused or unclear ad set stops the create there: the campaign and the
ad sets already made stay PAUSED and are named in the result, and no ad is made. A refused creative or ad leaves the campaign
`created_degraded`, as with one ad set.

The result lists the ad sets in `AdSets` (`AdSetID`, `Name`, `Budget`), each of `Ads` carries its `AdSetID`, and
`AdSetID` of the campaign is empty. The campaign's budget is the sum. `utm_content` is `variant-<n>` in every ad
set, so clicks are told apart by variant and not by ad set. Pausing and resuming the campaign reaches every ad set
(a deliberately paused one stays paused, and does not stop the others when it is deleted or has no ads);
`toggle-meta-ad-set-status` and `toggle-meta-ad-status` work on each of them. A change of one ad set (#1163)
names it: `ad_set_id` in the body of the budget change and of `add-meta-ad`, `meta_targeting.ad_set_id` in the targeting
change. Without it, or with an ad set this service did not create for the campaign, the answer is `409` and nothing is
sent. A campaign with one ad set does not need it and accepts its own; another platform refuses it (`400`). A new
budget must be above that ad set's cost cap and, when daily, at least 5 times its link-click bid cap (`400`); it is
recorded on the ad set, and the campaign's budget is the new sum. A new end date goes to every ad set, except one
deleted or archived on Meta (`409` when all are): all are read and checked first, and a change that stops part-way is a `503` that says which ad sets have the new end, while the campaign
keeps recording the old one. Sending the same end date again finishes it, unless Meta refused
the date for an ad set: the `503` says so, and its cause (for example its budget) has to be fixed first. The ad sets share one bid, so a bid
change stays a `409`. The audience estimate
refuses `adSets` with a 400: send one entry's `geoTargets` and `targeting`. Not verified against a live ad account.

**Meta boost** (`metaConfig.format: "boost"` + `boostPost`, #1136). One campaign, one ad set and one
ad, all PAUSED; the creative names the post (`object_story_id`) instead of new copy:

```
objective                       — awareness, engagement or traffic (the default); leads and
                                  conversions are a synchronous 400.
refused beside it               — variants, leadFormId, callToAction, conversionEvent,
                                  customConversionId, pixelId, manual `bidding` and advantageCreative true: synchronous 400s.
                                  Every other field works as for an ordinary create.
the Page                        — a post of another Page than the connection's fails the job before
                                  any Meta request.
the post                        — read once before anything is created
                                  (`GET /{post}?fields=id,from{id},is_published,…`, never its
                                  content). The job fails with nothing created when the connected
                                  Page did not publish it, it is unpublished, scheduled, expired or
                                  an ad's own post, Meta reports it not eligible or names another
                                  post to promote, or the read fails, is not permitted or leaves one
                                  of these open.
UTM parameters                  — sent as the creative's `url_tags` (`utm_content=variant-1`), which
                                  Meta adds to the post's own links. The brief's registration URL is
                                  still required but is not where the ad leads.
Advantage+ creative             — while META_ADVANTAGE_CREATIVE_ENABLED is on, every feature and
                                  multi-advertiser ads are OPT_OUT.
```

The campaign's Ad Format name segment is `Boost` instead of `Social`, the creative is
`<eventName> - Boost <post id>` and the ad `<eventName> - Ad 1`. The result has `AdCount` 1, `Format`
`"boost"` and `BoostedPostID`. Meta may answer with an existing creative of the post, so the creative is
read back: one of another post, or that cannot be confirmed to name this one, gets no ad, and one whose UTM
parameters differ adds a warning to Steps. A creative or ad Meta refuses leaves the campaign `created_degraded`. `add-meta-ad`
answers `409` on a boost campaign; the audience estimate ignores `format` and `boostPost`; the ad preview
works as for any ad. `boostPost` does not need `global_marketing_ops`: the post is already public.

Copy limits are enforced by the client before any upstream call, so a variant that
exceeds them fails the platform job pre-create (async — not a synchronous 4xx). The
composed ad-creative NAME (`<eventName> - Variant N`) is also capped at 255 runes and
rejected pre-create, so keep `eventName` well short of that so the suffix fits.

Connection prerequisites (from the Meta connection, not this config): `page_id` is REQUIRED,
format-validated (numeric), and length-bounded (`MaxLength 64`) at connection creation (a
missing/malformed/over-long value is a 4xx there, not a runtime dispatch failure). `account_id`
(`act_<digits>`, same format/length rules when present) is OPTIONAL at connection creation —
mirroring the Google Ads bootstrap (see the Platform Connections section) — so a connection can
be created with credentials only, then have an account chosen via `GET
.../connection-meta-ads/accounts` and set with `PUT`. Only the campaign-create job (async — 202,
then the polled result) checks account selection: it fails pre-create when none is chosen, never a
503, since waiting cannot fix a choice only a human can make. **The polled result names the
class, not the cause** — since issue #208 `dispatchPlatform` reports a dispatcher error as a fixed
sentence per class (`DispatchFailureMessage`), here "this project's meta-ads connection cannot be
used as configured (reason: account_not_selected); nothing was sent". The same token is the
`reason=account_not_selected` field on the "platform dispatch failed before upstream create" log
line; that is what tells a missing account selection apart from a bad credential. The token is a
log/reason token, not a machine-readable field: a UI that wants to act on the fault should still
read the connection's state. The status toggle and metrics read do NOT require an account id — both
target an existing campaign by its platform id and never read `AccountConfig.AccountID` — so an
account selection cleared after the campaign was created does not block pausing/resuming it or
reading its metrics. All three do share the credential-state checks (active connection, decodable
credentials, non-empty access token), tagged the same way as Dispatch's.

Destination URL: the ad points at the brief's registration URL. The Meta client validates it
before any upstream create — it must be an absolute **HTTPS** URL with a real hostname, carry NO
embedded userinfo/credentials, and have a cleanly parseable query. A URL that violates these
fails the dispatch job pre-create (the brief endpoint accepts any string; this is enforced at
dispatch, not at brief creation).

#### TwitterConfig (the `twitterConfig` object)

X (Twitter) per-platform config. **Budget is in the ad ACCOUNT's currency**, not USD — X
serializes it as `daily_budget_amount_local_micro`, interpreted in the account's local currency;
the service does no FX conversion.

```
budgetAmount: number            — DAILY budget in whole units of the account currency (e.g. 500 =
                                  500 USD/JPY/…). Must be POSITIVE; a non-positive or non-finite
                                  value is rejected by the client during dispatch (a pre-create job
                                  failure, since campaign creation is async).
startDate: string               — YYYY-MM-DD. Must be in the future by at least a few minutes
                                  (a start too close to now can cross UTC midnight before the
                                  line-item POST and orphan the campaign, so it is rejected).
endDate: string                 — YYYY-MM-DD. Must be STRICTLY AFTER startDate. (Both date rules
                                  are enforced by the client during dispatch — a violation fails the
                                  platform job pre-create, not a synchronous 4xx.)
tweetId?: string                — An existing promotable tweet id to promote. Takes precedence
                                  over tweetText — if both are set, tweetId is promoted as-is and
                                  tweetText is ignored (recorded as a step). Omitted (and tweetText
                                  also omitted) → the manual-tweet workflow: the campaign + line
                                  item are created and the operator attaches the promoted tweet
                                  manually (the result carries a warning + the sanitized destination
                                  URL). A create that can't confirm the promoted-tweet association
                                  is reported as an UNCONFIRMED degraded outcome, not a clean
                                  success.
tweetText?: string               — Used ONLY when tweetId is empty: authors a NEW tweet carrying
                                  this text (the brief's UTM'd registration URL is appended if not
                                  already embedded — that URL keeps its own existing query string
                                  verbatim beside the UTM parameters, since it is the ad's real
                                  click destination, and keeps its #fragment for the same reason —
                                  `#register` and a hash-router route both decide where the click
                                  actually lands), then promotes it.
                                  Because that query AND fragment are PUBLISHED verbatim, this is
                                  the one path that first screens EVERY URL in the composed tweet
                                  text — the registration URL's own parameters and any link the
                                  caller put in their own copy, whether or not that link is
                                  written with an `http(s)://` scheme, since X linkifies and
                                  publishes `www.host/…?…` and bare `host.tld/…?…` alike — and
                                  refuses, pre-create, a key that matches its credential
                                  denylist. That denylist is exactly four tiers, and it is a
                                  DENYLIST, not a judgement about what looks like a secret: an
                                  exact name (`access_token`, `sessionId`, `jwt`, `password`,
                                  `signature`, `JSESSIONID`, `PHPSESSID`, …); an unambiguous
                                  fragment anywhere in the name (`token`, `secret`, `oauth`,
                                  `hmac`, `assertion`, `csrf`, `xsrf`, `saml`, …, so
                                  `secret_token`, `_csrf` and `SAMLResponse` are all refused); a
                                  credential word standing as a whole `-`/`_`/`.`-delimited
                                  component (`auth`, `sid`, `pwd`, `passwd` — so `auth_cookie`
                                  and `connect.sid` are refused while `author` and `aside` are
                                  not); and `key`, either as the name's final component
                                  (`api_key`, `auth_key`) or as a component qualified by the word
                                  in front of it (`access_key_AKIA…`, `api-key-…`). All tiers are
                                  case-insensitive and separator-insensitive. What this does NOT
                                  claim to catch: a credential parameter whose name shares no word
                                  with the lists above, and a secret carried in the URL's PATH
                                  rather than its query or fragment — an events service cannot
                                  denylist path words without refusing `/sessions/`. The same screen
                                  runs over a URL's FRAGMENT when it is written in `key=value`
                                  form, because the OAuth implicit flow delivers its bearer token
                                  after the `#` and such a URL may have no query at all; a plain
                                  section anchor (`#register`) has no key and passes. A query
                                  string or fragment
                                  that cannot be parsed is refused rather than read as having no
                                  parameters. A URL carrying embedded userinfo
                                  (`https://user:pass@host/…`) is refused whether or not it has a
                                  query, which closes the gap that the registration URL's own
                                  userinfo check never covered links pasted into caller copy. The
                                  error never renders the caller's key: it points at the parameter
                                  by the fixed VOCABULARY WORD that classified it, because a
                                  parameter NAME is free text too and
                                  `?oauth_token_<secret>=x` would otherwise reproduce the secret in
                                  a persisted, logged error. A BARE query component with no `=` may
                                  itself be the credential, names no word at all, and redacts the
                                  URL instead. Values are never rendered. Routing and
                                  attribution parameters are unaffected, `code` and `pin` included
                                  — a discount code is not a credential.
                                  The authored tweet is ALWAYS promoted-only
                                  (`nullcast=true`, sent explicitly, never relied on
                                  as X's default) — it never appears on the public timeline or to
                                  followers. Rejected pre-create if the composed text (counting any
                                  embedded `http(s)` URL at X's fixed t.co weight of 23 characters
                                  each, not
                                  raw length — schemes match case-insensitively, and punctuation
                                  around the link is counted as prose, not as part of it: trailing
                                  ASCII sentence marks and unmatched closing brackets are trimmed
                                  off the end, while `<`, `>` and CJK sentence punctuation
                                  (`。`, `、`, `！`, `？`, `，`, `：`, `；`) end the link outright,
                                  since a CJK sentence puts no space before its stop) exceeds the
                                  280-character cap, or if its raw size
                                  exceeds an 8 KiB request bound that the weighted cap — under
                                  which a scheme-ful URL costs 23 whatever its length — does not
                                  impose. A SCHEME-LESS link (`events.example/r?…`) is counted at
                                  its RAW length instead, even though X linkifies and shortens it:
                                  deciding which dotted token X actually linkifies needs
                                  twitter-text's TLD registry, and every token guessed wrong near
                                  the 280 boundary is a create refused for copy X would have
                                  accepted. The credential screen below does read scheme-less
                                  links — screening one X does not linkify costs a refusal the
                                  operator fixes by deleting a parameter, which is the cheap
                                  direction; weighting one does not. That cap is X's WEIGHTED
                                  one, not a rune count: runes outside twitter-text's weight-1
                                  ranges (CJK and beyond) cost 2 each, while an emoji presentation
                                  sequence — skin tone, ZWJ family, keycap, country flag — costs 2
                                  in total. An authoring failure is
                                  non-fatal — the campaign + line item still return, degraded — with
                                  three distinct outcomes: a definite rejection (safe to retry/author
                                  manually), an UNCONFIRMED outcome (may have published — verify in
                                  X Ads Manager and delete any stray tweet before retrying), or a
                                  clean id that is then promoted like an explicit tweetId.
asUserId?: string                — Pins which of the ad account's promotable users authors the
                                  tweet (only meaningful with tweetText). Omitted → auto-resolved
                                  via the account's promotable-users list: exactly one candidate is
                                  used, zero or several are refused (never guessed). The refusal
                                  carries the COUNT of candidates, never their user ids: the message
                                  reaches an operator through the campaign's persisted warning and
                                  steps, and the ids are visible in X Ads Manager, where whoever
                                  sets `asUserId` is already looking. The candidate list is read
                                  across every page, so a pinned user is not reported absent for
                                  sitting on page two; if the page cap is reached with results
                                  still outstanding, the lookup is refused as inconclusive rather
                                  than concluding from a truncated list; so is a FULL page that
                                  returns no next_cursor X gives a meaning to. A short page is
                                  conclusively last under X's documented rule and resolves
                                  normally.
                                  The CONNECTION wins when it declares `as_user_id`: a request
                                  naming a different handle is refused pre-create, and one naming
                                  none inherits the connection's rather than auto-resolving. The
                                  promotable-users list answers "is this handle promotable by this
                                  ad account", which on the SHARED LF system connection is true of
                                  every LF handle — so it cannot answer whether THIS project may
                                  publish as that handle, and without `as_user_id` nothing was
                                  asking. The refusal names neither the requested nor the
                                  configured id.
imageAssetId?: string            — The id of a creative asset uploaded to THIS brief
                                  (`upload-creative-asset`), attached as the IMAGE of the authored
                                  tweet (LFXV2-2665). Requires `tweetText` and no `tweetId` — an
                                  existing tweet's media cannot be changed, so that combination is
                                  refused pre-create rather than promoting a tweet without the
                                  requested image. Refused pre-create, before X is contacted, when
                                  the id is malformed, the asset does not exist for this brief
                                  (another brief's or project's asset is not found), the stored
                                  asset exceeds X's 5 MiB image limit (checked on its stored size
                                  before it is loaded), or the creative-asset store is not
                                  configured. The image is uploaded through the X API v2 chunked
                                  media upload (`media_category=tweet_image`, OAuth 1.0a user
                                  context — the connection's existing credential), added to the ad
                                  account's Media Library under a name derived from its SHA-256,
                                  and sent as `media_keys` on the tweet — all BEFORE the campaign
                                  POST, so an upload failure creates nothing billable. A later
                                  dispatch of the same image to the same account finds that
                                  library entry by name and uploads nothing. The result records
                                  `MediaKey`.
geoTargets?: string[]            — Country targeting (#564). ISO 3166-1 alpha-2 codes, trimmed,
                                  uppercased and de-duplicated; at most 50. Before anything is
                                  created each code is resolved with X's
                                  `GET targeting_criteria/locations?location_type=COUNTRIES&country_code=XX`,
                                  which must answer exactly one country-level entry; the line item
                                  this create makes then gets one `LOCATION` / `EQ` criterion per
                                  country (`POST accounts/:id/targeting_criteria`). Omitted, the
                                  line item has no location criterion and serves worldwide, as
                                  before.
languages?: string[]             — Language targeting (#564). X language values (e.g. `en`, `ja`),
                                  trimmed, lowercased and de-duplicated, 2-8 letters or hyphens; at
                                  most 20. Checked against X's `GET targeting_criteria/languages`
                                  before anything is created, then sent as `LANGUAGE` / `EQ`
                                  criteria. Omitted, no language criterion.
                                  For BOTH lists: OFF unless TWITTER_CREATE_TARGETING_ENABLED is
                                  exactly "true" — while off, a config setting either is refused
                                  with a synchronous 400 naming the flag. A value that is not an
                                  array of strings (null reads as absent), a blank or malformed
                                  entry, or a list over its cap is a synchronous 400
                                  `invalid campaign config: twitterConfig.<field>: …`. A country or
                                  language X does not offer, or a lookup that cannot be read, fails
                                  the job before anything is created. The criteria are POSTed one
                                  at a time after the line item and BEFORE the promoted tweet; if
                                  one fails, the create stops there (no tweet is authored or
                                  promoted) and the job reports the PAUSED campaign and line item
                                  with how many criteria were applied — enable nothing until the
                                  targeting is completed in X Ads Manager (an ambiguous failure is
                                  worded UNCONFIRMED). The job's `error` is the fixed "created the
                                  campaign but could not confirm its setup finished" sentence; the
                                  applied count, the failed criterion and the warning are recorded
                                  as a step in the campaign row's stored result. Such a partial create is RETAINED: a repeat
                                  of this API request does not re-dispatch it but answers
                                  "reconciliation required", so an operator completes the
                                  targeting in X Ads Manager (or reconciles the row) — there is no
                                  automatic API retry. Inside the client, a create that finds its
                                  line item by name (reuse) changes its targeting only if X reports
                                  it PAUSED, and then posts only the criteria it does not already
                                  hold, before the tweet; a line item that is not PAUSED, or whose
                                  status or criteria cannot be read, stops the create before the
                                  tweet with its targeting unchanged (a reused row is
                                  `created_degraded`). Not role-gated: a
                                  country or language names no account resource.
keywords?: string[]              — Broad keyword targeting (#564 gap 4): each sent as a
                                  `BROAD_KEYWORD` / `EQ` criterion (the value is the keyword text)
                                  after the languages. Trimmed, 1-80 characters with no control
                                  character, case-insensitive duplicates dropped, at most 60. A
                                  step names a keyword by its number only, and the stored config
                                  snapshot reduces a link in one.
interestIds?: string[]           — Interest targeting (#564 gap 4): X interest ids (1-19 digits,
                                  the `targeting_value` of `GET targeting_criteria/interests`), each
                                  sent as an `INTEREST` / `EQ` criterion after the keywords. The
                                  interest list is walked to its end before anything is created; an
                                  id it does not list, or a list that cannot be read to its end,
                                  fails the job with nothing created. At most 60, duplicates
                                  dropped.
                                  For BOTH: the same TWITTER_CREATE_TARGETING_ENABLED flag, criterion
                                  POST path, failure handling and reuse rules as `geoTargets`; a
                                  wrong JSON type (null reads as absent), a blank or malformed
                                  entry, or a list over its cap is a synchronous 400 `invalid
                                  campaign config: twitterConfig.<field>: …`. Not role-gated.
conversationTopics?: string[]    — Conversation topic targeting (#564 gap 8): X conversation topic
                                  values (the `targeting_value` of
                                  `GET targeting_criteria/conversations`, e.g. `a1`), trimmed,
                                  lowercased, 1-32 letters or digits, duplicates dropped, at most
                                  60. Each is sent as a `CONVERSATION` / `EQ` criterion after the
                                  interests, spelled as X listed it. The conversation list is
                                  walked to its end before anything is created; a topic it does not
                                  list, or a list that cannot be read to its end, fails the job with
                                  nothing created. The same TWITTER_CREATE_TARGETING_ENABLED flag,
                                  criterion POST path, failure handling, reuse rules and synchronous
                                  400s as `keywords` / `interestIds`. Not role-gated.
platforms?: string[]             — Device platform targeting (#564 gap 9): X platform values (the
                                  `targeting_value` of `GET targeting_criteria/platforms`, e.g. `0`
                                  for iOS) — X's device platforms, not the request's ad platforms.
                                  Trimmed, lowercased, 1-32 letters or digits, duplicates dropped,
                                  at most 10. Each is sent as a `PLATFORM` / `EQ` criterion after the
                                  conversation topics, spelled as X listed it; the platform list is
                                  walked to its end first, and a value it does not list, or a list
                                  that cannot be read, fails the job with nothing created. Omitted,
                                  the line item serves on every platform, as before. The same flag,
                                  criterion path, failure and reuse rules and synchronous 400s as
                                  `conversationTopics`. Not role-gated.
devices?: string[]               — Device targeting (#564 gap 9): X device values (the
                                  `targeting_value` of `GET targeting_criteria/devices`, e.g. `1q`
                                  for the iPhone 3GS). Trimmed, lowercased, 1-32 letters or digits,
                                  duplicates dropped, at most 60. Each is sent as a `DEVICE` / `EQ`
                                  criterion after the platforms, spelled as X listed it; the device
                                  list is walked to its end first, and a value it does not list, or a
                                  list that cannot be read, fails the job with nothing created. X
                                  refuses a platform broader than a chosen device (iOS with an
                                  iPhone); that is not checked here, so such a pair fails at its
                                  criterion POST, after the PAUSED line item exists. Same flag,
                                  failure and reuse rules and synchronous 400s as `platforms`.
                                  Not role-gated.
ageBucket?: string               — Age targeting (#564 gap 9): ONE of X's AGE_BUCKET values (X
                                  allows a single age bucket per line item), trimmed and
                                  uppercased: AGE_13_TO_24, AGE_13_TO_34, AGE_13_TO_49,
                                  AGE_13_TO_54, AGE_OVER_13, AGE_18_TO_34, AGE_18_TO_49,
                                  AGE_18_TO_54, AGE_OVER_18, AGE_21_TO_34, AGE_21_TO_49,
                                  AGE_21_TO_54, AGE_OVER_21, AGE_25_TO_49, AGE_25_TO_54,
                                  AGE_OVER_25, AGE_35_TO_49, AGE_35_TO_54, AGE_OVER_35,
                                  AGE_OVER_50 (there is no AGE_18_TO_24). Sent as one `AGE` / `EQ`
                                  criterion after the devices, with the bucket as its value. The
                                  list is X's SDK enumeration (docs.x.com shows only AGE_21_TO_34)
                                  and is not confirmed live. Blank or omitted: every age. On a
                                  reused line item, a live AGE criterion with the same bucket is
                                  kept and not re-sent; a different live bucket stops the create
                                  before ANY criterion is written and before the tweet (its
                                  targeting unchanged; reconcile in X Ads Manager).
gender?: string                  — Gender targeting (#564 gap 9): `MALE` or `FEMALE`
                                  (case-insensitive), sent as one `GENDER` / `EQ` criterion after
                                  the age bucket with X's value `1` (male) or `2` (female). Blank or
                                  omitted: every gender, X's default. Reuse follows `ageBucket`:
                                  the same live gender is kept, a different one stops the create
                                  before any criterion is written.
                                  `ageBucket` and `gender` must be JSON strings (null reads as
                                  absent); otherwise, or outside their sets, or set while
                                  TWITTER_CREATE_TARGETING_ENABLED is off, the create is a
                                  synchronous 400 `invalid campaign config: twitterConfig.<field>: …`,
                                  re-checked at dispatch. Not role-gated.
audienceExpansion?: string       — Line-item audience expansion (#564 gap 11): `BROAD`, `DEFINED`
                                  or `EXPANDED` (trimmed, case-insensitive), sent as the new line
                                  item's `audience_expansion` on `POST accounts/:id/line_items`
                                  ("expand the reach of campaigns by targeting users similar to
                                  those already targeted"). Omitted or blank, nothing is sent and X
                                  applies no expansion, as before. A line item reused by name keeps
                                  its own expansion, and a warning step says so. OFF unless
                                  TWITTER_AUDIENCE_EXPANSION_ENABLED is exactly "true" — while off, a
                                  non-blank value is a synchronous 400 naming the flag. A value
                                  outside the set, or one that is not a string (null reads as
                                  absent), is a synchronous 400 `invalid campaign config:
                                  twitterConfig.audienceExpansion: …`. Not role-gated.
goal?: string                    — Conversion optimization (#564 gap 5): `WEBSITE_CONVERSIONS`
                                  (trimmed, case-insensitive) is the only value. Sent as the new
                                  line item's `goal` on `POST accounts/:id/line_items` ("the
                                  optimization setting to use with this line item"), so X optimizes
                                  delivery toward the conversions the web event tag below records;
                                  the `objective` stays `WEBSITE_CLICKS` and bidding is unchanged.
                                  Omitted or blank, nothing is sent and X applies the objective's
                                  default goal, as before.
primaryWebEventTag?: string      — The web event tag that goal optimizes toward, sent as the line
                                  item's `primary_web_event_tag` (X: "required when the line item's
                                  goal is set to WEBSITE_CONVERSIONS"). The tag's id as
                                  `GET accounts/:id/web_event_tags` lists it (e.g. `o3bk1`; not the
                                  `tw-…-…` event id Events Manager shows): trimmed, lower-cased,
                                  1-32 letters or digits. Checked for shape only — no tag list is
                                  read — so a tag X does not know fails the line-item POST, after the
                                  PAUSED campaign exists, and the job returns it as a partial.
                                  For BOTH: `goal` needs `primaryWebEventTag` and
                                  `primaryWebEventTag` needs `goal`. A line item reused by name keeps
                                  its own goal, and a warning step says so. OFF unless
                                  TWITTER_WEBSITE_CONVERSIONS_ENABLED is exactly "true" — while off,
                                  either one non-blank is a synchronous 400 naming the flag. A value
                                  that breaks these rules, or is not a string (null reads as absent),
                                  is a synchronous 400 `invalid campaign config: twitterConfig.<field>:
                                  …`, re-checked at dispatch. A non-blank `primaryWebEventTag` needs
                                  `global_marketing_ops` (a synchronous 403 otherwise): a web event
                                  tag is a resource of the X ad account every foundation shares, as
                                  Microsoft conversion goals are. `goal` alone is not gated. Not
                                  verified live.
followerLookalikeUserIds?: string[] — Follower look-alikes (#564 gap 4c): numeric X user ids
                                  (1-19 digits, no leading zero, within int64; trimmed and
                                  de-duplicated; at most 60), e.g. `14230524`. Each is sent as a
                                  `SIMILAR_TO_FOLLOWERS_OF_USER` / `EQ` criterion on the new line
                                  item, after `platforms` and before the included custom audiences,
                                  and counts toward the 60-criteria per-create total. NOT looked up
                                  before create — X's Ads API has no user lookup — so an id X refuses
                                  fails at its own criterion POST: the create stops before any tweet,
                                  returning the PAUSED campaign and line item as a retained partial
                                  ("targeting incomplete … do not enable the line item"), exactly as
                                  for any other criterion failure; repeating the request answers
                                  reconciliation required. OFF unless
                                  TWITTER_FOLLOWER_LOOKALIKES_ENABLED is exactly "true" — while off,
                                  a non-empty list is a synchronous 400 naming the flag. A malformed
                                  id, a list over its cap, or a value that is not an array of strings
                                  (null reads as absent) is a synchronous 400 `invalid campaign
                                  config: twitterConfig.followerLookalikeUserIds: …`. Not role-gated.
variants?: {tweetText: string}[] — One promoted tweet per variant (#564 gap 10), the shape the other
                                  platforms' `variants` take. 1-5 entries; each tweetText trimmed,
                                  non-blank, unique ignoring case; `tweetText` is the only key. Never
                                  with `tweetId` or a top-level `tweetText`. Each variant is authored
                                  as its own nullcast tweet (tweetText's composition, 280-weighted
                                  length and credential-screen rules, destination tagged
                                  `utm_content=variant-N`; copy over 280 on its own, or with no URL
                                  of its own and over 280 once the destination is appended, is a
                                  synchronous 400) and promoted on the ONE line item —
                                  authored then promoted, variant by variant. `imageAssetId` rides on
                                  every variant. The result records every promoted tweet:
                                  `PromotedTweets: [{Variant, TweetID, Authored, PromotedTweetID,
                                  Warning}]` (in the result blob, no migration); `PromotedTweetID` /
                                  `AuthoredTweetID` repeat the first. DECIDED OUTCOME (2026-11-14): a
                                  variant that fails does not stop the others and nothing is rolled
                                  back (a published tweet cannot be unpublished) — the row is
                                  `created_degraded`, `PromotedTweetWarning` and a step name the
                                  failed variants. On a line item reused by name: none promoted →
                                  author every variant; exactly as many promoted as variants → reuse
                                  them (copy not compared); another count or an unreadable list →
                                  nothing authored, verify in X Ads Manager. Pause/resume (campaign +
                                  line item), budget, bid and keyword levers act on the line item
                                  every variant serves through, so they govern all variants at once.
                                  `asUserId` / the connection's `as_user_id` bind variants as they
                                  bind tweetText. OFF unless TWITTER_TWEET_VARIANTS_ENABLED is exactly
                                  "true" — while off, a non-empty list is a synchronous 400 naming the
                                  flag. A rule breach or wrong shape (null reads as absent) is a
                                  synchronous 400 `invalid campaign config: twitterConfig.variants:
                                  …`. Not role-gated.
card?: {headline: string}        — Website card (#564 gap 6). `headline` (the only key) is trimmed,
                                  1-70 characters, no control character, no link carrying a
                                  credential query parameter (the tweet text's screen). Needs media, `imageAssetId`
                                  or `videoAssetId` (never both; the card's MEDIA component carries
                                  its media_key), and an authored tweet (`tweetText` or `variants`,
                                  never `tweetId`). Created ONCE, after the line item and its
                                  targeting, immediately before the first authoring write:
                                  `POST accounts/:account_id/cards` with JSON
                                  `{"name":"lfx-card-<hash of the campaign name>","components":[
                                  {"type":"MEDIA","media_key":"<the image's media_key>"},
                                  {"type":"DETAILS","title":"<headline>","destination":{"type":
                                  "WEBSITE","url":"<registration URL + UTMs,
                                  utm_content=website-card>"}}]}`; the returned `card_uri` is sent
                                  on every authored tweet (`card_uri`, and then no `media_keys` —
                                  the image rides in the card) and recorded as `CardURI`. A card
                                  POST that fails publishes nothing: the row is `created_degraded`
                                  ("website card creation failed … no tweet was authored or
                                  promoted", UNCONFIRMED when the card may exist — harmless, a card
                                  is neither public nor billable). A create that reuses an earlier
                                  attempt's promoted tweet creates no card. The tweet copy is
                                  composed as before (its inline link kept). OFF unless
                                  TWITTER_WEBSITE_CARD_ENABLED is exactly "true" — while off, a card
                                  is a synchronous 400 naming the flag. A rule breach or a wrong
                                  shape (null reads as absent) is a synchronous 400 `invalid campaign
                                  config: twitterConfig.card: …`. Not role-gated. Not verified live.
videoAssetId?: string            — Video creative (#564 gap 7): the id of an MP4 creative asset of
                                  THIS brief (upload-creative-asset, `content_type` `video/mp4`, at
                                  most 30 MiB). Attached to the authored tweet(s) instead of an
                                  image (`media_keys`), or used as the website card's `MEDIA`.
                                  Requires an authored tweet (`tweetText` or `variants`, never
                                  `tweetId`); never with `imageAssetId`. Before anything billable:
                                  X API v2 chunked upload — `POST /2/media/upload/initialize`
                                  `{"media_type":"video/mp4","total_bytes":N,"media_category":
                                  "amplify_video"}`, one `…/{id}/append` per 4 MiB segment,
                                  `…/{id}/finalize`, then `GET /2/media/upload?command=STATUS` while
                                  `processing_info` is pending (at most 6 checks, each wait at most
                                  5 s) — and the media_key added to the Media Library under its
                                  SHA-256 name (`media_type=VIDEO`), found and reused by a later
                                  create of the same bytes (no second upload). A failed upload,
                                  `processing_info.state` `failed`, or processing not finished
                                  within the bound fails the job with NOTHING created (no campaign,
                                  no tweet). A create with a video may name at most 30 targeting
                                  criteria in total. An asset missing for this brief, over 30 MiB or
                                  not `video/mp4` fails the job before any X request (and the image
                                  slots refuse a video). OFF unless TWITTER_VIDEO_ENABLED is exactly
                                  "true" — while off, a synchronous 400 naming the flag; a malformed
                                  id, one beside `imageAssetId`/`tweetId` or without an authored
                                  tweet, more than 30 criteria, or a non-string (null reads as
                                  absent) is a synchronous 400. Not role-gated. Not verified live.
customAudienceIds?: string[]     — X custom audiences to TARGET (#564 gap 3), ids from
                                  GET .../twitter-ads/custom-audiences (e.g. `1nmth`). Sent as
                                  `CUSTOM_AUDIENCE` / `EQ` criteria on the new line item, after
                                  the location and language criteria.
excludedCustomAudienceIds?: string[]
                                — X custom audiences to EXCLUDE, sent as `CUSTOM_AUDIENCE` / `NE`
                                  criteria, posted FIRST of all the criteria so a create that stops
                                  part-way has applied the suppression before any inclusion.
                                  For BOTH lists: each id is 1-32 letters or digits, sent exactly
                                  as given (not trimmed); at most 60 per list; a blank, malformed
                                  or repeated id, or an id in both lists, is a synchronous 400
                                  `invalid campaign config: twitterConfig.<field>: …`, as is a
                                  value that is not an array of strings (null reads as absent).
                                  ALL THE TARGETING LISTS TOGETHER (`geoTargets`, `languages`,
                                  `keywords`, `interestIds`, `conversationTopics`, `platforms`,
                                  `devices`, `ageBucket`, `gender`, `followerLookalikeUserIds`,
                                  `customAudienceIds`,
                                  `excludedCustomAudienceIds`, counted after de-duplication) may
                                  name at most 60 criteria per create: each is
                                  a separate X write paced at one per second inside the two-minute
                                  dispatch budget, so more could not finish. Over that is a
                                  synchronous 400 `invalid campaign config: twitterConfig: …`.
                                  Before anything is created every id is read with
                                  `GET accounts/:id/custom_audiences?custom_audience_ids=…&with_deleted=true`
                                  and must come back live and `targetable`; a missing, deleted or
                                  non-targetable audience fails the job with nothing created, naming
                                  the id (and X's `reasons_not_targetable`, e.g. `TOO_SMALL`). An
                                  audience returned without its `deleted` or `targetable` flag is an
                                  unreadable answer and also creates nothing. An
                                  NE criterion must be echoed as NE (an echo without
                                  `operator_type` reads as X's default EQ and is UNCONFIRMED).
                                  Criterion failures and reuse behave as for `geoTargets`. OFF
                                  unless TWITTER_CUSTOM_AUDIENCES_ENABLED is exactly "true" (400
                                  naming the flag while off). The audiences belong to the LF X ad
                                  account every foundation shares, so either list also requires
                                  `global_marketing_ops` on the project (403; 503 when the check
                                  cannot be made).
```

Connection prerequisites (from the X connection, not this config): the OAuth1 4-tuple (consumer
key/secret + access token/secret), plus an `account_id` AND a `funding_instrument_id` — both
REQUIRED, both ALPHANUMERIC (`^[A-Za-z0-9]+$`, e.g. `account_id` `8r7gb`), and both
pattern/length-validated (`MaxLength 64`) at connection creation. The X client requires both and
interpolates them into the account-scoped request path, so a missing/malformed value is rejected as
a 4xx at connection creation rather than surfacing as an asynchronous dispatch failure.
An OPTIONAL `as_user_id` (numeric or `""`, `^([0-9]+)?$`, `MaxLength 32`) declares which promotable handle
this connection's tweets are authored under. It is an authorization control rather than a routing
value: where it is set, a campaign config naming a different `asUserId` is refused pre-create and
one naming none inherits it; where it is absent, dispatch behaves exactly as before.
On PUT, omitting a stored `as_user_id` is refused with 400 (issue #300); clearing the declared
identity takes an explicit `""`, which is why the pattern admits the empty string.
That refusal is scoped to requests that actually AUTHOR a tweet — `tweetId` empty and `tweetText`
non-empty, both judged AFTER trimming, so a whitespace-only `tweetId` counts as absent here
exactly as it does at the client and cannot skip the check by looking present. An explicit `tweetId` wins, so no tweet is authored, no promotable user is resolved, and
a mismatched `asUserId` is ignored along with the `tweetText` it would have signed, rather than
failing a request over a field nothing reads (the same treatment an unused, malformed `tweetText`
gets). Bootstrap holds a seeded `as_user_id` to the same 32-character bound as the HTTP contract —
it writes past Goa straight to the repository, and the shared fallback row has no second opinion
downstream.

Destination URL: the ad points at the brief's registration URL. The X client validates it before any
upstream create — it must be an absolute **http/https** URL with a real hostname and carry NO
embedded userinfo/credentials; a violation fails the dispatch job pre-create. The same userinfo
rejection now also applies to every URL found in caller-supplied `tweetText`, which the registration
URL's validator never saw. A registration URL whose query cannot be parsed is refused rather than
published: the query is parsed only to VALIDATE it, and an unreadable one cannot be screened for
credentials at all, so the dispatch fails rather than publishing a query nothing has read. A query
that parses is then copied into the destination **byte for byte** — parameter order and percent
escaping included — with the generated `utm_*` pairs appended after it, and a pre-existing `utm_*`
key dropped where it collides. Where nothing collides the query is not reassembled at all — the
original bytes are used as written, so a query's empty components (`a=1&&b=2&`) survive too. The
#fragment is screened the same way, and a BARE fragment that looks like a credential (`#access_token`
with no `=`) is refused rather than published, while section anchors such as `#register` pass. An
earlier build round-tripped the query through Go's encoder, which
sorts keys and rewrites `%20` as `+`; that broke the verbatim promise on the one URL in the flow
where byte fidelity is the point. Validation errors
redact the URL (**scheme+host only** — the path is dropped too, because a magic-link or reset
credential lives in a path segment as often as in a query) so a persisted error can't leak a
userinfo/path/query secret.
**On the `tweetText` path that protection is not sufficient by itself:** the registration URL is
embedded in the tweet that gets published, INCLUDING its own pre-existing query parameters, which
are kept verbatim because they are what routes the visitor. It is then publicly visible — in the
tweet and in X Ads Manager — so the registration URL must not carry a `?token=…`-style credential.
Redaction protects what is *persisted*; nothing can un-publish what was sent to X.

### JobCreateResponse (returned immediately from `POST .../campaigns`)

Campaign creation is asynchronous (see [Campaign Creation](#campaign-creation-implementation-phase)). The `POST` does not return campaign results; it returns a job handle to poll.

```
jobId: string                   — Poll GET /projects/{projectId}/jobs/{jobId}
status: 'queued'                — Initial status; always 'queued' on create
platforms: CampaignPlatform[]   — Platforms this job will create on (echoed from the request)
```

### JobPollResponse (returned from `GET .../jobs/{jobId}`)

```
jobId: string
status: 'queued' | 'running' | 'succeeded' | 'partial' | 'failed'
                                — 'partial' = some platforms succeeded, some failed
result?: PlatformResult[]       — Per-platform results, written once when the job
                                  reaches a terminal state (absent while queued/running)
error?: string                  — Terminal error, if the job failed as a whole
```

### PlatformResult (per-platform outcome, embedded in JobPollResponse.result)

```
platform: string        — Platform this result is for
ok: boolean             — Whether the campaign was created (or reused) successfully
campaignId?: string     — Upstream platform campaign id (present when ok)
error?: string          — Failure reason (present when not ok)
hubspotUrl?: string     — Deep link to this campaign's email in the HubSpot editor.
                          Email (HubSpot) channel only, populated once the portal that
                          created the draft is known — absent for every other platform and
                          for campaigns created before this field existed.
reconcile?: ReconcileIdentifier[]
                        — Only when the dispatch's claim was lost before its result was
                          recorded: identifiers of what it created upstream (ids, names,
                          urns, image hashes, X media keys; never state, platform text,
                          URLs or other key-like fields), which
                          the service no longer tracks, sorted by key. Each is
                          { key, values?: string[], entries?: {string: string},
                            truncated?: boolean } — values for an id/name or a list
                          (e.g. creativeAssetIds), entries for a keyed map (e.g. LinkedIn
                          imageUrns), truncated when a value passed the 1024-character cap.
                          An identifier found in a nested object or list is keyed by its
                          dotted path, e.g. abTestVariant.id, adGroups[0].adIds, Ads[1].AdID
                          (descended to depth 3).
reconcileTruncated?: boolean
                        — True when the result held more identifiers than one job result
                          may carry (256 strings / 32,768 characters), so reconcile is
                          incomplete: top-level identifiers are always kept, and only the
                          most deeply nested or latest entries are cut.
reused?: boolean        — true when this request did NOT create the campaign: an idempotent
                          retry, a stale new_version, or (linkedin-ads, #722) a campaign of the
                          composed name LinkedIn already held in the campaign group, which the
                          create found and kept. Absent when this request created it.
reusedCampaign?: { status?, budgetAmount?, budgetType?, createdAt? }
                        — Only with reused, and always when the platform found the campaign by
                          name (linkedin-ads, #722), empty when LinkedIn reported none of
                          these: what LinkedIn reported about it when it was found. status is LinkedIn's status lower-cased (active, paused, draft,
                          ...); budgetAmount is whole USD with budgetType daily or lifetime
                          (lifetime when the campaign has a total budget), both absent for a
                          budget in another currency; createdAt is RFC 3339. Each is absent when
                          LinkedIn did not report it. Returned again on every later reuse of
                          the campaign, as found then. The campaign keeps its own bid, budget,
                          schedule, targeting and delivery settings, which are set only on a
                          campaign the create makes; the create still associated the requested
                          conversions and added its creatives to it. JSON keys are snake_case
                          on the wire (reused_campaign, budget_amount, ...).
```

Per-platform errors are carried inside each `result` entry rather than in a
separate top-level array; the job's own start/finish times are available from
the job record's timestamps and are not echoed in the poll payload.

**What `PlatformResult.error` says for a failed dispatch (issue #208).** It says WHY,
without ever quoting the platform. `DispatchFailureMessage`
(`internal/service/dispatch_failure.go`) picks the first matching class:

| When | `error` |
|---|---|
| Something may have been created (claim retained) | `<platform> campaign creation could not be confirmed[ (the platform answered HTTP <n>)]; something may have been created — verify on the platform before retrying` |
| Defect in this service | `<platform> campaign creation was stopped before anything was sent by a defect in this service; the connection is not at fault` |
| LF system connection not installed (force-system) | `the LF system <platform> connection is not installed; nothing was sent` |
| No connection | `no <platform> connection is configured for this project; nothing was sent` |
| Credentials fail decryption | `the stored <platform> credentials could not be decrypted; nothing was sent` |
| LF system / own connection unusable | `the LF system <platform> connection is not usable as configured (reason: <token>); …` / `this project's <platform> connection cannot be used as configured (reason: <token>); …` |
| Service-authored pre-flight refusal | the refusal sentence, **verbatim** — e.g. Reddit's missing conversion pixel, LinkedIn's budget minimum. Any caller value it names goes through `domain.CallerValue`, a strict allowlist: shown (quoted, cut to 64 runes) only when every character is in `[A-Za-z0-9._:-]` and it holds no long opaque token; otherwise "(value withheld)". Image MIME types go through `domain.MIMEValue` (only `image/png`, `image/jpeg`, `image/gif`, `image/webp` are shown) |
| Token refresh failed (not because this call was cancelled or timed out — that reads as the fallback) | `<platform> token refresh failed, so nothing was sent; the connection may need re-authorizing` |
| Platform refused a request before anything was created (4xx other than 429) | `<platform> refused the request (HTTP <n>) before anything was created; nothing was created` |
| Platform declined to answer before anything was created (5xx, 429) | `<platform> answered HTTP <n> before anything was created (a retry may succeed); nothing was created` |
| Anything else | `platform campaign creation failed` |

The only text echoed is a `domain.PreflightRefusal`: a sentence this service wrote, raised
before the first upstream request. Everything else is a fixed sentence completed only by the
provider name, a reason token from `unusableConnectionReason`'s fixed vocabulary, or an
HTTP status number. Response bodies, URLs, query strings, tokens and credential-derived
text never appear. The message changes nothing else: the claim, the row status and the
job's aggregate are the same as before. **Google Ads** reaches the shared classes (the
connection, unconfirmed and fallback rows), but its client errors are not yet marked, so
its pre-flight refusals, token refreshes and upstream statuses still read
`platform campaign creation failed` until its owner opts in.

### CampaignCreateResult (future, richer per-platform result)

> Not yet emitted. Today the job result carries the minimal `PlatformResult`
> shape above (`platform`/`ok`/`campaignId`/`error`/`hubspotUrl`/`reconcile`). Once the per-provider
> dispatchers land, each result is expected to grow into the richer shape below
> (counts, creation log, direct UI URL); this section documents that intended
> end-state, not the current payload.

```
platform: CampaignPlatform
type: CampaignType
campaignName: string
campaignId: string
adGroupCount: number
keywordCount: number
adCount: number
campaignUrl: string             — Direct URL to platform UI
steps: string[]                 — Step-by-step creation log
```

### CampaignMonitorResponse (proposed body for the unbuilt `GET .../{provider}/metrics`)

**No such type exists in the code** — this block describes a route that was never implemented and is no longer routed by the chart (see the note under [Monitoring](#monitoring-insights-phase)). It is recorded as a sketch; the shipped equivalent is `BriefMetrics` (`design/brief.go`), whose shape differs.

Two differences matter to anyone who builds this. `accountTotals` is only coherent because it is scoped to ONE provider, and therefore one account in one currency: the service performs no FX conversion, and `BriefMetrics` deliberately carries no cross-channel cost total for exactly that reason. Any widening of this shape across providers would break that rule. And `BriefMetrics` never zero-fills a row it could not read — each row carries its own `status`, so a campaign that served nothing stays distinguishable from one that could not be measured. A total computed over rows without checking their status would silently understate.

```
campaigns: CampaignMetrics[]    — Per-campaign metrics (one row per campaign on this provider account)
accountTotals: AccountTotals    — Summed metrics across this project's campaigns on this provider
actionItems: ActionItem[]       — Pacing alerts and optimization suggestions
pulledAt: string                — ISO timestamp of data fetch
```

### Per-Campaign Metrics (shared across platforms)

```
campaignName: string
campaignId: string
status: string
impressions: number
clicks: number
ctr: number
spend: number
cpc: number
cpm: number
conversions: number
costPerConversion: number
dailyBudget: number
totalBudget: number
pacingPct: number
pacingLabel: string             — underspending | normal | constrained | overspending | unknown
```

> **Note on `pacingLabel`.** This block previously listed `severe` and omitted `unknown`. Neither
> matched what the service emits: LFXV2-3314 moved pacing derivation into `internal/service/rules`
> and pinned the vocabulary in the Goa design, where the enum is
> `underspending | normal | constrained | overspending | unknown`. `severe` was never produced.
> `unknown` is load-bearing rather than a filler value — it is what a row carries when pacing
> could not be derived at all (no budget, no usable flight, a window that does not overlap the
> flight, or a campaign in its first day), and it is what stops that state being rendered as a
> confident `0%`.

---

## SSE Event Types (Brief Generation)

| Event Type | Payload | Description |
|------------|---------|-------------|
| `status` | string | Progress message ("Scraping URL...", "Generating copy...") |
| `event` | object | Extracted event/course details |
| `hubspot_utm` | object | HubSpot UTM token found/created |
| `copy_token` | string | Token-by-token AI output (streaming) |
| `copy_done` | null | Copy generation complete |
| `copy_structured` | object | Parsed, validated ad copy JSON |
| `keywords` | array | Keyword list with match types |
| `linkedin_strategy` | object | LinkedIn targeting recommendation |
| `error` | string | Error message (may appear mid-stream) |
| `done` | null | Stream complete |
| `shutdown` | null | Server shutting down |

---

## Platform-Specific Gotchas

### Google Ads
- Budget is in micros: on **write**, multiply currency → micros (× 1,000,000); on **read**, divide micros → currency (÷ 1,000,000)
- No `campaign.start_date` / `campaign.end_date` in GAQL for API v23+
- Demand Gen campaigns use ad group level geo targeting (not campaign level); Search and
  Performance Max use campaign level
- Performance Max has no ad groups and no ads: its creative is an asset group, created as
  assets, then the asset group with its asset-group links in ONE atomic `googleAds:mutate` —
  Google refuses a non-retail asset group created on its own
- Duplicate campaign names cause creation failure; retry adds timestamp suffix
- The account's tracking template (`{lpurl}?campaignid=…&utm_term={keyword}&utm_campaign={_utmcampaign}&utm_source=google&utm_medium=ppc&utm_id={campaignid}&hsa_…`)
  appends its parameters after the final URL's query, so every `utm_*` the final URL carries
  comes first and is what HubSpot reads. The service cannot change the account template. It
  sets no `utmcampaign` custom parameter (#828), so the template's `utm_campaign` is empty;
  `utm_source` (`google` on both sides) and `utm_medium` (the channel's, then `ppc`) still
  appear twice, the final URL's first. If the parameter is ever set again: its value must be
  URL-encoded (a raw space or `|` is refused with `ILLEGAL_CHARS`) and at most 250 characters
  (251 is `TOO_LONG`), and the key is `utmcampaign`, not `_utmcampaign`. Checked with
  validateOnly on 2026-11-03.
- RSA ads pin top 3 headlines for consistency

### LinkedIn Ads
- Images must be owned by org URN, not ad account
- `feedDistribution: NONE` required for dark posts (prevents company page visibility)
- Campaign groups must be ACTIVE status
- Budget as decimal string, not micros
- Timestamps in milliseconds
- Skills + Groups in one `or` block (separate AND blocks = too narrow); with `linkedInConfig.targeting` (#552) the caller chooses the clauses
- `callToAction` field not accepted; "Learn More" is automatic for article ads
- Idempotency: search by name across all statuses before creating
- Exclude employers: LF (`urn:li:company:33275771`) + CNCF (`urn:li:company:12893459`)
- Account grants (#581): the LF system LinkedIn connection may address operator-installed grants
  (`bootstrap-system-account -linkedin-grant account:org[:label]`) besides its own account. Pause,
  budget, bid, settings and metrics reach a campaign recorded in a granted account through the
  system credential, under the grant's org.
- Account monitor (#581): `GET .../connection-linkedin-ads/account-monitor` is project-scoped like
  Google Ads, Meta, Reddit and X (the `{provider}` row above predates this and still lists LinkedIn as
  account-scoped): only campaigns this service recorded for the project are returned. `account_id`
  is optional; omitted, it is the account the project's campaigns were created under. A live
  recorded campaign created under a different account is `409`
  (`AccountMonitorScopeConflictError`). A campaign that records no account (created before
  accounts were recorded) is shown on the project's own connection, as that connection's account,
  and omitted (logged) on the system credential; omitting `account_id` when no live campaign
  records one is still `409`. The system credential reads only its own account or a
  grant; any other account, for a project with no usable connection of its own, is `404`.
  Audience insights resolve the same way.
- Accounts list (#581): while `LINKEDIN_ADS_ACCOUNT_SELECTION_ENABLED` is `true`, a project
  resolving to the LF system connection gets `GET .../connection-linkedin-ads/accounts` answered
  with that connection's own account followed by its grants (each labelled with the org it pins),
  with no LinkedIn call, instead of every account the token reaches.

### Meta Ads
- ISO geo codes for targeting
- Objective-to-parameter mapping varies by campaign type

### Reddit Ads
- Token refresh with expiry buffer (tokens expire; must refresh before expiry)
- Subreddit targeting uses subreddit **names** (the `r/` prefix stripped), not `t5_` IDs — the Ads API `communities` field rejects `t5_` values as "invalid communities" (matches the reference TS implementation, which sends the stripped names directly); if any supplied name is invalid the ad-group create falls back to keyword/geo-only targeting with a warning rather than orphaning the PAUSED campaign
- Account must be whitelisted in runtime config
- **Metrics reads are NOT YET EXERCISED LIVE (LFXV2-3282) and therefore DEFAULT-OFF**: the `ReadMetrics` adapter is wired but gated on `REDDIT_METRICS_ENABLED=true` (any other value, including unset, fails closed). With the gate closed, `GET .../campaigns/{id}/metrics` answers 400 for a Reddit campaign. The `POST /ad_accounts/{account_id}/reports` request and response shapes come from Reddit's **official public OpenAPI document** (`https://ads-api.reddit.com/api/v3/openapi.json`), superseding the earlier LFXV2-2995 finding that no public documentation existed. What remains unconfirmed is behaviour the schema cannot express — whether a campaign with no activity is omitted or returned as an explicit zero row, and whether the account's attribution window shifts the numbers — plus the fact that `spend` is microcurrency in the **ad account's own billing currency**, which this client does not read. See the [internal/platform/reddit knowledge doc](knowledge/code/internal-platform-reddit.md).
- **Keywords are ad-group TARGETING, replaced as a whole on write (LFXV2-2665)**: there is no per-keyword id or status — `keywords` is a string array inside the ad group's `targeting` object, and a PATCH replaces the whole object, so `remove-keyword-targeting` writes back every dimension it read. Gated by `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED` until that round trip is exercised live.

### X/Twitter Ads
- OAuth 1.0a with HMAC-SHA1 signing (not OAuth 2.0)
- 1 request/second write rate limit
- Exponential backoff retry on 429 responses **for reads only**. Retry eligibility is an explicit per-endpoint `idempotent` flag, never inferred from the HTTP method, and every one of the client's four creates (campaigns, line_items, promoted_tweets, tweet) passes `false` — they take the retry-exhausted exit on their FIRST 429. X answers a 429 at OR AFTER committing the write it throttled, so a create's repeat is not free: the find-or-create lookups run above the retry loop, `DUPLICATE_PROMOTABLE_ENTITY` does not name the line item holding the tweet, and tweet authoring has no idempotency key at all, so a retry publishes a SECOND tweet. A create's 429 therefore surfaces as an ambiguous outcome for an operator to verify, not as an automatic re-issue.
- Only "lf-events" account currently supported
- **Keywords are line-item targeting criteria, and this service creates none (LFXV2-2665)**: each keyword is its own `targeting_criteria` entity (`BROAD_`/`PHRASE_`/`EXACT_`/`UNORDERED_KEYWORD`, `operator_type` `EQ`, or `NE` for a negative). `CreateCampaign` never calls `targeting_criteria`, so keyword targeting exists only where an operator added it in X Ads Manager; `remove-keyword-targeting` deletes criteria one at a time, `add-negative-keywords` creates `NE` keyword criteria one at a time, and `add-keyword-targeting` (#564 gap 12, behind `TWITTER_KEYWORD_ADD_ENABLED`) creates `BROAD_KEYWORD` / `EQ` criteria one at a time. (Since #574 a create can also set `twitterConfig.keywords`, behind `TWITTER_CREATE_TARGETING_ENABLED`.)

### HubSpot
- UTM lookup uses a loose name match over HubSpot's default searchable properties, returned in HubSpot's own order (unspecified) — there is no relevance ranking, so the first row is not the best match
- 15-second HTTP timeout per call
- If unavailable, falls back to campaign slug for UTM
