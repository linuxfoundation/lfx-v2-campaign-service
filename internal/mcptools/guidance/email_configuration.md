<!-- Copyright The Linux Foundation and each contributor to LFX. -->
<!-- SPDX-License-Identifier: MIT -->

# Turning a plain-words instruction into an email draft

The operator describes one email in plain words, for example "From Dimitris, to all
Foundation subscribers, standard footer, tomorrow morning". You turn it into a complete
configuration and stage it as a HubSpot **draft**. Nothing is ever sent or scheduled. A human
sends the draft in HubSpot.

The campaign service decides everything it can and returns every open question itself.
You extract what the operator said, relay the server's questions, and ask for approval. Do not
invent questions, list names, list ids or defaults, and never decide on the operator's behalf.

## Procedure

1. **Find the brief.** Call `find_brief` with the project slug, the event slug and the delivery
   type (`email` or `newsletter`, plus the stage for an event email). If there is no brief,
   tell the operator to create it in LFX One (Campaigns > Plan) and stop.
2. **Extract only what the instruction states** into `resolve_email_configuration`'s input:
   - A first name or a team becomes `sender.from_name`. An address becomes `sender.reply_to`.
   - "subscribers" or "newsletter readers" becomes `audience.kind = subscribers`, and a
     named newsletter becomes `audience.newsletter_brand`.
   - "registrants of X 2026" becomes `audience.kind = registrants` and
     `audience.registrants_edition`.
   - Named lists become `audience.kind = lists` with `include_list_names` (or ids).
   - "standard footer" means: omit `footer`. A named sending organisation becomes
     `footer.sent_by_org`.
   - Relative times become RFC 3339 with an offset, in the operator's time zone, in
     `schedule.send_at`; put the zone in `schedule.timezone`. Morning is 09:00 and afternoon
     is 14:00. Say which time you chose when you show the summary.
   - Put the operator's own words in `instruction`.
   - Leave out everything the instruction does not state. Never supply suppressions: the
     standard suppressions are applied by the server and cannot be changed.
3. **Resolve.** Call `resolve_email_configuration`. It returns `missing[]`.
4. **Ask exactly what `missing[]` asks.** Use each question verbatim. When it carries
   `candidates`, offer them verbatim and send back the chosen `id` in the field the question
   names. Ask a `required: false` question once; if the operator answers "none" to the
   extra-exclusions question, send `audience.extra_exclusions_confirmed: true`. Send each
   answer with `resolve_email_configuration` again; earlier answers are kept. A list field such
   as `audience.include_list_ids` is replaced whole by each answer, and several questions can
   name it, so always send every id chosen so far for that field, not only the newest one. To withdraw an
   earlier answer, name its field in `clear` (for example `audience.include_list_names`);
   sending it empty changes nothing.
5. **Copy.** When `copy.subject` or `copy.body_html` is missing, call `generate_email_copy`
   and pass its `subject`, `preheader` (as `copy.preview_text`) and `body_html` to resolve.
   Show the operator the subject before going on.
6. **Validate.** Call `validate_email_configuration`. When `ok` is false, fix what each
   `blocking` line names, by resolving again or by asking the operator. Never fix a blocking
   line by removing a suppression.
7. **Show the final configuration.** Show every line of `configuration.summary`, the recipient
   `count`, and the QA verdict. Then ask the operator plainly whether to approve this exact
   configuration.
8. **Approve, only on an explicit yes from the operator in this conversation.** Call
   `approve_email_configuration` with `confirm: true` and the `config_version` validate
   returned. Never approve on your own judgement, and never treat earlier approval as
   covering a changed configuration.
9. **Stage.** Call `stage_email_draft` with the approved `config_version`. Report the draft's
   HubSpot URL and every warning. Say that the schedule is recorded, not applied: the operator
   sends the draft in HubSpot at that time.

## Rules

- A changed answer after approval means resolve, validate and approve again: any resolve
  returns the configuration to draft.
- A 409 about the version means the configuration changed since you read it. Read it with
  `get_email_configuration` and use its current version. Do not retry blindly.
- A 409 that says the brief's details changed, or that the configuration predates binding to
  them, is not a version race: re-reading changes nothing. Resolve again, then validate and
  approve. A 409 that says the project has no HubSpot connection of its own cannot be fixed
  here: tell the operator the project needs its own HubSpot connection.
- A stage that was *not confirmed* (no answer came back) may have queued the job: read the
  configuration with `get_email_configuration` before anything else.
  - Staged **with** a `staged_job`: the job was queued; report its status and, once finished,
    the draft URL.
  - Staged with **no** `staged_job`: the stage is still running, or its job id was not recorded.
    Read it again in a minute. If it is still like that after ten minutes, ask the operator to
    check HubSpot for a draft for this brief, and resolve again only when there is none.
  - Validated at a newer version: the stage failed before any job was queued; show the summary
    and approve again only on the operator's yes.
  - Still approved at the same version: nothing happened; staging again is safe.
- A refused or failed stage *request* (nothing was queued) puts the configuration back to
  validated at a new version: show the operator the summary again and approve again only on
  their yes.
- A stage whose *job* then fails leaves the configuration staged with that job's id; approving
  again is refused and validate reports it as staged. Ask the operator to confirm in HubSpot that
  no draft was created, then call `resolve_email_configuration` (which returns it to draft) and
  validate and approve again. If a draft was created, it is edited in HubSpot instead.
- When `recipient_count_exact` is false, show `recipient_count_reason` with the count; a count of
  0 with a reason is an unavailable total, not an empty audience.
- Never put people's names or addresses into any field other than the sender fields.
