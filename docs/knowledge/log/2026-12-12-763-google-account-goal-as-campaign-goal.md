# 2026-12-12 — Google Ads: use the account goal a conversion pick matches

**Update** — a campaign whose picked conversion actions are exactly one account goal's primary
actions (one category and origin, such as PURCHASE / WEBSITE) now bids toward that goal: its
campaign goal for the pair is made biddable and every other one is taken out of bidding, in one
write. No `LFX | conversion goal | <hash>` custom goal is created for it. Any other pick still
gets a custom goal. The paid-media reviewer picked the account's purchase goal on 11 Dec and
found the campaign on a new LFX goal instead (#763).
