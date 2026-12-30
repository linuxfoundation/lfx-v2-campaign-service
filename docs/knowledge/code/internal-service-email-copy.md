---
type: "Code Concept"
title: "Email Copy Generation (internal/service/email_copy.go)"
description: "AI-generated email copy (subject, preheader, and ordered content sections) for campaign briefs using the LiteLLM proxy client. Implements scrape-not-invent, defensive parsing, code-enforced length limits, and graceful degradation when the model is unconfigured."
resource: "internal/service"
---

# Email Copy Generation (`internal/service/email_copy.go`)

## Overview

Email copy generation uses the LiteLLM client in `internal/platform/llm` to generate AI-written email subject lines, preheaders, bodies, and CTAs for campaign briefs. It is an **enrichment, not a core feature**: when the AI model is not configured, `GenerateEmailCopy` returns 503 ServiceUnavailable, leaving other brief routes unaffected.

## Design Principles

The implementation follows six principles from the reference lfx-one implementation:

1. **Scrape, don't recall.** Every factual claim originates from the brief's `EventDetails` (event name, location, date, etc.), never the model's training data. The system prompt explicitly forbids invention: `"use ONLY the event details provided below; never invent dates, names, or locations"`.

2. **Compose prompts, don't branch — with one named exception.** Prompts are built by concatenating fixed blocks (role instruction, constraints, event-details block, stage brief) rather than if/else-ing variants. The exception is an ABSENT stage, which returns a frozen copy of the pre-stage prompt: LFXV2-1940 requires those callers to keep receiving byte-identical prompts, and the stage-aware text is not a superset of the old one. Naming the exception here is the point — an invariant with a silent hole in it is worse than one with a stated boundary.

3. **Prompt limits are advisory; code limits are real.** The system prompt tells the model "subject under 60 characters", but `GenerateEmailCopy` also enforces the limits in code: `truncateString()` cuts subject at 200, preheader at 150 and CTA at 50 runes, while an over-long body is rejected rather than cut (see `truncateString` below for why the body is the exception).

4. **Parse defensively, fail-closed.** The model's response must be JSON, optionally wrapped in ```json fences. The parser strips fences and calls `json.Unmarshal` directly; any leading or trailing prose outside the fences will cause JSON parsing to fail, triggering a 503 response. This is intentional: email copy is the primary output of this endpoint, so a malformed response is a generation failure, not a fallback case.

5. **One concern per AI call.** Email copy has one shape (subject/preheader/body/CTA), so a single call suffices. No need to split further.

6. **Soft-fail non-essential, hard-fail essential.** Copy generation IS the essential output of this endpoint — an LLM failure here returns 503 ServiceUnavailable, not a silent degradation.

## Key Types and Functions

### `emailCopyEventDetails`
Decode target for the brief's opaque `EventDetails` blob. Contains `eventName`, `location`, `startDate`, `endDate`, `dates` and `registrationUrl`. Only `eventName` is required (validated in `decodeEmailCopyEventDetails`).

`dates` is the COMBINED free-text form the scraper produces ("19-20 November 2026"), and it is what briefs written by the UI actually carry: `startDate`/`endDate` are paid-platform config fields and are empty on an email brief. Reading only the structured pair yielded "Date TBD" for every email while the real dates sat in the brief beside them.

### `decodeEmailCopyEventDetails(blob)`
Decodes the brief's `EventDetails` and validates that at least an event name is present. Unlike `audience_build.go` (which skips mismatched shapes), returns an error for missing or invalid event details, causing `GenerateEmailCopy` to return 400 BadRequest.

### `composeEmailCopyPrompt(vars)`
Returns (systemPrompt, userPrompt) built from fixed blocks. The system prompt contains role instruction, constraints, and the scrape-not-recall mandate. The user prompt carries the specific event details (name, location, dates, and the registration URL when the brief has one). Prompt composition is deterministic and auditable.

### `resolveEventDates(details)`
Picks the best date string the brief actually carries. The structured `startDate`/`endDate` pair wins when present — a caller that set it meant it. The combined `dates` string is the fallback rather than the primary because it is free text from a scrape. Returns "Date TBD" when neither exists: the prompt instructs the model never to invent dates, so a wrong string is worse than an absent one.

