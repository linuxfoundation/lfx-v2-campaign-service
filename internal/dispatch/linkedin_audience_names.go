// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// linkedinAudienceValueNamesEnabled reports whether this deployment opted in to naming the
// audience read's industry and country values (#887). Only the exact value "true" enables it, so
// the read makes no adTargetingEntities call until an environment turns it on.
func linkedinAudienceValueNamesEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsAudienceValueNamesEnabled) == "true"
}

// linkedInAudienceNamesTimeout bounds the name lookup on its own, like linkedInCostCurrency's
// account read: the audience read has already succeeded, and a slow lookup must not hold that
// answer for the rest of its budget. A var only so a test can shorten it.
var linkedInAudienceNamesTimeout = 3 * time.Second

// nameLinkedInAudienceValues sets ValueName on every industry and country bucket whose URN LinkedIn
// names. Cached names are used first; the rest are looked up in one ResolveTargetingEntityNames
// call. Best effort: a failed lookup is logged and leaves those buckets unnamed, and never fails
// the read. Only a successful lookup is cached, and a URN it did not name is cached as unnamed so a
// value LinkedIn cannot name is not asked for on every read.
func (d *LinkedInDispatcher) nameLinkedInAudienceValues(ctx context.Context, client *linkedin.Client, buckets []model.LinkedInAudienceBucket) {
	var missing []string
	queued := map[string]struct{}{}
	for i := range buckets {
		b := &buckets[i]
		if !linkedInAudienceNameable(b) {
			continue
		}
		if name, ok := d.entityNames.get(b.Value); ok {
			b.ValueName = name
			continue
		}
		if _, dup := queued[b.Value]; !dup {
			queued[b.Value] = struct{}{}
			missing = append(missing, b.Value)
		}
	}
	if len(missing) == 0 {
		return
	}
	names, err := d.lookupTargetingNames(ctx, client, missing)
	if err != nil {
		// The URN count and whether the cap ran out, not the error text: a transport error can
		// quote the request URL, and a credential failure names the connection.
		slog.WarnContext(ctx, "linkedin audience value name lookup failed; industry and country values published without names",
			"urns", len(missing), "timed_out", errors.Is(err, context.DeadlineExceeded))
		return
	}
	for _, urn := range missing {
		d.entityNames.put(urn, names[urn])
	}
	for i := range buckets {
		b := &buckets[i]
		if b.ValueName == "" && linkedInAudienceNameable(b) {
			b.ValueName = names[b.Value]
		}
	}
}

// lookupTargetingNames resolves missing through one ResolveTargetingEntityNames call, shared by
// every concurrent read missing the same URNs (d.nameLookups, keyed by the sorted URN list), so
// overlapping reads after a restart or an expiry spend one adTargetingEntities call, not one each.
// The shared call runs under linkedInAudienceNamesTimeout on a context detached from any one
// caller's cancellation, so a caller that goes away does not fail the others; each caller still
// waits no longer than its own context and the same cap allow.
func (d *LinkedInDispatcher) lookupTargetingNames(ctx context.Context, client *linkedin.Client, missing []string) (map[string]string, error) {
	key := append([]string(nil), missing...)
	sort.Strings(key)
	ch := d.nameLookups.DoChan(strings.Join(key, ","), func() (any, error) {
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), linkedInAudienceNamesTimeout)
		defer cancel()
		return client.ResolveTargetingEntityNames(lctx, missing)
	})
	wctx, cancel := context.WithTimeout(ctx, linkedInAudienceNamesTimeout)
	defer cancel()
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		names, _ := r.Val.(map[string]string)
		return names, nil
	case <-wctx.Done():
		return nil, wctx.Err()
	}
}

// linkedInAudienceNameable reports whether a bucket's value is one the lookup names: an industry
// or country bucket holding a nameable URN.
func linkedInAudienceNameable(b *model.LinkedInAudienceBucket) bool {
	switch b.Dimension {
	case model.LinkedInAudienceDimensionIndustry, model.LinkedInAudienceDimensionCountry:
		return linkedin.IsNameableTargetingURN(b.Value)
	}
	return false
}

// targetingNameTTL, targetingUnnamedTTL and targetingNameMaxEntries bound the name cache.
// LinkedIn's industry and geo names change rarely, so the typeahead cache's six hours apply to a
// name. A URN a successful answer left unnamed is kept for less, so an answer that dropped it for
// a passing reason does not leave it unnamed for hours. The cap bounds memory however many
// distinct values the audience reads return.
const (
	targetingNameTTL        = 6 * time.Hour
	targetingUnnamedTTL     = 30 * time.Minute
	targetingNameMaxEntries = 4096
)

type targetingNameEntry struct {
	name    string
	expires time.Time
}

// targetingNameCache is a bounded TTL cache of URN → name, keyed only by URN because the name is
// LinkedIn's taxonomy, the same for every caller. An entry may hold "" (LinkedIn did not name the
// URN, kept for targetingUnnamedTTL). A nil cache caches nothing.
type targetingNameCache struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]targetingNameEntry
}

func newTargetingNameCache() *targetingNameCache {
	return &targetingNameCache{now: time.Now, entries: map[string]targetingNameEntry{}}
}

func (c *targetingNameCache) get(urn string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[urn]
	if !ok {
		return "", false
	}
	if !c.now().Before(e.expires) {
		delete(c.entries, urn)
		return "", false
	}
	return e.name, true
}

func (c *targetingNameCache) put(urn, name string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= targetingNameMaxEntries {
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
		// Still full: drop arbitrary entries, as targetingEntityCache does; a miss costs one lookup.
		for k := range c.entries {
			if len(c.entries) < targetingNameMaxEntries {
				break
			}
			delete(c.entries, k)
		}
	}
	ttl := targetingNameTTL
	if name == "" {
		ttl = targetingUnnamedTTL
	}
	c.entries[urn] = targetingNameEntry{name: name, expires: now.Add(ttl)}
}
