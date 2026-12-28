#!/usr/bin/env python3
"""Fully automatic synthetic wakeword trainer for Capsulad (Vast.ai or local GPU).

Default mode runs end-to-end on Vast.ai from your local machine: give a Vast.ai
API key (``VAST_API_KEY``, ``~/.config/vastai/vast_api_key``, or interactive
prompt) and ``--word``. The script provisions a GPU worker, uploads the needed
Capsulad sources, bootstraps dependencies, downloads license-clean negative
datasets (filtered to exclude the wakeword), synthesizes diverse positives plus
same-voice hard negatives and commands, verifies clips with Whisper ASR, runs
multi-seed native training, downloads the finished model, and destroys the
Vast.ai instance automatically.

Use ``--local`` to execute the training worker directly on the current machine.
"""

from __future__ import annotations

import argparse
import getpass
import hashlib
import importlib.metadata
import io
import json
import math
import os
import random
import re
import shlex
import shutil
import signal
import struct
import subprocess
import sys
import tarfile
import tempfile
import time
import unicodedata
import urllib.error
import urllib.request
import wave
from pathlib import Path

import build_wakeword_negatives as corpus
import fetch_wakeword_corpus as fetcher


ROOT = Path(__file__).resolve().parents[1]
DEFAULT_MODEL = "Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign"
DEFAULT_ASR_MODEL = "small"
DEFAULT_VAST_IMAGE = "pytorch/pytorch:2.5.1-cuda12.4-cudnn9-runtime"
DEFAULT_VAST_API_BASE = "https://console.vast.ai/api/v0"
DEFAULT_GO_VERSION = "1.22.6"

LANGUAGES = dict(zip(
    "zh en ja ko de fr ru pt es it".split(),
    "Chinese English Japanese Korean German French Russian Portuguese Spanish Italian".split(),
))

# Diverse voice timbres across age, gender, pitch, resonance and register so
# synthetic takes do not collapse onto a handful of speaker archetypes.
VOICES = (
    "young adult woman, bright clear alto",
    "middle-aged man, low resonant baritone",
    "older woman, soft slightly breathy voice",
    "young adult man, light clear tenor",
    "middle-aged woman, low and warm voice",
    "older man, gentle slightly rough voice",
    "adult woman, clear higher register",
    "adult man, medium pitch and warm tone",
    "teenage girl, energetic light soprano",
    "teenage boy, slightly husky youthful voice",
    "adult woman, calm crisp news-anchor voice",
    "adult man, deep gravelly bass voice",
    "young woman, quiet soft-spoken voice",
    "young man, brisk clear baritone",
    "middle-aged woman, brisk confident mezzo-soprano",
    "middle-aged man, relaxed nasal tenor",
    "older woman, firm clear contralto",
    "older man, warm storyteller baritone",
    "adult woman, warm slightly husky voice",
    "adult man, bright crisp high tenor",
    "young woman, lively resonant voice",
    "young man, calm deep baritone",
    "middle-aged woman, soft soothing voice",
    "adult man, firm assertive baritone",
)

STYLES = (
    "Speak naturally at a conversational pace.",
    "Speak softly but articulate every syllable.",
    "Say it briskly as if getting someone's attention.",
    "Use a measured pace and relaxed conversational delivery.",
    "Call it out clearly as if speaking across a room.",
    "Speak quietly and gently, slightly breathy.",
    "Say it casually with neutral everyday intonation.",
    "Speak clearly and slightly faster than usual.",
)

PUNCTUATION_VARIANTS = ("{word}", "{word}!", "{word}.")

COMMON_CONFUSABLE_POOL: dict[str, tuple[str, ...]] = {
    "ru": (
        "Алиса", "Маруся", "Салют", "Джарвис", "Сири", "Капсула", "Станция", "Афина", "Джой",
        "команда", "капитан", "генерал", "товарищ", "начальник", "коридор", "кондитер",
        "компьютер", "календарь", "телевизор", "телефон", "квартира", "погода", "таймер",
        "будильник", "музыка", "радио", "минута", "секунда", "комната", "кухня",
    ),
    "en": (
        "Alexa", "Siri", "Jarvis", "Cortana", "Capsula", "Hey Google", "Okay Google", "Computer", "Echo",
        "command", "captain", "calendar", "camera", "corridor", "controller", "conditioner",
        "telephone", "television", "weather", "timer", "alarm", "music", "radio", "kitchen",
        "morning", "evening", "minute", "second", "speaker", "volume",
    ),
}

# Place/manner consonant swaps that always produce a distinctly different word
# (avoiding unstressed vowel swaps like a/o or e/i that sound identical in
# Russian akanie/ikanie or English schwa reduction).
STRONG_CONSONANT_SWAPS_RU = {
    "к": "т", "п": "к", "т": "п", "д": "б", "б": "г", "г": "д",
    "м": "л", "н": "р", "р": "н", "л": "м", "с": "ш", "ш": "с",
    "в": "з", "з": "в", "ч": "ц", "ж": "ш",
}
STRONG_CONSONANT_SWAPS_LATIN = {
    "k": "t", "c": "t", "p": "k", "t": "p", "d": "b", "b": "g", "g": "d",
    "m": "l", "n": "r", "r": "n", "l": "m", "s": "f", "f": "s", "v": "z",
}

EVERYDAY_PHRASES: dict[str, tuple[str, ...]] = {
    "ru": (
        "включи свет",
        "выключи свет в комнате",
        "какая сегодня погода",
        "поставь таймер на пять минут",
        "сделай потише",
        "сделай погромче",
        "стоп",
        "хватит",
        "сколько сейчас времени",
        "поставь будильник на семь утра",
        "включи радио",
        "включи музыку",
        "следующий трек",
        "пауза",
        "продолжи воспроизведение",
        "какие новости сегодня",
        "напомни позвонить вечером",
        "переведи это слово на английский",
        "сколько будет дважды два",
        "выключи телевизор",
        "на кухне закипел чайник, пора заваривать чай",
        "завтра утром нужно выйти пораньше",
        "за окном сегодня пасмурно и прохладно",
        "не забудь закрыть дверь перед выходом",
        "мы договорились встретиться после работы",
        "пожалуйста, проверь список покупок",
        "давай посмотрим фильм вечером",
        "книга лежит на верхней полке шкафа",
        "телефон разрядился, поставь его на зарядку",
        "доброе утро, как спалось",
        "спокойной ночи, до завтра",
        "спасибо большое за помощь",
    ),
    "en": (
        "turn on the lights",
        "turn off the kitchen light",
        "what is the weather today",
        "set a timer for five minutes",
        "volume down",
        "volume up",
        "stop",
        "cancel that",
        "what time is it right now",
        "set an alarm for seven in the morning",
        "play some music",
        "play the radio",
        "next track",
        "pause the music",
        "resume playback",
        "what is in the news today",
        "remind me to call later tonight",
        "how many minutes are left on the timer",
        "turn off the television",
        "the kettle is boiling in the kitchen",
        "we should leave a little earlier tomorrow morning",
        "it looks cloudy and cool outside today",
        "do not forget to lock the front door",
        "let us meet up after work",
        "please check the grocery list on the counter",
        "let us watch a movie tonight",
        "the book is on the top shelf",
        "my phone battery is low, plug it in",
        "good morning, how did you sleep",
        "good night, see you tomorrow",
        "thank you very much for your help",
        "tell me a quick joke",
    ),
}

CYRILLIC_TRANSLIT = {
    "а": "a", "б": "b", "в": "v", "г": "g", "д": "d", "е": "e", "ё": "e",
    "ж": "zh", "з": "z", "и": "i", "й": "y", "к": "k", "л": "l", "м": "m",
    "н": "n", "о": "o", "п": "p", "р": "r", "с": "s", "т": "t", "у": "u",
    "ф": "f", "х": "h", "ц": "ts", "ч": "ch", "ш": "sh", "щ": "shch",
    "ъ": "", "ы": "y", "ь": "", "э": "e", "ю": "yu", "я": "ya",
}

