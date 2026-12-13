#!/usr/bin/env python3
"""Train a Capsulad wakeword on a cloud worker without microphone enrollment."""

from __future__ import annotations

import argparse
import hashlib
import importlib.metadata
import os
import random
import re
import signal
import subprocess
import sys
import tempfile
import wave
from pathlib import Path

import build_wakeword_negatives as corpus


ROOT = Path(__file__).resolve().parents[1]
DEFAULT_MODEL = "Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign"
LANGUAGES = dict(zip(
    "zh en ja ko de fr ru pt es it".split(),
    "Chinese English Japanese Korean German French Russian Portuguese Spanish Italian".split(),
))
VOICES = (
    "young adult woman, bright clear alto", "middle-aged man, low resonant baritone",
    "older woman, soft slightly breathy voice", "young adult man, light clear tenor",
    "middle-aged woman, low and warm voice", "older man, gentle slightly rough voice",
    "adult woman, clear higher register", "adult man, medium pitch and warm tone",
)
STYLES = (
    "Speak naturally at a conversational pace.",
    "Speak softly but articulate every syllable.",
    "Say it briskly as if getting someone's attention.",
    "Use a measured pace and relaxed conversational delivery.",
)


def note(message: str) -> None:
    print(f"synthetic-wakeword: {message}", file=sys.stderr, flush=True)


def run(command: list[str | Path], *, cwd: Path = ROOT) -> None:
    # ffmpeg and the corpus builder must not outlive a cancelled cloud job.
    with subprocess.Popen(command, cwd=cwd, stdin=subprocess.DEVNULL, start_new_session=True) as proc:
        try:
            status = proc.wait()
        except KeyboardInterrupt:
            os.killpg(proc.pid, signal.SIGKILL)
            raise
    if status:
        raise subprocess.CalledProcessError(status, command)


