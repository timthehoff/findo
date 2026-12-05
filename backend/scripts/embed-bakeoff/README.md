# Embedding bake-off

Throwaway tooling for choosing the embedding model (issue #23, part C), not
part of the server. It runs each candidate under `llama-server` (how the
installer will run the model service) and scores retrieval on two public
English benchmarks, SciFact and NFCorpus, with BM25 alone, the model alone,
and the two fused by RRF (equal weights, and weighted 2x and 3x toward the model). Results and the decision are in RESULTS.md.

Run it on the Mac that will host Findo: throughput on Metal is half of what it
measures, and a Linux box says nothing about that.

```sh
brew install llama.cpp
python3 -m venv .venv && .venv/bin/pip install numpy
./fetch.sh                      # ~1.3 GB of public model files + datasets
.venv/bin/python bakeoff.py --datasets data/scifact data/nfcorpus \
    --models-dir models --json results.json
```

`--only bge-base-en-v1.5 nomic-embed-text-v1.5` limits the models; `--ngl 0`
forces CPU. `stub_server.py` is a model-free fake endpoint (hashed words) used
to check the script itself: `python3 stub_server.py 8199 &` then
`bakeoff.py --datasets data/scifact --server-url http://127.0.0.1:8199`.

What the numbers are and aren't:

- BM25 stands in for Postgres `ts_rank_cd` (Postgres has no BM25). Its SciFact
  nDCG@10 (0.650 at 1500 characters) is close to the published 0.665, which checks the metric code.
  The real fused ranking is measured in step 6 against Postgres itself.
- These are scientific and nutrition abstracts, not your files. They rank the
  models; they don't predict absolute quality on invoices and notes. Add
  your own query-to-file pairs if a close call needs breaking.
- Docs are cut to 2000 characters, about one Findo chunk.
- Prefixes per model are in `MODELS`. A wrong prefix silently costs quality.
  Qwen3's GGUF may also need an end-of-text token that llama.cpp adds or not
  depending on version: if it scores far below its published numbers, suspect
  that first.
- Everything is Q8_0 (near-lossless). A smaller quant is a later size/speed
  trade.
