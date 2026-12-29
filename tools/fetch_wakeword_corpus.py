#!/usr/bin/env python3
"""Fetch licence-clean wake-word negative corpora and write a source manifest.

The recipe was verified against the upstream licence statements:

* LibriSpeech (OpenSLR SLR12): CC-BY-4.0.
  https://www.openslr.org/12/  (md5sum.txt is authoritative)
* Microsoft MS-SNSD ``noise_train``: the Freesound clips are CC0-1.0; the
  DEMAND environment files are CC-BY-SA-3.0 and are deliberately excluded.
  https://github.com/microsoft/MS-SNSD
* Kevin MacLeod / Incompetech: CC-BY-4.0.
  https://incompetech.com/music/royalty-free/licenses/
  Catalog: https://incompetech.com/music/royalty-free/pieces.json

No NC/ND corpus is downloaded. This script writes only source manifests and
audio downloads; tools/build_wakeword_negatives.py validates the manifest,
runs ffmpeg and invokes the native oww exporter.

Commands::

    # Print exact URLs, licences, attributions and split recipe.
    python3 tools/fetch_wakeword_corpus.py plan

    # Download the already-selected ~16 min music and ~16 min noise.
    python3 tools/fetch_wakeword_corpus.py fetch \
        --out /tmp/capsulad-negative-corpus

    # Optional: build a manifest from extracted LibriSpeech FLACs.
    python3 tools/fetch_wakeword_corpus.py speech-manifest \
        --root /tmp/LibriSpeech --out /tmp/capsulad-negative-corpus/manifest-speech.json \
        --seconds-per-speaker 135

    # Combine manifests before building.
    python3 tools/fetch_wakeword_corpus.py merge \
        --input /tmp/capsulad-negative-corpus/manifest-noise-music.json \
        --input /tmp/capsulad-negative-corpus/manifest-speech.json \
        --out /tmp/capsulad-negative-corpus/manifest.json

    # Build the binary (the actual command to run after frontend review).
    python3 tools/build_wakeword_negatives.py \
        --manifest /tmp/capsulad-negative-corpus/manifest.json \
        --out /tmp/capsulad-negative-corpus/negatives.bin
"""

from __future__ import annotations

import argparse
import concurrent.futures
import gzip
import hashlib
import json
import os
import re
import shutil
import struct
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import unicodedata
import urllib.parse
import urllib.request
import wave
from pathlib import Path

_LOG_LOCK = threading.Lock()


def _log(message: str) -> None:
    with _LOG_LOCK:
        try:
            print(message, file=sys.stderr, flush=True)
        except (OSError, ValueError):
            pass

USER_AGENT = "capsulad-wakeword-corpus/1"

LIBRISPEECH_ATTRIBUTION = (
    "Vassil Panayotov, Guoguo Chen, Daniel Povey, Sanjeev Khudanpur (2015), "
    "LibriSpeech: an ASR corpus based on public domain audio books, ICASSP 2015"
)
INCOMPETECH_ATTRIBUTION = (
    "Kevin MacLeod (incompetech.com), Creative Commons Attribution 4.0, "
    "http://creativecommons.org/licenses/by/4.0/"
)
MS_SNSD_ATTRIBUTION = (
    "Microsoft MS-SNSD noise_train Freesound subset (individual clips CC0-1.0); "
    "DEMAND CC-BY-SA-3.0 files excluded"
)

SOURCES = {
    "librispeech": {
        "id": "librispeech",
        "url": "https://www.openslr.org/12/",
        "license": "CC-BY-4.0",
        "attribution": LIBRISPEECH_ATTRIBUTION,
        "language": "en",
    },
    "incompetech": {
        "id": "incompetech",
        "url": "https://incompetech.com/music/royalty-free/",
        "license": "CC-BY-4.0",
        "attribution": INCOMPETECH_ATTRIBUTION,
    },
    "ms-snsd-freesound": {
        "id": "ms-snsd-freesound",
        "url": "https://github.com/microsoft/MS-SNSD",
        "license": "CC0-1.0",
        "attribution": MS_SNSD_ATTRIBUTION,
    },
    "fleurs-ru": {
        "id": "fleurs-ru",
        "url": "https://huggingface.co/datasets/google/fleurs",
        "license": "CC-BY-4.0",
        "attribution": (
            "Google FLEURS (Conneau et al., 2022), CC-BY-4.0; "
            "https://huggingface.co/datasets/google/fleurs"
        ),
        "language": "ru",
    },
}

FLEURS_LANGUAGES = {
    "zh": ("cmn_hans_cn", "Chinese"),
    "en": ("en_us", "English"),
    "ja": ("ja_jp", "Japanese"),
    "ko": ("ko_kr", "Korean"),
    "de": ("de_de", "German"),
    "fr": ("fr_fr", "French"),
    "ru": ("ru_ru", "Russian"),
    "pt": ("pt_br", "Portuguese"),
    "es": ("es_419", "Spanish"),
    "it": ("it_it", "Italian"),
}

FLEURS_RU_DEV = {
    "primary": "https://huggingface.co/datasets/google/fleurs",
    "url": "https://huggingface.co/datasets/google/fleurs/resolve/main/data/ru_ru/audio/dev.tar.gz",
    "tsv_url": "https://huggingface.co/datasets/google/fleurs/resolve/main/data/ru_ru/dev.tsv",
    "bytes": 187377526,
    "sha256": "4dc533cd0f312f749bd6d0fe968f3183288d938e07ed97dc141d9f10570457f9",
    "metadata": "data/ru_ru/dev.tsv",
    "license": "CC-BY-4.0",
    "language": "ru",
}


def fleurs_source(language: str) -> dict:
    if language == "ru":
        return SOURCES["fleurs-ru"]
    if language not in FLEURS_LANGUAGES:
        fail(f"unsupported FLEURS language {language!r} (supported: {', '.join(sorted(FLEURS_LANGUAGES))})")
    return {
        "id": f"fleurs-{language}",
        "url": "https://huggingface.co/datasets/google/fleurs",
        "license": "CC-BY-4.0",
        "attribution": (
            "Google FLEURS (Conneau et al., 2022), CC-BY-4.0; "
            "https://huggingface.co/datasets/google/fleurs"
        ),
        "language": language,
    }


def fleurs_dev_spec(language: str) -> dict:
    return fleurs_split_spec(language, "dev")


def fleurs_split_spec(language: str, split_name: str = "dev") -> dict:
    if language == "ru" and split_name == "dev":
        return FLEURS_RU_DEV
    if language not in FLEURS_LANGUAGES:
        fail(f"unsupported FLEURS language {language!r}")
    code, _ = FLEURS_LANGUAGES[language]
    return {
        "primary": "https://huggingface.co/datasets/google/fleurs",
        "url": f"https://huggingface.co/datasets/google/fleurs/resolve/main/data/{code}/audio/{split_name}.tar.gz",
        "tsv_url": f"https://huggingface.co/datasets/google/fleurs/resolve/main/data/{code}/{split_name}.tsv",
        "metadata": f"data/{code}/{split_name}.tsv",
        "license": "CC-BY-4.0",
        "language": language,
    }


def _normalize_text(text: str) -> str:
    # Insert word boundaries between CJK/Hangul and Latin/Cyrillic/digit runs
    # so mixed-script phrases like '播放Alexa' or 'Alexaを起動' tokenize cleanly.
    spaced = re.sub(
        r"([\u3040-\u30ff\u4e00-\u9fff\uac00-\ud7af\u1100-\u11ff])([A-Za-z0-9\u0400-\u04ff])",
        r"\1 \2",
        text,
    )
    spaced = re.sub(
        r"([A-Za-z0-9\u0400-\u04ff])([\u3040-\u30ff\u4e00-\u9fff\uac00-\ud7af\u1100-\u11ff])",
        r"\1 \2",
        spaced,
    )
    cleaned = re.sub(r"[^\w\s]", " ", spaced.casefold().replace("ё", "е"))
    return " ".join(cleaned.split())


def _is_unsegmented_or_agglutinative_script(text: str) -> bool:
    return bool(re.search(r"[\u3040-\u30ff\u4e00-\u9fff\uac00-\ud7af\u1100-\u11ff]", text))


