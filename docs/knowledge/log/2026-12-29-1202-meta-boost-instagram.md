# 2026-12-29 — Meta boost of an Instagram post (#1202)

**Update** — `metaConfig.format: "boost"` also takes `boostInstagramMedia`, an existing Instagram post of the account in
`instagramUserId`, behind the new `META_BOOST_INSTAGRAM_ENABLED` (exact `"true"`, chart `"false"`). One read before the first
write proves the account published it, it is a feed post or a reel, and Meta reports it eligible to be boosted. The creative
names it by `source_instagram_media_id`. The field needs `global_marketing_ops`, because nothing ties the post to the
caller's project. Not verified live: the token's permissions, and whether Meta applies the UTM
parameters to an Instagram post. See [Meta Boost Ads](../architecture/meta-boost-ads.md).
