#!/usr/bin/env python3
import argparse
import json
import os
from pathlib import Path
import re
import struct

LIBRARY = re.compile(r'^lib(?:avcodec|avformat|avutil|avfilter|avdevice|swresample|swscale|opus|ogg|vorbis(?:file|enc)?|FLAC|mpg123|mad|faad|fdk-aac|sndfile|gstreamer-1\.0|gst[a-zA-Z0-9_-]+)\.so(?:\..*)?$', re.I)


def elf_info(path):
    with path.open('rb') as f:
        data = f.read()
    if len(data) < 64 or data[:4] != b'\x7fELF':
        return {'error': 'not an ELF file'}
    cls, endian = data[4], data[5]
    if cls not in (1, 2) or endian not in (1, 2):
        return {'error': 'unsupported ELF encoding'}
    order = '<' if endian == 1 else '>'
    try:
        machine = struct.unpack_from(order + 'H', data, 18)[0]
        if cls == 2:
            shoff = struct.unpack_from(order + 'Q', data, 40)[0]
            shentsize, shnum = struct.unpack_from(order + 'HH', data, 58)
            fmt, dynfmt = order + 'IIQQQQIIQQ', order + 'qQ'
        else:
            shoff = struct.unpack_from(order + 'I', data, 32)[0]
            shentsize, shnum = struct.unpack_from(order + 'HH', data, 46)
            fmt, dynfmt = order + 'IIIIIIIIII', order + 'iI'
        if shentsize < struct.calcsize(fmt) or shnum == 0:
            raise ValueError('missing section table')
        sections = [struct.unpack_from(fmt, data, shoff + i * shentsize) for i in range(shnum)]
        result = {'elf_class': cls * 32, 'machine': machine, 'soname': None, 'needed': []}
        for section in sections:
            if section[1] != 6:
                continue
            offset, size, link, entsize = section[4], section[5], section[6], section[9]
            strings = sections[link]
            start, end = strings[4], strings[4] + strings[5]
            if end > len(data) or offset + size > len(data) or entsize < struct.calcsize(dynfmt):
                raise ValueError('invalid section bounds')
            table = data[start:end]
            for pos in range(offset, offset + size, entsize):
                tag, value = struct.unpack_from(dynfmt, data, pos)
                if tag == 0:
                    break
                if tag in (1, 14):
                    if value >= len(table):
                        raise ValueError('invalid string offset')
                    stop = table.find(b'\0', value)
                    if stop < 0:
                        raise ValueError('unterminated string')
                    text = table[value:stop].decode('utf-8', 'replace')
                    if tag == 1:
                        result['needed'].append(text)
                    else:
                        result['soname'] = text
        return result
    except (IndexError, struct.error, ValueError) as exc:
        return {'error': 'invalid ELF: ' + str(exc)}


def safe_path(root, relative):
    path = root
    for part in relative.split('/'):
        path = path / part
        if path.is_symlink():
            return None
    return path


def apk_packages(root):
    database = safe_path(root, 'lib/apk/db/installed')
    if database is None or not database.is_file():
        return {}
    result = {}
    for paragraph in database.read_text(errors='replace').split('\n\n'):
        name = version = directory = None
        files = []
        for line in paragraph.splitlines():
            key, sep, value = line.partition(':')
            if not sep:
                continue
            if key == 'P':
                name = value
            elif key == 'V':
                version = value
            elif key == 'F':
                directory = value
            elif key == 'R' and directory is not None:
                files.append('/' + directory.strip('/') + '/' + value)
        if name and version:
            for filename in files:
                result[filename] = {'name': name, 'version': version}
    return result


def inventory(root):
    root = Path(root).resolve(strict=True)
    if not root.is_dir():
        raise ValueError('root must be a directory')
    packages = apk_packages(root)
    entries = []
    for base in ('lib', 'usr/lib', 'usr/local/lib'):
        directory = safe_path(root, base)
        if directory is None or not directory.is_dir():
            continue
        for current, dirs, files in os.walk(directory, followlinks=False):
            dirs[:] = sorted(d for d in dirs if not (Path(current) / d).is_symlink())
            for name in sorted(files):
                if not LIBRARY.fullmatch(name):
                    continue
                path = Path(current) / name
                relative = '/' + path.relative_to(root).as_posix()
                entry = {'path': relative}
                if path.is_symlink():
                    entry['symlink'] = os.readlink(path)
                elif path.is_file():
                    entry.update(elf_info(path))
                else:
                    continue
                if relative in packages:
                    entry['package'] = packages[relative]
                entries.append(entry)
    return sorted(entries, key=lambda item: item['path'])


def main():
    parser = argparse.ArgumentParser(description='Inventory codec libraries in an extracted root filesystem without executing them.')
    parser.add_argument('root', help='extracted root filesystem directory')
    args = parser.parse_args()
    try:
        print(json.dumps(inventory(args.root), indent=2))
    except (OSError, ValueError) as exc:
        parser.exit(1, f'{parser.prog}: {exc}\n')


if __name__ == '__main__':
    main()