CYRILLIC_TRANSLIT = {
    "а": "a", "б": "b", "в": "v", "г": "g", "д": "d", "е": "e", "ё": "e",
    "ж": "zh", "з": "z", "и": "i", "й": "y", "к": "k", "л": "l", "м": "m",
    "н": "n", "о": "o", "п": "p", "р": "r", "с": "s", "т": "t", "у": "u",
    "ф": "f", "х": "h", "ц": "ts", "ч": "ch", "ш": "sh", "щ": "shch",
    "ъ": "", "ы": "y", "ь": "", "э": "e", "ю": "yu", "я": "ya",
}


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


def canonical_latin_token(token: str) -> str | None:
    """Return canonical ASCII transliteration for a Cyrillic/Latin token, or None if untranslatable."""
    if not token:
        return None
    tr = transliterate_word(token)
    if not tr or re.search(r"[^a-z0-9]", tr):
        return None
    tr = tr.replace("c", "k")
    return re.sub(r"(.)\1+", r"\1", tr)


def canonical_latin_phrase(norm_text: str) -> list[str] | None:
    """Transliterate every token in norm_text to canonical ASCII; returns None if any token fails."""
    tokens = norm_text.split()
    if not tokens:
        return None
    out: list[str] = []
    for tok in tokens:
        canon = canonical_latin_token(tok)
        if canon is None:
            return None
        out.append(canon)
    return out


def text_contains_phrase(text: str, phrase: str, *, allow_compound_substring: bool = False) -> bool:
    """Script-aware containment check supporting space-delimited, CJK, Hangul, and cross-script text.

    For unsegmented/agglutinative scripts (Chinese/Japanese Han & Kana, Korean
    Hangul where particles attach directly to nouns like '날씨가'), matches any
    non-empty normalized phrase as a contiguous substring after removing spaces.
    For space-delimited scripts, matches exact whole token sequences, canonical
    transliteration token sequences (catching cross-script forms like
    'hello Li' for 'Ли' or 'привет Commandir' for 'Командир'), and optionally
    >= 3-char substrings when allow_compound_substring=True.
    """
    norm_text = _normalize_text(text)
    norm_phrase = _normalize_text(phrase)
    if not norm_text or not norm_phrase:
        return False
    compact_text = norm_text.replace(" ", "")
    compact_phrase = norm_phrase.replace(" ", "")
    if _is_unsegmented_or_agglutinative_script(norm_phrase):
        return bool(compact_phrase) and compact_phrase in compact_text
    if f" {norm_phrase} " in f" {norm_text} ":
        return True
    canon_p = canonical_latin_phrase(norm_phrase)
    if canon_p:
        t_tokens = [canonical_latin_token(tok) or tok for tok in norm_text.split()]
        n = len(canon_p)
        for i in range(len(t_tokens) - n + 1):
            if t_tokens[i : i + n] == canon_p:
                return True
    if allow_compound_substring and len(compact_phrase) >= 3 and compact_phrase in compact_text:
        return True
    return False


def _text_matches_excluded(text: str, excluded: list[str]) -> bool:
    if not text or not excluded:
        return False
    for term in excluded:
        if text_contains_phrase(text, term, allow_compound_substring=True):
            return True
    return False


def load_librispeech_transcripts(roots: list[Path]) -> dict[str, str]:
    transcripts: dict[str, str] = {}
    for root in roots:
        for trans in root.rglob("*.trans.txt"):
            try:
                for line in trans.read_text(encoding="utf-8", errors="replace").splitlines():
                    parts = line.strip().split(None, 1)
                    if len(parts) == 2:
                        transcripts[parts[0]] = parts[1]
            except OSError:
                continue
    return transcripts


def load_fleurs_metadata(
    tsv_path: Path | None, root: Path, split_name: str = "dev"
) -> tuple[dict[str, str], dict[str, str]]:
    """Return (filename -> transcript, filename -> connected_group_id) from a FLEURS TSV.

    Records sharing EITHER the same utterance ID OR the same normalized
    transcript text are merged into one connected group via union-find so
    repeated prompts never cross train/tune/test splits.
    """
    tsv_name = f"{split_name}.tsv"
    candidates = [tsv_path] if tsv_path is not None else [root / tsv_name, root.parent / tsv_name]
    transcripts: dict[str, str] = {}
    raw_rows: list[tuple[str, str, str]] = []
    for path in candidates:
        if path is None or not path.is_file():
            continue
        for line in path.read_text(encoding="utf-8", errors="replace").splitlines():
            cols = line.split("\t")
            if len(cols) >= 3:
                # FLEURS dev.tsv: id, filename, raw_transcription, transcription, ...
                utt_id = cols[0].strip()
                filename = Path(cols[1].strip()).name
                raw_text = cols[2].strip()
                norm_text = cols[3].strip() if len(cols) >= 4 else ""
                combined = f"{raw_text} {norm_text}".strip()
                norm_key = _normalize_text(norm_text or raw_text)
                transcripts[filename] = combined
                raw_rows.append((filename, utt_id, norm_key))
        if raw_rows:
            break

    parent: dict[str, str] = {}

    def find(x: str) -> str:
        while parent.get(x, x) != x:
            parent[x] = parent.get(parent[x], parent[x])
            x = parent[x]
        return x

    def union(a: str, b: str) -> None:
        ra, rb = find(a), find(b)
        if ra != rb:
            if ra < rb:
                parent[rb] = ra
            else:
                parent[ra] = rb

    by_utt: dict[str, str] = {}
    by_text: dict[str, str] = {}
    for filename, utt_id, norm_key in raw_rows:
        parent.setdefault(filename, filename)
        if utt_id:
            if utt_id in by_utt:
                union(filename, by_utt[utt_id])
            else:
                by_utt[utt_id] = filename
        if norm_key:
            if norm_key in by_text:
                union(filename, by_text[norm_key])
            else:
                by_text[norm_key] = filename

    groups = {filename: find(filename) for filename, _, _ in raw_rows}
    return transcripts, groups


def load_fleurs_transcripts(tsv_path: Path | None, root: Path, split_name: str = "dev") -> dict[str, str]:
    transcripts, _ = load_fleurs_metadata(tsv_path, root, split_name=split_name)
    return transcripts


def load_fleurs_sentences(tsv_path: Path | None, root: Path, split_name: str = "dev") -> dict[str, str]:
    """Return filename -> canonical normalized sentence text from a FLEURS TSV."""
    tsv_name = f"{split_name}.tsv"
    candidates = [tsv_path] if tsv_path is not None else [root / tsv_name, root.parent / tsv_name]
    sentences: dict[str, str] = {}
    for path in candidates:
        if path is None or not path.is_file():
            continue
        for line in path.read_text(encoding="utf-8", errors="replace").splitlines():
            cols = line.split("\t")
            if len(cols) >= 3:
                filename = Path(cols[1].strip()).name
                raw_text = cols[2].strip()
                norm_text = cols[3].strip() if len(cols) >= 4 else ""
                norm_key = _normalize_text(norm_text or raw_text)
                if norm_key:
                    sentences[filename] = norm_key
        if sentences:
            break
    return sentences

LIBRISPEECH_ARCHIVES = {
    "dev-clean": {
        "url": "https://us.openslr.org/resources/12/dev-clean.tar.gz",
        "mirror": "https://openslr.elda.org/resources/12/dev-clean.tar.gz",
        "mirrors": [
            "https://us.openslr.org/resources/12/dev-clean.tar.gz",
            "https://openslr.elda.org/resources/12/dev-clean.tar.gz",
            "https://www.openslr.org/resources/12/dev-clean.tar.gz",
            "https://openslr.trmal.net/resources/12/dev-clean.tar.gz",
        ],
        "md5": "42e2234ba48799c1f50f24a7926300a1",
        "size": "337M",
    },
    "test-clean": {
        "url": "https://us.openslr.org/resources/12/test-clean.tar.gz",
        "mirror": "https://openslr.elda.org/resources/12/test-clean.tar.gz",
        "mirrors": [
            "https://us.openslr.org/resources/12/test-clean.tar.gz",
            "https://openslr.elda.org/resources/12/test-clean.tar.gz",
            "https://www.openslr.org/resources/12/test-clean.tar.gz",
            "https://openslr.trmal.net/resources/12/test-clean.tar.gz",
        ],
        "md5": "32fa31d27d2e1cad72775fee3f4849a9",
        "size": "346M",
    },
    "train-clean-100": {
        "url": "https://us.openslr.org/resources/12/train-clean-100.tar.gz",
        "mirror": "https://openslr.elda.org/resources/12/train-clean-100.tar.gz",
        "mirrors": [
            "https://us.openslr.org/resources/12/train-clean-100.tar.gz",
            "https://openslr.elda.org/resources/12/train-clean-100.tar.gz",
            "https://www.openslr.org/resources/12/train-clean-100.tar.gz",
            "https://openslr.trmal.net/resources/12/train-clean-100.tar.gz",
        ],
        "md5": "2a93770f6d5c6c964bc36631d331a522",
        "size": "6.3G",
    },
}

