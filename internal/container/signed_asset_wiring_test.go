// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/dispatch"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
)

var goodSigningKey = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))

// A signed-asset setting that is SET but unusable must stop the pod, not silently turn the
// feature off (LFXV2-2665).
func TestNewContainer_RejectsUnusableSignedAssetConfig(t *testing.T) {
	cases := map[string]config.Config{
		"short key":   {CreativeAssetURLSigningKey: base64.StdEncoding.EncodeToString([]byte("short")), CreativeAssetPublicBaseURL: "https://lfx-api.example.org"},
		"http base":   {CreativeAssetURLSigningKey: goodSigningKey, CreativeAssetPublicBaseURL: "http://lfx-api.example.org"},
		"ttl too big": {CreativeAssetURLSigningKey: goodSigningKey, CreativeAssetPublicBaseURL: "https://lfx-api.example.org", CreativeAssetURLTTL: "2h"},
		// Partial combinations (#310 review): a supplied value is validated even while the
		// feature is off for want of its other half.
		"short key, no base": {CreativeAssetURLSigningKey: base64.StdEncoding.EncodeToString([]byte("short"))},
		"http base, no key":  {CreativeAssetPublicBaseURL: "http://lfx-api.example.org"},
		"ttl too big, off":   {CreativeAssetURLTTL: "61m"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := cfg
			cfg.Host, cfg.Port = "*", "8080"
			_, err := NewContainer(&cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "signed creative-asset URL configuration")
			assert.NotContains(t, err.Error(), goodSigningKey, "the error must never quote the key")
		})
	}
}

func TestNewContainer_SignedAssetsAlwaysMounted(t *testing.T) {
	for name, cfg := range map[string]config.Config{
		"feature off": {},
		"feature on":  {CreativeAssetURLSigningKey: goodSigningKey, CreativeAssetPublicBaseURL: "https://lfx-api.example.org"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := cfg
			cfg.Host, cfg.Port = "*", "8080"
			cont, err := NewContainer(&cfg)
			require.NoError(t, err)
			require.NotNil(t, cont.SignedAssets, "the signed-asset route must be wired on every path")
			assert.Equal(t, name == "feature on", cont.assetSigner != nil)
		})
	}
}

// bindCreativeAssetSharing is what makes imageAssetId work in production: deleting the Reddit
// binding compiles and leaves every other test green while every asset-backed Reddit dispatch
// is refused as "not enabled". It also makes the Meta dispatch and the serving route share ONE
// asset-memory budget.
func TestBindCreativeAssetSharing(t *testing.T) {
	cfg := &config.Config{Host: "*", Port: "8080", CreativeAssetURLSigningKey: goodSigningKey, CreativeAssetPublicBaseURL: "https://lfx-api.example.org"}
	cont, err := NewContainer(cfg)
	require.NoError(t, err)

	m := registerDispatchers(nil, nil, nil, postgres.NewCreativeAssetRepo(nil), nil)
	cont.bindCreativeAssetSharing(m, postgres.NewCreativeAssetRepo(nil))
	rd, ok := m[model.ProviderRedditAds].(*dispatch.RedditDispatcher)
	require.True(t, ok)
	assert.True(t, rd.CreativeAssetURLsEnabled(), "the Reddit dispatcher must receive the signer")

	// ONE budget, asserted as IDENTITY: every asset-holding dispatcher and the signed-asset
	// route charge the container's reserver. A non-nil check passed while X still charged
	// registerDispatchers' own reserver (#311 review).
	require.NotNil(t, cont.assetReserver)
	md, ok := m[model.ProviderMetaAds].(*dispatch.MetaDispatcher)
	require.True(t, ok)
	assert.True(t, md.SharesAssetReserver(cont.assetReserver), "Meta must charge the shared reserver")
	msd, ok := m[model.ProviderMicrosoftAds].(*dispatch.MicrosoftDispatcher)
	require.True(t, ok)
	assert.True(t, msd.SharesAssetReserver(cont.assetReserver), "Microsoft must charge the shared reserver")
	td, ok := m[model.ProviderTwitterAds].(*dispatch.TwitterDispatcher)
	require.True(t, ok)
	assert.True(t, td.SharesAssetReserver(cont.assetReserver), "X must charge the shared reserver")
	ld, ok := m[model.ProviderLinkedInAds].(*dispatch.LinkedInDispatcher)
	require.True(t, ok)
	assert.True(t, ld.SharesAssetReserver(cont.assetReserver), "LinkedIn must charge the shared reserver")
	gd, ok := m[model.ProviderGoogleAds].(*dispatch.GoogleAdsDispatcher)
	require.True(t, ok)
	assert.True(t, gd.SharesAssetReserver(cont.assetReserver), "Google must charge the shared reserver")
	hd, ok := m[model.ProviderHubSpot].(*dispatch.HubSpotDispatcher)
	require.True(t, ok)
	assert.True(t, hd.SharesAssetReserver(cont.assetReserver), "HubSpot must charge the shared reserver")
	assert.True(t, cont.SignedAssets.UsesBudget(cont.assetReserver), "the signed-asset route must charge the shared reserver")

	unbound := registerDispatchers(nil, nil, nil, nil, nil)
	cont.bindCreativeAssetSharing(unbound, nil)
	ru, ok := unbound[model.ProviderRedditAds].(*dispatch.RedditDispatcher)
	require.True(t, ok)
	assert.False(t, ru.CreativeAssetURLsEnabled(), "a nil store must leave the Reddit path unbound, not bound to a typed nil")
}

