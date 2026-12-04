// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package indexer publishes resource snapshots to NATS for lfx-v2-indexer-service, which
// indexes them into OpenSearch so the Query Service can serve the lists and revision history
// this service deliberately does not implement (architecture D5).
//
// The message shape is taken from the INDEXER's own contract
// (lfx-v2-indexer-service: internal/domain/contracts/transaction.go, pkg/types), not inferred
// from the OpenSearch document shape.
//
// That distinction matters and cost a review round: lfx-v2-query-service's
// `TransactionBodyStub` is the `_source` shape the indexer PRODUCES after processing a message
// — NOT the shape a producer sends. An earlier version of this file published that flat body,
// which the indexer rejects before indexing ("missing or invalid action in message data"). The
// service looked fully wired and indexed nothing.
package indexer

import (
	"strings"

	indexerconstants "github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
)

// Object types this service indexes. The type becomes the last token of the NATS subject, and
// the indexer derives it FROM the subject rather than the payload — a service can only publish
// to subjects for its own resource types, which is how that boundary is enforced.
//
// Connections are deliberately absent: D5 excludes them (singleton per project, no listing
// consumer).
const (
	ObjectTypeBrief    = "campaign_brief"
	ObjectTypeCampaign = "campaign"
)

// fgaRelation is the single OpenFGA relation gating this service. Architecture D2 forbids new
// FGA object types, so both the access and history checks use this relation on the owning
// project — there is no read-only audience that would justify separate relations.
const fgaRelation = "campaign_manager"

// subjectPrefix is the indexer's subscription root (its NATS_INDEXING_SUBJECT defaults to
// "lfx.index.>").
const subjectPrefix = "lfx.index."

// Message actions. V2 (the `lfx.index.*` subjects this service publishes to) accepts ONLY the
// past-tense spellings — its validator rejects "create"/"update"/"delete" outright, so the
// imperative forms would have every message discarded before indexing.
const (
	ActionCreated = "created"
	ActionUpdated = "updated"
	ActionDeleted = "deleted"
)

// authorizationHeader is the header key the indexer requires on every V2 message. Its
// validateV2Headers rejects a message whose `authorization` is missing OR empty.
const authorizationHeader = "authorization"

// Subject returns the legacy NATS subject for an object type.
func Subject(objectType string) string { return subjectPrefix + objectType }

// RequestSubject returns the indexer's request/reply subject for an object type
// (lfx.indexer.index.<type>), the one types.SendIndexRequest sends to. The prefix comes from the
// indexer module so the two cannot drift.
func RequestSubject(objectType string) string {
	return indexerconstants.IndexerIndexPrefix + objectType
}

// Transaction is the envelope the indexer consumes (its LFXTransaction).
//
// Every field below is required for a create/update to be indexed: a message with no `action`
// is REJECTED outright, and without `indexing_config` the resource carries no object id and no
// FGA metadata, so it can be neither authorized nor found.
type Transaction struct {
	// Action is create/update/delete.
	Action string `json:"action"`
	// Headers carries the authenticated-principal HTTP headers from the originating request.
	// The indexer reads them from the PAYLOAD, not from native NATS headers.
	Headers map[string]string `json:"headers"`
	// Data is the resource snapshot for create/update; a delete passes only the resource id.
	Data any `json:"data"`
	// IndexingConfig carries the object id plus the FGA and search metadata.
	IndexingConfig *IndexingConfig `json:"indexing_config,omitempty"`

	// objectType is NOT serialized: the indexer derives the object type from the SUBJECT, and
	// including it in the payload would be ignored at best. It is carried here so the publisher
	// can route the message without the caller passing the type twice.
	objectType string
}

// ObjectType returns the type this message routes to.
func (t Transaction) ObjectType() string { return t.objectType }

// objectID returns the resource id for logging, tolerating a nil config.
func (t Transaction) objectID() string {
	if t.IndexingConfig == nil {
		return ""
	}
	return t.IndexingConfig.ObjectID
}

