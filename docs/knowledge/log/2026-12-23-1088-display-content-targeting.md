# 2026-12-23 — Display placement, topic and keyword targeting behind a flag (#1088)

**Update** — C25: a Display create can target placements (`displayPlacements`, bare domains),
topics (`displayTopics`, `topicConstants/{id}`) and contextual keywords (`displayKeywords`, sent
BROAD) as positive criteria on its single ad group, while
`GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED` is exactly `"true"` (default off). The ad group's
targeting setting restricts on each kind present. Refused off Display and beside
`displayAdGroups`; a domain both targeted and excluded is refused. The Display resume matches the
new criteria. Not probed; the probe is listed on #1088. Concepts updated:
`code/internal-platform-googleads.md`, `code/internal-dispatch.md`, `kubernetes/deployment.md`.
