#!/usr/bin/env python3
"""Tests for automatic Vast.ai orchestration, dataset filtering, and negative boundaries."""

import argparse
import io
import json
import os
import random
import shutil
import struct
import sys
import tarfile
import tempfile
import threading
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
        # out even when passed by the user, while distinct confusables stay.
        marusya_confs = {
            job.normalize_transcript(c)
            for c in job.generate_confusables("Маруся", "ru", ["маруська", "мируся", "маршрутка", "бабуся"])
        }
        self.assertNotIn("маруська", marusya_confs)
        self.assertNotIn("мируся", marusya_confs)
        self.assertIn("маршрутка", marusya_confs)
        self.assertIn("бабуся", marusya_confs)

        phrases = job.everyday_negatives("Таймер", "ru")
        for p in phrases:
            self.assertNotIn("таймер", job.normalize_transcript(p))

        self.assertTrue(job.asr_matches_word("Командир!", "Командир"))
        self.assertTrue(job.asr_matches_word("Commandir", "Командир"))
        self.assertTrue(job.asr_matches_word("камандир", "Командир"))
        self.assertFalse(job.asr_matches_word("Маруся, привет", "Маруся"))
        self.assertFalse(job.asr_matches_word("Маруся Маруся", "Маруся"))
        self.assertFalse(job.asr_matches_word("включи свет на кухне", "Командир"))
        self.assertFalse(job.asr_matches_word("", "Командир"))

        self.assertTrue(job.asr_contains_exact_word("эй командир привет", "Командир"))
        self.assertFalse(job.asr_contains_exact_word("командировка завтра", "Командир"))

    def test_room_floor_padding_replaces_digital_silence(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            src = root / "speech.wav"
            dst = root / "padded.wav"
            write_clip(src, seed=1, amp=8000, frames=8000)
            rng_room = random.Random(42)
            room_clip = [rng_room.randrange(-2000, 2000) for _ in range(16000)]
            job._mix_room_floor_wav(src, dst, [room_clip], random.Random(7), lead_samples=4000, tail_samples=4000)
            samples = job._read_pcm16_wav(dst)
            self.assertEqual(len(samples), 16000)
            lead_nonzero = sum(1 for v in samples[:4000] if v != 0)
            tail_nonzero = sum(1 for v in samples[12000:] if v != 0)
            self.assertGreater(lead_nonzero, 3500)
            self.assertGreater(tail_nonzero, 3500)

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
            tsv.write_text("1\tclip1.wav\tПривет командир\tпривет командир\n2\tclip2.wav\tПросто фраза\tпросто фраза\n", encoding="utf-8")
            trans = fetcher.load_fleurs_transcripts(tsv, root)
            self.assertIn("командир", trans["clip1.wav"].lower())
            self.assertNotIn("командир", trans["clip2.wav"].lower())

    def test_parallel_download_many_runs_concurrently(self):
        in_flight = 0
        max_in_flight = 0
        lock = threading.Lock()
        barrier = threading.Barrier(3, timeout=3.0)

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                return

            def do_GET(self):
                nonlocal in_flight, max_in_flight
                with lock:
                    in_flight += 1
                    max_in_flight = max(max_in_flight, in_flight)
                try:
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
        finally:
            server.shutdown()
            server.server_close()

    def test_vast_client_lifecycle_over_mock_http(self):
        calls = []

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
                else:
                    self._send(410, {"error": "offer gone"})

            def do_GET(self):
                calls.append(("GET", self.path, self.headers.get("Authorization"), None))
                self._send(200, {"instances": {"id": 555, "actual_status": "running", "ssh_host": "ssh1.vast.ai", "ssh_port": 22222}})

            def do_DELETE(self):
                calls.append(("DELETE", self.path, self.headers.get("Authorization"), None))
                self._send(200, {"success": True})

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = job.VastClient("secret-token", base_url=f"http://127.0.0.1:{server.server_port}")
            offers = client.search_offers(min_vram_gb=20, disk_gb=40, max_price=0.8)
            self.assertEqual(len(offers), 1)
            inst_id = client.create_instance(101, image="pytorch/pytorch:latest", disk_gb=40, label="test")
            self.assertEqual(inst_id, 555)
            client.attach_ssh_key(inst_id, "ssh-ed25519 AAAA test@host")
            info = client.get_instance(inst_id)
            self.assertEqual(info["ssh_host"], "ssh1.vast.ai")
            self.assertEqual(info["ssh_port"], 22222)
            client.destroy_instance(inst_id)
        finally:
            server.shutdown()
            server.server_close()

        self.assertEqual([c[0] for c in calls], ["POST", "PUT", "POST", "GET", "DELETE"])
        for _, _, auth, _ in calls:
            self.assertEqual(auth, "Bearer secret-token")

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
            other = next(s for s in streams if s["kind"] == "noise" and s["split"] == "train" and s["id"] not in booked)
            (root / other["path"]).write_bytes((root / noise["path"]).read_bytes())
            work = root / "duplicate"
            work.mkdir()
            with self.assertRaisesRegex(job.corpus.CorpusError, "corpus audio duplicates an enrollment take"):
                job.prepare_negatives(opts, manifest, work, work, exporter)

            with self.assertRaisesRegex(job.corpus.CorpusError, "not enough distinct speech files"):
                job.reserve_enrollment([s for s in streams if s["kind"] != "speech"], opts.seed)

            with self.assertRaisesRegex(job.corpus.CorpusError, "at least two noise files in test"):
                job.reserve_enrollment([s for s in streams if s["kind"] != "noise" or s["split"] != "test"], opts.seed)


if __name__ == "__main__":
    unittest.main()
