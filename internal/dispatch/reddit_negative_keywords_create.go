// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Reddit negative keywords at create (#901): redditConfig.negativeKeywords, sent as the
// targeting.excluded_keywords of the ad group that carries the create's keywords — the keyword ad
// group of a create that splits subreddits and keywords (#804), else the single ad group. The batch
// rules are the after-create add's (validateNegativeKeywordBatch: 1..60 entries, the shared text
// rules, match type Broad only, no duplicates); this file adds the deployment gate, the raw-key
// check and the two create-only rules:
//
//   - keywords are required. Reddit's excluded_keywords is a member of keyword targeting, and a
//     create without keywords has no keyword ad group; sending exclusions to a subreddit-only ad
//     group would promise a narrowing no one has seen Reddit apply, so it is refused.
//   - a negative keyword may not also be a positive one (compared with redditKeywordKey), which
//     would cancel the targeting it was meant to refine.

// redditFieldNegativeKeywords is the redditConfig key.
const redditFieldNegativeKeywords = "negativeKeywords"

// redditNegativeKeywordConfig is one redditConfig.negativeKeywords entry, the add-negative-keywords
// input shape ({text, matchType}) and Microsoft's create shape.
type redditNegativeKeywordConfig struct {
	Text      string `json:"text"`
	MatchType string `json:"matchType"`
}

// redditNegativeKeywordsAtCreateEnabled reports whether this deployment opted in. Read per call,
// so it flips without a rebuild.
func redditNegativeKeywordsAtCreateEnabled() bool {
	return os.Getenv(constants.EnvRedditNegativeKeywordsAtCreateEnabled) == "true"
}

func redditNegativeKeywordsInvalid(format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: %s", domain.ErrCreateConfigInvalid, redditFieldNegativeKeywords, fmt.Sprintf(format, args...)))
}

// checkRedditNegativeKeywordsShape decides presence and type on the RAW redditConfig: only the
// exact key (a case variant is refused, as redditConfigField refuses it), an array of
// {text, matchType} objects, not null and not empty, so a field that is sent always means
// something. An absent field is never refused. It runs before the decode, so a wrong type is the
// field's own refusal rather than the generic decode failure.
func checkRedditNegativeKeywordsShape(config json.RawMessage) error {
	raw, present, err := redditConfigField(config, redditFieldNegativeKeywords)
	if err != nil || !present {
		return err
	}
	var entries []redditNegativeKeywordConfig
	if isJSONNull(raw) || json.Unmarshal(raw, &entries) != nil {
		return redditNegativeKeywordsInvalid("must be an array of {\"text\": string, \"matchType\": \"Broad\"}")
	}
	if len(entries) == 0 {
		return redditNegativeKeywordsInvalid("an empty list is refused; omit the field to exclude no keywords")
	}
	return nil
}

// checkRedditNegativeKeywords applies every negativeKeywords rule, shared by PreflightCreate and
// Dispatch: the deployment gate, keywords present, the after-create add's batch rules, and no
// overlap with the positive keywords. It returns the normalized texts the client sends, nil when
// the field is absent. Every refusal is a domain.ErrCreateConfigInvalid wrapped as a
// PreflightRefusal. Both callers run checkRedditNegativeKeywordsShape first.
func checkRedditNegativeKeywords(cfg redditConfig) ([]string, error) {
	if len(cfg.NegativeKeywords) == 0 {
		return nil, nil
	}
	if !redditNegativeKeywordsAtCreateEnabled() {
		env := constants.EnvRedditNegativeKeywordsAtCreateEnabled
		return nil, redditNegativeKeywordsInvalid("disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"", env, redditFieldNegativeKeywords, env)
	}
	positives := make(map[string]bool, len(cfg.Keywords))
	for _, k := range cfg.Keywords {
		if key := redditKeywordKey(k); key != "" {
			positives[key] = true
		}
	}
	if len(positives) == 0 {
		return nil, redditNegativeKeywordsInvalid("needs keywords: Reddit excludes keywords on the keyword ad group, and a create without keywords has none")
	}
	batch := make([]model.NegativeKeyword, len(cfg.NegativeKeywords))
	for i, k := range cfg.NegativeKeywords {
		batch[i] = model.NegativeKeyword{Text: k.Text, MatchType: k.MatchType}
	}
	validated, err := validateNegativeKeywordBatch("reddit", batch, maxNegativeKeywordsPerRequest, negativeMatchBroad)
	if err != nil {
		// The batch check's sentinel is the after-create endpoint's; at create the refusal is the
		// config's, so only its reason is kept.
		return nil, redditNegativeKeywordsInvalid("%s", strings.TrimPrefix(strings.TrimPrefix(err.Error(), domain.ErrNegativeKeywordInvalid.Error()), ": reddit: "))
	}
	out := make([]string, len(validated))
	for i, k := range validated {
		if positives[redditKeywordKey(k.Text)] {
			return nil, redditNegativeKeywordsInvalid("negative keyword %d is also in keywords; a keyword cannot be both targeted and excluded", i)
		}
		out[i] = k.Text
	}
	return out, nil
}