// IndexingConfig is the indexer's per-resource indexing configuration (its types.IndexingConfig).
type IndexingConfig struct {
	// ObjectID is the resource's unique id (required).
	ObjectID string `json:"object_id"`
	// Public indicates public accessibility. Always FALSE here: every resource this service
	// owns is project-scoped and gated on campaign_manager, so a public document would be
	// visible to anonymous callers — a data-exposure bug, not a cosmetic one.
	Public *bool `json:"public,omitempty"`

	// FGA fields, required for access control. Access and history are identical (see
	// fgaRelation).
	AccessCheckObject    string `json:"access_check_object"`
	AccessCheckRelation  string `json:"access_check_relation"`
	HistoryCheckObject   string `json:"history_check_object"`
	HistoryCheckRelation string `json:"history_check_relation"`

	// ParentRefs lets the Query Service find a resource by its parents.
	ParentRefs []string `json:"parent_refs,omitempty"`

	// SortName and NameAndAliases drive sorting and name SEARCH. The Query Service applies
	// `name=` against name_and_aliases ONLY — a name nested in `data` is never consulted — so
	// leaving these empty makes the resource unfindable by name even though it indexes fine.
	SortName       string   `json:"sort_name,omitempty"`
	NameAndAliases []string `json:"name_and_aliases,omitempty"`
}

// NewTransaction builds an indexer message for one resource.
//
// projectID is the OWNING project: both FGA checks are `project:<projectID>` per D2, so a
// resource is visible to exactly the people who can manage its project.
// authorization is the caller's bearer token, propagated verbatim. The indexer REQUIRES a
// non-empty `authorization` header on every V2 message and drops the message without it, so an
// empty value means the resource silently never gets indexed.
//
// For a DELETE, data must be the bare object id STRING — the indexer rejects an object payload
// with "expected string", so passing a document there means an archived resource is never
// removed from search.
// names supplies the searchable names for a resource: the first is the sort name, and all of
// them (deduped, blanks dropped) become name_and_aliases. Pass none for a resource with no
// meaningful name.
func NewTransaction(action, objectType, objectID, projectID, authorization string, data any, names ...string) Transaction {
	public := false
	object := "project:" + projectID
	if action == ActionDeleted {
		data = objectID
	}
	return Transaction{
		objectType: objectType,
		Action:     action,
		Headers:    map[string]string{authorizationHeader: authorization},
		Data:       data,
		IndexingConfig: &IndexingConfig{
			ObjectID:             objectID,
			Public:               &public,
			AccessCheckObject:    object,
			AccessCheckRelation:  fgaRelation,
			HistoryCheckObject:   object,
			HistoryCheckRelation: fgaRelation,
			ParentRefs:           []string{object},
			SortName:             firstNonBlank(names),
			NameAndAliases:       dedupeNonBlank(names),
		},
	}
}

// The goa service types (briefs.Brief / briefs.Campaign) carry NO json tags, so marshalling
// them directly emits Go field names — "ProjectID", "EventSlug" — instead of the snake_case
// the HTTP API uses. Such a document indexes cleanly and then matches nothing for any consumer
// filtering on the API's field names, which looks exactly like indexing being broken.
//
// These types therefore restate the indexed shape EXPLICITLY with tags. They are deliberately
// hand-written rather than reusing the generated types: the index projection is a contract with
// the Query Service, and it should change only when someone edits it here.

// BriefDoc is the indexed representation of a brief.
// firstNonBlank returns the first usable name, or "".
func firstNonBlank(in []string) string {
	for _, n := range in {
		if t := strings.TrimSpace(n); t != "" {
			return t
		}
	}
	return ""
}

