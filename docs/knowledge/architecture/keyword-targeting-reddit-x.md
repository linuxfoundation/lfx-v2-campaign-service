---
type: "Architecture Doc"
title: "Keyword Targeting on Reddit and X"
description: "The keyword levers for Reddit and X, where a keyword is an entry in the ad group's or line item's targeting rather than a pausable criterion: a live read, a reduce-only removal, a negative-keyword add and a default-off positive keyword add (X: serialized per line item and capped at 60 criteria; Reddit: appended to the keyword ad group by the whole-object write and capped at 1000 keywords), with ownership proven before any write, a compare-and-set revision on Reddit's removal and negative add, and per-criterion outcomes on X; per-keyword metrics are a separate read-only Reddit read (keyword performance), and none on X."
resource: "internal/service/brief_keyword_targeting.go"
---

# Keyword Targeting on Reddit and X

`GET /projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/keyword-targeting`
(`get-keyword-targeting`) and
`POST …/campaigns/{campaign_id}/keyword-targeting/removals` (`remove-keyword-targeting`),
both `campaign_manager`, LFXV2-2665. They close the keyword-lever gap for the two platforms whose
keywords are not criteria: Google Ads and Microsoft Advertising keep `apply-keyword-actions`,
which is untouched (its Google and Microsoft responses are byte-identical to before).

## Research (2026-10-06)