### `resolveRegistrationURL(briefURL, details)`
Picks the destination the generated call-to-action links to. The brief's TOP-LEVEL `url` column is the primary, matching `decodeBriefFields` in `internal/dispatch` rather than inventing a second convention: that is where the UI and the scraper put the event's registration page, and every paid platform already treats it as the landing page. A nested `registrationUrl` inside `event_details` is the fallback for briefs carrying only that.

The value is **validated, not merely trimmed** — it must parse as an absolute `http`/`https` URL with a host, or it resolves to `""`. It is interpolated into a prompt whose output goes straight into an `href`, so a relative path, a bare hostname or a `javascript:` scheme would be pasted into a marketing email verbatim.

### The generated CTA has to point somewhere, and the prompt is where that is decided

Nothing used to supply a destination, so the model filled the gap: staged drafts carried `<a href='#'>Register Now</a>` — a dead link on the campaign's **primary** call to action, which the dispatcher's UTM tagger then skipped as well (correctly; `#` is not a destination), so the one click the email asks for carried no attribution either. Verified on a live staged draft.

The fix is in two halves, and each is useless alone. The user prompt carries a `Registration URL:` line, and the system prompt's constraint list states the rule: every `href` in the body must be that URL copied exactly, and if no Registration URL is given the call to action is written as plain text with no `<a>` tag — never `href="#"`, never an invented address. Supplying the URL without the rule leaves the model free to keep writing a placeholder beside a URL it was handed; stating the rule without the URL asks it to copy something absent.

When the brief has no usable URL the line is **omitted entirely**, not printed empty. The rule reads "if no Registration URL is given", so the two shapes are not equivalent to the model: `Registration URL:` followed by nothing is a supplied-but-blank value, and filling a blank with something plausible is exactly the behaviour that produced `href='#'`.

This reaches the **stage-aware** prompt only. The frozen legacy prompt cannot carry it without breaking LFXV2-1940's byte-identity criterion, so a caller that sends no stage still receives copy written without a destination. The UI always sends a stage.

### `formatEventDates(startDate, endDate)`
Formats the structured pair into a human-readable string. Both present and equal returns the single date; both present and different joins them with " - "; one present returns it; neither returns "Date TBD".

### `parseEmailCopyResponse(raw)`
Parses the model's JSON response, stripping code fences (e.g., ```json). Returns `(*briefs.EmailCopy, error)`. If JSON parsing fails, returns an error; this is fail-closed because email copy is the primary output of this endpoint (no fallback to raw text).

### `truncateString(s, maxLen)`
Enforces length limits in code, stripping trailing whitespace. Applied after parsing to **three** of the four copy fields — subject (200), preheader (150) and CTA (50). **Not** to `body`, deliberately: truncating HTML at an arbitrary rune boundary cuts inside tags, attributes or entities and drops closing tags, so an oversized body is *rejected* instead, at the 8000-rune bound that mirrors `MaxLength(8000)` on the design's `body` attribute. Do not "restore consistency" by truncating it.

That asymmetry is why `GenerateEmailCopy`'s required-field check trims before comparing. `truncateString` is what strips trailing whitespace, so a whitespace-only subject, preheader or CTA already arrived empty; a whitespace-only **body** did not, and used to pass the check and return 200 with a blank email.

### The prompt bound is checked twice, in runes, against TWO different limits

`maxPromptSize` is 2400 **runes** and bounds the four caller-supplied fields BEFORE
`composeEmailCopyPrompt`; `maxComposedPromptSize` is 20400 and bounds the composed prompt after.
They are separate constants because they measure different things — the caller's input versus that
input plus the stage template and the reference-email style block (`maxReferenceBlockRunes`, see
below) — and getting the second number wrong fails in TWO opposite directions, both of which this
file has actually shipped:

- **Too low rejects valid input.** At 6500 the Post-Event stage (now floors at 17352 runes COMPOSED
  once the reference-email style block, the event-facts block, the community-story variant block
  AND the alumni segment block are included, at zero caller input) left only **-10852** runes for
  caller fields (6500 - 17352), so essentially any input was refused — event details that
  passed the pre-check were then refused by the composed one, two bounds contradicting each other,
  with the caller told their input was too large immediately after the first accepted it.
- **Too high never fires.** 8000 was set against a believed ceiling of 7700 and the real ceiling
  was 8041, so it fired only for the very largest Post-Event input.
  `TestGenerateEmailCopy_ComposedBoundIsReachable` exists to catch this, and it passed for a reason
  nobody had checked.