PHONETIC_SWAPS_RU = STRONG_CONSONANT_SWAPS_RU
PHONETIC_SWAPS_LATIN = STRONG_CONSONANT_SWAPS_LATIN

# Exact subset of repository paths required to build waketrain, wakeprobe and
# wakeword-negatives and run this script on the remote Vast.ai worker.
WORKER_UPLOAD_PATHS = (
    "go.mod",
    "go.sum",
    "sdk/go/go.mod",
    "cmd/waketrain",
    "cmd/wakeprobe",
    "cmd/wakeword-negatives",
    "internal/audio",
    "internal/backend",
    "internal/ids",
    "internal/logbus",
    "internal/wakeword",
    "tools/train_synthetic_wakeword.py",
    "tools/fetch_wakeword_corpus.py",
    "tools/build_wakeword_negatives.py",
)


def note(message: str) -> None:
    print(f"synthetic-wakeword: {message}", file=sys.stderr, flush=True)


def run(command: list[str | Path], *, cwd: Path = ROOT, env: dict[str, str] | None = None) -> None:
    # Subprocesses must not outlive a cancelled job.
    with subprocess.Popen(
        [str(c) for c in command], cwd=cwd, env=env, stdin=subprocess.DEVNULL, start_new_session=True
    ) as proc:
        try:
            status = proc.wait()
        except KeyboardInterrupt:
            os.killpg(proc.pid, signal.SIGKILL)
            raise
    if status:
        raise subprocess.CalledProcessError(status, command)


# --- Automatic word / language / model-id / confusable helpers --------------


def detect_language(word: str) -> str:
    """Infer the Capsulad language code from the wakeword script."""
    if re.search(r"[\u0400-\u04ff]", word):
        return "ru"
    if re.search(r"[\u3040-\u30ff]", word):
        return "ja"
    if re.search(r"[\uac00-\ud7af\u1100-\u11ff]", word):
        return "ko"
    if re.search(r"[\u4e00-\u9fff]", word):
        return "zh"
    return "en"


def transliterate_word(text: str) -> str:
    """Convert Cyrillic or accented Latin text to lowercase ASCII letters."""
    lowered = text.casefold()
    out = []
    for ch in lowered:
        if ch in CYRILLIC_TRANSLIT:
            out.append(CYRILLIC_TRANSLIT[ch])
        else:
            decomposed = unicodedata.normalize("NFKD", ch)
            out.append("".join(c for c in decomposed if not unicodedata.combining(c)))
    return "".join(out)


def derive_model_id(word: str) -> str:
    """Derive a valid Capsulad model ID (^[a-z0-9][a-z0-9._-]{0,63}$) from word."""
    ascii_text = transliterate_word(word)
    slug = re.sub(r"[^a-z0-9]+", "_", ascii_text).strip("_")
    if not slug:
        slug = hashlib.sha256(word.encode("utf-8")).hexdigest()[:10]
    candidate = f"word.{slug}"[:64].rstrip("._-")
    if not re.fullmatch(r"[a-z0-9][a-z0-9._-]{0,63}", candidate):
        candidate = f"word.{hashlib.sha256(word.encode('utf-8')).hexdigest()[:10]}"
    return candidate


def normalize_transcript(text: str) -> str:
    cleaned = re.sub(r"[^\w\s]", " ", text.casefold().replace("ё", "е"))
    return " ".join(cleaned.split())


def _levenshtein(a: str, b: str) -> int:
    if a == b:
        return 0
    if not a:
        return len(b)
    if not b:
        return len(a)
    prev = list(range(len(b) + 1))
    for i, ca in enumerate(a, 1):
        curr = [i]
        for j, cb in enumerate(b, 1):
            curr.append(min(prev[j] + 1, curr[j - 1] + 1, prev[j - 1] + (ca != cb)))
        prev = curr
    return prev[-1]


def _phonetic_similarity(a: str, b: str) -> float:
    a_c = a.replace(" ", "")
    b_c = b.replace(" ", "")
    if not a_c or not b_c:
        return 0.0
    dist = _levenshtein(a_c, b_c)
    return 1.0 - dist / max(len(a_c), len(b_c))