| Question | Reddit Ads API v3 | X Ads API v12 |
|---|---|---|
| Do our creates set keywords? | **Yes.** `CreateCampaign` puts `redditConfig.keywords` into the ad group's `targeting.keywords` (`internal/platform/reddit/client.go`, `baseTargeting`), kept on the communities/interests retry. | **No.** `CreateCampaign` creates campaign → line item → promoted tweet and never calls `targeting_criteria`; there is no keyword field in `twitterConfig`. Keywords exist only where an operator added them in X Ads Manager. |
| Read | `GET /ad_groups/{id}` (top-level, cs#800; the ad group's `ad_account_id` must be the connection's) → `targeting.keywords` (the read the bid lever already makes). | `GET accounts/:account_id/targeting_criteria?line_item_ids=…&with_deleted=false`, cursor-paged; fields `id`, `line_item_id`, `targeting_type`, `targeting_value`, `operator_type`, `deleted`. |
| Write | No per-keyword endpoint. `PATCH` the ad group's `targeting`, which is **replaced as a whole object**. | `DELETE accounts/:account_id/targeting_criteria/:id` per criterion. A batch endpoint exists; its size limit and atomicity could not be established (sources disagree), so it is not used. |
| Pause? | No — a keyword has no status. | No — a criterion has no status. |
| Per-keyword metrics | A `KEYWORD` report breakdown, confirmed in Reddit's v3 OpenAPI document — served by the separate read-only `get-reddit-ads-keywords` ([Reddit Keyword Performance](keyword-performance-reddit.md)); its rows carry keyword TEXT only, no id. | Segmentation is async-job only, and the current analytics page lists `AGE, GENDER, METROS, REGIONS, PLATFORMS, CONVERSION_TAGS` — no keyword segmentation found. **Not built.** |

Sources: X Ads API Campaign Management reference
(https://docs.x.com/x-ads-api/campaign-management/reference — too long to fetch whole; its
targeting section was confirmed through the page's search index), X's official Python SDK
(https://github.com/xdevplatform/twitter-python-ads-sdk, `twitter_ads/campaign.py`:
`TargetingCriteria` resource paths and properties, `LineItem.targeting_criteria` listing with
`line_item_ids`), the X analytics page (https://docs.x.com/x-ads-api/analytics.md). Reddit's
v3 OpenAPI document (https://ads-api.reddit.com/api/v3/openapi.json) refuses automated fetches,
so its facts come from **secondary** references to it: the `reddit_ads_update_ad_group` tool
("Targeting is replaced as a whole object"; fields `keywords`, `excluded_keywords`, …) and
`reddit_ads_get_report` (breakdowns incl. `KEYWORD`) at
https://glama.ai/mcp/servers/filippofinke/reddit-ads-mcp. **Unverified:** none of this has been
exercised against a live Reddit or X ad account; the X DELETE echo (`deleted: true`) and the
exact `targeting_criteria` list envelope are taken from the SDK and docs, not observed.

## Design

- **Own methods, not new kinds on `apply-keyword-actions`.** That method's ids are digits-only
  (X ids are base-36; a Reddit keyword has no id, only its text) and its `PAUSE` has no meaning
  here. Separate `KeywordTargetingReader` / `KeywordTargetingRemover` capabilities, type-asserted
  in the orchestrator like `NegativeKeywordAdder`, so neither shape can reach the other's adapter.
- **Removal is reduce-only, and never the last keyword.** The removal and the negatives only reduce
  what serves. Negatives — which only narrow delivery — are added through `add-negative-keywords`
  (below). The positive add (`add-keyword-targeting`: X #564, Reddit #891) is a separate lever that
  WIDENS delivery, so each platform's add sits behind its own default-off flag (below). A removal that would leave no
  keyword is refused (409): with none left the ad group / line item stops being keyword-targeted
  and serves to its other targeting alone, which widens delivery.
- **A Reddit campaign with several ad groups** (subreddits and keywords split, #804) refuses a
  negative-keyword add (409, `ErrCampaignSeveralAdGroups`): exclusions are per ad group, and a
  write to one would leave the other serving on the excluded terms.
- **Reddit negatives can also be set at create** (`redditConfig.negativeKeywords`, #901, behind
  `REDDIT_NEGATIVE_KEYWORDS_AT_CREATE_ENABLED`): the same batch rules, sent as `excluded_keywords`
  of the create's one ad group. They need keywords, and are refused with subreddits (400) for the
  reason above: the create would split, and the subreddit ad group would keep serving on the
  excluded terms.
- **Ownership is proven before any mutation.** The row must record the ad group (Reddit
  `adGroupId`, or the `keywords` ad group in `adGroups` of a create that split subreddits and
  keywords, #804 — refused when several are recorded and none is it) or line item (X `LineItemID`);
  the platform must report it live and under THIS campaign (an unreported owner is refused like a
  different one); on X every named criterion must be a live, positive keyword criterion of that
  line item, read before the first DELETE.
  Both reads run `identityjson.Check` over the RAW body (every page on X) before decoding: a
  duplicated key, malformed UTF-8 or an unpaired surrogate escape would otherwise resolve
  silently (last-wins), so it is `ErrTargetingUnreadable` (409, definite) and nothing is written.
  On X a refused DELETE or negative-keyword POST echo is UNCONFIRMED, since the write was sent.
- **Provenance and account identity before any call.** The read uses the toggle's check (an
  unrecorded creating account proceeds); the removal fails closed on it, as every mutation does.
- **Reddit concurrency.** The read returns `revision`, `sha256:` of the whole targeting object's
  canonical JSON (keys sorted, numbers kept exact). The removal re-reads, refuses (409
  `ErrKeywordTargetingChanged`) unless the fingerprint still matches, and writes back exactly
  that read with the named keywords taken out — every other member byte-for-byte. A re-read
  afterwards must show exactly the written keywords and an unchanged fingerprint of every other
  member, or the outcome is UNCONFIRMED (and logged at ERROR when a non-keyword dimension moved).
  **LFX against LFX is serialized.** The removal and the negative-keyword add (the same
  whole-object write) hold a per-ad-group lock — a Postgres session advisory lock
  (`postgres.KeywordTargetingWriteLock`, two-int key `RKTW` + FNV of
  `reddit/{account}/ad_groups/{ad group}`) shared by every replica — from the fresh read through
  the compare, the PATCH and the re-read. Without it two requests on one ad group could both pass
  the revision check before either PATCH landed, and the later PATCH would write back stale
  targeting (restoring a removed keyword, a widening). The second request now waits, polling
  `pg_try_advisory_lock` (no pooled connection held while waiting), then reads the first's
  result and refuses as changed; if the lock is still held after 10 s — or the pool is so
  saturated that no connection can ask for it by then — it is 409
  (`ErrKeywordTargetingWriteInProgress`: retry after reading again), nothing sent. The holder
  occupies one pooled connection for the length of its Reddit calls, as a toggle's campaign claim
  does. **Release follows the outcome**: a settled write (nothing sent, a definite refusal, every
  item APPLIED or ALREADY_PRESENT) releases at once; a write whose PATCH was sent and is
  UNCONFIRMED — an error, or any per-item UNCONFIRMED in the negative add's answer, which can
  carry a nil error — keeps the lock for `domain.KeywordTargetingUnconfirmedCooldown` (15 s),
  detached from the request and cut short at shutdown (the campaign claim's
  `StopCooldownsForShutdown` machinery). Otherwise a late-landing PATCH would overwrite the next
  LFX write from its stale snapshot (a delayed negative add restoring a removed keyword, or a
  delayed removal erasing a confirmed negative). The cooldown narrows that window but cannot
  close it: a PATCH Reddit finishes after the cooldown can still overwrite a later write. A refusal at the lock is not recorded as an upstream Reddit call, and the lock wait is
  kept out of Reddit's upstream latency. **What
  remains** is an edit made OUTSIDE LFX (Ads Manager, another API client): Reddit documents no
  conditional write, so one landing between the fresh read and the PATCH is overwritten and the
  re-read cannot tell (it sees what was written); one landing between the PATCH and the re-read
  is caught as UNCONFIRMED. The lock, like the campaign claim, lives as long as its session — a
  contention guard, not durable ownership.
- **X concurrency.** The guard's list is not enough on its own: two removals of DIFFERENT
  criteria (two requests, or a request and an operator in X Ads Manager) would each pass it and
  together empty the line item. So the targeting is re-listed immediately before EACH DELETE: an
  item whose criterion has meanwhile gone is FAILED/`NOT_FOUND`, and one that is now the last
  positive keyword is FAILED/`WOULD_EMPTY` — neither is sent. X offers no conditional delete, so
  the moment between that re-list and the DELETE remains a window, as Reddit's does; a concurrent
  removal landing exactly there can still leave the line item without keywords.
- **Keywords are matched exactly.** A Reddit removal names the keyword as the read reported it
  and is compared byte for byte — no trimming, no case folding — and echoed back unchanged; an
  all-whitespace keyword is a 400. X criterion ids are never trimmed either.
- **The Reddit write keeps what it read.** Every other targeting member, and every keyword element
  it does not remove (a `null` element included), is sent back exactly as read: compacted, never
  re-escaped (`json.Marshal` would rewrite `<`, `>` and `&` inside strings, so the body is encoded
  with HTML escaping off and sent pre-encoded), numbers keeping their spelling (a 20-digit integer,
  `1.10`), an explicit `null` staying `null`, an absent member staying absent.
- **Reddit writes are default-off** (`REDDIT_KEYWORD_TARGETING_WRITES_ENABLED`, exact `"true"`;
  it gates both the removal and the negative-keyword add below — enabling one enables both):
  a read representation the write interprets differently would change geo, community or
  interest targeting on a live, spending ad group. The read is not gated.
- **Outcomes.** Reddit: one PATCH, sent once and never retried on a 429 (a retry from the stale
  pre-read could overwrite a later change; a 429 is UNCONFIRMED), so every item shares its outcome
  (all APPLIED, or the call errors). X: one DELETE per item in request order, never retried on a
  429; APPLIED, FAILED (`NOT_FOUND`, `REJECTED`, `NOT_SENT` — the pacer wait cut short, or a
  DNS/connect failure proving the DELETE never left) or UNCONFIRMED (transport, 3xx, 5xx, 429, or a 2xx not
  reporting this criterion deleted). The call errors only when no item got a definite answer.
  A short outcome slice from an adapter is UNCONFIRMED (`unconfirmedOutcomeCountError`).
- **Errors** never carry platform text: the service maps the domain sentinels
  (`ErrKeywordTargeting{Unsupported,Invalid,Unaddressable,Changed,WouldEmpty}` plus the shared
  connection/provenance ones) to fixed messages and logs the adapter text through
  `safeErrSummary`.

## Negative keywords (`add-negative-keywords`, 2026-10-13)

`POST …/campaigns/{campaign_id}/negative-keywords` was Microsoft-only; it now also serves Reddit
and X through the same `NegativeKeywordAdder` capability, whose method gained a `revision`
argument (Reddit's token, required and non-blank there). For Microsoft and X the handler refuses a PRESENT `revision` — even `""` — with 400 before any dispatcher runs, and the adapters also refuse a non-empty one as an invalid batch.

| | Reddit | X |
|---|---|---|
| Where | `targeting.excluded_keywords` of the recorded ad group — `{"type":["array","null"],"maxItems":2000,"items":{"type":"string"}}`, "The keywords to exclude from targeting." | A keyword targeting criterion of the recorded line item with `operator_type` `NE` ("to set negated targeting, use operator_type=NE"). |
| Match types | **Broad only.** The member is a plain string list with no match type, so `Exact`/`Phrase` would promise a mode Reddit does not offer (400). | `Broad`→`BROAD_KEYWORD`, `Phrase`→`PHRASE_KEYWORD`, `Exact`→`EXACT_KEYWORD` (the guide's Negative / Negative Phrase / Negative Exact). `UNORDERED_KEYWORD` is deprecated; the legacy `NEGATIVE_*` types now read back as the positive type with `NE`. Microsoft keeps Exact/Phrase. |
| Write | The removal's whole-targeting PATCH in the other direction: every other member and every existing excluded element sent back as read, the new strings appended. Behind `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED`; `revision` required, a stale one 409; over 2,000 array elements — a null element kept from the read counts — is `ErrNegativeKeywordLimit` (409). | One `POST accounts/:account_id/targeting_criteria` per keyword through the account write pacer, at most 20 per request (one write per second inside the 45 s mutation timeout). The batch endpoint (≤ 40) succeeds or fails as a group, so it is not used. Held under the positive add's per-line-item lock, and counted against its 60-criterion cap: live criteria of every type plus the negatives this request would send over 60 is `ErrKeywordTargetingLimit` (409), nothing sent. |
| Already there | Exact text already excluded → `ALREADY_PRESENT`, not resent; nothing new → no write. | A live `NE` criterion of the same type and text equal under `textfold.Key` after collapsing whitespace — the one simple-case-fold key also used for request duplicates and the echo check (`strings.ToLower` would split σ/ς), with the collapse inside `twitterNegativeKey` because the request side arrives normalised by `NormalizeNegativeKeywordText` and X's stored value does not → `ALREADY_PRESENT`, not sent. |
| Outcomes | One PATCH, sent once (429 UNCONFIRMED); a re-read must show exactly the excluded list written and the fingerprint of every other member unchanged, else UNCONFIRMED. New items share the write's outcome — APPLIED, FAILED (`REJECTED` by Reddit, `NOT_SENT`) or UNCONFIRMED — and ALREADY_PRESENT items keep theirs; the call errors only when no item has a definite outcome (every item rode on an UNCONFIRMED write). No id. | Per item: APPLIED (+ criterion id as `negative_keyword_id`), FAILED `NOT_SENT` / `REJECTED`, or UNCONFIRMED (transport, 3xx, 5xx, 429, or a 2xx not echoing a live `NE` criterion of that type, line item and keyword — the value compared under `textfold`). `NOT_SENT` is definite; the call errors only when every item is UNCONFIRMED. |

Guards are the removal's, in order: (Reddit) the flag; the batch — the text rules are Microsoft's
(`microsoft.NormalizeNegativeKeywordText`) for every platform, because the endpoint publishes one
input contract; provisioning; provenance FAILS CLOSED; the account; the ad group / line item read
live and proven to be THIS campaign's; (Reddit) the revision; (X) the line item's targeting lock,
a complete criteria list, and the 60-criterion cap — both shared with the positive add below
(`lockTwitterTargeting`, `checkTwitterCriteriaCap`). Unlike
the X removal there is no re-list before each POST: a concurrent change cannot make a negative
widen delivery.

Sources: Reddit's v3 OpenAPI document (https://ads-api.reddit.com/api/v3/openapi.json) refuses
automated fetches, so `excluded_keywords` was read from the SHA-256-pinned byte-for-byte copy
`goncaloaguer/unofficial-reddit-ads-mcp` `openapi/reddit-ads-v3.json` that the Reddit audience
read also cites. X: https://docs.x.com/x-ads-api/campaign-management (keyword types, negative
variants, `NE`) and https://docs.x.com/x-ads-api/campaign-management/reference (`operator_type`,
the `BROAD_KEYWORD` + `NE` example, the batch endpoint). **Unverified live**, like the rest of
this concept.

## Positive keyword add on X (`add-keyword-targeting`, #564 gap 12)

`POST …/campaigns/{campaign_id}/keyword-targeting/additions`, `campaign_manager` (it nests under
`/briefs/**` like the removal). On X the removal has a counterpart; Reddit's followed in #891 (next
section). Body `{"keywords": [...]}`; response
`{campaign_id, results: [{keyword, criterion_id?, outcome, error_code?}], applied_count}`.

- **What is sent.** One `BROAD_KEYWORD` criterion with `operator_type` `EQ` per keyword on the
  recorded line item (`twitter.Client.CreateKeywordCriterion`) — the criterion the create path
  sends for `twitterConfig.keywords` (#574). It shares the negative add's POST
  (`createKeywordCriterion`): paced, sent once, a 429 UNCONFIRMED, the echo checked for this line
  item, type, operator (an absent one reads as `EQ`) and keyword under `textfold`.
- **Text rules and caps are the create path's.** `twitter.NormalizeKeywordAdditions` runs
  `NormalizeKeywordInterestTargeting` (trimmed, 1–80 characters, no control character, case-folded
  duplicates dropped, first spelling kept), then allows 1–20 distinct keywords
  (`MaxKeywordAdditions`: each is a paced POST inside the 45 s mutation timeout). The service runs
  it first, so the 400 names the problem; results answer the DISTINCT keywords in order.
- **60 criteria per line item.** After the criteria list, the live criteria of every type plus the
  keywords this request would send must not exceed `twitter.MaxCreateTargetingCriteria` (60), else
  `ErrKeywordTargetingLimit` (409) with nothing sent. The negative add enforces the same cap through
  the same helper (`checkTwitterCriteriaCap`), since a negated keyword is a criterion too.
- **Idempotent.** A keyword the line item already targets as a live `BROAD_KEYWORD` criterion with
  `operator_type` `EQ` or none (X's default, read as on the write path's echo check;
  `TargetingCriterion.PositiveBroadKeyword`), compared under `twitterNegativeKey`'s fold and
  whitespace collapse, is `ALREADY_PRESENT` with that criterion's id and is not sent. A positive
  PHRASE or EXACT criterion with the same text does not count. The request's keywords are first
  de-duplicated under that same key (`dedupeTwitterKeywordAdditions`), so `cloud native` and
  `cloud  native` are one keyword: one outcome, counted once against the cap, sent at most once.
- **Lock.** The X removal takes no lock (it re-lists before each DELETE instead); the add needs one,
  because two adds could each pass the cap or each send the same keyword. `TwitterDispatcher` now
  has the Reddit dispatcher's `targetingLock` — in-process by default, the same Postgres advisory
  lock once the container binds it (`bindKeywordTargetingWriteLock` binds both) — scoped
  `twitter/{account}/line_items/{id}`, held from the criteria list through the last POST, released
  at once when settled and kept for `KeywordTargetingUnconfirmedCooldown` (15 s) after any
  UNCONFIRMED POST. A contended lock is 409 after 10 s, and is not recorded as an upstream call.
  The X negative add takes the SAME lock (2026-11-17, PR #627 review): without it, from 59 live
  criteria a positive and a negative add could each read 59, each pass the cap and end at 61.
- **Gate.** `TWITTER_KEYWORD_ADD_ENABLED`, exact `"true"`, off by default (chart `"false"`): no
  positive criterion has been added to a live line item. Off is
  `ErrKeywordTargetingUnsupported` (400) before X is contacted. Any platform but X and Reddit is 400.
- **Guard order:** the gate; the batch; provisioning; provenance FAILS CLOSED; the account; the
  line item live and THIS campaign's; the lock; a complete criteria list; the cap.

Tests: `internal/dispatch/twitter_keyword_add_test.go`, `internal/platform/twitter/keyword_add_test.go`,
`internal/service/keyword_targeting_add_test.go`, the metrics roster and lock rows in
`orchestrator_metrics_test.go`, and the `/keyword-targeting/additions` parity row. **Unverified
live.**

## Positive keyword add on Reddit (`add-keyword-targeting`, #891)

The same endpoint and response as X's, for a Reddit campaign: the keywords are appended to the
`keywords` member of the campaign's KEYWORD ad group. `RedditDispatcher.AddKeywordTargeting` is
`RemoveKeywordTargeting`'s write in the other direction (`reddit.Client.AddAdGroupKeywords`): one
PATCH of the whole targeting object, every other member and every existing keyword element sent
back exactly as read, the new strings appended.

- **Which ad group.** `redditTargetingAdGroup`: the keyword ad group of a create that split
  subreddits and keywords (#804), else the one ad group. That one ad group must target at least one
  keyword when read; a campaign whose one recorded ad group is the subreddit one, or targets no
  keyword, is `ErrNoKeywordAdGroup` joined with `ErrKeywordTargetingUnaddressable` (409, "no keyword
  ad group"). Adding there would turn a subreddit ad group into a keyword one, which no create
  makes, and nothing creates an ad group here.
- **Text rules** are X's (`twitter.NormalizeKeywordAdditions`: trimmed, 1–80 characters, no control
  character, folded and whitespace-collapsed duplicates dropped, 1–20 per request).
- **Idempotent.** A keyword the ad group already targets, compared under `redditKeywordKey` (the X
  add's fold and whitespace collapse), is `ALREADY_PRESENT` and not sent. Nothing new to add sends
  no PATCH. Reddit keywords have no id, so no result carries `criterion_id`.
- **Cap.** `reddit.MaxKeywords` (1000, Reddit's `maxItems` for `targeting.keywords`), counted in
  ELEMENTS as read plus the keywords to send (`ErrKeywordTargetingLimit`, 409, nothing sent).
- **No revision.** Unlike the removal and the negative add, the add takes no compare-and-set
  revision: its result does not depend on what the caller saw, and the read under the ad group's
  lock is the fresh one a revision would be compared with. The outside-edit window stated above
  applies as for every Reddit targeting write.
- **Outcomes.** New keywords share the PATCH's outcome (APPLIED, FAILED REJECTED/NOT_SENT,
  UNCONFIRMED), confirmed by a re-read that must show exactly the keywords written and no other
  member moved; `ALREADY_PRESENT` ones keep theirs. It errors (503 UNCONFIRMED) only when every item
  rode on a doubtful write. The lock is the removal's and the negative add's (`lockRedditTargeting`),
  kept for the cooldown after an UNCONFIRMED write.
- **Gate.** `REDDIT_KEYWORD_ADD_ENABLED` AND `REDDIT_KEYWORD_TARGETING_WRITES_ENABLED`, each exact
  `"true"`; off is 400 before Reddit is contacted. Its own gate because an add widens delivery on a
  live paid campaign. **Unverified live.**

Tests: `internal/dispatch/reddit_keyword_add_test.go`, `internal/platform/reddit/keyword_add_test.go`
and the Reddit rows in `internal/service/keyword_targeting_add_test.go`.

## Code

- `internal/platform/reddit/keyword_targeting.go` — `GetAdGroupTargeting`,
  `RemoveAdGroupKeywords`, `SameKeywords`; `excluded_keywords.go` — `ExcludedKeywords`,
  `AddAdGroupExcludedKeywords`.
- `internal/platform/twitter/keyword_targeting.go` — `ListLineItemTargetingCriteria`,
  `DeleteTargetingCriterion`; `negative_keywords.go` — `CreateNegativeKeywordCriterion`.
- `internal/dispatch/reddit_keyword_targeting.go`, `internal/dispatch/twitter_keyword_targeting.go`;
  negatives in `reddit_negative_keywords.go`, `twitter_negative_keywords.go`, with the shared batch
  check in `negative_keywords.go`; service `brief_negative_keywords.go`. Per-file detail — the
  request shapes, guard order, classification and the tests that pin each — is in
  [internal/dispatch](../code/internal-dispatch.md) ("Reddit, X and Microsoft negative-keyword
  adapters"), [internal/platform/reddit](../code/internal-platform-reddit.md) ("Ad-group excluded
  keywords") and [internal/platform/twitter](../code/internal-platform-twitter.md) ("Line-item
  negative keywords").
- `internal/service/brief_keyword_targeting.go`; orchestrator `ReadKeywordTargeting` /
  `RemoveKeywordTargeting` / `AddKeywordTargeting` (`opReadKeywordTargeting`,
  `opRemoveKeywordTargeting`, `opAddKeywordTargeting`); X add in
  `internal/dispatch/twitter_keyword_add.go`; Reddit add in `internal/dispatch/reddit_keyword_add.go`
  with its client `internal/platform/reddit/keyword_add.go` (`AddAdGroupKeywords`, `MaxKeywords`,
  `KeywordElements`).
- Routes inherit the `briefs(/.*)?` HTTPRoute match and `/briefs/**` RuleSet rule; pinned by
  `charts/lfx-v2-campaign-service/parity_test.go`.