**The two are not satisfiable together — by construction, not by choice of numbers.** "Never refuse
what the pre-check accepted" needs the composed bound at or above the worst valid composition;
"reachable by caller input" needs it below. Three revisions tried to find a pair that did both.
None can.

The first property wins, because a caller must never be told their input is too large by the second
of two checks after the first accepted it. The composed bound is then sized for the case that
remains: **a stage template growing past the budget in a future edit**. That is a real failure mode
— the templates are large (Post-Event composes to a 17352-rune floor from a 3637-rune ContentPrompt plus the reference-email style block plus the event-facts block plus, when requested, the community-story variant block plus, when requested, a segment block) and hand-edited.

With the input bound at 2400 the worst valid composition is 19752 (Post-Event + community-story +
the alumni segment floors at 17352), so 20400 clears it with 648 runes of headroom. Post-Event WITHHOLDS the registration URL — its call to
action is "Share Feedback", not a registration ask — so the 19-rune URL line is not part of its
composition; it still leads on ContentPrompt length, so which stage is worst did not change. `TestGenerateEmailCopy_ComposedBoundIsReachable` drives it that
way, by injecting an oversized stage into `emailstage.Templates` rather than a long event name.

That test was a **false green** for one revision: once the input bound moved to 2400, its 2500-rune
event name hit the PRE-check instead, and both guards returned the same `BadRequestError` message,
so nothing could tell them apart — neutralising the composed guard entirely broke no test. The two
messages now differ, and the test asserts the composed one specifically.

Neither check is redundant. The pre-check is what makes the bound real: `event_details` is declared `Any` in
`design/brief.go` and `url` carries no `MaxLength`, so none of these fields carries a length
constraint, and a post-hoc check formats a 50MB stored event name into a new string before
measuring it — the allocation the guard exists to prevent, performed by the guard's own input. The
counted fields alone cannot exceed the total, so the pre-check is a sound necessary condition; it
is not sufficient, because the fixed template counts too, which is what the second check is for.

### The link rule is scoped to registration stages

The shared system prompt tells the model that every `href` in the body must be the brief's
Registration URL. That is right while the stage's call to action asks the reader to register, and
wrong for the three stages whose RUNNING button asks for something else: CFP Launch renders
"Submit Your Proposal", Post-Event renders "Share Feedback" (the fallback branch — nothing supplies
`[RECORDINGS_URL]`), and Final Countdown renders "See You There", a farewell to people who have
already registered.

The brief carries one `url` column and no CFP-form or survey field, so there is no correct
destination to substitute. `emailstage.Stage.LinksToRegistration` therefore WITHHOLDS the URL for
those stages, which reuses the path the prompt already defines for a brief with no url at all: a
plain-text call to action. A reader gets a button that is not a link, rather than a proposal button
pointing at a registration form or a feedback button pointing at registration for an event that has
already happened.

Two tests keep the declaration honest: **TestStageLinkPolicyMatchesCTA** fails if a stage's policy
disagrees with the button it actually renders (checking the FALLBACK when the declared CTA is gated
on a placeholder nothing supplies), and **TestStageLinkPolicyCoversEveryStage** fails when a new
stage inherits the `false` zero value without a deliberate decision.

**Which fields are counted depends on the prompt path**, and that is deliberate rather than an
oversight. `eventName`, `location` and `dates` always count. `registrationURL` counts only when a
stage is present, because `composeEmailCopyPrompt` returns the FROZEN legacy prompt for a blank
stage and that prompt formats the other three alone (LFXV2-1940 requires it byte-identical to the
pre-stage output). Counting the URL there would let a no-stage caller be refused with a 400 for a
value that never reaches their prompt and cannot change their result — a behaviour change on the
one path documented as unchanged. **TestGenerateEmailCopy_URLCountsOnlyForTheStageAwarePrompt**
pins both halves.

The URL is additionally gated on RAW SIZE inside `httpURL`, before `url.Parse` touches it.
Normalising an unbounded value allocates roughly twice its length (Parse, ParseQuery, Encode,
String — about 21MB for a 10MB input), which would perform the very allocation the pre-check
exists to prevent, using the pre-check's own input. A URL that alone exceeds the whole
caller-field allowance can never be part of a valid request, so refusing it costs no legitimate
caller anything; and refusing rather than truncating keeps the fallback honest — an oversized
primary yields `""` and `resolveRegistrationURL` moves on to the nested candidate.

