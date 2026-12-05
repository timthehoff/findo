#!/bin/sh
# Downloads the benchmark datasets and candidate models into ./data and
# ./models (both gitignored). Public files from Hugging Face; nothing of
# yours is uploaded.
set -eu
cd "$(dirname "$0")"
H=https://huggingface.co
for d in scifact nfcorpus; do
  for f in corpus.jsonl queries.jsonl qrels/test.tsv; do
    mkdir -p "data/$d/$(dirname "$f")"
    [ -s "data/$d/$f" ] || curl -fL -o "data/$d/$f" "$H/datasets/mteb/$d/resolve/main/$f"
  done
done
mkdir -p models
dl() { [ -s "models/$2" ] || curl -fL -o "models/$2" "$H/$1/resolve/main/$2"; }
dl CompendiumLabs/bge-small-en-v1.5-gguf bge-small-en-v1.5-q8_0.gguf
dl CompendiumLabs/bge-base-en-v1.5-gguf bge-base-en-v1.5-q8_0.gguf
dl nomic-ai/nomic-embed-text-v1.5-GGUF nomic-embed-text-v1.5.Q8_0.gguf
dl ggml-org/embeddinggemma-300M-GGUF embeddinggemma-300M-Q8_0.gguf
dl Qwen/Qwen3-Embedding-0.6B-GGUF Qwen3-Embedding-0.6B-Q8_0.gguf
