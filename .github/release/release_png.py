"""Read the bounded PNG inputs supported by the V1 source guard."""

import re
import struct
import zlib


SIGNATURE = b'\x89PNG\r\n\x1a\n'
PLAIN_CHUNKS = {b'IHDR', b'PLTE', b'IEND', b'tRNS', b'pHYs', b'gAMA', b'sRGB',
                b'cHRM', b'bKGD', b'sBIT', b'tIME', b'tEXt', b'eXIf', b'hIST'}
MAX_INFLATED = 16 * 1024 * 1024
NONPRINTING = re.compile(rb'[^\x20-\x7e\n\r\t]+')


def inflate(data):
    decoder = zlib.decompressobj()
    clear = decoder.decompress(data, MAX_INFLATED + 1)
    if len(clear) > MAX_INFLATED or not decoder.eof or decoder.unused_data or decoder.unconsumed_tail:
        raise ValueError('invalid or oversized PNG compressed chunk')
    return clear


def chunks(data):
    if not data.startswith(SIGNATURE):
        raise ValueError('invalid PNG signature')
    offset = len(SIGNATURE)
    while offset + 12 <= len(data):
        length, kind = struct.unpack_from('>I4s', data, offset)
        end = offset + 12 + length
        if end > len(data):
            break
        body = data[offset + 8:end - 4]
        if zlib.crc32(kind + body) != struct.unpack_from('>I', data, end - 4)[0]:
            raise ValueError('invalid PNG checksum')
        yield kind, body
        if kind == b'IEND':
            if body or end != len(data):
                raise ValueError('invalid PNG end')
            return
        offset = end
    raise ValueError('incomplete PNG')


def text_chunk(kind, body):
    _, separator, data = body.partition(b'\0')
    if not separator:
        raise ValueError('invalid PNG text header')
    if kind in (b'zTXt', b'iCCP'):
        if not data.startswith(b'\0'):
            raise ValueError('unsupported PNG compression')
        return inflate(data[1:])
    if data[:2] not in (b'\0\0', b'\x01\0'):
        raise ValueError('invalid PNG international text flags')
    fields = data[2:].split(b'\0', 2)
    if len(fields) != 3:
        raise ValueError('invalid PNG international text header')
    return inflate(fields[2]) if data[0] else fields[2]


def projections(data):
    """Scan printable runs in raw bytes and every supported compressed payload."""
    parsed = iter(chunks(data))
    kind, header = next(parsed, (None, b''))
    if kind != b'IHDR' or len(header) != 13:
        raise ValueError('missing PNG image header')
    # Do not concatenate printable runs across unrelated bytes or chunks.
    yield NONPRINTING.sub(b'\n', data)
    pixels = []
    for kind, body in parsed:
        if kind == b'IDAT':
            pixels.append(body)
        elif kind in (b'zTXt', b'iTXt', b'iCCP'):
            yield NONPRINTING.sub(b'\n', text_chunk(kind, body))
        elif kind == b'IHDR':
            raise ValueError('duplicate PNG image header')
        elif kind not in PLAIN_CHUNKS:
            raise ValueError('unsupported PNG chunk')
    if not pixels:
        raise ValueError('missing PNG pixels')
    yield NONPRINTING.sub(b'\n', inflate(b''.join(pixels)))