Runes, not bytes, because the limit is stated to the caller and logged as a character count and
every other bound in this file counts runes. `len()` gave an event named in Japanese a third of
the advertised budget and an event named in English all of it — a limit that means something
different depending on the alphabet. Measured, not estimated, and re-measured whenever the
shared prompt or any template changes: Post-Event is the largest stage at a 17352-rune COMPOSED floor with the community-story variant AND the alumni segment requested (its ContentPrompt alone is 3637, plus the reference-email style block, plus the event-facts block, plus the variant block, plus the segment block),
and with the maximum 2400 runes of caller input it composes to 19752 against the 20400 bound,
leaving 648 runes of headroom.

Every figure in this section has been wrong at least once from a measurement taken before a
template grew — eight times, most recently when the richer-content work added the event-facts
block (+3600, the dominant term and producer-bounded like the reference block), the community-story
variant (+305 over urgency-fomo, since only one variant is ever appended — a second variant moves
WHICH one is worst, not the sum), and 1758 net runes of shared stage-aware rules including
`bodyStyleRule` (624). Before that (LFX-Campaigns-Email-QA-Report B1) a
section-boundary rule was added to the shared stage-aware system prompt and the urgency-fomo
variant block, telling the model never to run a closed list straight into the next heading with no
tag or whitespace between them. That grew the worst composition by 299 runes, leaving 212 runes of
headroom. A prose
instruction to re-measure did not survive contact, so
`TestComposedBoundClearsEveryStageFloor` now COMPUTES every stage floor from the real constants and
fails if `worst + maxPromptSize` exceeds `maxComposedPromptSize`. Derive these numbers from that
test rather than carrying them forward.

### The stage selects the template, and an unrecognised one does not fail

`emailstage.Resolve` maps the requested stage onto one of six templates and falls back to
Registration Push for anything it does not recognise. That fallback is the CONTRACT (LFXV2-1940),
not an implementation convenience: a caller is never blocked from generating copy by a stage it
cannot spell.

An ABSENT or blank stage never reaches `Resolve`. LFXV2-1940 also requires that a caller sending
no stage produce a BYTE-IDENTICAL prompt to the pre-stage one, and the stage-aware system prompt
is not a superset of that text -- it adds placeholder/OMIT rules that only mean anything beside a
stage brief. So `composeEmailCopyPrompt` returns the frozen `legacySystemPrompt` for that case
instead. `Resolve` still treats the empty string as Registration Push for any other caller.

The `stage` attribute is therefore free text with no `Enum`. An enum was tried and removed: Goa
validates it in the generated decoder, so an unrecognised value became a 400 before `Resolve`
could run, which is the opposite of the specified behaviour.

The cost is real and worth naming — a TYPO produces Registration Push copy under a 200, so a
caller asking for "Fnal Countdown" gets the wrong kind of email and is told it succeeded. The
response does not report which stage was actually used, so a caller that needs to know must
compare what it sent against `emailstage.Names()`.

It is a QUERY parameter, not a body field. As a body attribute it made the whole request body
mandatory — Goa emits `requestBody.required: true` and the decoder answers `MissingPayloadError`
on EOF — so every existing body-less POST began failing with a 400.

### `(s *BriefService) GenerateEmailCopy(ctx, payload)`
Main handler. Loads the brief, decodes its event details, builds the prompt, calls the LLM client, parses and validates the response, and returns the `EmailCopy` result. Does NOT persist anything to the brief; it is a pure generation call.

### `EmailReferenceSource` (`internal/service/email_reference.go`)
A best-effort, read-only lookup of a project's own past sent HubSpot marketing emails, used to build the `referenceBlock` style/tone guidance injected into the stage-aware prompt (see the sizing section above). `BuildReferenceBlock(ctx, projectID)` resolves a HubSpot client from the project's **own** connection, and **refuses to run on the LF-shared one**. The system fallback exists (`resolveClient` reports it), but the block is skipped when it fires: the search uses an empty needle, which matches every email the portal returns, and `projectID` only chose the connection — it never filters the results. On the shared portal that would seed one project's generated copy with another project's past sends (attendee counts, sponsor names, pricing, unpublished agenda detail), a cross-tenant flow with no consent surface. It differs from `internal/dispatch`'s fallback, which is legitimate because that path only ever *writes* the requesting project's own content to the shared portal. Re-enabling this needs a per-project ownership signal on the emails to filter by; there is none today. With its own connection, it searches for the project's marketing emails, filters to `PUBLISHED` ones (`publishedEmails`), fetches each candidate's draft content (`hubspot.GetEmailHTMLWidgets`), and extracts plain text from its **placed** rich-text blocks only (`plainTextFromBlocks`) — an email whose template places nothing (a classic, non-drag-and-drop template) contributes no excerpt and is dropped, rather than risking an arbitrarily-ordered block (e.g. the footer) standing in for the top of the email.

