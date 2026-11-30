#!/usr/bin/env python3
"""Compare ASR tracks in MediaBrain against the Mediabanken (MB) transcript.

MB text is treated as correct (its timing is approximate), so each model's
track is aligned to it word by word, restricted to the time span MB covers.
See ASR_ERRORS.md for the findings this produced.

  BRAIN_AUTH=user:token ./asr_eval.py fetch assets.txt data/
  ./asr_eval.py report assets.txt data/

assets.txt: one "AS-... name" per line. Standard library only.
"""
import base64
import collections
import difflib
import json
import os
import re
import sys
import urllib.request

BRAIN = os.environ.get("BRAIN_URL", "https://brain.lan.bcc.media/query")
MODELS = ("whisper-cpp-large-v3", "nb-whisper-large", "elevenlabs-scribe-v3")
QUERY = """query($a: ID!) { subtitleTracks(assetId: $a, history: true) {
  id language kind origin source revision export(format: JSON) } }"""
TOK = re.compile(r"[\wæøåÆØÅéèüöä§]+(?:[-'][\wæøåÆØÅ]+)*")
FILLERS = {"ja", "og", "så", "eh", "altså", "jo", "derre", "da", "nei", "det", "i", "at"}


def assets(path):
    return [l.split(None, 1) for l in open(path) if l.strip()]


def fetch(asset_file, out):
    os.makedirs(out, exist_ok=True)
    auth = base64.b64encode(os.environ["BRAIN_AUTH"].encode()).decode()
    for aid, name in assets(asset_file):
        body = json.dumps({"query": QUERY, "variables": {"a": aid}}).encode()
        req = urllib.request.Request(BRAIN, body, {"Content-Type": "application/json", "Authorization": "Basic " + auth})
        data = urllib.request.urlopen(req, timeout=300).read()
        open(os.path.join(out, aid + ".json"), "wb").write(data)
        print(name.strip(), len(data))


def latest_tracks(path):
    tracks = {}
    for t in json.load(open(path))["data"]["subtitleTracks"]:
        if t["source"] not in tracks or t["revision"] > tracks[t["source"]]["revision"]:
            tracks[t["source"]] = t
    return {k: json.loads(v["export"])["segments"] for k, v in tracks.items()}


def words(segs):
    return [(w.lower(), s["start"]) for s in segs for w in TOK.findall(s["text"])]


def has_loop(text, n=4, reps=3):
    w = text.split()
    if len(w) < n * reps:
        return False
    c = collections.Counter(tuple(w[i:i + n]) for i in range(len(w) - n + 1))
    return c.most_common(1)[0][1] >= reps


def category(op, ref, hyp):
    n, m = len(ref), len(hyp)
    if has_loop(" ".join(hyp)):
        return "loop"
    if (op == "delete" and n >= 8) or (op == "replace" and n >= 8 and m < n / 2):
        return "dropped passage"
    if op == "insert" and m >= 8:
        return "long insert (MB reorder/extra)"
    if op in ("insert", "delete") and all(x in FILLERS for x in (hyp or ref)):
        return "filler"
    if op == "replace" and n <= 3 and m <= 3:
        return "substitution"
    return "other"


def report(asset_file, data):
    per_model = collections.defaultdict(collections.Counter)
    ref_words = collections.Counter()
    subs = collections.defaultdict(collections.Counter)
    for aid, name in assets(asset_file):
        tracks = latest_tracks(os.path.join(data, aid + ".json"))
        mb = tracks.get("Mediabanken")
        if not mb:
            print(f"{name.strip()}: no Mediabanken track")
            continue
        t0, t1 = mb[0]["start"] - 90, mb[-1]["end"] + 90
        ref = words(mb)
        for model in MODELS:
            if model not in tracks:
                continue
            hyp = words([s for s in tracks[model] if s["end"] > t0 and s["start"] < t1])
            ops = difflib.SequenceMatcher(None, [w for w, _ in ref], [w for w, _ in hyp], autojunk=False).get_opcodes()
            # ASR text before/after the span MB covers is not an error.
            while ops and ops[0][0] == "insert":
                ops.pop(0)
            while ops and ops[-1][0] == "insert":
                ops.pop()
            errors = 0
            for op, i1, i2, j1, j2 in ops:
                if op == "equal":
                    continue
                r, h = [w for w, _ in ref[i1:i2]], [w for w, _ in hyp[j1:j2]]
                cost = max(len(r), len(h)) if op == "replace" else len(r) + len(h)
                cat = category(op, r, h)
                per_model[model][cat] += cost
                errors += cost
                if cat == "substitution":
                    subs[model][(" ".join(r), " ".join(h))] += 1
            ref_words[model] += len(ref)
            print(f"{name.strip():30} {model:22} words={len(ref):5} WER={100 * errors / len(ref):5.1f}%")
    for model, cats in per_model.items():
        n = ref_words[model]
        print(f"\n{model}: WER {100 * sum(cats.values()) / n:.1f}% over {n} MB words")
        for cat, v in cats.most_common():
            print(f"  {cat:32} {100 * v / n:5.1f} pts")
        print("  top substitutions:", ", ".join(f"{a}→{b} ×{c}" for (a, b), c in subs[model].most_common(30)))


if __name__ == "__main__":
    if len(sys.argv) != 4 or sys.argv[1] not in ("fetch", "report"):
        sys.exit(__doc__)
    {"fetch": fetch, "report": report}[sys.argv[1]](sys.argv[2], sys.argv[3])