# Six distinct Kevin MacLeod tracks, ~16.4 min total. Whole-file splits.
MUSIC_TRACKS = [
    {"file": "Carefree.mp3", "seconds": 205, "split": "train"},
    {"file": "Local Forecast - Elevator.mp3", "seconds": 189, "split": "train"},
    {"file": "Cipher2.mp3", "seconds": 231, "split": "tune"},
    {"file": "Monkeys Spinning Monkeys.mp3", "seconds": 125, "split": "tune"},
    {"file": "Sneaky Snitch.mp3", "seconds": 137, "split": "test"},
    {"file": "Investigations.mp3", "seconds": 94, "split": "test"},
]
MUSIC_URL_BASE = "https://incompetech.com/music/royalty-free/mp3-royaltyfree/"

# MS-SNSD "noise_train" files that are actually DEMAND (CC-BY-SA-3.0). They are
# 5 min / 9,600,172-byte files. Everything else in noise_train is Freesound CC0.
DEMAND_FILES = {
    "Bus_1.wav",
    "CafeTeria_1.wav",
    "Cafe_1.wav",
    "Car_1.wav",
    "Field_1.wav",
    "Hallway_1.wav",
    "Kitchen_1.wav",
    "LivingRoom_1.wav",
    "Metro_1.wav",
    "Office_1.wav",
    "Park_1.wav",
    "Restaurant_1.wav",
    "Square_1.wav",
    "Station_1.wav",
    "Traffic_1.wav",
    "Washing_1.wav",
}
DEMAND_SIZE = 9_600_172
NOISE_URL_BASE = "https://raw.githubusercontent.com/microsoft/MS-SNSD/master/noise_train/"

# The 19 CC0 Freesound clips already selected for the capsule (about 16 min).
# The split keeps every clip whole and gives each split several noise types.
NOISE_FILES = {
    "train": [
        "AirConditioner_1.wav",
        "AirConditioner_2.wav",
        "AirConditioner_3.wav",
        "Typing_1.wav",
        "Typing_2.wav",
        "ShuttingDoor_1.wav",
        "ShuttingDoor_2.wav",
        "VacuumCleaner_1.wav",
        "VacuumCleaner_4.wav",
        "WasherDryer_1.wav",
    ],
    "tune": [
        "AirConditioner_4.wav",
        "Typing_3.wav",
        "ShuttingDoor_3.wav",
        "VacuumCleaner_2.wav",
        "WasherDryer_3.wav",
    ],
    "test": [
        "Typing_4.wav",
        "ShuttingDoor_4.wav",
        "VacuumCleaner_3.wav",
        "WasherDryer_2.wav",
    ],
}


def fail(message: str) -> "None":
    raise SystemExit(f"fetch-wakeword-corpus: error: {message}")


def request(url: str) -> urllib.request.Request:
    return urllib.request.Request(url, headers={"User-Agent": USER_AGENT})


def _format_size(num_bytes: float) -> str:
    if num_bytes >= 1 << 20:
        return f"{num_bytes / (1 << 20):.1f} MiB"
    if num_bytes >= 1 << 10:
        return f"{num_bytes / (1 << 10):.0f} KiB"
    return f"{int(num_bytes)} B"


class SlowDownloadError(IOError):
    """Raised when a mirror falls below the minimum throughput threshold."""


RANGED_DOWNLOAD_MIN_BYTES = 16 << 20  # 16 MiB
DEFAULT_MIN_MIRROR_BPS = 256 * 1024   # 256 KiB/s
DEFAULT_MIN_MIRROR_GRACE_S = 10.0


def _probe_range_total(url: str, *, timeout: float = 20.0) -> int | None:
    """Return total byte length if url supports HTTP 206 byte ranges, else None."""
    req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT, "Range": "bytes=0-0"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            if resp.status != 206:
                return None
            cr = resp.headers.get("Content-Range", "")
            match = re.match(r"bytes\s+0-0/(\d+)$", cr.strip())
            if not match:
                return None
            return int(match.group(1))
    except Exception:
        return None