`BuildReferenceBlockFromIDs(ctx, projectID, brand, ids)` is the variant for a brief whose `event_details.referenceEmailIds` names the emails to use (the newsletter surface's chosen previous issues): it reads at most three of them by id, in order, makes the FIRST the primary template whatever its length. It refuses the shared LF connection exactly as `BuildReferenceBlock` does: the brand and the ids are both caller-written, so on the shared portal they prove nothing about ownership. On the project's own connection each email must pass the chosen-reference gate (a `NewEmailReferenceSource` argument, wired to `dispatch.IsSentBrandIssue`) for the brief's `newsletterBrand` before its body is read: only a sent issue of that brand reaches the prompt, and a source with no gate or a brief with no brand reads nothing. `GenerateEmailCopy` calls it only for a newsletter brief.

The richest candidate (most extracted text) becomes the primary structural template; the rest become a short style/tone corpus. Both are excerpted (`referencePrimaryExcerptRunes`, `referenceStyleCorpusRunes`) and the whole block is hard-truncated to `maxReferenceBlockRunes` before it ever reaches `composeEmailCopyPrompt`.

Every failure — no connection of its own, an inactive connection, missing or malformed credentials, a HubSpot API error, zero published emails, a template with nothing placed — is logged at most and yields `""`, never an error: this enriches copy generation, it does not gate it. `EmailReferenceSource` deliberately duplicates `internal/dispatch`'s `hubspotCreds{PrivateAppToken}` shape (see that type's doc comment) rather than importing `internal/dispatch`, which would create a Go import cycle (`internal/dispatch` has in-package test files that import `internal/service`), and deliberately skips `internal/dispatch`'s full `credsSource` account-provenance-matching machinery as overkill for a read-only, best-effort enrichment.

Wired into `BriefService` via the same late-bind setter pattern as `SetLLMClient` (`SetEmailReferenceSource`/`snapshotEmailReferenceSource`/`EmailReferenceSourceIsSet`), and into both container startup paths through the shared `bindBriefLiveBackends` helper (`internal/container/container.go`), so neither a fast-start nor a cold-start-retry pod can bind the brief repos while forgetting the reference source.

Tests live in `internal/service/email_reference_test.go`: `TestBuildReferenceBlock_HappyPath` (richest candidate wins as primary, others become the corpus, drafts excluded), `TestBuildReferenceBlock_RefusesThePortalWideSearchOnTheSharedConnection`, `TestBuildReferenceBlock_NoConnectionAnywhereReturnsEmpty`, `TestBuildReferenceBlock_InactiveConnectionReturnsEmpty`, `TestBuildReferenceBlock_NoCredentialsReturnsEmpty`, `TestBuildReferenceBlock_DecryptFailureReturnsEmpty`, `TestBuildReferenceBlock_EmptyTokenReturnsEmpty`, `TestBuildReferenceBlock_SearchFailureReturnsEmpty`, `TestBuildReferenceBlock_NoPublishedEmailsReturnsEmpty`, `TestBuildReferenceBlock_UnplacedOnlyEmailIsSkipped`, `TestPublishedEmails_FiltersDraftsCaseInsensitively`, `TestPlainTextFromBlocks_OnlyPlacedNonEmptyBlocksInOrder`, `TestTruncateRunes`.

## Configuration and Injection

The LLM client is optional: it is injected via `SetLLMClient()` in the container (`internal/container/container.go`). When not configured (AI_PROXY_URL or AI_API_KEY missing), the client is nil and `GenerateEmailCopy` returns 503.

- **`newLLMClient()` in container**: Builds the client from config. Returns nil if the proxy URL or API key is missing (no error, no crash).
- **`(c *Container).newBriefService()`**: Calls `s.SetLLMClient()` to inject it into every BriefService instance.

