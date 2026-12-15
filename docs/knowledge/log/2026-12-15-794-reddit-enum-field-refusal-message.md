# 2026-12-15 — reddit: say why an enum field was refused (#794)

**Update** — A paused prod create with `redditConfig.conversionEvent` = `SIGN_UP` was refused with
`refused fields: optimization_goal` and nothing more, so it is not known whether Reddit wants a
non-PURCHASE goal on the ad group only, needs the pixel to have seen the event, or refuses it
under campaign budget optimization. `safeErrorReason` now also keeps the message of a refused
enum field (`redditEnumErrorFields`), as `<field>: <message>`, when it matches
`redditErrorMessageRe` (words and `.,;: -`, at most 160 characters). Messages of any other field,
and any message with a URL, query, `key=value`, quote or bracket, are still dropped, and
`domain.UpstreamReason` still checks the whole reason's shape. The conversion-event flags stay
off; the next paused probe shows Reddit's reason. See
[internal-platform-reddit](../code/internal-platform-reddit.md).