def _download_ranged(
    url: str,
    dest: Path,
    *,
    total: int,
    connections: int,
    min_speed_bps: float = 0.0,
    min_speed_grace_s: float = DEFAULT_MIN_MIRROR_GRACE_S,
) -> None:
    """Download url into dest using parallel HTTP byte-range connections."""
    n_parts = max(2, min(int(connections), 8))
    part_size = (total + n_parts - 1) // n_parts
    ranges = [
        (i * part_size, min(total - 1, (i + 1) * part_size - 1))
        for i in range(n_parts)
        if i * part_size < total
    ]
    fd, tmp_name = tempfile.mkstemp(prefix=dest.name + ".", suffix=".part", dir=str(dest.parent))
    try:
        os.ftruncate(fd, total)
        started = time.monotonic()
        state_lock = threading.Lock()
        received = 0
        last_report = started
        abort = threading.Event()
        first_err: list[Exception] = []

        def fetch_part(lo: int, hi: int) -> None:
            nonlocal received, last_report
            want = hi - lo + 1
            pos = lo
            got = 0
            req = urllib.request.Request(
                url, headers={"User-Agent": USER_AGENT, "Range": f"bytes={lo}-{hi}"}
            )
            try:
                with urllib.request.urlopen(req, timeout=60) as resp:
                    if resp.status != 206:
                        raise IOError(f"{url}: expected HTTP 206 for range {lo}-{hi}, got {resp.status}")
                    while not abort.is_set():
                        chunk = resp.read(1 << 17)
                        if not chunk:
                            break
                        if got + len(chunk) > want:
                            chunk = chunk[: want - got]
                        os.pwrite(fd, chunk, pos)
                        pos += len(chunk)
                        got += len(chunk)
                        with state_lock:
                            received += len(chunk)
                            now = time.monotonic()
                            elapsed = max(0.001, now - started)
                            speed = received / elapsed
                            if now - last_report >= 2.0:
                                pct = min(100.0, received * 100.0 / total)
                                _log(
                                    f"fetch-wakeword-corpus: {dest.name}: "
                                    f"{_format_size(received)}/{_format_size(total)} "
                                    f"({pct:.0f}%, {_format_size(speed)}/s)"
                                )
                                last_report = now
                            if (
                                min_speed_bps > 0
                                and elapsed >= min_speed_grace_s
                                and speed < min_speed_bps
                            ):
                                if not first_err:
                                    first_err.append(
                                        SlowDownloadError(
                                            f"{dest.name} too slow ({_format_size(speed)}/s < {_format_size(min_speed_bps)}/s)"
                                        )
                                    )
                                abort.set()
                                return
                        if got >= want:
                            break
                if not abort.is_set() and got != want:
                    raise IOError(f"truncated range {lo}-{hi} for {dest.name}: got {got} of {want} bytes")
            except Exception as exc:
                with state_lock:
                    if not first_err:
                        first_err.append(exc)
                abort.set()

        with concurrent.futures.ThreadPoolExecutor(max_workers=len(ranges)) as pool:
            futs = [pool.submit(fetch_part, lo, hi) for lo, hi in ranges]
            for fut in futs:
                fut.result()
        if first_err:
            raise first_err[0]
        if received != total:
            raise IOError(f"truncated ranged download for {dest.name}: got {received} of {total} bytes")
        os.fsync(fd)
        os.close(fd)
        fd = -1
        os.replace(tmp_name, dest)
        elapsed = max(0.001, time.monotonic() - started)
        _log(
            f"fetch-wakeword-corpus: saved {dest.name} "
            f"({_format_size(received)} in {elapsed:.1f}s, {_format_size(received / elapsed)}/s, {len(ranges)} streams)"
        )
    except BaseException:
        if fd >= 0:
            try:
                os.close(fd)
            except OSError:
                pass
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def download(
    url: str,
    dest: Path,
    force: bool = False,
    retries: int = 3,
    *,
    connections: int = 1,
    min_speed_bps: float = 0.0,
    min_speed_grace_s: float = DEFAULT_MIN_MIRROR_GRACE_S,
) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    if dest.exists() and not force and dest.stat().st_size > 0:
        _log(f"fetch-wakeword-corpus: reuse {dest.name}")
        return
    last_exc: Exception | None = None
    for attempt in range(1, retries + 1):
        prefix = f" (retry {attempt}/{retries})" if attempt > 1 else ""
        _log(f"fetch-wakeword-corpus: GET {url}{prefix}")
        if connections > 1:
            ranged_total = _probe_range_total(url)
            if ranged_total is not None and ranged_total >= RANGED_DOWNLOAD_MIN_BYTES:
                try:
                    _download_ranged(
                        url,
                        dest,
                        total=ranged_total,
                        connections=connections,
                        min_speed_bps=min_speed_bps,
                        min_speed_grace_s=min_speed_grace_s,
                    )
                    return
                except SlowDownloadError:
                    raise
                except Exception as exc:
                    last_exc = exc
                    if attempt < retries:
                        _log(f"fetch-wakeword-corpus: warning: ranged {dest.name} failed ({exc}); retrying")
                        time.sleep(2 * attempt)
                        continue
                    # Fall through to single-stream download on final attempt if range failed.
        fd, tmp_name = tempfile.mkstemp(prefix=dest.name + ".", suffix=".part", dir=str(dest.parent))
        try:
            started = time.monotonic()
            last_report = started
            received = 0
            with os.fdopen(fd, "wb") as out:
                with urllib.request.urlopen(request(url), timeout=60) as response:
                    if response.status != 200:
                        fail(f"{url}: HTTP {response.status}")
                    raw_len = response.headers.get("Content-Length")
                    total = int(raw_len) if raw_len and raw_len.isdigit() else 0
                    while True:
                        chunk = response.read(1 << 17)
                        if not chunk:
                            break
                        out.write(chunk)
                        received += len(chunk)
                        now = time.monotonic()
                        elapsed = max(0.001, now - started)
                        speed = received / elapsed
                        if now - last_report >= 2.0:
                            if total > 0:
                                pct = min(100.0, received * 100.0 / total)
                                _log(
                                    f"fetch-wakeword-corpus: {dest.name}: "
                                    f"{_format_size(received)}/{_format_size(total)} "
                                    f"({pct:.0f}%, {_format_size(speed)}/s)"
                                )
                            else:
                                _log(
                                    f"fetch-wakeword-corpus: {dest.name}: "
                                    f"{_format_size(received)} ({_format_size(speed)}/s)"
                                )
                            last_report = now
                        if (
                            min_speed_bps > 0
                            and elapsed >= min_speed_grace_s
                            and speed < min_speed_bps
                        ):
                            raise SlowDownloadError(
                                f"{dest.name} too slow ({_format_size(speed)}/s < {_format_size(min_speed_bps)}/s)"
                            )
                out.flush()
                os.fsync(out.fileno())
            if received == 0:
                fail(f"{url}: empty download")
            if total > 0 and received != total:
                raise IOError(f"truncated download for {dest.name}: got {received} of {total} bytes")
            os.replace(tmp_name, dest)
            elapsed = max(0.001, time.monotonic() - started)
            _log(
                f"fetch-wakeword-corpus: saved {dest.name} "
                f"({_format_size(received)} in {elapsed:.1f}s, {_format_size(received / elapsed)}/s)"
            )
            return
        except SystemExit:
            try:
                os.unlink(tmp_name)
            except OSError:
                pass
            raise
        except SlowDownloadError:
            try:
                os.unlink(tmp_name)
            except OSError:
                pass
            raise
        except Exception as exc:
            try:
                os.unlink(tmp_name)
            except OSError:
                pass
            last_exc = exc
            if attempt < retries:
                _log(f"fetch-wakeword-corpus: warning: {dest.name} download failed ({exc}); retrying")
                time.sleep(2 * attempt)
    assert last_exc is not None
    raise last_exc


def download_with_mirrors(
    urls: list[str],
    dest: Path,
    *,
    force: bool = False,
    connections: int = 6,
    min_speed_bps: float = DEFAULT_MIN_MIRROR_BPS,
    min_speed_grace_s: float = DEFAULT_MIN_MIRROR_GRACE_S,
) -> None:
    """Try mirror URLs in order, switching immediately if a non-final mirror errors or crawls."""
    last_exc: Exception | None = None
    for idx, url in enumerate(urls):
        is_last = idx == len(urls) - 1
        try:
            download(
                url,
                dest,
                force=force,
                retries=2 if is_last else 1,
                connections=connections,
                min_speed_bps=0.0 if is_last else min_speed_bps,
                min_speed_grace_s=min_speed_grace_s,
            )
            return
        except Exception as exc:
            last_exc = exc
            if not is_last:
                _log(f"fetch-wakeword-corpus: mirror {idx + 1}/{len(urls)} failed ({exc}); trying next mirror")
    assert last_exc is not None
    raise last_exc


DEFAULT_DOWNLOAD_WORKERS = 12


def download_many(
    jobs: list[tuple[str, Path]],
    *,
    force: bool = False,
    max_workers: int = DEFAULT_DOWNLOAD_WORKERS,
) -> None:
    """Download multiple assets concurrently, bounded by max_workers."""
    if not jobs:
        return
    workers = max(1, min(int(max_workers), len(jobs)))
    if workers == 1:
        for url, dest in jobs:
            download(url, dest, force=force)
        return
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        futures = [pool.submit(download, url, dest, force) for url, dest in jobs]
        for fut in concurrent.futures.as_completed(futures):
            fut.result()


def md5_file(path: Path) -> str:
    digest = hashlib.md5()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _probe_duration_fast(path: Path) -> float | None:
    """Read WAV/FLAC duration directly from container headers without spawning ffprobe."""
    suffix = path.suffix.lower()
    if suffix == ".wav":
        try:
            with wave.open(str(path), "rb") as wav:
                rate = wav.getframerate()
                frames = wav.getnframes()
                if rate > 0 and frames > 0:
                    return frames / float(rate)
        except (wave.Error, EOFError, OSError):
            return None
    elif suffix == ".flac":
        try:
            with path.open("rb") as fh:
                hdr = fh.read(42)
            if len(hdr) == 42 and hdr[:4] == b"fLaC" and (hdr[4] & 0x7F) == 0:
                block_len = (hdr[5] << 16) | (hdr[6] << 8) | hdr[7]
                if block_len >= 34:
                    packed = struct.unpack(">Q", hdr[18:26])[0]
                    sample_rate = (packed >> 44) & 0xFFFFF
                    total_samples = packed & 0xFFFFFFFFF
                    if sample_rate > 0 and total_samples > 0:
                        return total_samples / float(sample_rate)
        except OSError:
            return None
    return None


def probe_duration(path: Path, ffprobe: str) -> float:
    fast = _probe_duration_fast(path)
    if fast is not None:
        return fast
    cmd = [
        ffprobe,
        "-v",
        "error",
        "-show_entries",
        "format=duration",
        "-of",
        "csv=p=0",
        str(path),
    ]
    try:
        proc = subprocess.run(cmd, capture_output=True, text=True)
    except FileNotFoundError:
        fail(f"ffprobe not found: {ffprobe!r} (use --ffprobe PATH)")
    if proc.returncode != 0:
        fail(f"ffprobe failed for {path}: {proc.stderr.strip()}")
    try:
        return float(proc.stdout.strip().splitlines()[0])
    except (ValueError, IndexError):
        fail(f"ffprobe returned no duration for {path}")


