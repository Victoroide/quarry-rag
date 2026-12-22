# Routing calibration

With the evidence routing policy, a profile must match the embedding provider, configured model and vector dimensions. A supplied file replaces the embedded profile set. Its root contains `schema_version: 1` and a non-empty `profiles` array, and an invalid file fails startup when evidence routing is active. Each entry in `profiles` contains:

- a version string
- `provider`: `bedrock`, `openai` or `offline`
- `model`: the configured model (use `fake` with `offline`)
- `dimensions`: integer vector dimensions
- `metric: "cosine"`
- `margin`: numeric score margin

OpenAI-compatible profiles also need `endpoint_sha256`, the lowercase hexadecimal SHA-256 of the address that embeddings are sent to (`OPENAI_EMBEDDING_BASE_URL`, otherwise `OPENAI_BASE_URL`) after removing trailing slashes, and `model_revision`, the operator's immutable model revision label. Set `ROUTING_EMBEDDING_REVISION` to the same revision. If either deployment identifier is missing or differs, automatic evidence routing uses `GLOBAL`. Include each full profile identity once.

The [published replay profiles](../internal/config/routing_profiles.json) use the replay-only provider and the versioned `quarry-char3-bow-v1` model at 256 and 1024 dimensions. Deployed models need a matching operator-supplied profile for automatic `LOCAL`. Fit it on representative scoped documents. A margin override applies only to a matching profile.

The [replay corpus](../internal/pipeline/testdata/routing_eval.json) pins the document text, stored 120-character previews, query pairs, fact labels, chunk settings and search limits. Tests check the raw manifest digest and golden embedding outputs. A model change requires a new version and a fresh development fit. The routing algorithm sees only query text and scoped candidates. The scorer checks required-document recall and validates that every labeled fact occurs in its source.

Development and evaluation use disjoint document IDs. The development fit sweeps margins from 0 to 0.40 in 0.01 steps, excludes settings with over two percentage points of single-document recall loss, and ranks the remaining settings in order by:

1. ambiguous recall
2. false-LOCAL rate
3. single-document LOCAL rate

It takes the middle margin among tied settings.

The release gate compares 13 single-document and 13 multi-document pairs with two equivalent forms each. It requires:

- at most two percentage points of single-document recall loss
- a positive lower bound for ambiguous recall gain
- a positive lower bound for false-LOCAL reduction

The baseline is the name rule that the default policy used when the margins were fitted. The current default policy is checked separately.

The paired 95% intervals use 10,000 bootstrap draws with a fixed seed and keep overlapping required documents in the same cluster. A separate always-GLOBAL control distinguishes the focused named-document requirement from those metrics. A skipped empty scope, executed empty probes and verified negative preview matches are counted separately. Replay measures local retrieval behavior with synthetic documents and lexical embeddings.
