# 2026-12-19 — Google Search activation sees keywords added after create (#930)

**Fix** — a Search campaign whose create recorded no keyword criterion stayed refused on activate
even after keywords were added to it through the G28 add, which records nothing on the row. With
`GOOGLE_ADS_KEYWORD_ADD_ENABLED` on, that activation now reads the recorded ad groups' live
keywords (read-only GAQL) and passes on an ENABLED one; none is the usual 409, and a failed read
refuses with a 503 and changes nothing. Rows that record keywords, and every case with the flag
off, are unchanged.