// dedupeNonBlank returns the distinct non-blank names, preserving order.
func dedupeNonBlank(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range in {
		t := strings.TrimSpace(n)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// BriefDoc carries the brief's REVISABLE content, not just its identity. The Query Service
// serves revision history from these documents, so omitting the fields an edit actually changes
// (platforms, event_details, copy, keywords, targeting) would produce history entries that
// increment a version while showing nothing different — a copy-only revision would be
// indistinguishable from a no-op.
type BriefDoc struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	ProgramType string `json:"program_type"`
	EventSlug   string `json:"event_slug"`
	// DeliveryType and Stage complete a brief's identity. Without them one event's paid brief and
	// every stage of its email series index as the same thing -- same project, same slug, no
	// discriminator -- so a consumer cannot tell which send a document describes.
	//
	// BACKFILL IS NOT AUTOMATIC, and a consumer must expect that. These fields are published on the
	// next write to each brief; documents indexed before this change keep their old shape until
	// something edits them. This service has no full-reindex path (see outbox_repo.go's prune
	// comment), and migration 000030 backfills PostgreSQL only -- it does not enqueue index
	// messages for existing rows. A consumer filtering on `delivery_type` will therefore miss
	// untouched paid briefs, so treat an ABSENT field as "written before the widening", which for
	// every such row means paid-marketing with an empty stage. Ordering a reindex is a deployment
	// step, deliberately left out of the migration: enqueuing one message per brief inside a schema
	// migration would make the migration's runtime a function of table size.
	//
	// NEITHER carries omitempty, and stage is why: "" is the paid brief's REAL stage, not a
	// missing value. Omitting it would publish a document where absence means both "this is the
	// paid brief" and "this producer predates stages", which a consumer cannot untangle. Emitting
	// it always keeps the field's meaning single. delivery_type follows for symmetry -- the pair
	// is one key and a half-published key is worse than none.
	DeliveryType string `json:"delivery_type"`
	Stage        string `json:"stage"`
	URL          string `json:"url,omitempty"`
	Status       string `json:"status"`
	Version      int64  `json:"version"`

	Platforms    []string `json:"platforms,omitempty"`
	EventDetails any      `json:"event_details,omitempty"`
	Copy         any      `json:"copy,omitempty"`
	Keywords     any      `json:"keywords,omitempty"`
	Targeting    any      `json:"targeting,omitempty"`
}

// CampaignDoc is the indexed representation of a campaign.
type CampaignDoc struct {
	ID                 string `json:"id"`
	ProjectID          string `json:"project_id"`
	BriefID            string `json:"brief_id"`
	Platform           string `json:"platform"`
	PlatformCampaignID string `json:"platform_campaign_id,omitempty"`
	CampaignName       string `json:"campaign_name"`
	Status             string `json:"status"`
	// SlotVersion tells two campaigns on one (brief, platform, variant) slot apart — the
	// first and a deliberate second (new_version). Always emitted: lists and revision
	// history are served from these documents, and without it two live campaigns on a slot
	// would read as duplicates. Unrelated to Version, the optimistic-concurrency counter.
	SlotVersion int `json:"slot_version"`
	// BiddingStrategy and MaxCPCBid mirror the campaign resource's bidding_strategy and
	// max_cpc_bid (LFXV2-2665): the strategy the create path recorded and the manual max CPC bid
	// this service last set. OMITTED, never null, when not recorded — a legacy or adopted row, an
	// automatic campaign's bid, a Google Ads or email campaign — matching the API, where both are
	// absent in exactly those cases.
	BiddingStrategy *string  `json:"bidding_strategy,omitempty"`
	MaxCPCBid       *float64 `json:"max_cpc_bid,omitempty"`
	// BudgetAmount and BudgetType mirror the campaign resource's budget_amount and budget_type
	// (#712): the budget this service last set, in whole units of the platform's budget
	// currency, and its pacing (daily or lifetime). OMITTED together, never null, when not
	// recorded, matching the API.
	BudgetAmount *float64 `json:"budget_amount,omitempty"`
	BudgetType   *string  `json:"budget_type,omitempty"`
	// Adopted is true for a campaign bound by adopt-campaign rather than created here (the
	// campaign result type's `adopted`, derived from model.CampaignAdopted). OMITTED, never
	// false, otherwise: absence means "not recorded as adopted" — a row adopted before the
	// marker was stamped on every platform carries none — and documents indexed before this
	// field existed keep their old shape until the campaign's next write, exactly as with
	// every other additive field here.
	Adopted bool `json:"adopted,omitempty"`
	// Variant, FunnelStage, Tactic and CreatedAt mirror the campaign resource's fields of the
	// same names (multi-campaign cs-1): with SlotVersion they tell a brief's several campaigns
	// on one platform apart — which channel, which funnel stage, which tactic, and when each
	// was made. Variant is always emitted (every row has one); FunnelStage and Tactic are
	// OMITTED, never null, on an unlabelled (legacy, adopted) campaign, matching the API;
	// CreatedAt is omitted only on a row that was never read back. A document indexed before
	// these fields existed keeps its old shape until the campaign's next write.
	Variant     string  `json:"variant"`
	FunnelStage *string `json:"funnel_stage,omitempty"`
	Tactic      *string `json:"tactic,omitempty"`
	CreatedAt   *string `json:"created_at,omitempty"`
	Version     int64   `json:"version"`
}