// TestBindCreativeAssetSharing_LinkedInSharesTheContainerReserver: the LinkedIn dispatcher holds
// asset bytes too (variants[].imageAssetId), so it must charge the container's ONE reserver —
// the one the signed-asset route charges — not the per-call reserver registerDispatchers built.
// Identity, not mere presence: AssetReserverIsSet is true for either budget.
func TestBindCreativeAssetSharing_LinkedInSharesTheContainerReserver(t *testing.T) {
	cont, err := NewContainer(&config.Config{Host: "*", Port: "8080"})
	require.NoError(t, err)
	require.NotNil(t, cont.assetReserver)

	m := registerDispatchers(nil, nil, nil, postgres.NewCreativeAssetRepo(nil), nil)
	ld, ok := m[model.ProviderLinkedInAds].(*dispatch.LinkedInDispatcher)
	require.True(t, ok)
	require.False(t, ld.SharesAssetReserver(cont.assetReserver), "premise: registerDispatchers binds its own reserver")

	cont.bindCreativeAssetSharing(m, postgres.NewCreativeAssetRepo(nil))
	assert.True(t, ld.SharesAssetReserver(cont.assetReserver),
		"bindCreativeAssetSharing must re-point the LinkedIn dispatcher at the container's shared reserver")
}

// TestBindCreativeAssetSharing_GoogleSharesTheContainerReserver: Google is the newest and the
// heaviest asset holder — many creative image slots, each of which may name a stored asset — so
// it is the one dispatcher whose omission from bindCreativeAssetSharing would cost the most. Same
// identity assertion as LinkedIn's, for the same reason: AssetReserverIsSet is true for either
// budget, so only identity distinguishes the container's reserver from registerDispatchers' own.
func TestBindCreativeAssetSharing_GoogleSharesTheContainerReserver(t *testing.T) {
	cont, err := NewContainer(&config.Config{Host: "*", Port: "8080"})
	require.NoError(t, err)
	require.NotNil(t, cont.assetReserver)

	m := registerDispatchers(nil, nil, nil, postgres.NewCreativeAssetRepo(nil), nil)
	gd, ok := m[model.ProviderGoogleAds].(*dispatch.GoogleAdsDispatcher)
	require.True(t, ok)
	require.False(t, gd.SharesAssetReserver(cont.assetReserver), "premise: registerDispatchers binds its own reserver")

	cont.bindCreativeAssetSharing(m, postgres.NewCreativeAssetRepo(nil))
	assert.True(t, gd.SharesAssetReserver(cont.assetReserver),
		"bindCreativeAssetSharing must re-point the Google dispatcher at the container's shared reserver")
}

// registerDispatchers must hand the Google dispatcher the asset STORE as well as the reserver —
// without it every asset-backed Google slot is refused as "not configured", which is a refusal
// before spend rather than a crash, and therefore silent in every other test.
func TestRegisterDispatchers_GoogleGetsTheCreativeAssetStore(t *testing.T) {
	bound := registerDispatchers(nil, nil, nil, postgres.NewCreativeAssetRepo(nil), nil)
	gd, ok := bound[model.ProviderGoogleAds].(*dispatch.GoogleAdsDispatcher)
	require.True(t, ok)
	assert.True(t, gd.CreativeAssetRepoIsSet(), "the Google dispatcher must receive the creative asset store")

	// The concrete-pointer guard: a nil *postgres.CreativeAssetRepo must leave the field unbound,
	// not bound to a non-nil interface holding a nil pointer.
	unbound := registerDispatchers(nil, nil, nil, nil, nil)
	gu, ok := unbound[model.ProviderGoogleAds].(*dispatch.GoogleAdsDispatcher)
	require.True(t, ok)
	assert.False(t, gu.CreativeAssetRepoIsSet(), "a nil store must leave the Google path unbound, not bound to a typed nil")
}

// Both live paths — the fast path and the cold-start retry — must call
// bindCreativeAssetSharing, or a pod that cold-started would serve no signed assets and refuse
// every Reddit imageAssetId, with nothing failing at startup.
func TestBindCreativeAssetSharingCalledOnBothLivePaths(t *testing.T) {
	src, err := os.ReadFile("container.go")
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(string(src), "c.bindCreativeAssetSharing(dispatchers,"),
		"bindCreativeAssetSharing must be called once in wireLiveBackends and once in retryDatabaseInit")
}
