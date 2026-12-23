# 2026-12-23 — Meta learning phase on the ad set read (#993)

**Update** — `list-meta-ad-sets` returns an optional `learning_phase` per ad set: `status` (LEARNING, SUCCESS or FAIL)
and `conversions` since the last significant edit, from `learning_stage_info` in the listing it already requests. It is
absent when Meta sends none or the status cannot be read. The shape is from Meta's v27.0 reference and not verified
live. See [internal/platform/meta](../code/internal-platform-meta.md).
