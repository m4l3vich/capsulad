#!/usr/bin/env python3
"""Tests for automatic Vast.ai orchestration, dataset filtering, and negative boundaries."""

import argparse
import gzip
import io
import json
import math
import os
import random
import shutil
import struct
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import unittest
import wave
from http.server import BaseHTTPRequestHandler, HTTPServer, ThreadingHTTPServer
from pathlib import Path

import fetch_wakeword_corpus as fetcher
import train_synthetic_wakeword as job


def write_clip(path, seed, amp=1000, frames=32000):
    rng = random.Random(seed)
    with wave.open(str(path), "wb") as stream:
        stream.setparams((1, 2, 16000, 0, "NONE", "not compressed"))
        stream.writeframes(struct.pack(f"<{frames}h", *(rng.randrange(-amp, amp) for _ in range(frames))))


class SyntheticWakewordTest(unittest.TestCase):
    def test_existing_run_is_not_replaced(self):
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp) / "run"
            output.mkdir()
            marker = output / "word.test.json"
            marker.write_text("previous model", encoding="utf-8")
            args = ["--local", "--word", "hey capsula", "--model-id", "word.test", "--language", "en",
                    "--negatives", "/does-not-exist.json", "--output", str(output)]
            with self.assertRaisesRegex(ValueError, "output already exists"):
                job.train(argparse.Namespace(output=output))
            with self.assertRaisesRegex(ValueError, "output already exists"):
                job.run_on_vast(argparse.Namespace(output=output, negatives=None))
            with self.assertRaises(SystemExit) as exc:
                job.main([*args, "--model-id", "../escaped"])
            self.assertEqual(exc.exception.code, 2)
            self.assertEqual(marker.read_text(encoding="utf-8"), "previous model")

    def test_language_detection_and_model_id_derivation(self):
        self.assertEqual(job.detect_language("Командир"), "ru")
        self.assertEqual(job.detect_language("Hey Capsula"), "en")
        self.assertEqual(job.detect_language("こんにちは"), "ja")
        self.assertEqual(job.detect_language("안녕"), "ko")
        self.assertEqual(job.detect_language("你好"), "zh")

        self.assertEqual(job.derive_model_id("Командир"), "word.komandir")
        self.assertEqual(job.derive_model_id("Маруся"), "word.marusya")
        self.assertEqual(job.derive_model_id("Hey Capsula!"), "word.hey_capsula")
        cjk_id = job.derive_model_id("你好")
        self.assertRegex(cjk_id, r"^word\.[a-f0-9]{10}$")

        # audio.cpp GGUF defaults, voice design profiles, family inference, bootstrap & HTTP client.
        self.assertEqual(job.DEFAULT_VAST_IMAGE, "vastai/base-image:cuda-12.8.1-auto")
        self.assertEqual(job.DEFAULT_MODEL, "audio-cpp/audio.cpp-gguf:OmniVoice-GGUF/omnivoice-f16.gguf")
        self.assertEqual(job.DEFAULT_ASR_MODEL, "audio-cpp/audio.cpp-gguf:Parakeet-TDT-0.6B-v3-GGUF/parakeet-tdt-0.6b-v3-f16.gguf")
        self.assertEqual(job._infer_audiocpp_family(job.DEFAULT_MODEL, task="tts"), "omnivoice")
        self.assertEqual(job._infer_audiocpp_family(job.DEFAULT_ASR_MODEL, task="asr"), "parakeet_tdt")
        self.assertEqual(job._infer_audiocpp_family(job.CJK_FALLBACK_ASR_MODEL, task="asr"), "qwen3_asr")
        self.assertEqual(len(set(job.VOICES)), len(job.VOICES))
        ru_plan = job.voice_plan(len(job.VOICES), seed=1, language="ru")
        self.assertEqual(len(set(ru_plan)), len(job.VOICES))
        self.assertTrue(all("accent" not in p for p in ru_plan))
        en_plan = job.voice_plan(5, seed=1, language="en")
        self.assertTrue(all("accent" in p for p in en_plan))

        self.assertEqual(
            job._resolve_asr_model(argparse.Namespace(asr_model=job.DEFAULT_ASR_MODEL, language="ru")),
            job.DEFAULT_ASR_MODEL,
        )
        self.assertEqual(
            job._resolve_asr_model(argparse.Namespace(asr_model=job.DEFAULT_ASR_MODEL, language="ja")),
            job.CJK_FALLBACK_ASR_MODEL,
        )
        self.assertEqual(
            job._resolve_asr_model(argparse.Namespace(asr_model="/tmp/custom.gguf", language="ja")),
            "/tmp/custom.gguf",
        )
        self.assertEqual(job._extract_asr_text({"text": "  Крыса  "}), "Крыса")
        self.assertEqual(job._extract_asr_text(argparse.Namespace(text="Маруся")), "Маруся")

        boot = job._remote_bootstrap_script("/workspace/src")
        self.assertIn("audiocpp_server", boot)
        self.assertIn("install_audiocpp", boot)
        self.assertIn("0xShug0/audio.cpp/releases", boot)
        self.assertIn("nvidia-smi", boot)
        self.assertNotIn("pip install", boot)
        self.assertNotIn("qwen-tts", boot)
        self.assertNotIn("faster-whisper", boot)

        # Region deprioritization keeps non-CN hosts ahead of CN even when CN has higher dlperf.
        cn_vs_us = job._choose_offer_candidates([
            (1, 0.45, {"id": 1, "machine_id": 10, "dlperf": 120.0, "geolocation": "China, CN"}),
            (2, 0.50, {"id": 2, "machine_id": 20, "dlperf": 90.0, "geolocation": "California, US"}),
        ])
        self.assertEqual([oid for oid, _, _ in cn_vs_us], [2, 1])

        remote_cmd = job._build_remote_worker_command(
            argparse.Namespace(
                word="Крыса", model_id="word.krysa", language="ru",
                tts_model=job.DEFAULT_MODEL, tts_family=None, tts_revision=None, tts_steps=24,
                device="cuda", takes=96, batch_size=6, confusable_voices=4,
                seed=1, candidate_seeds=5, asr_model=job.DEFAULT_ASR_MODEL, asr_family=None,
                no_asr_verify=False, no_synthetic_negatives=False,
            ),
            remote_src="/workspace/src",
            remote_result="/workspace/res",
        )
        self.assertIn("python3 -u tools/train_synthetic_wakeword.py", remote_cmd)
        self.assertIn("--model-cache /workspace/capsulad-models", remote_cmd)
        self.assertIn(f"--tts-model {job.DEFAULT_MODEL}", remote_cmd)
        self.assertIn("--tts-steps 24", remote_cmd)
        self.assertIn(f"--asr-model {job.DEFAULT_ASR_MODEL}", remote_cmd)

        # Pure-stdlib WAV decode/trim + _AudioCppServer loopback HTTP client (including 400 option adaptation & multipart ASR fallback).
        seen_tts_payloads: list[dict] = []
        seen_asr_modes: list[str] = []

        # Build a clean 24 kHz mono 16-bit WAV with 0.45 s tone surrounded by silence.
        wav_buf = io.BytesIO()
        with wave.open(wav_buf, "wb") as wf:
            wf.setparams((1, 2, 24000, 0, "NONE", "not compressed"))
            lead = [0] * 2400
            tone = [int(14000 * math.sin(2.0 * math.pi * 440.0 * i / 24000)) for i in range(10800)]
            tail = [0] * 2400
            wf.writeframes(struct.pack(f"<{len(lead) + len(tone) + len(tail)}h", *(lead + tone + tail)))
        sample_wav_bytes = wav_buf.getvalue()

        class FakeAudioCppHandler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                return

            def do_GET(self):
                if self.path == "/health":
                    body = json.dumps({"status": "ok", "version": "0.9.10"}).encode("utf-8")
                elif self.path.startswith("/v1/models"):
                    body = json.dumps({
                        "data": [
                            {"id": "tts", "options": {"instruct": {}, "language": {}, "num_inference_steps": {}, "speed": {}, "seed": {}}},
                            {"id": "asr", "options": {}},
                        ]
                    }).encode("utf-8")
                else:
                    self.send_response(404)
                    self.end_headers()
                    return
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                raw_body = self.rfile.read(length)
                ctype = self.headers.get("Content-Type", "")
                if self.path == "/v1/audio/speech":
                    doc = json.loads(raw_body.decode("utf-8"))
                    seen_tts_payloads.append(doc)
                    if "speed" in doc:
                        err = b'{"error":{"message":"unsupported parameter: speed"}}'
                        self.send_response(400)
                        self.send_header("Content-Type", "application/json")
                        self.send_header("Content-Length", str(len(err)))
                        self.end_headers()
                        self.wfile.write(err)
                        return
                    self.send_response(200)
                    self.send_header("Content-Type", "audio/wav")
                    self.send_header("Content-Length", str(len(sample_wav_bytes)))
                    self.end_headers()
                    self.wfile.write(sample_wav_bytes)
                    return
                if self.path == "/v1/audio/transcriptions":
                    if "application/json" in ctype:
                        seen_asr_modes.append("json")
                        err = b'{"error":{"message":"multipart required"}}'
                        self.send_response(415)
                        self.send_header("Content-Type", "application/json")
                        self.send_header("Content-Length", str(len(err)))
                        self.end_headers()
                        self.wfile.write(err)
                        return
                    seen_asr_modes.append("multipart")
                    res = json.dumps({"text": "Крыса"}).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(res)))
                    self.end_headers()
                    self.wfile.write(res)
                    return
                self.send_response(404)
                self.end_headers()

        srv = ThreadingHTTPServer(("127.0.0.1", 0), FakeAudioCppHandler)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        try:
            with tempfile.TemporaryDirectory() as tmp:
                tmp_path = Path(tmp)
                clip_wav = tmp_path / "clip.wav"
                with job._AudioCppServer(
                    binary=None,
                    work=tmp_path,
                    backend="cpu",
                    tts_model_path=tmp_path / "tts.gguf",
                    tts_family="omnivoice",
                    asr_model_path=tmp_path / "asr.gguf",
                    asr_family="parakeet_tdt",
                    port=srv.server_port,
                ) as client:
                    pcm, rate = client.synthesize(
                        "Крыса.",
                        instruct="female, young adult, high pitch",
                        lang_code="ru",
                        speed=1.08,
                        steps=32,
                        seed=7,
                    )
                    self.assertEqual(rate, 24000)
                    trimmed = job._trim_positive_tts_pcm(pcm, rate)
                    self.assertIsNotNone(trimmed)
                    job._write_pcm16_wav(trimmed, rate, clip_wav)
                    self.assertEqual(client.transcribe(clip_wav, lang_code="ru"), "Крыса")
                    # Second transcribe should remember multipart mode without retrying JSON.
                    self.assertEqual(client.transcribe(clip_wav, lang_code="ru"), "Крыса")
            self.assertEqual(len(seen_tts_payloads), 2)
            self.assertIn("speed", seen_tts_payloads[0])
            self.assertNotIn("speed", seen_tts_payloads[1])
            self.assertEqual(seen_tts_payloads[1]["instruct"], "female, young adult, high pitch")
            self.assertEqual(seen_tts_payloads[1]["options"]["language"], "ru")
            self.assertEqual(seen_tts_payloads[1]["options"]["num_inference_steps"], 32)
            self.assertEqual(seen_asr_modes, ["json", "multipart", "multipart"])
        finally:
            srv.shutdown()
            srv.server_close()

    def test_confusables_and_asr_matching(self):
        confs = job.generate_confusables("Командир", "ru", ["командировка", "Командир"])
        norm_confs = {job.normalize_transcript(c) for c in confs}
        self.assertIn("командировка", norm_confs)
        self.assertNotIn("командир", norm_confs)
        # Must not generate unstressed-vowel Russian akanie homophones.
        self.assertNotIn("камандир", norm_confs)
        self.assertNotIn("комондир", norm_confs)
        self.assertTrue(len(confs) >= 10)

        # Near-homophone diminutives/rhymes like 'маруська'/'мируся' must be filtered
        # out even when passed by the user, while ALL valid user confusables stay.
        marusya_confs = {
            job.normalize_transcript(c)
            for c in job.generate_confusables(
                "Маруся", "ru",
                ["маруська", "мируся", "маршрутка", "бабуся", "мороз", "морула", "мариус", "мороженое"]
                + [f"слово{i}" for i in range(80)],
            )
        }
        self.assertNotIn("маруська", marusya_confs)
        self.assertNotIn("мируся", marusya_confs)
        for must_keep in ("маршрутка", "бабуся", "мороз", "морула", "мариус", "мороженое", "мар"):
            self.assertIn(must_keep, marusya_confs)

        # Every advertised TTS language has localized confusable & everyday phrase pools.
        for lang_code in job.LANGUAGES:
            self.assertIn(lang_code, job.COMMON_CONFUSABLE_POOL)
            self.assertIn(lang_code, job.EVERYDAY_PHRASES)

        phrases = job.everyday_negatives("Таймер", "ru")
        for p in phrases:
            self.assertNotIn("таймер", job.normalize_transcript(p))

        self.assertTrue(job.asr_matches_word("Командир!", "Командир"))
        self.assertTrue(job.asr_matches_word("Commandir", "Командир"))
        self.assertTrue(job.asr_matches_word("Marusya", "Маруся"))
        self.assertTrue(job.asr_matches_word("Marussya", "Маруся"))
        self.assertFalse(job.asr_matches_word("Mirusya", "Маруся"))
        self.assertFalse(job.asr_matches_word("дом", "дам"))
        self.assertFalse(job.asr_matches_word("播放Alexa", "Alexa"))
        self.assertFalse(job.asr_matches_word("Alexa", "播放Alexa"))
        self.assertFalse(job.asr_matches_word("Маруся да", "Маруся"))
        self.assertFalse(job.asr_matches_word("Маруся ну", "Маруся"))
        self.assertFalse(job.asr_matches_word("Маруся я", "Маруся"))
        self.assertFalse(job.asr_matches_word("Мируся", "Маруся"))
        self.assertFalse(job.asr_matches_word("Марусь", "Маруся"))
        self.assertFalse(job.asr_matches_word("Маруся, привет", "Маруся"))
        self.assertFalse(job.asr_matches_word("Маруся Маруся", "Маруся"))
        self.assertFalse(job.asr_matches_word("включи свет на кухне", "Командир"))
        self.assertFalse(job.asr_matches_word("", "Командир"))

        self.assertTrue(job.asr_contains_exact_word("эй командир привет", "Командир"))
        self.assertTrue(job.asr_contains_exact_word("Commandir", "Командир"))
        self.assertTrue(job.asr_contains_exact_word("привет Commandir сегодня", "Командир"))
        self.assertTrue(job.asr_contains_exact_word("Marussya", "Маруся"))
        self.assertTrue(job.asr_contains_exact_word("播放Alexa", "Alexa"))
        self.assertTrue(job.asr_contains_exact_word("Alexaを起動", "Alexa"))
        self.assertTrue(job.asr_contains_exact_word("hello Li", "Ли"))
        self.assertTrue(fetcher._text_matches_excluded("播放Alexa", ["Alexa"]))
        self.assertTrue(fetcher._text_matches_excluded("Alexaを起動", ["Alexa"]))
        self.assertTrue(fetcher._text_matches_excluded("hello Li", ["Ли"]))
        self.assertTrue(fetcher._text_matches_excluded("привет Commandir", ["Командир"]))
        self.assertNotIn(
            "привет commandir",
            {job.normalize_transcript(c) for c in job.generate_confusables("Командир", "ru", ["привет Commandir"])},
        )
        self.assertNotIn(
            "hello li",
            {job.normalize_transcript(c) for c in job.generate_confusables("Ли", "ru", ["hello Li"])},
        )
        self.assertFalse(job.asr_contains_exact_word("командировка завтра", "Командир"))

        # Negative ASR collision check must catch TTS clips garbled into wakeword near-homophones
        # while keeping faithful pronunciations of legitimate confusables.
        self.assertTrue(job.asr_negative_collides_with_word("Крися.", "Крыса", "риса"))
        self.assertTrue(job.asr_negative_collides_with_word("Крисо!", "Крыса", "к рису"))
        self.assertTrue(job.asr_negative_collides_with_word("Крису.", "Крыса", "к рису"))
        self.assertTrue(job.asr_negative_collides_with_word("Крысь.", "Крыса", "грызть"))
        self.assertTrue(job.asr_negative_collides_with_word("Ох, Криса...", "Крыса", "как риса"))
        self.assertFalse(job.asr_negative_collides_with_word("Кресло.", "Крыса", "кресло"))
        self.assertFalse(job.asr_negative_collides_with_word("На крыше лежит снег.", "Крыса", "На крыше лежит снег"))
        self.assertFalse(job.asr_negative_collides_with_word("Риса!", "Крыса", "риса"))

        # Short 5-letter words with a user confusable list must not inject unpronounceable 3-letter fragments.
        krysa_confs = {job.normalize_transcript(c) for c in job.generate_confusables("Крыса", "ru", ["кресло", "риса"])}
        self.assertNotIn("кры", krysa_confs)
        self.assertNotIn("ыса", krysa_confs)
        self.assertNotIn("тныса", krysa_confs)
        self.assertIn("кресло", krysa_confs)

        # Short unsegmented CJK and agglutinative Hangul wakewords must be excluded everywhere.
        zh_phrases = job.everyday_negatives("音乐", "zh")
        self.assertFalse(any("音乐" in p for p in zh_phrases))
        self.assertTrue(job.asr_contains_exact_word("播放音乐", "音乐"))
        self.assertTrue(fetcher._text_matches_excluded("播放音乐", ["音乐"]))

        ko_phrases = job.everyday_negatives("날씨", "ko")
        self.assertFalse(any("날씨" in p for p in ko_phrases))
        self.assertTrue(job.asr_contains_exact_word("오늘 날씨가 어때", "날씨"))
        self.assertTrue(fetcher._text_matches_excluded("오늘 날씨가 어때", ["날씨"]))

        # LibriSpeech fallback grouping must extract speaker ID, not chapter ID.
        self.assertEqual(
            job._stream_group_key({"id": "ls-test-clean-61-61-70968-0000", "source_id": "librispeech"}),
            job._stream_group_key({"id": "ls-test-clean-61-61-70970-0000", "source_id": "librispeech"}),
        )

    def test_room_floor_padding_replaces_digital_silence(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            src = root / "speech.wav"
            dst = root / "padded.wav"
            dst_pink = root / "padded-pink.wav"
            write_clip(src, seed=1, amp=8000, frames=8000)
            rng_room = random.Random(42)
            room_clip = [rng_room.randrange(-2000, 2000) for _ in range(16000)]
            meta = job._mix_room_floor_wav(
                src, dst, [("room0.wav", room_clip)], random.Random(7), lead_samples=4000, tail_samples=4000
            )
            self.assertEqual(meta["floor_source"], "room0.wav")
            samples = job._read_pcm16_wav(dst)
            self.assertEqual(len(samples), 16000)
            self.assertGreater(sum(1 for v in samples[:4000] if v != 0), 3500)
            self.assertGreater(sum(1 for v in samples[12000:] if v != 0), 3500)

            # Without disjoint room clips, falls back to synthetic pink floor (not digital zeros).
            meta_pink = job._mix_room_floor_wav(
                src, dst_pink, [], random.Random(8), lead_samples=4000, tail_samples=4000
            )
            self.assertEqual(meta_pink["floor_source"], "synthetic-pink")
            pink_samples = job._read_pcm16_wav(dst_pink)
            self.assertGreater(sum(1 for v in pink_samples[:4000] if v != 0), 3500)

            # Stationary room-floor filter must accept steady noise and reject impulsive door-slam spikes.
            steady_wav = root / "steady.wav"
            write_clip(steady_wav, seed=55, amp=2000, frames=32000)
            self.assertTrue(job._is_stationary_room_floor(steady_wav))
            impulsive_wav = root / "impulsive.wav"
            impulsive_pcm = [15 if i % 2 == 0 else -15 for i in range(32000)]
            for i in range(16000, 18400):
                impulsive_pcm[i] = 15000 if i % 2 == 0 else -15000
            with wave.open(str(impulsive_wav), "wb") as wav:
                wav.setparams((1, 2, 16000, 0, "NONE", "not compressed"))
                wav.writeframes(struct.pack(f"<{len(impulsive_pcm)}h", *impulsive_pcm))
            self.assertFalse(job._is_stationary_room_floor(impulsive_wav))

            # reserve_synth_floor_noise must prefer steady ambient IDs over impulsive door/typing clips.
            floor_candidates = [
                {"id": "ms-snsd-shuttingdoor-1", "kind": "noise", "split": "train", "path": "door.wav"},
                {"id": "ms-snsd-typing-1", "kind": "noise", "split": "train", "path": "typing.wav"},
                {"id": "ms-snsd-airconditioner-1", "kind": "noise", "split": "train", "path": "ac.wav"},
                {"id": "ms-snsd-vacuumcleaner-1", "kind": "noise", "split": "train", "path": "vac.wav"},
            ]
            picked_floors = {s["id"] for s in job.reserve_synth_floor_noise(floor_candidates, set(), seed=1)}
            self.assertEqual(picked_floors, {"ms-snsd-airconditioner-1", "ms-snsd-vacuumcleaner-1"})

            # Positive RMS envelope check must accept a clean single word with a brief consonant dip,
            # reject two-burst/detached-exhale takes (even when faint 12% breath frames bridge the gap),
            # and allow moderate inter-word pauses when multi_word=True.
            clean_word = [0.01] * 10 + [0.8] * 25 + [0.15] * 4 + [0.9] * 25 + [0.01] * 10
            self.assertEqual(job._find_positive_active_span(clean_word, multi_word=False), (10, 63))
            # Soft 15% onset consonant and unstressed 15% final vowel must both be preserved.
            unstressed_tail = [0.01] * 10 + [0.15] * 3 + [0.9] * 35 + [0.15] * 6 + [0.01] * 10
            self.assertEqual(job._find_positive_active_span(unstressed_tail, multi_word=False), (10, 53))
            detached_exhale = (
                [0.01] * 10 + [0.9] * 45 + [0.05] * 7 + [0.14] * 4 + [0.05] * 6 + [0.5] * 20 + [0.01] * 10
            )
            self.assertIsNone(job._find_positive_active_span(detached_exhale, multi_word=False))
            multi_word_pause = [0.01] * 10 + [0.8] * 25 + [0.04] * 14 + [0.9] * 30 + [0.01] * 10
            self.assertIsNone(job._find_positive_active_span(multi_word_pause, multi_word=False))
            self.assertIsNotNone(job._find_positive_active_span(multi_word_pause, multi_word=True))

            # Adaptive duration bounds around a 600 ms median must exclude clipped (280 ms)
            # and drawn-out/two-burst (940/1270 ms) outliers.
            lo_ms, hi_ms = job._positive_duration_bounds_ms([450, 500, 550, 580, 600, 600, 620, 650, 700, 940, 1270])
            self.assertEqual((lo_ms, hi_ms), (330, 870))

    def test_failure_diagnostics_and_model_validation(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            work = root / "work"
            (work / "words").mkdir(parents=True)
            (work / "false").mkdir(parents=True)
            write_clip(work / "words" / "0030_word.wav", seed=1, frames=16000)
            write_clip(work / "false" / "synth-conf-0068-moroz.wav", seed=2, frames=16000)
            out = root / "run-out"
            # Pre-existing <output>-failed must NEVER be deleted or overwritten.
            preexisting = root / "run-out-failed"
            preexisting.mkdir()
            sentinel = preexisting / "keep.txt"
            sentinel.write_text("unrelated user data", encoding="utf-8")
            log = (
                "waketrain: failing word #31 (0030_word.wav): missed\n"
                "waketrain: failing false_activation #69 (synth-conf-0068-moroz.wav): fired\n"
            )
            args = argparse.Namespace(word="Маруся", language="ru", model_id="word.marusya", seed=1, candidate_seeds=5)
            diag = job._save_failure_diagnostics(out, work, log, {"takes": []}, [], args)
            self.assertNotEqual(diag, preexisting)
            self.assertEqual(sentinel.read_text(encoding="utf-8"), "unrelated user data")
            self.assertFalse(out.exists())
            self.assertTrue((diag / "waketrain.log").is_file())
            self.assertTrue((diag / "synthesis-receipt.json").is_file())
            self.assertTrue((diag / "failing-wavs" / "0030_word.wav").is_file())
            self.assertTrue((diag / "failing-wavs" / "synth-conf-0068-moroz.wav").is_file())

            # Validate full Classifier.Validate schema + receipt digest + provenance.
            art_dir = root / "artifact"
            art_dir.mkdir()
            valid_model = {
                "version": 3,
                "id": "word.marusya",
                "threshold": 0.65,
                "context_frames": 16,
                "embedding_dim": 96,
                "projection": 24,
                "hidden": 24,
                "w1": [0.0] * (24 * 96),
                "b1": [0.0] * 24,
                "w2": [0.0] * (24 * 16 * 24),
                "b2": [0.0] * 24,
                "w3": [0.0] * 24,
                "b3": 0.0,
            }
            model_path = art_dir / "word.marusya.json"
            model_path.write_text(json.dumps(valid_model), encoding="utf-8")
            receipt_path = art_dir / "training-receipt.json"
            receipt_path.write_text(json.dumps({
                "model_id": "word.marusya",
                "model_sha256": job.corpus.sha256_file(model_path),
            }), encoding="utf-8")
            with gzip.open(art_dir / "negatives.provenance.json.gz", "wt", encoding="utf-8") as fh:
                json.dump({"streams": []}, fh)
            job._validate_downloaded_artifacts(art_dir, "word.marusya")

            # Gzip-bomb provenance exceeding MAX_PROVENANCE_UNCOMPRESSED_BYTES must be rejected before JSON parsing.
            bomb_dir = root / "prov-bomb"
            bomb_dir.mkdir()
            shutil.copy2(model_path, bomb_dir / model_path.name)
            shutil.copy2(receipt_path, bomb_dir / receipt_path.name)
            with gzip.open(bomb_dir / "negatives.provenance.json.gz", "wb", compresslevel=1) as fh:
                fh.write(b'{"streams":[')
                pad = b" " * (1 << 20)
                for _ in range((job.MAX_PROVENANCE_UNCOMPRESSED_BYTES // (1 << 20)) + 1):
                    fh.write(pad)
                fh.write(b"]}")
            with self.assertRaisesRegex(job.VastError, "decompressed bytes"):
                job._validate_downloaded_artifacts(bomb_dir, "word.marusya")

            # A weight outside Go float32 range (e.g. 1e100) must be rejected.
            overflow_dir = root / "overflow"
            overflow_dir.mkdir()
            bad_f32 = dict(valid_model)
            bad_f32["b3"] = 1e100
            overflow_model = overflow_dir / "word.marusya.json"
            overflow_model.write_text(json.dumps(bad_f32), encoding="utf-8")
            (overflow_dir / "training-receipt.json").write_text(json.dumps({
                "model_id": "word.marusya",
                "model_sha256": job.corpus.sha256_file(overflow_model),
            }), encoding="utf-8")
            with gzip.open(overflow_dir / "negatives.provenance.json.gz", "wt", encoding="utf-8") as fh:
                json.dump({"streams": []}, fh)
            with self.assertRaises(job.VastError):
                job._validate_downloaded_artifacts(overflow_dir, "word.marusya")

            # Float JSON values for integer Go fields (version=3.0 / context_frames=16.0) must be rejected.
            for bad_field, bad_val in (("version", 3.0), ("context_frames", 16.0), ("trained", ["not-a-dict"])):
                bad_dir = root / f"bad-{bad_field}"
                bad_dir.mkdir()
                bad_doc = dict(valid_model)
                bad_doc[bad_field] = bad_val
                bad_model_p = bad_dir / "word.marusya.json"
                bad_model_p.write_text(json.dumps(bad_doc), encoding="utf-8")
                (bad_dir / "training-receipt.json").write_text(json.dumps({
                    "model_id": "word.marusya",
                    "model_sha256": job.corpus.sha256_file(bad_model_p),
                }), encoding="utf-8")
                with gzip.open(bad_dir / "negatives.provenance.json.gz", "wt", encoding="utf-8") as fh:
                    json.dump({"streams": []}, fh)
                with self.assertRaises(job.VastError):
                    job._validate_downloaded_artifacts(bad_dir, "word.marusya")

            # A 3-field stub JSON must be rejected.
            stub_dir = root / "stub"
            stub_dir.mkdir()
            (stub_dir / "word.marusya.json").write_text(
                json.dumps({"version": 3, "id": "word.marusya", "threshold": 0.65}), encoding="utf-8"
            )
            with self.assertRaises(job.VastError):
                job._validate_downloaded_artifacts(stub_dir, "word.marusya")

            # Reserved model IDs must be rejected by CLI parser.
            with self.assertRaises(SystemExit) as exc:
                job.main(["--local", "--word", "test", "--model-id", "training-receipt", "--language", "en"])
            self.assertEqual(exc.exception.code, 2)

            # Download watchdog must promptly abort a stalled SSH stream.
            t0 = time.monotonic()
            with self.assertRaises(subprocess.TimeoutExpired):
                job._download_remote_dir(
                    [sys.executable, "-c", "import time; time.sleep(5)"],
                    "/unused",
                    root / "dl-out",
                    timeout=0.15,
                )
            self.assertLess(time.monotonic() - t0, 1.5)

            # SIGINT during _download_remote_dir must kill/reap the subprocess and remove staging.
            import signal as _signal

            pid_file = root / "dl-child.pid"
            child_script = (
                "import os, pathlib, time; "
                f"p = pathlib.Path({str(pid_file)!r}); "
                "tmp = p.with_suffix('.tmp'); "
                "tmp.write_text(str(os.getpid())); "
                "tmp.rename(p); "
                "time.sleep(30)"
            )
            dl_target = root / "dl-interrupt-out"
            staging_seen = False
            stop_watcher = threading.Event()

            def _wait_and_sigint() -> None:
                nonlocal staging_seen
                deadline = time.monotonic() + 5.0
                while time.monotonic() < deadline and not stop_watcher.is_set():
                    if pid_file.is_file():
                        staging_seen = bool(list(root.glob(".wakeword-dl-*")))
                        os.kill(os.getpid(), _signal.SIGINT)
                        return
                    time.sleep(0.01)

            watcher = threading.Thread(target=_wait_and_sigint, daemon=True)
            watcher.start()
            try:
                with self.assertRaises(KeyboardInterrupt):
                    job._download_remote_dir(
                        [sys.executable, "-c", child_script],
                        "/unused",
                        dl_target,
                        timeout=10.0,
                    )
            finally:
                stop_watcher.set()
                watcher.join(timeout=2.0)
            self.assertTrue(staging_seen, "expected active .wakeword-dl-* staging directory before SIGINT")
            self.assertEqual(list(root.glob(".wakeword-dl-*")), [])
            self.assertTrue(pid_file.is_file(), "child process must have written its PID before SIGINT")
            child_pid = int(pid_file.read_text(encoding="utf-8").strip())
            with self.assertRaises(ProcessLookupError):
                os.kill(child_pid, 0)

            # Oversized GNU long-name tar metadata must be rejected by the decompressed stream cap.
            meta_tar_gz = root / "longname-bomb.tar.gz"
            with tarfile.open(meta_tar_gz, mode="w:gz", format=tarfile.GNU_FORMAT) as tf:
                ti = tarfile.TarInfo(name="a/" * 100000 + "x.txt")
                ti.size = 2
                tf.addfile(ti, io.BytesIO(b"ok"))
            self.assertLess(meta_tar_gz.stat().st_size, 4096)
            with self.assertRaisesRegex(job.VastError, "decompressed bytes"):
                job._download_remote_dir(
                    [sys.executable, "-c", f"import sys; sys.stdout.buffer.write(open({str(meta_tar_gz)!r}, 'rb').read())"],
                    "/unused",
                    root / "dl-meta-bomb",
                    max_bytes=4096,
                    max_members=1,
                    timeout=5.0,
                )
            self.assertEqual(list(root.glob(".wakeword-dl-*")), [])

            # Transient SSH exit 255 must retry and succeed once the connection recovers.
            good_tar_gz = root / "good.tar.gz"
            with tarfile.open(good_tar_gz, mode="w:gz") as tf:
                ti = tarfile.TarInfo(name="ok.txt")
                ti.size = 5
                tf.addfile(ti, io.BytesIO(b"hello"))
            attempt_file = root / "dl-attempts.txt"
            flaky_script = (
                f"import pathlib, sys; p = pathlib.Path({str(attempt_file)!r}); "
                "n = int(p.read_text()) + 1 if p.exists() else 1; p.write_text(str(n)); "
                "sys.exit(255) if n == 1 else sys.stdout.buffer.write(open("
                f"{str(good_tar_gz)!r}, 'rb').read())"
            )
            orig_dl_sleep = job.time.sleep
            job.time.sleep = lambda _s: None
            try:
                extracted_ok = job._download_remote_dir(
                    [sys.executable, "-c", flaky_script],
                    "/unused",
                    root / "dl-retry-ok",
                    timeout=10.0,
                    retries=3,
                )
                try:
                    self.assertEqual((extracted_ok / "ok.txt").read_text(encoding="utf-8"), "hello")
                    self.assertEqual(attempt_file.read_text(encoding="utf-8"), "2")
                finally:
                    shutil.rmtree(extracted_ok.parent, ignore_errors=True)
            finally:
                job.time.sleep = orig_dl_sleep
            self.assertEqual(list(root.glob(".wakeword-dl-*")), [])

    def test_corpus_transcript_filtering_and_relative_merge(self):
        self.assertTrue(fetcher._text_matches_excluded("Эй, командир, включи свет", ["Командир"]))
        self.assertFalse(fetcher._text_matches_excluded("На кухне закипел чайник", ["Командир"]))
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            sub = root / "media"
            sub.mkdir()
            clip = sub / "noise.wav"
            write_clip(clip, seed=3, frames=16000)
            m1 = sub / "m1.json"
            m1.write_text(json.dumps({
                "version": 1,
                "sources": [{"id": "s1", "url": "https://example.test", "license": "CC0-1.0"}],
                "streams": [{"id": "n1", "source_id": "s1", "path": "noise.wav", "kind": "noise", "split": "train"}],
            }), encoding="utf-8")
            merged = root / "merged.json"
            doc = fetcher.merge_manifests([m1], merged)
            self.assertEqual(Path(doc["streams"][0]["path"]), clip.resolve())

            tsv = root / "dev.tsv"
            tsv.write_text(
                "1\tclip1.wav\tПривет командир\tпривет командир\n"
                "2\tclip2.wav\tПросто фраза\tпросто фраза\n"
                "3\tclip3.wav\tПросто фраза!\tпросто фраза\n",
                encoding="utf-8",
            )
            trans, groups = fetcher.load_fleurs_metadata(tsv, root)
            self.assertIn("командир", trans["clip1.wav"].lower())
            self.assertNotIn("командир", trans["clip2.wav"].lower())
            # Different utterance IDs sharing identical normalized text must share one group.
            self.assertEqual(groups["clip2.wav"], groups["clip3.wav"])

            # Extra FLEURS test split routed strictly into train must exclude dev sentences and wakeword hits.
            fleurs_dir = root / "fleurs_test"
            fleurs_dir.mkdir()
            for fname, seed in (("t1.wav", 11), ("t2.wav", 12), ("t3.wav", 13)):
                write_clip(fleurs_dir / fname, seed=seed, frames=32000)
            test_tsv = fleurs_dir / "test.tsv"
            test_tsv.write_text(
                "10\tt1.wav\tПросто фраза\tпросто фраза\n"
                "11\tt2.wav\tПривет командир\tпривет командир\n"
                "12\tt3.wav\tСегодня хорошая погода\tсегодня хорошая погода\n",
                encoding="utf-8",
            )
            fleurs_out = root / "fleurs-test-train.json"
            fdoc = fetcher.fleurs_manifest(argparse.Namespace(
                root=str(fleurs_dir),
                out=str(fleurs_out),
                language="ru",
                fleurs_split="test",
                split_override="train",
                exclude_sentences={fetcher._normalize_text("Просто фраза")},
                tsv=str(test_tsv),
                ffprobe="ffprobe",
                max_seconds_per_split=600.0,
                max_streams=10,
                min_duration=0.8,
                exclude_text=["Командир"],
            ))
            self.assertEqual(len(fdoc["streams"]), 1)
            self.assertEqual(fdoc["streams"][0]["id"], "fleurs-ru-test-t3")
            self.assertEqual(fdoc["streams"][0]["split"], "train")

            # Canonical PCM deduplication must catch identical audio with trailing zero bytes.
            train_wav = root / "train_dup.wav"
            test_wav = root / "test_dup.wav"
            tune_wav = root / "tune_uniq.wav"
            write_clip(train_wav, seed=41, frames=32000)
            test_wav.write_bytes(train_wav.read_bytes() + b"\x00\x00")
            write_clip(tune_wav, seed=42, frames=32000)
            self.assertNotEqual(job.corpus.sha256_file(train_wav), job.corpus.sha256_file(test_wav))
            self.assertEqual(job.corpus.pcm_sha256_wav(train_wav), job.corpus.pcm_sha256_wav(test_wav))
            dup_manifest = {
                "version": 1,
                "sources": [{"id": "s1", "url": "https://example.test", "license": "CC0-1.0"}],
                "streams": [
                    {"id": "n-train", "source_id": "s1", "path": train_wav.name, "kind": "noise", "split": "train"},
                    {"id": "n-tune", "source_id": "s1", "path": tune_wav.name, "kind": "noise", "split": "tune"},
                    {"id": "n-test", "source_id": "s1", "path": test_wav.name, "kind": "noise", "split": "test"},
                ],
            }
            sources, streams, _ = job.corpus.validate_manifest(dup_manifest, root)
            with self.assertRaisesRegex(job.corpus.CorpusError, "duplicates decoded PCM"):
                job.corpus.build_resolved_manifest(dup_manifest, sources, streams, root / "dedup-work", "ffmpeg", True)

            # Fast header-based probe_duration must read WAV and FLAC headers without spawning ffprobe.
            self.assertAlmostEqual(fetcher.probe_duration(train_wav, "/nonexistent/ffprobe"), 2.0, places=3)
            flac_path = root / "sample.flac"
            # Minimal valid 42-byte FLAC STREAMINFO header: 16000 Hz, 1 ch, 16-bit, 40000 samples (2.5 s).
            packed_sr_ns = (16000 << 44) | (0 << 41) | (15 << 36) | 40000
            streaminfo = b"\x00" * 10 + struct.pack(">Q", packed_sr_ns) + b"\x00" * 16
            flac_path.write_bytes(b"fLaC" + bytes([0x80, 0x00, 0x00, 34]) + streaminfo)
            self.assertAlmostEqual(fetcher.probe_duration(flac_path, "/nonexistent/ffprobe"), 2.5, places=3)

    def test_parallel_download_many_runs_concurrently(self):
        in_flight = 0
        max_in_flight = 0
        lock = threading.Lock()
        barrier = threading.Barrier(3, timeout=3.0)

        delete_attempts = {"996": 0, "997": 0, "998": 0, "999": 0}

        ranged_payload = bytes((i * 31) & 0xFF for i in range(65536))
        range_requests = 0

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                return

            def do_GET(self):
                nonlocal in_flight, max_in_flight, range_requests
                with lock:
                    in_flight += 1
                    max_in_flight = max(max_in_flight, in_flight)
                try:
                    if self.path == "/truncated":
                        self.send_response(200)
                        self.send_header("Content-Length", "100")
                        self.end_headers()
                        self.wfile.write(b"short")
                        return
                    if self.path == "/slow":
                        self.send_response(200)
                        self.send_header("Content-Length", "4096")
                        self.end_headers()
                        for _ in range(32):
                            try:
                                self.wfile.write(b"x" * 128)
                                self.wfile.flush()
                            except OSError:
                                return
                            time.sleep(0.03)
                        return
                    if self.path == "/ranged":
                        rng_hdr = self.headers.get("Range")
                        if rng_hdr and rng_hdr.startswith("bytes="):
                            with lock:
                                range_requests += 1
                            lo_s, hi_s = rng_hdr[6:].split("-", 1)
                            lo, hi = int(lo_s), int(hi_s)
                            part = ranged_payload[lo : hi + 1]
                            self.send_response(206)
                            self.send_header("Content-Range", f"bytes {lo}-{hi}/{len(ranged_payload)}")
                            self.send_header("Content-Length", str(len(part)))
                            self.end_headers()
                            self.wfile.write(part)
                            return
                        self.send_response(200)
                        self.send_header("Content-Length", str(len(ranged_payload)))
                        self.end_headers()
                        self.wfile.write(ranged_payload)
                        return
                    if self.path.startswith("/barrier/"):
                        barrier.wait()
                    body = f"payload:{self.path}".encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                finally:
                    with lock:
                        in_flight -= 1

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            with tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                base = f"http://127.0.0.1:{server.server_port}"
                jobs = [(f"{base}/barrier/{i}", root / f"asset-{i}.bin") for i in range(3)]
                fetcher.download_many(jobs, force=True, max_workers=4)
                self.assertGreaterEqual(max_in_flight, 3)
                for i, (_, dest) in enumerate(jobs):
                    self.assertEqual(dest.read_text(encoding="utf-8"), f"payload:/barrier/{i}")
                trunc_dest = root / "trunc.bin"
                with self.assertRaises(IOError):
                    fetcher.download(f"{base}/truncated", trunc_dest, force=True, retries=1)
                self.assertFalse(trunc_dest.exists())

                # Multi-connection ranged download must reassemble bytes identically.
                orig_min = fetcher.RANGED_DOWNLOAD_MIN_BYTES
                fetcher.RANGED_DOWNLOAD_MIN_BYTES = 1024
                try:
                    ranged_dest = root / "ranged.bin"
                    fetcher.download(f"{base}/ranged", ranged_dest, force=True, connections=4)
                    self.assertEqual(ranged_dest.read_bytes(), ranged_payload)
                    self.assertGreaterEqual(range_requests, 5)  # 1 probe + 4 ranges

                    # Slow primary mirror must abort quickly and fail over to the fast mirror.
                    mirror_dest = root / "mirror.bin"
                    fetcher.download_with_mirrors(
                        [f"{base}/slow", f"{base}/ranged"],
                        mirror_dest,
                        force=True,
                        connections=4,
                        min_speed_bps=256 * 1024,
                        min_speed_grace_s=0.10,
                    )
                    self.assertEqual(mirror_dest.read_bytes(), ranged_payload)
                finally:
                    fetcher.RANGED_DOWNLOAD_MIN_BYTES = orig_min

                # Generated remote bootstrap script must be valid bash syntax.
                if shutil.which("bash"):
                    chk = subprocess.run(
                        ["bash", "-n"],
                        input=job._remote_bootstrap_script("/workspace/runs/test/src"),
                        text=True,
                        capture_output=True,
                    )
                    self.assertEqual(chk.returncode, 0, chk.stderr)
        finally:
            server.shutdown()
            server.server_close()

    def test_vast_client_lifecycle_over_mock_http(self):
        calls = []

        delete_attempts = {"996": 0, "997": 0, "998": 0, "999": 0}

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                return

            def _send(self, code, payload):
                raw = json.dumps(payload).encode("utf-8")
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length).decode("utf-8")) if length else {}
                calls.append(("POST", self.path, self.headers.get("Authorization"), body))
                if self.path == "/bundles/":
                    self._send(200, {"offers": [{"id": 101, "gpu_name": "RTX_4090", "dph_total": 0.35}]})
                elif self.path == "/instances/555/ssh/":
                    self._send(200, {"success": True})
                else:
                    self._send(404, {"error": "not found"})

            def do_PUT(self):
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length).decode("utf-8")) if length else {}
                calls.append(("PUT", self.path, self.headers.get("Authorization"), body))
                if self.path == "/asks/101/":
                    self._send(200, {"new_contract": 555})
                elif self.path == "/asks/102/":
                    self._send(200, None)
                elif self.path == "/asks/103/":
                    self._send(200, {"new_contract": "abc"})
                elif self.path == "/asks/104/":
                    self._send(200, {"new_contract": 555.9})
                elif self.path == "/asks/105/":
                    # Truncated 502 error body (simulates IncompleteRead inside HTTPError.read()).
                    self.send_response(502)
                    self.send_header("Content-Length", "100")
                    self.end_headers()
                    self.wfile.write(b"partial")
                else:
                    self._send(410, {"error": "offer gone"})

            def do_GET(self):
                calls.append(("GET", self.path, self.headers.get("Authorization"), None))
                if self.path == "/instances/555/":
                    self._send(200, {"instances": {"id": 555, "actual_status": "running", "ssh_host": "ssh1.vast.ai", "ssh_port": 22222}})
                elif self.path == "/instances/777/":
                    self._send(200, {"instances": {"id": 778, "actual_status": "running", "ssh_host": "wrong.vast.ai", "ssh_port": 22}})
                elif self.path == "/instances/888/":
                    self._send(200, {"instances": [{"id": 888.9, "actual_status": "running"}]})
                elif self.path == "/instances/":
                    self._send(200, {"success": False, "instances": []})
                else:
                    self._send(404, {"error": "not found"})

            def do_DELETE(self):
                calls.append(("DELETE", self.path, self.headers.get("Authorization"), None))
                if self.path == "/instances/999/":
                    delete_attempts["999"] += 1
                    self._send(200, {"success": False, "msg": "busy"})
                elif self.path == "/instances/998/":
                    delete_attempts["998"] += 1
                    self._send(200, {"success": delete_attempts["998"] >= 2})
                elif self.path == "/instances/997/":
                    delete_attempts["997"] += 1
                    self._send(202, {"success": True})
                elif self.path == "/instances/996/":
                    delete_attempts["996"] += 1
                    self._send(404, {"error": "not found"})
                else:
                    self._send(200, {"success": True})

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = job.VastClient("secret-token", base_url=f"http://127.0.0.1:{server.server_port}")
            offers = client.search_offers(min_vram_gb=20, disk_gb=40, max_price=0.8)
            self.assertEqual(len(offers), 1)
            self.assertEqual(calls[0][3].get("allocated_storage"), 40.0)
            self.assertEqual(calls[0][3].get("compute_cap"), {"gte": 750, "lte": 900})
            self.assertEqual(calls[0][3].get("reliability2"), {"gte": 0.95})
            self.assertEqual(calls[0][3].get("order"), [["dlperf", "desc"]])
            inst_id = client.create_instance(101, image="pytorch/pytorch:latest", disk_gb=40, label="test")
            self.assertEqual(inst_id, 555)
            client.attach_ssh_key(inst_id, "ssh-ed25519 AAAA test@host")
            info = client.get_instance(inst_id)
            self.assertEqual(info["ssh_host"], "ssh1.vast.ai")
            self.assertEqual(info["ssh_port"], 22222)
            client.destroy_instance(inst_id)
            # Explicit --gpu override must omit the default compute_cap filter.
            client.search_offers(min_vram_gb=20, disk_gb=40, max_price=0.8, gpu_name="Tesla_P40")
            self.assertNotIn("compute_cap", calls[-1][3])
            self.assertEqual(calls[-1][3].get("gpu_name"), {"eq": "Tesla_P40"})
            # Non-object JSON ('null'), non-integer/float contract IDs, and truncated HTTP errors must raise VastError.
            with self.assertRaises(job.VastError):
                client.create_instance(102, image="pytorch/pytorch:latest", disk_gb=40, label="bad-null")
            with self.assertRaises(job.VastError):
                client.create_instance(103, image="pytorch/pytorch:latest", disk_gb=40, label="bad-id")
            with self.assertRaises(job.VastError):
                client.create_instance(104, image="pytorch/pytorch:latest", disk_gb=40, label="bad-float")
            with self.assertRaises(job.VastHTTPError) as http_exc:
                client.create_instance(105, image="pytorch/pytorch:latest", disk_gb=40, label="truncated-502")
            self.assertEqual(http_exc.exception.status_code, 502)
            # Mismatched or float instance IDs from get_instance must be rejected.
            with self.assertRaises(job.VastError):
                client.get_instance(777)
            with self.assertRaises(job.VastError):
                client.get_instance(888)
            # destroy_instance must reject HTTP 200 {"success": false}, HTTP 202, and 404 + failed list_instances.
            with self.assertRaises(job.VastError):
                client.destroy_instance(999, retry_delay_s=0.0)
            self.assertEqual(delete_attempts["999"], 3)
            with self.assertRaises(job.VastError):
                client.destroy_instance(997, retry_delay_s=0.0)
            self.assertEqual(delete_attempts["997"], 3)
            with self.assertRaises(job.VastError):
                client.destroy_instance(996, retry_delay_s=0.0)
            self.assertEqual(delete_attempts["996"], 3)
            client.destroy_instance(998, retry_delay_s=0.0)
            self.assertEqual(delete_attempts["998"], 2)

            # Non-finite float CLI resource bounds must be rejected.
            for bad_argv in (
                ["--word", "test", "--max-price", "nan"],
                ["--word", "test", "--max-runtime-minutes", "inf"],
                ["--word", "test", "--min-vram-gb", "nan"],
            ):
                with self.assertRaises(SystemExit) as exc:
                    job.main(bad_argv)
                self.assertEqual(exc.exception.code, 2)

            # Offer filtering must enforce positive integer IDs and finite positive prices <= max_price.
            filtered = job._select_valid_offers(
                [
                    {"id": 201, "dph_total": 9.99},
                    {"id": 202, "dph_total": 0.0},
                    {"id": 203, "dph_total": -0.5},
                    {"id": 204, "dph_total": float("nan")},
                    {"id": 205, "dph_total": True},
                    {"id": 206},
                    {"id": 207.5, "dph_total": 0.25},
                    {"id": 208, "dph_total": 0.75},
                    {"id": 209, "dph_total": 0.40},
                ],
                max_price=0.80,
            )
            self.assertEqual([(oid, dph) for oid, dph, _ in filtered], [(209, 0.40), (208, 0.75)])

            # Candidate ordering must put the highest-compute distinct host first, shuffle
            # the remaining top fallback pool randomly, and keep duplicate physical hosts last.
            pool_raw = job._select_valid_offers(
                [
                    {"id": 301, "dph_total": 0.65, "machine_id": 10, "dlperf": 120.0, "cpu_cores_effective": 16},
                    {"id": 302, "dph_total": 0.60, "machine_id": 10, "dlperf": 110.0, "cpu_cores_effective": 16},  # duplicate physical host
                    {"id": 303, "dph_total": 0.45, "machine_id": 20, "dlperf": 95.0, "cpu_cores_effective": 12},
                    {"id": 304, "dph_total": 0.40, "machine_id": 30, "dlperf": 85.0, "cpu_cores_effective": 8},
                    {"id": 305, "dph_total": 0.35, "machine_id": 40, "dlperf": 75.0, "cpu_cores_effective": 8},
                    {"id": 306, "dph_total": 0.25, "machine_id": 50, "dlperf": 40.0, "cpu_cores_effective": 4},  # outside top-4 pool
                ],
                max_price=0.80,
            )
            chosen_a = [oid for oid, _, _ in job._choose_offer_candidates(pool_raw, pool_size=4, rng=random.Random(1))]
            chosen_b = [oid for oid, _, _ in job._choose_offer_candidates(pool_raw, pool_size=4, rng=random.Random(4))]
            # Best compute host (301) is ALWAYS tried first; fallback pool (303, 304, 305) is randomized;
            # lower-compute host (306) follows; duplicate host (302) is last.
            self.assertEqual(chosen_a[0], 301)
            self.assertEqual(chosen_b[0], 301)
            self.assertEqual(set(chosen_a[1:4]), {303, 304, 305})
            self.assertEqual(chosen_a[4:], [306, 302])
            self.assertEqual(set(chosen_b[1:4]), {303, 304, 305})
            self.assertNotEqual(chosen_a[1:4], chosen_b[1:4])
        finally:
            server.shutdown()
            server.server_close()

        self.assertEqual([c[0] for c in calls[:5]], ["POST", "PUT", "POST", "GET", "DELETE"])
        for _, _, auth, _ in calls:
            self.assertEqual(auth, "Bearer secret-token")

        # Broken stderr pipe must not prevent instance destruction in run_on_vast finally,
        # and interrupted creation with --keep-instance must still destroy over-budget reconciled instances.
        destroyed_ids: list[int] = []

        class BrokenStderr:
            def write(self, _s: str) -> int:
                raise BrokenPipeError("broken pipe")

            def flush(self) -> None:
                raise BrokenPipeError("broken pipe")

        class FakeClient:
            def __init__(
                self,
                *,
                create_mode: str = "ok",
                reconciled_id: int = 602,
                reconciled_price: object = 0.40,
                interrupt_first_list: bool = False,
                get_instance_price: object = None,
            ) -> None:
                self._create_mode = create_mode
                self._reconciled_id = reconciled_id
                self._reconciled_price = reconciled_price
                self._interrupt_first_list = interrupt_first_list
                self._get_instance_price = get_instance_price
                self._list_calls = 0
                self._last_label = ""

            def search_offers(self, **_kw):
                return [{"id": 301, "gpu_name": "RTX_4090", "dph_total": 0.40}]

            def create_instance(self, _offer_id: int, *, image: str, disk_gb: int, label: str) -> int:
                self._last_label = label
                if self._create_mode == "interrupt":
                    raise KeyboardInterrupt()
                if self._create_mode == "timeout":
                    raise job.VastError("timed out")
                return 601

            def list_instances(self):
                self._list_calls += 1
                if self._interrupt_first_list and self._list_calls == 1:
                    raise KeyboardInterrupt()
                return [{"id": self._reconciled_id, "label": self._last_label, "dph_total": self._reconciled_price}]

            def attach_ssh_key(self, _instance_id: int, _pub_key: str) -> None:
                raise job.VastError("stop right after creation")

            def get_instance(self, instance_id: int) -> dict:
                if self._get_instance_price is not None:
                    return {"id": instance_id, "dph_total": self._get_instance_price, "actual_status": "loading"}
                raise job.VastError("stop after attach")

            def destroy_instance(self, instance_id: int) -> None:
                destroyed_ids.append(instance_id)

        with tempfile.TemporaryDirectory() as temp:
            orig_client_cls = job.VastClient
            orig_stderr = sys.stderr
            orig_env = os.environ.get("VAST_API_KEY")
            os.environ["VAST_API_KEY"] = "test-token"
            try:
                # 1) Closed/broken stderr during failure cleanup must still destroy instance 601.
                job.VastClient = lambda *_a, **_kw: FakeClient(create_mode="ok")
                sys.stderr = BrokenStderr()
                rc = job.main(["--word", "test", "--language", "en", "--output", str(Path(temp) / "out-a"), "--max-price", "0.80"])
                sys.stderr = orig_stderr
                self.assertEqual(rc, 1)
                self.assertEqual(destroyed_ids, [601])

                # 2) Interrupted creation with --keep-instance reconciling an over-budget $2.00/hr
                #    instance under --max-price 0.80 must force destruction and exit 130.
                destroyed_ids.clear()
                job.VastClient = lambda *_a, **_kw: FakeClient(create_mode="interrupt", reconciled_id=602, reconciled_price=2.00)
                rc = job.main([
                    "--word", "test", "--language", "en", "--output", str(Path(temp) / "out-b"),
                    "--max-price", "0.80", "--keep-instance",
                ])
                self.assertEqual(rc, 130)
                self.assertEqual(destroyed_ids, [602])

                # 3) Interrupting reconciliation after a creation timeout must still recover and destroy 603.
                destroyed_ids.clear()
                job.VastClient = lambda *_a, **_kw: FakeClient(
                    create_mode="timeout", reconciled_id=603, reconciled_price=0.40, interrupt_first_list=True,
                )
                rc = job.main(["--word", "test", "--language", "en", "--output", str(Path(temp) / "out-c"), "--max-price", "0.80"])
                self.assertEqual(rc, 130)
                self.assertEqual(destroyed_ids, [603])

                # 4) Normal reconciliation with an invalid string price ("2.00") under --keep-instance must fail closed and destroy 604.
                destroyed_ids.clear()
                job.VastClient = lambda *_a, **_kw: FakeClient(create_mode="timeout", reconciled_id=604, reconciled_price="2.00")
                rc = job.main([
                    "--word", "test", "--language", "en", "--output", str(Path(temp) / "out-d"),
                    "--max-price", "0.80", "--keep-instance",
                ])
                self.assertEqual(rc, 1)
                self.assertEqual(destroyed_ids, [604])

                # 5) Live status poll returning an invalid string price ("2.00") under --keep-instance must fail closed and destroy 601.
                destroyed_ids.clear()
                job.VastClient = lambda *_a, **_kw: FakeClient(create_mode="ok", get_instance_price="2.00")
                rc = job.main([
                    "--word", "test", "--language", "en", "--output", str(Path(temp) / "out-e"),
                    "--max-price", "0.80", "--keep-instance",
                ])
                self.assertEqual(rc, 1)
                self.assertEqual(destroyed_ids, [601])

                # 6) KeyboardInterrupt during destroy_instance retry backoff must complete bounded retries,
                #    propagate exit 130, and emit BILLING WARNING only when destruction remains unconfirmed.
                for succeed_on_retry, want_attempts, want_warning in ((True, 2, False), (False, 3, True)):
                    del_attempts = 0

                    class SleepInterruptClient(orig_client_cls):
                        def __init__(self) -> None:
                            super().__init__("test-token", base_url="http://127.0.0.1:1")

                        def search_offers(self, **_kw):
                            return [{"id": 301, "gpu_name": "RTX_4090", "dph_total": 0.40}]

                        def create_instance(self, _offer_id: int, *, image: str, disk_gb: int, label: str) -> int:
                            return 606

                        def attach_ssh_key(self, _instance_id: int, _pub_key: str) -> None:
                            raise job.VastError("stop after create")

                        def get_instance(self, _instance_id: int) -> dict:
                            raise job.VastError("stop after attach")

                        def _request(self, method: str, path: str, body=None, *, expected_status=None) -> dict:
                            nonlocal del_attempts
                            if method == "DELETE":
                                del_attempts += 1
                                if succeed_on_retry and del_attempts >= 2:
                                    return {"success": True}
                                raise job.VastError("temporary delete failure")
                            raise job.VastError("unexpected")

                    buf = io.StringIO()
                    orig_sleep = job.time.sleep
                    sleep_calls = 0

                    def interrupting_sleep(_sec: float) -> None:
                        nonlocal sleep_calls
                        if del_attempts == 0:
                            orig_sleep(_sec)
                            return
                        sleep_calls += 1
                        if sleep_calls == 1:
                            raise KeyboardInterrupt()

                    job.VastClient = lambda *_a, **_kw: SleepInterruptClient()
                    job.time.sleep = interrupting_sleep
                    sys.stderr = buf
                    try:
                        rc = job.main([
                            "--word", "test", "--language", "en",
                            "--output", str(Path(temp) / f"out-del-{succeed_on_retry}"),
                            "--max-price", "0.80",
                        ])
                    finally:
                        job.time.sleep = orig_sleep
                        sys.stderr = orig_stderr
                    self.assertEqual(rc, 130)
                    self.assertEqual(del_attempts, want_attempts)
                    self.assertEqual("BILLING WARNING" in buf.getvalue(), want_warning)

                # 7) Trickle HTTP server (1 byte every 30ms across body, headers, and chunked framing)
                #    must respect the independent total request/cleanup deadline.
                class TrickleHandler(BaseHTTPRequestHandler):
                    def log_message(self, format, *args):
                        return

                    def _trickle(self, code: int) -> None:
                        self.send_response(code)
                        self.send_header("Content-Length", "40")
                        self.end_headers()
                        for _ in range(40):
                            try:
                                self.wfile.write(b"x")
                                self.wfile.flush()
                            except OSError:
                                break
                            time.sleep(0.03)

                    def do_DELETE(self):
                        if self.path == "/instances/778/":
                            raw_hdr = b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"
                            for b in raw_hdr:
                                try:
                                    self.connection.sendall(bytes([b]))
                                except OSError:
                                    break
                                time.sleep(0.03)
                            return
                        if self.path == "/instances/779/":
                            self.send_response(200)
                            self.send_header("Transfer-Encoding", "chunked")
                            self.end_headers()
                            framed = b"1\r\nx\r\n" * 15 + b"0\r\n\r\n"
                            for b in framed:
                                try:
                                    self.connection.sendall(bytes([b]))
                                except OSError:
                                    break
                                time.sleep(0.03)
                            return
                        self._trickle(200)

                    def do_GET(self):
                        self._trickle(500)

                trickle_srv = ThreadingHTTPServer(("127.0.0.1", 0), TrickleHandler)
                trickle_thread = threading.Thread(target=trickle_srv.serve_forever, daemon=True)
                trickle_thread.start()
                try:
                    t_client = orig_client_cls("tok", base_url=f"http://127.0.0.1:{trickle_srv.server_port}", timeout=0.1)
                    for inst_id in (777, 778, 779):
                        t0 = time.monotonic()
                        with self.assertRaises(job.VastError):
                            t_client.destroy_instance(inst_id, retry_delay_s=0.0, deadline=t0 + 0.18)
                        self.assertLess(time.monotonic() - t0, 0.45)

                    t1 = time.monotonic()
                    with self.assertRaises(job.VastHTTPError):
                        t_client._request("GET", "/trickle-err", deadline=t1 + 0.12)
                    self.assertLess(time.monotonic() - t1, 0.35)

                    # _wait_for_instance_ssh must propagate deadline to get_instance/attach_ssh_key
                    # and never overshoot with a 5s SSH probe once the deadline expires.
                    seen_deadlines: list[tuple[str, float | None]] = []

                    class DeadlineProbeClient:
                        def get_instance(self, _iid: int, *, deadline: float | None = None) -> dict:
                            seen_deadlines.append(("get", deadline))
                            return {"id": 808, "dph_total": 0.40, "actual_status": "running", "ssh_host": "127.0.0.1", "ssh_port": 22}

                        def attach_ssh_key(self, _iid: int, _pk: str, *, deadline: float | None = None) -> None:
                            seen_deadlines.append(("attach", deadline))
                            time.sleep(0.08)

                    t_wait = time.monotonic()
                    dl_wait = t_wait + 0.06
                    with self.assertRaises(job.VastError):
                        job._wait_for_instance_ssh(
                            DeadlineProbeClient(), 808, Path("/dev/null"), "ssh-ed25519 AAAA",
                            max_price=0.80, timeout_s=60.0, deadline=dl_wait, poll_interval_s=5.0,
                        )
                    self.assertLess(time.monotonic() - t_wait, 0.45)
                    self.assertEqual(seen_deadlines, [("get", dl_wait), ("attach", dl_wait)])

                    # Slow DNS resolution (650 ms) must be bounded by the 0.18 s destruction deadline.
                    orig_getaddrinfo = job.socket.getaddrinfo

                    def slow_getaddrinfo(*a, **kw):
                        time.sleep(0.65)
                        return orig_getaddrinfo(*a, **kw)

                    job.socket.getaddrinfo = slow_getaddrinfo
                    try:
                        t_dns = time.monotonic()
                        with self.assertRaises(job.VastError):
                            t_client.destroy_instance(780, retry_delay_s=0.0, deadline=t_dns + 0.18)
                        self.assertLess(time.monotonic() - t_dns, 0.45)
                    finally:
                        job.socket.getaddrinfo = orig_getaddrinfo

                    # Unsupported AF_INET6 address before reachable IPv4 must fall back to IPv4.
                    class OkDeleteHandler(BaseHTTPRequestHandler):
                        def log_message(self, format, *args):
                            return

                        def do_DELETE(self):
                            body = json.dumps({"success": True}).encode("utf-8")
                            self.send_response(200)
                            self.send_header("Content-Type", "application/json")
                            self.send_header("Content-Length", str(len(body)))
                            self.end_headers()
                            self.wfile.write(body)

                    ok_srv = ThreadingHTTPServer(("127.0.0.1", 0), OkDeleteHandler)
                    threading.Thread(target=ok_srv.serve_forever, daemon=True).start()
                    orig_sock_cls = job.socket.socket
                    try:
                        def ipv6_then_ipv4(host, port, *a, **kw):
                            return [
                                (job.socket.AF_INET6, job.socket.SOCK_STREAM, 6, "", ("::1", port, 0, 0)),
                                *orig_getaddrinfo("127.0.0.1", port, job.socket.AF_INET, job.socket.SOCK_STREAM),
                            ]

                        def fail_ipv6_socket(af=job.socket.AF_INET, *a, **kw):
                            if af == job.socket.AF_INET6:
                                raise OSError("IPv6 unsupported")
                            return orig_sock_cls(af, *a, **kw)

                        job.socket.getaddrinfo = ipv6_then_ipv4
                        job.socket.socket = fail_ipv6_socket
                        ok_client = orig_client_cls("tok", base_url=f"http://127.0.0.1:{ok_srv.server_port}", timeout=2.0)
                        ok_client.destroy_instance(781, retry_delay_s=0.0)
                    finally:
                        job.socket.getaddrinfo = orig_getaddrinfo
                        job.socket.socket = orig_sock_cls
                        ok_srv.shutdown()
                        ok_srv.server_close()

                    # Trusted local HTTPS server trickling headers (1 byte / 30 ms) must also abort at 0.18 s.
                    if shutil.which("openssl"):
                        import ssl as _ssl

                        cert_path = Path(temp) / "test-cert.pem"
                        key_path = Path(temp) / "test-key.pem"
                        subprocess.run(
                            [
                                "openssl", "req", "-x509", "-newkey", "rsa:2048",
                                "-keyout", str(key_path), "-out", str(cert_path),
                                "-days", "1", "-nodes", "-subj", "/CN=127.0.0.1",
                                "-addext", "subjectAltName=IP:127.0.0.1",
                            ],
                            check=True,
                            stdout=subprocess.DEVNULL,
                            stderr=subprocess.DEVNULL,
                        )
                        srv_ctx = _ssl.SSLContext(_ssl.PROTOCOL_TLS_SERVER)
                        srv_ctx.load_cert_chain(certfile=str(cert_path), keyfile=str(key_path))
                        cli_ctx = _ssl.create_default_context(cafile=str(cert_path))
                        tls_srv = ThreadingHTTPServer(("127.0.0.1", 0), TrickleHandler)
                        tls_srv.socket = srv_ctx.wrap_socket(tls_srv.socket, server_side=True)
                        threading.Thread(target=tls_srv.serve_forever, daemon=True).start()
                        try:
                            tls_client = orig_client_cls(
                                "tok",
                                base_url=f"https://127.0.0.1:{tls_srv.server_port}",
                                timeout=1.0,
                                ssl_context=cli_ctx,
                            )
                            t_tls = time.monotonic()
                            with self.assertRaises(job.VastError):
                                tls_client.destroy_instance(778, retry_delay_s=0.0, deadline=t_tls + 0.18)
                            self.assertLess(time.monotonic() - t_tls, 0.45)
                        finally:
                            tls_srv.shutdown()
                            tls_srv.server_close()
                finally:
                    trickle_srv.shutdown()
                    trickle_srv.server_close()

                # 8) Real SIGTERM delivered during failed DELETE after successful training must still
                #    finish all 3 attempts, emit BILLING WARNING, and exit 130 (not 1).
                import signal as _signal

                sig_del_attempts = 0

                class RealSigtermClient(orig_client_cls):
                    def __init__(self) -> None:
                        super().__init__("test-token", base_url="http://127.0.0.1:1")

                    def search_offers(self, **_kw):
                        return [{"id": 301, "gpu_name": "RTX_4090", "dph_total": 0.40}]

                    def create_instance(self, _offer_id: int, *, image: str, disk_gb: int, label: str) -> int:
                        return 607

                    def attach_ssh_key(self, _instance_id: int, _pub_key: str) -> None:
                        return

                    def get_instance(self, instance_id: int) -> dict:
                        return {"id": instance_id, "dph_total": 0.40, "actual_status": "running", "ssh_host": "127.0.0.1", "ssh_port": 22}

                    def _request(self, method: str, path: str, body=None, *, expected_status=None, deadline=None) -> dict:
                        nonlocal sig_del_attempts
                        if method == "DELETE":
                            sig_del_attempts += 1
                            if sig_del_attempts == 1:
                                os.kill(os.getpid(), _signal.SIGTERM)
                            raise job.VastError("delete failed")
                        raise job.VastError("unexpected")

                buf = io.StringIO()
                orig_wait_ssh = job._wait_for_instance_ssh
                orig_dl = job._download_remote_dir
                orig_val = job._validate_downloaded_artifacts
                orig_sub_run = job.subprocess.run
                orig_job_run = job.run
                orig_sleep = job.time.sleep
                orig_sigterm = _signal.getsignal(_signal.SIGTERM)

                def fake_sub_run(cmd, *a, **kw):
                    if cmd and str(cmd[0]) == "ssh":
                        return subprocess.CompletedProcess(cmd, 0)
                    return orig_sub_run(cmd, *a, **kw)

                def fake_job_run(cmd, *a, **kw):
                    if cmd and str(cmd[0]) == "ssh":
                        return None
                    return orig_job_run(cmd, *a, **kw)

                def fake_dl(_ssh_cmd, _remote_dir, local_out: Path, *, timeout: float):
                    staging = local_out.parent / f".fake-stage-{local_out.name}" / "extracted"
                    staging.mkdir(parents=True, exist_ok=True)
                    (staging / "word.test.json").write_text("{}", encoding="utf-8")
                    return staging

                job.VastClient = lambda *_a, **_kw: RealSigtermClient()
                job._wait_for_instance_ssh = lambda *a, **kw: ("127.0.0.1", 22)
                job._download_remote_dir = fake_dl
                job._validate_downloaded_artifacts = lambda *_a, **_kw: None
                job.subprocess.run = fake_sub_run
                job.run = fake_job_run
                job.time.sleep = lambda _s: None
                sys.stderr = buf
                try:
                    rc = job.main([
                        "--word", "test", "--language", "en",
                        "--output", str(Path(temp) / "out-real-sigterm"),
                        "--max-price", "0.80",
                    ])
                finally:
                    job._wait_for_instance_ssh = orig_wait_ssh
                    job._download_remote_dir = orig_dl
                    job._validate_downloaded_artifacts = orig_val
                    job.subprocess.run = orig_sub_run
                    job.run = orig_job_run
                    job.time.sleep = orig_sleep
                    sys.stderr = orig_stderr
                    _signal.signal(_signal.SIGTERM, orig_sigterm)
                self.assertEqual(rc, 130)
                self.assertEqual(sig_del_attempts, 3)
                self.assertIn("BILLING WARNING", buf.getvalue())

                # 9) Real SIGHUP during attach_ssh_key and during DELETE must route through cleanup
                #    (deferring SIGHUP during bounded destruction) and exit 130.
                if hasattr(_signal, "SIGHUP"):
                    hup_destroyed: list[int] = []

                    class SighupAttachClient(orig_client_cls):
                        def __init__(self) -> None:
                            super().__init__("test-token", base_url="http://127.0.0.1:1")

                        def search_offers(self, **_kw):
                            return [{"id": 301, "gpu_name": "RTX_4090", "dph_total": 0.40}]

                        def create_instance(self, _offer_id: int, *, image: str, disk_gb: int, label: str, deadline=None) -> int:
                            return 608

                        def attach_ssh_key(self, _instance_id: int, _pub_key: str, *, deadline=None) -> None:
                            os.kill(os.getpid(), _signal.SIGHUP)

                        def _request(self, method: str, path: str, body=None, *, expected_status=None, deadline=None) -> dict:
                            if method == "DELETE":
                                hup_destroyed.append(608)
                                if len(hup_destroyed) == 1:
                                    # Also verify SIGHUP during DELETE retry is deferred until confirmed destroyed.
                                    os.kill(os.getpid(), _signal.SIGHUP)
                                    raise job.VastError("retry once")
                                return {"success": True}
                            raise job.VastError("unexpected")

                    orig_sleep = job.time.sleep
                    job.VastClient = lambda *_a, **_kw: SighupAttachClient()
                    job.time.sleep = lambda _s: None
                    try:
                        rc = job.main([
                            "--word", "test", "--language", "en",
                            "--output", str(Path(temp) / "out-real-sighup"),
                            "--max-price", "0.80",
                        ])
                    finally:
                        job.time.sleep = orig_sleep
                    self.assertEqual(rc, 130)
                    self.assertEqual(hup_destroyed, [608, 608])

                    # 10) Delayed instance visibility after SIGHUP during creation AND after ambiguous
                    #     creation timeout must keep polling throughout the reconciliation window (> 2-3 polls)
                    #     and destroy the recovered instance.
                    for trigger_mode, target_id, visible_after_polls, want_rc in (
                        ("sighup", 609, 4, 130),
                        ("timeout", 610, 5, 1),
                    ):
                        delayed_polls = 0
                        delayed_destroyed: list[int] = []

                        class DelayedVisibilityClient(orig_client_cls):
                            def __init__(self) -> None:
                                super().__init__("test-token", base_url="http://127.0.0.1:1")
                                self._label = ""

                            def search_offers(self, **_kw):
                                return [{"id": 301, "gpu_name": "RTX_4090", "dph_total": 0.40}]

                            def create_instance(self, _offer_id: int, *, image: str, disk_gb: int, label: str, deadline=None) -> int:
                                self._label = label
                                if trigger_mode == "sighup":
                                    os.kill(os.getpid(), _signal.SIGHUP)
                                raise job.VastError("ambiguous timeout")

                            def list_instances(self, *, deadline=None):
                                nonlocal delayed_polls
                                delayed_polls += 1
                                if delayed_polls < visible_after_polls:
                                    return []
                                return [{"id": target_id, "label": self._label, "dph_total": 0.40}]

                            def attach_ssh_key(self, _instance_id: int, _pub_key: str, *, deadline=None) -> None:
                                raise job.VastError("stop after recovery")

                            def get_instance(self, _instance_id: int, *, deadline=None) -> dict:
                                raise job.VastError("stop after recovery")

                            def _request(self, method: str, path: str, body=None, *, expected_status=None, deadline=None) -> dict:
                                if method == "DELETE":
                                    delayed_destroyed.append(target_id)
                                    return {"success": True}
                                raise job.VastError("unexpected")

                        orig_win = job.RECONCILE_WINDOW_S
                        orig_int = job.RECONCILE_POLL_INTERVAL_S
                        job.RECONCILE_WINDOW_S = 0.40
                        job.RECONCILE_POLL_INTERVAL_S = 0.04
                        job.VastClient = lambda *_a, **_kw: DelayedVisibilityClient()
                        try:
                            rc = job.main([
                                "--word", "test", "--language", "en",
                                "--output", str(Path(temp) / f"out-delayed-{trigger_mode}"),
                                "--max-price", "0.80",
                            ])
                        finally:
                            job.RECONCILE_WINDOW_S = orig_win
                            job.RECONCILE_POLL_INTERVAL_S = orig_int
                        self.assertEqual(rc, want_rc)
                        self.assertEqual(delayed_polls, visible_after_polls)
                        self.assertEqual(delayed_destroyed, [target_id])

                    # 11) Transient HTTP 404 on DELETE for a newly created instance must NOT falsely
                    #     report destruction after one empty listing: if the instance appears on listing 4,
                    #     destroy_instance must retry DELETE; sustained absence across the window confirms gone.
                    for appear_on_poll, want_del_calls, min_list_calls in ((4, 2, 4), (None, 1, 2)):
                        d404_del = 0
                        d404_list = 0

                        class Transient404Client(orig_client_cls):
                            def __init__(self) -> None:
                                super().__init__("test-token", base_url="http://127.0.0.1:1")

                            def list_instances(self, *, deadline=None):
                                nonlocal d404_list
                                d404_list += 1
                                if appear_on_poll is not None and d404_list >= appear_on_poll:
                                    return [{"id": 611, "dph_total": 0.40}]
                                return []

                            def _request(self, method: str, path: str, body=None, *, expected_status=None, deadline=None) -> dict:
                                nonlocal d404_del
                                if method == "DELETE":
                                    d404_del += 1
                                    if d404_del == 1:
                                        raise job.VastHTTPError(404, "not visible yet")
                                    return {"success": True}
                                raise job.VastError("unexpected")

                        orig_win = job.RECONCILE_WINDOW_S
                        orig_int = job.RECONCILE_POLL_INTERVAL_S
                        job.RECONCILE_WINDOW_S = 0.25
                        job.RECONCILE_POLL_INTERVAL_S = 0.04
                        try:
                            c404 = Transient404Client()
                            c404.destroy_instance(611, retry_delay_s=0.0, deadline=time.monotonic() + 2.0)
                        finally:
                            job.RECONCILE_WINDOW_S = orig_win
                            job.RECONCILE_POLL_INTERVAL_S = orig_int
                        self.assertEqual(d404_del, want_del_calls)
                        self.assertGreaterEqual(d404_list, min_list_calls)

                    # 12) Sustained absence over real loopback HTTP with 20 ms GET latency must succeed
                    #     on a single DELETE 404 without timing out the final GET at the window edge.
                    lat_del = 0
                    lat_get = 0

                    class Latency404Handler(BaseHTTPRequestHandler):
                        def log_message(self, format, *args):
                            return

                        def do_DELETE(self):
                            nonlocal lat_del
                            lat_del += 1
                            body = json.dumps({"error": "not found"}).encode("utf-8")
                            self.send_response(404)
                            self.send_header("Content-Type", "application/json")
                            self.send_header("Content-Length", str(len(body)))
                            self.end_headers()
                            self.wfile.write(body)

                        def do_GET(self):
                            nonlocal lat_get
                            lat_get += 1
                            time.sleep(0.02)
                            body = json.dumps({"instances": []}).encode("utf-8")
                            self.send_response(200)
                            self.send_header("Content-Type", "application/json")
                            self.send_header("Content-Length", str(len(body)))
                            self.end_headers()
                            self.wfile.write(body)

                    lat_srv = ThreadingHTTPServer(("127.0.0.1", 0), Latency404Handler)
                    threading.Thread(target=lat_srv.serve_forever, daemon=True).start()
                    orig_win = job.RECONCILE_WINDOW_S
                    orig_int = job.RECONCILE_POLL_INTERVAL_S
                    job.RECONCILE_WINDOW_S = 0.25
                    job.RECONCILE_POLL_INTERVAL_S = 0.04
                    try:
                        lat_client = orig_client_cls("tok", base_url=f"http://127.0.0.1:{lat_srv.server_port}", timeout=2.0)
                        lat_client.destroy_instance(612, retry_delay_s=0.0, deadline=time.monotonic() + 2.0)
                    finally:
                        job.RECONCILE_WINDOW_S = orig_win
                        job.RECONCILE_POLL_INTERVAL_S = orig_int
                        lat_srv.shutdown()
                        lat_srv.server_close()
                    self.assertEqual(lat_del, 1)
                    self.assertGreaterEqual(lat_get, 2)

                    # 13) A slow GET that STARTED before absence_deadline and returned AFTER it must NOT
                    #     falsely confirm absence; a fresh GET started at/after absence_deadline must see
                    #     an instance that materialized late and retry DELETE.
                    stale_del = 0
                    stale_get = 0
                    stale_start = [0.0]

                    class StaleSnapshotHandler(BaseHTTPRequestHandler):
                        def log_message(self, format, *args):
                            return

                        def do_DELETE(self):
                            nonlocal stale_del
                            stale_del += 1
                            if stale_del == 1:
                                stale_start[0] = time.monotonic()
                                body = json.dumps({"error": "not found"}).encode("utf-8")
                                self.send_response(404)
                            else:
                                body = json.dumps({"success": True}).encode("utf-8")
                                self.send_response(200)
                            self.send_header("Content-Type", "application/json")
                            self.send_header("Content-Length", str(len(body)))
                            self.end_headers()
                            self.wfile.write(body)

                        def do_GET(self):
                            nonlocal stale_get
                            stale_get += 1
                            elapsed = time.monotonic() - stale_start[0]
                            # Snapshot captured at GET start: instance becomes visible at 0.20s.
                            visible = elapsed >= 0.20
                            if stale_get == 2:
                                # Simulate a stale GET started at ~0.04s that returns at ~0.29s.
                                time.sleep(0.25)
                            payload = {"instances": [{"id": 613, "dph_total": 0.40}] if visible else []}
                            body = json.dumps(payload).encode("utf-8")
                            self.send_response(200)
                            self.send_header("Content-Type", "application/json")
                            self.send_header("Content-Length", str(len(body)))
                            self.end_headers()
                            self.wfile.write(body)

                    stale_srv = ThreadingHTTPServer(("127.0.0.1", 0), StaleSnapshotHandler)
                    threading.Thread(target=stale_srv.serve_forever, daemon=True).start()
                    orig_win = job.RECONCILE_WINDOW_S
                    orig_int = job.RECONCILE_POLL_INTERVAL_S
                    job.RECONCILE_WINDOW_S = 0.25
                    job.RECONCILE_POLL_INTERVAL_S = 0.04
                    try:
                        stale_client = orig_client_cls("tok", base_url=f"http://127.0.0.1:{stale_srv.server_port}", timeout=2.0)
                        stale_client.destroy_instance(613, retry_delay_s=0.0, deadline=time.monotonic() + 2.0)
                    finally:
                        job.RECONCILE_WINDOW_S = orig_win
                        job.RECONCILE_POLL_INTERVAL_S = orig_int
                        stale_srv.shutdown()
                        stale_srv.server_close()
                    self.assertEqual(stale_del, 2)
                    self.assertGreaterEqual(stale_get, 3)

                    # 14) Boundary visibility at 14.5s inside a 15.0s reconciliation window (including
                    #     transient HTTP 503, matching-label id=None at 15s, id=None at 15s followed by
                    #     transient [] at 17s before id=614 at 19s, and malformed {} at 15s) must catch
                    #     and destroy instance 614.
                    for fault_mode, fault_count in (
                        ("ok", 0),
                        ("503", 1),
                        ("503", 5),
                        ("503_then_empty", 1),
                        ("null_id", 1),
                        ("null_id", 5),
                        ("null_then_empty", 1),
                        ("malformed_dict", 1),
                        ("bad_label_type", 1),
                    ):
                        fake_now = [1000.0]
                        poll_times: list[float] = []
                        poll_budgets: list[float] = []
                        boundary_destroyed: list[int] = []
                        remaining_faults = [fault_count]

                        class BoundaryClockClient(orig_client_cls):
                            def __init__(self) -> None:
                                super().__init__("test-token", base_url="http://127.0.0.1:1")
                                self._label = ""
                                self._t0 = 0.0

                            def search_offers(self, **_kw):
                                return [{"id": 301, "gpu_name": "RTX_4090", "dph_total": 0.40}]

                            def create_instance(self, _offer_id: int, *, image: str, disk_gb: int, label: str, deadline=None) -> int:
                                self._label = label
                                self._t0 = fake_now[0]
                                raise job.VastError("creation timeout")

                            def list_instances(self, *, deadline=None):
                                elapsed = fake_now[0] - self._t0
                                poll_times.append(round(elapsed, 3))
                                if deadline is not None:
                                    poll_budgets.append(deadline - fake_now[0])
                                if fault_mode == "null_then_empty":
                                    if 15.0 <= elapsed < 17.0:
                                        return [{"id": None, "label": self._label, "dph_total": 0.40}]
                                    if 17.0 <= elapsed < 19.0:
                                        return []
                                    if elapsed >= 19.0:
                                        return [{"id": 614, "label": self._label, "dph_total": 0.40}]
                                    return []
                                if fault_mode == "503_then_empty":
                                    if 15.0 <= elapsed < 17.0:
                                        raise job.VastHTTPError(503, "temporary outage at 15s")
                                    if 17.0 <= elapsed < 19.0:
                                        return []
                                    if elapsed >= 19.0:
                                        return [{"id": 614, "label": self._label, "dph_total": 0.40}]
                                    return []
                                if elapsed >= 15.0 and remaining_faults[0] > 0:
                                    remaining_faults[0] -= 1
                                    if fault_mode == "503":
                                        raise job.VastHTTPError(503, "temporary outage at 15s")
                                    if fault_mode == "null_id":
                                        return [{"id": None, "label": self._label, "dph_total": 0.40}]
                                    if fault_mode == "malformed_dict":
                                        return [{}]
                                    if fault_mode == "bad_label_type":
                                        return [{"id": 614, "label": {}}]
                                if elapsed >= 14.5:
                                    return [{"id": 614, "label": self._label, "dph_total": 0.40}]
                                return []

                            def attach_ssh_key(self, _instance_id: int, _pub_key: str, *, deadline=None) -> None:
                                raise job.VastError("stop after boundary recovery")

                            def get_instance(self, _instance_id: int, *, deadline=None) -> dict:
                                raise job.VastError("stop after boundary recovery")

                            def _request(self, method: str, path: str, body=None, *, expected_status=None, deadline=None) -> dict:
                                if method == "DELETE":
                                    boundary_destroyed.append(614)
                                    return {"success": True}
                                raise job.VastError("unexpected")

                        orig_monotonic = job.time.monotonic
                        orig_sleep = job.time.sleep
                        orig_run_fn = job.run

                        def fake_sleep(sec: float) -> None:
                            fake_now[0] += float(sec)

                        job.time.monotonic = lambda: fake_now[0]
                        job.time.sleep = fake_sleep
                        job.run = lambda cmd, **kw: orig_run_fn(cmd, **{k: v for k, v in kw.items() if k != "timeout"})
                        job.VastClient = lambda *_a, **_kw: BoundaryClockClient()
                        try:
                            rc = job.main([
                                "--word", "test", "--language", "en",
                                "--output", str(Path(temp) / f"out-boundary-145-{fault_mode}-{fault_count}"),
                                "--max-price", "0.80",
                            ])
                        finally:
                            job.time.monotonic = orig_monotonic
                            job.time.sleep = orig_sleep
                            job.run = orig_run_fn
                        self.assertEqual(rc, 1)
                        self.assertEqual(boundary_destroyed, [614])
                        self.assertGreaterEqual(poll_times[-1], 15.0)
                        self.assertTrue(poll_budgets and all(b > 1.0 for b in poll_budgets))

                # 15) _wait_for_instance_ssh must reject a Vast.ai proxy greeting that exits 0
                #     without printing the sentinel token, and accept once the sentinel appears.
                probe_calls = 0

                class SentinelSSHClient:
                    def get_instance(self, _iid: int, *, deadline=None) -> dict:
                        return {
                            "id": 910, "dph_total": 0.30, "actual_status": "running",
                            "ssh_host": "ssh8.vast.ai", "ssh_port": 21336,
                        }

                    def attach_ssh_key(self, _iid: int, _pk: str, *, deadline=None) -> None:
                        return

                orig_sub_run = job.subprocess.run
                orig_sleep = job.time.sleep

                def fake_sentinel_probe(cmd, *a, **kw):
                    nonlocal probe_calls
                    if cmd and str(cmd[0]) == "ssh":
                        probe_calls += 1
                        out = "Welcome to vast.ai.\n" if probe_calls == 1 else "Welcome to vast.ai.\n__CAPSULAD_SSH_READY__\n"
                        return subprocess.CompletedProcess(cmd, 0, stdout=out, stderr="")
                    return orig_sub_run(cmd, *a, **kw)

                job.subprocess.run = fake_sentinel_probe
                job.time.sleep = lambda _s: None
                try:
                    host_ok, port_ok = job._wait_for_instance_ssh(
                        SentinelSSHClient(), 910, Path("/dev/null"), "ssh-ed25519 AAAA",
                        max_price=0.80, timeout_s=30.0, poll_interval_s=0.01,
                    )
                finally:
                    job.subprocess.run = orig_sub_run
                    job.time.sleep = orig_sleep
                self.assertEqual((host_ok, port_ok), ("ssh8.vast.ai", 21336))
                self.assertEqual(probe_calls, 2)

                # 16) Automatic bootstrap failover: when host 1 drops SSH during source upload (exit 255),
                #     run_on_vast must destroy it, skip another offer on the same physical machine_id,
                #     fail over to a distinct host, complete training, and destroy the final instance.
                #     If destroying the failed instance fails, failover must abort immediately without
                #     renting another instance.
                for fail_destroy_first, want_rc, want_rented, want_destroyed in (
                    (False, 0, [401, 403], [701, 703]),
                    (True, 1, [401], []),
                ):
                    rented_offers: list[int] = []
                    failover_destroyed: list[int] = []
                    labels_seen: list[str] = []

                    class FailoverClient(orig_client_cls):
                        def __init__(self) -> None:
                            super().__init__("test-token", base_url="http://127.0.0.1:1")

                        def search_offers(self, **_kw):
                            return [
                                {"id": 401, "gpu_name": "RTX_3090", "dph_total": 0.25, "machine_id": 11, "geolocation": "HK"},
                                {"id": 402, "gpu_name": "RTX_3090", "dph_total": 0.26, "machine_id": 11, "geolocation": "HK"},
                                {"id": 403, "gpu_name": "RTX_4090", "dph_total": 0.35, "machine_id": 22, "geolocation": "DE"},
                            ]

                        def create_instance(self, offer_id: int, *, image: str, disk_gb: int, label: str, deadline=None) -> int:
                            rented_offers.append(offer_id)
                            labels_seen.append(label)
                            return 700 + (offer_id - 400)

                        def attach_ssh_key(self, _iid: int, _pk: str, *, deadline=None) -> None:
                            return

                        def destroy_instance(self, iid: int, *, retry_delay_s: float = 2.0, deadline=None) -> None:
                            if fail_destroy_first and iid == 701:
                                raise job.VastError("cannot destroy 701")
                            failover_destroyed.append(iid)

                    orig_choose = job._choose_offer_candidates
                    orig_wait_ssh = job._wait_for_instance_ssh
                    orig_dl = job._download_remote_dir
                    orig_val = job._validate_downloaded_artifacts
                    orig_sub_run = job.subprocess.run
                    orig_job_run = job.run
                    orig_sleep = job.time.sleep

                    def deterministic_choose(valid_offers, **_kw):
                        return orig_choose(valid_offers, pool_size=1, rng=random.Random(0))

                    def fake_failover_wait(_c, iid, *_a, on_budget_verified=None, **_kw):
                        if on_budget_verified is not None:
                            on_budget_verified(0.25 if iid == 701 else 0.35)
                        return (f"ssh{iid}.vast.ai", 22000 + iid)

                    def fake_failover_sub_run(cmd, *a, **kw):
                        if cmd and str(cmd[0]) == "ssh":
                            if any("ssh701.vast.ai" in str(x) for x in cmd):
                                return subprocess.CompletedProcess(cmd, 255)
                            return subprocess.CompletedProcess(cmd, 0)
                        return orig_sub_run(cmd, *a, **kw)

                    def fake_failover_job_run(cmd, *a, **kw):
                        if cmd and str(cmd[0]) == "ssh":
                            return None
                        return orig_job_run(cmd, *a, **kw)

                    def fake_failover_dl(_ssh_cmd, _remote_dir, local_out: Path, *, timeout: float):
                        staging = local_out.parent / f".fake-stage-{local_out.name}" / "extracted"
                        staging.mkdir(parents=True, exist_ok=True)
                        (staging / "word.test.json").write_text("{}", encoding="utf-8")
                        return staging

                    job.VastClient = lambda *_a, **_kw: FailoverClient()
                    job._choose_offer_candidates = deterministic_choose
                    job._wait_for_instance_ssh = fake_failover_wait
                    job._download_remote_dir = fake_failover_dl
                    job._validate_downloaded_artifacts = lambda *_a, **_kw: None
                    job.subprocess.run = fake_failover_sub_run
                    job.run = fake_failover_job_run
                    job.time.sleep = lambda _s: None
                    out_dir = Path(temp) / f"out-failover-{fail_destroy_first}"
                    try:
                        rc = job.main([
                            "--word", "test", "--language", "en",
                            "--output", str(out_dir),
                            "--max-price", "0.80",
                        ])
                    finally:
                        job._choose_offer_candidates = orig_choose
                        job._wait_for_instance_ssh = orig_wait_ssh
                        job._download_remote_dir = orig_dl
                        job._validate_downloaded_artifacts = orig_val
                        job.subprocess.run = orig_sub_run
                        job.run = orig_job_run
                        job.time.sleep = orig_sleep
                    self.assertEqual(rc, want_rc)
                    self.assertEqual(rented_offers, want_rented)
                    self.assertEqual(failover_destroyed, want_destroyed)
                    self.assertEqual(len(set(labels_seen)), len(labels_seen))
                    if want_rc == 0:
                        self.assertTrue((out_dir / "word.test.json").is_file())
            finally:
                sys.stderr = orig_stderr
                job.VastClient = orig_client_cls
                if orig_env is None:
                    os.environ.pop("VAST_API_KEY", None)
                else:
                    os.environ["VAST_API_KEY"] = orig_env

    def test_worker_archive_builds_native_tools(self):
        archive = job.build_worker_archive(job.ROOT)
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            with tarfile.open(fileobj=io.BytesIO(archive), mode="r:gz") as tf:
                tf.extractall(root)
            self.assertTrue((root / "tools/train_synthetic_wakeword.py").is_file())
            self.assertTrue((root / "tools/fetch_wakeword_corpus.py").is_file())
            self.assertTrue((root / "tools/build_wakeword_negatives.py").is_file())
            go_bin = shutil.which("go") or os.environ.get("GO_BIN")
            if go_bin:
                cmd = [go_bin, "build", "-o", f"{root}/bin/"]
                if sys.platform == "darwin":
                    cmd.extend(("-ldflags", "-linkmode=external"))
                job.run([*cmd, "./cmd/wakeword-negatives", "./cmd/waketrain", "./cmd/wakeprobe"], cwd=root)
                self.assertTrue((root / "bin/waketrain").is_file())
                self.assertTrue((root / "bin/wakeprobe").is_file())
                self.assertTrue((root / "bin/wakeword-negatives").is_file())
                probe_wav = root / "probe.wav"
                write_clip(probe_wav, seed=9, amp=6000, frames=16000)
                report = job._inspect_word_native(root / "bin/waketrain", probe_wav)
                self.assertIn("ok", report)
                self.assertIn("clip_ms", report)

    def test_real_corpus_keeps_enrollment_out_and_rejects_duplicate_sources(self):
        go_bin = shutil.which("go") or os.environ.get("GO_BIN")
        if not go_bin or not shutil.which("ffmpeg"):
            self.skipTest("requires go and ffmpeg on PATH")
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            streams = []
            for kind in ("noise", "speech"):
                for split in sorted(job.corpus.SPLITS):
                    for i in range(3 if kind == "noise" else 2):
                        name = f"{kind}-{split}-{i}"
                        write_clip(root / f"{name}.wav", len(streams))
                        streams.append({"id": name, "source_id": "fixture", "kind": kind,
                                        "split": split, "path": f"{name}.wav"})
            manifest = root / "dataset.json"
            doc = {"version": 1, "sources": [{"id": "fixture", "url": "https://example.test/fixture",
                                              "license": "CC0-1.0"}], "streams": streams}
            job.corpus.write_json_atomic(manifest, doc)
            opts = argparse.Namespace(negatives=manifest, seed=7)
            exporter = root / "exporter"
            command = [go_bin, "build", "-o", exporter]
            if sys.platform == "darwin":
                command.extend(("-ldflags", "-linkmode=external"))
            job.run([*command, "./cmd/wakeword-negatives"])
            work = root / "run"
            work.mkdir()
            negatives, reserved = job.prepare_negatives(opts, manifest, work, work, exporter)
            header, _, _, _ = job.corpus.read_cneg(negatives)
            self.assertEqual(len(reserved), 6)
            booked = {s["id"] for s in reserved}
            self.assertEqual({s["id"] for s in header["streams"]}, {s["id"] for s in streams} - booked)
            self.assertEqual(len(header["streams"]), 9)
            self.assertEqual({(s["kind"], s["split"]) for s in header["streams"]},
                             {(kind, split) for split in job.corpus.SPLITS for kind in ("noise", "speech")})
            self.assertEqual(len(list((work / "noise").glob("*.wav"))), 3)
            self.assertEqual(len(list((work / "speech").glob("*.wav"))), 3)

            noise = next(s for s in streams if s["kind"] == "noise" and s["split"] == "train" and s["id"] in booked)
            other = next(s for s in streams if s["kind"] == "noise" and s["split"] == "test" and s["id"] not in booked)
            # Appending trailing zero bytes changes source_sha256 while keeping identical decoded PCM.
            (root / other["path"]).write_bytes((root / noise["path"]).read_bytes() + b"\x00\x00")
            work = root / "duplicate"
            work.mkdir()
            with self.assertRaisesRegex(job.corpus.CorpusError, "corpus audio duplicates an enrollment take"):
                job.prepare_negatives(opts, manifest, work, work, exporter)

            with self.assertRaisesRegex(job.corpus.CorpusError, "not enough distinct speech files"):
                job.reserve_enrollment([s for s in streams if s["kind"] != "speech"], opts.seed)

            with self.assertRaisesRegex(job.corpus.CorpusError, "at least two noise files in test"):
                job.reserve_enrollment([s for s in streams if s["kind"] != "noise" or s["split"] != "test"], opts.seed)

    def test_terminal_status_bar_scroll_region_and_progress(self):
        class FakeTTY(io.StringIO):
            def isatty(self) -> bool:
                return True

        orig_term = os.environ.get("TERM")
        orig_nocolor = os.environ.get("NO_COLOR")
        os.environ["TERM"] = "xterm-256color"
        os.environ.pop("NO_COLOR", None)
        try:
            # Non-TTY stream must stay inactive.
            bar_nontty = job._TerminalStatusBar()
            bar_nontty.start(io.StringIO())
            self.assertFalse(bar_nontty.active)
            bar_nontty.stop()

            # TTY stream sets scroll region 1..22, draws light-blue rows 23 & 24, tracks progress, and restores \033[r.
            tty = FakeTTY()
            bar = job._TerminalStatusBar()
            cur_size = [os.terminal_size((80, 24))]
            bar._size_fn = lambda fallback=(80, 24): cur_size[0]
            bar.start(tty)
            try:
                self.assertTrue(bar.active)
                bar.observe_line("synthetic-wakeword: renting Vast.ai offer 123 (RTX_4090, $0.450/hr, 16 vCPU, US)")
                bar.observe_line("bootstrap: audio.cpp ready")
                self.assertGreaterEqual(bar._fraction, 0.16)
                bar.observe_line("synthetic-wakeword: generated 48/96 verified positive takes (asr_rej=1, trim_rej=0)")
                bar.observe_line("  train       50%")
                bar.write_line("plain log line")
                self.assertGreater(bar._fraction, 0.80)
                self.assertIn("Training candidate wakeword classifiers (50%)", bar._description)
                # Terminal resize clears old bar rows and re-anchors cursor to rows-2.
                cur_size[0] = os.terminal_size((100, 30))
                bar.set_progress(0.85, "Resized check")
            finally:
                bar.stop()
            self.assertFalse(bar.active)
            rendered = tty.getvalue()
            self.assertIn("\033[1;22r", rendered)          # scroll region reserves bottom 2 lines
            self.assertIn("\033[23;1H\033[1;38;5;117m", rendered)  # light-blue description on line rows-1
            self.assertIn("\033[24;1H\033[38;5;117m[", rendered)   # light-blue progress bar on line rows
            self.assertIn("plain log line\n", rendered)
            self.assertIn("\033[1;28r\033[28;1H", rendered)        # resize re-anchors cursor inside scroll region
            self.assertIn("\033[r", rendered)             # scroll region restored cleanly on stop

            # Streaming subprocess with CRLF (\r\n), CR overwrites, and ANSI clear-screen codes must
            # preserve real log lines, advance progress, and never pass \x1b[2J through to the TTY.
            self.assertEqual(job._sanitize_stream_line(b"preflight OK: RTX 4090\r"), "preflight OK: RTX 4090")
            self.assertEqual(job._sanitize_stream_line(b"step 5%\rstep 10%\r"), "step 10%")
            self.assertIsNone(job._sanitize_stream_line(b"\x1b[2J\x1b[H"))
            self.assertIsNone(job._sanitize_stream_line(b"\r"))
            self.assertEqual(job._sanitize_stream_line(b""), "")

            stream_tty = FakeTTY()
            orig_bar = job._STATUS_BAR
            stream_bar = job._TerminalStatusBar()
            stream_bar._size_fn = lambda fallback=(80, 24): os.terminal_size((80, 24))
            job._STATUS_BAR = stream_bar
            try:
                stream_bar.start(stream_tty)
                py_emitter = (
                    "import sys; "
                    "sys.stdout.buffer.write("
                    "b'\\x1b[2J\\x1b[H\\r\\n'"
                    "b'bootstrap: apt packages ready\\r\\n'"
                    "b'\\x1b[32mpreflight OK: NVIDIA RTX 4090\\x1b[0m\\r\\n'"
                    "b'  train       25%\\r  train       60%\\r\\n'); "
                    "sys.stdout.buffer.flush()"
                )
                rc = job._run_streaming_to_bar([sys.executable, "-c", py_emitter], timeout=10.0)
                self.assertEqual(rc, 0)
                self.assertGreater(stream_bar._fraction, 0.85)
                self.assertIn("Training candidate wakeword classifiers (60%)", stream_bar._description)
            finally:
                stream_bar.stop()
                job._STATUS_BAR = orig_bar
            stream_out = stream_tty.getvalue()
            self.assertIn("preflight OK: NVIDIA RTX 4090\n", stream_out)
            self.assertIn("  train       60%\n", stream_out)
            self.assertNotIn("\x1b[2J", stream_out)
        finally:
            if orig_term is None:
                os.environ.pop("TERM", None)
            else:
                os.environ["TERM"] = orig_term
            if orig_nocolor is not None:
                os.environ["NO_COLOR"] = orig_nocolor


if __name__ == "__main__":
    unittest.main()
