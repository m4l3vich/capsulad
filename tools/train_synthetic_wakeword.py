#!/usr/bin/env python3
"""Fully automatic synthetic wakeword trainer for Capsulad (Vast.ai or local GPU).

Default mode runs end-to-end on Vast.ai from your local machine: give a Vast.ai
API key (``VAST_API_KEY``, ``~/.config/vastai/vast_api_key``, or interactive
prompt) and ``--word``. The script provisions a GPU worker, uploads the needed
Capsulad sources, bootstraps dependencies, downloads license-clean negative
datasets (filtered to exclude the wakeword), synthesizes diverse positives plus
same-voice hard negatives and commands with OmniVoice via ``audio.cpp``
(``0xShug0/audio.cpp``), verifies clips with Parakeet TDT v3 ASR via the same
``audio.cpp`` server, runs multi-seed native training, downloads the finished
model, and destroys the Vast.ai instance automatically.

Use ``--local`` to execute the training worker directly on the current machine.
"""

from __future__ import annotations

import argparse
import array
import concurrent.futures
import getpass
import gzip
import hashlib
import http.client
import inspect
import io
import json
import math
import os
import random
import re
import shlex
import shutil
import signal
import socket
import ssl
import struct
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import unicodedata
import urllib.error
import urllib.request
import wave
from pathlib import Path

import build_wakeword_negatives as corpus
import fetch_wakeword_corpus as fetcher


ROOT = Path(__file__).resolve().parents[1]
DEFAULT_GGUF_REPO = "audio-cpp/audio.cpp-gguf"
DEFAULT_MODEL = f"{DEFAULT_GGUF_REPO}:OmniVoice-GGUF/omnivoice-f16.gguf"
DEFAULT_TTS_STEPS = 32
DEFAULT_ASR_MODEL = f"{DEFAULT_GGUF_REPO}:Parakeet-TDT-0.6B-v3-GGUF/parakeet-tdt-0.6b-v3-f16.gguf"
CJK_FALLBACK_ASR_MODEL = f"{DEFAULT_GGUF_REPO}:Qwen3-ASR-0.6B-GGUF/qwen3-asr-0.6b-f16.gguf"
PARAKEET_V3_LANGUAGES = frozenset({"en", "de", "fr", "ru", "pt", "es", "it"})
DEFAULT_VAST_IMAGE = "vastai/base-image:cuda-12.8.1-auto"
DEFAULT_AUDIOCPP_RELEASES_API = "https://api.github.com/repos/0xShug0/audio.cpp/releases?per_page=10"
DEFAULT_VAST_API_BASE = "https://console.vast.ai/api/v0"
DEFAULT_GO_VERSION = "1.22.6"

LANGUAGES = dict(zip(
    "zh en ja ko de fr ru pt es it".split(),
    "Chinese English Japanese Korean German French Russian Portuguese Spanish Italian".split(),
))

# Diverse OmniVoice Voice Design attribute tuples (gender, age, pitch) matching
# k2-fsa/OmniVoice's official voice-design schema across 12 female + 12 male
# speaker profiles so synthetic takes cover broad vocal acoustics.
VOICES = (
    "female, young adult, very high pitch",
    "male, middle-aged, low pitch",
    "female, elderly, moderate pitch",
    "male, young adult, moderate pitch",
    "female, middle-aged, low pitch",
    "male, elderly, low pitch",
    "female, young adult, high pitch",
    "male, young adult, high pitch",
    "female, teenager, high pitch",
    "male, teenager, moderate pitch",
    "female, middle-aged, moderate pitch",
    "male, middle-aged, very low pitch",
    "female, young adult, moderate pitch",
    "male, young adult, low pitch",
    "female, middle-aged, high pitch",
    "male, middle-aged, moderate pitch",
    "female, elderly, low pitch",
    "male, elderly, moderate pitch",
    "female, teenager, moderate pitch",
    "male, teenager, high pitch",
    "female, middle-aged, very low pitch",
    "male, middle-aged, high pitch",
    "female, young adult, low pitch",
    "male, young adult, very low pitch",
)

# Official OmniVoice English accent modifiers (only applied for language == "en").
EN_ACCENTS = (
    "american accent",
    "british accent",
    "australian accent",
    "canadian accent",
    "indian accent",
)

# Speaking-rate variations passed to OmniVoice.generate(speed=...).
VOICE_SPEEDS = (0.90, 0.96, 1.0, 1.05, 1.12)

# Avoid "!" punctuation: exclamation marks tend to produce shouted takes with
# detached trailing exhales or second bursts.
PUNCTUATION_VARIANTS = ("{word}", "{word}.")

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
    "de": (
        "Alexa", "Siri", "Capsula", "Computer", "Kalender", "Kamera", "Küche", "Wetter",
        "Wecker", "Musik", "Radio", "Telefon", "Fernseher", "Minute", "Sekunde", "Zimmer",
    ),
    "fr": (
        "Alexa", "Siri", "Capsula", "Ordinateur", "Calendrier", "Caméra", "Cuisine", "Météo",
        "Réveil", "Musique", "Radio", "Téléphone", "Télévision", "Minute", "Seconde", "Salon",
    ),
    "es": (
        "Alexa", "Siri", "Capsula", "Computadora", "Calendario", "Cámara", "Cocina", "Tiempo",
        "Alarma", "Música", "Radio", "Teléfono", "Televisor", "Minuto", "Segundo", "Habitación",
    ),
    "it": (
        "Alexa", "Siri", "Capsula", "Computer", "Calendario", "Camera", "Cucina", "Meteo",
        "Sveglia", "Musica", "Radio", "Telefono", "Televisione", "Minuto", "Secondo", "Stanza",
    ),
    "pt": (
        "Alexa", "Siri", "Capsula", "Computador", "Calendário", "Câmera", "Cozinha", "Tempo",
        "Alarme", "Música", "Rádio", "Telefone", "Televisão", "Minuto", "Segundo", "Quarto",
    ),
    "zh": (
        "小爱同学", "天猫精灵", "小度小度", "苹果", "天气", "闹钟", "音乐", "广播",
        "厨房", "客厅", "手机", "电视", "分钟", "时间", "灯光", "音量",
    ),
    "ja": (
        "アレクサ", "シリ", "カプスラ", "天気", "アラーム", "音楽", "ラジオ", "電話",
        "テレビ", "キッチン", "時間", "カレンダー", "タイマー", "カメラ", "音量", "照明",
    ),
    "ko": (
        "알렉사", "시리", "캡슐라", "날씨", "알람", "음악", "라디오", "전화",
        "텔레비전", "주방", "시간", "달력", "타이머", "카메라", "음량", "조명",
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
    "de": (
        "mach das Licht an", "mach das Licht aus", "wie ist das Wetter heute",
        "stell einen Timer auf fünf Minuten", "mach es leiser", "mach es lauter",
        "wie spät ist es gerade", "spiel etwas Musik", "spiel das Radio",
        "nächster Titel", "Pause", "guten Morgen", "gute Nacht", "vielen Dank",
    ),
    "fr": (
        "allume la lumière", "éteins la lumière du salon", "quel temps fait-il aujourd'hui",
        "mets un minuteur de cinq minutes", "baisse le volume", "monte le volume",
        "quelle heure est-il", "mets de la musique", "mets la radio",
        "piste suivante", "pause", "bonjour", "bonne nuit", "merci beaucoup",
    ),
    "es": (
        "enciende la luz", "apaga la luz de la cocina", "qué tiempo hace hoy",
        "pon un temporizador de cinco minutos", "baja el volumen", "sube el volumen",
        "qué hora es ahora", "pon algo de música", "pon la radio",
        "siguiente canción", "pausa", "buenos días", "buenas noches", "muchas gracias",
    ),
    "it": (
        "accendi la luce", "spegni la luce in cucina", "che tempo fa oggi",
        "imposta un timer di cinque minuti", "abbassa il volume", "alza il volume",
        "che ore sono adesso", "metti un po' di musica", "accendi la radio",
        "traccia successiva", "pausa", "buongiorno", "buonanotte", "grazie mille",
    ),
    "pt": (
        "acende a luz", "apaga a luz da cozinha", "como está o tempo hoje",
        "coloca um temporizador de cinco minutos", "abaixa o volume", "aumenta o volume",
        "que horas são agora", "toca uma música", "liga o rádio",
        "próxima faixa", "pausa", "bom dia", "boa noite", "muito obrigado",
    ),
    "zh": (
        "打开客厅的灯", "关闭厨房的灯", "今天天气怎么样", "设置五分钟的计时器",
        "声音小一点", "声音大一点", "现在几点了", "播放音乐", "打开收音机",
        "下一首歌", "暂停播放", "早上好", "晚安", "非常感谢",
    ),
    "ja": (
        "電気をつけて", "キッチンの電気を消して", "今日の天気はどうですか",
        "五分のタイマーをセットして", "音量を下げて", "音量を上げて",
        "今何時ですか", "音楽をかけて", "ラジオをつけて",
        "次の曲", "一時停止", "おはようございます", "おやすみなさい", "ありがとうございます",
    ),
    "ko": (
        "불 켜 줘", "주방 불 꺼 줘", "오늘 날씨가 어때", "오 분 타이머 맞춰 줘",
        "소리 좀 줄여 줘", "소리 좀 키워 줘", "지금 몇 시야", "음악 틀어 줘",
        "라디오 켜 줘", "다음 곡", "일시 정지", "좋은 아침이야", "잘 자", "고마워",
    ),
}

CYRILLIC_TRANSLIT = fetcher.CYRILLIC_TRANSLIT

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


class _TerminalStatusBar:
    """Pinned 2-line light-blue status & progress bar at the bottom of a TTY.

    Uses ANSI scroll regions (DECSTBM) so normal log lines scroll cleanly above
    the bottom two rows. Automatically stays a no-op when stderr is not a TTY
    (pipes, CI, remote SSH workers, unit tests) and restores the full scroll
    region cleanly on exit or interrupt.
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._active = False
        self._depth = 0
        self._stream: object | None = None
        self._started = 0.0
        self._fraction = 0.0
        self._description = "Starting…"
        self._rows = 24
        self._cols = 80
        self._color = "\033[96m"
        self._color_bold = "\033[1;96m"
        self._stop_event = threading.Event()
        self._ticker: threading.Thread | None = None
        self._prev_winch: object = None
        self._size_fn = shutil.get_terminal_size
        self._neg_converted = 0

    @property
    def active(self) -> bool:
        return self._active

    def _detect_colors(self) -> tuple[str, str]:
        term = os.environ.get("TERM", "")
        colorterm = os.environ.get("COLORTERM", "")
        if "256color" in term or colorterm in ("truecolor", "24bit"):
            return ("\033[38;5;117m", "\033[1;38;5;117m")
        return ("\033[96m", "\033[1;96m")

    def _can_enable(self, stream: object) -> bool:
        if os.environ.get("NO_COLOR"):
            return False
        term = os.environ.get("TERM", "")
        if term in ("", "dumb"):
            return False
        isatty = getattr(stream, "isatty", None)
        if not callable(isatty):
            return False
        try:
            if not isatty():
                return False
        except (OSError, ValueError):
            return False
        size = self._size_fn(fallback=(80, 24))
        return size.lines >= 6 and size.columns >= 20

    def _apply_scroll_region_locked(self) -> None:
        old_rows = self._rows
        size = self._size_fn(fallback=(80, 24))
        self._cols = max(20, size.columns)
        self._rows = max(6, size.lines)
        if self._stream is None:
            return
        try:
            clear_old = ""
            if old_rows >= 6 and old_rows != self._rows:
                clear_old = f"\033[{old_rows - 1};1H\033[2K\033[{old_rows};1H\033[2K"
            self._stream.write(f"{clear_old}\033[1;{self._rows - 2}r\033[{self._rows - 2};1H")
            self._stream.flush()
        except (OSError, ValueError):
            pass

    def _render_locked(self) -> None:
        if not self._active or self._stream is None:
            return
        size = self._size_fn(fallback=(self._cols, self._rows))
        cols = max(20, size.columns)
        rows = size.lines
        if rows < 6:
            return
        if rows != self._rows or cols != self._cols:
            old_rows = self._rows
            self._cols, self._rows = cols, rows
            try:
                clear_old = ""
                if old_rows >= 6 and old_rows != rows:
                    clear_old = f"\033[{old_rows - 1};1H\033[2K\033[{old_rows};1H\033[2K"
                self._stream.write(f"{clear_old}\033[1;{rows - 2}r\033[{rows - 2};1H")
            except (OSError, ValueError):
                return
        max_w = max(1, cols - 1)
        desc_raw = f"▶ {self._description}"
        if len(desc_raw) > max_w:
            desc = desc_raw[: max(1, max_w - 1)] + "…"
        else:
            desc = desc_raw
        frac = max(0.0, min(1.0, self._fraction))
        pct = int(round(frac * 100))
        elapsed = int(max(0.0, time.monotonic() - self._started))
        suffix = f" {pct:3d}%  ({elapsed // 60:02d}:{elapsed % 60:02d})"
        bar_w = max(10, min(48, max_w - len(suffix) - 2))
        filled = int(round(bar_w * frac))
        bar = "█" * filled + "░" * (bar_w - filled)
        bar_line = f"[{bar}]{suffix}"[:max_w]
        frame = (
            f"\0337"
            f"\033[{rows - 1};1H{self._color_bold}{desc}\033[K\033[0m"
            f"\033[{rows};1H{self._color}{bar_line}\033[K\033[0m"
            f"\0338"
        )
        try:
            self._stream.write(frame)
            self._stream.flush()
        except (OSError, ValueError):
            pass

    def start(self, stream: object | None = None, *, description: str = "Starting…") -> None:
        with self._lock:
            self._depth += 1
            if self._depth > 1:
                return
            target = sys.stderr if stream is None else stream
            if not self._can_enable(target):
                return
            self._stream = target
            self._color, self._color_bold = self._detect_colors()
            self._started = time.monotonic()
            self._fraction = 0.0
            self._description = description
            self._neg_converted = 0
            self._stop_event.clear()
            size = self._size_fn(fallback=(80, 24))
            self._cols = max(20, size.columns)
            self._rows = max(6, size.lines)
            try:
                # Reserve two blank lines before locking the scroll region so
                # existing output above the bar is not overwritten.
                target.write(f"\n\n\033[1;{self._rows - 2}r\033[{self._rows - 2};1H")
                target.flush()
            except (OSError, ValueError):
                self._stream = None
                return
            self._active = True
            self._render_locked()
            if hasattr(signal, "SIGWINCH"):
                try:
                    self._prev_winch = signal.getsignal(signal.SIGWINCH)

                    def _on_winch(_signum: int, _frame: object) -> None:
                        with self._lock:
                            if self._active:
                                self._apply_scroll_region_locked()
                                self._render_locked()

                    signal.signal(signal.SIGWINCH, _on_winch)
                except ValueError:
                    self._prev_winch = None

            def _tick() -> None:
                while not self._stop_event.wait(1.0):
                    with self._lock:
                        if not self._active:
                            return
                        self._render_locked()

            self._ticker = threading.Thread(target=_tick, daemon=True)
            self._ticker.start()

    def stop(self) -> None:
        ticker: threading.Thread | None = None
        prev_winch: object = None
        with self._lock:
            if self._depth <= 0:
                return
            self._depth -= 1
            if self._depth > 0:
                return
            was_active = self._active
            self._active = False
            self._stop_event.set()
            ticker = self._ticker
            self._ticker = None
            prev_winch = self._prev_winch
            self._prev_winch = None
            stream = self._stream
            self._stream = None
            rows = self._rows
            if was_active and stream is not None:
                try:
                    stream.write(
                        f"\033[{rows - 1};1H\033[2K"
                        f"\033[{rows};1H\033[2K"
                        f"\033[r\033[{max(1, rows - 1)};1H\033[0m"
                    )
                    stream.flush()
                except (OSError, ValueError):
                    pass
        if ticker is not None:
            ticker.join(timeout=0.5)
        if prev_winch is not None and hasattr(signal, "SIGWINCH"):
            try:
                signal.signal(signal.SIGWINCH, prev_winch)
            except ValueError:
                pass

    def __enter__(self) -> "_TerminalStatusBar":
        self.start()
        return self

    def __exit__(self, _exc_type: object, _exc: object, _tb: object) -> bool:
        self.stop()
        return False

    def set_progress(self, fraction: float, description: str, *, allow_reset: bool = False) -> None:
        with self._lock:
            clamped = max(0.0, min(1.0, float(fraction)))
            if allow_reset or clamped >= self._fraction:
                self._fraction = clamped
            if description:
                self._description = description
            if self._active:
                self._render_locked()

    def write_line(self, text: str) -> None:
        out = text if text.endswith("\n") else text + "\n"
        with self._lock:
            if not self._active or self._stream is None:
                try:
                    sys.stderr.write(out)
                    sys.stderr.flush()
                except (OSError, ValueError):
                    pass
                return
            try:
                # Always anchor at the last row of the scroll region before writing
                # so logs scroll cleanly above the bottom status bar.
                self._stream.write(f"\033[{self._rows - 2};1H\033[K{out}")
                self._stream.flush()
            except (OSError, ValueError):
                pass
            self._render_locked()

    def observe_line(self, line: str) -> None:
        """Update progress bar fraction & description from local or remote log output."""
        s = line.strip()
        if not s:
            return
        if "searching Vast.ai GPU offers" in s:
            self.set_progress(0.02, "Searching Vast.ai GPU offers…")
            return
        m = re.search(r"renting Vast\.ai offer \d+ \(([^)]+)\)", s)
        if m:
            self.set_progress(0.04, f"Renting Vast.ai worker ({m.group(1)})…")
            return
        if "switching to another host" in s:
            self.set_progress(0.04, "Host failed bootstrap; switching to another Vast.ai host…", allow_reset=True)
            return
        m = re.search(r"Vast\.ai instance (\d+) status:\s*(\S+)", s)
        if m:
            self.set_progress(0.06, f"Waiting for Vast.ai instance {m.group(1)} ({m.group(2)})…")
            return
        if "SSH connected to " in s:
            self.set_progress(0.08, "SSH connected; uploading wakeword sources…")
            return
        if "uploading Capsulad wakeword sources" in s:
            self.set_progress(0.09, "Uploading Capsulad wakeword sources…")
            return
        if "bootstrapping Go, ffmpeg" in s:
            self.set_progress(0.11, "Bootstrapping worker (ffmpeg, Go, audio.cpp, CUDA)…")
            return
        if "bootstrap: installing apt" in s:
            self.set_progress(0.12, "Bootstrapping worker (installing ffmpeg, python3, Go)…")
            return
        if "bootstrap: apt packages ready" in s:
            self.set_progress(0.13, "Worker system packages ready; finishing Go & audio.cpp…")
            return
        if "bootstrap: Go ready" in s:
            self.set_progress(0.15, "Worker Go toolchain ready; finishing audio.cpp…")
            return
        if "bootstrap: installing audio.cpp" in s:
            self.set_progress(0.14, "Downloading prebuilt audio.cpp CUDA binaries…")
            return
        if "bootstrap: audio.cpp ready" in s:
            self.set_progress(0.16, "audio.cpp CUDA binaries ready; running preflight…")
            return
        if "bootstrap: running audio.cpp" in s or "bootstrap: running CUDA preflight" in s:
            self.set_progress(0.17, "Running audio.cpp & CUDA preflight check on worker GPU…")
            return
        m = re.search(r"preflight OK:\s*(.+)$", s)
        if m:
            self.set_progress(0.18, f"Worker GPU ready ({m.group(1).strip()}); starting job…")
            return
        if "running automatic dataset fetch" in s:
            self.set_progress(0.18, "Starting automatic dataset fetch, synthesis & training…")
            return
        if "building native Capsulad tools" in s:
            self.set_progress(0.19, "Building native Go tools, datasets & GGUF models…")
            return
        m = re.search(r"fetch-wakeword-corpus:\s+(\S+):\s+.+\((\d+)%,\s*([^)]+)\)", s)
        if m:
            pct = int(m.group(2))
            self.set_progress(
                0.19 + 0.09 * (pct / 100.0),
                f"Downloading {m.group(1)} ({pct}%, {m.group(3)})…",
            )
            return
        if "reserving independent negative takes" in s:
            self.set_progress(0.28, "Building warm CNEG0002 negative corpus…")
            return
        if "build-wakeword-negatives: converted " in s:
            self._neg_converted += 1
            frac = 0.29 + 0.06 * min(1.0, self._neg_converted / 760.0)
            self.set_progress(frac, f"Converting negative corpus audio ({self._neg_converted} clips)…")
            return
        if "wakeword-negatives: wrote " in s:
            self.set_progress(0.35, "Negative corpus built; starting audio.cpp server…")
            return
        if "starting audio.cpp server" in s:
            self.set_progress(0.36, "Starting audio.cpp server & loading OmniVoice + Parakeet GGUFs…")
            return
        if "audio.cpp server ready" in s:
            self.set_progress(0.39, "audio.cpp server ready; synthesizing wakeword takes…")
            return
        m = re.search(r"generated (\d+)/(\d+) verified positive takes", s)
        if m:
            done, total = int(m.group(1)), max(1, int(m.group(2)))
            self.set_progress(0.40 + 0.12 * (done / total), f"Synthesizing & verifying positive takes ({done}/{total})…")
            return
        m = re.search(r"synthesizing (\d+) same-voice confusable", s)
        if m:
            self.set_progress(0.52, f"Synthesizing {m.group(1)} confusable hard negatives…")
            return
        m = re.search(r"synthesized (\d+)/(\d+) conf negatives", s)
        if m:
            done, total = int(m.group(1)), max(1, int(m.group(2)))
            self.set_progress(0.52 + 0.14 * (done / total), f"Synthesizing confusable hard negatives ({done}/{total})…")
            return
        m = re.search(r"synthesized (\d+)/(\d+) cmd negatives", s)
        if m:
            done, total = int(m.group(1)), max(1, int(m.group(2)))
            self.set_progress(0.66 + 0.06 * (done / total), f"Synthesizing everyday commands ({done}/{total})…")
            return
        if "training and evaluating the Capsulad classifier" in s:
            self.set_progress(0.72, "Starting native waketrain classifier…")
            return
        m = re.match(r"^(validate|prepare|augment|embed|negatives|train|calibrate|finaltest)\s+(\d+)%$", s)
        if m:
            stage, pct = m.group(1), int(m.group(2))
            stage_map = {
                "validate": (0.72, 0.73, "Validating enrollment takes"),
                "prepare": (0.73, 0.74, "Preparing train/tune/test splits"),
                "augment": (0.74, 0.75, "Augmenting training takes"),
                "embed": (0.75, 0.81, "Extracting openWakeWord embeddings"),
                "negatives": (0.81, 0.82, "Assembling negative training pool"),
                "train": (0.82, 0.93, "Training candidate wakeword classifiers"),
                "calibrate": (0.93, 0.95, "Calibrating detection threshold on tune split"),
                "finaltest": (0.95, 0.96, "Evaluating held-out final test"),
            }
            lo, hi, label = stage_map[stage]
            self.set_progress(lo + (hi - lo) * (pct / 100.0), f"{label} ({pct}%)…")
            return
        if "downloading trained artifact" in s:
            self.set_progress(0.97, "Downloading & validating trained wakeword model…")
            return
        if "destroying Vast.ai instance" in s:
            self.set_progress(0.99, "Destroying Vast.ai instance…")
            return
        if "ready: " in s:
            self.set_progress(1.0, "Done! Wakeword model ready")


_STATUS_BAR = _TerminalStatusBar()


def note(message: str) -> None:
    line = f"synthetic-wakeword: {message}"
    _STATUS_BAR.observe_line(line)
    _STATUS_BAR.write_line(line)


_ANSI_ESCAPE_RE = re.compile(
    r"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[PX^_][^\x1b]*\x1b\\|[@-Z\\-_78c])"
)


def _sanitize_stream_line(raw_line: bytes) -> str | None:
    """Decode a subprocess output line, preserving CRLF text and stripping terminal control codes."""
    if not raw_line:
        return ""
    decoded = raw_line.decode("utf-8", errors="replace")
    cleaned = _ANSI_ESCAPE_RE.sub("", decoded)
    had_control = ("\r" in cleaned) or (cleaned != decoded)
    if "\r" in cleaned:
        parts = [p for p in cleaned.split("\r") if p]
        text = parts[-1] if parts else ""
    else:
        text = cleaned
    if not text and had_control:
        return None
    return text


def _run_streaming_to_bar(
    command: list[str | Path],
    *,
    cwd: Path = ROOT,
    env: dict[str, str] | None = None,
    timeout: float | None = None,
    input_bytes: bytes | None = None,
) -> int:
    """Run a subprocess while streaming output through _STATUS_BAR with process-group timeout."""
    stdin_mode = subprocess.PIPE if input_bytes is not None else subprocess.DEVNULL
    with subprocess.Popen(
        [str(c) for c in command],
        cwd=cwd,
        env=env,
        stdin=stdin_mode,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        start_new_session=True,
    ) as proc:
        timed_out = threading.Event()
        timer: threading.Timer | None = None
        stdin_thread: threading.Thread | None = None
        if timeout is not None:
            def _kill_timeout() -> None:
                timed_out.set()
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except OSError:
                    pass

            timer = threading.Timer(max(0.01, float(timeout)), _kill_timeout)
            timer.daemon = True
            timer.start()
        try:
            if input_bytes is not None and proc.stdin is not None:
                def _feed_stdin() -> None:
                    try:
                        assert proc.stdin is not None
                        proc.stdin.write(input_bytes)
                        proc.stdin.flush()
                    except OSError:
                        pass
                    finally:
                        try:
                            if proc.stdin is not None:
                                proc.stdin.close()
                        except OSError:
                            pass

                stdin_thread = threading.Thread(target=_feed_stdin, daemon=True)
                stdin_thread.start()
            assert proc.stdout is not None
            buf = bytearray()
            while True:
                chunk = proc.stdout.read1(4096) if hasattr(proc.stdout, "read1") else proc.stdout.read(4096)
                if not chunk:
                    break
                buf.extend(chunk)
                while True:
                    nl = buf.find(b"\n")
                    if nl < 0:
                        break
                    raw_line = bytes(buf[:nl])
                    del buf[: nl + 1]
                    text = _sanitize_stream_line(raw_line)
                    if text is not None:
                        _STATUS_BAR.observe_line(text)
                        _STATUS_BAR.write_line(text)
                if b"\r" in buf:
                    last_cr = buf.rfind(b"\r")
                    if last_cr < len(buf) - 1:
                        prefix = bytes(buf[:last_cr])
                        del buf[: last_cr + 1]
                        text = _sanitize_stream_line(prefix)
                        if text:
                            _STATUS_BAR.observe_line(text)
                    elif len(buf) > 8192:
                        prefix = bytes(buf[:last_cr])
                        del buf[:last_cr]
                        text = _sanitize_stream_line(prefix)
                        if text:
                            _STATUS_BAR.observe_line(text)
            if buf:
                text = _sanitize_stream_line(bytes(buf))
                if text:
                    _STATUS_BAR.observe_line(text)
                    _STATUS_BAR.write_line(text)
            status = proc.wait()
        except BaseException:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except OSError:
                pass
            proc.wait()
            raise
        finally:
            if timer is not None:
                timer.cancel()
            if stdin_thread is not None:
                stdin_thread.join(timeout=1.0)
        if timed_out.is_set():
            raise subprocess.TimeoutExpired(command, timeout or 0.0)
        return status


def run(
    command: list[str | Path],
    *,
    cwd: Path = ROOT,
    env: dict[str, str] | None = None,
    timeout: float | None = None,
) -> None:
    if _STATUS_BAR.active:
        status = _run_streaming_to_bar(command, cwd=cwd, env=env, timeout=timeout)
        if status:
            raise subprocess.CalledProcessError(status, command)
        return
    # Subprocesses must not outlive a cancelled or timed-out job.
    with subprocess.Popen(
        [str(c) for c in command], cwd=cwd, env=env, stdin=subprocess.DEVNULL, start_new_session=True
    ) as proc:
        try:
            status = proc.wait(timeout=timeout)
        except (KeyboardInterrupt, subprocess.TimeoutExpired):
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except OSError:
                pass
            proc.wait()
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
    return fetcher.transliterate_word(text)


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
    return fetcher._normalize_text(text)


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


def _script_family(text: str) -> str:
    if re.search(r"[\u0400-\u04ff]", text):
        return "cyrillic"
    if re.search(r"[\u3040-\u30ff]", text):
        return "kana"
    if re.search(r"[\uac00-\ud7af\u1100-\u11ff]", text):
        return "hangul"
    if re.search(r"[\u4e00-\u9fff]", text):
        return "han"
    return "latin"


def _canonical_latin_token(token: str) -> str | None:
    return fetcher.canonical_latin_token(token)


def _canonical_latin_phrase(norm_text: str) -> list[str] | None:
    return fetcher.canonical_latin_phrase(norm_text)


def asr_matches_word(transcript: str, word: str) -> bool:
    """Return True if the ASR transcript is ONLY the spoken wakeword.

    Enforces exact normalized token count so extra connected words or repeats
    (e.g. 'Маруся да', 'Маруся ну', 'Маруся я', 'Маруся Маруся') are rejected.
    Same-script checks require an exact normalized match (preventing stressed
    vowel conflations like 'дом' vs 'дам' or competing names like 'Мируся' and
    'Марусь'). Cross-script matches (e.g. Latin 'Commandir' for Cyrillic
    'Командир') require every character in both strings to be transliterable
    (so '播放Alexa' cannot strip '播放' to match 'Alexa') and require an exact
    match after canonical transliteration and doubled-letter normalization.
    """
    norm_t = normalize_transcript(transcript)
    norm_w = normalize_transcript(word)
    if not norm_t or not norm_w:
        return False
    tokens_t = norm_t.split()
    tokens_w = norm_w.split()
    if len(tokens_t) != len(tokens_w):
        return False
    if norm_t == norm_w:
        return True
    if _script_family(norm_t) == _script_family(norm_w):
        return False
    canon_t = _canonical_latin_phrase(norm_t)
    canon_w = _canonical_latin_phrase(norm_w)
    if canon_t is None or canon_w is None:
        return False
    return canon_t == canon_w


def asr_contains_exact_word(transcript: str, word: str) -> bool:
    """Return True if a negative clip accidentally spoke the wakeword itself."""
    return fetcher.text_contains_phrase(transcript, word, allow_compound_substring=False)


def _phonetic_skeleton(text: str) -> str:
    """Collapse unstressed Russian/Latin vowel reductions into a phonetic skeleton."""
    s = transliterate_word(normalize_transcript(text).replace(" ", ""))
    s = s.replace("ya", "a").replace("yu", "u").replace("yo", "o").replace("ye", "e")
    s = re.sub(r"[ao]", "a", s)
    s = re.sub(r"[eiy]", "i", s)
    return re.sub(r"[^a-z0-9]", "", s)


def asr_negative_collides_with_word(transcript: str, word: str, intended_text: str = "") -> bool:
    """Return True if a negative clip's ASR transcript spoke the wakeword or a garbled near-homophone.

    Catches both exact wakeword mentions and cases where TTS mispronounced a
    confusable into a wakeword near-homophone (e.g. 'риса' -> 'Крися.',
    'к рису' -> 'Крисо!'/'Крису.', 'грызть' -> 'Крысь.' for 'Крыса'), while
    preserving faithful pronunciations of legitimate confusables like 'кресло'.
    """
    if asr_contains_exact_word(transcript, word) or asr_matches_word(transcript, word):
        return True
    norm_t = normalize_transcript(transcript)
    norm_w = normalize_transcript(word)
    if not norm_t or not norm_w:
        return False
    sk_w = _phonetic_skeleton(norm_w)
    if not sk_w or len(sk_w) < 4:
        return False
    intended_tokens = {
        _phonetic_skeleton(tok)
        for tok in normalize_transcript(intended_text).split()
        if tok
    }
    candidates = [norm_t] + (norm_t.split() if len(norm_w.split()) == 1 else [])
    for cand in candidates:
        sk_c = _phonetic_skeleton(cand)
        if not sk_c:
            continue
        if sk_c == sk_w:
            return True
        if len(sk_w) >= 4 and sk_c.startswith(sk_w[:-1]) and len(sk_c) <= len(sk_w) + 1:
            if sk_c not in intended_tokens:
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


def generate_confusables(word: str, language: str, extra: list[str] | None = None) -> list[str]:
    """Build phonetically distinct hard-negative words/phrases without homophones.

    Preserves ALL valid user-supplied confusables (never silently drops entries),
    prepends high-priority auto-generated onset/suffix truncations and consonant
    swaps, and fills with curated common confusables when no large user list is
    provided.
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
        # Never include the exact wakeword (script-aware for CJK & spaced scripts).
        if fetcher.text_contains_phrase(cleaned, word, allow_compound_substring=False):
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

    # 1. Partial truncations (<= 60% of length) for 6+ letter words teach the
    #    model not to fire on half-spoken prefixes/suffixes without feeding TTS
    #    unpronounceable 3-letter fragments (e.g. 'Кры'/'ыса' for 5-letter 'Крыса').
    tokens = word.strip().split()
    base = tokens[-1] if tokens else word.strip()
    if len(base) >= 6:
        max_cut = max(3, int(len(base) * 0.60))
        for cut in sorted({3, 4, max_cut}):
            if 3 <= cut <= max_cut < len(base):
                add(base[:cut], auto_items)
                suffix = base[len(base) - cut:]
                if suffix and suffix[0].casefold() not in ("ы", "ь", "ъ"):
                    add(suffix, auto_items)
    if len(tokens) >= 2:
        for tok in tokens:
            if len(tok) >= 3:
                add(tok, auto_items)

    # 2. Strong consonant-place swaps (only when no user confusable list was
    #    supplied, avoiding invented gibberish like 'тныса' when real words exist).
    if not user_items:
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

    selected: list[str] = list(auto_items) + list(user_items)
    if len(selected) < 32:
        selected.extend(fallback_items[: max(0, 32 - len(selected))])
    return selected


