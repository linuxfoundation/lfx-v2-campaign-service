# 2026-12-15 — utm: drop "+" and "&" from the campaign-name utm_term (#790)

**Fix** — `utm.CampaignNameTerm` kept every character of the campaign name, so
`Events | KubeCon + CloudNativeCon NA 2027 | NA` reached Google and LinkedIn final URLs as
`utm_term=events_kubecon-%2B-cloudnativecon-na-2027_na`. Marketing (15 Dec) asked for `+` and `&`
to be left out. Each is now read as a space and folds into the hyphen between its neighbours, so
the term is `events_kubecon-cloudnativecon-na-2027_na`. Campaign names are unchanged. Only
campaigns created after this ships carry the new term; existing ads keep their final URLs.
