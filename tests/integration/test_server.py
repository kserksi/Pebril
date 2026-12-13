#!/usr/bin/env python3
"""Foundation end-to-end checks use automatically cleaned temporary directories, preserving user configuration and databases."""
from contextlib import contextmanager
import json
import os
from pathlib import Path
import secrets
import select
import shutil
import socket
import subprocess
import tempfile
import time
import urllib.request

from test_admin_reset import fixture as legacy_database
from test_uploads import Client

ROOT = Path(__file__).resolve().parents[2]
OUTPUT = Path(os.environ.get('PEBRIL_TEST_OUTPUT', str(ROOT / 'dist')))


def wait_status(port, process):
    deadline = time.monotonic() + 8
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise AssertionError(f'Service exited early: {process.returncode}')
        try:
            with urllib.request.urlopen(f'http://127.0.0.1:{port}/api/v1/status', timeout=0.4) as response:
                assert response.headers['Cache-Control'] == 'no-store'
                return json.load(response)
        except OSError:
            time.sleep(0.05)
    raise AssertionError('Service did not become ready promptly')


@contextmanager
def serving(root, env, port):
    executable = root / 'pebril'
    with (root / 'server.log').open('a') as log:
        process = subprocess.Popen([str(executable)], env=env, cwd='/', stdout=log, stderr=log)
        try:
            status = wait_status(port, process)
            yield process, status
        finally:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
                raise AssertionError('SIGTERM did not terminate the service promptly')
        assert process.returncode == 0


def smtp_preflight(root, env):
    """Exercise direct preflight and serving without contacting a mail provider."""
    shutil.copy2(OUTPUT / 'pebril.sh', root / 'pebril.sh')
    settings = root / '.env'
    settings.touch(mode=0o600)
    login, password = secrets.token_hex(12), secrets.token_hex(24)
    sender = 'sender@example.test'
    with socket.socket() as smtp:
        smtp.bind(('127.0.0.1', 0))
        smtp.listen()
        with socket.socket() as reservation:
            reservation.bind(('127.0.0.1', 0))
            port = reservation.getsockname()[1]
        address = f'127.0.0.1:{smtp.getsockname()[1]}'
        settings.write_text(f'PEBRIL_LISTEN=127.0.0.1:{port}\nPEBRIL_SMTP_ADDRESS={address}\n'
                            f'PEBRIL_SMTP_MODE=tls\nPEBRIL_SMTP_FROM={sender}\nPEBRIL_SMTP_PASSWORD={password}\n')

        def run(command, **overrides):
            binary = root / ('pebril.sh' if command == '--check' else 'pebril')
            result = subprocess.run([str(binary), command], env=dict(env, **overrides), cwd='/',
                                    stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=30)
            for value in (address, sender, login, password):
                assert value not in result.stdout + result.stderr, 'SMTP value leaked into diagnostics'
            return result

        def check(status, **overrides):
            result = run('check', **overrides)
            assert (result.returncode == 0) == (status != 'invalid')
            report = json.loads(result.stdout)
            assert report['smtp'] == status and report['ready']
            assert report['database'] == {'backend': 'sqlite', 'connection_ready': True}
            assert report['storage'] == {'backend': 'local', 'connection_ready': True}

        def reject(**overrides):
            check('invalid', **overrides)
            result = run('serve', **overrides)
            assert result.returncode != 0 and 'SMTP' in result.stderr
            assert not (root / 'data').exists(), 'Bad mail settings must not initialize business data'

        # The runtime launcher and offline commands remain independent of SMTP.
        assert run('--check').returncode == 0
        assert run('version').returncode == 0
        for command in ('reset-admin', 'recover-database', 'migrate'):
            result = run(command)
            assert result.returncode != 0 and 'SMTP' not in result.stderr
        reject()  # Password without a username.
        reject(PEBRIL_SMTP_USERNAME=login, PEBRIL_SMTP_MODE='loopback')
        reject(PEBRIL_SMTP_USERNAME=login, PEBRIL_SMTP_ADDRESS='bad host:25')
        reject(PEBRIL_SMTP_USERNAME=login, PEBRIL_SMTP_ADDRESS='127.0.0.1:65536')
        reject(PEBRIL_SMTP_ADDRESS='192.0.2.1:25', PEBRIL_SMTP_MODE='loopback', PEBRIL_SMTP_PASSWORD='')
        reject(PEBRIL_SMTP_USERNAME=login, PEBRIL_SMTP_FROM='invalid')
        reject(PEBRIL_SMTP_USERNAME=login, PEBRIL_SMTP_MODE='plain')
        legacy = root / 'legacy'
        legacy.mkdir()
        records = legacy_database(legacy)
        original = (records / 'pebril.db').read_bytes()
        reject(PEBRIL_DB_DIR=str(records))
        assert (records / 'pebril.db').read_bytes() == original
        assert list(records.iterdir()) == [records / 'pebril.db'], 'Startup opened the legacy database before SMTP validation'

        # The file must stay private even when the password is overridden.
        settings.chmod(0o640)
        reject(PEBRIL_SMTP_MODE='loopback', PEBRIL_SMTP_PASSWORD='')
        settings.chmod(0o600)
        for mode in ('tls', 'starttls', 'loopback'):
            overrides = {'PEBRIL_SMTP_MODE': mode}
            if mode == 'loopback':
                overrides['PEBRIL_SMTP_PASSWORD'] = ''
            else:
                overrides['PEBRIL_SMTP_USERNAME'] = login
            check('configured', **overrides)
            assert not (root / 'data').exists()
            with serving(root, dict(env, PEBRIL_DATA_DIR='configured', **overrides), port):
                client = Client(f'http://127.0.0.1:{port}')
                assert client.request('/api/v1/account')[0]['email_available']
        assert not select.select([smtp], [], [], 0)[0], 'Static SMTP validation opened a connection'
        log = (root / 'server.log').read_text()
        for value in (address, sender, login, password):
            assert value not in log, 'SMTP value leaked into startup logs'
    return port