def everyday_negatives(word: str, language: str) -> list[str]:
    """Return everyday commands and phrases in language, excluding any containing word."""
    pool = EVERYDAY_PHRASES.get(language, EVERYDAY_PHRASES["en"])
    out = []
    for phrase in pool:
        if not normalize_transcript(phrase):
            continue
        if fetcher.text_contains_phrase(phrase, word, allow_compound_substring=True):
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


def _stream_group_key(stream: dict) -> str:
    """Return the speaker/utterance isolation group for a stream."""
    explicit = str(stream.get("group") or "").strip()
    if explicit:
        return explicit
    if stream.get("source_id") == "librispeech":
        # LibriSpeech utterance IDs end in <speaker>-<chapter>-<utt> (e.g.
        # ls-test-clean-61-61-70968-0000 -> speaker 61).
        sid = str(stream.get("id") or "")
        match = re.search(r"(\d+)-(\d+)-(\d+)$", sid)
        if match:
            return f"ls-speaker:{match.group(1)}"
        ref = str(stream.get("source_ref") or "")
        ref_match = re.search(r"(\d+)-(\d+)-(\d+)\.flac$", ref)
        if ref_match:
            return f"ls-speaker:{ref_match.group(1)}"
    return f"file:{stream['id']}"


def reserve_enrollment(streams: list[dict], seed: int) -> list[dict]:
    """Keep whole files (and whole speech speaker/utterance groups) out of CNEG for enrollment."""
    rng = random.Random(seed)
    reserved = []
    for kind in ("noise", "speech"):
        group = []
        for split in sorted(corpus.SPLITS):
            candidates = [s for s in streams if s["kind"] == kind and s["split"] == split]
            if kind == "noise":
                rng.shuffle(candidates)
                retained = 2
                if len(candidates) < retained:
                    raise corpus.CorpusError(f"need at least two noise files in {split} for CNEG preroll")
                count = min(3, len(candidates) // 2, max(0, len(candidates) - retained))
                group.extend(candidates[:count])
            else:
                by_group: dict[str, list[dict]] = {}
                for s in candidates:
                    by_group.setdefault(_stream_group_key(s), []).append(s)
                group_keys = list(by_group.keys())
                rng.shuffle(group_keys)
                retained_groups = 1
                count = min(3, len(group_keys) // 2, max(0, len(group_keys) - retained_groups))
                for gk in group_keys[:count]:
                    members = list(by_group[gk])
                    rng.shuffle(members)
                    group.append(members[0])
        if len(group) < 3:
            raise corpus.CorpusError(
                f"not enough distinct {kind} files for enrollment and CNEG: need three reservable "
                "takes; provide three noise and two speech files per train/tune/test split"
            )
        reserved.extend(group)
    return reserved


_IMPULSIVE_NOISE_HINTS = (
    "shuttingdoor", "door", "typing", "keyboard", "clapping", "clap",
    "munching", "copying", "knock", "cough", "sneeze", "bark", "scream",
    "babble", "speech", "chatter",
)


def _is_stationary_room_floor(wav_path: Path) -> bool:
    """Return True if a 16 kHz mono WAV is steady room noise rather than impulsive spikes."""
    samples = _read_pcm16_wav(wav_path)
    step = 800  # 50 ms at 16 kHz
    if len(samples) < step * 4:
        return False
    rms_vals = [
        math.sqrt(sum(v * v for v in samples[i : i + step]) / step)
        for i in range(0, len(samples) - step + 1, step)
    ]
    rms_vals.sort()
    median = rms_vals[len(rms_vals) // 2]
    p95 = rms_vals[min(len(rms_vals) - 1, int(len(rms_vals) * 0.95))]
    return median >= 10.0 and p95 <= median * 3.0


def reserve_synth_floor_noise(streams: list[dict], reserved_ids: set[str], seed: int) -> list[dict]:
    """Reserve up to 2 extra train-split noise files strictly for TTS room floors.

    These files are excluded from BOTH CNEG and waketrain's -ambient pool so no
    held-out room recording can ever leak into synthesized training/test clips.
    Prefers stationary room-noise clips over impulsive sound effects (like door
    slams or typing). When a minimal dataset has no spare noise files beyond the
    2-file CNEG preroll requirement, returns [] and synthesis falls back to
    synthetic pink room noise instead of touching -ambient.
    """
    candidates = [
        s for s in streams
        if s["kind"] == "noise" and s["split"] == "train" and s["id"] not in reserved_ids
    ]
    if len(candidates) < 4:
        return []
    rng = random.Random(seed ^ 0x5A17)
    steady: list[dict] = []
    other: list[dict] = []
    for s in candidates:
        ident = f"{s.get('id', '')} {s.get('path', '')}".lower()
        if any(hint in ident for hint in _IMPULSIVE_NOISE_HINTS):
            other.append(s)
        else:
            steady.append(s)
    rng.shuffle(steady)
    rng.shuffle(other)
    ordered = steady + other
    return ordered[: min(2, len(candidates) - 2)]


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


def _convert_and_hash_pcm(src: Path, dst: Path, *, limit: int | None = None) -> tuple[str, str]:
    """Decode src to canonical 16 kHz mono s16le WAV, returning (full_pcm_sha256, clipped_pcm_sha256)."""
    dst.parent.mkdir(parents=True, exist_ok=True)
    full_tmp = dst.with_suffix(".full.tmp.wav")
    try:
        convert(src, full_tmp)
        full_pcm_hash = corpus.pcm_sha256_wav(full_tmp)
        if limit is None:
            os.replace(full_tmp, dst)
            return full_pcm_hash, full_pcm_hash
        max_frames = int(limit * 16000)
        with wave.open(str(full_tmp), "rb") as src_wav:
            params = src_wav.getparams()
            frames = src_wav.readframes(max_frames)
        with wave.open(str(dst), "wb") as dst_wav:
            dst_wav.setnchannels(params.nchannels)
            dst_wav.setsampwidth(params.sampwidth)
            dst_wav.setframerate(params.framerate)
            dst_wav.writeframes(frames)
        dest_pcm_hash = corpus.pcm_sha256_wav(dst)
        return full_pcm_hash, dest_pcm_hash
    finally:
        try:
            full_tmp.unlink()
        except FileNotFoundError:
            pass


def prepare_negatives(
    args: argparse.Namespace, manifest: Path, work: Path, result: Path, exporter: Path
) -> tuple[Path, list[dict]]:
    note("reserving independent negative takes and building the warm corpus")
    sources, streams, by_id = corpus.validate_manifest(corpus.load_json(manifest), manifest.parent)
    reserved = reserve_enrollment(streams, args.seed)
    reserved_ids = {s["id"] for s in reserved}
    reserved_speech_groups = {_stream_group_key(s) for s in reserved if s["kind"] == "speech"}
    synth_floors = reserve_synth_floor_noise(streams, reserved_ids, args.seed)
    synth_floor_ids = {s["id"] for s in synth_floors}
    all_excluded_ids = reserved_ids | synth_floor_ids | {
        s["id"] for s in streams
        if s["kind"] == "speech" and _stream_group_key(s) in reserved_speech_groups
    }
    receipts = []
    seen_hashes: set[str] = set()
    seen_pcm_hashes: set[str] = set()
    for index, stream in enumerate(reserved):
        src = stream["resolved_input"]
        digest = corpus.sha256_file(src)
        kind = stream["kind"]
        dest = work / kind / f"{index:04d}-{corpus.safe_stem(stream['id'])}.wav"
        full_pcm_hash, dest_pcm_hash = _convert_and_hash_pcm(src, dest, limit=8 if kind == "noise" else 4)
        if digest in seen_hashes or full_pcm_hash in seen_pcm_hashes or dest_pcm_hash in seen_pcm_hashes:
            raise corpus.CorpusError(f"duplicate enrollment audio: {stream['id']}")
        seen_hashes.add(digest)
        seen_pcm_hashes.add(full_pcm_hash)
        seen_pcm_hashes.add(dest_pcm_hash)
        with wave.open(str(dest), "rb") as wav:
            if wav.getnframes() < (16000 if kind == "noise" else 8000):
                raise corpus.CorpusError(f"{stream['id']}: selected {kind} take is too short")
        receipts.append({
            **{k: v for k, v in stream.items() if k != "resolved_input"},
            "role": "enrollment",
            "source": by_id[stream["source_id"]],
            "source_sha256": digest,
            "pcm_sha256": full_pcm_hash,
            "wav_sha256": corpus.sha256_file(dest),
        })
    for index, stream in enumerate(synth_floors):
        src = stream["resolved_input"]
        digest = corpus.sha256_file(src)
        dest = work / "synth-floor" / f"{index:04d}-{corpus.safe_stem(stream['id'])}.wav"
        full_pcm_hash, dest_pcm_hash = _convert_and_hash_pcm(src, dest, limit=12)
        if (
            digest in seen_hashes
            or full_pcm_hash in seen_pcm_hashes
            or dest_pcm_hash in seen_pcm_hashes
            or not _is_stationary_room_floor(dest)
        ):
            try:
                dest.unlink()
            except FileNotFoundError:
                pass
            continue
        seen_hashes.add(digest)
        seen_pcm_hashes.add(full_pcm_hash)
        seen_pcm_hashes.add(dest_pcm_hash)
        receipts.append({
            **{k: v for k, v in stream.items() if k != "resolved_input"},
            "role": "synth_floor",
            "source": by_id[stream["source_id"]],
            "source_sha256": digest,
            "pcm_sha256": full_pcm_hash,
            "wav_sha256": corpus.sha256_file(dest),
        })
    remaining = []
    for stream in streams:
        if stream["id"] not in all_excluded_ids:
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
        row_pcm = row.get("pcm_sha256")
        if not isinstance(row_pcm, str) or not row_pcm:
            raise corpus.CorpusError(f"{row['id']}: corpus provenance missing pcm_sha256")
        if row["source_sha256"] in seen_hashes or row_pcm in seen_pcm_hashes:
            raise corpus.CorpusError(f"{row['id']}: corpus audio duplicates an enrollment take or synthesis floor")
    return negatives, receipts


# --- Synthesis, room-floor padding, and ASR verification --------------------


def _format_voice_prompt(voice: str, lang_code: str, variant_idx: int) -> str:
    """Format an OmniVoice Voice Design instruct string from attribute tuples."""
    if lang_code == "en":
        return f"{voice}, {EN_ACCENTS[variant_idx % len(EN_ACCENTS)]}"
    return voice


def voice_plan(takes: int, seed: int, language: str) -> list[str]:
    lang_code = language.lower() if language.lower() in LANGUAGES else next(
        (code for code, name in LANGUAGES.items() if name.lower() == language.lower()),
        language.lower(),
    )
    rng = random.Random(seed)
    prompts = []
    variant_idx = 0
    # Round-robin timbres instead of spending a small run on one voice family.
    while len(prompts) < takes:
        voices = list(VOICES)
        rng.shuffle(voices)
        for voice in voices[:takes - len(prompts)]:
            prompts.append(_format_voice_prompt(voice, lang_code, variant_idx))
            variant_idx += 1
    return prompts


def _read_pcm16_wav(path: Path) -> list[int]:
    with wave.open(str(path), "rb") as wav:
        frames = wav.readframes(wav.getnframes())
    return list(struct.unpack(f"<{len(frames) // 2}h", frames))


def _find_positive_active_span(rms: list[float], *, multi_word: bool = False) -> tuple[int, int] | None:
    """Validate a 10 ms-hop RMS envelope for a single clean wakeword utterance.

    Rejects clips that contain an internal pause or low-energy valley separating
    two distinct bursts (e.g. a spoken wakeword followed by a detached exhale,
    sigh, or exclamation burst), which would drag trimWord's wordEnd past the
    actual word and cause premature-activation or missed-word failures.
    """
    if not rms:
        return None
    rms_peak = max(rms)
    if rms_peak < 1e-4:
        return None
    active = [i for i, v in enumerate(rms) if v >= rms_peak * 0.12]
    if len(active) < 12:
        return None
    max_active_gap = 16 if multi_word else 10
    for j in range(len(active) - 1):
        if active[j + 1] - active[j] > max_active_gap:
            return None
    core = [i for i, v in enumerate(rms) if v >= rms_peak * 0.20]
    if len(core) >= 10:
        max_core_gap = 20 if multi_word else 13
        for j in range(len(core) - 1):
            if core[j + 1] - core[j] > max_core_gap:
                return None
    # Keep the 12% active boundary on both ends so quiet unstressed final vowels
    # (e.g. final "-а" in "Крыса") are never chopped off.
    return active[0], active[-1]


def _positive_duration_bounds_ms(durations_ms: list[int]) -> tuple[int, int]:
    """Compute an adaptive [min_ms, max_ms] band around the wakeword's median duration."""
    ordered = sorted(durations_ms)
    mid = len(ordered) // 2
    median = ordered[mid] if len(ordered) % 2 == 1 else (ordered[mid - 1] + ordered[mid]) // 2
    lo = max(180, min(int(median * 0.55), median - 180))
    hi = min(1350, max(int(median * 1.45), median + 220))
    return lo, hi


def _decode_wav_mono_f32(wav_bytes: bytes) -> tuple[array.array, int]:
    """Decode RIFF/WAVE PCM (8/16/24/32-bit int or 32-bit IEEE float) to mono float32 array."""
    if len(wav_bytes) < 12 or wav_bytes[:4] != b"RIFF" or wav_bytes[8:12] != b"WAVE":
        raise ValueError("audio.cpp returned invalid WAV payload (missing RIFF/WAVE header)")
    fmt_tag: int | None = None
    channels = 1
    rate = 0
    bits = 16
    data: bytes | None = None
    pos = 12
    n = len(wav_bytes)
    while pos + 8 <= n:
        chunk_id = wav_bytes[pos : pos + 4]
        chunk_size = struct.unpack_from("<I", wav_bytes, pos + 4)[0]
        pos += 8
        chunk_end = min(n, pos + chunk_size)
        if chunk_id == b"fmt " and chunk_end - pos >= 16:
            fmt_tag, channels, rate, _byte_rate, _block_align, bits = struct.unpack_from("<HHIIHH", wav_bytes, pos)
            if fmt_tag == 0xFFFE and chunk_end - pos >= 40:
                subfmt = struct.unpack_from("<H", wav_bytes, pos + 24)[0]
                fmt_tag = subfmt
        elif chunk_id == b"data":
            data = wav_bytes[pos:chunk_end]
        pos += chunk_size + (chunk_size & 1)
    if fmt_tag not in (1, 3) or rate <= 0 or channels <= 0 or not data:
        raise ValueError(f"unsupported WAV format from audio.cpp (tag={fmt_tag}, ch={channels}, rate={rate}, bits={bits})")

    if fmt_tag == 3 and bits == 32:
        raw = array.array("f")
        raw.frombytes(data[: (len(data) // 4) * 4])
        if sys.byteorder != "little":
            raw.byteswap()
        samples = raw
    elif fmt_tag == 1 and bits == 16:
        raw16 = array.array("h")
        raw16.frombytes(data[: (len(data) // 2) * 2])
        if sys.byteorder != "little":
            raw16.byteswap()
        inv = 1.0 / 32768.0
        samples = array.array("f", (v * inv for v in raw16))
    elif fmt_tag == 1 and bits == 32:
        raw32 = array.array("i")
        raw32.frombytes(data[: (len(data) // 4) * 4])
        if sys.byteorder != "little":
            raw32.byteswap()
        inv = 1.0 / 2147483648.0
        samples = array.array("f", (v * inv for v in raw32))
    elif fmt_tag == 1 and bits == 24:
        inv = 1.0 / 8388608.0
        count = len(data) // 3
        samples = array.array("f")
        for i in range(count):
            b0, b1, b2 = data[i * 3], data[i * 3 + 1], data[i * 3 + 2]
            val = b0 | (b1 << 8) | (b2 << 16)
            if val & 0x800000:
                val -= 0x1000000
            samples.append(val * inv)
    elif fmt_tag == 1 and bits == 8:
        samples = array.array("f", ((b - 128) / 128.0 for b in data))
    else:
        raise ValueError(f"unsupported WAV sample encoding (tag={fmt_tag}, bits={bits})")

    if channels == 1:
        return samples, rate
    n_frames = len(samples) // channels
    inv_ch = 1.0 / channels
    mono = array.array("f", (
        sum(samples[i * channels : (i + 1) * channels]) * inv_ch
        for i in range(n_frames)
    ))
    return mono, rate


def _write_pcm16_wav(pcm: array.array, rate: int, path: Path) -> None:
    """Peak-normalize mono float32 PCM to 0.65 and write a 16-bit mono WAV."""
    if not pcm:
        raise ValueError("silent TTS output")
    peak = max(abs(v) for v in pcm)
    if not math.isfinite(peak) or peak < 0.005:
        raise ValueError("silent TTS output")
    scale = (0.65 / peak) * 32767.0
    out = array.array("h", (
        max(-32768, min(32767, int(round(v * scale))))
        for v in pcm
    ))
    if sys.byteorder != "little":
        out.byteswap()
    with wave.open(str(path), "wb") as wav:
        wav.setparams((1, 2, rate, 0, "NONE", "not compressed"))
        wav.writeframes(out.tobytes())


def _trim_positive_tts_pcm(pcm, rate: int, *, multi_word: bool = False) -> array.array | None:
    """Trim leading/trailing silence/breath from a raw TTS positive clip.

    Returns the trimmed 1-D float32 array, or None if the clip is silent, has a
    detached trailing burst or internal pause, or falls outside a plausible
    wakeword duration (0.18..1.35 s).
    """
    buf = pcm if isinstance(pcm, array.array) and pcm.typecode == "f" else array.array("f", pcm)
    n_samples = len(buf)
    if n_samples < int(0.18 * rate):
        return None
    peak = 0.0
    for v in buf:
        if not math.isfinite(v):
            return None
        av = abs(v)
        if av > peak:
            peak = av
    if peak < 0.005:
        return None
    frame = max(1, int(0.02 * rate))  # 20 ms
    hop = max(1, int(0.01 * rate))    # 10 ms
    n_frames = 1 + (n_samples - frame) // hop
    if n_frames <= 0:
        return None
    inv_frame = 1.0 / frame
    rms = [
        math.sqrt(sum(v * v for v in buf[i * hop : i * hop + frame]) * inv_frame)
        for i in range(n_frames)
    ]
    span = _find_positive_active_span(rms, multi_word=multi_word)
    if span is None:
        return None
    first_frame, last_frame = span
    lead_margin = int(0.03 * rate)  # keep 30 ms natural onset
    tail_margin = int(0.01 * rate)  # tight 10 ms tail so breath does not stretch wordEnd
    lo = max(0, first_frame * hop - lead_margin)
    hi = min(n_samples, last_frame * hop + frame + tail_margin)
    dur = (hi - lo) / rate
    if not 0.18 <= dur <= 1.35:
        return None
    trimmed = array.array("f", buf[lo:hi])
    # Apply a brief 25 ms cosine fade-out on the trimmed edge so no sharp click
    # or quiet breath tail extends trimWord's energy boundary.
    fade = min(int(0.025 * rate), len(trimmed) // 4)
    if fade > 1:
        start = len(trimmed) - fade
        denom = fade - 1
        for k in range(fade):
            trimmed[start + k] *= 0.5 * (1.0 + math.cos(math.pi * k / denom))
    return trimmed


def _trim_negative_tts_pcm(pcm, rate: int, *, max_dur_s: float = 6.0) -> array.array | None:
    """Trim dead leading/trailing silence from a negative TTS clip."""
    buf = pcm if isinstance(pcm, array.array) and pcm.typecode == "f" else array.array("f", pcm)
    n_samples = len(buf)
    if n_samples < int(0.18 * rate):
        return None
    peak = 0.0
    for v in buf:
        if not math.isfinite(v):
            return None
        av = abs(v)
        if av > peak:
            peak = av
    if peak < 0.005:
        return None
    frame = max(1, int(0.02 * rate))
    hop = max(1, int(0.01 * rate))
    n_frames = 1 + (n_samples - frame) // hop
    if n_frames <= 0:
        return None
    inv_frame = 1.0 / frame
    rms = [
        math.sqrt(sum(v * v for v in buf[i * hop : i * hop + frame]) * inv_frame)
        for i in range(n_frames)
    ]
    rms_peak = max(rms)
    if rms_peak < 1e-4:
        return None
    thresh = rms_peak * 0.06
    active = [i for i, v in enumerate(rms) if v >= thresh]
    if len(active) < 10:
        return None
    margin = int(0.04 * rate)
    lo = max(0, active[0] * hop - margin)
    hi = min(n_samples, active[-1] * hop + frame + margin)
    dur = (hi - lo) / rate
    if not 0.18 <= dur <= max_dur_s:
        return None
    trimmed = array.array("f", buf[lo:hi])
    fade = min(int(0.015 * rate), len(trimmed) // 4)
    if fade > 1:
        start = len(trimmed) - fade
        denom = fade - 1
        for k in range(fade):
            trimmed[start + k] *= 0.5 * (1.0 + math.cos(math.pi * k / denom))
    return trimmed


def _mix_room_floor_wav(
    src_wav: Path,
    dst_wav: Path,
    room_clips: list[tuple[str, list[int]]] | list[list[int]],
    rng: random.Random,
    *,
    lead_samples: int = 5600,   # 350 ms
    tail_samples: int = 7200,   # 450 ms
) -> dict[str, object]:
    """Pad a 16 kHz mono WAV with quiet real room floor instead of digital zeros.

    Capsulad's padOriginal tiles the recording's own pre/post regions as context
    for held-out evaluation; digital silence would fabricate an artificial
    acoustic floor never seen by a real microphone. When no disjoint synthesis
    room clips are available, falls back to a band-limited synthetic pink-ish
    room floor (never leaking held-out -ambient recordings).
    """
    speech = _read_pcm16_wav(src_wav)
    total = lead_samples + len(speech) + tail_samples
    target_dbfs = rng.uniform(-52.0, -43.0)
    target_rms = 32767.0 * (10.0 ** (target_dbfs / 20.0))
    floor_source = "synthetic-pink"
    floor_offset = 0
    if room_clips:
        pick = room_clips[rng.randrange(len(room_clips))]
        if isinstance(pick, tuple):
            floor_source, clip = pick
        else:
            floor_source, clip = "room-clip", pick
        floor_offset = rng.randrange(len(clip)) if len(clip) > 1 else 0
        floor = [float(clip[(floor_offset + i) % len(clip)]) for i in range(total)]
        rms = math.sqrt(sum(v * v for v in floor) / max(1, len(floor)))
        scale = (target_rms / rms) if rms > 0 else 0.0
    else:
        # Lightweight 1-pole filtered noise gives a realistic room-like spectrum
        # when a minimal fixture has no spare synthesis-only noise clips.
        floor = [0.0] * total
        state = 0.0
        for i in range(total):
            state = 0.78 * state + 0.22 * rng.gauss(0.0, 1.0)
            floor[i] = state
        rms = math.sqrt(sum(v * v for v in floor) / max(1, len(floor)))
        scale = (target_rms / rms) if rms > 0 else 0.0

    out = bytearray(total * 2)
    for i in range(total):
        s = speech[i - lead_samples] if lead_samples <= i < lead_samples + len(speech) else 0
        # Add 1-LSB dither plus scaled room floor.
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
    return {
        "floor_source": floor_source,
        "floor_offset": floor_offset,
        "floor_dbfs": round(target_dbfs, 2),
    }


def _resolve_asr_model(args: argparse.Namespace) -> str:
    """Pick the audio.cpp ASR model spec for args.language, falling back to Qwen3-ASR for CJK."""
    if args.asr_model == DEFAULT_ASR_MODEL and args.language not in PARAKEET_V3_LANGUAGES:
        note(
            f"Parakeet TDT v3 covers European languages only; "
            f"using {CJK_FALLBACK_ASR_MODEL} for language={args.language}"
        )
        return CJK_FALLBACK_ASR_MODEL
    return args.asr_model


def _infer_audiocpp_family(model_spec: str, *, task: str) -> str:
    """Infer the audio.cpp model family name from a GGUF path/spec."""
    low = model_spec.lower()
    if task == "tts":
        if "omnivoice" in low:
            return "omnivoice"
        if "qwen3" in low:
            return "qwen3_tts"
        if "kokoro" in low:
            return "kokoro_tts"
        if "pocket" in low:
            return "pocket_tts"
        return "omnivoice"
    if "parakeet" in low or "orukeet" in low:
        return "parakeet_tdt"
    if "qwen3" in low:
        return "qwen3_asr"
    if "sensevoice" in low:
        return "sensevoice"
    if "whisper" in low:
        return "whisper"
    return "parakeet_tdt"


def _extract_asr_text(result: object) -> str:
    if result is None:
        return ""
    if isinstance(result, str):
        return result.strip()
    if isinstance(result, dict):
        return str(result.get("text") or result.get("transcript") or "").strip()
    if hasattr(result, "text"):
        return str(getattr(result, "text") or "").strip()
    if isinstance(result, (list, tuple)):
        return " ".join(_extract_asr_text(item) for item in result).strip()
    return str(result).strip()


def _find_audiocpp_server(explicit: Path | str | None = None) -> Path:
    """Locate the native audiocpp_server executable (from 0xShug0/audio.cpp)."""
    candidates: list[Path] = []
    if explicit:
        candidates.append(Path(explicit).expanduser())
    env_bin = os.environ.get("AUDIOCPP_SERVER", "").strip()
    if env_bin:
        candidates.append(Path(env_bin).expanduser())
    which = shutil.which("audiocpp_server")
    if which:
        candidates.append(Path(which))
    candidates.extend([
        Path("/app/audiocpp_server"),
        Path("/app/bin/audiocpp_server"),
        Path("/usr/local/bin/audiocpp_server"),
        Path("/opt/audio.cpp/bin/audiocpp_server"),
        Path("/workspace/.tools/audio.cpp/build/bin/audiocpp_server"),
    ])
    for cand in candidates:
        if cand.is_file() and os.access(cand, os.X_OK):
            return cand.resolve()
    for root in (Path("/workspace/.tools/audio.cpp"), Path("/app"), Path("/opt"), Path("/usr/local")):
        if not root.is_dir():
            continue
        try:
            for item in root.rglob("audiocpp_server"):
                if item.is_file() and os.access(item, os.X_OK):
                    return item.resolve()
        except OSError:
            continue
    raise FileNotFoundError(
        "audiocpp_server binary not found; install 0xShug0/audio.cpp, pass --audiocpp-server PATH, "
        "or let Vast.ai bootstrap fetch the official Linux CUDA release"
    )


def _hf_head_ok(url: str) -> bool:
    req = urllib.request.Request(url, method="HEAD", headers={"User-Agent": "capsulad-waketrain/1.0"})
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            return 200 <= getattr(resp, "status", 200) < 400
    except urllib.error.HTTPError as exc:
        if exc.code == 404:
            return False
        return True
    except OSError:
        return True


def _discover_hf_gguf(repo: str, hint_path: str, revision: str = "main") -> str | None:
    """Query the public Hugging Face repo tree to locate a matching .gguf if hint_path moved."""
    hint_parent = hint_path.rsplit("/", 1)[0] if "/" in hint_path else ""
    hint_stem = Path(hint_path).stem.lower()
    hint_tokens = [tok for tok in re.split(r"[^a-z0-9]+", hint_stem) if tok and tok not in ("f16", "bf16", "q8", "0", "gguf")]

    def _list_tree(subpath: str) -> list[dict]:
        suffix = f"/{subpath}" if subpath else ""
        url = f"https://huggingface.co/api/models/{repo}/tree/{revision}{suffix}"
        req = urllib.request.Request(url, headers={"User-Agent": "capsulad-waketrain/1.0"})
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                data = json.loads(resp.read().decode("utf-8", errors="replace"))
                return data if isinstance(data, list) else []
        except Exception:
            return []

    files: list[str] = []
    if hint_parent:
        for entry in _list_tree(hint_parent):
            if isinstance(entry, dict) and entry.get("type") == "file" and str(entry.get("path", "")).lower().endswith(".gguf"):
                files.append(str(entry["path"]))
    if not files:
        for entry in _list_tree(""):
            if not isinstance(entry, dict):
                continue
            p = str(entry.get("path", ""))
            if entry.get("type") == "file" and p.lower().endswith(".gguf"):
                files.append(p)
            elif entry.get("type") == "directory" and any(tok in p.lower() for tok in hint_tokens[:2]):
                for sub in _list_tree(p):
                    if isinstance(sub, dict) and sub.get("type") == "file" and str(sub.get("path", "")).lower().endswith(".gguf"):
                        files.append(str(sub["path"]))
    if not files:
        return None

    def _rank(path_str: str) -> tuple[int, int, int, str]:
        low = path_str.lower()
        tok_hits = sum(1 for tok in hint_tokens if tok in low)
        is_legacy = 1 if "legacy" in low else 0
        if "f16.gguf" in low and "bf16" not in low:
            quant_prio = 0
        elif "bf16.gguf" in low:
            quant_prio = 1
        elif "q8_0.gguf" in low:
            quant_prio = 2
        else:
            quant_prio = 3
        return (-tok_hits, is_legacy, quant_prio, path_str)

    files.sort(key=_rank)
    return files[0]


def _resolve_gguf_model(
    spec: str,
    model_cache: Path,
    *,
    revision: str | None = None,
    label: str = "model",
) -> tuple[Path, dict[str, object]]:
    """Resolve a local path, direct URL, or Hugging Face '<repo>:<path>' spec to a local GGUF."""
    local = Path(spec).expanduser()
    if local.exists():
        resolved = local.resolve()
        if resolved.is_file():
            return resolved, {"model_path": str(resolved), "model_sha256": corpus.sha256_file(resolved)}
        ggufs = sorted(resolved.rglob("*.gguf"))
        return resolved, {
            "model_dir": str(resolved),
            "gguf_sha256": {str(f.relative_to(resolved)): corpus.sha256_file(f) for f in ggufs},
        }

    model_cache.mkdir(parents=True, exist_ok=True)
    if spec.startswith(("https://", "http://")):
        name = corpus.safe_stem(Path(spec.split("?", 1)[0]).stem) + ".gguf"
        dest = model_cache / name
        fetcher.download(spec, dest, connections=6)
        return dest.resolve(), {"model_url": spec, "model_sha256": corpus.sha256_file(dest)}

    if ":" not in spec:
        raise ValueError(
            f"invalid {label} spec {spec!r}: provide an existing local .gguf path, an https:// URL, "
            f"or a Hugging Face '<repo_id>:<file_path>' spec (e.g. {DEFAULT_MODEL!r})"
        )
    repo, rel_path = spec.split(":", 1)
    repo = repo.strip()
    rel_path = rel_path.strip().lstrip("/")
    rev = (revision or "main").strip()
    if not repo or not rel_path:
        raise ValueError(f"invalid Hugging Face {label} spec: {spec!r}")

    repo_dir = model_cache / corpus.safe_stem(repo.replace("/", "__"))
    dest = repo_dir / rel_path
    url = f"https://huggingface.co/{repo}/resolve/{rev}/{rel_path}"
    if not (dest.is_file() and dest.stat().st_size > 0):
        if not _hf_head_ok(url):
            discovered = _discover_hf_gguf(repo, rel_path, rev)
            if discovered and discovered != rel_path:
                note(f"resolved {label} GGUF via Hugging Face tree: {repo}:{discovered}")
                rel_path = discovered
                dest = repo_dir / rel_path
                url = f"https://huggingface.co/{repo}/resolve/{rev}/{rel_path}"
        note(f"downloading {label} GGUF ({Path(rel_path).name})")
        fetcher.download(url, dest, connections=6)
    else:
        note(f"reusing cached {label} GGUF ({dest.name})")
    return dest.resolve(), {
        "hugging_face_repo": repo,
        "hugging_face_path": rel_path,
        "hugging_face_revision": rev,
        "model_sha256": corpus.sha256_file(dest),
    }


def _collect_declared_option_names(node: object, out: set[str]) -> None:
    """Recursively harvest option/parameter names from /v1/models?include_params=true."""
    if isinstance(node, dict):
        name = node.get("name") or node.get("key")
        if isinstance(name, str) and name:
            out.add(name)
        for k, v in node.items():
            if k in ("params", "parameters", "options", "request_options", "default_request_options", "fields", "schema"):
                if isinstance(v, dict):
                    out.update(str(opt) for opt in v.keys())
                _collect_declared_option_names(v, out)
            elif isinstance(v, (dict, list)):
                _collect_declared_option_names(v, out)
    elif isinstance(node, list):
        for item in node:
            _collect_declared_option_names(item, out)


class _AudioCppServer:
    """Manages a local 0xShug0/audio.cpp audiocpp_server process for TTS + ASR."""

    def __init__(
        self,
        *,
        binary: Path | None,
        work: Path,
        backend: str,
        tts_model_path: Path,
        tts_family: str,
        asr_model_path: Path | None = None,
        asr_family: str | None = None,
        port: int | None = None,
        startup_timeout_s: float = 300.0,
    ) -> None:
        self._binary = binary
        self._work = work
        self._backend = backend
        self._tts_model_path = tts_model_path
        self._tts_family = tts_family
        self._asr_model_path = asr_model_path
        self._asr_family = asr_family
        self._port = port
        self._startup_timeout_s = startup_timeout_s
        self._proc: subprocess.Popen | None = None
        self._log_fh = None
        self._log_path = work / "audiocpp-server.log"
        self._conn: http.client.HTTPConnection | None = None
        self.health_info: dict[str, object] = {}
        self._declared_options: dict[str, set[str]] = {}
        self._disabled_tts_fields: set[str] = set()
        self._use_multipart_asr = False

    def _pick_free_port(self) -> int:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
            s.bind(("127.0.0.1", 0))
            return int(s.getsockname()[1])

    def _tail_log(self, lines: int = 25) -> str:
        try:
            text = self._log_path.read_text(encoding="utf-8", errors="replace").splitlines()
            return "\n".join(text[-lines:])
        except OSError:
            return ""

    def _request_raw(
        self,
        method: str,
        path: str,
        *,
        body: bytes | None = None,
        headers: dict[str, str] | None = None,
        timeout: float = 180.0,
    ) -> tuple[int, bytes, str]:
        assert self._port is not None
        last_err: Exception | None = None
        for attempt in range(2):
            try:
                if self._conn is None:
                    self._conn = http.client.HTTPConnection("127.0.0.1", self._port, timeout=timeout)
                req_headers = {"Connection": "keep-alive"}
                if headers:
                    req_headers.update(headers)
                self._conn.request(method, path, body=body, headers=req_headers)
                resp = self._conn.getresponse()
                data = resp.read()
                ctype = resp.getheader("Content-Type", "")
                return resp.status, data, ctype
            except (http.client.HTTPException, OSError) as exc:
                last_err = exc
                if self._conn is not None:
                    try:
                        self._conn.close()
                    except OSError:
                        pass
                    self._conn = None
                if attempt == 0:
                    continue
        raise RuntimeError(f"audio.cpp server {method} {path} failed: {last_err}")

    def __enter__(self) -> "_AudioCppServer":
        if self._port is None:
            self._port = self._pick_free_port()
        if self._binary is not None:
            models: list[dict[str, object]] = [
                {
                    "id": "tts",
                    "family": self._tts_family,
                    "path": str(self._tts_model_path),
                    "task": "tts",
                    "mode": "offline",
                }
            ]
            if self._asr_model_path is not None and self._asr_family is not None:
                models.append({
                    "id": "asr",
                    "family": self._asr_family,
                    "path": str(self._asr_model_path),
                    "task": "asr",
                    "mode": "offline",
                })
            cfg_path = self._work / "audiocpp-server.json"
            corpus.write_json_atomic(cfg_path, {
                "host": "127.0.0.1",
                "port": self._port,
                "backend": self._backend,
                "lazy_load": False,
                "models": models,
            })
            env = dict(os.environ)
            bin_dir = str(self._binary.parent)
            sub_lib_dir = str((self._binary.parent / "lib").resolve())
            parent_lib_dir = str((self._binary.parent / ".." / "lib").resolve())
            lib_key = "DYLD_LIBRARY_PATH" if sys.platform == "darwin" else "LD_LIBRARY_PATH"
            prev_lib = env.get(lib_key, "")
            lib_parts = [bin_dir, sub_lib_dir, parent_lib_dir]
            if prev_lib:
                lib_parts.append(prev_lib)
            env[lib_key] = ":".join(lib_parts)
            note(
                f"starting audio.cpp server (backend={self._backend}, tts={self._tts_family}"
                + (f", asr={self._asr_family})" if self._asr_family else ", asr=disabled)")
            )
            self._log_fh = self._log_path.open("wb")
            self._proc = subprocess.Popen(
                [str(self._binary), "--config", str(cfg_path)],
                cwd=self._work,
                env=env,
                stdin=subprocess.DEVNULL,
                stdout=self._log_fh,
                stderr=subprocess.STDOUT,
                start_new_session=True,
            )

        deadline = time.monotonic() + self._startup_timeout_s
        while time.monotonic() < deadline:
            if self._proc is not None and self._proc.poll() is not None:
                tail = self._tail_log()
                raise RuntimeError(
                    f"audiocpp_server exited early with status {self._proc.returncode}"
                    + (f":\n{tail}" if tail else "")
                )
            try:
                status, data, _ = self._request_raw("GET", "/health", timeout=5.0)
                if status == 200:
                    try:
                        parsed = json.loads(data.decode("utf-8", errors="replace"))
                        if isinstance(parsed, dict):
                            self.health_info = parsed
                    except json.JSONDecodeError:
                        pass
                    break
            except RuntimeError:
                pass
            time.sleep(0.3)
        else:
            tail = self._tail_log()
            self.__exit__(None, None, None)
            raise RuntimeError(
                f"timed out waiting for audiocpp_server /health after {self._startup_timeout_s:.0f}s"
                + (f":\n{tail}" if tail else "")
            )

        self._inspect_models()
        note(f"audio.cpp server ready on 127.0.0.1:{self._port}")
        return self

    def _inspect_models(self) -> None:
        try:
            status, data, _ = self._request_raw("GET", "/v1/models?include_params=true", timeout=15.0)
            if status != 200:
                return
            doc = json.loads(data.decode("utf-8", errors="replace"))
            rows = doc.get("data", doc.get("models", [])) if isinstance(doc, dict) else []
            if not isinstance(rows, list):
                return
            for row in rows:
                if not isinstance(row, dict):
                    continue
                mid = str(row.get("id") or "")
                if not mid:
                    continue
                opts: set[str] = set()
                _collect_declared_option_names(row, opts)
                self._declared_options[mid] = opts
        except Exception:
            pass

    def _tts_allows(self, opt: str) -> bool:
        if opt in self._disabled_tts_fields:
            return False
        declared = self._declared_options.get("tts")
        if declared:
            return opt in declared
        return True

    def synthesize(
        self,
        text: str,
        *,
        instruct: str,
        lang_code: str,
        speed: float,
        steps: int,
        seed: int,
    ) -> tuple[array.array, int]:
        for _ in range(4):
            payload: dict[str, object] = {
                "model": "tts",
                "input": text,
                "response_format": "wav",
            }
            if instruct and self._tts_allows("instruct"):
                payload["instruct"] = instruct
            if abs(speed - 1.0) > 1e-3 and self._tts_allows("speed"):
                payload["speed"] = round(float(speed), 3)
            if self._tts_allows("seed"):
                payload["seed"] = str(int(seed))
            options: dict[str, object] = {}
            if lang_code and self._tts_allows("language"):
                options["language"] = lang_code
            if steps > 0 and self._tts_allows("num_inference_steps"):
                options["num_inference_steps"] = int(steps)
            if options:
                payload["options"] = options

            body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            status, data, _ = self._request_raw(
                "POST",
                "/v1/audio/speech",
                body=body,
                headers={"Content-Type": "application/json"},
                timeout=180.0,
            )
            if status == 200:
                return _decode_wav_mono_f32(data)
            err_text = data.decode("utf-8", errors="replace")[:500]
            if status == 400:
                # Self-adapt if this model spec rejects an optional request parameter.
                disabled_any = False
                for opt in ("speed", "num_inference_steps", "language", "seed", "instruct"):
                    if opt in err_text and opt not in self._disabled_tts_fields:
                        self._disabled_tts_fields.add(opt)
                        disabled_any = True
                if disabled_any:
                    continue
            raise RuntimeError(f"audio.cpp /v1/audio/speech returned HTTP {status}: {err_text}")
        raise RuntimeError("audio.cpp /v1/audio/speech failed after option adaptation")

    def transcribe(self, wav_path: Path, *, lang_code: str = "") -> str:
        asr_opts = self._declared_options.get("asr", set())
        if not self._use_multipart_asr:
            payload: dict[str, object] = {
                "model": "asr",
                "audio": str(wav_path.resolve()),
            }
            if lang_code and "language" in asr_opts:
                payload["language"] = lang_code
            body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            status, data, _ = self._request_raw(
                "POST",
                "/v1/audio/transcriptions",
                body=body,
                headers={"Content-Type": "application/json"},
                timeout=120.0,
            )
            if status == 200:
                return self._parse_transcription(data)
            if status in (400, 415):
                self._use_multipart_asr = True
            else:
                raise RuntimeError(
                    f"audio.cpp /v1/audio/transcriptions returned HTTP {status}: "
                    f"{data.decode('utf-8', errors='replace')[:400]}"
                )

        boundary = f"----capsulad-{os.urandom(8).hex()}"
        parts: list[bytes] = [
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nasr\r\n".encode("utf-8"),
        ]
        if lang_code and "language" in asr_opts:
            parts.append(
                f"--{boundary}\r\nContent-Disposition: form-data; name=\"language\"\r\n\r\n{lang_code}\r\n".encode("utf-8")
            )
        wav_bytes = wav_path.read_bytes()
        parts.append(
            f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{wav_path.name}\"\r\n"
            f"Content-Type: audio/wav\r\n\r\n".encode("utf-8")
            + wav_bytes
            + b"\r\n"
        )
        parts.append(f"--{boundary}--\r\n".encode("utf-8"))
        mp_body = b"".join(parts)
        status, data, _ = self._request_raw(
            "POST",
            "/v1/audio/transcriptions",
            body=mp_body,
            headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            timeout=120.0,
        )
        if status != 200:
            raise RuntimeError(
                f"audio.cpp /v1/audio/transcriptions (multipart) returned HTTP {status}: "
                f"{data.decode('utf-8', errors='replace')[:400]}"
            )
        return self._parse_transcription(data)

    @staticmethod
    def _parse_transcription(data: bytes) -> str:
        raw = data.decode("utf-8", errors="replace").strip()
        if not raw:
            return ""
        try:
            parsed = json.loads(raw)
            return _extract_asr_text(parsed)
        except json.JSONDecodeError:
            return raw

    def __exit__(self, _exc_type: object, _exc: object, _tb: object) -> bool:
        if self._conn is not None:
            try:
                self._conn.close()
            except OSError:
                pass
            self._conn = None
        if self._proc is not None:
            try:
                if self._proc.poll() is None:
                    try:
                        os.killpg(self._proc.pid, signal.SIGTERM)
                    except OSError:
                        self._proc.terminate()
                    try:
                        self._proc.wait(timeout=5.0)
                    except subprocess.TimeoutExpired:
                        try:
                            os.killpg(self._proc.pid, signal.SIGKILL)
                        except OSError:
                            self._proc.kill()
                        self._proc.wait(timeout=5.0)
            finally:
                self._proc = None
        if self._log_fh is not None:
            try:
                self._log_fh.close()
            except OSError:
                pass
            self._log_fh = None
        return False


def _inspect_word_native(waketrain_bin: Path, wav_path: Path) -> dict[str, object]:
    """Validate wav_path through waketrain's exact ProcessCaptureS16 + trimWord path."""
    proc = subprocess.run(
        [str(waketrain_bin), "-inspect-word", str(wav_path)],
        capture_output=True,
        text=True,
        stdin=subprocess.DEVNULL,
        timeout=30,
        check=False,
    )
    if proc.returncode != 0:
        return {"ok": False, "error": proc.stderr.strip() or f"exit {proc.returncode}"}
    try:
        return json.loads(proc.stdout.strip())
    except json.JSONDecodeError as exc:
        return {"ok": False, "error": f"invalid inspect output: {exc}"}


def generate(
    args: argparse.Namespace,
    work: Path,
    waketrain_bin: Path | None = None,
    *,
    tts_resolved: tuple[Path, dict[str, object]] | None = None,
    asr_resolved: tuple[Path, dict[str, object], str] | None = None,
) -> dict:
    lang = LANGUAGES[args.language]
    lang_code = args.language
    tts_steps = int(getattr(args, "tts_steps", DEFAULT_TTS_STEPS))
    model_cache = (
        getattr(args, "model_cache", None)
        or (Path(args.dataset_cache).expanduser().resolve().parent / "capsulad-models" if getattr(args, "dataset_cache", None) else work / "model-cache")
    )
    model_cache = Path(model_cache).expanduser().resolve()

    if tts_resolved is None:
        tts_path, tts_identity = _resolve_gguf_model(
            args.tts_model,
            model_cache,
            revision=getattr(args, "tts_revision", None),
            label="TTS",
        )
    else:
        tts_path, tts_identity = tts_resolved
    tts_family = getattr(args, "tts_family", None) or _infer_audiocpp_family(str(tts_path), task="tts")

    asr_path: Path | None = None
    asr_identity: dict[str, object] = {}
    asr_family: str | None = None
    resolved_asr_spec: str | None = None
    if args.no_asr_verify:
        note("ASR verification disabled (--no-asr-verify)")
    else:
        if asr_resolved is None:
            resolved_asr_spec = _resolve_asr_model(args)
            asr_path, asr_identity = _resolve_gguf_model(
                resolved_asr_spec,
                model_cache,
                revision=getattr(args, "tts_revision", None),
                label="ASR",
            )
        else:
            asr_path, asr_identity, resolved_asr_spec = asr_resolved
        asr_family = getattr(args, "asr_family", None) or _infer_audiocpp_family(str(asr_path), task="asr")

    server_bin = _find_audiocpp_server(getattr(args, "audiocpp_server", None))
    rng = random.Random(args.seed)
    # Use strictly disjoint synthesis-only room clips (never work/noise which
    # belongs to waketrain's -ambient train/tune/test splits).
    synth_floor_dir = work / "synth-floor"
    floor_wavs = sorted(synth_floor_dir.glob("*.wav")) if synth_floor_dir.is_dir() else []
    room_clips: list[tuple[str, list[int]]] = [(p.name, _read_pcm16_wav(p)) for p in floor_wavs if p.is_file()]
    if room_clips:
        note(f"using {len(room_clips)} disjoint synthesis-only room floor clip(s)")
    else:
        note("using synthetic pink-noise room floor (no spare noise clips beyond -ambient/CNEG)")

    samples = work / "words"
    samples.mkdir(exist_ok=True)
    raw = work / "generated.wav"
    norm_16k = work / "generated_16k.wav"

    def write_16k(pcm: array.array, rate: int, dst: Path, *, lead_samples: int = 5600, tail_samples: int = 7200) -> dict[str, object]:
        _write_pcm16_wav(pcm, rate, raw)
        convert(raw, norm_16k)
        return _mix_room_floor_wav(norm_16k, dst, room_clips, rng, lead_samples=lead_samples, tail_samples=tail_samples)

    with _AudioCppServer(
        binary=server_bin,
        work=work,
        backend=args.device,
        tts_model_path=tts_path,
        tts_family=tts_family,
        asr_model_path=asr_path,
        asr_family=asr_family,
    ) as server:
        asr_transcribe = (
            (lambda wav_path: server.transcribe(wav_path, lang_code=lang_code))
            if asr_path is not None
            else None
        )

        # 1. Synthesize positive takes (oversample up to 3.2x so ASR/trim/duration
        #    outlier rejections are replaced cleanly and --takes is honored strictly).
        multi_word = len(args.word.split()) >= 2
        max_attempts = max(args.takes + 24, math.ceil(args.takes * (3.2 if asr_transcribe else 1.8)))
        pos_prompts = voice_plan(max_attempts, args.seed, lang_code)
        pos_receipts = []
        asr_checked = 0
        asr_rejected = 0
        native_trim_rejected = 0
        py_trim_rejected = 0
        duration_outlier_rejected = 0
        dur_bounds: tuple[int, int] | None = None
        asr_rejected_samples: list[str] = []
        attempt_idx = 0
        next_pos_id = 0
        log_every = max(1, int(args.batch_size))

        while len(pos_receipts) < args.takes and attempt_idx < len(pos_prompts):
            prompt = pos_prompts[attempt_idx]
            spoken_text = PUNCTUATION_VARIANTS[attempt_idx % len(PUNCTUATION_VARIANTS)].format(word=args.word)
            speed = VOICE_SPEEDS[attempt_idx % len(VOICE_SPEEDS)]
            clip_seed = (args.seed * 1000003 + attempt_idx + 1) & 0x7FFFFFFF
            attempt_idx += 1

            pcm, rate = server.synthesize(
                spoken_text,
                instruct=prompt,
                lang_code=lang_code,
                speed=speed,
                steps=tts_steps,
                seed=clip_seed,
            )
            trimmed = _trim_positive_tts_pcm(pcm, rate, multi_word=multi_word)
            if trimmed is None:
                py_trim_rejected += 1
            else:
                path = samples / f"{next_pos_id:04d}_word.wav"
                next_pos_id += 1
                floor_meta = write_16k(trimmed, rate, path)
                native_meta: dict[str, object] = {}
                accepted = True
                if waketrain_bin is not None:
                    native_meta = _inspect_word_native(waketrain_bin, path)
                    if not native_meta.get("ok") or int(native_meta.get("duration_ms", 0)) > 1350:
                        native_trim_rejected += 1
                        path.unlink(missing_ok=True)
                        accepted = False
                dur_ms = int(native_meta.get("duration_ms", 0)) if native_meta else int(round(len(trimmed) * 1000.0 / rate))
                if accepted and dur_bounds is not None and not (dur_bounds[0] <= dur_ms <= dur_bounds[1]):
                    duration_outlier_rejected += 1
                    path.unlink(missing_ok=True)
                    accepted = False
                transcript = ""
                if accepted and asr_transcribe is not None:
                    transcript = asr_transcribe(path)
                    asr_checked += 1
                    if not asr_matches_word(transcript, args.word):
                        asr_rejected += 1
                        if len(asr_rejected_samples) < 8:
                            asr_rejected_samples.append(transcript or "<empty>")
                        path.unlink(missing_ok=True)
                        accepted = False
                        if asr_checked >= 12 and asr_rejected / asr_checked > 0.70:
                            raise RuntimeError(
                                f"ASR rejected {asr_rejected}/{asr_checked} synthesized clips for {args.word!r} "
                                f"(samples: {asr_rejected_samples}); verify --language={args.language} or pass "
                                "--no-asr-verify explicitly for an invented/out-of-vocabulary wakeword"
                            )
                if accepted:
                    pos_receipts.append({
                        "file": path.name,
                        "text": spoken_text,
                        "voice_prompt": prompt,
                        "speed": speed,
                        "asr_transcript": transcript,
                        "asr_verified": asr_transcribe is not None,
                        "measured_duration_ms": dur_ms,
                        **floor_meta,
                        **({f"native_{k}": v for k, v in native_meta.items() if k != "ok"} if native_meta else {}),
                        "wav_sha256": corpus.sha256_file(path),
                    })
                    if dur_bounds is None and args.takes >= 12 and len(pos_receipts) >= 12:
                        dur_bounds = _positive_duration_bounds_ms([int(r["measured_duration_ms"]) for r in pos_receipts])
                        kept: list[dict] = []
                        pruned = 0
                        for rec in pos_receipts:
                            rec_dur = int(rec["measured_duration_ms"])
                            if dur_bounds[0] <= rec_dur <= dur_bounds[1]:
                                kept.append(rec)
                            else:
                                pruned += 1
                                duration_outlier_rejected += 1
                                (samples / str(rec["file"])).unlink(missing_ok=True)
                        pos_receipts = kept
                        note(
                            f"calibrated positive duration band {dur_bounds[0]}..{dur_bounds[1]} ms "
                            f"(pruned {pruned} early outlier(s))"
                        )
            if attempt_idx % log_every == 0 or len(pos_receipts) >= args.takes or attempt_idx >= len(pos_prompts):
                note(
                    f"generated {len(pos_receipts)}/{args.takes} verified positive takes "
                    f"(asr_rej={asr_rejected}, trim_rej={py_trim_rejected + native_trim_rejected}, "
                    f"dur_rej={duration_outlier_rejected})"
                )

        if len(pos_receipts) < args.takes:
            raise RuntimeError(
                f"only generated {len(pos_receipts)}/{args.takes} usable positive takes "
                f"(asr_rej={asr_rejected}, py_trim_rej={py_trim_rejected}, native_trim_rej={native_trim_rejected}, "
                f"dur_rej={duration_outlier_rejected}, asr_samples={asr_rejected_samples}); "
                "try checking --language or passing --no-asr-verify"
            )

        # 2. Same-voice synthetic negatives ("KWS.md main rule": synthesize
        #    confusable words and everyday commands with the EXACT SAME TTS voices
        #    so the classifier cannot shortcut on TTS-vs-human acoustic artifacts).
        synth_false_receipts = []
        synth_speech_receipts = []
        synth_neg_asr_dropped = 0
        confusable_phrases: list[str] = []

        if not args.no_synthetic_negatives:
            extra_conf = parse_confusables_arg(args.confusables)
            confusable_phrases = generate_confusables(args.word, args.language, extra_conf)
            command_phrases = everyday_negatives(args.word, args.language)

            false_dir = work / "false"
            false_dir.mkdir(exist_ok=True)
            speech_dir = work / "speech"
            speech_dir.mkdir(exist_ok=True)

            # Preserve EVERY valid confusable phrase and synthesize distinct voices
            # per phrase (default 4 voices/phrase, replenishing rejected slots).
            voices_per_conf = max(1, int(getattr(args, "confusable_voices", 4)))
            neg_conf_count = len(confusable_phrases) * voices_per_conf
            neg_cmd_count = min(max(48, args.takes), len(command_phrases) * 3)

            def synth_negative_group(
                phrases: list[str],
                repeats_per_phrase: int,
                target_count: int,
                dest_dir: Path,
                prefix: str,
                seed_offset: int,
                *,
                lead_samples: int = 2560,   # 160 ms (warmNegative adds 2.3 s preroll)
                tail_samples: int = 16000,  # 1.0 s postroll so +240..+400 ms windows are always evaluated
                require_all_phrases: bool = False,
            ) -> list[dict]:
                nonlocal synth_neg_asr_dropped
                if not phrases or target_count <= 0:
                    return []
                group_rng = random.Random(args.seed + seed_offset)
                # Track per-phrase voice schedules without replacement so no phrase
                # repeats a voice description (for repeats <= len(VOICES)) even across
                # replenishment retries.
                phrase_voice_pools: dict[str, list[int]] = {}
                phrase_style_cursor: dict[str, int] = {}
                phrase_target: dict[str, int] = {}
                phrase_accepted: dict[str, int] = {}
                phrase_asr_dropped: dict[str, int] = {}
                pending: list[tuple[str, int, str]] = []
                scheduled_total = 0
                for p_idx, phrase in enumerate(phrases):
                    order = list(range(len(VOICES)))
                    group_rng.shuffle(order)
                    phrase_voice_pools[phrase] = order
                    phrase_style_cursor[phrase] = p_idx
                    phrase_accepted[phrase] = 0
                    phrase_asr_dropped[phrase] = 0
                    want = min(repeats_per_phrase, max(0, target_count - scheduled_total))
                    phrase_target[phrase] = want
                    scheduled_total += want
                    for _ in range(want):
                        v_idx = order.pop(0) if order else group_rng.randrange(len(VOICES))
                        st_idx = phrase_style_cursor[phrase]
                        phrase_style_cursor[phrase] += 1
                        prompt = _format_voice_prompt(VOICES[v_idx], lang_code, st_idx)
                        pending.append((phrase, v_idx, prompt))

                group_rng.shuffle(pending)
                replenish_budget = max(24, target_count // 2)
                replenish_used = 0
                replenish_queue: list[tuple[str, int, str]] = []
                receipts_out = []
                attempts = 0

                def enqueue_replacement(phrase: str) -> None:
                    nonlocal replenish_used
                    if replenish_used >= replenish_budget:
                        return
                    pool = phrase_voice_pools[phrase]
                    if not pool:
                        return
                    replenish_used += 1
                    v_idx = pool.pop(0)
                    st_idx = phrase_style_cursor[phrase]
                    phrase_style_cursor[phrase] += 1
                    prompt = _format_voice_prompt(VOICES[v_idx], lang_code, st_idx)
                    replenish_queue.append((phrase, v_idx, prompt))

                while pending and len(receipts_out) < scheduled_total:
                    text, v_idx, prompt = pending.pop(0)
                    b_speed = VOICE_SPEEDS[attempts % len(VOICE_SPEEDS)]
                    clip_seed = ((args.seed + seed_offset) * 1000003 + attempts + 1) & 0x7FFFFFFF
                    attempts += 1
                    pcm, rate = server.synthesize(
                        text,
                        instruct=prompt,
                        lang_code=lang_code,
                        speed=b_speed,
                        steps=tts_steps,
                        seed=clip_seed,
                    )
                    trimmed = _trim_negative_tts_pcm(pcm, rate, max_dur_s=6.0 if prefix == "cmd" else 3.0)
                    if trimmed is None:
                        enqueue_replacement(text)
                    else:
                        slug = corpus.safe_stem(transliterate_word(text))[:24] or "clip"
                        dst = dest_dir / f"synth-{prefix}-{len(receipts_out):04d}-{slug}.wav"
                        floor_meta = write_16k(trimmed, rate, dst, lead_samples=lead_samples, tail_samples=tail_samples)
                        transcript = ""
                        collided = False
                        if asr_transcribe is not None:
                            transcript = asr_transcribe(dst)
                            if asr_negative_collides_with_word(transcript, args.word, text):
                                synth_neg_asr_dropped += 1
                                phrase_asr_dropped[text] = phrase_asr_dropped.get(text, 0) + 1
                                dst.unlink(missing_ok=True)
                                enqueue_replacement(text)
                                collided = True
                        if not collided:
                            phrase_accepted[text] += 1
                            receipts_out.append({
                                "file": dst.name,
                                "text": text,
                                "voice_index": v_idx,
                                "voice_prompt": prompt,
                                "speed": b_speed,
                                "asr_transcript": transcript,
                                **floor_meta,
                                "wav_sha256": corpus.sha256_file(dst),
                            })
                    if not pending and replenish_queue and len(receipts_out) < scheduled_total:
                        group_rng.shuffle(replenish_queue)
                        pending.extend(replenish_queue)
                        replenish_queue.clear()
                    if attempts % log_every == 0 or len(receipts_out) >= scheduled_total or not pending:
                        note(f"synthesized {len(receipts_out)}/{scheduled_total} {prefix} negatives ({attempts} attempts)")

                if require_all_phrases:
                    asr_skipped = [
                        p for p, want in phrase_target.items()
                        if want > 0 and phrase_accepted.get(p, 0) == 0 and phrase_asr_dropped.get(p, 0) > 0
                    ]
                    missing = [
                        p for p, want in phrase_target.items()
                        if want > 0 and phrase_accepted.get(p, 0) == 0 and phrase_asr_dropped.get(p, 0) == 0
                    ]
                    under = [
                        f"{p} ({phrase_accepted.get(p, 0)}/{want})"
                        for p, want in phrase_target.items()
                        if want > 0 and 0 < phrase_accepted.get(p, 0) < want
                    ]
                    if asr_skipped:
                        note(
                            f"warning: dropped {len(asr_skipped)} {prefix} phrase(s) whose TTS clips collided with "
                            f"{args.word!r} under ASR: {', '.join(asr_skipped[:10])}"
                        )
                    if missing or not receipts_out:
                        raise RuntimeError(
                            f"failed to synthesize any usable {prefix} negative clips for {len(missing)} phrase(s): "
                            f"{', '.join(missing[:10])}"
                        )
                    if under:
                        note(f"warning: {len(under)} {prefix} phrase(s) finished below target voices: {', '.join(under[:8])}")
                return receipts_out

            note(
                f"synthesizing {neg_conf_count} same-voice confusable hard negatives "
                f"({len(confusable_phrases)} unique phrases x {voices_per_conf} distinct voices)"
            )
            synth_false_receipts = synth_negative_group(
                confusable_phrases, voices_per_conf, neg_conf_count, false_dir, "conf", 101,
                require_all_phrases=True,
            )
            note(f"synthesizing {neg_cmd_count} same-voice everyday commands/phrases")
            cmd_repeats = max(1, math.ceil(neg_cmd_count / max(1, len(command_phrases))))
            synth_speech_receipts = synth_negative_group(
                command_phrases, cmd_repeats, neg_cmd_count, speech_dir, "cmd", 202,
                lead_samples=4000, tail_samples=16000,
            )
            note(
                f"synthesized {len(synth_false_receipts)} hard negatives and "
                f"{len(synth_speech_receipts)} same-voice commands (asr dropped {synth_neg_asr_dropped})"
            )

        server_health = dict(server.health_info)

    return {
        "engine": "audio.cpp",
        "audiocpp_server": str(server_bin),
        "audiocpp_health": server_health,
        "model": args.tts_model,
        "tts_family": tts_family,
        **tts_identity,
        "device": args.device,
        "language": lang,
        "tts_steps": tts_steps,
        "asr_mode": "disabled" if args.no_asr_verify else "enabled",
        "asr_model": resolved_asr_spec,
        "asr_family": asr_family,
        "asr_identity": asr_identity or None,
        "asr_checked": asr_checked,
        "asr_accepted": len(pos_receipts) if not args.no_asr_verify else 0,
        "asr_unverified": 0 if not args.no_asr_verify else len(pos_receipts),
        "asr_rejected": asr_rejected,
        "asr_rejected_samples": asr_rejected_samples,
        "py_trim_rejected": py_trim_rejected,
        "native_trim_rejected": native_trim_rejected,
        "duration_outlier_rejected": duration_outlier_rejected,
        "positive_duration_bounds_ms": list(dur_bounds) if dur_bounds is not None else None,
        "synthetic_negative_asr_dropped": synth_neg_asr_dropped,
        "confusable_phrases_selected": confusable_phrases,
        "takes": pos_receipts,
        "synthetic_hard_negatives": synth_false_receipts,
        "synthetic_speech_negatives": synth_speech_receipts,
    }


def _allocate_unique_diag_dir(output: Path) -> Path:
    """Create a brand-new failure-diagnostics directory without deleting or following symlinks."""
    output.parent.mkdir(parents=True, exist_ok=True)
    base = output.parent / f"{output.name}-failed"
    try:
        base.mkdir(exist_ok=False)
        return base
    except FileExistsError:
        pass
    for _ in range(16):
        cand = output.parent / f"{output.name}-failed-{time.strftime('%Y%m%d-%H%M%S')}-{os.urandom(3).hex()}"
        try:
            cand.mkdir(exist_ok=False)
            return cand
        except FileExistsError:
            continue
    return Path(tempfile.mkdtemp(prefix=f"{output.name}-failed-", dir=output.parent))


def _save_failure_diagnostics(
    output: Path,
    work: Path,
    waketrain_log: str,
    synthesis: dict,
    reserved: list[dict],
    args: argparse.Namespace,
) -> Path:
    """Persist failing WAVs, waketrain output, and synthesis metadata to a fresh <output>-failed dir."""
    diag_dir = _allocate_unique_diag_dir(output)
    (diag_dir / "waketrain.log").write_text(waketrain_log, encoding="utf-8")
    corpus.write_json_atomic(diag_dir / "synthesis-receipt.json", {
        "word": args.word,
        "language": args.language,
        "model_id": args.model_id,
        "seed": args.seed,
        "candidate_seeds": args.candidate_seeds,
        "synthesis": synthesis,
        "reserved_negatives": reserved,
    })
    # Copy any WAV filenames named in waketrain's failing-take diagnostics so
    # they can be inspected locally without shipping the entire corpus.
    mentioned = sorted(set(re.findall(r"\(([A-Za-z0-9._-]+\.wav)\)", waketrain_log)))
    copied: list[str] = []
    wav_dir = diag_dir / "failing-wavs"
    for name in mentioned[:32]:
        for sub in ("words", "false", "speech", "noise"):
            cand = work / sub / name
            if cand.is_file():
                wav_dir.mkdir(exist_ok=True)
                shutil.copy2(cand, wav_dir / name)
                copied.append(name)
                break
    note(f"saved failure diagnostics to {diag_dir} ({len(copied)} failing WAVs, waketrain.log, synthesis-receipt.json)")
    return diag_dir


def train(args: argparse.Namespace) -> None:
    output = args.output.absolute()
    if output.exists() or output.is_symlink():
        raise ValueError(f"output already exists: {output}; choose a new run directory")
    output.parent.mkdir(parents=True, exist_ok=True)
    with _STATUS_BAR, tempfile.TemporaryDirectory(prefix=".wakeword-", dir=output.parent) as temp:
        work = Path(temp)
        result = work / "result"
        result.mkdir()
        note("building native Capsulad tools")
        command = ["go", "build", "-trimpath"]
        if sys.platform == "darwin":
            command.extend(("-ldflags", "-linkmode=external"))
        run([*command, "-o", f"{work}/", "./cmd/wakeword-negatives", "./cmd/waketrain", "./cmd/wakeprobe"])
        note("downloading GGUF models and preparing negative datasets in parallel")
        model_cache = (
            getattr(args, "model_cache", None)
            or (Path(args.dataset_cache).expanduser().resolve().parent / "capsulad-models" if getattr(args, "dataset_cache", None) else work / "model-cache")
        )
        model_cache = Path(model_cache).expanduser().resolve()
        asr_spec = None if args.no_asr_verify else _resolve_asr_model(args)
        with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
            tts_fut = pool.submit(
                _resolve_gguf_model,
                args.tts_model,
                model_cache,
                revision=getattr(args, "tts_revision", None),
                label="TTS",
            )
            asr_fut = (
                pool.submit(
                    _resolve_gguf_model,
                    asr_spec,
                    model_cache,
                    revision=getattr(args, "tts_revision", None),
                    label="ASR",
                )
                if asr_spec is not None
                else None
            )
            manifest = resolve_negatives_manifest(args, work)
            tts_resolved = tts_fut.result()
            asr_resolved = (*asr_fut.result(), asr_spec) if asr_fut is not None and asr_spec is not None else None
        negatives, reserved = prepare_negatives(args, manifest, work, result, work / "wakeword-negatives")
        synthesis = generate(
            args,
            work,
            waketrain_bin=work / "waketrain",
            tts_resolved=tts_resolved,
            asr_resolved=asr_resolved,
        )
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
        # Tee waketrain output to both stderr and an in-memory log so a gate
        # failure preserves complete evidence before temp cleanup.
        log_lines: list[str] = []
        with subprocess.Popen(
            [str(c) for c in waketrain_cmd],
            cwd=ROOT,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            start_new_session=True,
        ) as proc:
            try:
                assert proc.stdout is not None
                for line in proc.stdout:
                    _STATUS_BAR.observe_line(line)
                    _STATUS_BAR.write_line(line)
                    log_lines.append(line)
                status = proc.wait()
            except KeyboardInterrupt:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
                raise
        if status != 0:
            _save_failure_diagnostics(output, work, "".join(log_lines), synthesis, reserved, args)
            raise subprocess.CalledProcessError(status, waketrain_cmd)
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


class VastBudgetError(VastError):
    """Created Vast.ai instance exceeds the configured --max-price ceiling."""


class _DestroyedAfterInterrupt(KeyboardInterrupt):
    """Instance destruction succeeded while deferring a pending interrupt."""


_DEFER_INTERRUPT_DEPTH = 0
_DEFER_INTERRUPT_PENDING = False
_DEFER_PREV_HANDLERS: dict[int, object] = {}


def _cleanup_signals() -> tuple[int, ...]:
    sigs = [signal.SIGINT, signal.SIGTERM]
    if hasattr(signal, "SIGHUP"):
        sigs.append(signal.SIGHUP)
    return tuple(sigs)


class _defer_interrupts:
    """Re-entrant context manager that defers SIGINT/SIGTERM/SIGHUP during bounded Vast.ai cleanup."""

    def __enter__(self) -> "_defer_interrupts":
        global _DEFER_INTERRUPT_DEPTH, _DEFER_INTERRUPT_PENDING
        if _DEFER_INTERRUPT_DEPTH == 0:
            _DEFER_INTERRUPT_PENDING = False
            _DEFER_PREV_HANDLERS.clear()
            try:
                def _defer_handler(_signum: int, _frame: object) -> None:
                    global _DEFER_INTERRUPT_PENDING
                    if not _DEFER_INTERRUPT_PENDING:
                        _DEFER_INTERRUPT_PENDING = True
                        note("received interrupt during Vast.ai cleanup; finishing bounded cleanup first")

                for sig in _cleanup_signals():
                    _DEFER_PREV_HANDLERS[sig] = signal.getsignal(sig)
                    signal.signal(sig, _defer_handler)
            except ValueError:
                _DEFER_PREV_HANDLERS.clear()
        _DEFER_INTERRUPT_DEPTH += 1
        return self

    def __exit__(self, exc_type: object, exc: object, tb: object) -> bool:
        global _DEFER_INTERRUPT_DEPTH, _DEFER_INTERRUPT_PENDING
        _DEFER_INTERRUPT_DEPTH = max(0, _DEFER_INTERRUPT_DEPTH - 1)
        if _DEFER_INTERRUPT_DEPTH == 0:
            try:
                for sig, prev in list(_DEFER_PREV_HANDLERS.items()):
                    if prev is not None:
                        signal.signal(sig, prev)
            except ValueError:
                pass
            _DEFER_PREV_HANDLERS.clear()
            pending = _DEFER_INTERRUPT_PENDING
            _DEFER_INTERRUPT_PENDING = False
            if pending and not (isinstance(exc_type, type) and issubclass(exc_type, KeyboardInterrupt)):
                if exc is not None:
                    note(f"failed before deferred interrupt: {exc}")
                    raise KeyboardInterrupt() from exc
                raise KeyboardInterrupt()
        return False


class VastHTTPError(VastError):
    """HTTP error returned by the Vast.ai REST API with a known status code."""

    def __init__(self, status_code: int, message: str) -> None:
        super().__init__(message)
        self.status_code = status_code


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


def _parse_positive_int_id(value: object) -> int | None:
    """Return a positive integer ID without coercing floats or booleans."""
    if type(value) is int:
        return value if value > 0 else None
    if isinstance(value, str):
        stripped = value.strip()
        if stripped.isascii() and stripped.isdigit():
            parsed = int(stripped)
            return parsed if parsed > 0 else None
    return None


def _parse_offer_price(value: object) -> float | None:
    """Return a finite positive USD/hr price without accepting booleans or non-numeric values."""
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    price = float(value)
    if not math.isfinite(price) or price <= 0.0:
        return None
    return price


VAST_OFFER_POOL_SIZE = 10
MAX_VAST_BOOTSTRAP_ATTEMPTS = 4
MAX_VAST_CREATE_REJECTIONS = 12
VAST_SSH_WAIT_TIMEOUT_S = 240.0


def _select_valid_offers(offers: list[object], *, max_price: float) -> list[tuple[int, float, dict]]:
    """Filter Vast.ai offers to valid positive integer IDs and finite positive prices <= max_price."""
    valid: list[tuple[int, float, dict]] = []
    for offer in offers:
        if not isinstance(offer, dict):
            note(f"skipping malformed Vast.ai offer: {offer!r}")
            continue
        offer_id = _parse_positive_int_id(offer.get("id"))
        if offer_id is None:
            note(f"skipping Vast.ai offer with invalid id: {offer!r}")
            continue
        dph = _parse_offer_price(offer.get("dph_total"))
        if dph is None:
            note(f"skipping Vast.ai offer {offer_id} with invalid price: {offer.get('dph_total')!r}")
            continue
        if dph > max_price:
            note(f"skipping Vast.ai offer {offer_id} (${dph:.3f}/hr exceeds --max-price ${max_price:.2f}/hr)")
            continue
        valid.append((offer_id, dph, offer))
    valid.sort(key=lambda item: (item[1], item[0]))
    return valid


def _offer_host_key(offer: dict, offer_id: int) -> str:
    """Identify the underlying physical host so retries avoid the same broken machine."""
    for field in ("machine_id", "host_id"):
        val = offer.get(field)
        if type(val) is int and val > 0:
            return f"{field}:{val}"
        if isinstance(val, str) and val.strip():
            return f"{field}:{val.strip()}"
    return f"offer:{offer_id}"


def _offer_compute_score(offer: dict) -> tuple[float, float, float]:
    """Rank eligible (already <= max_price) offers by combined GPU + CPU compute."""
    dlperf = _parse_offer_price(offer.get("dlperf")) or 0.0
    flops = _parse_offer_price(offer.get("total_flops")) or 0.0
    gpu_score = dlperf if dlperf > 0 else flops
    cores = min(16.0, _parse_offer_price(offer.get("cpu_cores_effective")) or 0.0)
    inet = min(2000.0, _parse_offer_price(offer.get("inet_down")) or 0.0)
    combined = gpu_score * (1.0 + 0.04 * cores) if gpu_score > 0 else cores
    return (combined, cores, inet)


def _offer_is_deprioritized_region(offer: dict) -> bool:
    """Deprioritize regions behind heavy international throttling (e.g. CN for GitHub/HF/Google)."""
    geo = str(offer.get("geolocation") or "").strip().lower()
    if not geo:
        return False
    return geo in ("cn", "china") or geo.endswith(", cn") or geo.endswith(" cn") or "china" in geo


def _choose_offer_candidates(
    valid_offers: list[tuple[int, float, dict]],
    *,
    pool_size: int = VAST_OFFER_POOL_SIZE,
    rng: random.Random | None = None,
) -> list[tuple[int, float, dict]]:
    """Try the highest-compute distinct host first, then randomize fallbacks.

    Deduplicates offers by physical machine/host (keeping the highest-compute
    offer per host), deprioritizes regions with throttled access to GitHub,
    Hugging Face and Google datasets when unrestricted hosts exist, tries the
    #1 compute-ranked host first, and shuffles remaining strong distinct hosts.
    """
    if len(valid_offers) <= 1:
        return list(valid_offers)
    picker = rng if rng is not None else random.SystemRandom()
    ranked = sorted(
        valid_offers,
        key=lambda item: (
            1 if _offer_is_deprioritized_region(item[2]) else 0,
            -_offer_compute_score(item[2])[0],
            -_offer_compute_score(item[2])[1],
            -_offer_compute_score(item[2])[2],
            item[1],
            item[0],
        ),
    )
    primary: list[tuple[int, float, dict]] = []
    secondary: list[tuple[int, float, dict]] = []
    seen_hosts: set[str] = set()
    for item in ranked:
        offer_id, _dph, offer = item
        host_key = _offer_host_key(offer, offer_id)
        if host_key in seen_hosts:
            secondary.append(item)
        else:
            seen_hosts.add(host_key)
            primary.append(item)
    preferred = [it for it in primary if not _offer_is_deprioritized_region(it[2])]
    deferred = [it for it in primary if _offer_is_deprioritized_region(it[2])]
    if preferred:
        best = preferred[:1]
        cap = max(1, min(pool_size, len(preferred)))
        fallback_pool = preferred[1:cap]
        rest = preferred[cap:]
        picker.shuffle(fallback_pool)
        picker.shuffle(rest)
        picker.shuffle(deferred)
        return best + fallback_pool + rest + deferred + secondary
    best = primary[:1]
    cap = max(1, min(pool_size, len(primary)))
    fallback_pool = primary[1:cap]
    rest = primary[cap:]
    picker.shuffle(fallback_pool)
    picker.shuffle(rest)
    return best + fallback_pool + rest + secondary


MAX_VAST_RESPONSE_BYTES = 4 * 1024 * 1024
MAX_VAST_ERROR_BYTES = 64 * 1024


def _accepts_kwarg(fn: object, name: str) -> bool:
    try:
        sig = inspect.signature(fn)
    except (TypeError, ValueError):
        return False
    return name in sig.parameters or any(
        p.kind == inspect.Parameter.VAR_KEYWORD for p in sig.parameters.values()
    )


def _read_http_body_bounded(resp: object, *, deadline: float, max_bytes: int) -> bytes:
    """Read an HTTP response body with strict wall-clock deadline and byte ceiling."""
    if resp is None:
        return b""
    chunks: list[bytes] = []
    total = 0
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("HTTP response exceeded total deadline")
        fp = getattr(resp, "fp", None)
        raw = getattr(fp, "raw", None) if fp is not None else None
        sock = getattr(raw, "_sock", None) if raw is not None else None
        if sock is not None:
            try:
                sock.settimeout(max(0.005, remaining))
            except OSError:
                pass
        want = min(8192, max_bytes + 1 - total)
        read_fn = getattr(resp, "read1", None) or getattr(resp, "read")
        chunk = read_fn(want)
        if not chunk:
            break
        chunks.append(chunk)
        total += len(chunk)
        if total > max_bytes:
            raise VastError(f"HTTP response exceeded {max_bytes} bytes")
    return b"".join(chunks)


class VastClient:
    """Minimal stdlib-only Vast.ai REST v0 client (no extra pip dependencies)."""

    def __init__(
        self,
        api_key: str,
        *,
        base_url: str | None = None,
        timeout: float = 30.0,
        ssl_context: ssl.SSLContext | None = None,
    ) -> None:
        self._api_key = api_key
        self._base = (base_url or os.environ.get("VAST_API_BASE") or DEFAULT_VAST_API_BASE).rstrip("/")
        self._timeout = float(timeout)
        self._ssl_context = ssl_context

    def _request(
        self,
        method: str,
        path: str,
        body: dict | None = None,
        *,
        expected_status: int | None = None,
        deadline: float | None = None,
    ) -> dict:
        url = f"{self._base}/{path.lstrip('/')}"
        data = json.dumps(body).encode("utf-8") if body is not None else None
        headers = {
            "Authorization": f"Bearer {self._api_key}",
            "Accept": "application/json",
            "User-Agent": "capsulad-wakeword-trainer/1",
        }
        if data is not None:
            headers["Content-Type"] = "application/json"
        now = time.monotonic()
        req_deadline = now + self._timeout
        if deadline is not None:
            req_deadline = min(req_deadline, deadline)
        remaining = req_deadline - now
        if remaining <= 0:
            raise VastError(f"Vast.ai {method} {path}: request deadline exceeded")
        req = urllib.request.Request(url, data=data, headers=headers, method=method)

        # Independent wall-clock watchdog that shuts down the live socket right at
        # req_deadline so trickling headers, chunked framing, TLS, or body bytes
        # cannot extend an HTTP operation beyond its total budget.
        sock_lock = threading.Lock()
        timed_out = threading.Event()
        active_socks: list[socket.socket] = []

        def _register_sock(sock: socket.socket) -> None:
            with sock_lock:
                if timed_out.is_set():
                    try:
                        sock.shutdown(socket.SHUT_RDWR)
                    except OSError:
                        pass
                    try:
                        sock.close()
                    except OSError:
                        pass
                    raise TimeoutError("HTTP request exceeded total deadline")
                active_socks.append(sock)

        def _abort_socks() -> None:
            with sock_lock:
                timed_out.set()
                socks = list(active_socks)
            for s in socks:
                try:
                    s.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass
                try:
                    s.close()
                except OSError:
                    pass

        def _tracked_create_connection(
            address: tuple[str, int],
            timeout: float | None = socket._GLOBAL_DEFAULT_TIMEOUT,
            source_address: tuple[str, int] | None = None,
        ) -> socket.socket:
            host, port = address
            rem = req_deadline - time.monotonic()
            if rem <= 0 or timed_out.is_set():
                raise TimeoutError("HTTP request exceeded total deadline")
            resolved: list[tuple] = []
            dns_err: list[BaseException] = []
            dns_done = threading.Event()

            def _resolve() -> None:
                try:
                    resolved.extend(socket.getaddrinfo(host, port, 0, socket.SOCK_STREAM))
                except BaseException as exc:
                    dns_err.append(exc)
                finally:
                    dns_done.set()

            resolver = threading.Thread(target=_resolve, daemon=True)
            resolver.start()
            if not dns_done.wait(max(0.0, rem)) or timed_out.is_set():
                raise TimeoutError("DNS resolution exceeded total deadline")
            if dns_err:
                raise dns_err[0]
            if not resolved:
                raise OSError(f"getaddrinfo returned empty list for {host}:{port}")

            last_exc: OSError | None = None
            for af, socktype, proto, _canonname, sa in resolved:
                rem = req_deadline - time.monotonic()
                if rem <= 0 or timed_out.is_set():
                    raise TimeoutError("TCP connect exceeded total deadline")
                eff_timeout = (
                    rem
                    if timeout is socket._GLOBAL_DEFAULT_TIMEOUT or timeout is None
                    else min(float(timeout), rem)
                )
                sock: socket.socket | None = None
                try:
                    sock = socket.socket(af, socktype, proto)
                    _register_sock(sock)
                    sock.settimeout(max(0.005, eff_timeout))
                    if source_address:
                        sock.bind(source_address)
                    sock.connect(sa)
                    return sock
                except OSError as exc:
                    last_exc = exc
                    if sock is not None:
                        try:
                            sock.close()
                        except OSError:
                            pass
            if last_exc is not None:
                raise last_exc
            raise OSError(f"could not connect to {host}:{port}")

        class _TrackedHTTPConnection(http.client.HTTPConnection):
            def __init__(self, *a: object, **kw: object) -> None:
                super().__init__(*a, **kw)
                self._create_connection = _tracked_create_connection

        class _TrackedHTTPSConnection(http.client.HTTPSConnection):
            def __init__(self, *a: object, **kw: object) -> None:
                super().__init__(*a, **kw)
                self._create_connection = _tracked_create_connection

            def connect(self) -> None:
                raw_sock = _tracked_create_connection(
                    (self.host, self.port), self.timeout, self.source_address
                )
                self.sock = raw_sock
                try:
                    if self._tunnel_host:
                        self._tunnel()
                        server_hostname = self._tunnel_host
                    else:
                        server_hostname = self.host
                    rem = req_deadline - time.monotonic()
                    if rem <= 0 or timed_out.is_set():
                        raise TimeoutError("TLS handshake exceeded total deadline")
                    # wrap_socket detaches raw_sock into ssl_sock; register ssl_sock
                    # BEFORE do_handshake() so the watchdog always owns the live FD.
                    ssl_sock = self._context.wrap_socket(
                        raw_sock,
                        server_hostname=server_hostname,
                        do_handshake_on_connect=False,
                    )
                except BaseException:
                    try:
                        raw_sock.close()
                    except OSError:
                        pass
                    self.sock = None
                    raise
                self.sock = ssl_sock
                try:
                    _register_sock(ssl_sock)
                    rem = req_deadline - time.monotonic()
                    if rem <= 0 or timed_out.is_set():
                        raise TimeoutError("TLS handshake exceeded total deadline")
                    ssl_sock.settimeout(max(0.005, rem))
                    ssl_sock.do_handshake()
                except BaseException:
                    try:
                        ssl_sock.close()
                    except OSError:
                        pass
                    self.sock = None
                    raise

        class _TrackedHTTPHandler(urllib.request.HTTPHandler):
            def http_open(self, r: urllib.request.Request):
                return self.do_open(_TrackedHTTPConnection, r)

        class _TrackedHTTPSHandler(urllib.request.HTTPSHandler):
            def https_open(self, r: urllib.request.Request):
                return self.do_open(_TrackedHTTPSConnection, r, context=self._context)

        opener = urllib.request.build_opener(
            _TrackedHTTPHandler(),
            _TrackedHTTPSHandler(context=self._ssl_context),
        )
        timer = threading.Timer(max(0.0, req_deadline - time.monotonic()), _abort_socks)
        timer.daemon = True
        timer.start()
        try:
            with opener.open(req, timeout=remaining) as resp:
                status = getattr(resp, "status", None)
                raw = _read_http_body_bounded(
                    resp,
                    deadline=req_deadline,
                    max_bytes=MAX_VAST_RESPONSE_BYTES,
                ).decode("utf-8", errors="replace").strip()
                if timed_out.is_set():
                    raise TimeoutError("HTTP request exceeded total deadline")
                if expected_status is not None and status != expected_status:
                    raise VastHTTPError(
                        int(status) if isinstance(status, int) else 0,
                        f"Vast.ai {method} {path}: HTTP {status} (expected {expected_status}): {raw[:300]}",
                    )
                if not raw:
                    return {}
                try:
                    parsed = json.loads(raw)
                except json.JSONDecodeError as exc:
                    raise VastError(f"Vast.ai {method} {path}: invalid JSON response: {exc}") from exc
                if not isinstance(parsed, dict):
                    raise VastError(
                        f"Vast.ai {method} {path}: expected JSON object response, got {type(parsed).__name__}"
                    )
                if parsed.get("success") is False:
                    raise VastError(f"Vast.ai {method} {path}: API reported failure: {parsed}")
                return parsed
        except urllib.error.HTTPError as exc:
            try:
                err_deadline = min(req_deadline, time.monotonic() + 5.0)
                detail = _read_http_body_bounded(
                    getattr(exc, "fp", None) or exc,
                    deadline=err_deadline,
                    max_bytes=MAX_VAST_ERROR_BYTES,
                ).decode("utf-8", errors="replace").strip()
            except (VastError, http.client.HTTPException, TimeoutError, OSError) as read_exc:
                detail = f"<unreadable error body: {read_exc}>"
            raise VastHTTPError(exc.code, f"Vast.ai {method} {path}: HTTP {exc.code}: {detail[:300]}") from exc
        except (urllib.error.URLError, http.client.HTTPException, TimeoutError, OSError) as exc:
            if timed_out.is_set():
                raise VastError(f"Vast.ai {method} {path}: request exceeded total deadline") from exc
            raise VastError(f"Vast.ai {method} {path}: network/protocol error: {exc}") from exc
        finally:
            timer.cancel()

    def search_offers(
        self,
        *,
        min_vram_gb: float,
        disk_gb: int,
        max_price: float,
        gpu_name: str | None = None,
        min_cuda: float = 12.8,
        deadline: float | None = None,
    ) -> list[dict]:
        query: dict = {
            "verified": {"eq": True},
            "rentable": {"eq": True},
            "rented": {"eq": False},
            "type": "on-demand",
            "num_gpus": {"eq": 1},
            "gpu_ram": {"gte": int(min_vram_gb * 1024)},
            "cpu_ram": {"gte": 16384},
            "cpu_cores_effective": {"gte": 4},
            "disk_space": {"gte": int(disk_gb)},
            "allocated_storage": float(disk_gb),
            "cuda_max_good": {"gte": float(min_cuda)},
            "reliability2": {"gte": 0.95},
            "inet_down": {"gte": 150},
            "dph_total": {"lte": float(max_price)},
            "order": [["dlperf", "desc"]],
            "limit": 40,
        }
        if gpu_name:
            query["gpu_name"] = {"eq": gpu_name}
        else:
            # Target Turing through Hopper (sm_75..sm_90): excludes ancient
            # Pascal GPUs (sm_61, e.g. Tesla P40) and architectures untested
            # with prebuilt CUDA 12 binaries.
            query["compute_cap"] = {"gte": 750, "lte": 900}
        resp = (
            self._request("POST", "/bundles/", query, deadline=deadline)
            if deadline is not None and _accepts_kwarg(self._request, "deadline")
            else self._request("POST", "/bundles/", query)
        )
        raw = resp.get("offers", [])
        return list(raw) if isinstance(raw, list) else []

    def list_instances(self, *, deadline: float | None = None) -> list[dict]:
        resp = (
            self._request("GET", "/instances/", expected_status=200, deadline=deadline)
            if deadline is not None and _accepts_kwarg(self._request, "deadline")
            else self._request("GET", "/instances/", expected_status=200)
        )
        inst = resp.get("instances")
        if not isinstance(inst, list):
            raise VastError(f"Vast.ai GET /instances/ returned invalid instances payload: {type(inst).__name__}")
        return inst

    def create_instance(
        self,
        offer_id: int,
        *,
        image: str,
        disk_gb: int,
        label: str,
        deadline: float | None = None,
    ) -> int:
        payload = {
            "client_id": "me",
            "image": image,
            "disk": int(disk_gb),
            "runtype": "ssh",
            "label": label,
            "target_state": "running",
        }
        resp = (
            self._request("PUT", f"/asks/{offer_id}/", payload, deadline=deadline)
            if deadline is not None and _accepts_kwarg(self._request, "deadline")
            else self._request("PUT", f"/asks/{offer_id}/", payload)
        )
        contract = resp.get("new_contract")
        contract_id = _parse_positive_int_id(contract)
        if contract_id is None:
            raise VastError(f"Vast.ai returned invalid new_contract {contract!r} for offer {offer_id}: {resp}")
        return contract_id

    def attach_ssh_key(self, instance_id: int, public_key: str, *, deadline: float | None = None) -> None:
        payload = {"ssh_key": public_key.strip()}
        if deadline is not None and _accepts_kwarg(self._request, "deadline"):
            self._request("POST", f"/instances/{instance_id}/ssh/", payload, deadline=deadline)
        else:
            self._request("POST", f"/instances/{instance_id}/ssh/", payload)

    def get_instance(self, instance_id: int, *, deadline: float | None = None) -> dict:
        resp = (
            self._request("GET", f"/instances/{instance_id}/", deadline=deadline)
            if deadline is not None and _accepts_kwarg(self._request, "deadline")
            else self._request("GET", f"/instances/{instance_id}/")
        )
        inst = resp.get("instances", resp)
        if isinstance(inst, list):
            for row in inst:
                if isinstance(row, dict) and _parse_positive_int_id(row.get("id")) == instance_id:
                    return row
            raise VastError(f"Vast.ai GET /instances/{instance_id}/ returned no matching instance")
        if isinstance(inst, dict):
            if _parse_positive_int_id(inst.get("id")) == instance_id:
                return inst
            raise VastError(
                f"Vast.ai GET /instances/{instance_id}/ returned mismatched instance id {inst.get('id')!r}"
            )
        raise VastError(f"Vast.ai GET /instances/{instance_id}/ returned invalid payload {type(inst).__name__}")

    def destroy_instance(
        self,
        instance_id: int,
        *,
        retry_delay_s: float = 2.0,
        deadline: float | None = None,
    ) -> None:
        last_err: BaseException | None = None
        interrupted = False
        destroyed = False
        destroy_deadline = (
            deadline
            if deadline is not None
            else time.monotonic() + min(45.0, max(self._timeout * 3.0 + retry_delay_s * 3.0, self._timeout))
        )
        use_req_deadline = _accepts_kwarg(self._request, "deadline")
        use_list_deadline = _accepts_kwarg(self.list_instances, "deadline")
        with _defer_interrupts():
            delete_attempts = 0
            total_loops = 0
            while delete_attempts < 3 and total_loops < 6:
                total_loops += 1
                if destroy_deadline - time.monotonic() <= 0:
                    if last_err is None:
                        last_err = VastError(f"Vast.ai DELETE /instances/{instance_id}/ exceeded cleanup deadline")
                    break
                appeared = False
                try:
                    if use_req_deadline:
                        resp = self._request(
                            "DELETE",
                            f"/instances/{instance_id}/",
                            expected_status=200,
                            deadline=destroy_deadline,
                        )
                    else:
                        resp = self._request("DELETE", f"/instances/{instance_id}/", expected_status=200)
                    if resp.get("success") is True:
                        destroyed = True
                        break
                    raise VastError(
                        f"Vast.ai DELETE /instances/{instance_id}/ did not confirm destruction: {resp}"
                    )
                except VastHTTPError as exc:
                    if exc.status_code == 404 and destroy_deadline - time.monotonic() > 0:
                        # A freshly created instance can briefly return HTTP 404 and be omitted
                        # from early listings before becoming visible. Reconcile across a bounded
                        # visibility window (reserving time for a subsequent DELETE if it appears)
                        # and require sustained absence before reporting destruction.
                        now_404 = time.monotonic()
                        rem_total = destroy_deadline - now_404
                        window = min(RECONCILE_WINDOW_S, max(0.0, rem_total * 0.5))
                        absence_deadline = now_404 + window
                        interval = RECONCILE_POLL_INTERVAL_S
                        max_polls = max(2, int(window / max(interval, 0.01)) + 3)
                        absent_polls = 0
                        poll_idx = 0
                        while poll_idx < max_polls and destroy_deadline - time.monotonic() > 0:
                            if poll_idx > 0:
                                rem_abs = absence_deadline - time.monotonic()
                                sleep_abs = min(interval, max(0.0, rem_abs))
                                if sleep_abs > 0:
                                    try:
                                        time.sleep(sleep_abs)
                                    except KeyboardInterrupt:
                                        interrupted = True
                                if destroy_deadline - time.monotonic() <= 0:
                                    break
                            poll_idx += 1
                            # Record when this GET starts so a stale snapshot captured before
                            # absence_deadline cannot confirm sustained absence just because the
                            # HTTP response arrived late. Give the GET enough room to complete
                            # under ordinary latency while strictly respecting destroy_deadline.
                            poll_started_at = time.monotonic()
                            poll_req_deadline = min(
                                destroy_deadline,
                                poll_started_at + min(10.0, self._timeout),
                            )
                            try:
                                rows = (
                                    self.list_instances(deadline=poll_req_deadline)
                                    if use_list_deadline
                                    else self.list_instances()
                                )
                            except VastError:
                                absent_polls = 0
                                break
                            except KeyboardInterrupt:
                                interrupted = True
                                absent_polls = 0
                                continue
                            active_ids: set[int] = set()
                            all_valid = True
                            for row in rows:
                                parsed = _parse_positive_int_id(row.get("id")) if isinstance(row, dict) else None
                                if parsed is None:
                                    all_valid = False
                                    break
                                active_ids.add(parsed)
                            if not all_valid:
                                absent_polls = 0
                                break
                            if instance_id in active_ids:
                                appeared = True
                                absent_polls = 0
                                break
                            absent_polls += 1
                            if absent_polls >= 2 and poll_started_at >= absence_deadline:
                                destroyed = True
                                break
                        if destroyed:
                            break
                    last_err = exc
                except VastError as exc:
                    last_err = exc
                except KeyboardInterrupt as exc:
                    interrupted = True
                    if last_err is None:
                        last_err = exc
                if appeared:
                    # Instance became visible during 404 verification; retry DELETE immediately.
                    continue
                delete_attempts += 1
                if delete_attempts < 3 and retry_delay_s > 0:
                    sleep_for = min(retry_delay_s * delete_attempts, max(0.0, destroy_deadline - time.monotonic()))
                    if sleep_for <= 0:
                        break
                    try:
                        time.sleep(sleep_for)
                    except KeyboardInterrupt as exc:
                        interrupted = True
                        if last_err is None:
                            last_err = exc
            if destroyed:
                if interrupted:
                    raise _DestroyedAfterInterrupt()
                return
            if interrupted:
                raise KeyboardInterrupt() from last_err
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


def _ssh_base_cmd(key_path: Path, host: str, port: int, *, known_hosts: Path | None = None) -> list[str]:
    kh_args = (
        ["-o", "StrictHostKeyChecking=accept-new", "-o", f"UserKnownHostsFile={known_hosts}"]
        if known_hosts is not None
        else ["-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null"]
    )
    return [
        "ssh",
        "-T",
        "-i", str(key_path),
        "-o", "IdentitiesOnly=yes",
        "-o", "BatchMode=yes",
        *kh_args,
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
    known_hosts: Path | None = None,
    max_price: float | None = None,
    on_budget_verified=None,
    timeout_s: float = 600.0,
    deadline: float | None = None,
    poll_interval_s: float = 5.0,
) -> tuple[str, int]:
    wait_deadline = time.monotonic() + timeout_s
    if deadline is not None:
        wait_deadline = min(wait_deadline, deadline)
    use_get_deadline = _accepts_kwarg(client.get_instance, "deadline")
    use_attach_deadline = _accepts_kwarg(client.attach_ssh_key, "deadline")
    last_status = ""
    key_reattached = False
    while time.monotonic() < wait_deadline:
        info = (
            client.get_instance(instance_id, deadline=wait_deadline)
            if use_get_deadline
            else client.get_instance(instance_id)
        )
        if max_price is not None:
            actual_dph = _parse_offer_price(info.get("dph_total"))
            if actual_dph is None or actual_dph > max_price:
                raise VastBudgetError(
                    f"Vast.ai instance {instance_id} has unverified or over-budget price "
                    f"{info.get('dph_total')!r} (limit ${max_price:.2f}/hr)"
                )
            if on_budget_verified is not None:
                on_budget_verified(actual_dph)
        status = str(info.get("actual_status") or info.get("intended_status") or "starting")
        if status != last_status:
            note(f"Vast.ai instance {instance_id} status: {status}")
            last_status = status
        host = str(info.get("ssh_host") or "").strip()
        parsed_port = _parse_positive_int_id(info.get("ssh_port"))
        port = parsed_port if parsed_port is not None and parsed_port <= 65535 else 0
        if status != "running":
            # Container restarted or is still loading; re-attach SSH key once running again.
            key_reattached = False
        if status == "running" and host and port > 0:
            if not key_reattached:
                if wait_deadline - time.monotonic() <= 0:
                    break
                try:
                    if use_attach_deadline:
                        client.attach_ssh_key(instance_id, pub_key, deadline=wait_deadline)
                    else:
                        client.attach_ssh_key(instance_id, pub_key)
                except VastError:
                    pass
                key_reattached = True
            rem_probe = wait_deadline - time.monotonic()
            if rem_probe <= 0:
                break
            try:
                probe = subprocess.run(
                    [*_ssh_base_cmd(key_path, host, port, known_hosts=known_hosts), "echo __CAPSULAD_SSH_READY__"],
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.DEVNULL,
                    text=True,
                    timeout=min(20.0, rem_probe),
                )
                if probe.returncode == 0 and "__CAPSULAD_SSH_READY__" in probe.stdout:
                    note(f"SSH connected to root@{host}:{port}")
                    return host, port
            except subprocess.TimeoutExpired:
                pass
        rem_sleep = wait_deadline - time.monotonic()
        if rem_sleep <= 0:
            break
        time.sleep(min(poll_interval_s, rem_sleep))
    raise VastError(f"timed out waiting for Vast.ai instance {instance_id} SSH readiness")


def _remote_bootstrap_script(remote_src: str) -> str:
    go_cache = f"/workspace/.tools/go{DEFAULT_GO_VERSION}"
    return f"""set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
export PATH="{go_cache}/bin:/usr/local/go/bin:$PATH"

avail_kb="$(df -Pk /workspace | awk 'NR==2 {{print $4}}')"
if [ "${{avail_kb:-0}}" -lt 10485760 ]; then
  echo "insufficient free disk space on /workspace (need >= 10 GiB, have ${{avail_kb:-0}} KiB)" >&2
  exit 1
fi

install_apt() {{
  local pkgs=()
  command -v ffmpeg >/dev/null 2>&1 || pkgs+=(ffmpeg)
  command -v ffprobe >/dev/null 2>&1 || pkgs+=(ffmpeg)
  command -v curl >/dev/null 2>&1 || pkgs+=(curl ca-certificates)
  command -v python3 >/dev/null 2>&1 || pkgs+=(python3)
  if [ "${{#pkgs[@]}}" -gt 0 ]; then
    echo "bootstrap: installing apt packages (${{pkgs[*]}})"
    apt-get -o Acquire::http::Timeout=20 -o Acquire::https::Timeout=20 update -qq </dev/null
    apt-get -o Acquire::http::Timeout=20 -o Acquire::https::Timeout=20 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold install -y -qq --no-install-recommends "${{pkgs[@]}}" </dev/null
  fi
  echo "bootstrap: apt packages ready"
}}

install_go() {{
  if command -v go >/dev/null 2>&1 && go version | grep -qE 'go1\\.(2[2-9]|[3-9][0-9])'; then
    echo "bootstrap: Go ready"
    return 0
  fi
  echo "bootstrap: installing Go {DEFAULT_GO_VERSION}"
  local arch goarch tmp_go
  arch="$(uname -m)"
  case "$arch" in
    x86_64) goarch=amd64 ;;
    aarch64|arm64) goarch=arm64 ;;
    *) echo "unsupported arch: $arch" >&2; return 1 ;;
  esac
  mkdir -p /workspace/.tools
  tmp_go="$(mktemp -d /workspace/.tools/.go-install-XXXXXX)"
  if ! curl -fsSL --connect-timeout 15 --max-time 180 "https://dl.google.com/go/go{DEFAULT_GO_VERSION}.linux-${{goarch}}.tar.gz" </dev/null | tar -C "$tmp_go" -xzf -; then
    rm -rf "$tmp_go"
    return 1
  fi
  "$tmp_go/go/bin/go" version >/dev/null
  if [ ! -x "{go_cache}/bin/go" ]; then
    mv "$tmp_go/go" "{go_cache}" || true
  fi
  rm -rf "$tmp_go"
  echo "bootstrap: Go ready"
}}

find_audiocpp_server() {{
  if command -v audiocpp_server >/dev/null 2>&1; then
    command -v audiocpp_server
    return 0
  fi
  local cand
  for cand in /workspace/.tools/audio.cpp/audiocpp_server /workspace/.tools/audio.cpp/bin/audiocpp_server /app/audiocpp_server /app/bin/audiocpp_server /usr/local/bin/audiocpp_server /opt/audio.cpp/bin/audiocpp_server; do
    if [ -x "$cand" ]; then
      echo "$cand"
      return 0
    fi
  done
  find /workspace/.tools/audio.cpp /app /usr/local /opt -maxdepth 4 -name audiocpp_server -type f -executable 2>/dev/null | head -n 1 || true
}}

install_audiocpp() {{
  local existing
  existing="$(find_audiocpp_server)"
  if [ -n "$existing" ] && [ -x "$existing" ]; then
    echo "bootstrap: audio.cpp ready"
    return 0
  fi
  echo "bootstrap: installing audio.cpp CUDA release binaries"
  local arch url tmp_dir
  arch="$(uname -m)"
  url="$(python3 - "$arch" <<'PY'
import json, sys, urllib.request

arch = sys.argv[1]
arch_keys = ("x64", "x86_64", "amd64") if arch == "x86_64" else ("arm64", "aarch64")
req = urllib.request.Request(
    "{DEFAULT_AUDIOCPP_RELEASES_API}",
    headers={{"User-Agent": "capsulad-waketrain/1.0", "Accept": "application/vnd.github+json"}},
)
with urllib.request.urlopen(req, timeout=30) as resp:
    releases = json.loads(resp.read().decode("utf-8", errors="replace"))

cands = []
for rel_idx, rel in enumerate(releases if isinstance(releases, list) else []):
    if not isinstance(rel, dict) or rel.get("draft"):
        continue
    for asset in rel.get("assets") or []:
        if not isinstance(asset, dict):
            continue
        name = str(asset.get("name") or "")
        low = name.lower()
        dl = str(asset.get("browser_download_url") or "")
        if not dl or not low.endswith(".tar.gz"):
            continue
        if "bin" not in low or "cuda12" not in low:
            continue
        if not any(k in low for k in arch_keys):
            continue
        if "ubuntu" not in low and "linux" not in low:
            continue
        is_colab = 1 if "colab" in low else 0
        is_128 = 0 if "cuda12.8" in low else 1
        cands.append((rel_idx, is_colab, is_128, dl))
if not cands:
    sys.exit("no matching Linux CUDA 12 audio.cpp release tarball found")
cands.sort()
print(cands[0][3])
PY
)"
  mkdir -p /workspace/.tools
  tmp_dir="$(mktemp -d /workspace/.tools/.audiocpp-XXXXXX)"
  if ! curl -fsSL --connect-timeout 15 --max-time 240 "$url" </dev/null | tar -C "$tmp_dir" -xzf -; then
    rm -rf "$tmp_dir"
    return 1
  fi
  local extracted_bin
  extracted_bin="$(find "$tmp_dir" -maxdepth 4 -name audiocpp_server -type f 2>/dev/null | head -n 1 || true)"
  if [ -z "$extracted_bin" ]; then
    rm -rf "$tmp_dir"
    echo "downloaded audio.cpp archive missing audiocpp_server" >&2
    return 1
  fi
  chmod +x "$extracted_bin" || true
  rm -rf /workspace/.tools/audio.cpp
  mv "$tmp_dir" /workspace/.tools/audio.cpp
  echo "bootstrap: audio.cpp ready"
}}

# Run apt, Go, and audio.cpp binary setup concurrently whenever curl and python3 are already present.
if command -v curl >/dev/null 2>&1 && command -v python3 >/dev/null 2>&1; then
  install_apt &
  pid_apt=$!
  install_go &
  pid_go=$!
  install_audiocpp &
  pid_acpp=$!
  wait "$pid_apt"
  wait "$pid_go"
  wait "$pid_acpp"
else
  install_apt
  install_go &
  pid_go=$!
  install_audiocpp &
  pid_acpp=$!
  wait "$pid_go"
  wait "$pid_acpp"
fi

cd {shlex.quote(remote_src)}
echo "bootstrap: running audio.cpp & CUDA preflight"
AUDIOCPP_BIN="$(find_audiocpp_server)"
if [ -z "$AUDIOCPP_BIN" ] || [ ! -x "$AUDIOCPP_BIN" ]; then
  echo "audiocpp_server not found after bootstrap" >&2
  exit 1
fi
AUDIOCPP_DIR="$(dirname "$AUDIOCPP_BIN")"
LD_LIBRARY_PATH="$AUDIOCPP_DIR:$AUDIOCPP_DIR/lib:$AUDIOCPP_DIR/../lib:${{LD_LIBRARY_PATH:-}}" "$AUDIOCPP_BIN" --help >/dev/null
GPU_NAME="$(nvidia-smi --query-gpu=name --format=csv,noheader 2>/dev/null | head -n 1 | xargs || true)"
if [ -z "$GPU_NAME" ]; then
  echo "CUDA GPU unavailable on worker (nvidia-smi returned no GPU)" >&2
  exit 1
fi
python3 --version >/dev/null
ffmpeg -version >/dev/null
echo "preflight OK: $GPU_NAME (audio.cpp: $AUDIOCPP_BIN)"
"""


def _build_remote_worker_command(
    args: argparse.Namespace,
    *,
    remote_src: str,
    remote_result: str,
    remote_confusables: str | None = None,
) -> str:
    go_cache = f"/workspace/.tools/go{DEFAULT_GO_VERSION}"
    cmd = [
        "python3",
        "-u",
        "tools/train_synthetic_wakeword.py",
        "--local",
        "--word", args.word,
        "--model-id", args.model_id,
        "--language", args.language,
        "--output", remote_result,
        "--dataset-cache", "/workspace/capsulad-datasets",
        "--model-cache", "/workspace/capsulad-models",
        "--tts-model", args.tts_model,
        "--tts-steps", str(getattr(args, "tts_steps", DEFAULT_TTS_STEPS)),
        "--device", args.device,
        "--takes", str(args.takes),
        "--batch-size", str(args.batch_size),
        "--confusable-voices", str(getattr(args, "confusable_voices", 4)),
        "--seed", str(args.seed),
        "--candidate-seeds", str(args.candidate_seeds),
        "--asr-model", args.asr_model,
    ]
    if getattr(args, "tts_family", None):
        cmd.extend(("--tts-family", args.tts_family))
    if getattr(args, "asr_family", None):
        cmd.extend(("--asr-family", args.asr_family))
    if args.tts_revision:
        cmd.extend(("--tts-revision", args.tts_revision))
    if args.no_asr_verify:
        cmd.append("--no-asr-verify")
    if args.no_synthetic_negatives:
        cmd.append("--no-synthetic-negatives")
    if remote_confusables:
        cmd.extend(("--confusables", f"@{remote_confusables}"))
    return (
        f'export PYTHONUNBUFFERED=1 PATH="{go_cache}/bin:/usr/local/go/bin:$PATH" && cd {shlex.quote(remote_src)} && '
        + " ".join(shlex.quote(c) for c in cmd)
    )


class _BoundedReader:
    """Wrap a binary stream and raise VastError once more than max_bytes are read."""

    def __init__(self, stream: object, max_bytes: int, label: str) -> None:
        self._stream = stream
        self._max_bytes = max_bytes
        self._label = label
        self.total = 0

    def read(self, size: int = -1) -> bytes:
        remaining = self._max_bytes + 1 - self.total
        want = remaining if size is None or size < 0 else min(size, remaining)
        chunk = self._stream.read(want)
        self.total += len(chunk)
        if self.total > self._max_bytes:
            raise VastError(f"{self._label} exceeded {self._max_bytes} decompressed bytes")
        return chunk


class _RetryableDownloadError(VastError):
    """Transient SSH/stream interruption during remote artifact download."""


def _download_remote_dir_once(
    ssh_cmd: list[str],
    remote_dir: str,
    dest_dir: Path,
    *,
    max_bytes: int,
    max_members: int,
    timeout: float,
) -> Path:
    """Single attempt to stream and validate a remote directory tar.gz."""
    dest_dir.parent.mkdir(parents=True, exist_ok=True)
    staging = Path(tempfile.mkdtemp(prefix=".wakeword-dl-", dir=dest_dir.parent))
    archive_path = staging / ".download.tar.gz"
    stderr_path = staging / ".download.stderr"
    try:
        stderr_fh = stderr_path.open("wb") if _STATUS_BAR.active else None
        try:
            with subprocess.Popen(
                [*ssh_cmd, f"tar -C {shlex.quote(remote_dir)} -czf - ."],
                stdout=subprocess.PIPE,
                stderr=stderr_fh,
                stdin=subprocess.DEVNULL,
                start_new_session=True,
            ) as proc:
                assert proc.stdout is not None
                timed_out = threading.Event()

                def _kill_on_timeout() -> None:
                    timed_out.set()
                    try:
                        os.killpg(proc.pid, signal.SIGKILL)
                    except OSError:
                        pass

                watchdog = threading.Timer(max(0.01, float(timeout)), _kill_on_timeout)
                watchdog.daemon = True
                watchdog.start()
                total = 0
                try:
                    with archive_path.open("wb") as out:
                        while True:
                            chunk = proc.stdout.read(1 << 16)
                            if not chunk:
                                break
                            total += len(chunk)
                            if total > max_bytes:
                                raise VastError(f"downloaded archive exceeded {max_bytes} byte limit")
                            out.write(chunk)
                    status = proc.wait(timeout=5.0)
                except BaseException:
                    try:
                        os.killpg(proc.pid, signal.SIGKILL)
                    except OSError:
                        pass
                    proc.wait()
                    raise
                finally:
                    watchdog.cancel()
                if timed_out.is_set():
                    raise subprocess.TimeoutExpired(proc.args, timeout)
        finally:
            if stderr_fh is not None:
                stderr_fh.close()
        if status != 0:
            if stderr_path.is_file():
                err_txt = _sanitize_stream_line(stderr_path.read_bytes()[:4096]) or ""
                if err_txt.strip():
                    note(f"remote download stderr: {err_txt.strip()[:300]}")
            msg = f"failed to download {remote_dir} from worker (exit {status})"
            if status == 255:
                raise _RetryableDownloadError(msg)
            raise VastError(msg)

        extract_root = staging / "files"
        extract_root.mkdir()
        root_resolved = extract_root.resolve()
        count = 0
        unpacked_bytes = 0
        try:
            # Bound the ENTIRE decompressed tar stream (including GNU long-name /
            # PAX extended metadata headers and padding) before tarfile parses it.
            with gzip.open(archive_path, "rb") as gz:
                bounded = _BoundedReader(gz, max_bytes, "downloaded archive")
                with tarfile.open(fileobj=bounded, mode="r|") as tf:
                    for member in tf:
                        count += 1
                        if count > max_members:
                            raise VastError(f"downloaded archive exceeds {max_members} entries")
                        if not (member.isreg() or member.isdir()):
                            raise VastError(f"refusing non-regular entry in downloaded result: {member.name!r}")
                        target = (root_resolved / member.name).resolve()
                        if root_resolved != target and root_resolved not in target.parents:
                            raise VastError(f"unsafe file path in downloaded result: {member.name!r}")
                        if member.isdir():
                            target.mkdir(parents=True, exist_ok=True)
                            continue
                        if member.size < 0:
                            raise VastError(f"invalid member size in downloaded result: {member.name!r}")
                        unpacked_bytes += member.size
                        if unpacked_bytes > max_bytes:
                            raise VastError(f"downloaded archive unpacked size exceeded {max_bytes} bytes")
                        target.parent.mkdir(parents=True, exist_ok=True)
                        src_fh = tf.extractfile(member)
                        if src_fh is None:
                            raise VastError(f"unreadable entry in downloaded result: {member.name!r}")
                        written = 0
                        with src_fh, target.open("wb") as out_fh:
                            while True:
                                chunk = src_fh.read(1 << 16)
                                if not chunk:
                                    break
                                written += len(chunk)
                                if written > member.size:
                                    raise VastError(f"entry {member.name!r} exceeded declared size")
                                out_fh.write(chunk)
        except VastError:
            raise
        except (tarfile.TarError, gzip.BadGzipFile, EOFError, OSError) as exc:
            raise _RetryableDownloadError(f"downloaded archive is corrupt or unreadable: {exc}") from exc
        archive_path.unlink(missing_ok=True)
        return extract_root
    except BaseException:
        shutil.rmtree(staging, ignore_errors=True)
        raise


def _download_remote_dir(
    ssh_cmd: list[str],
    remote_dir: str,
    dest_dir: Path,
    *,
    max_bytes: int = 64 << 20,
    max_members: int = 128,
    timeout: float = 180.0,
    retries: int = 4,
) -> Path:
    """Stream a remote directory tar.gz to disk with watchdog timeout, retries on SSH drop, and validation."""
    total_deadline = time.monotonic() + max(0.01, float(timeout))
    attempts = max(1, int(retries))
    last_exc: Exception | None = None
    for attempt in range(1, attempts + 1):
        rem = total_deadline - time.monotonic()
        if attempt > 1 and rem <= 0.0:
            break
        try:
            return _download_remote_dir_once(
                ssh_cmd,
                remote_dir,
                dest_dir,
                max_bytes=max_bytes,
                max_members=max_members,
                timeout=max(0.01, rem),
            )
        except _RetryableDownloadError as exc:
            last_exc = exc
            rem = total_deadline - time.monotonic()
            if attempt >= attempts or rem <= 2.0:
                raise
            delay = min(3.0 * attempt, max(0.0, rem - 2.0))
            note(f"remote download interrupted ({exc}); retrying ({attempt + 1}/{attempts}) in {delay:.0f}s")
            time.sleep(delay)
    assert last_exc is not None
    raise last_exc


def _is_valid_float32(v: object) -> bool:
    if not isinstance(v, (int, float)) or isinstance(v, bool):
        return False
    f = float(v)
    if not math.isfinite(f):
        return False
    try:
        packed = struct.pack("<f", f)
    except OverflowError:
        return False
    return math.isfinite(struct.unpack("<f", packed)[0])


def _check_float_list(doc: dict, field: str, expected_len: int) -> None:
    vals = doc.get(field)
    if not isinstance(vals, list) or len(vals) != expected_len:
        got = len(vals) if isinstance(vals, list) else type(vals).__name__
        raise VastError(f"downloaded model {field} has {got}, want list of {expected_len}")
    for v in vals:
        if not _is_valid_float32(v):
            raise VastError(f"downloaded model {field} contains value out of float32 range: {v!r}")


def _is_exact_int(v: object) -> bool:
    return type(v) is int


MAX_ARTIFACT_JSON_BYTES = 4 * 1024 * 1024
MAX_PROVENANCE_UNCOMPRESSED_BYTES = 32 * 1024 * 1024


def _validate_downloaded_artifacts(
    result_dir: Path,
    expected_id: str,
) -> None:
    """Validate downloaded classifier JSON against Classifier.Validate, plus receipt & provenance."""
    model_file = result_dir / f"{expected_id}.json"
    if not model_file.is_file():
        raise VastError(f"worker result is missing {model_file.name}")
    if model_file.stat().st_size > MAX_ARTIFACT_JSON_BYTES:
        raise VastError(f"downloaded model {model_file.name} exceeds {MAX_ARTIFACT_JSON_BYTES} bytes")
    try:
        doc = json.loads(model_file.read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise VastError(f"downloaded model {model_file.name} is not valid JSON: {exc}") from exc
    if not isinstance(doc, dict):
        raise VastError(f"downloaded model {model_file.name} must be a JSON object")
    if not _is_exact_int(doc.get("version")) or doc.get("version") != 3:
        raise VastError(f"downloaded model version={doc.get('version')!r}, want int 3")
    if doc.get("id") != expected_id:
        raise VastError(f"downloaded model id={doc.get('id')!r}, want {expected_id!r}")
    for opt_str in ("display", "language"):
        if opt_str in doc and doc[opt_str] is not None and not isinstance(doc[opt_str], str):
            raise VastError(f"downloaded model {opt_str} must be a string, got {type(doc[opt_str]).__name__}")
    if "trained" in doc and doc["trained"] is not None and not isinstance(doc["trained"], dict):
        raise VastError(f"downloaded model trained metadata must be an object, got {type(doc['trained']).__name__}")
    thr = doc.get("threshold")
    if not isinstance(thr, (int, float)) or isinstance(thr, bool) or not math.isfinite(thr) or not 0.0 < thr < 1.0:
        raise VastError(f"downloaded model has invalid threshold {thr!r}")
    for field, want in (("context_frames", 16), ("embedding_dim", 96), ("projection", 24), ("hidden", 24)):
        if not _is_exact_int(doc.get(field)) or doc.get(field) != want:
            raise VastError(f"downloaded model {field}={doc.get(field)!r}, want int {want}")
    _check_float_list(doc, "w1", 24 * 96)
    _check_float_list(doc, "b1", 24)
    _check_float_list(doc, "w2", 24 * 16 * 24)
    _check_float_list(doc, "b2", 24)
    _check_float_list(doc, "w3", 24)
    b3 = doc.get("b3")
    if not _is_valid_float32(b3):
        raise VastError(f"downloaded model has invalid float32 b3 {b3!r}")

    receipt_file = result_dir / "training-receipt.json"
    if not receipt_file.is_file():
        raise VastError("worker result is missing training-receipt.json")
    if receipt_file.stat().st_size > MAX_ARTIFACT_JSON_BYTES:
        raise VastError(f"downloaded training-receipt.json exceeds {MAX_ARTIFACT_JSON_BYTES} bytes")
    try:
        receipt = json.loads(receipt_file.read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise VastError(f"downloaded training-receipt.json is not valid JSON: {exc}") from exc
    if not isinstance(receipt, dict) or receipt.get("model_id") != expected_id:
        raise VastError(f"training-receipt.json model_id={receipt.get('model_id')!r}, want {expected_id!r}")
    actual_sha = corpus.sha256_file(model_file)
    if receipt.get("model_sha256") != actual_sha:
        raise VastError(
            f"training-receipt.json model_sha256={receipt.get('model_sha256')!r} does not match {actual_sha!r}"
        )

    prov_file = result_dir / "negatives.provenance.json.gz"
    if not prov_file.is_file():
        raise VastError("worker result is missing negatives.provenance.json.gz")
    try:
        chunks: list[bytes] = []
        total = 0
        with gzip.open(prov_file, "rb") as fh:
            while True:
                chunk = fh.read(min(65536, MAX_PROVENANCE_UNCOMPRESSED_BYTES + 1 - total))
                if not chunk:
                    break
                total += len(chunk)
                if total > MAX_PROVENANCE_UNCOMPRESSED_BYTES:
                    raise VastError(
                        f"downloaded negatives.provenance.json.gz exceeds "
                        f"{MAX_PROVENANCE_UNCOMPRESSED_BYTES} decompressed bytes"
                    )
                chunks.append(chunk)
        prov = json.loads(b"".join(chunks).decode("utf-8"))
    except VastError:
        raise
    except (OSError, EOFError, gzip.BadGzipFile, UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise VastError(f"downloaded negatives.provenance.json.gz is unreadable: {exc}") from exc
    if not isinstance(prov, dict) or not isinstance(prov.get("streams"), list):
        raise VastError("downloaded negatives.provenance.json.gz missing streams list")


RECONCILE_WINDOW_S = 15.0
RECONCILE_POLL_INTERVAL_S = 2.0


def _reconcile_created_instance(
    client: VastClient,
    instance_label: str,
    *,
    attempts: int | None = None,
    deadline: float | None = None,
    window_end: float | None = None,
    poll_interval_s: float | None = None,
    status_out: dict[str, bool] | None = None,
) -> tuple[int, dict] | None:
    """Poll Vast.ai active instances by unique label through window_end, including a final GET at/after window_end."""
    now = time.monotonic()
    interval = RECONCILE_POLL_INTERVAL_S if poll_interval_s is None else float(poll_interval_s)
    if window_end is None:
        if deadline is not None:
            window_end = min(deadline, now + RECONCILE_WINDOW_S)
        elif attempts is None:
            window_end = now + RECONCILE_WINDOW_S
    hard_deadline = deadline
    use_deadline = _accepts_kwarg(client.list_instances, "deadline")
    client_timeout = float(getattr(client, "_timeout", 30.0))
    max_polls = (
        attempts
        if attempts is not None
        else max(3, int(max(0.0, (window_end or now) - now) / max(interval, 0.01)) + 4)
    )
    confirmed_absent = False
    saw_inconclusive_evidence = False
    attempt = 0
    while attempt < max_polls:
        if hard_deadline is not None and hard_deadline - time.monotonic() <= 0:
            break
        if attempt > 0:
            sleep_for = interval
            if window_end is not None:
                rem_win = window_end - time.monotonic()
                if rem_win > 0:
                    sleep_for = min(sleep_for, rem_win)
            if hard_deadline is not None:
                sleep_for = min(sleep_for, max(0.0, hard_deadline - time.monotonic()))
            if sleep_for > 0:
                time.sleep(sleep_for)
            if hard_deadline is not None and hard_deadline - time.monotonic() <= 0:
                break
        attempt += 1
        poll_started_at = time.monotonic()
        req_cap = poll_started_at + min(10.0, client_timeout)
        poll_req_deadline = min(hard_deadline, req_cap) if hard_deadline is not None else req_cap
        try:
            rows = client.list_instances(deadline=poll_req_deadline) if use_deadline else client.list_instances()
            listing_conclusive = True
            for row in rows:
                if not isinstance(row, dict):
                    listing_conclusive = False
                    saw_inconclusive_evidence = True
                    continue
                label_val = row.get("label")
                if label_val == instance_label:
                    inst_id = _parse_positive_int_id(row.get("id"))
                    if inst_id is not None:
                        return inst_id, row
                    listing_conclusive = False
                    saw_inconclusive_evidence = True
                    note(
                        f"reconciliation attempt {attempt} saw matching label {instance_label!r} "
                        f"with invalid/pending id {row.get('id')!r}; treating listing as inconclusive"
                    )
                elif (
                    _parse_positive_int_id(row.get("id")) is None
                    or "label" not in row
                    or (label_val is not None and not isinstance(label_val, str))
                ):
                    listing_conclusive = False
                    saw_inconclusive_evidence = True
            if listing_conclusive and not saw_inconclusive_evidence and window_end is not None and poll_started_at >= window_end:
                confirmed_absent = True
                break
        except VastError as exc:
            saw_inconclusive_evidence = True
            note(f"reconciliation attempt {attempt} failed ({exc})")
    if status_out is not None:
        status_out["confirmed_absent"] = confirmed_absent
    return None


def _upload_bytes_ssh(
    ssh_cmd: list[str],
    remote_cmd: str,
    payload: bytes,
    *,
    label: str,
    cap_s: float,
    job_deadline: float,
    retries: int = 2,
    retry_delay_s: float = 3.0,
) -> None:
    for attempt in range(1, retries + 1):
        rem = job_deadline - time.monotonic()
        if rem <= 5.0:
            raise VastError(f"timed out before uploading {label} to Vast.ai worker")
        try:
            if _STATUS_BAR.active:
                rc = _run_streaming_to_bar(
                    [*ssh_cmd, remote_cmd],
                    timeout=min(cap_s, rem),
                    input_bytes=payload,
                )
            else:
                res = subprocess.run(
                    [*ssh_cmd, remote_cmd],
                    input=payload,
                    timeout=min(cap_s, rem),
                    check=False,
                )
                rc = res.returncode
        except subprocess.TimeoutExpired as exc:
            raise VastError(f"timed out while uploading {label} to Vast.ai worker") from exc
        if rc == 0:
            return
        if rc == 255 and attempt < retries:
            sleep_for = min(retry_delay_s, max(0.0, job_deadline - time.monotonic() - 5.0))
            if sleep_for > 0:
                note(f"SSH dropped while uploading {label} (exit 255); retrying once in {sleep_for:.0f}s")
                time.sleep(sleep_for)
                continue
        raise VastError(f"failed to upload {label} to Vast.ai worker (exit {rc})")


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
    created_by_us = instance_id is None
    rented_dph = 0.0
    start_time = time.monotonic()
    max_runtime_s = max(300.0, float(getattr(args, "max_runtime_minutes", 90.0)) * 60.0)
    job_deadline = start_time + max_runtime_s

    def remaining_s(cap: float) -> float:
        rem = job_deadline - time.monotonic()
        if rem <= 5.0:
            raise VastError(
                f"exceeded --max-runtime-minutes ({getattr(args, 'max_runtime_minutes', 90)})"
            )
        return min(cap, rem)

    run_id = f"{time.strftime('%Y%m%d-%H%M%S')}-{os.urandom(4).hex()}"
    remote_run_dir = f"/workspace/runs/{corpus.safe_stem(args.model_id)}-{run_id}"
    remote_src = f"{remote_run_dir}/src"
    remote_result = f"{remote_run_dir}/result"
    remote_failed = f"{remote_run_dir}/result-failed"
    remote_conf = f"{remote_run_dir}/confusables.txt"
    instance_label = f"capsulad-ww-{args.model_id}-{run_id}"

    with _STATUS_BAR, tempfile.TemporaryDirectory(prefix="capsulad-vast-") as tmp:
        tmp_dir = Path(tmp)
        key_path = tmp_dir / "id_ed25519"
        run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key_path], timeout=30)
        pub_key = (tmp_dir / "id_ed25519.pub").read_text(encoding="utf-8").strip()

        job_succeeded = False
        force_destroy = False
        budget_verified = not created_by_us
        create_attempted = False
        create_confirmed_rejected = False
        reconciliation_exhausted = False
        archive_cache: bytes | None = None

        def _mark_budget_verified(actual_dph: float) -> None:
            nonlocal budget_verified, rented_dph
            budget_verified = True
            rented_dph = actual_dph

        def _provision_and_bootstrap(target_id: int, attempt_known_hosts: Path) -> list[str]:
            nonlocal force_destroy, archive_cache
            remaining_s(30)
            note(f"attaching ephemeral SSH key to Vast.ai instance {target_id}")
            try:
                if _accepts_kwarg(client.attach_ssh_key, "deadline"):
                    client.attach_ssh_key(target_id, pub_key, deadline=job_deadline)
                else:
                    client.attach_ssh_key(target_id, pub_key)
            except VastError as exc:
                note(f"initial SSH key attach deferred ({exc}); will retry once running")

            ssh_wait_cap = VAST_SSH_WAIT_TIMEOUT_S if created_by_us else 600.0
            try:
                host, port = _wait_for_instance_ssh(
                    client,
                    target_id,
                    key_path,
                    pub_key,
                    known_hosts=attempt_known_hosts,
                    max_price=args.max_price if created_by_us else None,
                    on_budget_verified=_mark_budget_verified if created_by_us else None,
                    timeout_s=remaining_s(ssh_wait_cap),
                    deadline=job_deadline,
                )
            except VastBudgetError:
                force_destroy = True
                raise
            cmd = _ssh_base_cmd(key_path, host, port, known_hosts=attempt_known_hosts)

            note(f"uploading Capsulad wakeword sources to {remote_src}")
            if archive_cache is None:
                archive_cache = build_worker_archive(ROOT)
            _upload_bytes_ssh(
                cmd,
                f"mkdir -p {shlex.quote(remote_src)} && tar -C {shlex.quote(remote_src)} -xzf -",
                archive_cache,
                label="sources",
                cap_s=120.0,
                job_deadline=job_deadline,
            )

            if confusables_list:
                conf_bytes = ("\n".join(confusables_list) + "\n").encode("utf-8")
                _upload_bytes_ssh(
                    cmd,
                    f"cat > {shlex.quote(remote_conf)}",
                    conf_bytes,
                    label="confusables list",
                    cap_s=60.0,
                    job_deadline=job_deadline,
                )

            note("bootstrapping Go, ffmpeg, audio.cpp and CUDA preflight on worker")
            boot_script = _remote_bootstrap_script(remote_src).encode("utf-8")
            try:
                if _STATUS_BAR.active:
                    boot_rc = _run_streaming_to_bar(
                        [*cmd, "bash -s"],
                        timeout=remaining_s(600),
                        input_bytes=boot_script,
                    )
                else:
                    boot = subprocess.run(
                        [*cmd, "bash -s"],
                        input=boot_script,
                        timeout=remaining_s(600),
                        check=False,
                    )
                    boot_rc = boot.returncode
            except subprocess.TimeoutExpired as exc:
                raise VastError("remote worker bootstrap timed out") from exc
            if boot_rc != 0:
                raise VastError(f"remote worker bootstrap failed (exit {boot_rc})")
            return cmd

        def _destroy_before_failover(failed_id: int, failed_label: str) -> None:
            nonlocal instance_id, create_attempted
            cleanup_deadline = time.monotonic() + 60.0
            with _defer_interrupts():
                note(f"destroying failed Vast.ai instance {failed_id} before trying another offer")
                try:
                    if _accepts_kwarg(client.destroy_instance, "deadline"):
                        client.destroy_instance(failed_id, deadline=cleanup_deadline)
                    else:
                        client.destroy_instance(failed_id)
                    note(f"destroyed Vast.ai instance {failed_id}")
                    instance_id = None
                    create_attempted = False
                except _DestroyedAfterInterrupt:
                    note(f"destroyed Vast.ai instance {failed_id}")
                    instance_id = None
                    create_attempted = False
                    raise
                except BaseException as exc:
                    detail = exc.__cause__ if isinstance(exc, KeyboardInterrupt) and exc.__cause__ is not None else exc
                    note(
                        f"\n*** BILLING WARNING: FAILED TO DESTROY VAST.AI INSTANCE {failed_id} "
                        f"(label {failed_label!r}) ***\n"
                        f"Reason: {detail}\n"
                        f"Destroy it manually NOW in https://cloud.vast.ai/instances/ or run:\n"
                        f"  curl -X DELETE -H \"Authorization: Bearer $VAST_API_KEY\" "
                        f"https://console.vast.ai/api/v0/instances/{failed_id}/"
                    )
                    instance_id = None
                    create_attempted = False
                    if isinstance(exc, KeyboardInterrupt):
                        raise
                    raise VastError(
                        f"aborting failover because Vast.ai instance {failed_id} could not be confirmed destroyed ({detail})"
                    ) from exc

        try:
            ssh_cmd: list[str] | None = None
            if instance_id is not None:
                note(f"reusing existing Vast.ai instance {instance_id} (will NOT be auto-destroyed)")
                remaining_s(30)
                info = (
                    client.get_instance(instance_id, deadline=job_deadline)
                    if _accepts_kwarg(client.get_instance, "deadline")
                    else client.get_instance(instance_id)
                )
                rented_dph = _parse_offer_price(info.get("dph_total")) or 0.0
                ssh_cmd = _provision_and_bootstrap(instance_id, tmp_dir / "known_hosts")
            else:
                note(
                    f"searching Vast.ai GPU offers (>= {args.min_vram_gb:.0f} GB VRAM, "
                    f">= {args.disk_gb} GB disk, <= ${args.max_price:.2f}/hr)"
                )
                remaining_s(30)
                img_low = str(args.vast_image).lower()
                min_cuda = 12.8 if "12.8" in img_low else (12.6 if "12.6" in img_low else 12.4)
                search_kw: dict = {
                    "min_vram_gb": args.min_vram_gb,
                    "disk_gb": args.disk_gb,
                    "max_price": args.max_price,
                    "gpu_name": args.gpu,
                }
                if _accepts_kwarg(client.search_offers, "min_cuda"):
                    search_kw["min_cuda"] = min_cuda
                if _accepts_kwarg(client.search_offers, "deadline"):
                    search_kw["deadline"] = job_deadline
                offers = client.search_offers(**search_kw)
                if not offers:
                    raise VastError(
                        f"no Vast.ai GPU offers matched (>= {args.min_vram_gb:.0f} GB VRAM, "
                        f"<= ${args.max_price:.2f}/hr); try increasing --max-price or adjusting --gpu"
                    )
                valid_offers = _select_valid_offers(offers, max_price=args.max_price)
                if not valid_offers:
                    raise VastError(
                        f"no Vast.ai GPU offers had a valid positive id and price <= ${args.max_price:.2f}/hr"
                    )
                candidates = _choose_offer_candidates(valid_offers)
                distinct_hosts = len({_offer_host_key(o, oid) for oid, _, o in valid_offers})
                pool_n = min(VAST_OFFER_POOL_SIZE, distinct_hosts)
                if len(candidates) > 1:
                    note(
                        f"found {len(valid_offers)} matching Vast.ai offers across {distinct_hosts} host(s); "
                        f"trying best compute host first with randomized failover across top {pool_n} host(s)"
                    )
                last_rent_err: Exception | None = None
                use_create_deadline = _accepts_kwarg(client.create_instance, "deadline")
                failed_hosts: set[str] = set()
                bootstrap_attempts = 0
                create_rejections = 0

                for cand_idx, (offer_id, dph, offer) in enumerate(candidates):
                    if bootstrap_attempts >= MAX_VAST_BOOTSTRAP_ATTEMPTS:
                        break
                    host_key = _offer_host_key(offer, offer_id)
                    if host_key in failed_hosts:
                        continue
                    remaining_s(30)
                    gpu = offer.get("gpu_name", "GPU")
                    loc = str(offer.get("geolocation") or "").strip()
                    cores = _parse_offer_price(offer.get("cpu_cores_effective"))
                    extras = []
                    if cores is not None:
                        extras.append(f"{cores:.0f} vCPU")
                    if loc:
                        extras.append(loc)
                    extra_part = f", {', '.join(extras)}" if extras else ""
                    instance_label = f"capsulad-ww-{args.model_id}-{run_id}-a{cand_idx}"
                    note(f"renting Vast.ai offer {offer_id} ({gpu}, ${dph:.3f}/hr{extra_part})")
                    create_attempted = True
                    create_confirmed_rejected = False
                    reconciliation_exhausted = False
                    force_destroy = False
                    budget_verified = False
                    over_budget_err: VastBudgetError | None = None
                    try:
                        create_kw: dict = {
                            "image": args.vast_image,
                            "disk_gb": args.disk_gb,
                            "label": instance_label,
                        }
                        if use_create_deadline:
                            create_kw["deadline"] = job_deadline
                        instance_id = client.create_instance(offer_id, **create_kw)
                        rented_dph = dph
                    except VastError as exc:
                        if isinstance(exc, VastHTTPError) and exc.status_code in (400, 404, 409, 410, 422):
                            note(f"offer {offer_id} unavailable ({exc}); trying next offer")
                            create_confirmed_rejected = True
                            last_rent_err = exc
                            create_rejections += 1
                            if create_rejections >= MAX_VAST_CREATE_REJECTIONS:
                                break
                            continue
                        note(f"ambiguous creation outcome ({exc}); reconciling active Vast.ai instances by label {instance_label!r}")
                        reconcile_window_end = min(job_deadline, time.monotonic() + RECONCILE_WINDOW_S)
                        rec_status: dict[str, bool] = {}
                        found = _reconcile_created_instance(
                            client,
                            instance_label,
                            window_end=reconcile_window_end,
                            deadline=job_deadline,
                            status_out=rec_status,
                        )
                        if found is not None:
                            instance_id, row = found
                            actual_dph = _parse_offer_price(row.get("dph_total"))
                            if actual_dph is None or actual_dph > args.max_price:
                                force_destroy = True
                                over_budget_err = VastBudgetError(
                                    f"reconciled Vast.ai instance {instance_id} has unverified or over-budget price "
                                    f"{row.get('dph_total')!r} (limit ${args.max_price:.2f}/hr); destroying"
                                )
                            else:
                                rented_dph = actual_dph
                                budget_verified = True
                                note(f"recovered created Vast.ai instance {instance_id} by label {instance_label!r}")
                        else:
                            if rec_status.get("confirmed_absent"):
                                reconciliation_exhausted = True
                            raise VastError(
                                f"creation failed ambiguously ({exc}) and no instance with label {instance_label!r} "
                                "was confirmed; check https://cloud.vast.ai/instances/ for that label before retrying"
                            ) from exc

                    assert instance_id is not None
                    bootstrap_attempts += 1
                    try:
                        if over_budget_err is not None:
                            raise over_budget_err
                        ssh_cmd = _provision_and_bootstrap(instance_id, tmp_dir / f"known_hosts_{cand_idx}")
                        break
                    except VastError as exc:
                        last_rent_err = exc
                        failed_hosts.add(host_key)
                        has_more_candidates = any(
                            _offer_host_key(o, oid) not in failed_hosts
                            for oid, _, o in candidates[cand_idx + 1 :]
                        )
                        has_time = (job_deadline - time.monotonic()) > 120.0
                        if bootstrap_attempts < MAX_VAST_BOOTSTRAP_ATTEMPTS and has_more_candidates and has_time:
                            note(
                                f"Vast.ai instance {instance_id} failed during bootstrap ({exc}); "
                                f"switching to another host ({bootstrap_attempts}/{MAX_VAST_BOOTSTRAP_ATTEMPTS} tried)"
                            )
                            _destroy_before_failover(instance_id, instance_label)
                            rented_dph = 0.0
                            force_destroy = False
                            budget_verified = False
                            create_confirmed_rejected = False
                            reconciliation_exhausted = False
                            continue
                        raise

                if ssh_cmd is None or instance_id is None:
                    raise VastError(f"could not provision any matching Vast.ai offer: {last_rent_err}")

            note(f"running automatic dataset fetch, synthesis, ASR verification and training on worker (instance {instance_id})")
            try:
                run(
                    [
                        *ssh_cmd,
                        _build_remote_worker_command(
                            args,
                            remote_src=remote_src,
                            remote_result=remote_result,
                            remote_confusables=remote_conf if confusables_list else None,
                        ),
                    ],
                    timeout=remaining_s(max_runtime_s),
                )
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
                # Best-effort download of failure diagnostics within remaining job
                # budget (never overwriting/deleting an existing local directory).
                diag_budget = max(0.0, min(90.0, job_deadline - time.monotonic()))
                if diag_budget >= 10.0:
                    try:
                        probe_diag = subprocess.run(
                            [*ssh_cmd, f"test -d {shlex.quote(remote_failed)}"],
                            stdin=subprocess.DEVNULL,
                            stdout=subprocess.DEVNULL,
                            stderr=subprocess.DEVNULL,
                            timeout=min(20.0, diag_budget / 2.0),
                            check=False,
                        )
                        if probe_diag.returncode == 0:
                            failed_local = _allocate_unique_diag_dir(output)
                            extracted = _download_remote_dir(
                                ssh_cmd,
                                remote_failed,
                                failed_local,
                                timeout=max(5.0, min(90.0, job_deadline - time.monotonic())),
                            )
                            try:
                                for child in extracted.iterdir():
                                    child.rename(failed_local / child.name)
                            finally:
                                shutil.rmtree(extracted.parent, ignore_errors=True)
                            note(f"downloaded failure diagnostics to {failed_local}")
                    except Exception as dl_exc:
                        note(f"could not download failure diagnostics ({dl_exc})")
                if isinstance(exc, subprocess.TimeoutExpired):
                    raise VastError(f"remote training worker timed out after {args.max_runtime_minutes} min") from None
                raise VastError(f"remote training worker failed with exit code {exc.returncode}") from None

            note(f"downloading trained artifact to {output}")
            # Always grant at least 60s to download an already-finished trained
            # artifact so a late-finishing run or transient SSH drop never discards it.
            dl_timeout = max(60.0, min(180.0, job_deadline - time.monotonic()))
            extracted = _download_remote_dir(ssh_cmd, remote_result, output, timeout=dl_timeout)
            staging_parent = extracted.parent
            try:
                _validate_downloaded_artifacts(extracted, args.model_id)
                extracted.rename(output)
            finally:
                shutil.rmtree(staging_parent, ignore_errors=True)

            elapsed_min = (time.monotonic() - start_time) / 60.0
            est_cost = rented_dph * (elapsed_min / 60.0)
            note(
                f"ready: {output / (args.model_id + '.json')} "
                f"(elapsed {elapsed_min:.1f} min, estimated GPU cost ~${est_cost:.3f})"
            )
            job_succeeded = True
        finally:
            cleanup_deadline = time.monotonic() + 60.0
            with _defer_interrupts():
                if (
                    created_by_us
                    and instance_id is None
                    and create_attempted
                    and not create_confirmed_rejected
                    and not reconciliation_exhausted
                ):
                    note(f"creation did not complete cleanly; checking active instances for label {instance_label!r}")
                    try:
                        reconcile_hard_deadline = max(time.monotonic(), cleanup_deadline - 30.0)
                        reconcile_window_end = min(reconcile_hard_deadline, time.monotonic() + RECONCILE_WINDOW_S)
                        found = _reconcile_created_instance(
                            client,
                            instance_label,
                            window_end=reconcile_window_end,
                            deadline=reconcile_hard_deadline,
                        )
                        if found is not None:
                            instance_id, row = found
                            actual_dph = _parse_offer_price(row.get("dph_total"))
                            if actual_dph is None or actual_dph > args.max_price:
                                force_destroy = True
                                note(
                                    f"recovered created Vast.ai instance {instance_id} during cleanup "
                                    f"(price {row.get('dph_total')!r}, limit ${args.max_price:.2f}/hr); forcing destruction"
                                )
                            else:
                                budget_verified = True
                                note(f"recovered created Vast.ai instance {instance_id} during cleanup")
                        else:
                            note(f"no Vast.ai instance confirmed for label {instance_label!r}; verify in https://cloud.vast.ai/instances/")
                    except BaseException as rec_exc:
                        note(f"could not finish cleanup reconciliation for label {instance_label!r} ({rec_exc})")

                if instance_id is None:
                    pass
                elif not created_by_us:
                    note(f"leaving reused Vast.ai instance {instance_id} running (not created by this run)")
                elif args.keep_instance and budget_verified and not force_destroy:
                    note(
                        f"keeping Vast.ai instance {instance_id} running (--keep-instance); "
                        f"reuse with --instance-id {instance_id}"
                    )
                else:
                    note(f"destroying Vast.ai instance {instance_id}")
                    try:
                        if _accepts_kwarg(client.destroy_instance, "deadline"):
                            client.destroy_instance(instance_id, deadline=cleanup_deadline)
                        else:
                            client.destroy_instance(instance_id)
                        note(f"destroyed Vast.ai instance {instance_id}")
                    except _DestroyedAfterInterrupt:
                        note(f"destroyed Vast.ai instance {instance_id}")
                        raise
                    except BaseException as exc:
                        detail = exc.__cause__ if isinstance(exc, KeyboardInterrupt) and exc.__cause__ is not None else exc
                        note(
                            f"\n*** BILLING WARNING: FAILED TO DESTROY VAST.AI INSTANCE {instance_id} "
                            f"(label {instance_label!r}) ***\n"
                            f"Reason: {detail}\n"
                            f"Destroy it manually NOW in https://cloud.vast.ai/instances/ or run:\n"
                            f"  curl -X DELETE -H \"Authorization: Bearer $VAST_API_KEY\" "
                            f"https://console.vast.ai/api/v0/instances/{instance_id}/"
                        )
                        if isinstance(exc, KeyboardInterrupt):
                            raise
                        if job_succeeded:
                            raise VastError(
                                f"trained artifact was saved to {output}, but Vast.ai instance {instance_id} "
                                f"could not be confirmed destroyed ({detail}); destroy it manually immediately"
                            ) from exc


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
    parser.add_argument("--model-cache", type=Path, help="cache directory for downloaded audio.cpp GGUF models (only with --local)")
    parser.add_argument("--audiocpp-server", type=Path, help="path to audiocpp_server binary from 0xShug0/audio.cpp (only with --local)")
    parser.add_argument("--confusables", action="append", default=[], help="comma-separated confusable words/phrases or @file path")
    parser.add_argument("--tts-model", default=DEFAULT_MODEL, help=f"audio.cpp TTS GGUF path, URL, or <repo>:<file> (default: {DEFAULT_MODEL})")
    parser.add_argument("--tts-family", help="optional audio.cpp TTS family override (default: inferred from --tts-model, e.g. omnivoice)")
    parser.add_argument("--tts-revision", help="optional Hugging Face revision for GGUF downloads (default: main)")
    parser.add_argument("--tts-steps", type=int, default=DEFAULT_TTS_STEPS, help=f"OmniVoice diffusion steps (default: {DEFAULT_TTS_STEPS})")
    parser.add_argument("--device", default="cuda", choices=("cuda", "metal", "vulkan", "cpu"), help="audio.cpp compute backend; fitting always uses CPU")
    parser.add_argument("--takes", type=int, default=96, help="number of verified positive utterances (default: 96)")
    parser.add_argument("--batch-size", type=int, default=6, help="progress reporting cadence in clips (default: 6)")
    parser.add_argument("--confusable-voices", type=int, default=4, help="distinct TTS voices per confusable phrase (default: 4)")
    parser.add_argument("--seed", type=int, default=1)
    parser.add_argument("--candidate-seeds", type=int, default=8, help="candidate seeds evaluated on tune before final test (default: 8)")
    parser.add_argument("--asr-model", default=DEFAULT_ASR_MODEL, help=f"audio.cpp ASR GGUF path, URL, or <repo>:<file> (default: {DEFAULT_ASR_MODEL}; falls back to {CJK_FALLBACK_ASR_MODEL} for zh/ja/ko)")
    parser.add_argument("--asr-family", help="optional audio.cpp ASR family override (default: inferred from --asr-model, e.g. parakeet_tdt)")
    parser.add_argument("--no-asr-verify", action="store_true", help="skip ASR verification of synthesized clips")
    parser.add_argument("--no-synthetic-negatives", action="store_true", help="skip same-voice synthetic hard negatives and commands")

    vast_group = parser.add_argument_group("Vast.ai options (used when --local is not set)")
    vast_group.add_argument("--vast-api-key-file", type=Path, help="file containing Vast.ai API key (otherwise VAST_API_KEY, ~/.config/vastai/vast_api_key, or prompt)")
    vast_group.add_argument("--max-price", type=float, default=0.80, help="maximum GPU hourly price in USD (default: 0.80)")
    vast_group.add_argument("--min-vram-gb", type=float, default=12.0, help="minimum GPU VRAM in GB (default: 12)")
    vast_group.add_argument("--disk-gb", type=int, default=40, help="instance disk size in GB (default: 40)")
    vast_group.add_argument("--max-runtime-minutes", type=float, default=90.0, help="hard deadline for Vast.ai job in minutes (default: 90)")
    vast_group.add_argument("--gpu", help="optional exact Vast.ai GPU name filter, e.g. RTX_4090")
    vast_group.add_argument("--vast-image", default=DEFAULT_VAST_IMAGE, help=f"Docker image on Vast.ai (default: {DEFAULT_VAST_IMAGE})")
    vast_group.add_argument("--instance-id", type=int, help="reuse an existing running Vast.ai instance ID (never auto-destroyed)")
    vast_group.add_argument("--keep-instance", action="store_true", help="do not destroy a newly created Vast.ai instance after completion")

    args = parser.parse_args(argv)
    args.word = args.word.strip()
    if not args.word or not args.word.isprintable():
        parser.error("--word must be a non-empty printable phrase")
    if not args.language:
        args.language = detect_language(args.word)
        script = _script_family(args.word)
        hint = " (pass --language explicitly for non-English Latin or kanji-only Japanese words)" if script in ("latin", "han") else ""
        note(f"auto-detected language={args.language} ({LANGUAGES[args.language]}){hint}")
    if not args.model_id:
        args.model_id = derive_model_id(args.word)
        note(f"derived model_id={args.model_id}")
    if not re.fullmatch(r"[a-z0-9][a-z0-9._-]{0,63}", args.model_id) or args.model_id in (
        "training-receipt",
        "negatives.provenance",
    ):
        parser.error("invalid Capsulad --model-id")
    if args.output is None:
        stamp = time.strftime("%Y%m%d-%H%M%S")
        args.output = Path("wakeword-results") / f"{args.model_id}-{stamp}"
    if not 6 <= args.takes <= 1024 or not 1 <= args.batch_size <= 16 or not 0 <= args.seed < 2**64:
        parser.error("require 6–1024 takes, batch size 1–16 and an unsigned 64-bit seed")
    if not 8 <= args.tts_steps <= 64:
        parser.error("--tts-steps must be between 8 and 64")
    if not 1 <= args.confusable_voices <= 8:
        parser.error("--confusable-voices must be between 1 and 8")
    if not 1 <= args.candidate_seeds <= 16:
        parser.error("--candidate-seeds must be between 1 and 16")
    if (
        not math.isfinite(args.max_price)
        or not math.isfinite(args.min_vram_gb)
        or not math.isfinite(args.max_runtime_minutes)
        or args.max_price <= 0
        or args.min_vram_gb < 8
        or args.disk_gb < 20
        or args.max_runtime_minutes < 5
    ):
        parser.error("invalid Vast.ai resource bounds")
    if args.instance_id is not None and args.instance_id <= 0:
        parser.error("--instance-id must be a positive integer")

    def stop(_signum: int, _frame: object) -> None:
        raise KeyboardInterrupt

    prev_sig_handlers: dict[int, object] = {}
    term_sigs = [signal.SIGTERM]
    if hasattr(signal, "SIGHUP"):
        term_sigs.append(signal.SIGHUP)
    try:
        for sig in term_sigs:
            prev_sig_handlers[sig] = signal.getsignal(sig)
            signal.signal(sig, stop)
    except ValueError:
        prev_sig_handlers.clear()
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
    finally:
        for sig, prev in prev_sig_handlers.items():
            try:
                if prev is not None:
                    signal.signal(sig, prev)
            except ValueError:
                pass
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
