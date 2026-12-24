"""Opening several media-auth protected apps at once signs in without a CSRF 403.

Source: the Dec 23 report of "Login Failed: Unable to find a valid CSRF token"
after a dozen tabs started Dex logins together, then landed on the bare
"media auth gateway" page. This runs the pinned oauth2-proxy image with the
args rendered from the chart against a stub OIDC issuer.
"""
import base64
import http.client
import json
import tempfile
import re
import shutil
import subprocess
import threading
import time
import unittest
import urllib.parse
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

CHART = Path(__file__).resolve().parents[2] / 'system/istio-system'
APPS = ['tautulli', 'sonarr', 'radarr', 'prowlarr', 'qbittorrent', 'autobrr']
PORT = 14180


def render():
    return subprocess.run(['helm', 'template', 'istio-system', str(CHART)],
                          check=True, capture_output=True, text=True).stdout


def proxy_spec(rendered):
    block = re.search(r'- name: oauth2-proxy\n\s+image: (\S+)\n\s+args:\n((?:\s+(?:- --|#).*\n)+)', rendered)
    return block.group(1), [a.strip()[4:] for a in block.group(2).splitlines() if '- --' in a]


def b64(data):
    return base64.urlsafe_b64encode(data).rstrip(b'=').decode()


def openssl(*args, data=None):
    return subprocess.run(['openssl', *args], input=data, check=True, capture_output=True).stdout


class Issuer(BaseHTTPRequestHandler):
    """Dex stand-in: discovery, a signing key and a token endpoint that accepts any code."""
    key = None

    def log_message(self, *args):
        pass

    def id_token(self):
        base = f'http://host.docker.internal:{self.server.server_port}'
        now = int(time.time())
        head = b64(json.dumps({'alg': 'RS256', 'kid': 'k', 'typ': 'JWT'}).encode())
        claims = b64(json.dumps({'iss': base, 'sub': 'u', 'aud': 'media-stack-sso', 'iat': now,
                                 'exp': now + 600, 'email': 'admin@kleinsorge.dev',
                                 'email_verified': True}).encode())
        signature = openssl('dgst', '-sha256', '-sign', self.key, data=f'{head}.{claims}'.encode())
        return f'{head}.{claims}.{b64(signature)}'

    def jwks(self):
        modulus = openssl('rsa', '-in', self.key, '-noout', '-modulus').decode().split('=')[1].strip()
        return {'keys': [{'kty': 'RSA', 'kid': 'k', 'alg': 'RS256', 'use': 'sig',
                          'n': b64(bytes.fromhex(modulus)), 'e': 'AQAB'}]}

    def do_GET(self):
        base = f'http://host.docker.internal:{self.server.server_port}'
        body = json.dumps({'issuer': base, 'authorization_endpoint': base + '/auth',
                           'token_endpoint': base + '/token', 'jwks_uri': base + '/keys',
                           'id_token_signing_alg_values_supported': ['RS256']}) \
            if 'openid-configuration' in self.path else json.dumps(self.jwks())
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.end_headers()
        self.wfile.write(body.encode())

    def do_POST(self):
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.end_headers()
        self.wfile.write(json.dumps({'access_token': 'a', 'token_type': 'Bearer',
                                     'expires_in': 600, 'id_token': self.id_token()}).encode())


