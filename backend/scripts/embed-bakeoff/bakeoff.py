#!/usr/bin/env python3
"""Embedding-model bake-off for Findo (issue #23, part C).

Starts llama-server for each candidate GGUF (the same way the installer will
run the model service), embeds a retrieval benchmark through its OpenAI-style
/v1/embeddings endpoint, and reports for each model:

  * retrieval quality: nDCG@10 and recall@10/@50 for BM25 alone (a stand-in
    for Postgres ts_rank_cd), the model alone, and the two fused by RRF
    (k=60), which is what /search will do
  * throughput (chunks/s, which sets how long a first index of a NAS takes),
    vector size, server resident memory, and model load time

Needs numpy. Datasets are BEIR-style folders (corpus.jsonl, queries.jsonl,
qrels/test.tsv); see fetch.sh. Use --server-url to benchmark an
already-running server instead of launching one (also how the stub is used to
check this script itself).
"""
import argparse, json, math, os, re, subprocess, sys, time, urllib.request
from collections import Counter

import numpy as np

# Query/document prefixes each model was trained with. Wrong or missing
# prefixes cost real quality, so they are part of the candidate.
MODELS = {
    "bge-small-en-v1.5": dict(
        file="bge-small-en-v1.5-q8_0.gguf",
        q="Represent this sentence for searching relevant passages: ", d=""),
    "bge-base-en-v1.5": dict(
        file="bge-base-en-v1.5-q8_0.gguf",
        q="Represent this sentence for searching relevant passages: ", d=""),
    "nomic-embed-text-v1.5": dict(
        file="nomic-embed-text-v1.5.Q8_0.gguf",
        q="search_query: ", d="search_document: "),
    "embeddinggemma-300M": dict(
        file="embeddinggemma-300M-Q8_0.gguf",
        q="task: search result | query: ", d="title: none | text: "),
    "Qwen3-Embedding-0.6B": dict(
        file="Qwen3-Embedding-0.6B-Q8_0.gguf",
        q="Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery:", d=""),
}

MAX_DOC_CHARS = 1500  # one Findo chunk (~1500 bytes); fits 512-token models almost always
BATCH = 8


def load(dataset):
    corpus = {}
    for line in open(os.path.join(dataset, "corpus.jsonl")):
        r = json.loads(line)
        corpus[r["_id"]] = ((r.get("title") or "") + ". " + (r.get("text") or "")).strip()[:MAX_DOC_CHARS]
    queries = {}
    for line in open(os.path.join(dataset, "queries.jsonl")):
        r = json.loads(line)
        queries[r["_id"]] = r["text"]
    qrels = {}
    for i, line in enumerate(open(os.path.join(dataset, "qrels", "test.tsv"))):
        if i == 0:
            continue
        q, d, s = line.rstrip("\n").split("\t")
        if int(s) > 0 and q in queries and d in corpus:
            qrels.setdefault(q, set()).add(d)
    queries = {q: t for q, t in queries.items() if q in qrels}
    return corpus, queries, qrels


class BM25:
    def __init__(self, docs, k1=1.2, b=0.75):
        self.ids = list(docs)
        self.tok = [self.tokens(docs[i]) for i in self.ids]
        self.k1, self.b = k1, b
        self.avg = sum(len(t) for t in self.tok) / len(self.tok)
        self.tf = [Counter(t) for t in self.tok]
        df = Counter(w for t in self.tok for w in set(t))
        n = len(self.tok)
        self.idf = {w: math.log(1 + (n - c + .5) / (c + .5)) for w, c in df.items()}
        self.inv = {}
        for j, tf in enumerate(self.tf):
            for w in tf:
                self.inv.setdefault(w, []).append(j)

    @staticmethod
    def tokens(s):
        return re.findall(r"[a-z0-9]+", s.lower())

    def rank(self, q, k):
        score = Counter()
        for w in set(self.tokens(q)):
            for j in self.inv.get(w, ()):
                f = self.tf[j][w]
                score[j] += self.idf[w] * f * (self.k1 + 1) / (
                    f + self.k1 * (1 - self.b + self.b * len(self.tok[j]) / self.avg))
        return [self.ids[j] for j, _ in score.most_common(k)]


