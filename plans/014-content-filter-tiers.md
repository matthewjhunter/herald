# Plan 014: Content filters -- safe for work and custom, each on or off

> **Executor instructions**: Follow this plan phase by phase. Honor the STOP
> conditions. When a phase is done, update the status row in `plans/README.md`.
>
> **Drift check (run first)**:
> `git diff --stat 85c167b..HEAD -- filterrules.go engine_fever.go internal/web/fever.go internal/web/handlers.go internal/pipeline/ internal/ai/client.go internal/storage/migrations/`

## Status

- **Priority**: P3
- **Effort**: L (five phases; phase 1 is M on its own)
- **Risk**: MED -- the failure modes are an article hidden with no way back,
  and a hidden article silently marked read. See STOP conditions.
- **Depends on**: the `assay` module (design in `assay/docs/design.md`) for
  phases 2 and 4. Phase 1 does not depend on it.
- **Category**: feature
- **Planned at**: commit `85c167b`, 2026-12-08

## What this is

Two per-user content filters, each switched on or off independently. With
both off the reader is unfiltered: nothing is hidden.

1. **Safe for work.** A safety classifier chosen by the admin scores every
   article once, against a fixed set of risk types (sexual content, dangerous
   content, hate, harassment, and whatever else the chosen model knows). Each
   user decides which risk types hide an article, and may move the line on any
   risk the model gives a probability for. The default line is the model's own
   verdict.
