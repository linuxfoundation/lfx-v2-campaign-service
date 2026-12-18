# 2026-12-17 — cs#800: Reddit single-entity calls move to the top-level paths

**Fix** — Every Reddit single-entity read and write addressed `/ad_accounts/{account}/{entity}/{id}`;
Reddit Ads API v3 serves one campaign, ad group or ad only at the top level (`/campaigns/{id}`,
`/ad_groups/{id}`, `/ads/{id}`), and the settings read 404'd in prod on 15 Dec. The settings,
budget, bid, keyword-targeting and adoption reads, the budget and bid writes, and the status
toggle (pause/resume, which since cs#806 walks every ad group) now use the top-level paths;
collection create and list stay account-scoped. Because the path no longer names the account,
each read refuses an entity whose `ad_account_id` is not the connection's (another account or
none), and each write reads the entity first and sends nothing unless it is the connection's — a
failed ownership read is a definite failure, never unconfirmed. Dispatchers map a reported
foreign account to the same 409s as before. See `code/internal-platform-reddit.md`
§ Single-entity paths and the account check (cs#800). Not yet exercised against the live API.