def rrf(lists, k=60, top=50, weights=None):
    s = Counter()
    for lst, w in zip(lists, weights or [1.0] * len(lists)):
        for r, d in enumerate(lst):
            s[d] += w / (k + r + 1)
    return [d for d, _ in s.most_common(top)]


def metrics(run, qrels):
    ndcg = r10 = r50 = 0.0
    for q, rel in qrels.items():
        got = run[q]
        dcg = sum(1 / math.log2(i + 2) for i, d in enumerate(got[:10]) if d in rel)
        ideal = sum(1 / math.log2(i + 2) for i in range(min(len(rel), 10)))
        ndcg += dcg / ideal
        r10 += len(rel & set(got[:10])) / len(rel)
        r50 += len(rel & set(got[:50])) / len(rel)
    n = len(qrels)
    return ndcg / n, r10 / n, r50 / n


class TooLong(Exception):
    pass


trimmed = 0  # times a text was cut further to fit a model's context; reported per run


def embed(url, texts):
    req = urllib.request.Request(
        url + "/v1/embeddings",
        data=json.dumps({"input": texts, "model": "m"}).encode(),
        headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=300) as r:
            data = json.load(r)["data"]
    except urllib.error.HTTPError as e:
        body = e.read().decode(errors="replace")
        if "exceed_context_size" in body:
            raise TooLong()
        # llama-server explains a rejection in the body; urllib alone would
        # only say "Bad Request".
        sys.exit(f"{url} answered {e.code}: {body[:500]}\n"
                 f"(first text sent, truncated: {texts[0][:120]!r})")
    data.sort(key=lambda x: x["index"])
    return [x["embedding"] for x in data]


def embed_batch(url, texts):
    """Embeds texts; one that exceeds the model's context is cut by a quarter
    and retried (and counted), since llama-server rejects instead of truncating."""
    global trimmed
    try:
        return embed(url, texts)
    except TooLong:
        if len(texts) > 1:
            return embed_batch(url, texts[:1]) + embed_batch(url, texts[1:])
        trimmed += 1
        return embed_batch(url, [texts[0][:int(len(texts[0]) * 0.75)]])


def embed_all(url, texts):
    out = []
    for i in range(0, len(texts), BATCH):
        out += embed_batch(url, texts[i:i + BATCH])
    m = np.asarray(out, dtype=np.float32)
    return m / np.linalg.norm(m, axis=1, keepdims=True).clip(1e-9)


def rss_mb(pid):
    try:
        return int(subprocess.check_output(["ps", "-o", "rss=", "-p", str(pid)]).split()[0]) / 1024
    except Exception:
        return float("nan")


def start_server(binary, model, port, ngl):
    p = subprocess.Popen(
        [binary, "-m", model, "--embeddings", "--host", "127.0.0.1", "--port", str(port),
         "-c", "8192", "-b", "8192", "-ub", "8192", "-ngl", str(ngl)],
        stdout=subprocess.DEVNULL, stderr=open(f"llama-server-{port}.log", "w"))
    url = f"http://127.0.0.1:{port}"
    t0 = time.time()
    while time.time() - t0 < 180:
        if p.poll() is not None:
            sys.exit(f"llama-server exited early; see llama-server-{port}.log")
        try:
            urllib.request.urlopen(url + "/health", timeout=2)
            return p, url, time.time() - t0
        except Exception:
            time.sleep(0.5)
    p.kill()
    sys.exit("llama-server did not become healthy")


