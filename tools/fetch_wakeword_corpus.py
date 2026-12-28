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
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import urllib.parse
import urllib.request
from pathlib import Path

_LOG_LOCK = threading.Lock()


def _log(message: str) -> None:
    with _LOG_LOCK:
        print(message, file=sys.stderr, flush=True)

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
    if language == "ru":
        return FLEURS_RU_DEV
    if language not in FLEURS_LANGUAGES:
        fail(f"unsupported FLEURS language {language!r}")
    code, _ = FLEURS_LANGUAGES[language]
    return {
        "primary": "https://huggingface.co/datasets/google/fleurs",
        "url": f"https://huggingface.co/datasets/google/fleurs/resolve/main/data/{code}/audio/dev.tar.gz",
        "tsv_url": f"https://huggingface.co/datasets/google/fleurs/resolve/main/data/{code}/dev.tsv",
        "metadata": f"data/{code}/dev.tsv",
        "license": "CC-BY-4.0",
        "language": language,
    }


def _normalize_text(text: str) -> str:
    import re
    cleaned = re.sub(r"[^\w\s]", " ", text.casefold().replace("ё", "е"))
    return " ".join(cleaned.split())


def _text_matches_excluded(text: str, excluded: list[str]) -> bool:
    if not text or not excluded:
        return False
    norm = _normalize_text(text)
    if not norm:
        return False
    compact = norm.replace(" ", "")
    padded = f" {norm} "
    for term in excluded:
        t = _normalize_text(term)
        if not t:
            continue
        if f" {t} " in padded or (len(t.replace(" ", "")) >= 3 and t.replace(" ", "") in compact):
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


def load_fleurs_transcripts(tsv_path: Path | None, root: Path) -> dict[str, str]:
    candidates = [tsv_path] if tsv_path is not None else [root / "dev.tsv", root.parent / "dev.tsv"]
    transcripts: dict[str, str] = {}
    for path in candidates:
        if path is None or not path.is_file():
            continue
        for line in path.read_text(encoding="utf-8", errors="replace").splitlines():
            cols = line.split("\t")
            if len(cols) >= 3:
                # FLEURS dev.tsv: id, filename, raw_transcription, transcription, ...
                filename = Path(cols[1].strip()).name
                raw_text = cols[2].strip()
                norm_text = cols[3].strip() if len(cols) >= 4 else ""
                transcripts[filename] = f"{raw_text} {norm_text}".strip()
        if transcripts:
            break
    return transcripts