def media_plan() -> dict:
    music = []
    for track in MUSIC_TRACKS:
        music.append(
            {
                "file": track["file"],
                "url": MUSIC_URL_BASE + urllib.parse.quote(track["file"], safe=""),
                "seconds": track["seconds"],
                "split": track["split"],
                "license": "CC-BY-4.0",
            }
        )
    noise = []
    for split, files in NOISE_FILES.items():
        for name in files:
            if name in DEMAND_FILES:
                fail(f"internal recipe error: {name} is a DEMAND file")
            noise.append(
                {
                    "file": name,
                    "url": NOISE_URL_BASE + urllib.parse.quote(name, safe=""),
                    "split": split,
                    "license": "CC0-1.0",
                    "source_ref": "noise_train/" + name,
                }
            )
    return {
        "sources": list(SOURCES.values()),
        "music": {
            "url_base": MUSIC_URL_BASE,
            "license_page": "https://incompetech.com/music/royalty-free/licenses/",
            "catalog": "https://incompetech.com/music/royalty-free/pieces.json",
            "tracks": music,
            "total_seconds": sum(t["seconds"] for t in MUSIC_TRACKS),
        },
        "noise": {
            "url_base": NOISE_URL_BASE,
            "excluded_demand_files": sorted(DEMAND_FILES),
            "excluded_size": DEMAND_SIZE,
            "files": noise,
        },
        "speech": {
            "archives": LIBRISPEECH_ARCHIVES,
            "attribution": LIBRISPEECH_ATTRIBUTION,
            "fleurs_ru_dev": FLEURS_RU_DEV,
            "recommendation": (
                "Use dev-clean for train/tune speakers and test-clean for test "
                "speakers; keep every speaker whole and cap about 135 s per speaker. "
                "FLEURS ru dev provides about 30 min of Russian speech after "
                "extraction; keep each WAV whole and record source.language=ru."
            ),
        },
        "builder_command": (
            "python3 tools/build_wakeword_negatives.py "
            "--manifest <manifest.json> --out <negatives.bin>"
        ),
    }


def build_manifest_from_media(
    out: Path,
    ffprobe: str,
    force: bool,
    *,
    max_workers: int = DEFAULT_DOWNLOAD_WORKERS,
    manifest_out: Path | None = None,
) -> dict:
    sources = [SOURCES["incompetech"], SOURCES["ms-snsd-freesound"]]
    jobs: list[tuple[str, Path]] = []
    # Queue fast GitHub noise clips alongside throttled Incompetech tracks so
    # slow music downloads never starve the smaller WAV downloads.
    for split, files in NOISE_FILES.items():
        for name in files:
            if name in DEMAND_FILES:
                fail(f"refusing DEMAND file {name}")
            jobs.append((NOISE_URL_BASE + urllib.parse.quote(name, safe=""), out / "noise" / name))
    for track in MUSIC_TRACKS:
        name = track["file"]
        jobs.append((MUSIC_URL_BASE + urllib.parse.quote(name, safe=""), out / "music" / name))

    download_many(jobs, force=force, max_workers=max_workers)

    probe_paths = [out / "music" / track["file"] for track in MUSIC_TRACKS] + [
        out / "noise" / name for files in NOISE_FILES.values() for name in files
    ]
    durations: dict[Path, float] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=min(8, max(1, len(probe_paths)))) as pool:
        future_map = {pool.submit(probe_duration, p, ffprobe): p for p in probe_paths}
        for fut in concurrent.futures.as_completed(future_map):
            durations[future_map[fut]] = fut.result()

    streams = []
    total = 0.0
    for track in MUSIC_TRACKS:
        name = track["file"]
        dest = out / "music" / name
        url = MUSIC_URL_BASE + urllib.parse.quote(name, safe="")
        seconds = durations[dest]
        total += seconds
        if abs(seconds - track["seconds"]) > max(3.0, track["seconds"] * 0.05):
            _log(
                f"fetch-wakeword-corpus: warning: {name} duration {seconds:.1f}s "
                f"differs from catalog {track['seconds']}s"
            )
        streams.append(
            {
                "id": "incompetech-" + Path(name).stem.lower().replace(" ", "-"),
                "source_id": "incompetech",
                "path": str(dest.relative_to(out)),
                "url": url,
                "kind": "music",
                "split": track["split"],
            }
        )
    for split, files in NOISE_FILES.items():
        for name in files:
            dest = out / "noise" / name
            url = NOISE_URL_BASE + urllib.parse.quote(name, safe="")
            seconds = durations[dest]
            if seconds <= 0:
                fail(f"{dest}: no audio")
            total += seconds
            streams.append(
                {
                    "id": "ms-snsd-" + Path(name).stem.lower().replace("_", "-"),
                    "source_id": "ms-snsd-freesound",
                    "path": str(dest.relative_to(out)),
                    "url": url,
                    "source_ref": "noise_train/" + name,
                    "kind": "noise",
                    "split": split,
                }
            )
    manifest = {"version": 1, "sources": sources, "streams": streams}
    manifest_path = (manifest_out.expanduser().resolve() if manifest_out is not None else (out / "manifest-noise-music.json"))
    if manifest_path.parent.resolve() != out.resolve():
        for s in streams:
            s["path"] = str((out / s["path"]).resolve())
    manifest_path.parent.mkdir(parents=True, exist_ok=True)
    tmp_manifest = manifest_path.with_suffix(".json.tmp")
    tmp_manifest.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    os.replace(tmp_manifest, manifest_path)
    _log(
        f"fetch-wakeword-corpus: wrote {manifest_path} "
        f"({len(streams)} streams, {total / 60:.1f} min)"
    )
    _log(
        "fetch-wakeword-corpus: next: python3 tools/build_wakeword_negatives.py "
        f"--manifest {manifest_path} --out {out / 'negatives.bin'}"
    )
    return manifest


def librispeech_set(path: Path, root: Path) -> str:
    try:
        parts = path.relative_to(root).parts
    except ValueError:
        parts = path.parts
    for known in LIBRISPEECH_ARCHIVES:
        if known in parts:
            return known
    for part in parts:
        if part.endswith("-clean") or part.startswith("train-clean"):
            return part
    return ""


def speaker_of(path: Path, root: Path) -> str:
    try:
        parts = path.relative_to(root).parts
    except ValueError:
        parts = path.parts
    for marker in LIBRISPEECH_ARCHIVES:
        if marker in parts:
            index = parts.index(marker)
            if index + 1 < len(parts):
                return parts[index + 1]
    stem = path.stem
    if "-" in stem:
        return stem.split("-", 1)[0]
    return path.parent.name


def assign_speakers(groups: dict[str, dict[str, list[Path]]]) -> dict[str, str]:
    """Return (set, speaker) -> split, keeping every speaker whole."""
    result: dict[str, str] = {}
    dev_speakers: list[tuple[str, str]] = []
    test_speakers: list[tuple[str, str]] = []
    other_speakers: list[tuple[str, str]] = []
    for set_name, speakers in groups.items():
        for speaker in speakers:
            key = (set_name, speaker)
            low = (set_name + "/" + speaker).lower()
            if "test" in low:
                test_speakers.append(key)
            elif "dev" in low:
                dev_speakers.append(key)
            else:
                other_speakers.append(key)
    for index, key in enumerate(sorted(dev_speakers)):
        result["/".join(key)] = "train" if index % 2 == 0 else "tune"
    for key in sorted(test_speakers):
        result["/".join(key)] = "test"
    ordered = sorted(other_speakers)
    for index, key in enumerate(ordered):
        if len(ordered) >= 3 and index >= int(len(ordered) * 0.8):
            split = "test"
        elif len(ordered) >= 3 and index >= int(len(ordered) * 0.6):
            split = "tune"
        else:
            split = "train"
        result["/".join(key)] = split
    return result