def evaluate(name, spec, url, load_s, pid, corpus, queries, qrels, bm_run, bm_for_rrf):
    global trimmed
    trimmed = 0
    ids = list(corpus)
    t0 = time.time()
    dm = embed_all(url, [spec["d"] + corpus[i] for i in ids])
    dt = time.time() - t0
    qids = list(qrels)
    qm = embed_all(url, [spec["q"] + queries[q] for q in qids])
    dense = {}
    for q, v in zip(qids, qm):
        top = np.argsort(-(dm @ v))[:50]
        dense[q] = [ids[j] for j in top]
    fused = {q: rrf([bm_for_rrf[q], dense[q]]) for q in qids}
    # Equal weights let the weaker ranker drag the stronger one down, so also
    # try weighting the model 2x and 3x (keyword weight stays 1).
    weighted = {w: metrics({q: rrf([bm_for_rrf[q], dense[q]], weights=[1.0, w]) for q in qids}, qrels)
                for w in (2.0, 3.0)}
    return dict(model=name, dim=int(dm.shape[1]), docs=len(ids), load_s=round(load_s, 1),
                chunks_per_s=round(len(ids) / dt, 1), rss_mb=round(rss_mb(pid)) if pid else None, trimmed=trimmed,
                dense=metrics(dense, qrels), rrf=metrics(fused, qrels), rrf_weighted=weighted)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--datasets", nargs="+", required=True, help="BEIR-style folders")
    ap.add_argument("--models-dir", help="folder with the GGUF files")
    ap.add_argument("--only", nargs="*", help="model names to run (default all)")
    ap.add_argument("--llama-server", default="llama-server")
    ap.add_argument("--ngl", type=int, default=99, help="layers on the GPU (Metal); 0 = CPU")
    ap.add_argument("--server-url", help="use this running server instead; names it by --label")
    ap.add_argument("--label", default="external")
    ap.add_argument("--json", help="also write raw results here")
    a = ap.parse_args()

    results = []
    for ds in a.datasets:
        corpus, queries, qrels = load(ds)
        bm = BM25(corpus)
        bm_run = {q: bm.rank(queries[q], 50) for q in qrels}
        print(f"\n## {os.path.basename(ds.rstrip('/'))}: {len(corpus)} docs, {len(qrels)} queries")
        b = metrics(bm_run, qrels)
        print(f"BM25 alone: nDCG@10 {b[0]:.3f}  recall@10 {b[1]:.3f}  recall@50 {b[2]:.3f}")
        runs = [(a.label, dict(q="", d=""), None)] if a.server_url else \
               [(n, s, s["file"]) for n, s in MODELS.items() if not a.only or n in a.only]
        for i, (name, spec, f) in enumerate(runs):
            if a.server_url:
                r = evaluate(name, spec, a.server_url, 0, None, corpus, queries, qrels, bm_run, bm_run)
            else:
                path = os.path.join(a.models_dir, f)
                if not os.path.exists(path):
                    print(f"skip {name}: {path} not found")
                    continue
                p, url, load_s = start_server(a.llama_server, path, 8190 + i, a.ngl)
                try:
                    r = evaluate(name, spec, url, load_s, p.pid, corpus, queries, qrels, bm_run, bm_run)
                finally:
                    p.terminate()
                    p.wait()
            r["dataset"] = os.path.basename(ds.rstrip("/"))
            r["bm25"] = b
            results.append(r)
            print(f"{name:24} dim {r['dim']:5}  dense nDCG@10 {r['dense'][0]:.3f} r@10 {r['dense'][1]:.3f} "
                  f"| RRF nDCG@10 {r['rrf'][0]:.3f} r@10 {r['rrf'][1]:.3f} r@50 {r['rrf'][2]:.3f} "
                  f"| {r['chunks_per_s']:.0f} chunks/s  load {r['load_s']}s  rss {r['rss_mb']} MB"
                  + (f"  ({r['trimmed']} trims to fit the context)" if r["trimmed"] else ""))
            print(f"{'':24} RRF weighted toward the model: "
                  + "   ".join(f"{w:g}x nDCG@10 {m[0]:.3f} r@10 {m[1]:.3f} r@50 {m[2]:.3f}"
                              for w, m in r["rrf_weighted"].items()))
    if a.json:
        json.dump(results, open(a.json, "w"), indent=1)


if __name__ == "__main__":
    main()