def asr_matches_word(transcript: str, word: str) -> bool:
    """Return True if Whisper's transcript is ONLY the spoken wakeword.

    Accepts exact matches, transliterated matches (e.g. Whisper writing Latin
    'Commandir' for Russian 'Командир'), and close edit distance for minor
    spelling drift, while rejecting extra hallucinated words or repeated words
    (e.g. 'Маруся, привет' or 'Маруся Маруся') that would stretch trimWord's
    wordEnd and trigger premature-activation failures.
    """
    norm_t = normalize_transcript(transcript)
    norm_w = normalize_transcript(word)
    if not norm_t or not norm_w:
        return False
    compact_t = norm_t.replace(" ", "")
    compact_w = norm_w.replace(" ", "")
    if compact_t == compact_w:
        return True
    # Reject transcripts with extra words or repeated wakewords.
    if len(compact_t) > len(compact_w) + max(2, len(compact_w) // 3):
        return False
    # Compare ASCII transliterations too (handles Latin spellings of Cyrillic words).
    tr_t = re.sub(r"[^a-z0-9]+", "", transliterate_word(norm_t))
    tr_w = re.sub(r"[^a-z0-9]+", "", transliterate_word(norm_w))
    if tr_w and tr_t:
        if tr_t == tr_w:
            return True
        if len(tr_w) >= 4 and _phonetic_similarity(tr_t, tr_w) >= 0.72:
            return True
    if len(compact_w) >= 4 and _phonetic_similarity(compact_t, compact_w) >= 0.72:
        return True
    return False


def asr_contains_exact_word(transcript: str, word: str) -> bool:
    """Return True if a negative clip accidentally spoke the wakeword itself."""
    norm_t = normalize_transcript(transcript)
    norm_w = normalize_transcript(word)
    if not norm_t or not norm_w:
        return False
    if f" {norm_w} " in f" {norm_t} ":
        return True
    tr_t = normalize_transcript(transliterate_word(norm_t))
    tr_w = normalize_transcript(transliterate_word(norm_w))
    if tr_w and len(tr_w) >= 3 and f" {tr_w} " in f" {tr_t} ":
        return True
    return False


def _is_near_homophone(phrase: str, target: str) -> bool:
    """Return True if phrase is acoustically too close to target to be a valid negative.

    Allows genuine longer derivatives with different rhythm/stress (e.g.
    'командировка' for 'командир', >= 3 extra letters), while rejecting
    diminutives or single-vowel/single-consonant rhymes (e.g. 'маруська',
    'мируся', 'муся' for 'маруся') that would poison zero-tolerance gates.
    """
    norm_p = normalize_transcript(phrase).replace(" ", "")
    norm_t = normalize_transcript(target).replace(" ", "")
    if not norm_p or not norm_t:
        return True
    if norm_p == norm_t:
        return True
    # Allow genuinely longer derivatives (e.g. 'командировка' vs 'командир').
    if len(norm_p) >= len(norm_t) + 3 and norm_t != norm_p:
        return False
    # Reject diminutives sharing the whole word stem (e.g. 'маруська' vs 'маруся').
    if len(norm_t) >= 5 and norm_p.startswith(norm_t[:-1]) and len(norm_p) <= len(norm_t) + 2:
        return True
    # Collapse unstressed vowel reductions (а/о, и/е/я, у/ю) for Russian/Latin.
    def _skeleton(s: str) -> str:
        s = transliterate_word(s)
        s = re.sub(r"[ao]", "a", s)
        s = re.sub(r"[ei]", "e", s)
        return re.sub(r"[^a-z0-9]", "", s)

    sk_p, sk_t = _skeleton(norm_p), _skeleton(norm_t)
    if sk_p and sk_t and len(sk_t) >= 4:
        if _phonetic_similarity(sk_p, sk_t) >= 0.72:
            return True
    if len(norm_t) >= 4 and _phonetic_similarity(norm_p, norm_t) >= 0.72:
        return True
    return False


def generate_confusables(word: str, language: str, extra: list[str] | None = None, *, limit: int = 64) -> list[str]:
    """Build phonetically distinct hard-negative words/phrases without homophones.

    Caps the unique phrase pool (default 64) by spreading evenly across large
    user lists while keeping high-priority auto-generated onset/suffix
    truncations and consonant swaps, so each confusable can be synthesized in
    multiple distinct voices and appear in train as well as held-out splits.
    """
    norm_target = normalize_transcript(word)
    seen: set[str] = set()
    user_items: list[str] = []
    auto_items: list[str] = []
    skipped_homophones: list[str] = []

    def add(phrase: str, target_list: list[str], *, from_user: bool = False) -> None:
        cleaned = phrase.strip()
        if not cleaned:
            return
        norm = normalize_transcript(cleaned)
        if not norm or norm == norm_target:
            return
        # Never include the exact wakeword standalone.
        if f" {norm_target} " in f" {norm} ":
            return
        if _is_near_homophone(cleaned, word):
            if from_user:
                skipped_homophones.append(cleaned)
            return
        if norm in seen:
            return
        seen.add(norm)
        target_list.append(cleaned)

    for item in extra or []:
        add(item, user_items, from_user=True)
    if skipped_homophones:
        preview = ", ".join(skipped_homophones[:8])
        more = f" (+{len(skipped_homophones) - 8} more)" if len(skipped_homophones) > 8 else ""
        note(f"skipped {len(skipped_homophones)} near-homophone confusables too close to {word!r}: {preview}{more}")

    # 1. Partial truncations (<= 60% of length) teach the model not to fire on
    #    half-spoken prefixes/suffixes without colliding with the full word.
    tokens = word.strip().split()
    base = tokens[-1] if tokens else word.strip()
    if len(base) >= 5:
        max_cut = max(3, int(len(base) * 0.60))
        for cut in sorted({3, 4, max_cut}):
            if 3 <= cut <= max_cut < len(base):
                add(base[:cut], auto_items)
                add(base[len(base) - cut:], auto_items)
    if len(tokens) >= 2:
        for tok in tokens:
            if len(tok) >= 3:
                add(tok, auto_items)

    # 2. Strong consonant-place swaps (never unstressed vowel swaps) on two
    #    consonants at once so the word is clearly distinct.
    swap_map = STRONG_CONSONANT_SWAPS_RU if language == "ru" else STRONG_CONSONANT_SWAPS_LATIN
    lowered = base.casefold()
    swap_positions = [i for i, ch in enumerate(lowered) if ch in swap_map]
    if len(swap_positions) >= 2:
        chars = list(lowered)
        for pos in swap_positions[:2]:
            chars[pos] = swap_map[chars[pos]]
        add("".join(chars), auto_items)
        if len(swap_positions) >= 3:
            chars2 = list(lowered)
            for pos in swap_positions[-2:]:
                chars2[pos] = swap_map[chars2[pos]]
            add("".join(chars2), auto_items)

    # 3. Curated real words & other assistant wakewords in the target language.
    fallback_items: list[str] = []
    for name in COMMON_CONFUSABLE_POOL.get(language, COMMON_CONFUSABLE_POOL["en"]):
        add(name, fallback_items)

    # Reserve room for auto-generated prefix/suffix truncations & swaps first,
    # then sample evenly across large user lists so every section (onsets,
    # rhymes, rhythm, cross-word phrases) is represented and repeated across
    # multiple voices during synthesis.
    cap = max(12, limit)
    selected: list[str] = list(auto_items[: min(8, cap // 4)])
    user_budget = cap - len(selected)
    if len(user_items) <= user_budget:
        selected.extend(user_items)
    elif user_budget > 0:
        step = len(user_items) / user_budget
        for i in range(user_budget):
            selected.append(user_items[int(i * step)])
    if len(selected) < cap:
        selected.extend(fallback_items[: cap - len(selected)])
    return selected[:cap]


def everyday_negatives(word: str, language: str) -> list[str]:
    """Return everyday commands and phrases in language, excluding any containing word."""
    norm_target = normalize_transcript(word)
    compact_target = norm_target.replace(" ", "")
    pool = EVERYDAY_PHRASES.get(language, EVERYDAY_PHRASES["en"])
    out = []
    for phrase in pool:
        norm = normalize_transcript(phrase)
        if not norm:
            continue
        if f" {norm_target} " in f" {norm} " or (len(compact_target) >= 3 and compact_target in norm.replace(" ", "")):
            continue
        out.append(phrase)
    return out


def parse_confusables_arg(values: list[str] | None) -> list[str]:
    items: list[str] = []
    for raw in values or []:
        if raw.startswith("@"):
            path = Path(raw[1:]).expanduser()
            for line in path.read_text(encoding="utf-8").splitlines():
                line = line.strip()
                if line and not line.startswith("#"):
                    items.append(line)
        else:
            for part in raw.split(","):
                part = part.strip()
                if part:
                    items.append(part)
    return items


# --- Negative dataset preparation -------------------------------------------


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
    command: list[str | Path] = [
        "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-i", src,
        "-map", "0:a:0", "-map_metadata", "-1", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le",
    ]
    if filters:
        command.extend(("-af", filters))
    if limit:
        command.extend(("-t", str(limit)))
    run([*command, dst])


def resolve_negatives_manifest(args: argparse.Namespace, work: Path) -> Path:
    if args.negatives is not None:
        return args.negatives.resolve()
    cache = (args.dataset_cache or (work / "dataset-cache")).expanduser().resolve()
    manifest_out = work / "auto-dataset.json"
    note(f"downloading and preparing license-clean negative datasets for language={args.language}")
    return fetcher.prepare_default_dataset(
        cache,
        manifest_out,
        language=args.language,
        exclude_text=[args.word],
    )


def prepare_negatives(
    args: argparse.Namespace, manifest: Path, work: Path, result: Path, exporter: Path
) -> tuple[Path, list[dict]]:
    note("reserving independent negative takes and building the warm corpus")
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


# --- Synthesis, room-floor padding, and ASR verification --------------------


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


def _read_pcm16_wav(path: Path) -> list[int]:
    with wave.open(str(path), "rb") as wav:
        frames = wav.readframes(wav.getnframes())
    return list(struct.unpack(f"<{len(frames) // 2}h", frames))


def _trim_positive_tts_pcm(pcm, rate: int):
    """Trim leading/trailing silence/breath from a raw TTS positive clip.

    Returns the trimmed 1-D float array, or None if the clip is silent, has a
    multi-word pause (> 250 ms, indicating a repeated word or trailing filler),
    or falls outside a plausible single-wakeword duration (0.18..1.45 s).
    """
    import numpy as np

    if pcm.ndim != 1 or pcm.size < int(0.18 * rate) or not np.isfinite(pcm).all():
        return None
    peak = float(np.max(np.abs(pcm)))
    if peak < 0.005:
        return None
    frame = max(1, int(0.02 * rate))  # 20 ms
    hop = max(1, int(0.01 * rate))    # 10 ms
    n_frames = 1 + (pcm.size - frame) // hop
    if n_frames <= 0:
        return None
    rms = np.array([
        float(np.sqrt(np.mean(pcm[i * hop : i * hop + frame] ** 2)))
        for i in range(n_frames)
    ])
    rms_peak = float(np.max(rms))
    if rms_peak < 1e-4:
        return None
    # Active speech frames (>= 12% of peak RMS, matching trimWord's boundary)
    # exclude trailing breath/sighs and drawn-out vowel tails that would stretch
    # wordEnd past the spoken word and trigger premature-activation failures.
    active = np.flatnonzero(rms >= rms_peak * 0.12)
    if active.size < 12:
        return None
    # Reject clips with an internal silence gap > 120 ms (12 frames): prevents
    # repeated words or detached trailing breaths from being bridged by trimWord.
    gaps = np.diff(active)
    if gaps.size > 0 and int(np.max(gaps)) > 12:
        return None
    first_frame = int(active[0])
    last_frame = int(active[-1])
    margin = int(0.03 * rate)  # keep 30 ms natural onset/decay
    lo = max(0, first_frame * hop - margin)
    hi = min(pcm.size, last_frame * hop + frame + margin)
    dur = (hi - lo) / rate
    if not 0.18 <= dur <= 1.35:
        return None
    trimmed = np.array(pcm[lo:hi], dtype=np.float32, copy=True)
    # Apply a brief 25 ms cosine fade-out on the trimmed edge so no sharp click
    # or quiet breath tail extends trimWord's energy boundary.
    fade = min(int(0.025 * rate), trimmed.size // 4)
    if fade > 1:
        ramp = 0.5 * (1.0 + np.cos(np.linspace(0.0, math.pi, fade, dtype=np.float32)))
        trimmed[-fade:] *= ramp
    return trimmed


def _trim_negative_tts_pcm(pcm, rate: int, *, max_dur_s: float = 6.0):
    """Trim dead leading/trailing silence from a negative TTS clip."""
    import numpy as np

    if pcm.ndim != 1 or pcm.size < int(0.18 * rate) or not np.isfinite(pcm).all():
        return None
    peak = float(np.max(np.abs(pcm)))
    if peak < 0.005:
        return None
    frame = max(1, int(0.02 * rate))
    hop = max(1, int(0.01 * rate))
    n_frames = 1 + (pcm.size - frame) // hop
    if n_frames <= 0:
        return None
    rms = np.array([
        float(np.sqrt(np.mean(pcm[i * hop : i * hop + frame] ** 2)))
        for i in range(n_frames)
    ])
    rms_peak = float(np.max(rms))
    if rms_peak < 1e-4:
        return None
    active = np.flatnonzero(rms >= rms_peak * 0.06)
    if active.size < 10:
        return None
    margin = int(0.04 * rate)
    lo = max(0, int(active[0]) * hop - margin)
    hi = min(pcm.size, int(active[-1]) * hop + frame + margin)
    dur = (hi - lo) / rate
    if not 0.18 <= dur <= max_dur_s:
        return None
    trimmed = np.array(pcm[lo:hi], dtype=np.float32, copy=True)
    fade = min(int(0.015 * rate), trimmed.size // 4)
    if fade > 1:
        ramp = 0.5 * (1.0 + np.cos(np.linspace(0.0, math.pi, fade, dtype=np.float32)))
        trimmed[-fade:] *= ramp
    return trimmed


def _mix_room_floor_wav(
    src_wav: Path,
    dst_wav: Path,
    room_clips: list[list[int]],
    rng: random.Random,
    *,
    lead_samples: int = 5600,   # 350 ms
    tail_samples: int = 7200,   # 450 ms
) -> None:
    """Pad a 16 kHz mono WAV with quiet real room floor instead of digital zeros.

    Capsulad's padOriginal tiles the recording's own pre/post regions as context
    for held-out evaluation; digital silence would fabricate an artificial
    acoustic floor never seen by a real microphone.
    """
    speech = _read_pcm16_wav(src_wav)
    total = lead_samples + len(speech) + tail_samples
    if room_clips:
        clip = room_clips[rng.randrange(len(room_clips))]
        offset = rng.randrange(len(clip)) if len(clip) > 1 else 0
        floor = [clip[(offset + i) % len(clip)] for i in range(total)]
        rms = math.sqrt(sum(v * v for v in floor) / max(1, len(floor)))
        # Quiet natural room floor: -52..-43 dBFS (~82..230 int16 RMS).
        target_rms = 32767.0 * (10.0 ** (rng.uniform(-52.0, -43.0) / 20.0))
        scale = (target_rms / rms) if rms > 0 else 0.0
    else:
        floor = [0] * total
        scale = 0.0

    out = bytearray(total * 2)
    for i in range(total):
        s = speech[i - lead_samples] if lead_samples <= i < lead_samples + len(speech) else 0
        # Add 1-LSB dither plus scaled real room floor.
        n = floor[i] * scale + rng.gauss(0.0, 1.0)
        val = int(round(s + n))
        if val > 32767:
            val = 32767
        elif val < -32768:
            val = -32768
        struct.pack_into("<h", out, i * 2, val)
    dst_wav.parent.mkdir(parents=True, exist_ok=True)
    with wave.open(str(dst_wav), "wb") as wav:
        wav.setparams((1, 2, 16000, 0, "NONE", "not compressed"))
        wav.writeframes(out)


def _load_asr_verifier(args: argparse.Namespace):
    if args.no_asr_verify:
        note("ASR verification disabled (--no-asr-verify)")
        return None
    try:
        from faster_whisper import WhisperModel
    except ImportError:
        note("faster-whisper not installed; skipping ASR verification")
        return None
    device = "cuda" if args.device == "cuda" else "cpu"
    compute_type = "float16" if device == "cuda" else "int8"
    note(f"loading Whisper ASR verifier ({args.asr_model} on {device})")
    model = WhisperModel(args.asr_model, device=device, compute_type=compute_type)

    def transcribe(wav_path: Path) -> str:
        segments, _ = model.transcribe(
            str(wav_path),
            language=args.language,
            beam_size=1,
            vad_filter=False,
        )
        return " ".join(seg.text.strip() for seg in segments).strip()

    return transcribe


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
    rng = random.Random(args.seed)
    noise_wavs = sorted((work / "noise").glob("*.wav"))
    room_clips = [_read_pcm16_wav(p) for p in noise_wavs if p.is_file()]

    asr_transcribe = _load_asr_verifier(args)
    torch.manual_seed(args.seed)
    note(f"loading {args.tts_model} on {args.device}")
    tts = Qwen3TTSModel.from_pretrained(
        str(snapshot),
        device_map="cuda:0" if args.device == "cuda" else "cpu",
        dtype=torch.float16 if args.device == "cuda" else torch.float32,
        attn_implementation="sdpa",
    )

    samples = work / "words"
    samples.mkdir(exist_ok=True)
    raw = work / "generated.wav"
    norm_16k = work / "generated_16k.wav"

    def write_16k(pcm, rate: int, dst: Path, *, lead_samples: int = 5600, tail_samples: int = 7200) -> None:
        peak = float(np.max(np.abs(pcm)))
        if peak < 0.005:
            raise ValueError("silent TTS output")
        sf.write(raw, pcm * (0.65 / peak), rate, subtype="PCM_16")
        convert(raw, norm_16k)
        _mix_room_floor_wav(norm_16k, dst, room_clips, rng, lead_samples=lead_samples, tail_samples=tail_samples)

    # 1. Synthesize positive takes (oversample when ASR is enabled so rejected
    #    clips are transparently replaced without falling short of --takes).
    max_attempts = math.ceil(args.takes * (1.45 if asr_transcribe else 1.15))
    pos_prompts = voice_plan(max_attempts, args.seed, lang)
    pos_receipts = []
    asr_checked = 0
    asr_rejected = 0
    asr_disabled_fallback = False
    attempt_idx = 0

    while len(pos_receipts) < args.takes and attempt_idx < len(pos_prompts):
        need = args.takes - len(pos_receipts)
        batch_len = min(args.batch_size, len(pos_prompts) - attempt_idx, max(need, args.batch_size))
        batch_prompts = pos_prompts[attempt_idx:attempt_idx + batch_len]
        batch_texts = [
            PUNCTUATION_VARIANTS[(attempt_idx + k) % len(PUNCTUATION_VARIANTS)].format(word=args.word)
            for k in range(len(batch_prompts))
        ]
        attempt_idx += len(batch_prompts)

        audio, rate = tts.generate_voice_design(
            text=batch_texts, language=lang, instruct=batch_prompts, max_new_tokens=48
        )
        for pcm, prompt, spoken_text in zip(audio, batch_prompts, batch_texts, strict=True):
            if len(pos_receipts) >= args.takes:
                break
            trimmed = _trim_positive_tts_pcm(pcm, rate)
            if trimmed is None:
                continue
            path = samples / f"{len(pos_receipts):04d}_word.wav"
            write_16k(trimmed, rate, path)
            transcript = ""
            if asr_transcribe is not None and not asr_disabled_fallback:
                transcript = asr_transcribe(path)
                asr_checked += 1
                if not asr_matches_word(transcript, args.word):
                    asr_rejected += 1
                    # Safety guard: if Whisper cannot recognize an invented/rare
                    # word at all after 12 samples, fall back to audio checks.
                    if asr_checked >= 12 and asr_rejected / asr_checked > 0.65:
                        note(
                            f"warning: ASR rejected {asr_rejected}/{asr_checked} clips for {args.word!r}; "
                            "disabling strict ASR text match for remaining takes"
                        )
                        asr_disabled_fallback = True
                    else:
                        path.unlink(missing_ok=True)
                        continue
            pos_receipts.append({
                "text": spoken_text,
                "voice_prompt": prompt,
                "asr_transcript": transcript,
                "wav_sha256": corpus.sha256_file(path),
            })
        note(f"generated {len(pos_receipts)}/{args.takes} verified positive takes (asr rejected {asr_rejected})")

    if len(pos_receipts) < max(6, args.takes // 2):
        raise RuntimeError(
            f"only generated {len(pos_receipts)} usable positive takes (requested {args.takes}); "
            "try --no-asr-verify if the wakeword is an unusual invented word"
        )

    # 2. Same-voice synthetic negatives ("KWS.md main rule": synthesize
    #    confusable words and everyday commands with the EXACT SAME TTS voices
    #    so the classifier cannot shortcut on TTS-vs-human acoustic artifacts).
    synth_false_receipts = []
    synth_speech_receipts = []
    synth_neg_asr_dropped = 0

    if not args.no_synthetic_negatives:
        extra_conf = parse_confusables_arg(args.confusables)
        confusable_phrases = generate_confusables(args.word, args.language, extra_conf)
        command_phrases = everyday_negatives(args.word, args.language)

        false_dir = work / "false"
        false_dir.mkdir(exist_ok=True)
        speech_dir = work / "speech"
        speech_dir.mkdir(exist_ok=True)

        # Synthesize 3 distinct voices per confusable phrase (e.g. 64 phrases * 3 = 192
        # clips) so train, tune and test each get independent voices of the same
        # hard-negative families instead of 1-shot unseen words in tune/test.
        neg_conf_count = min(max(128, args.takes * 3), len(confusable_phrases) * 3)
        neg_cmd_count = min(max(48, args.takes), len(command_phrases) * 3)

        def synth_negative_group(
            phrases: list[str],
            target_count: int,
            dest_dir: Path,
            prefix: str,
            seed_offset: int,
            max_tokens: int,
            *,
            lead_samples: int = 2560,  # 160 ms (warmNegative adds 2.3 s preroll)
            tail_samples: int = 3200,  # 200 ms
        ) -> list[dict]:
            nonlocal synth_neg_asr_dropped
            if not phrases or target_count <= 0:
                return []
            group_prompts = voice_plan(target_count, args.seed + seed_offset, lang)
            group_rng = random.Random(args.seed + seed_offset + 7)
            chosen_phrases = [phrases[i % len(phrases)] for i in range(target_count)]
            group_rng.shuffle(chosen_phrases)
            receipts_out = []
            for start in range(0, target_count, args.batch_size):
                b_prompts = group_prompts[start:start + args.batch_size]
                b_texts = chosen_phrases[start:start + args.batch_size]
                audio, rate = tts.generate_voice_design(
                    text=b_texts, language=lang, instruct=b_prompts, max_new_tokens=max_tokens
                )
                for pcm, prompt, text in zip(audio, b_prompts, b_texts, strict=True):
                    trimmed = _trim_negative_tts_pcm(pcm, rate, max_dur_s=6.0 if prefix == "cmd" else 3.0)
                    if trimmed is None:
                        continue
                    slug = corpus.safe_stem(transliterate_word(text))[:24] or "clip"
                    dst = dest_dir / f"synth-{prefix}-{len(receipts_out):04d}-{slug}.wav"
                    write_16k(trimmed, rate, dst, lead_samples=lead_samples, tail_samples=tail_samples)
                    transcript = ""
                    if asr_transcribe is not None:
                        transcript = asr_transcribe(dst)
                        if asr_contains_exact_word(transcript, args.word) or (
                            prefix == "conf" and asr_matches_word(transcript, args.word)
                        ):
                            synth_neg_asr_dropped += 1
                            dst.unlink(missing_ok=True)
                            continue
                    receipts_out.append({
                        "text": text,
                        "voice_prompt": prompt,
                        "asr_transcript": transcript,
                        "wav_sha256": corpus.sha256_file(dst),
                    })
                done = min(start + len(b_prompts), target_count)
                note(f"synthesized {len(receipts_out)}/{target_count} {prefix} negatives ({done}/{target_count} attempts)")
            return receipts_out

        note(f"synthesizing {neg_conf_count} same-voice confusable hard negatives ({len(confusable_phrases)} unique phrases)")
        synth_false_receipts = synth_negative_group(
            confusable_phrases, neg_conf_count, false_dir, "conf", 101, 64
        )
        note(f"synthesizing {neg_cmd_count} same-voice everyday commands/phrases")
        synth_speech_receipts = synth_negative_group(
            command_phrases, neg_cmd_count, speech_dir, "cmd", 202, 160,
            lead_samples=4000, tail_samples=4800,
        )
        note(
            f"synthesized {len(synth_false_receipts)} hard negatives and "
            f"{len(synth_speech_receipts)} same-voice commands (asr dropped {synth_neg_asr_dropped})"
        )

    return {
        "model": args.tts_model,
        **identity,
        "device": args.device,
        "language": lang,
        "qwen_tts_version": importlib.metadata.version("qwen-tts"),
        "torch_version": torch.__version__,
        "batch_size": args.batch_size,
        "asr_model": None if args.no_asr_verify else args.asr_model,
        "asr_checked": asr_checked,
        "asr_rejected": asr_rejected,
        "asr_fallback_disabled": asr_disabled_fallback,
        "synthetic_negative_asr_dropped": synth_neg_asr_dropped,
        "takes": pos_receipts,
        "synthetic_hard_negatives": synth_false_receipts,
        "synthetic_speech_negatives": synth_speech_receipts,
    }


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
        manifest = resolve_negatives_manifest(args, work)
        negatives, reserved = prepare_negatives(args, manifest, work, result, work / "wakeword-negatives")
        synthesis = generate(args, work)
        note("training and evaluating the Capsulad classifier")
        model = result / f"{args.model_id}.json"
        waketrain_cmd: list[str | Path] = [
            work / "waketrain",
            "-samples", work / "words",
            "-ambient", work / "noise",
            "-speech", work / "speech",
            "-negatives", negatives,
            "-out", model,
            "-name", args.model_id,
            "-display", args.word,
            "-language", args.language,
            "-seed", str(args.seed),
            "-seeds", str(args.candidate_seeds),
        ]
        false_dir = work / "false"
        if false_dir.is_dir() and any(false_dir.glob("*.wav")):
            waketrain_cmd.extend(("-false", false_dir))
        run(waketrain_cmd)
        # Decode and construct the runtime detector before exposing the artifact.
        run([work / "wakeprobe", "-model", model, "-in", sorted((work / "noise").glob("*.wav"))[0], "-quiet"])
        corpus.write_json_atomic(result / "training-receipt.json", {
            "evaluation_scope": "synthetic positives + same-voice negatives; not a device certificate",
            "word": args.word,
            "language": args.language,
            "model_id": args.model_id,
            "seed": args.seed,
            "candidate_seeds": args.candidate_seeds,
            "model_sha256": corpus.sha256_file(model),
            "negative_manifest_sha256": corpus.sha256_file(manifest),
            "synthesis": synthesis,
            "reserved_negatives": reserved,
        })
        result.rename(output)
    note(f"ready: {output / model.name}")


# --- Automatic Vast.ai cloud orchestration ----------------------------------


class VastError(RuntimeError):
    """Error communicating with the Vast.ai REST API or remote worker."""


def resolve_vast_api_key(args: argparse.Namespace) -> str:
    env_key = os.environ.get("VAST_API_KEY", "").strip()
    if env_key:
        return env_key
    if args.vast_api_key_file:
        key_path = args.vast_api_key_file.expanduser()
        if not key_path.is_file():
            raise VastError(f"Vast.ai API key file not found: {key_path}")
        key = key_path.read_text(encoding="utf-8").strip()
        if key:
            return key
    default_file = Path.home() / ".config" / "vastai" / "vast_api_key"
    if default_file.is_file():
        key = default_file.read_text(encoding="utf-8").strip()
        if key:
            return key
    if sys.stdin.isatty():
        key = getpass.getpass("Vast.ai API key: ").strip()
        if key:
            return key
    raise VastError(
        "Vast.ai API key is required (set VAST_API_KEY, save it to "
        "~/.config/vastai/vast_api_key, pass --vast-api-key-file, or run interactively; "
        "use --local to train on this machine instead)"
    )


class VastClient:
    """Minimal stdlib-only Vast.ai REST v0 client (no extra pip dependencies)."""

    def __init__(self, api_key: str, *, base_url: str | None = None, timeout: int = 30) -> None:
        self._api_key = api_key
        self._base = (base_url or os.environ.get("VAST_API_BASE") or DEFAULT_VAST_API_BASE).rstrip("/")
        self._timeout = timeout

    def _request(self, method: str, path: str, body: dict | None = None) -> dict:
        url = f"{self._base}/{path.lstrip('/')}"
        data = json.dumps(body).encode("utf-8") if body is not None else None
        headers = {
            "Authorization": f"Bearer {self._api_key}",
            "Accept": "application/json",
            "User-Agent": "capsulad-wakeword-trainer/1",
        }
        if data is not None:
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self._timeout) as resp:
                raw = resp.read().decode("utf-8", errors="replace").strip()
                return json.loads(raw) if raw else {}
        except urllib.error.HTTPError as exc:
            detail = exc.read().decode("utf-8", errors="replace").strip()
            raise VastError(f"Vast.ai {method} {path}: HTTP {exc.code}: {detail[:300]}") from exc
        except urllib.error.URLError as exc:
            raise VastError(f"Vast.ai {method} {path}: network error: {exc.reason}") from exc

    def search_offers(
        self,
        *,
        min_vram_gb: float,
        disk_gb: int,
        max_price: float,
        gpu_name: str | None = None,
    ) -> list[dict]:
        query: dict = {
            "verified": {"eq": True},
            "rentable": {"eq": True},
            "rented": {"eq": False},
            "type": "on-demand",
            "num_gpus": {"eq": 1},
            "gpu_ram": {"gte": int(min_vram_gb * 1024)},
            "disk_space": {"gte": int(disk_gb)},
            "cuda_max_good": {"gte": 12.0},
            "inet_down": {"gte": 150},
            "dph_total": {"lte": float(max_price)},
            "order": [["dph_total", "asc"]],
            "limit": 20,
        }
        if gpu_name:
            query["gpu_name"] = {"eq": gpu_name}
        resp = self._request("POST", "/bundles/", query)
        return list(resp.get("offers", []))

    def create_instance(self, offer_id: int, *, image: str, disk_gb: int, label: str) -> int:
        resp = self._request(
            "PUT",
            f"/asks/{offer_id}/",
            {
                "client_id": "me",
                "image": image,
                "disk": int(disk_gb),
                "runtype": "ssh",
                "label": label,
                "target_state": "running",
            },
        )
        contract = resp.get("new_contract")
        if not contract:
            raise VastError(f"Vast.ai did not return new_contract for offer {offer_id}: {resp}")
        return int(contract)

    def attach_ssh_key(self, instance_id: int, public_key: str) -> None:
        self._request("POST", f"/instances/{instance_id}/ssh/", {"ssh_key": public_key.strip()})

    def get_instance(self, instance_id: int) -> dict:
        resp = self._request("GET", f"/instances/{instance_id}/")
        inst = resp.get("instances", resp)
        if isinstance(inst, list):
            for row in inst:
                if int(row.get("id", -1)) == instance_id:
                    return row
            return inst[0] if inst else {}
        return inst if isinstance(inst, dict) else {}

    def destroy_instance(self, instance_id: int) -> None:
        last_err: Exception | None = None
        for attempt in range(3):
            try:
                self._request("DELETE", f"/instances/{instance_id}/")
                return
            except VastError as exc:
                last_err = exc
                time.sleep(2 * (attempt + 1))
        if last_err is not None:
            raise last_err


def build_worker_archive(repo_root: Path) -> bytes:
    """Pack only the Capsulad files needed to build & run the wakeword worker."""
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tf:
        for rel in WORKER_UPLOAD_PATHS:
            src = repo_root / rel
            if not src.exists():
                raise FileNotFoundError(f"required repository path missing: {src}")
            if src.is_file():
                tf.add(src, arcname=rel)
                continue
            for item in sorted(src.rglob("*")):
                if any(part == "__pycache__" or part.endswith(".pyc") for part in item.parts):
                    continue
                if item.name.endswith("_test.go") or "testdata" in item.parts:
                    continue
                if item.is_file():
                    tf.add(item, arcname=str(item.relative_to(repo_root)))
    return buf.getvalue()


def _ssh_base_cmd(key_path: Path, host: str, port: int) -> list[str]:
    return [
        "ssh",
        "-i", str(key_path),
        "-o", "BatchMode=yes",
        "-o", "StrictHostKeyChecking=no",
        "-o", "UserKnownHostsFile=/dev/null",
        "-o", "ConnectTimeout=15",
        "-o", "ServerAliveInterval=30",
        "-o", "ServerAliveCountMax=6",
        "-p", str(port),
        f"root@{host}",
    ]


def _wait_for_instance_ssh(
    client: VastClient,
    instance_id: int,
    key_path: Path,
    pub_key: str,
    *,
    timeout_s: int = 600,
    poll_interval_s: float = 5.0,
) -> tuple[str, int]:
    deadline = time.monotonic() + timeout_s
    last_status = ""
    key_reattached = False
    while time.monotonic() < deadline:
        info = client.get_instance(instance_id)
        status = str(info.get("actual_status") or info.get("intended_status") or "starting")
        if status != last_status:
            note(f"Vast.ai instance {instance_id} status: {status}")
            last_status = status
        host = str(info.get("ssh_host") or "").strip()
        port = int(info.get("ssh_port") or 0)
        if status == "running" and host and port > 0:
            if not key_reattached:
                try:
                    client.attach_ssh_key(instance_id, pub_key)
                except VastError:
                    pass
                key_reattached = True
            probe = subprocess.run(
                [*_ssh_base_cmd(key_path, host, port), "true"],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            if probe.returncode == 0:
                note(f"SSH connected to root@{host}:{port}")
                return host, port
        time.sleep(poll_interval_s)
    raise VastError(f"timed out waiting for Vast.ai instance {instance_id} SSH readiness")


def _remote_bootstrap_script() -> str:
    return f"""set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
export PATH="/usr/local/go/bin:$PATH"

if ! command -v ffmpeg >/dev/null 2>&1 || ! command -v ffprobe >/dev/null 2>&1 || ! command -v sox >/dev/null 2>&1 || ! command -v curl >/dev/null 2>&1; then
  apt-get update -qq
  apt-get install -y -qq --no-install-recommends ffmpeg sox curl ca-certificates
fi

if ! command -v go >/dev/null 2>&1 || ! go version | grep -qE 'go1\\.(2[2-9]|[3-9][0-9])'; then
  arch="$(uname -m)"
  case "$arch" in
    x86_64) goarch=amd64 ;;
    aarch64|arm64) goarch=arm64 ;;
    *) echo "unsupported arch: $arch" >&2; exit 1 ;;
  esac
  curl -fsSL "https://dl.google.com/go/go{DEFAULT_GO_VERSION}.linux-${{goarch}}.tar.gz" | tar -C /usr/local -xzf -
fi

cd /workspace/capsulad
if [ ! -x /workspace/.venv-waketrain/bin/python ]; then
  python3 -m venv --system-site-packages /workspace/.venv-waketrain
fi
/workspace/.venv-waketrain/bin/python -m pip install -q --upgrade pip
/workspace/.venv-waketrain/bin/python -m pip install -q 'qwen-tts==0.1.1' soundfile faster-whisper
"""


def _build_remote_worker_command(args: argparse.Namespace, *, has_confusables_file: bool = False) -> str:
    cmd = [
        "/workspace/.venv-waketrain/bin/python",
        "tools/train_synthetic_wakeword.py",
        "--local",
        "--word", args.word,
        "--model-id", args.model_id,
        "--language", args.language,
        "--output", "/workspace/result",
        "--dataset-cache", "/workspace/capsulad-datasets",
        "--tts-model", args.tts_model,
        "--device", args.device,
        "--takes", str(args.takes),
        "--batch-size", str(args.batch_size),
        "--seed", str(args.seed),
        "--candidate-seeds", str(args.candidate_seeds),
        "--asr-model", args.asr_model,
    ]
    if args.tts_revision:
        cmd.extend(("--tts-revision", args.tts_revision))
    if args.no_asr_verify:
        cmd.append("--no-asr-verify")
    if args.no_synthetic_negatives:
        cmd.append("--no-synthetic-negatives")
    if has_confusables_file:
        cmd.extend(("--confusables", "@/workspace/confusables.txt"))
    return (
        'export PATH="/usr/local/go/bin:$PATH" && rm -rf /workspace/result && cd /workspace/capsulad && '
        + " ".join(shlex.quote(c) for c in cmd)
    )


def run_on_vast(args: argparse.Namespace) -> None:
    output = args.output.absolute()
    if output.exists() or output.is_symlink():
        raise ValueError(f"output already exists: {output}; choose a new run directory")
    if args.negatives is not None:
        raise ValueError("--negatives is for --local mode; Vast.ai mode downloads license-clean datasets automatically")
    for tool in ("ssh", "ssh-keygen"):
        if not shutil.which(tool):
            raise RuntimeError(f"required local tool {tool!r} not found on PATH")

    api_key = resolve_vast_api_key(args)
    client = VastClient(api_key)
    confusables_list = parse_confusables_arg(args.confusables)

    instance_id: int | None = getattr(args, "instance_id", None)
    rented_dph = 0.0
    start_time = time.monotonic()
    with tempfile.TemporaryDirectory(prefix="capsulad-vast-") as tmp:
        tmp_dir = Path(tmp)
        key_path = tmp_dir / "id_ed25519"
        run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key_path])
        pub_key = (tmp_dir / "id_ed25519.pub").read_text(encoding="utf-8").strip()

        if instance_id is not None:
            note(f"reusing existing Vast.ai instance {instance_id}")
            info = client.get_instance(instance_id)
            rented_dph = float(info.get("dph_total") or 0.0)
        else:
            note(
                f"searching Vast.ai GPU offers (>= {args.min_vram_gb:.0f} GB VRAM, "
                f">= {args.disk_gb} GB disk, <= ${args.max_price:.2f}/hr)"
            )
            offers = client.search_offers(
                min_vram_gb=args.min_vram_gb,
                disk_gb=args.disk_gb,
                max_price=args.max_price,
                gpu_name=args.gpu,
            )
            if not offers:
                raise VastError(
                    f"no Vast.ai GPU offers matched (>= {args.min_vram_gb:.0f} GB VRAM, "
                    f"<= ${args.max_price:.2f}/hr); try increasing --max-price or adjusting --gpu"
                )
            last_rent_err: Exception | None = None
            for offer in offers[:5]:
                offer_id = int(offer["id"])
                gpu = offer.get("gpu_name", "GPU")
                dph = float(offer.get("dph_total", 0.0))
                note(f"renting Vast.ai offer {offer_id} ({gpu}, ${dph:.3f}/hr)")
                try:
                    instance_id = client.create_instance(
                        offer_id,
                        image=args.vast_image,
                        disk_gb=args.disk_gb,
                        label=f"capsulad-wakeword-{args.model_id}",
                    )
                    rented_dph = dph
                    break
                except VastError as exc:
                    note(f"offer {offer_id} unavailable ({exc}); trying next offer")
                    last_rent_err = exc
            if instance_id is None:
                raise VastError(f"could not rent any matching Vast.ai offer: {last_rent_err}")

        try:
            note(f"attaching ephemeral SSH key to Vast.ai instance {instance_id}")
            try:
                client.attach_ssh_key(instance_id, pub_key)
            except VastError as exc:
                note(f"initial SSH key attach deferred ({exc}); will retry once running")

            host, port = _wait_for_instance_ssh(client, instance_id, key_path, pub_key)
            ssh_cmd = _ssh_base_cmd(key_path, host, port)

            note("uploading Capsulad wakeword sources to worker")
            archive = build_worker_archive(ROOT)
            upload = subprocess.run(
                [*ssh_cmd, "mkdir -p /workspace/capsulad && tar -C /workspace/capsulad -xzf -"],
                input=archive,
                check=False,
            )
            if upload.returncode != 0:
                raise VastError(f"failed to upload sources to Vast.ai worker (exit {upload.returncode})")

            if confusables_list:
                conf_bytes = ("\n".join(confusables_list) + "\n").encode("utf-8")
                up_conf = subprocess.run(
                    [*ssh_cmd, "cat > /workspace/confusables.txt"],
                    input=conf_bytes,
                    check=False,
                )
                if up_conf.returncode != 0:
                    raise VastError(f"failed to upload confusables list (exit {up_conf.returncode})")

            note("bootstrapping Go, ffmpeg, Qwen3-TTS and Whisper on worker")
            boot = subprocess.run(
                [*ssh_cmd, "bash -s"],
                input=_remote_bootstrap_script().encode("utf-8"),
                check=False,
            )
            if boot.returncode != 0:
                raise VastError(f"remote worker bootstrap failed (exit {boot.returncode})")

            note("running automatic dataset fetch, synthesis, ASR verification and training on worker")
            try:
                run([*ssh_cmd, _build_remote_worker_command(args, has_confusables_file=bool(confusables_list))])
            except subprocess.CalledProcessError as exc:
                raise VastError(f"remote training worker failed with exit code {exc.returncode}") from None

            note(f"downloading trained artifact to {output}")
            output.parent.mkdir(parents=True, exist_ok=True)
            staging = Path(tempfile.mkdtemp(prefix=".wakeword-dl-", dir=output.parent))
            try:
                dl = subprocess.run(
                    [*ssh_cmd, "tar -C /workspace/result -czf - ."],
                    stdout=subprocess.PIPE,
                    stdin=subprocess.DEVNULL,
                    check=False,
                )
                if dl.returncode != 0:
                    raise VastError(f"failed to download results from worker (exit {dl.returncode})")
                with tarfile.open(fileobj=io.BytesIO(dl.stdout), mode="r:gz") as tf:
                    root_resolved = staging.resolve()
                    members = tf.getmembers()
                    for member in members:
                        target = (root_resolved / member.name).resolve()
                        if root_resolved != target and root_resolved not in target.parents:
                            raise VastError(f"unsafe file path in downloaded result: {member.name!r}")
                        if member.issym() or member.islnk():
                            raise VastError(f"refusing link in downloaded result: {member.name!r}")
                    tf.extractall(root_resolved, members=members)
                model_file = staging / f"{args.model_id}.json"
                if not model_file.is_file():
                    raise VastError(f"worker result is missing {model_file.name}")
                staging.rename(output)
            except Exception:
                shutil.rmtree(staging, ignore_errors=True)
                raise

            elapsed_min = (time.monotonic() - start_time) / 60.0
            est_cost = rented_dph * (elapsed_min / 60.0)
            note(
                f"ready: {output / (args.model_id + '.json')} "
                f"(elapsed {elapsed_min:.1f} min, estimated GPU cost ~${est_cost:.3f})"
            )
        finally:
            if args.keep_instance:
                note(
                    f"keeping Vast.ai instance {instance_id} running (--keep-instance); "
                    f"reuse with --instance-id {instance_id}"
                )
            else:
                note(f"destroying Vast.ai instance {instance_id}")
                try:
                    client.destroy_instance(instance_id)
                    note(f"destroyed Vast.ai instance {instance_id}")
                except Exception as exc:
                    note(
                        f"WARNING: failed to destroy Vast.ai instance {instance_id} ({exc})! "
                        f"Destroy it manually in Vast.ai console or via: "
                        f"curl -X DELETE -H \"Authorization: Bearer $VAST_API_KEY\" "
                        f"https://console.vast.ai/api/v0/instances/{instance_id}/"
                    )


# --- CLI entry point --------------------------------------------------------


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument("--word", required=True, help="exact wakeword phrase to synthesize and display")
    parser.add_argument("--model-id", help="Capsulad model ID (default: derived from --word, e.g. word.komandir)")
    parser.add_argument("--language", choices=sorted(LANGUAGES), help="language code (default: auto-detected from --word)")
    parser.add_argument("--output", type=Path, help="new output directory (default: ./wakeword-results/<model-id>-<timestamp>)")
    parser.add_argument("--local", action="store_true", help="run directly on this machine instead of provisioning Vast.ai")
    parser.add_argument("--negatives", type=Path, help="optional local dataset manifest JSON (only with --local; auto-downloaded if omitted)")
    parser.add_argument("--dataset-cache", type=Path, help="cache directory for auto-downloaded datasets (only with --local)")
    parser.add_argument("--confusables", action="append", default=[], help="comma-separated confusable words/phrases or @file path")
    parser.add_argument("--tts-model", default=DEFAULT_MODEL, help="Qwen3-TTS VoiceDesign Hub ID or local snapshot")
    parser.add_argument("--tts-revision", help="optional Hugging Face commit, branch or tag")
    parser.add_argument("--device", default="cuda", choices=("cuda", "cpu"), help="synthesis device; fitting always uses CPU")
    parser.add_argument("--takes", type=int, default=64, help="number of verified positive utterances (default: 64)")
    parser.add_argument("--batch-size", type=int, default=6, help="TTS utterances per GPU batch (default: 6)")
    parser.add_argument("--seed", type=int, default=1)
    parser.add_argument("--candidate-seeds", type=int, default=5, help="candidate seeds evaluated on tune before final test (default: 5)")
    parser.add_argument("--asr-model", default=DEFAULT_ASR_MODEL, help="faster-whisper model for clip verification (default: small)")
    parser.add_argument("--no-asr-verify", action="store_true", help="skip Whisper ASR verification of synthesized clips")
    parser.add_argument("--no-synthetic-negatives", action="store_true", help="skip same-voice synthetic hard negatives and commands")

    vast_group = parser.add_argument_group("Vast.ai options (used when --local is not set)")
    vast_group.add_argument("--vast-api-key-file", type=Path, help="file containing Vast.ai API key (otherwise VAST_API_KEY, ~/.config/vastai/vast_api_key, or prompt)")
    vast_group.add_argument("--max-price", type=float, default=0.80, help="maximum GPU hourly price in USD (default: 0.80)")
    vast_group.add_argument("--min-vram-gb", type=float, default=20.0, help="minimum GPU VRAM in GB (default: 20)")
    vast_group.add_argument("--disk-gb", type=int, default=40, help="instance disk size in GB (default: 40)")
    vast_group.add_argument("--gpu", help="optional exact Vast.ai GPU name filter, e.g. RTX_4090")
    vast_group.add_argument("--vast-image", default=DEFAULT_VAST_IMAGE, help=f"Docker image on Vast.ai (default: {DEFAULT_VAST_IMAGE})")
    vast_group.add_argument("--instance-id", type=int, help="reuse an existing running Vast.ai instance ID instead of renting a new one")
    vast_group.add_argument("--keep-instance", action="store_true", help="do not destroy the Vast.ai instance after completion (for reuse or debugging)")

    args = parser.parse_args(argv)
    args.word = args.word.strip()
    if not args.word or not args.word.isprintable():
        parser.error("--word must be a non-empty printable phrase")
    if not args.language:
        args.language = detect_language(args.word)
        note(f"auto-detected language={args.language} ({LANGUAGES[args.language]})")
    if not args.model_id:
        args.model_id = derive_model_id(args.word)
        note(f"derived model_id={args.model_id}")
    if not re.fullmatch(r"[a-z0-9][a-z0-9._-]{0,63}", args.model_id):
        parser.error("invalid Capsulad --model-id")
    if args.output is None:
        stamp = time.strftime("%Y%m%d-%H%M%S")
        args.output = Path("wakeword-results") / f"{args.model_id}-{stamp}"
    if not 6 <= args.takes <= 1024 or not 1 <= args.batch_size <= 16 or not 0 <= args.seed < 2**64:
        parser.error("require 6–1024 takes, batch size 1–16 and an unsigned 64-bit seed")
    if not 1 <= args.candidate_seeds <= 10:
        parser.error("--candidate-seeds must be between 1 and 10")
    if args.max_price <= 0 or args.min_vram_gb < 8 or args.disk_gb < 20:
        parser.error("invalid Vast.ai resource bounds")

    def stop(_signum: int, _frame: object) -> None:
        raise KeyboardInterrupt

    signal.signal(signal.SIGTERM, stop)
    try:
        if args.local:
            train(args)
        else:
            run_on_vast(args)
    except KeyboardInterrupt:
        note("interrupted")
        return 130
    except subprocess.CalledProcessError as exc:
        cmd_name = Path(str(exc.cmd[0])).name if isinstance(exc.cmd, (list, tuple)) and exc.cmd else "subprocess"
        note(f"failed: {cmd_name} exited with status {exc.returncode}")
        return 1
    except (OSError, ValueError, RuntimeError, ImportError, VastError, corpus.CorpusError) as exc:
        note(f"failed: {exc}")
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
