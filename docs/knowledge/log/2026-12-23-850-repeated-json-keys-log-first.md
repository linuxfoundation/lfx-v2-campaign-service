# 2026-12-23 — Repeated JSON keys on briefs, audiences and audience-builder bodies (cs#850)

**Update** — Phase 1 of cs#850. The briefs, audiences and audience-builder servers decode with
`middleware.DuplicateKeyRequestDecoder`: a JSON body is walked once for a key one object declares
twice (`identityjson.DuplicateKeyPaths`), which `encoding/json` resolves to the last value. Each
such request logs one warning (route, key paths, refused, user agent, principal kind; never values or the principal) and is decoded
as before. `STRICT_JSON_DUPLICATE_KEYS_ENABLED=true` refuses it with a `decode_payload` 400 naming
the path; the chart ships `"false"`, and phase 2 turns it on after a release of logs. See
[internal/middleware](../code/internal-middleware.md).
