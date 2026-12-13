"""Run after make build: python3 internal/abitest/routing.py /path/to/cli-proxy-api"""

import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

PLUGIN = 'cpa-subscription-sharing'
ADMIN = '/v0/management/' + PLUGIN
calls = []
fail_preferred = threading.Event()


class Upstream(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        calls.append(self.headers['Authorization'].split()[-1])
        if calls[-1] == 'preferred' and fail_preferred.is_set():
            self.send_error(503)
            return
        stream = body.get('stream')
        key = 'delta' if stream else 'message'
        data = json.dumps({'id': 'chatcmpl-test', 'model': 'route-test', 'created': 1,
                           'object': 'chat.completion.chunk' if stream else 'chat.completion',
                           'choices': [{'index': 0, key: {'role': 'assistant', 'content': 'ok'},
                                        'finish_reason': 'stop'}]})
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream' if stream else 'application/json')
        self.end_headers()
        self.wfile.write((f'data: {data}\n\ndata: [DONE]\n\n' if stream else data).encode())


def verify(root, upstream, strategy):
    with ThreadingHTTPServer(('127.0.0.1', 0), Upstream) as reservation:
        port = reservation.server_port
    sticky = strategy == 'affinity'
    config = root / 'config.yaml'
    config.write_text(f'''config-version: 8
server: {{host: 127.0.0.1, port: {port}}}
management: {{secret-key: local-admin, disable-control-panel: true}}
access: {{api-keys: [scoped, free]}}
oauth: {{auth-dir: "{root}/auth"}}
routing: {{strategy: {'round-robin' if sticky else strategy}, session-affinity: {str(sticky).lower()}}}
plugins:
  enabled: true
  dir: "{root}/plugins"
  configs:
    {PLUGIN}: {{enabled: true, data_dir: "{root}/{strategy}"}}
api-keys:
  openai-compatibility:
''' + ''.join(f'''    - name: {name}
      priority: {priority}
      base-url: http://127.0.0.1:{upstream.server_port}/{name}/v1
      keys: [{{api-key: {name}, weight: {3 if name == 'a' else 1}}}]
      models: [{{name: route-test}}]
''' for name, priority in [('denied', 20), ('preferred', 10), ('a', 0), ('b', 0)]))

    def request(path, data=None, key='local-admin', method=None):
        req = Request(f'http://127.0.0.1:{port}' + path, method=method,
                      data=json.dumps(data).encode() if data is not None else None,
                      headers={'Authorization': 'Bearer ' + key, 'Content-Type': 'application/json'})
        if sticky:
            req.add_header('X-Session-ID', 'same-session')
        with urlopen(req, timeout=5) as response:
            return response.read()

    def policy(*names):
        state = json.loads(request(ADMIN + '/state'))
        request(ADMIN + '/keys/policy', {
            'revision': state['revision'], 'primary': [indexes[n] for n in names],
            'caller_scope': hashlib.sha256(b'cli-proxy-api:caller-scope:v1\0scoped').hexdigest(),
        }, method='PUT')

    def run(key='scoped', path='/v1/chat/completions', stream=False):
        msg = {'role': 'user', 'content': 'test'}
        data = {'model': 'route-test', 'messages': [msg], 'stream': stream, 'max_tokens': 16}
        if path == '/v1/responses':
            data = {'model': 'route-test', 'input': 'test', 'stream': stream}
        if path.startswith('/v1beta/'):
            data = {'contents': [{'role': 'user', 'parts': [{'text': 'test'}]}]}
        calls.clear()
        request(path, data, key)
        assert len(calls) == (2 if fail_preferred.is_set() else 1), (path, calls)
        return calls[-1]

    with (root / 'server.log').open('w') as log:
        proc = subprocess.Popen([Path(sys.argv[1]).resolve(), '-local-model', '-config', config],
                                cwd=root, env=dict(os.environ, HOME=str(root)), stdout=log, stderr=log)
        try:
            for _ in range(100):
                try:
                    state = json.loads(request(ADMIN + '/state'))
                    indexes = {c['name'].split(':')[1]: c['auth_index'] for c in state['connections']}
                    if len(indexes) == 4:
                        break
                except URLError:
                    pass
                if proc.poll() is not None:
                    raise RuntimeError('CPA exited during startup')
                time.sleep(.1)
            else:
                raise RuntimeError('CPA did not load four connections')
            if sticky:
                policy('a', 'b')
                bound = run()
                assert bound in ('a', 'b'), bound
                assert run() == bound, calls
                policy('preferred')
                assert run() == 'preferred', calls
                print('Session affinity respected policy revocation')
                return
            policy('b', 'a', 'preferred')
            assert run('free') == 'denied', calls
            for path in ['/v1/chat/completions', '/v1/messages', '/v1/responses',
                         '/v1beta/models/route-test:generateContent']:
                for stream in (False, True):
                    route = path.replace(':generateContent', ':streamGenerateContent') if stream else path
                    assert run('scoped', route, stream) == 'preferred', (route, calls)
            fail_preferred.set()
            assert run() in ('a', 'b') and calls[0] == 'preferred', calls
            fail_preferred.clear()
            policy('b', 'a')
            picks = [run() for _ in range(4)]
            assert set(picks) <= {'a', 'b'}, picks
            if strategy == 'round-robin':
                assert picks[0] != picks[1] and picks[:2] == picks[2:], picks
            elif strategy == 'weighted-round-robin':
                assert picks.count('a') == 3, picks
            else:
                assert len(set(picks)) == 1, picks
            indexes['missing'] = 'nonexistent'
            policy('missing')
            try:
                run()
            except HTTPError as error:
                # Before CPA 8.1.12 the host mapped scheduler rejections to 500.
                body = error.read()
                assert error.code in (500, 503) and b'scoped_connection_unavailable' in body and not calls, (error.code, body, calls)
                print('No eligible connections:', error.code, 'no upstream request')
            else:
                raise AssertionError('No eligible connections, but CPA sent a request')
            print(strategy, 'priority and protocol checks passed; lower tier:', picks)
        except Exception as error:
            if isinstance(error, HTTPError):
                print(error.read()[:500])
            print((root / 'server.log').read_text()[-1500:])
            raise
        finally:
            proc.terminate()
            proc.wait(timeout=10)


with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(('127.0.0.1', 0), Upstream) as server:
    root = Path(tmp)
    (root / 'plugins').mkdir()
    ext = 'dylib' if sys.platform == 'darwin' else 'so'
    shutil.copy(Path('build') / f'{PLUGIN}.{ext}', root / 'plugins')
    threading.Thread(target=server.serve_forever, daemon=True).start()
    for strategy in ('round-robin', 'fill-first', 'weighted-round-robin', 'affinity'):
        verify(root, server, strategy)