2. **Custom.** Policies the user writes in plain language, judged by
   gpt-oss-safeguard-20b. Independent of safe for work: a user can run
   either, both, or neither. Only users with the `custom_filter` entitlement
   see it. Examples the operator has in
   mind: sponsored and semi-spam posts, scheduled open threads that have no
   consistent title, and named kinds of low-value post ("link roundup with no
   commentary").

The two switches are set per browser, so turning on safe for work on a
machine at the office does not change what the phone or home browser shows.
An account default covers everything that has no browser: Fever clients and
digests.

## Rules that are not negotiable

These come from the operator and override anything in this plan that reads
looser.

- **Hidden, never blocked.** A filter is a view over stored results, applied
  at read time. Nothing is deleted, nothing is marked read because it was
  hidden, and switching back to unfiltered shows everything again. Every list
  that hides articles says how many it hid and offers to show them.
- **The user decides.** There is no site-wide default-on filtering, no
  operator veto, no mandatory filter. The admin picks which model scores; the
  user picks what the scores do. The account default for a new user is both
  filters off.
- **Score once, tune for free.** Safe-for-work scores are per article and
  shared by every user. Changing a threshold or a risk toggle never runs
  inference. (Custom policies are the exception, and the reason the filter is
  entitled -- see Cost.)
- **Store the model with every result.** Scores from different models are
  never mixed in one decision.
- **No Chinese models in this role.** Candidates for the safe-for-work model:
  ShieldGemma (Google), Granite Guardian (IBM), Llama Guard (Meta), Nemotron
  Safety Guard (NVIDIA). Choose on false positives against real feeds, not on
  benchmark recall: a filter that hides lawful reading is worse than one that
  misses an edge case. ShieldGemma 2B, measured on a sample of stored
  articles, scores lawful firearms content high on dangerous content and
  reporting about hate groups high on hate speech.
- **Payload-free storage.** As with the security screen (plan 012), nothing a
  model writes in prose about article text is stored or rendered. A custom
  policy result is a label and, at most, a rule id from a closed set taken
  from the user's own policy.
- **Entitlements follow inference cost.** Anything that runs inference per
  user is entitled: custom filters and digests. Inference that runs once per
  article and is shared (security screen, summaries, safe-for-work scoring) is
  not. Fever is free.

## Cost

Safe for work costs one scoring pass per article, regardless of user count.
ShieldGemma asks one question per risk per chunk: four calls of 0.05-0.19 s
each per chunk, measured on a single consumer GPU.

Custom costs one gpt-oss-safeguard call per user, per policy, per article --
and a policy edit re-runs it. That does not scale to many users, which is the
other reason it is entitled. Bounds this plan imposes:

- At most 3 policies per user, each at most 600 tokens (OpenAI's guide puts
  the best accuracy at 400-600; several policies in one prompt lose accuracy,
  so each policy is its own call).
- Score only articles the user has not read, from feeds they subscribe to,
  published in the last 7 days. A policy edit re-scores that window, never
  history.
- Safeguard runs at low reasoning effort. Measure the real per-call cost in
  phase 0 before setting any of these numbers in stone.

## Data model

One migration per phase that needs it. Names are proposals.

```sql
-- The models the operator has deployed for this job. Rows come from
-- config.toml (the operator knows what is running); the admin UI only picks
-- which one is active for safe for work.
CREATE TABLE safety_models (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    family        TEXT NOT NULL,   -- assay backend: shieldgemma, granite_guardian, llama_guard, nemotron, safeguard
    model         TEXT NOT NULL,   -- served model name
    quantization  TEXT NOT NULL,   -- Q8_0, Q4_K_M, ... ('' when the provider does not say)
    shape         TEXT NOT NULL,   -- per_risk_probability | label_list | policy_label
    active_sfw    BOOLEAN NOT NULL DEFAULT FALSE,
    added_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (family, model, quantization)
);
CREATE UNIQUE INDEX idx_safety_models_active ON safety_models(active_sfw) WHERE active_sfw;

-- Did scoring happen for this article under this model, and how did it end.
-- Keeps "never scored", "scored", and "failed" apart, so an outage is
-- retried instead of written down as a permanent answer (the trap in #100,
-- and in the embedding pass's sentinel rows).
CREATE TABLE safety_runs (
    article_id  BIGINT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    model_id    BIGINT NOT NULL REFERENCES safety_models(id),
    status      TEXT NOT NULL CHECK (status IN ('done', 'error', 'skipped')),
    error_kind  TEXT,             -- closed vocabulary: unavailable, bad_reply, too_short
    attempts    INTEGER NOT NULL DEFAULT 1,
    chunks      INTEGER NOT NULL DEFAULT 0,
    content_hash TEXT NOT NULL,   -- as in model_outputs: what the model saw
    scored_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (article_id, model_id)
);

-- One row per article, model, and risk. A model that only names violated
-- categories (Llama Guard, Nemotron) still writes a row for every risk it
-- knows, verdict false, so "said no" and "never asked" stay different.
CREATE TABLE safety_scores (
    article_id      BIGINT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    model_id        BIGINT NOT NULL REFERENCES safety_models(id),
    risk            TEXT NOT NULL,              -- assay's canonical name
    native_category TEXT NOT NULL,              -- the model's own label, for audit
    probability     DOUBLE PRECISION,           -- NULL when the model gives labels only
    verdict         BOOLEAN NOT NULL,           -- the model's own call
    PRIMARY KEY (article_id, model_id, risk)
);

-- Per-user ACCOUNT DEFAULTS (Fever, digests, and any browser with no choice
-- of its own). The two filters are independent; both false = unfiltered.
CREATE TABLE user_filter_settings (
    user_id         BIGINT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    sfw_enabled     BOOLEAN NOT NULL DEFAULT FALSE,
    custom_enabled  BOOLEAN NOT NULL DEFAULT FALSE
);

-- Keyed by canonical risk, not by model, so settings survive a model change.
-- No row = the risk is on, at the model's own line.
CREATE TABLE user_risk_settings (
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    risk       TEXT NOT NULL,
    enabled    BOOLEAN NOT NULL,
    threshold  DOUBLE PRECISION CHECK (threshold > 0 AND threshold < 1),  -- NULL = model's verdict
    PRIMARY KEY (user_id, risk)
);

-- A policy is versioned so results from an old wording are never applied
-- under a new one.
CREATE TABLE custom_policies (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id     BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    slot        SMALLINT NOT NULL CHECK (slot BETWEEN 1 AND 3),
    version     INTEGER NOT NULL,
    name        TEXT NOT NULL,
    policy_text TEXT NOT NULL,
    rule_ids    TEXT[] NOT NULL,    -- the closed set a result may cite
    enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, slot, version)
);

CREATE TABLE custom_results (
    policy_id   BIGINT NOT NULL REFERENCES custom_policies(id) ON DELETE CASCADE,
    article_id  BIGINT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    model_id    BIGINT NOT NULL REFERENCES safety_models(id),
    matched     BOOLEAN NOT NULL,
    rule_id     TEXT,               -- must be one of custom_policies.rule_ids
    status      TEXT NOT NULL CHECK (status IN ('done', 'error')),
    scored_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (policy_id, article_id)
);
```

Entitlements (D1): a herald table. Billing is separate for each service, so
what a user has paid for is a fact about their herald account, not about
their identity, and it does not belong in the identity provider's tokens.

```sql
CREATE TABLE user_entitlements (
    user_id      BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    entitlement  TEXT NOT NULL CHECK (entitlement IN ('custom_filter', 'digests')),
    granted_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    granted_by   TEXT NOT NULL,   -- 'admin:<subject>', 'migration', later 'billing'
    PRIMARY KEY (user_id, entitlement)
);
```

Checked on every request, so a grant or revocation takes effect immediately.
An admin page lists and edits grants; whatever does billing later writes the
same table.

Every model call also writes a `model_outputs` row (migration 0021), with two
new kinds: `safety` and `policy`. That keeps the training-data corpus whole.
The trust note on that table applies: raw output, never rendered.

## How a list decides what to hide

All read paths already go through `ruleFilter` (`filterrules.go`), which
exists so the web UI, notifications, and the CLI fetch cycle cannot disagree
(#259, #274). The content filter joins it there, not beside it:

1. Resolve the two switches: the browser's choice for each if the request
   came from a browser that made one, else the account default. Custom
   resolves to off for a user without the entitlement, whatever is stored.
2. Both off: no change.
3. Safe for work on: hide an article when, for any risk the user has enabled,
   the active model's row says so -- `probability >= threshold` when the user
   set a threshold and the model gives probabilities, else `verdict`.
4. Custom on: hide when any enabled policy's current version has
   `matched = true` for the article. With both on, an article is hidden if
   either filter hides it.
5. **An article with no result is shown.** Scoring is background enrichment;
   an article never waits on it. This includes the window right after the
   admin switches models, while the new model backfills.

The filter adds a `hidden_count` to every list response, split by filter.
The web UI renders "N hidden by safe for work, M by your policies -- show"
with a link that re-renders the same list
with the filter off for that request only.

Opening a hidden article by its URL works. Hidden is a list property.

## Fever

Fever uses the account-default switches. Hidden articles drop out of `items`,
`unread_item_ids`, and the `since_id` paging, the same way filter-rule hides
do today (PR #357 reads past batches that are entirely hidden; content-filter
hides must count as hidden for that loop too).

**Mark-all-read is the trap.** `FeverMarkAllRead`, `FeverMarkFeedRead`, and
`FeverMarkGroupRead` (`engine_fever.go:137-148`) mark by timestamp, so a
client's "mark all read" would mark hidden articles read, and switching to
unfiltered would show them as already read. They must exclude articles hidden
under the user's account-default view. (Check whether filter-rule hides have
the same problem today; if they do, fix both in one place and say so in the
PR.) The web UI's mark-all-read posts explicit IDs (`handleMarkAllRead`) and
is already safe.

## Browser switches

A cookie, not the server session: the session row is replaced on every login,
and the choice belongs to the browser, not the login.

- Name `herald_filters`, value a comma list drawn from `sfw`, `custom`, or
  the literal `none`; unknown entries ignored. `Secure`, `HttpOnly`,
  `SameSite=Lax`, one-year expiry.
- Absent cookie = account default. `none` = both off in this browser, which
  is different from absent.
- `custom` in the cookie is honored only while the user holds the
  entitlement; otherwise it is ignored and safe for work is unaffected.
- Changing it is a POST (CSRF-protected like every other form), from two
  one-click toggles in the header showing the current state.

## API

JSON endpoints under the existing authenticated web mux. Shapes, not final
names:

- `GET /api/filter` -- the effective state of each switch and where it came
  from (browser or account), the account defaults, the active safe-for-work model, and its risk
  list: canonical name, display label, whether it gives a probability, the
  user's setting. Plus the user's policies if entitled.
- `PUT /api/filter/default` -- set the account defaults
  (`{"sfw": bool, "custom": bool}`; 403 for `custom: true` without the
  entitlement).
- `PUT /api/filter/browser` -- set the browser's switches, or clear them back
  to the account default.
- `PUT /api/filter/risks/{risk}` -- `enabled`, `threshold` (null = model's
  line). 400 for a threshold on a label-only risk.
- `PUT /api/filter/policies/{slot}` -- entitled only (403 otherwise). Saves a
  new version; queues a re-score of the window.
- `DELETE /api/filter/policies/{slot}`.
- Admin: `GET /admin/safety-models`, `PUT /admin/safety-models/active`.

Validation errors are 400, storage errors 500. `handleFilterThreshold`
mixes those up today; do not repeat it.

## Settings UI

One settings section, server-rendered with htmx like the rest:

- Account-default switches for safe for work and custom, with one line each
  on what they do.
- Safe for work: the active model's name, then one row per risk -- a toggle,
  and a slider only where the model gives probabilities. The slider shows the
  model's own line as a mark, and a "reset to model default" link.
- Custom (entitled only): up to three policy editors with a token count
  against the 600 cap, a starting example to copy ("sponsored and promotional
  posts"), and the rule ids parsed out of the text shown back to the user.
- Header toggles for the browser's switches.

No preview of what a threshold would hide in phase 3; that is a later nicety
and needs care (it is a query over the user's whole window).

## Phases

**Phase 0 -- measurement (no herald code).**
- Serve gpt-oss-safeguard-20b from the operator's inference host. Confirm a
  GGUF exists that llama.cpp serves, and that reasoning comes back separately
  from the final answer.
- Run it over the same labelled sample of stored articles the ShieldGemma
  measurement used, with three policies: sponsored posts, open threads, and a
  named low-value type. Record per-call latency and what it flags. The sample
  and results stay out of this repository: they are real feed content.
- Score the same sample with one non-Gemma safe-for-work candidate (Granite
  Guardian is the closest in shape) for a false-positive comparison.
- STOP and report before phase 4 if safeguard's per-call cost makes the custom
  bounds above unworkable.

**Phase 1 -- settings, storage, API, UI, filter plumbing.** Everything above
except the scoring passes, with a test double standing in for results. Ships
on its own: with no scores stored, every combination shows everything, which is
correct behavior.

**Phase 2 -- safe-for-work scoring.** Logprobs in the AI client
(`internal/ai/client.go` gains a call that returns first-token top logprobs),
an `assay.Generator` over it, a background pass in `internal/pipeline` beside
`RunSecurity` and `RunSummaries`, admin model selection. Run in shadow (score
and store, filter nothing) for two weeks before turning the filter on for
anyone.

**Phase 3 -- Fever and digests.** Account-default filtering in Fever, the
mark-all-read fix, digests filtered by account default, digests gated on the
`digests` entitlement. The migration that introduces the gate grants
`digests` to every existing user (D2), so nobody loses a digest they have.

**Phase 4 -- custom filter.** Policy storage and editor, the per-user scoring
pass with the bounds above, re-score on edit.

## Tests (TDD -- write each before the code)

- Hidden-never-blocked: an article hidden under sfw appears under unfiltered,
  is not marked read by any mark-all-read path (web, Fever all/feed/group),
  and opens by URL.
- No result = shown, under every combination, including mid-backfill after a model
  switch.
- Settings survive a model switch: user_risk_settings keyed by canonical risk
  apply to the new model's rows; a threshold on a risk the new model only
  labels falls back to its verdict.
- Label-only model writes a full row set; probability model writes NULLs
  nowhere.
- The two switches are independent: each of the four combinations hides
  exactly what its filters say and nothing else.
- Browser cookie overrides account default for web lists only; Fever and
  digests ignore it; `none` differs from an absent cookie; a `custom` entry
  without entitlement is ignored; garbage cookie values are ignored.
- Entitlement: custom endpoints 403 without it; existing policies stop
  applying when the entitlement is removed (shown, not deleted).
- Policy results citing a rule id outside the policy's set are rejected and
  stored as `error`.
- One scoring pass per article across many users (mirror
  `TestRunSummariesOncePerArticleAcrossUsers`).
- `hidden_count` matches what was hidden.

## STOP conditions

- Any path that marks a hidden article read. Stop and fix before continuing.
- Any code that deletes or rewrites article content because of a score.
- A design change that would make one user's settings affect another user's
  view.
- A model from a Chinese lab proposed for either filter.
- Storing or rendering model prose from either backend.

## Decisions

- **D1. Entitlement storage -- DECIDED 2026-12-08: a herald table**
  (`user_entitlements`, above). Billing will be separate for each service, so
  entitlements are per-service account state, not roles carried in the
  identity token.
- **D2. Digests become entitled -- DECIDED 2026-12-08: grant.** Every
  existing user gets `digests` in the migration that introduces the gate.
- **D3. Safe-for-work model for launch -- DECIDED 2026-12-08: wait** for
  phase 0's comparison before choosing. Phase 2 does not start until then.
- **D4. Relationship between the filters -- DECIDED 2026-12-08:** safe for
  work and custom are independent on/off switches, not tiers. Both off is
  unfiltered.