def reserve_enrollment(streams: list[dict], seed: int) -> list[dict]:
    """Keep whole files out of CNEG if they are used for enrollment."""
    reserved = []
    for kind in ("noise", "speech"):
        group = []
        for split in sorted(corpus.SPLITS):
            candidates = [s for s in streams if s["kind"] == kind and s["split"] == split]
            retained = 2 if kind == "noise" else 1
            if kind == "noise" and len(candidates) < retained:
                raise corpus.CorpusError(f"need at least two noise files in {split} for CNEG preroll")
            # A corpus noise stream must be warmed with a different noise file.
            count = min(3, len(candidates) // 2, max(0, len(candidates) - retained))
            group.extend(candidates[:count])
        if len(group) < 3:
            raise corpus.CorpusError(
                f"not enough distinct {kind} files for enrollment and CNEG: need three reservable "
                "takes; provide three noise and two speech files per train/tune/test split"
            )
        reserved.extend(group)
    return reserved


def convert(src: Path, dst: Path, *, filters: str | None = None, limit: int | None = None) -> None:
    command = ["ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-i", src,
               "-map", "0:a:0", "-map_metadata", "-1", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le"]
    if filters:
        command.extend(("-af", filters))
    if limit:
        command.extend(("-t", str(limit)))
    run([*command, dst])


def prepare_negatives(args: argparse.Namespace, work: Path, result: Path, exporter: Path) -> tuple[Path, list[dict]]:
    note("reserving independent negative takes and building the warm corpus")
    manifest = args.negatives.resolve()
    sources, streams, by_id = corpus.validate_manifest(corpus.load_json(manifest), manifest.parent)
    reserved = reserve_enrollment(streams, args.seed)
    reserved_ids = {s["id"] for s in reserved}
    receipts = []
    seen_hashes = set()
    for index, stream in enumerate(reserved):
        src = stream["resolved_input"]
        digest = corpus.sha256_file(src)
        if digest in seen_hashes:
            raise corpus.CorpusError(f"duplicate enrollment audio: {stream['id']}")
        seen_hashes.add(digest)
        kind = stream["kind"]
        dest = work / kind / f"{index:04d}-{corpus.safe_stem(stream['id'])}.wav"
        dest.parent.mkdir(exist_ok=True)
        convert(src, dest, limit=8 if kind == "noise" else 4)
        with wave.open(str(dest), "rb") as wav:
            if wav.getnframes() < (16000 if kind == "noise" else 8000):
                raise corpus.CorpusError(f"{stream['id']}: selected {kind} take is too short")
        receipts.append({
            **{k: v for k, v in stream.items() if k != "resolved_input"},
            "source": by_id[stream["source_id"]],
            "source_sha256": digest,
            "wav_sha256": corpus.sha256_file(dest),
        })
    remaining = []
    for stream in streams:
        if stream["id"] not in reserved_ids:
            row = {k: v for k, v in stream.items() if k != "resolved_input"}
            remaining.append({**row, "path": str(stream["resolved_input"])})
    remaining_sources = {s["source_id"] for s in remaining}
    subset = work / "corpus.json"
    corpus.write_json_atomic(subset, {
        "version": corpus.MANIFEST_VERSION,
        "sources": [s for s in sources if s["id"] in remaining_sources],
        "streams": remaining,
    })
    negatives = work / "negatives.bin"
    provenance = result / "negatives.provenance.json.gz"
    run([sys.executable, ROOT / "tools/build_wakeword_negatives.py", "--manifest", subset,
         "--out", negatives, "--provenance", provenance, "--exporter", exporter,
         "--work", work / "corpus-work"])
    audit = corpus.read_json_maybe_gzip(provenance)
    for row in audit["streams"]:
        if row["source_sha256"] in seen_hashes:
            raise corpus.CorpusError(f"{row['id']}: corpus audio duplicates an enrollment take")
    return negatives, receipts


def voice_plan(takes: int, seed: int, language: str) -> list[str]:
    rng = random.Random(seed)
    prompts = []
    # Round-robin timbres instead of spending a small run on one voice family.
    while len(prompts) < takes:
        voices = list(VOICES)
        rng.shuffle(voices)
        for voice in voices[:takes - len(prompts)]:
            prompts.append(f"Native {language} speaker: {voice}. {rng.choice(STYLES)}")
    return prompts


def generate(args: argparse.Namespace, work: Path) -> dict:
    import numpy as np
    import soundfile as sf
    import torch
    from huggingface_hub import snapshot_download
    from qwen_tts import Qwen3TTSModel

    if args.device == "cuda" and not torch.cuda.is_available():
        raise ValueError("CUDA is unavailable; use a CUDA-enabled Vast image or --device cpu")
    location = Path(args.tts_model).expanduser()
    if location.is_dir():
        if args.tts_revision:
            raise ValueError("--tts-revision applies only to a Hugging Face model ID")
        snapshot = location.resolve()
        # Record the actual local weights, including the bundled tokenizer.
        identity = {str(f.relative_to(snapshot)): corpus.sha256_file(f)
                    for f in sorted(snapshot.rglob("*.safetensors"))}
    else:
        snapshot = Path(snapshot_download(repo_id=args.tts_model, revision=args.tts_revision))
        identity = {"hugging_face_commit": snapshot.name}
    lang = LANGUAGES[args.language]
    prompts = voice_plan(args.takes, args.seed, lang)
    torch.manual_seed(args.seed)
    note(f"loading {args.tts_model} on {args.device}")
    tts = Qwen3TTSModel.from_pretrained(
        str(snapshot), device_map="cuda:0" if args.device == "cuda" else "cpu",
        dtype=torch.float16 if args.device == "cuda" else torch.float32,
        attn_implementation="sdpa",
    )
    samples = work / "words"
    samples.mkdir()
    raw = work / "generated.wav"
    receipts = []
    for start in range(0, len(prompts), args.batch_size):
        batch = prompts[start:start + args.batch_size]
        audio, rate = tts.generate_voice_design(text=[args.word] * len(batch), language=lang,
                                               instruct=batch, max_new_tokens=96)
        for index, (pcm, prompt) in enumerate(zip(audio, batch, strict=True), start):
            if pcm.ndim != 1 or not 0.15 * rate <= pcm.size <= 8 * rate or not np.isfinite(pcm).all():
                raise ValueError(f"TTS take {index + 1} is not finite mono speech of usable duration")
            peak = np.max(np.abs(pcm))
            if peak < 0.005:
                raise ValueError(f"TTS take {index + 1} is silent")
            sf.write(raw, pcm * (0.65 / peak), rate, subtype="PCM_16")
            path = samples / f"{index:04d}_word.wav"
            convert(raw, path, filters="adelay=300,apad=pad_dur=0.4")
            receipts.append({"voice_prompt": prompt, "wav_sha256": corpus.sha256_file(path)})
        note(f"generated {len(receipts)}/{args.takes} positive takes")
    return {"model": args.tts_model, **identity, "device": args.device, "language": lang,
            "qwen_tts_version": importlib.metadata.version("qwen-tts"),
            "torch_version": torch.__version__, "batch_size": args.batch_size, "takes": receipts}


def train(args: argparse.Namespace) -> None:
    output = args.output.absolute()
    if output.exists() or output.is_symlink():
        raise ValueError(f"output already exists: {output}; choose a new run directory")
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".wakeword-", dir=output.parent) as temp:
        work = Path(temp)
        result = work / "result"
        result.mkdir()
        note("building native Capsulad tools")
        command = ["go", "build", "-trimpath"]
        if sys.platform == "darwin":
            command.extend(("-ldflags", "-linkmode=external"))
        run([*command, "-o", f"{work}/", "./cmd/wakeword-negatives", "./cmd/waketrain", "./cmd/wakeprobe"])
        negatives, reserved = prepare_negatives(args, work, result, work / "wakeword-negatives")
        synthesis = generate(args, work)
        note("training and evaluating the Capsulad classifier")
        model = result / f"{args.model_id}.json"
        run([work / "waketrain", "-samples", work / "words", "-ambient", work / "noise",
             "-speech", work / "speech", "-negatives", negatives, "-out", model, "-name", args.model_id,
             "-display", args.word, "-language", args.language, "-seed", str(args.seed)])
        # Decode and construct the runtime detector before exposing the artifact.
        run([work / "wakeprobe", "-model", model, "-in", sorted((work / "noise").glob("*.wav"))[0], "-quiet"])
        corpus.write_json_atomic(result / "training-receipt.json", {
            "evaluation_scope": "synthetic positives; not a device or independent-speaker certificate",
            "word": args.word, "language": args.language, "model_id": args.model_id, "seed": args.seed,
            "model_sha256": corpus.sha256_file(model), "negative_manifest_sha256": corpus.sha256_file(args.negatives),
            "synthesis": synthesis, "reserved_negatives": reserved,
        })
        result.rename(output)
    note(f"ready: {output / model.name}")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--word", required=True, help="exact phrase to synthesize and display")
    parser.add_argument("--model-id", required=True, help="Capsulad model ID, e.g. word.marusia")
    parser.add_argument("--language", choices=sorted(LANGUAGES), required=True)
    parser.add_argument("--negatives", required=True, type=Path, help="Capsulad source dataset manifest JSON")
    parser.add_argument("--output", required=True, type=Path, help="new directory for the finished artifact and receipts")
    parser.add_argument("--tts-model", default=DEFAULT_MODEL, help="Qwen3-TTS VoiceDesign Hub ID or local snapshot")
    parser.add_argument("--tts-revision", help="optional Hugging Face commit, branch or tag")
    parser.add_argument("--device", default="cuda", choices=("cuda", "cpu"), help="synthesis device; fitting always uses CPU")
    parser.add_argument("--takes", type=int, default=64, help="number of positive utterances (default: 64)")
    parser.add_argument("--batch-size", type=int, default=4, help="TTS utterances per GPU batch (default: 4)")
    parser.add_argument("--seed", type=int, default=1)
    args = parser.parse_args(argv)
    args.word = args.word.strip()
    if not args.word or not args.word.isprintable():
        parser.error("--word must be a non-empty printable phrase")
    if not re.fullmatch(r"[a-z0-9][a-z0-9._-]{0,63}", args.model_id):
        parser.error("invalid Capsulad --model-id")
    if not 6 <= args.takes <= 1024 or not 1 <= args.batch_size <= 16 or not 0 <= args.seed < 2**64:
        parser.error("require 6–1024 takes, batch size 1–16 and an unsigned 64-bit seed")
    def stop(_signum: int, _frame: object) -> None:
        raise KeyboardInterrupt

    signal.signal(signal.SIGTERM, stop)
    try:
        train(args)
    except KeyboardInterrupt:
        note("interrupted")
        return 130
    except (OSError, ValueError, RuntimeError, ImportError, corpus.CorpusError, subprocess.CalledProcessError) as exc:
        note(f"failed: {exc}")
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