LIBRISPEECH_ARCHIVES = {
    "dev-clean": {
        "url": "https://openslr.trmal.net/resources/12/dev-clean.tar.gz",
        "mirror": "https://openslr.elda.org/resources/12/dev-clean.tar.gz",
        "md5": "42e2234ba48799c1f50f24a7926300a1",
        "size": "337M",
    },
    "test-clean": {
        "url": "https://openslr.trmal.net/resources/12/test-clean.tar.gz",
        "mirror": "https://openslr.elda.org/resources/12/test-clean.tar.gz",
        "md5": "32fa31d27d2e1cad72775fee3f4849a9",
        "size": "346M",
    },
    "train-clean-100": {
        "url": "https://openslr.trmal.net/resources/12/train-clean-100.tar.gz",
        "mirror": "https://openslr.elda.org/resources/12/train-clean-100.tar.gz",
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


def download(url: str, dest: Path, force: bool = False, retries: int = 3) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    if dest.exists() and not force and dest.stat().st_size > 0:
        _log(f"fetch-wakeword-corpus: reuse {dest.name}")
        return
    last_exc: Exception | None = None
    for attempt in range(1, retries + 1):
        prefix = f" (retry {attempt}/{retries})" if attempt > 1 else ""
        _log(f"fetch-wakeword-corpus: GET {url}{prefix}")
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
                        if now - last_report >= 2.0:
                            elapsed = max(0.001, now - started)
                            speed = received / elapsed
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
                out.flush()
                os.fsync(out.fileno())
            if received == 0:
                fail(f"{url}: empty download")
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


def probe_duration(path: Path, ffprobe: str) -> float:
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
    manifest_path = out / "manifest-noise-music.json"
    manifest_path.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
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
    excluded_count = 0
    streams = []
    total_seconds = 0.0
    for (set_name, speaker), paths in sorted(files.items()):
        split = split_map.get(f"{set_name}/{speaker}", "train")
        budget = float(args.seconds_per_speaker)
        used = 0.0
        for path in sorted(paths, key=lambda p: p.name):
            if excluded_terms and _text_matches_excluded(transcripts.get(path.stem, ""), excluded_terms):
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
        + (f", excluded {excluded_count} matching wakeword" if excluded_count else "")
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
    source = fleurs_source(language)
    spec = fleurs_dev_spec(language)
    excluded_terms = list(getattr(args, "exclude_text", None) or [])
    tsv_arg = getattr(args, "tsv", None)
    transcripts = load_fleurs_transcripts(Path(tsv_arg).expanduser().resolve() if tsv_arg else None, root) if excluded_terms else {}
    excluded_count = 0
    max_streams = int(getattr(args, "max_streams", 0) or 0)
    splits = ["train", "tune", "test"]
    totals = {split: 0.0 for split in splits}
    streams = []
    skipped = 0
    for index, path in enumerate(wavs):
        if max_streams > 0 and len(streams) >= max_streams:
            skipped += 1
            continue
        if excluded_terms and _text_matches_excluded(transcripts.get(path.name, ""), excluded_terms):
            excluded_count += 1
            continue
        duration = probe_duration(path, args.ffprobe)
        if duration < args.min_duration:
            skipped += 1
            continue
        chosen = None
        for attempt in range(len(splits)):
            split = splits[(index + attempt) % len(splits)]
            if args.max_seconds_per_split <= 0 or (
                totals[split] + duration <= args.max_seconds_per_split
            ):
                chosen = split
                break
        if chosen is None:
            skipped += 1
            continue
        totals[chosen] += duration
        streams.append(
            {
                "id": f"fleurs-{language}-" + path.stem,
                "source_id": source["id"],
                "path": str(path),
                "url": spec["url"],
                "source_ref": str(path.relative_to(root)),
                "kind": "speech",
                "split": chosen,
                "language": language,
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
        + (f", excluded {excluded_count} matching wakeword" if excluded_count else "")
    )
    return manifest


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def safe_extract_tar(archive: Path, dest: Path) -> None:
    """Extract tar.gz into dest, refusing path traversal or links outside dest."""
    dest.mkdir(parents=True, exist_ok=True)
    root = dest.resolve()
    with tarfile.open(archive, "r:*") as tf:
        members = tf.getmembers()
        for member in members:
            target = (root / member.name).resolve()
            if root != target and root not in target.parents:
                fail(f"{archive}: unsafe tar entry {member.name!r}")
            if member.issym() or member.islnk():
                fail(f"{archive}: refusing link entry {member.name!r}")
        tf.extractall(root, members=members)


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
    excluded = [t for t in (exclude_text or []) if t and t.strip()]

    def prepare_media() -> Path:
        # 1. Noise (MS-SNSD Freesound CC0) + Music (Kevin MacLeod CC-BY-4.0)
        media_dir = cache_dir / "media"
        build_manifest_from_media(media_dir, ffprobe, force, max_workers=max_workers)
        return media_dir / "manifest-noise-music.json"

    def prepare_librispeech() -> Path:
        # 2. LibriSpeech test-clean (CC-BY-4.0, ~346 MB, 40 speakers)
        ls_info = LIBRISPEECH_ARCHIVES["test-clean"]
        ls_archive = cache_dir / "archives" / "librispeech-test-clean.tar.gz"
        if force or not ls_archive.exists() or md5_file(ls_archive) != ls_info["md5"]:
            try:
                download(ls_info["url"], ls_archive, force=True)
            except Exception as primary_exc:
                _log(f"fetch-wakeword-corpus: primary LibriSpeech failed ({primary_exc}), trying mirror")
                download(ls_info["mirror"], ls_archive, force=True)
            got_md5 = md5_file(ls_archive)
            if got_md5 != ls_info["md5"]:
                ls_archive.unlink(missing_ok=True)
                fail(f"LibriSpeech test-clean MD5 mismatch: got {got_md5}, want {ls_info['md5']}")
        ls_extract = cache_dir / "librispeech"
        ls_marker = ls_extract / ".extracted-test-clean"
        if force or not ls_marker.exists():
            safe_extract_tar(ls_archive, ls_extract)
            ls_marker.write_text(ls_info["md5"] + "\n", encoding="utf-8")
        ls_root = ls_extract / "LibriSpeech" / "test-clean"
        if not ls_root.is_dir():
            ls_root = ls_extract
        ls_manifest = cache_dir / "manifest-librispeech.json"
        speech_manifest(argparse.Namespace(
            root=[str(ls_root)],
            out=str(ls_manifest),
            ffprobe=ffprobe,
            seconds_per_speaker=90.0,
            min_duration=0.8,
            exclude_text=excluded,
        ))
        return ls_manifest

    def prepare_fleurs() -> Path | None:
        # 3. Google FLEURS target-language dev audio + transcripts (CC-BY-4.0)
        if language not in FLEURS_LANGUAGES:
            return None
        spec = fleurs_dev_spec(language)
        fleurs_dir = cache_dir / f"fleurs-{language}"
        fleurs_archive = cache_dir / "archives" / f"fleurs-{language}-dev.tar.gz"
        expected_sha = spec.get("sha256")
        need_dl = force or not fleurs_archive.exists() or (
            expected_sha is not None and sha256_file(fleurs_archive) != expected_sha
        )
        tsv_path: Path | None = fleurs_dir / "dev.tsv"
        need_tsv = force or not tsv_path.exists()

        def fetch_archive() -> None:
            if not need_dl:
                return
            download(spec["url"], fleurs_archive, force=True)
            if expected_sha is not None:
                got_sha = sha256_file(fleurs_archive)
                if got_sha != expected_sha:
                    fleurs_archive.unlink(missing_ok=True)
                    fail(f"FLEURS {language} SHA256 mismatch: got {got_sha}, want {expected_sha}")

        def fetch_tsv() -> Path | None:
            if not need_tsv:
                return tsv_path
            try:
                assert tsv_path is not None
                download(spec["tsv_url"], tsv_path, force=True)
                return tsv_path
            except Exception as exc:
                _log(f"fetch-wakeword-corpus: warning: could not fetch FLEURS {language} dev.tsv ({exc})")
                return None

        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as subpool:
            fut_archive = subpool.submit(fetch_archive)
            fut_tsv = subpool.submit(fetch_tsv)
            fut_archive.result()
            tsv_path = fut_tsv.result()

        fleurs_marker = fleurs_dir / ".extracted"
        if force or not fleurs_marker.exists():
            safe_extract_tar(fleurs_archive, fleurs_dir)
            fleurs_marker.write_text("ok\n", encoding="utf-8")
        fleurs_manifest_path = cache_dir / f"manifest-fleurs-{language}.json"
        # Cap FLEURS at 360 streams / 1200s per split so merged CNEG0002 stays
        # comfortably inside the 32 MiB logical container bound for every language.
        fleurs_manifest(argparse.Namespace(
            root=str(fleurs_dir),
            out=str(fleurs_manifest_path),
            language=language,
            tsv=str(tsv_path) if tsv_path and tsv_path.is_file() else None,
            ffprobe=ffprobe,
            max_seconds_per_split=1200.0,
            max_streams=360,
            min_duration=0.8,
            exclude_text=excluded,
        ))
        return fleurs_manifest_path

    # Fetch and prepare the independent upstream hosts concurrently while
    # preserving deterministic manifest merge order.
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
        fut_media = pool.submit(prepare_media)
        fut_ls = pool.submit(prepare_librispeech)
        fut_fleurs = pool.submit(prepare_fleurs)
        manifests = [fut_media.result(), fut_ls.result()]
        fleurs_m = fut_fleurs.result()
        if fleurs_m is not None:
            manifests.append(fleurs_m)

    out_manifest = out_manifest.expanduser().resolve()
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
    out.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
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