## Error Handling

- **400 BadRequest**: Event details missing or invalid (no event name).
- **503 ServiceUnavailable**:
  - LLM client is nil (model not configured).
  - LLM platform error (timeout, 5xx, etc.).
  - Model response is unparseable JSON.
  - Model response is missing required fields.
- **Other brief errors**: Propagated unchanged (e.g., brief not found → 404).

## Testing

The test suite lives in `internal/service/email_copy_test.go`. The inventory below names every
test rather than counting them: a count goes stale on the next commit and, unlike a missing name,
nothing greps for it.

- **TestDecodeEmailCopyEventDetails**: Validates the opportunistic event-details decoder handles valid, partial, empty, invalid, and missing-name inputs.
- **TestParseEmailCopyResponse**: Validates JSON parsing with fence stripping and truncation of plain-text fields (subject, preheader, CTA).
- **TestFormatEventDates**: Validates date range formatting.
- **TestTruncateString**: Validates truncation and trailing-whitespace stripping.
- **TestComposeEmailCopyPrompt**: Validates prompt composition includes constraints and event details.
- **TestGenerateEmailCopy_NoLLMClient**: Validates 503 response when llmClient is nil.
- **TestGenerateEmailCopy_BriefNotFound**: Validates 404 when brief does not exist.
- **TestGenerateEmailCopy_InvalidEventDetails**: Validates 400 when event details lack a required name.
- **TestGenerateEmailCopy_LLMError**: Validates 503 when the LLM platform returns an error.
- **TestComposeEmailCopyPrompt_WithholdsURLForNonRegistrationStages**: Pins that the registration URL reaches only the stages whose call to action is a registration ask, and that the "Registration URL:" label is never emitted with nothing after it.
- **TestGenerateEmailCopy_URLCountsOnlyForTheStageAwarePrompt**: Pins which fields the caller-input bound covers on each prompt path — the registration URL counts only when a stage is present, because the frozen legacy prompt never formats it.
- **TestGenerateEmailCopy_HappyPath**: Validates the full flow with valid brief and LLM response.
- **TestGenerateEmailCopy_RejectsIncompleteCopy**: Validates 503 when any required field (subject/preheader/body/CTA) is blank.
- **TestGenerateEmailCopy_RejectsOverlongBody**: Validates 503 when body HTML exceeds 8000 chars (not truncated, as truncation corrupts markup).
- **TestGenerateEmailCopy_RejectsOversizedPrompt**: Validates 400 when the caller's EVENT DETAILS exceed 2400 runes (prevents unbounded input-token cost). This is the input pre-check, not the composed bound — it drives a ~4000-rune name, which never reaches composition.
- **TestGenerateEmailCopy_PromptLimitCountsRunesNotBytes**: Pins the UNIT of that limit. A 998-rune / 2994-byte Japanese event name is inside the documented allowance and must reach the model; counting bytes rejected it, giving a caller who names their event in Japanese a third of the budget an English name gets.
- **TestGenerateEmailCopy_RejectsOversizedInputBeforeComposing**: Pins WHERE the limit is enforced, by asserting the warn line — `input_size` for the pre-composition check, `prompt_size` for the post-composition one. The two outcomes are now distinguishable from outside as well (400 vs 503, different messages), but the log assertion is the sharper one and stays.
- **TestGenerateEmailCopy_ComposedBoundIsReachable**: Validates 503 when a STAGE TEMPLATE overflows the composed bound, by injecting an oversized stage into `emailstage.Templates`. It cannot be driven by caller input — see the two-bound section above — and it asserts the 503 specifically, so a pre-check 400 cannot masquerade as coverage.
- **TestGenerateEmailCopy_AcceptsSizeablePrompt**: Validates the full path for normally-sized event details (within prompt limit).
- **TestDecodeEmailCopyEventDetails_FailsWithoutName**: Mutation test validating scrape principle (no name → no generation).
- **TestFormatEventDates_RangeFormat**: Mutation test for date range format.
- **TestTruncateString_EnforcesLimit**: Mutation test for truncation limits.
- **TestParseEmailCopyResponse_EnforcesMaxLengths**: Mutation test for plain-text field truncation limits.
- **TestParseEmailCopyResponse_RefusesLegacyShapeWhenSectionsWereRequested**: The legacy `body`/`cta` repackaging is gated on `allowLegacyShape`, true only on the frozen `legacySystemPrompt` path. Applying it unconditionally was a fail-open: a stage-aware request whose model output regressed to the flat shape was silently converted and returned as a success, so a prompt or model regression looked like ordinary operation.
- **TestParseEmailCopyResponse_EmptyResponseIsNotReportedAsAShapeMismatch**: Keeps that gate from swallowing the pre-existing case — a response with neither sections nor body still reaches the required-field rejection rather than being blamed on the shape.
- **TestResolveEventDates**: Pins the fallback order — the structured `startDate`/`endDate` pair wins, the scraper's combined `dates` string is the fallback, and "Date TBD" is the answer when neither exists.
- **TestGenerateEmailCopy_StageReachesThePrompt**: Pins that the caller's `stage` actually reaches the composed prompt, rather than being accepted and dropped.
- **TestGenerateEmailCopy_SegmentReachesThePrompt**: Same seam as the stage test above, for `segment` — pins that `GenerateEmailCopy` actually threads `p.Segment` into `vars.segment` (`email_copy.go:885`) rather than a composer-level test that can only prove the switch works once a segment value already arrives.
- **TestGenerateEmailCopy_NilStageIsNotAnError**: A caller that names no stage gets generated copy, not a 400 — the stage is optional by contract.
- **TestCTAFallbacksSurviveTheOmitRule**: Pins that no CTA fallback shares a line with an unsupplied placeholder, since the OMIT rule outranks the stage brief and would delete the fallback along with the condition — the third route found to an empty CTA and its 503.
- **TestConceptDocSizingArithmetic**: Derives the input bound, composed bound, worst composition and headroom from the real constants and fails when the sizing section states a figure they contradict. Five separate numbers in that one section had gone stale, each caught by a reviewer rather than the repo.
- **TestConceptDocNamesEveryTest**: Makes this inventory's own "names every test" claim checkable, by failing when a test in `email_copy_test.go` has no entry here. The claim went stale within one round and a reviewer caught it, not the repo.
- **TestComposedBoundClearsEveryStageFloor**: Computes every stage's composed floor from the real constants and fails with the exact arithmetic when `worst floor + maxPromptSize` exceeds `maxComposedPromptSize` — the seam that stops a template edit silently making valid caller input a 503. It has already caught two regressions introduced by fixes.
- **TestComposeEmailCopyPrompt_OmitOutranksRequired**: Pins that the OMIT rule is stated as outranking a stage brief's own REQUIRED marker, naming the conflict concretely rather than as boilerplate. Sends an explicit stage, since a caller sending none gets the frozen pre-stage prompt with no brief to outrank.
- **TestAbsentStageProducesLegacyPrompt**: That same caller gets the pre-stage prompt byte for byte, pinned against goldens extracted from `012fa822^`; an explicit stage must NOT produce it, so the branch cannot swallow stage selection.
- **TestResolveRegistrationURL**: Pins the CTA destination's precedence (the brief's top-level `url`, then a nested `registrationUrl`) and its validation — a relative path, a bare hostname, a schemeless or hostless value, `javascript:`, `mailto:` and the `#` placeholder itself all resolve to absent, because this value lands in an `href`.
- **TestComposeEmailCopyPrompt_CarriesTheRegistrationURLAndItsRule**: Both halves of the fix, which fail independently: the user prompt carries the destination, and the system prompt states that every `href` must be it and names `href="#"` as forbidden.
- **TestComposeEmailCopyPrompt_AbsentRegistrationURLPrintsNoLine**: With no usable URL the prompt offers no slot at all — a blank one reads as supplied-but-empty, which is the shape that produced the placeholder — while the rule telling the model to write plain text still ships.
- **TestAbsentStageIgnoresTheRegistrationURL**: A brief WITH a url still composes the frozen pre-stage prompt byte for byte. LFXV2-1940 does not bend for an improvement, and this is the case most plausibly "fixed" by mistake.
- **TestGenerateEmailCopy_BriefURLBecomesTheCTADestination**: End-to-end wiring. The composer tests take the URL as an argument, so a `registrationURL` never populated in `GenerateEmailCopy` would leave all of them green while the endpoint kept generating dead buttons — and the url lives on the brief's own column, outside the blob every other prompt field is decoded from.
- **TestComposeEmailCopyPrompt_SegmentAppendsItsBlock**: Each of the four recognised `segment` values appends its own, and only its own, block — no other segment's marker leaks in alongside it.
- **TestComposeEmailCopyPrompt_UnrecognisedSegmentIsNoOp**: An unrecognised `segment` value produces the exact same system prompt as no segment at all, same leniency as an unrecognised `stage` or `variant`.
- **TestAbsentStageIgnoresTheSegment**: A brief WITH a `segment` still composes the frozen pre-stage prompt byte for byte, same LFXV2-1940 restriction as `registrationURL` and `variant`.
- **TestComposeEmailCopyPrompt_VariantAndSegmentComposeAdditively**: `variant` restyles the whole draft, `segment` narrows which blocks are relevant to an audience; both blocks appear together rather than one replacing the other.
- **TestComposeEmailCopyPrompt_AlternateAngleAppendsItsBlockOnANewsletter**: the third variant, `alternate-angle`, is the only one a newsletter uses — its variant B for a subject-line A/B test, which asks the second draft to lead with a different supplied item, because a second plain draft from the same notes landed on subject A again. The block appears on the newsletter stage, the other two variants' markers do not, and the user prompt is byte-identical to the plain draft's. It is shorter than community-story, so the worst composition above is unchanged.
- **TestComposeEmailCopyPrompt_WarnsAgainstListRunningIntoNextSection**: Both halves of the list-boundary rule, which fail independently: the shared system prompt states the one-idea-per-`rich_text`-section rule and forbids a closed `</ul>` running straight into the next heading, and the urgency-fomo block restates it naming the two adjacent list-heavy sections whose run-on the QA report reproduced.
- **TestEventFactsBlockHonoursItsBound**: MEASURES the worst-case event-facts block against `maxEventFactsBlockRunes` instead of asserting a number, and fails if the block-level backstop ever starts cutting — which would silently truncate the description mid-sentence, since it is written last. Checks every label is present, so a field that stopped being measured cannot make the sum look safe.
- **TestEventFactsBlockKeepsTheSourceDocument**: a survey brief's source document at its own bound beside a description, other facts and four maximum-length URLs sums past `maxEventFactsBlockRunes`; the document is rendered FIRST and a later line that does not fit is left out WHOLE, so the document is never cut and no URL line is cut mid-string (the prompt tells the model to copy URLs exactly).
- **TestComposeEmailCopyPrompt_SurveyStagesCarryThePromotedURL**: every survey stage declares `LinksToRegistration`, because a survey brief's url IS the promoted survey or report and each survey CTA points at "the supplied URL"; withholding it left the primary button without a destination.
- **TestEventFactsBlock_AScrapedFactCannotForgeAPromptLine**: Every free-text fact is scraped from a third-party event page, and `eventFactsBlock` writes each as `Label: value` joined with newlines — so a value carrying its own newline forged a line the page's author chose, and the system prompt tells the model to copy a `Registration URL:` into a button's href. Covers all five spellings (`\n`, `\r\n`, U+2028) across four fields, because the collapse is at `factText` and a per-field fix would leave the other five.
- **TestFactText_CollapsesWhitespaceWithoutEatingContent**: The other half of that fix — a whitespace RUN becomes one space rather than vanishing, so a newline inside legitimate prose still reads as a word break.
- **TestParseEmailCopyResponse_StylesTheBodyHTML**: Holds that the styler is WIRED into the response path, not merely correct. `styleEmailBodyHTML` has its own tests; nothing else in the package would notice if the call were removed, because a section's HTML is a string either way.

Each test is mutation-verified by reverting the corresponding logic and confirming the test fails with a meaningful diagnostic.

## Architectural Notes

- **No persistence**: `GenerateEmailCopy` returns a result but does NOT write to the brief. A later flow (e.g., a UI that calls both generate and update) would merge the copy into the brief's `Copy` field.
- **No refinement in scope**: The lfx-one reference includes a "refine" endpoint that skips re-scraping and feeds prior copy back capped at 10k chars. This initial slice omits refinement to keep the PR under the 1000-line cap.
- **Copy storage**: The generated copy can be stored in the brief's existing `Copy` field (keyed by channel, e.g. `{"email": {...}}`) or as a dedicated column in a future migration. For now, the UI/client is responsible for merge-and-persist if needed.
