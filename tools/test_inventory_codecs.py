import struct
import tempfile
import unittest
from pathlib import Path

import inventory_codecs


class InventoryTest(unittest.TestCase):
    def test_inventory_and_boundaries(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            lib = root / 'usr/lib'
            lib.mkdir(parents=True)
            strings = b'\0libopus.so.0\0libc.so.6\0'
            header = bytearray(64)
            header[:6] = b'\x7fELF\x02\x01'
            struct.pack_into('<H', header, 18, 183)
            struct.pack_into('<Q', header, 40, 64)
            struct.pack_into('<HH', header, 58, 64, 3)
            offset = 64 + 3 * 64
            sections = bytearray(3 * 64)
            struct.pack_into('<IIQQQQIIQQ', sections, 64, 0, 3, 0, 0, offset, len(strings), 0, 0, 1, 0)
            struct.pack_into('<IIQQQQIIQQ', sections, 128, 0, 6, 0, 0, offset + len(strings), 48, 1, 0, 8, 16)
            dynamic = struct.pack('<qQqQqQ', 14, 1, 1, 14, 0, 0)
            (lib / 'libopus.so.0.1').write_bytes(header + sections + strings + dynamic)
            (lib / 'libopus.so.0').symlink_to('libopus.so.0.1')
            (lib / 'libavcodec.so.58').symlink_to('/outside')
            (lib / 'libavahi.so.1').write_bytes(b'ignored')
            (lib / 'libFLAC.so.8').write_bytes(b'invalid')
            db = root / 'lib/apk/db'
            db.mkdir(parents=True)
            (db / 'installed').write_text('P:opus\nV:1.2-r0\nF:usr/lib\nR:libopus.so.0.1\n\n')
            items = {x['path']: x for x in inventory_codecs.inventory(root)}
            elf = items['/usr/lib/libopus.so.0.1']
            self.assertEqual((elf['elf_class'], elf['machine'], elf['soname'], elf['needed']), (64, 183, 'libopus.so.0', ['libc.so.6']))
            self.assertEqual(elf['package'], {'name': 'opus', 'version': '1.2-r0'})
            self.assertEqual(items['/usr/lib/libavcodec.so.58']['symlink'], '/outside')
            self.assertEqual(items['/usr/lib/libFLAC.so.8']['error'], 'not an ELF file')
            self.assertNotIn('/usr/lib/libavahi.so.1', items)
            (root / 'usr/local').symlink_to('/outside')
            self.assertEqual(len(inventory_codecs.inventory(root)), 4)

    def test_truncated_elf(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'libopus.so.0'
            path.write_bytes(b'\x7fELF\x02\x01' + bytes(58))
            self.assertIn('invalid ELF', inventory_codecs.elf_info(path)['error'])


if __name__ == '__main__':
    unittest.main()
