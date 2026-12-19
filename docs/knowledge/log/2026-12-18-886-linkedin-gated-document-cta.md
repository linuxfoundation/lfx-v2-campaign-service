# 2026-12-18 — LinkedIn gated document: Unlock full document button and the refusal reason (#886)

**Fix** — A gated document create (LinkedIn campaign 944012926) failed with HTTP 400 after its
campaign existed. The creative is the only request a gated document sends differently from an
ungated one, and it carried `leadgenCallToAction.label` REGISTER, where LinkedIn's Document Ads guide
names "Unlock full document" as the Lead Gen CTA. Behind `LINKEDIN_ADS_GATED_DOCUMENT_CTA_ENABLED`
(default `"false"`) a gated document's label is `UNLOCK_FULL_DOCUMENT`. Unproven until one paused
gated create passes. Every refused document step (upload, dark post, creative) now records the call
and LinkedIn's codes and field paths on the Steps (`apiError.UpstreamReason`, never the message);
see [LinkedIn Document Ads](../architecture/linkedin-document-ads.md).