def speech_manifest(args: argparse.Namespace) -> dict:
    roots = [Path(r).expanduser().resolve() for r in args.root]
    for root in roots:
        if not root.is_dir():
            fail(f"speech root is not a directory: {root}")
    groups: dict[str, dict[str, list[Path]]] = {}
    files: dict[tuple[str, str], list[Path]] = {}
    for root in roots:
        for path in sorted(root.rglob("*.flac")):
            set_name = librispeech_set(path, root)
            speaker = speaker_of(path, root)
            files.setdefault((set_name, speaker), []).append(path)
            groups.setdefault(set_name, {}).setdefault(speaker, []).append(path)
    if not files:
        fail("no .flac files found under --root")
    split_map = assign_speakers(groups)
    excluded_terms = list(getattr(args, "exclude_text", None) or [])
    transcripts = load_librispeech_transcripts(roots) if excluded_terms else {}
    if excluded_terms and not transcripts:
        fail("wakeword exclusion requested for LibriSpeech, but no *.trans.txt transcripts were found")
    excluded_count = 0
    unresolved_count = 0
    mapped_count = 0
    streams = []
    total_seconds = 0.0
    for (set_name, speaker), paths in sorted(files.items()):
        split = split_map.get(f"{set_name}/{speaker}", "train")
        budget = float(args.seconds_per_speaker)
        used = 0.0
        for path in sorted(paths, key=lambda p: p.name):
            if excluded_terms:
                text = transcripts.get(path.stem)
                if not text or not _normalize_text(text):
                    unresolved_count += 1
                    continue
                mapped_count += 1
                if _text_matches_excluded(text, excluded_terms):
                    excluded_count += 1
                    continue
            duration = probe_duration(path, args.ffprobe)
            if duration < args.min_duration:
                continue
            if used + duration > budget and used > 0:
                break
            used += duration
            total_seconds += duration
            archive = LIBRISPEECH_ARCHIVES.get(set_name, {})
            relative = path.name
            for root in roots:
                try:
                    relative = str(path.relative_to(root))
                    break
                except ValueError:
                    continue
            streams.append(
                {
                    "id": (
                        "ls-"
                        + (set_name or "speech")
                        + "-"
                        + speaker
                        + "-"
                        + path.stem
                    ),
                    "source_id": "librispeech",
                    "path": str(path),
                    "url": archive.get("url", SOURCES["librispeech"]["url"]),
                    "source_ref": relative,
                    "kind": "speech",
                    "split": split,
                    "group": f"ls:{set_name or 'speech'}:{speaker}",
                }
            )
        if used == 0:
            _log(
                f"fetch-wakeword-corpus: warning: no usable audio for "
                f"{set_name}/{speaker}"
            )
    if not streams:
        fail("speech manifest would be empty")
    manifest = {
        "version": 1,
        "sources": [SOURCES["librispeech"]],
        "streams": streams,
    }
    out = Path(args.out).expanduser().resolve()
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    by_split: dict[str, int] = {}
    for stream in streams:
        by_split[stream["split"]] = by_split.get(stream["split"], 0) + 1
    _log(
        f"fetch-wakeword-corpus: wrote {out}: {len(streams)} streams, "
        f"{total_seconds / 60:.1f} min, speakers/split {by_split}"
        + (
            f", transcripts mapped={mapped_count} excluded={excluded_count} unresolved={unresolved_count}"
            if excluded_terms
            else ""
        )
    )
    return manifest


def fleurs_manifest(args: argparse.Namespace) -> dict:
    root = Path(args.root).expanduser().resolve()
    if not root.is_dir():
        fail(f"FLEURS root is not a directory: {root}")
    wavs = sorted(root.rglob("*.wav"))
    if not wavs:
        fail(f"no .wav files under {root}")
    language = getattr(args, "language", "ru") or "ru"
    split_name = getattr(args, "fleurs_split", "dev") or "dev"
    split_override = getattr(args, "split_override", None)
    exclude_sentences = {
        _normalize_text(s)
        for s in (getattr(args, "exclude_sentences", None) or ())
        if _normalize_text(s)
    }
    source = fleurs_source(language)
    spec = fleurs_split_spec(language, split_name)
    excluded_terms = list(getattr(args, "exclude_text", None) or [])
    tsv_arg = getattr(args, "tsv", None)
    tsv_resolved = Path(tsv_arg).expanduser().resolve() if tsv_arg else None
    transcripts, utt_groups = load_fleurs_metadata(tsv_resolved, root, split_name=split_name)
    sentences = load_fleurs_sentences(tsv_resolved, root, split_name=split_name) if exclude_sentences else {}
    if excluded_terms and not transcripts:
        fail(f"wakeword exclusion requested for FLEURS {language} ({split_name}), but no {split_name}.tsv transcripts were available")
    if exclude_sentences and not sentences:
        fail(f"sentence deduplication requested for FLEURS {language} ({split_name}), but no {split_name}.tsv transcripts were available")
    excluded_count = 0
    unresolved_count = 0
    mapped_count = 0
    max_streams = int(getattr(args, "max_streams", 0) or 0)
    splits = [split_override] if split_override else ["train", "tune", "test"]
    totals = {split: 0.0 for split in splits}
    group_split: dict[str, str] = {}
    streams = []
    skipped = 0
    id_prefix = f"fleurs-{language}-" if split_name == "dev" else f"fleurs-{language}-{split_name}-"
    for index, path in enumerate(wavs):
        if max_streams > 0 and len(streams) >= max_streams:
            skipped += 1
            continue
        text = transcripts.get(path.name)
        if excluded_terms:
            if not text or not _normalize_text(text):
                unresolved_count += 1
                skipped += 1
                continue
            mapped_count += 1
            if _text_matches_excluded(text, excluded_terms):
                excluded_count += 1
                continue
        if exclude_sentences:
            sent_key = sentences.get(path.name)
            if not sent_key or sent_key in exclude_sentences:
                skipped += 1
                continue
        duration = probe_duration(path, args.ffprobe)
        if duration < args.min_duration:
            skipped += 1
            continue
        # Keep recordings sharing a FLEURS utterance ID / sentence in the same
        # split so repeated prompts cannot cross train/tune/test boundaries.
        grp = utt_groups.get(path.name, path.stem)
        chosen = None
        if split_override:
            if args.max_seconds_per_split <= 0 or totals[split_override] + duration <= args.max_seconds_per_split:
                chosen = split_override
        elif grp in group_split:
            cand = group_split[grp]
            if args.max_seconds_per_split <= 0 or totals[cand] + duration <= args.max_seconds_per_split:
                chosen = cand
        else:
            for attempt in range(len(splits)):
                split = splits[(index + attempt) % len(splits)]
                if args.max_seconds_per_split <= 0 or (
                    totals[split] + duration <= args.max_seconds_per_split
                ):
                    chosen = split
                    group_split[grp] = split
                    break
        if chosen is None:
            skipped += 1
            continue
        totals[chosen] += duration
        streams.append(
            {
                "id": id_prefix + path.stem,
                "source_id": source["id"],
                "path": str(path),
                "url": spec["url"],
                "source_ref": str(path.relative_to(root)),
                "kind": "speech",
                "split": chosen,
                "language": language,
                "group": f"fleurs:{language}:{split_name}:{grp}",
            }
        )
    if not streams:
        fail("FLEURS manifest would be empty")
    manifest = {"version": 1, "sources": [source], "streams": streams}
    out = Path(args.out).expanduser().resolve()
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    _log(
        f"fetch-wakeword-corpus: wrote {out}: {len(streams)} {language} streams, "
        f"{sum(totals.values()) / 60:.1f} min "
        f"({', '.join(f'{s}={totals[s] / 60:.1f}m' for s in splits)}), "
        f"skipped {skipped}"
        + (
            f", transcripts mapped={mapped_count} excluded={excluded_count} unresolved={unresolved_count}"
            if excluded_terms
            else ""
        )
    )
    return manifest


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


class _BoundedTarReader:
    def __init__(self, stream: object, max_bytes: int, archive: Path) -> None:
        self._stream = stream
        self._max_bytes = max_bytes
        self._archive = archive
        self.total = 0

    def read(self, size: int = -1) -> bytes:
        remaining = self._max_bytes + 1 - self.total
        want = remaining if size is None or size < 0 else min(size, remaining)
        chunk = self._stream.read(want)
        self.total += len(chunk)
        if self.total > self._max_bytes:
            fail(f"{self._archive}: decompressed tar stream exceeds {self._max_bytes} bytes")
        return chunk


def safe_extract_tar(
    archive: Path,
    dest: Path,
    *,
    max_members: int = 50000,
    max_bytes: int = 2 << 30,
) -> None:
    """Extract tar/tar.gz incrementally into dest with strict stream, type, path, count and size bounds."""
    dest.mkdir(parents=True, exist_ok=True)
    root = dest.resolve()
    count = 0
    unpacked_bytes = 0
    with archive.open("rb") as probe_fh:
        magic = probe_fh.read(2)
    raw_cm = gzip.open(archive, "rb") if magic == b"\x1f\x8b" else archive.open("rb")
    with raw_cm as raw_stream:
        bounded = _BoundedTarReader(raw_stream, max_bytes, archive)
        with tarfile.open(fileobj=bounded, mode="r|") as tf:
            for member in tf:
                count += 1
                if count > max_members:
                    fail(f"{archive}: archive exceeds {max_members} entries")
                if not (member.isreg() or member.isdir()):
                    fail(f"{archive}: refusing non-regular entry {member.name!r}")
                target = (root / member.name).resolve()
                if root != target and root not in target.parents:
                    fail(f"{archive}: unsafe tar entry {member.name!r}")
                if member.isdir():
                    target.mkdir(parents=True, exist_ok=True)
                    continue
                if member.size < 0:
                    fail(f"{archive}: invalid entry size for {member.name!r}")
                unpacked_bytes += member.size
                if unpacked_bytes > max_bytes:
                    fail(f"{archive}: unpacked size exceeds {max_bytes} bytes")
                target.parent.mkdir(parents=True, exist_ok=True)
                src_fh = tf.extractfile(member)
                if src_fh is None:
                    fail(f"{archive}: unreadable file entry {member.name!r}")
                written = 0
                with src_fh, target.open("wb") as out_fh:
                    while True:
                        chunk = src_fh.read(1 << 17)
                        if not chunk:
                            break
                        written += len(chunk)
                        if written > member.size:
                            fail(f"{archive}: entry {member.name!r} exceeded declared size")
                        out_fh.write(chunk)


