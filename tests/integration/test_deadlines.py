#!/usr/bin/env python3
"""Loopback HTTP and SMTP checks around the ordinary request timeout."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import hashlib
import http.client
import json
import os
from pathlib import Path
from queue import Queue
import re
import secrets
import shutil
import socket
import sqlite3
import struct
import tempfile
import time
import zlib

from smtp_fixture import MailSink
from test_server import OUTPUT, ROOT, serving
from test_uploads import Client, png, wait_image


class DelayedInbox(Queue):
    """Accept the message, then hold the SMTP DATA acknowledgment."""
    def __init__(self, delays):
        super().__init__()
        self.delays = delays

    def put(self, message):
        super().put(message)
        time.sleep(self.delays[str(message['To'])])


def credentials():
    return {'username': secrets.token_hex(8), 'password': secrets.token_urlsafe(24)}


def connection(port):
    return http.client.HTTPConnection('127.0.0.1', port, timeout=40)


def headers(client):
    return {'Origin': client.origin, 'X-CSRF-Token': client.csrf,
            'Cookie': '; '.join(cookie.name + '=' + cookie.value for cookie in client.jar)}


def reuse(conn):
    previous = conn.sock
    conn.request('GET', '/healthz')
    response = conn.getresponse()
    assert response.status == 200 and response.read() and conn.sock is previous


def start_upload(conn, client, payload):
    boundary = secrets.token_hex(12)
    prefix = (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="image.png"'
              '\r\nContent-Type: image/png\r\n\r\n').encode()
    content = payload + f'\r\n--{boundary}--\r\n'.encode()
    conn.putrequest('POST', '/api/v1/uploads')
    for name, value in headers(client).items():
        conn.putheader(name, value)
    conn.putheader('Content-Type', 'multipart/form-data; boundary=' + boundary)
    conn.putheader('Content-Length', str(len(prefix) + len(content)))
    conn.endheaders()
    conn.send(prefix + content[:8])
    return content[8:]


def slow_upload(port, client, payload, rate=125000):
    with closing(connection(port)) as conn:
        start = time.monotonic()
        rest = start_upload(conn, client, payload)
        for offset in range(0, len(rest), 65536):
            block = rest[offset:offset + 65536]
            time.sleep(max(0, start + (offset + len(block)) / rate - time.monotonic()))
            conn.send(block)
        response = conn.getresponse()
        assert response.status in (201, 202)
        image = json.load(response)
        reuse(conn)
    return image['id'], time.monotonic() - start


def interrupted_uploads(port, client, user_id, data):
    def wait_for_reception(active, identifier=None):
        deadline = time.monotonic() + 5
        with closing(sqlite3.connect(data / 'db/pebril.db')) as db:
            while time.monotonic() < deadline:
                row = db.execute("SELECT id FROM images WHERE user_id=? AND state='receiving'", (user_id,)).fetchone()
                if bool(row) == active and (identifier is None or not (data / '.incoming' / identifier).exists()):
                    return row[0] if row else None
                time.sleep(0.02)
        raise AssertionError('Upload reception did not reach the expected state')

    for disconnect in (True, False):
        with closing(connection(port)) as conn:
            start = time.monotonic()
            start_upload(conn, client, png())
            identifier = wait_for_reception(True)
            if not disconnect:
                response = conn.getresponse()
                assert response.status == 400 and json.load(response)['error']
        wait_for_reception(False, identifier)
        if not disconnect:
            assert 14 <= time.monotonic() - start <= 20
    assert client.upload(png())['id']


def large_png(full_size=False):
    # Uncompressed pixel data fills both loopback TCP buffers.
    def chunk(kind, data):
        return struct.pack('>I', len(data)) + kind + data + struct.pack('>I', zlib.crc32(kind + data))
    width, height = 2048, (5117 if full_size else 2048)
    header = struct.pack('>IIBBBBB', width, height, 8, 2, 0, 0, 0)
    pixels = (b'\0' + b'\x11\x44\x22' * width) * height
    prefix = b'\x89PNG\r\n\x1a\n' + chunk(b'IHDR', header)
    data = chunk(b'IDAT', zlib.compress(pixels, 0)) + chunk(b'IEND', b'')
    if full_size:
        padding = 30 * 1024 * 1024 - len(prefix) - len(data) - 12
        prefix += chunk(b'tEXt', b'Note\0' + b'x' * (padding - 5))
    return prefix + data


def slow_download(port, client, path, original, rate):
    with closing(connection(port)) as conn:
        conn.connect()
        conn.sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 65536)
        start = time.monotonic()
        conn.request('GET', path, headers=headers(client))
        response = conn.getresponse()
        assert response.status == 200 and response.length == len(original)
        if not rate:
            # The server can close while bytes are still queued in TCP.
            time.sleep(18)
        digest = hashlib.sha256()
        total = 0
        while block := response.read(65536):
            total += len(block)
            digest.update(block)
            if rate:
                time.sleep(max(0, start + total / rate - time.monotonic()))
        if rate:
            assert digest.digest() == hashlib.sha256(original).digest()
            reuse(conn)
        else:
            assert 0 < total < len(original)
    return time.monotonic() - start


def ten_transfers(port, origin, mail, admin, path, original):
    assert len(original) == 30 * 1024 * 1024
    users = [Client(origin) for _ in range(5)]
    for client in users:
        mail.register(client, credentials())
    with ThreadPoolExecutor(max_workers=10) as pool:
        reads = [pool.submit(slow_download, port, admin, path, original, 125000) for _ in range(5)]
        writes = [pool.submit(slow_upload, port, client, original) for client in users]
        downloads = [task.result() for task in reads]
        uploads = [task.result() for task in writes]
    for client, (identifier, _) in zip(users, uploads):
        assert wait_image(client, identifier, timeout=30)['state'] == 'completed'
        assert client.request('/api/v1/images/' + identifier + '/original')[0] == original
    times = downloads + [elapsed for _, elapsed in uploads]
    assert all(251 <= elapsed < 300 for elapsed in times)
    print(f'Five uploads and five downloads of 30 MiB at 1 Mbit/s each passed in {min(times):.2f} to {max(times):.2f}s.')


def dual_verification(port, client, auxiliary, status):
    path = '/api/v1/email/add-auxiliary/start'
    body = {'email': auxiliary}
    with closing(connection(port)) as conn:
        conn.request('POST', path, json.dumps(body), {**headers(client), 'Content-Type': 'application/json'})
        response = conn.getresponse()
        assert response.status == status
        result = json.load(response)
        reuse(conn)
    client.request(path, 'POST', body, expected=429)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--throughput', action='store_true', help='Check ten simultaneous 1 Mbit/s transfers.')
    args = parser.parse_args()
    (ROOT / '.build').mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='deadlines-', dir=ROOT / '.build') as temporary, MailSink() as mail:
        root = Path(temporary)
        shutil.copy2(OUTPUT / 'pebril', root / 'pebril')
        shutil.copytree(OUTPUT / 'bin', root / 'bin', symlinks=True)
        if runtime := os.environ.get('PEBRIL_TEST_RUNTIME'):
            shutil.copy2(runtime, root / 'bin/libvips.so.42')
        with socket.socket() as reservation:
            reservation.bind(('127.0.0.1', 0))
            port = reservation.getsockname()[1]
        origin = f'http://127.0.0.1:{port}'
        (root / '.env').write_text(f'PEBRIL_LISTEN=127.0.0.1:{port}\n' + mail.deployment_settings())
        env = {k: v for k, v in os.environ.items() if not k.startswith('PEBRIL_')}
        with serving(root, env, port):
            admin = Client(origin)
            admin.request('/api/v1/initialize', 'POST', credentials())
            original = large_png(args.throughput)
            image = wait_image(admin, admin.upload(original)['id'], timeout=30)
            path = '/api/v1/images/' + image['id'] + '/original'
            if args.throughput:
                ten_transfers(port, origin, mail, admin, path, original)
                return
            member, failed, interrupted, uploader = (Client(origin) for _ in range(4))
            login, delayed = credentials(), credentials()
            mail.register(member, login)
            mail.register(failed, delayed)
            mail.register(uploader, credentials())
            uid = mail.register(interrupted, credentials())[0]['user']['id']
            primary = login['username'] + '@example.test'
            auxiliary = login['username'] + '-aux@example.test'
            other = delayed['username'] + '-aux@example.test'
            mail.mail = DelayedInbox({primary: 8, auxiliary: 9, delayed['username'] + '@example.test': 5, other: 17})
            with ThreadPoolExecutor(max_workers=6) as pool:
                good = pool.submit(dual_verification, port, member, auxiliary, 200)
                bad = pool.submit(dual_verification, port, failed, other, 503)
                upload = pool.submit(slow_upload, port, uploader, original, 655360)
                download = pool.submit(slow_download, port, admin, path, original, 524288)
                stalled = pool.submit(slow_download, port, admin, path, original, 0)
                rejected = pool.submit(interrupted_uploads, port, interrupted, uid, root / 'data')
                response = good.result()
                assert bad.result()['error']
                identifier, elapsed = upload.result()
                assert elapsed > 15 and wait_image(uploader, identifier)['state'] == 'completed'
                download.result()
                stalled.result()
                rejected.result()
            codes = {}
            for _ in range(4):
                message = mail.mail.get(timeout=3)
                codes[str(message['To'])] = re.search(r'\b[0-9]{6}\b', message.get_content())[0]
            assert response['second_code'] and other in codes
            result = member.request('/api/v1/email/add-auxiliary/finish', 'POST', {
                'challenge': response['challenge'], 'code': codes[primary], 'second_code': codes[auxiliary],
            })[0]
            assert result['verified']
    print('Deadline integration passed: continuous uploads and downloads, keep-alive, idle and disconnected'
          ' reception cleanup, dual SMTP completion and delivery timeout with throttling.')


if __name__ == '__main__':
    main()