@unittest.skipUnless(shutil.which('docker') and shutil.which('helm'), 'needs docker and helm')
class MediaAuthLoginTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.rendered = render()
        image, args = proxy_spec(cls.rendered)
        cls.keys = tempfile.TemporaryDirectory()
        Issuer.key = f'{cls.keys.name}/key.pem'
        openssl('genrsa', '-out', Issuer.key, '2048')
        issuer = HTTPServer(('0.0.0.0', 0), Issuer)
        threading.Thread(target=issuer.serve_forever, daemon=True).start()
        cls.issuer = issuer
        args = [a for a in args if not a.startswith(('oidc-issuer-url', 'upstream'))]
        args += [f'oidc-issuer-url=http://host.docker.internal:{issuer.server_port}',
                 'upstream=static://200', 'cookie-secure=false']
        cls.container = subprocess.run(
            ['docker', 'run', '-d', '--add-host=host.docker.internal:host-gateway', '-p', f'{PORT}:4180',
             '-e', 'OAUTH2_PROXY_CLIENT_ID=media-stack-sso', '-e', 'OAUTH2_PROXY_CLIENT_SECRET=x',
             '-e', 'OAUTH2_PROXY_COOKIE_SECRET=0123456789abcdef0123456789abcdef',
             image, *[f'--{a}' for a in args]],
            check=True, capture_output=True, text=True).stdout.strip()
        for _ in range(50):
            try:
                if cls.get('/ping', 'auth.kleinsorge.dev')[0] == 200:
                    return
            except OSError:
                pass
            time.sleep(0.2)
        logs = subprocess.run(['docker', 'logs', cls.container], capture_output=True, text=True).stderr
        cls.tearDownClass()
        raise RuntimeError(logs)

    @classmethod
    def tearDownClass(cls):
        subprocess.run(['docker', 'rm', '-f', cls.container], capture_output=True)
        cls.issuer.shutdown()
        cls.issuer.server_close()
        cls.keys.cleanup()

    @staticmethod
    def get(path, host, jar=None):
        conn = http.client.HTTPConnection('127.0.0.1', PORT, timeout=10)
        headers = {'Host': host}
        if jar:
            headers['Cookie'] = '; '.join(f'{k}={v}' for k, v in jar.items())
        conn.request('GET', path, headers=headers)
        response = conn.getresponse()
        body = response.read().decode()
        conn.close()
        for cookie in response.headers.get_all('Set-Cookie') or []:
            name, _, rest = cookie.partition('=')
            value = rest.split(';')[0]
            if value:
                jar[name] = value
            else:
                jar.pop(name, None)
        return response.status, response.headers, body

    def start_login(self, app, jar):
        status, headers, _ = self.get('/', f'{app}.kleinsorge.dev', jar)
        self.assertEqual(status, 302, headers)
        location = urllib.parse.urlparse(headers['Location'])
        if location.path.startswith('/oauth2/start'):
            status, headers, _ = self.get('/oauth2/start?' + location.query, f'{app}.kleinsorge.dev', jar)
        return urllib.parse.parse_qs(urllib.parse.urlparse(headers['Location']).query)

    def test_every_tab_of_parallel_logins_passes_the_csrf_check(self):
        jar = {}
        states = [self.start_login(app, jar)['state'][0] for app in APPS]
        for app, state in zip(APPS, states):
            status, _, body = self.get('/oauth2/callback?code=stub&state=' + urllib.parse.quote(state),
                                       'auth.kleinsorge.dev', dict(jar))
            self.assertNotIn('CSRF', body, f'{app} login was rejected: {body[:200]}')

    def test_error_page_favicon_does_not_start_another_login(self):
        status, _, _ = self.get('/favicon.ico', 'auth.kleinsorge.dev', {})
        self.assertNotIn(status, (302, 401, 403))

    def test_dex_is_not_asked_to_show_the_grant_page_again(self):
        query = self.start_login('tautulli', {})
        self.assertNotEqual(query.get('approval_prompt'), ['force'])

    def test_each_protected_host_tells_the_proxy_its_own_name(self):
        # The Istio gateway sends no X-Forwarded-Host, so oauth2-proxy would
        # otherwise return every login to "/" on auth.kleinsorge.dev.
        for app in APPS:
            host = f'{app}.kleinsorge.dev'
            route = re.search(r'kind: HTTPRoute\nmetadata:\n  name: media-auth-%s\n(?:.*\n)*?(?:---|\Z)' % app, self.rendered)
            self.assertIsNotNone(route, host)
            self.assertRegex(route.group(0), r'name: X-Forwarded-Host\n\s+value: %s' % re.escape(host))
            self.assertIn(f'- {host}', route.group(0))


if __name__ == '__main__':
    unittest.main()