def safe_extract_tar_content_addressed(archive: Path, dest: Path, identity: str, marker_name: str) -> None:
    """Extract archive into an immutable content-addressed directory without deleting live dirs."""
    marker = dest / marker_name
    if marker.is_file() and marker.read_text(encoding="utf-8").strip() == identity:
        return
    dest.parent.mkdir(parents=True, exist_ok=True)
    staging = Path(tempfile.mkdtemp(prefix=f".{dest.name}-extract-", dir=str(dest.parent)))
    try:
        safe_extract_tar(archive, staging)
        (staging / marker_name).write_text(identity + "\n", encoding="utf-8")
        try:
            staging.rename(dest)
        except OSError:
            # Another concurrent process published the exact same content-addressed
            # directory while we extracted; reuse it without deleting a live dir.
            if marker.is_file() and marker.read_text(encoding="utf-8").strip() == identity:
                shutil.rmtree(staging, ignore_errors=True)
                return
            raise
    except Exception:
        shutil.rmtree(staging, ignore_errors=True)
        raise


def prepare_default_dataset(
    cache_dir: Path,
    out_manifest: Path,
    *,
    language: str = "ru",
    exclude_text: list[str] | None = None,
    ffprobe: str = "ffprobe",
    force: bool = False,
    max_workers: int = DEFAULT_DOWNLOAD_WORKERS,
) -> Path:
    """Download license-clean noise, music, LibriSpeech and FLEURS in parallel, then merge."""
    cache_dir = cache_dir.expanduser().resolve()
    cache_dir.mkdir(parents=True, exist_ok=True)
    out_manifest = out_manifest.expanduser().resolve()
    out_manifest.parent.mkdir(parents=True, exist_ok=True)
    excluded = [t for t in (exclude_text or []) if t and t.strip()]

    with tempfile.TemporaryDirectory(
        prefix=f".{out_manifest.stem}-parts-", dir=str(out_manifest.parent)
    ) as tmp_parts:
        run_manifests_dir = Path(tmp_parts)

        def prepare_media() -> Path:
            # 1. Noise (MS-SNSD Freesound CC0) + Music (Kevin MacLeod CC-BY-4.0)
            media_dir = cache_dir / "media"
            media_manifest = run_manifests_dir / "manifest-noise-music.json"
            build_manifest_from_media(
                media_dir, ffprobe, force, max_workers=max_workers, manifest_out=media_manifest
            )
            return media_manifest

        def prepare_librispeech() -> Path:
            # 2. LibriSpeech test-clean (CC-BY-4.0, ~346 MB, 40 speakers)
            ls_info = LIBRISPEECH_ARCHIVES["test-clean"]
            ls_archive = cache_dir / "archives" / "librispeech-test-clean.tar.gz"
            if force or not ls_archive.exists() or md5_file(ls_archive) != ls_info["md5"]:
                mirrors = list(ls_info.get("mirrors") or [ls_info["url"], ls_info["mirror"]])
                download_with_mirrors(mirrors, ls_archive, force=True, connections=6)
                got_md5 = md5_file(ls_archive)
                if got_md5 != ls_info["md5"]:
                    ls_archive.unlink(missing_ok=True)
                    fail(f"LibriSpeech test-clean MD5 mismatch: got {got_md5}, want {ls_info['md5']}")
            ls_extract = cache_dir / f"librispeech-test-clean-{ls_info['md5'][:12]}"
            safe_extract_tar_content_addressed(ls_archive, ls_extract, ls_info["md5"], ".extracted-test-clean")
            ls_root = ls_extract / "LibriSpeech" / "test-clean"
            if not ls_root.is_dir():
                ls_root = ls_extract
            ls_manifest = run_manifests_dir / "manifest-librispeech.json"
            # For non-English wakewords, trim LibriSpeech slightly so target-language
            # FLEURS real-human speech gets the majority of the 32 MiB CNEG budget.
            ls_sec_per_spk = 90.0 if language == "en" else 40.0
            speech_manifest(argparse.Namespace(
                root=[str(ls_root)],
                out=str(ls_manifest),
                ffprobe=ffprobe,
                seconds_per_speaker=ls_sec_per_spk,
                min_duration=0.8,
                exclude_text=excluded,
            ))
            return ls_manifest

        def _fetch_fleurs_split(split_name: str) -> tuple[Path, Path | None]:
            spec = fleurs_split_spec(language, split_name)
            fleurs_archive = cache_dir / "archives" / f"fleurs-{language}-{split_name}.tar.gz"
            expected_sha = spec.get("sha256")
            need_dl = force or not fleurs_archive.exists() or (
                expected_sha is not None and sha256_file(fleurs_archive) != expected_sha
            )
            tsv_path: Path | None = cache_dir / "archives" / f"fleurs-{language}-{split_name}.tsv"
            need_tsv = force or not tsv_path.exists()

            def fetch_archive() -> str:
                if need_dl:
                    download(spec["url"], fleurs_archive, force=True, connections=6)
                    got_sha = sha256_file(fleurs_archive)
                    if expected_sha is not None and got_sha != expected_sha:
                        fleurs_archive.unlink(missing_ok=True)
                        fail(f"FLEURS {language} {split_name} SHA256 mismatch: got {got_sha}, want {expected_sha}")
                    return got_sha
                return expected_sha or sha256_file(fleurs_archive)

            def fetch_tsv() -> Path | None:
                if not need_tsv:
                    return tsv_path
                try:
                    assert tsv_path is not None
                    download(spec["tsv_url"], tsv_path, force=True)
                    return tsv_path
                except Exception as exc:
                    if excluded:
                        fail(f"could not fetch FLEURS {language} {split_name}.tsv required for wakeword exclusion: {exc}")
                    _log(f"fetch-wakeword-corpus: warning: could not fetch FLEURS {language} {split_name}.tsv ({exc})")
                    return None

            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as subpool:
                fut_archive = subpool.submit(fetch_archive)
                fut_tsv = subpool.submit(fetch_tsv)
                archive_sha = fut_archive.result()
                tsv_path = fut_tsv.result()

            fleurs_dir = cache_dir / f"fleurs-{language}-{split_name}-{archive_sha[:12]}"
            safe_extract_tar_content_addressed(fleurs_archive, fleurs_dir, archive_sha, ".extracted")
            return fleurs_dir, tsv_path

        def prepare_fleurs() -> list[Path]:
            # 3. Google FLEURS target-language dev (train/tune/test) + test (extra
            #    train-only real human speech for non-English targets so CNEG train
            #    has broad target-language speaker coverage without touching held-out
            #    tune/test splits).
            if language not in FLEURS_LANGUAGES:
                return []
            want_extra_train = language != "en"
            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as subpool:
                fut_dev = subpool.submit(_fetch_fleurs_split, "dev")
                fut_extra = subpool.submit(_fetch_fleurs_split, "test") if want_extra_train else None
                dev_dir, dev_tsv = fut_dev.result()
                extra_pair: tuple[Path, Path | None] | None = None
                if fut_extra is not None:
                    try:
                        extra_pair = fut_extra.result()
                    except Exception as exc:
                        _log(f"fetch-wakeword-corpus: warning: skipping extra FLEURS {language} test->train speech ({exc})")

            out_paths: list[Path] = []
            dev_manifest_path = run_manifests_dir / f"manifest-fleurs-{language}-dev.json"
            fleurs_manifest(argparse.Namespace(
                root=str(dev_dir),
                out=str(dev_manifest_path),
                language=language,
                fleurs_split="dev",
                tsv=str(dev_tsv) if dev_tsv and dev_tsv.is_file() else None,
                ffprobe=ffprobe,
                max_seconds_per_split=1200.0,
                max_streams=360,
                min_duration=0.8,
                exclude_text=excluded,
            ))
            out_paths.append(dev_manifest_path)

            if extra_pair is not None:
                extra_dir, extra_tsv = extra_pair
                dev_sentences = set(
                    load_fleurs_sentences(
                        dev_tsv if dev_tsv and dev_tsv.is_file() else None,
                        dev_dir,
                        split_name="dev",
                    ).values()
                )
                extra_manifest_path = run_manifests_dir / f"manifest-fleurs-{language}-test-train.json"
                # Add up to 320 streams / 2400 s (~40 min) strictly to train, keeping
                # dev's held-out tune/test splits completely disjoint and staying
                # safely below the 32 MiB CNEG0002 bound.
                fleurs_manifest(argparse.Namespace(
                    root=str(extra_dir),
                    out=str(extra_manifest_path),
                    language=language,
                    fleurs_split="test",
                    split_override="train",
                    exclude_sentences=dev_sentences,
                    tsv=str(extra_tsv) if extra_tsv and extra_tsv.is_file() else None,
                    ffprobe=ffprobe,
                    max_seconds_per_split=2400.0,
                    max_streams=320,
                    min_duration=0.8,
                    exclude_text=excluded,
                ))
                out_paths.append(extra_manifest_path)
            return out_paths

        # Fetch and prepare the independent upstream hosts concurrently while
        # preserving deterministic manifest merge order.
        with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
            fut_media = pool.submit(prepare_media)
            fut_ls = pool.submit(prepare_librispeech)
            fut_fleurs = pool.submit(prepare_fleurs)
            manifests = [fut_media.result(), fut_ls.result()]
            manifests.extend(fut_fleurs.result())

        merge_manifests(manifests, out_manifest)
    return out_manifest


