"""Loopback SMTP fixture for verified registration in service integration tests."""
from email import policy
from email.parser import BytesParser
from queue import Queue
import re
from socketserver import StreamRequestHandler, ThreadingTCPServer
from threading import Thread


class MailHandler(StreamRequestHandler):
    def handle(self):
        self.wfile.write(b'220 Pebril test SMTP\r\n')
        while line := self.rfile.readline(8192):
            command = line.strip().partition(b' ')[0].upper()
            if command == b'DATA':
                self.wfile.write(b'354 End with a dot\r\n')
                data = bytearray()
                while line := self.rfile.readline(8192):
                    if line == b'.\r\n':
                        break
                    data.extend(line[1:] if line.startswith(b'..') else line)
                self.server.mail.put(BytesParser(policy=policy.default).parsebytes(bytes(data)))
            elif command == b'QUIT':
                self.wfile.write(b'221 Bye\r\n')
                return
            self.wfile.write(b'250 OK\r\n')


class MailSink(ThreadingTCPServer):
    daemon_threads = True

    def __init__(self):
        super().__init__(('127.0.0.1', 0), MailHandler)
        self.mail = Queue()
        self.thread = Thread(target=self.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.shutdown()
        self.server_close()
        self.thread.join()

    def deployment_settings(self):
        host, port = self.server_address
        return (f'PEBRIL_SMTP_ADDRESS={host}:{port}\nPEBRIL_SMTP_MODE=loopback\n'
                'PEBRIL_SMTP_FROM=sender@example.test\n')

    def start_registration(self, client, credentials, expected=200):
        email = credentials['username'] + '@example.test'
        response, _ = client.request('/api/v1/email/register/start', 'POST',
                                     {'username': credentials['username'], 'email': email}, expected=expected)
        return response

    def register(self, client, credentials):
        response = self.start_registration(client, credentials)
        message = self.mail.get(timeout=3)
        assert str(message['To']) == credentials['username'] + '@example.test'
        code = re.search(r'\b[0-9]{6}\b', message.get_content())
        assert code is not None
        return client.request('/api/v1/register', 'POST', {
            'challenge': response['challenge'], 'code': code[0], 'password': credentials['password'],
        })
