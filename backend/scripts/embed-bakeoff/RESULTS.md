# Bake-off results and decision (issue #23, part C, step 1)

**Decision: `bge-base-en-v1.5` (768-d, MIT, Q8_0 GGUF), English only.** One
model, pinned by the installer; changing it means re-embedding everything.

Run on the Findo Mac with `llama-server` (Metal), documents cut to 1500
characters (about one chunk). BM25 stands in for Postgres `ts_rank_cd`.
nDCG@10 / recall@10 / recall@50; "dense" is the model alone, "RRF" is BM25 and
the model fused with equal weights.

## SciFact (5,183 docs, 300 queries) — BM25 alone 0.650 / 0.773 / 0.860

| Model | dim | dense nDCG@10 | dense r@10 | RRF nDCG@10 | RRF r@10 | RRF r@50 | chunks/s | RSS |
|---|---|---|---|---|---|---|---|---|
| bge-small-en-v1.5 | 384 | 0.705 | 0.831 | 0.704 | 0.831 | 0.943 | 130 | 169 MB |
| **bge-base-en-v1.5** | 768 | **0.745** | 0.868 | 0.721 | 0.865 | 0.956 | 62 | 260 MB |
| nomic-embed-text-v1.5 | 768 | 0.698 | 0.843 | 0.708 | 0.843 | 0.934 | 55 | 275 MB |
| embeddinggemma-300M | 768 | 0.773 | 0.905 | 0.726 | 0.857 | 0.975 | 52 | 494 MB |
| Qwen3-Embedding-0.6B | 1024 | 0.688 | 0.814 | 0.711 | 0.847 | 0.937 | 18 | 1642 MB |

## NFCorpus (3,633 docs, 323 queries) — BM25 alone 0.301 / 0.149 / 0.208

| Model | dim | dense nDCG@10 | dense r@10 | RRF nDCG@10 | RRF r@10 | RRF r@50 | chunks/s | RSS |
|---|---|---|---|---|---|---|---|---|
| bge-small-en-v1.5 | 384 | 0.346 | 0.164 | 0.355 | 0.170 | 0.259 | 124 | 170 MB |
| **bge-base-en-v1.5** | 768 | **0.372** | 0.178 | 0.365 | 0.177 | 0.283 | 60 | 259 MB |
| nomic-embed-text-v1.5 | 768 | 0.351 | 0.172 | 0.349 | 0.172 | 0.261 | 52 | 276 MB |
| embeddinggemma-300M | 768 | 0.394 | 0.200 | 0.374 | 0.189 | 0.298 | 48 | 492 MB |
| Qwen3-Embedding-0.6B | 1024 | 0.354 | 0.167 | 0.353 | 0.171 | 0.274 | 17 | 1691 MB |

bge trimmed 4 (SciFact) and 2 (NFCorpus) texts to fit its 512-token context;
the others none.

## Why bge-base

- Every model beats BM25 alone; none needs a GPU beyond what Metal gives.
- EmbeddingGemma scored about 0.02-0.03 higher on dense nDCG@10 but is under
  Google's Gemma terms and uses twice the memory; after fusion the gap to
  bge-base is within noise (0.726 vs 0.721, 0.374 vs 0.365). Licensing is kept
  simple, so bge (MIT) wins.
- bge-small is twice as fast and 35% smaller but about 0.04 lower dense.
- Qwen3-0.6B is 3x slower and 6x the memory for no gain (its prefix or
  end-of-text handling may be costing it; not pursued).
- Speed: about 60 chunks/s, so 500,000 chunks is roughly 2.3 hours, once, in
  the background. Memory: about 260 MB resident for the model service.
- 768 dimensions, as in the Postgres spike (about 11 KB per chunk on disk).

## What this means for search (step 5)

Equal-weight RRF **lowered** nDCG@10 for the stronger models (bge-base on
SciFact 0.745 dense -> 0.721 fused) while raising recall@50 (candidates).
Weighting the model more recovers most of it (bge-base, nDCG@10 / r@50):

| | model alone | RRF 1x | RRF 2x | RRF 3x |
|---|---|---|---|---|
| SciFact | 0.745 / n/a | 0.721 / 0.956 | 0.728 / 0.948 | 0.733 / 0.948 |
| NFCorpus | 0.372 / n/a | 0.365 / 0.283 | 0.370 / 0.280 | 0.374 / 0.280 |

Each step helped and the trend had not flattened at 3x. Fused ordering lands
about at the model's own (SciFact still 0.012 below; NFCorpus a tie), so on
these question-style benchmarks the keyword side adds little to ordering. It
is kept for what they under-represent: file names, codes, rare terms, ids.
Step 5 fuses with the model weighted 3x as a named constant; step 6
re-measures against Postgres's real `ts_rank_cd` (probably weaker than the
BM25 used here) and tries higher weights. Name matches stay pinned first
either way.

## Caveats

Scientific and nutrition abstracts are not personal files, so this ranks
models rather than predicting absolute quality. Some models may have seen
parts of these benchmarks in training, so gaps under about 0.02 are ties.