def merge_manifests(inputs: list[Path], out: Path) -> dict:
    sources: dict[str, dict] = {}
    streams: list[dict] = []
    stream_ids: set[str] = set()
    paths: set[str] = set()
    for path in inputs:
        try:
            doc = json.loads(path.read_text(encoding="utf-8"))
        except FileNotFoundError:
            fail(f"manifest not found: {path}")
        except json.JSONDecodeError as exc:
            fail(f"{path}: invalid JSON: {exc}")
        for src in doc.get("sources", []):
            sid = src.get("id")
            if sid in sources and sources[sid] != src:
                fail(f"source {sid!r} differs between manifests")
            sources[sid] = src
        for stream in doc.get("streams", []):
            stid = stream.get("id")
            if stid in stream_ids:
                fail(f"duplicate stream id {stid!r} across manifests")
            stream_ids.add(stid)
            raw_path = Path(str(stream.get("path", ""))).expanduser()
            resolved = raw_path if raw_path.is_absolute() else (path.parent / raw_path)
            key = os.path.realpath(str(resolved))
            if key in paths:
                fail(f"duplicate input file {key} across manifests")
            paths.add(key)
            entry = dict(stream)
            if not raw_path.is_absolute() and path.parent.resolve() != out.parent.resolve():
                entry["path"] = str(resolved.resolve())
            streams.append(entry)
    for stream in streams:
        if stream.get("source_id") not in sources:
            fail(f"stream {stream.get('id')!r}: unknown source_id")
    manifest = {"version": 1, "sources": list(sources.values()), "streams": streams}
    out.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=out.name + ".", suffix=".tmp", dir=str(out.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(json.dumps(manifest, indent=2) + "\n")
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp_name, out)
    except Exception:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise
    _log(
        f"fetch-wakeword-corpus: wrote {out}: {len(streams)} streams, "
        f"{len(sources)} sources"
    )
    return manifest


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    p_plan = sub.add_parser("plan", help="print exact URLs, licences and splits")
    p_plan.add_argument("--json", action="store_true", default=True)

    p_fetch = sub.add_parser("fetch", help="download music and noise and write a manifest")
    p_fetch.add_argument("--out", required=True)
    p_fetch.add_argument("--ffprobe", default="ffprobe")
    p_fetch.add_argument("--force", action="store_true")
    p_fetch.add_argument("--jobs", type=int, default=DEFAULT_DOWNLOAD_WORKERS, help="parallel download workers (default: 12)")

    p_speech = sub.add_parser("speech-manifest", help="manifest from extracted LibriSpeech FLACs")
    p_speech.add_argument("--root", action="append", required=True)
    p_speech.add_argument("--out", required=True)
    p_speech.add_argument("--ffprobe", default="ffprobe")
    p_speech.add_argument("--seconds-per-speaker", type=float, default=135.0)
    p_speech.add_argument("--min-duration", type=float, default=0.8)
    p_speech.add_argument("--exclude-text", action="append", default=[], help="exclude clips whose transcript contains this phrase")

    p_fleurs = sub.add_parser(
        "fleurs-manifest", help="manifest from an extracted Google FLEURS dev WAV set"
    )
    p_fleurs.add_argument("--root", required=True)
    p_fleurs.add_argument("--out", required=True)
    p_fleurs.add_argument("--language", default="ru", choices=sorted(FLEURS_LANGUAGES))
    p_fleurs.add_argument("--tsv", help="optional path to FLEURS dev.tsv for transcript filtering")
    p_fleurs.add_argument("--ffprobe", default="ffprobe")
    p_fleurs.add_argument("--max-seconds-per-split", type=float, default=600.0)
    p_fleurs.add_argument("--max-streams", type=int, default=0)
    p_fleurs.add_argument("--min-duration", type=float, default=0.8)
    p_fleurs.add_argument("--exclude-text", action="append", default=[], help="exclude clips whose transcript contains this phrase")

    p_merge = sub.add_parser("merge", help="merge source manifests")
    p_merge.add_argument("--input", action="append", required=True)
    p_merge.add_argument("--out", required=True)

    p_all = sub.add_parser(
        "fetch-all",
        help="download MS-SNSD noise, Kevin MacLeod music, LibriSpeech and FLEURS and write a merged manifest",
    )
    p_all.add_argument("--cache", required=True, help="directory for downloaded archives and extracted audio")
    p_all.add_argument("--out", required=True, help="merged manifest JSON path")
    p_all.add_argument("--language", default="ru", choices=sorted(FLEURS_LANGUAGES))
    p_all.add_argument("--exclude-text", action="append", default=[])
    p_all.add_argument("--ffprobe", default="ffprobe")
    p_all.add_argument("--force", action="store_true")
    p_all.add_argument("--jobs", type=int, default=DEFAULT_DOWNLOAD_WORKERS, help="parallel download workers for small assets (default: 12)")

    p_lic = sub.add_parser("licenses", help="print the policy and excluded DEMAND files")
    p_lic.add_argument("--json", action="store_true", default=True)

    args = parser.parse_args(argv)
    if args.command == "plan":
        print(json.dumps(media_plan(), indent=2))
    elif args.command == "fetch":
        build_manifest_from_media(
            Path(args.out).expanduser().resolve(),
            args.ffprobe,
            args.force,
            max_workers=args.jobs,
        )
    elif args.command == "speech-manifest":
        speech_manifest(args)
    elif args.command == "fleurs-manifest":
        fleurs_manifest(args)
    elif args.command == "merge":
        merge_manifests(
            [Path(p).expanduser().resolve() for p in args.input],
            Path(args.out).expanduser().resolve(),
        )
    elif args.command == "fetch-all":
        prepare_default_dataset(
            Path(args.cache),
            Path(args.out),
            language=args.language,
            exclude_text=args.exclude_text,
            ffprobe=args.ffprobe,
            force=args.force,
            max_workers=args.jobs,
        )
    elif args.command == "licenses":
        print(
            json.dumps(
                {
                    "allowed": ["CC0-1.0", "CC-BY-4.0", "CC-BY-3.0", "Public-Domain"],
                    "rejected": ["NC", "ND", "SA", "unknown"],
                    "excluded_demand_files": sorted(DEMAND_FILES),
                    "excluded_demand_size": DEMAND_SIZE,
                    "notes": (
                        "MS-SNSD README: Freesound noise files are CC0; DEMAND "
                        "environment files are CC-BY-SA-3.0 and are excluded."
                    ),
                },
                indent=2,
            )
        )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
