---
type: "Go Package"
title: "internal/platform/conversiondata"
description: "The checks both Conversions API sends (Meta #1211, Reddit #1213) share, and Reddit customer lists (#1214) use for their hashes: a contact detail must be a SHA-256 hash, a page address must carry no query, fragment, login or @, and a visitor's IP address must be public. No error holds a value."
resource: "internal/platform/conversiondata"
tags:
  - platform-client
  - conversions
  - go-package
timestamp: "2026-12-29T00:00:00Z"
---

# internal/platform/conversiondata

What must hold before a detail about a person leaves this service, in one place so the Meta and Reddit clients cannot
drift apart:

- `CheckHash`: 64 lower-case hex characters, and not the hash of an empty text (`EmptyHash`). Its error is a rule to put
  after the field's name; it never holds the value, which may be a plain email address.
- `ValidSourceURL`: an http or https address of up to `SourceURLMax` characters without a query, fragment, login or `@`,
  also when encoded in the path. Any of those can hold a personal detail or a token.
- `ValidVisitorIP`: a public IPv4 or IPv6 address without a zone, so a proxy's private address is not sent as the visitor's.

Used by [internal/platform/meta](internal-platform-meta.md) and [internal/platform/reddit](internal-platform-reddit.md).
