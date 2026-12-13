#!/usr/bin/env python3
"""Host integration for the synthetic job's negative-data boundary (Go + ffmpeg)."""

import argparse
import random
import struct
import sys
import tempfile
import unittest
import wave
from pathlib import Path

import train_synthetic_wakeword as job


def write_clip(path, seed):
    rng = random.Random(seed)
    with wave.open(str(path), "wb") as stream:
        stream.setparams((1, 2, 16000, 0, "NONE", "not compressed"))
        stream.writeframes(struct.pack("<32000h", *(rng.randrange(-1000, 1000) for _ in range(32000))))


class SyntheticWakewordTest(unittest.TestCase):
    def test_existing_run_is_not_replaced(self):
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp) / "run"
            output.mkdir()
            marker = output / "word.test.json"
            marker.write_text("previous model", encoding="utf-8")
            args = ["--word", "hey capsula", "--model-id", "word.test", "--language", "en",
                    "--negatives", "/does-not-exist.json", "--output", str(output)]
            with self.assertRaisesRegex(ValueError, "output already exists"):
                job.train(argparse.Namespace(output=output))
            with self.assertRaises(SystemExit) as exc:
                job.main([*args, "--model-id", "../escaped"])
            self.assertEqual(exc.exception.code, 2)
            self.assertEqual(marker.read_text(encoding="utf-8"), "previous model")

    def test_real_corpus_keeps_enrollment_out_and_rejects_duplicate_sources(self):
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
            command = ["go", "build", "-o", exporter]
            if sys.platform == "darwin":
                command.extend(("-ldflags", "-linkmode=external"))
            job.run([*command, "./cmd/wakeword-negatives"])
            work = root / "run"
            work.mkdir()
            negatives, reserved = job.prepare_negatives(opts, work, work, exporter)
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
                job.prepare_negatives(opts, work, work, exporter)

            with self.assertRaisesRegex(job.corpus.CorpusError, "not enough distinct speech files"):
                job.reserve_enrollment([s for s in streams if s["kind"] != "speech"], opts.seed)

            with self.assertRaisesRegex(job.corpus.CorpusError, "at least two noise files in test"):
                job.reserve_enrollment([s for s in streams if s["kind"] != "noise" or s["split"] != "test"], opts.seed)

if __name__ == "__main__":
    unittest.main()
