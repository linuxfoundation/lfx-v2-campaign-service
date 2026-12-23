# 2026-12-23 — #1029 Meta special ad category at create

**Creation** — `metaConfig.specialAdCategories` (`HOUSING`, `EMPLOYMENT`,
`FINANCIAL_PRODUCTS_SERVICES`) and `metaConfig.specialAdCategoryCountries` are sent as the campaign's
`special_ad_categories` and `special_ad_category_country`, behind
`META_SPECIAL_AD_CATEGORIES_ENABLED` (default off). Until now every campaign was sent an empty list,
which it still is without the fields.

Targeting Meta does not allow for a category is refused before anything is created, and
`update-campaign-targeting` keeps the same rules for a campaign Meta lists in one. The rules are in the
special ad category section of `code/internal-platform-meta.md`.

Source: Meta's Special Ad Category guide. Not verified against a live ad account.
