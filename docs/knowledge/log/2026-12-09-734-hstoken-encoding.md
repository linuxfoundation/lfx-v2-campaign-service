# 2026-12-09 — HubSpot UTM tokens reach paid ad URLs encoded once

**Fix** — Self-serve sends `hsToken` already percent-encoded
(`52245355-Open%20Source%20Summit%20Europe%202027`). LinkedIn, Meta, Reddit and X passed it
through `url.Values.Encode` or `url.QueryEscape`, so `utm_campaign` went out as `%2520` and
HubSpot matched no campaign (#734). Microsoft was fixed in #732. Google does not send the token.

- `utm.HSTokenQueryValue` (moved from the Microsoft client) and `utm.EncodeQuery` write the
  token as sent. The real click URLs and the display copies in Steps use them.
- A URL built without a token is byte for byte unchanged.
- No earlier-URL fallback is needed: none of these four platforms looks an object up by its
  destination URL. Retries match campaigns and ad sets by name, and dark posts, creatives, ads,
  posts and tweets have no lookup.