def main():
    (ROOT / '.build').mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='integration-', dir=ROOT / '.build') as temporary:
        root = Path(temporary)
        executable = root / 'pebril'
        shutil.copy2(OUTPUT / 'pebril', executable)
        shutil.copytree(OUTPUT / 'bin', root / 'bin', symlinks=True)
        if runtime := os.environ.get('PEBRIL_TEST_RUNTIME'):
            shutil.copy2(runtime, root / 'bin/libvips.so.42')
        # Start from another working directory to verify paths remain relative to the executable.
        env = {k: v for k, v in os.environ.items() if not k.startswith('PEBRIL_')}
        assert subprocess.check_output([str(executable), 'version'], env=env, cwd='/').decode().strip() == (ROOT / 'VERSION').read_text().strip()
        check = subprocess.run([str(executable), 'check'], env=env, cwd='/', capture_output=True, text=True, timeout=180)
        assert check.returncode == 0, check.stderr
        capability = json.loads(check.stdout)
        assert capability['smtp'] == 'disabled'
        assert capability['ready'] and capability['raster'] and capability['svg'] and capability['gif']
        assert not list((root / 'bin').glob('.probe-*'))
        assert (root / 'bin/pebril-image-worker').exists()
        assert not (root / 'data/db/pebril.db').exists(), 'check must not create the application database'
        port = smtp_preflight(root, env)
        (root / '.env').write_text(f'PEBRIL_LISTEN=127.0.0.1:{port}\n')
        with serving(root, env, port) as (process, status):
            client = Client(f'http://127.0.0.1:{port}')
            credentials = {'username': secrets.token_hex(8), 'password': secrets.token_urlsafe(24)}
            client.request('/api/v1/initialize', 'POST', credentials)
            client.request('/api/v1/logout', 'POST')
            client.request('/api/v1/login', 'POST', credentials)
            assert not client.request('/api/v1/account')[0]['email_available']
            registration = {'username': secrets.token_hex(8), 'email': 'member@example.test'}
            Client(client.origin).request('/api/v1/email/register/start', 'POST', registration, expected=503)
            assert status['sqlite'] and status['stage'] == 'conversion'
            for route, asset in [('/', 'index.html'), ('/login', 'index.html'), ('/app.js', 'app.js'), ('/style.css', 'style.css')]:
                with urllib.request.urlopen(f'http://127.0.0.1:{port}' + route, timeout=2) as response:
                    assert response.read() == (ROOT / 'internal/server/web' / asset).read_bytes(), 'Embedded account UI differs from current source'
                    if asset.endswith('.js'):
                        assert response.headers.get_content_type() == 'text/javascript'
            revision = status['config_revision']
            (root / 'replacement.json').write_text('{"static_quality":73}')
            (root / 'replacement.json').replace(root / 'config.json')
            deadline = time.monotonic() + 3
            while time.monotonic() < deadline:
                if wait_status(port, process)['config_revision'] > revision:
                    break
                time.sleep(0.05)
            else:
                raise AssertionError('Hot reload was not applied')
            revision = wait_status(port, process)['config_revision']
            (root / 'config.json').write_text('{"static_quality":101}')
            time.sleep(0.3)
            assert wait_status(port, process)['config_revision'] == revision
            assert (root / 'data/db/pebril.db').exists()
        invalid = subprocess.run([str(executable)], env=env, cwd='/', capture_output=True, timeout=5)
        assert invalid.returncode != 0, 'Invalid startup configuration must fail'
        (root / 'config.json').write_text('{}')
        avif_env = dict(env, PEBRIL_AVIF='true')
        avif = subprocess.run([str(executable), 'check'], env=avif_env, cwd='/', capture_output=True, timeout=180)
        assert avif.returncode == 0, avif.stderr
        assert json.loads(avif.stdout)['avif_enabled']
        rust = root / 'bin/libpebril_native.so'
        rust.rename(root / 'bin/library.hidden')
        missing = subprocess.run([str(executable), 'check'], env=env, cwd='/', capture_output=True, timeout=180)
        assert missing.returncode == 0, missing.stderr
        assert rust.exists(), 'Embedded Rust library was not restored'
        assert not list((root / 'bin').glob('.probe-*'))
    print('Integration passed: native probes, SMTP preflight, startup, cwd-independent paths, hot reload, invalid configuration, library recovery, enabled AVIF, and SIGTERM shutdown.')

if __name__ == '__main__':
    main()
