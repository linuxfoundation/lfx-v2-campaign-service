# 2026-12-23 — LinkedIn audience forecast: trailing delimiter (#985)

**Fix** — PR review of cs#992. The forecast's strict body decoder checked for trailing data with
`json.Decoder.More`, which reports false before a stray `]` or `}`, so a body ending `}]` (or
`}]{"unknown":1}`) passed. It now requires the next token to be `io.EOF`. See
[internal/middleware](../code/internal-middleware.md).
