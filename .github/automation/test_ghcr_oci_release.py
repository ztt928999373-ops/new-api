"""Offline regressions plus an optional exact-export round trip against a loopback registry."""
import gzip
import importlib
import io
import json
import os
import subprocess
import tarfile
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlsplit
from unittest.mock import patch

oci = importlib.import_module('ghcr-oci-release')
SHA = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
LICENSES = {f'licenses/{name}': oci.sha256(Path(name).read_bytes()) for name in oci.LICENSES}


def archive_bytes(entries):
    output = io.BytesIO()
    with tarfile.open(fileobj=output, mode='w') as tar:
        for name, data in entries:
            item = tarfile.TarInfo(name)
            if data is None:
                item.type = tarfile.SYMTYPE
                item.linkname = '../not-read'
                tar.addfile(item)
            else:
                item.size = len(data)
                tar.addfile(item, io.BytesIO(data))
    return output.getvalue()


def fixture(wrong=None):
    def descriptor(data, media):
        return {'digest': oci.sha256(data), 'size': len(data), 'mediaType': media}

    def encode(data):
        return json.dumps(data, indent=2).encode() + b'\n'

    entries = [(f'licenses/{name}', Path(name).read_bytes()) for name in oci.LICENSES]
    if wrong == 'license':
        entries[-1] = (entries[-1][0], b'different license')
    if wrong == 'whiteout':
        entries.append(('licenses/.wh.LICENSE', b''))
    if wrong == 'layer-path':
        entries.append(('licenses/../LICENSE', b''))
    layer_tar = archive_bytes(entries)
    layer = gzip.compress(layer_tar, mtime=0)
    layer_desc = descriptor(layer, oci.LAYER)
    if wrong == 'layer-size':
        layer_desc['size'] += 1
    if wrong == 'layer-type':
        layer_desc['mediaType'] = oci.OCI_CONFIG
    config = encode({'os': 'linux', 'architecture': 'amd64',
        'rootfs': {'type': 'layers', 'diff_ids': [oci.sha256(layer_tar)]},
        'config': {'Entrypoint': ['/new-api'], 'Labels': {
            'org.opencontainers.image.revision': SHA, 'org.opencontainers.image.version': f'sha-{SHA}',
            'org.opencontainers.image.source': 'https://github.com/ztt928999373-ops/new-api',
            'org.opencontainers.image.licenses': 'AGPL-3.0-only'}}})
    config_desc = descriptor(config, oci.OCI_CONFIG)
    config_original = config_desc.copy()
    if wrong == 'config-size':
        config_desc['size'] -= 1
    if wrong == 'config-type':
        config_desc['mediaType'] = oci.OCI_MANIFEST
    if wrong == 'config-digest':
        config_desc['digest'] = 'sha256:' + '0' * 64
    manifest = encode({'schemaVersion': 2, 'mediaType': oci.OCI_MANIFEST,
                       'config': config_desc, 'layers': [layer_desc]})
    manifest_desc = descriptor(manifest, oci.OCI_MANIFEST)
    manifest_desc['platform'] = {'os': 'linux', 'architecture': 'amd64'}
    if wrong == 'platform':
        manifest_desc['platform']['architecture'] = 'arm64'
    index = encode({'schemaVersion': 2, 'mediaType': oci.OCI_INDEX, 'manifests': [manifest_desc]})
    metadata = {'containerimage.digest': manifest_desc['digest'],
                'containerimage.config.digest': config_original['digest'],
                'containerimage.descriptor': {**manifest_desc}}
    if wrong == 'no-descriptor':
        del metadata['containerimage.descriptor']
    elif wrong == 'no-metadata':
        metadata = {}
    elif wrong == 'metadata-config':
        metadata['containerimage.config.digest'] = manifest_desc['digest']
    elif wrong == 'metadata-descriptor':
        metadata['containerimage.descriptor']['digest'] = config_original['digest']
    elif wrong == 'metadata-size':
        metadata['containerimage.descriptor']['size'] -= 1
    elif wrong == 'metadata-type':
        metadata['containerimage.descriptor']['mediaType'] = 'application/vnd.docker.distribution.manifest.v2+json'
    elif wrong == 'metadata-digest':
        metadata['containerimage.digest'] = 'sha256:' + '0' * 64
    members = [('index.json', index), ('oci-layout', b'{"imageLayoutVersion":"1.0.0"}')]
    for name, desc, data in [('manifest', manifest_desc, manifest), ('config', config_original, config), ('layer', layer_desc, layer)]:
        path = 'blobs/sha256/' + desc['digest'][7:]
        members.append((path, data + b'x' if wrong == name else data))
        if wrong == f'duplicate-{name}':
            members.append((path, data))
    if wrong == 'duplicate-index':
        members.append(members[0])
    if wrong == 'path':
        members.append(('../outside', b'not extracted'))
    if wrong == 'symlink':
        members[-1] = (members[-1][0], None)
    raw = archive_bytes(members)
    if wrong == 'truncated':
        raw = raw[:2500]
    if wrong == 'trailing-data':
        raw += b'hidden'
    if wrong == 'duplicate-json':
        raw = archive_bytes([('index.json', index.replace(b'"schemaVersion":', b'"schemaVersion": 9, "schemaVersion":')), *members[1:]])
    return raw, metadata, manifest


class MockRegistry:
    """Only listens on loopback, verifies content digests and never accepts a tag write."""

    def __init__(self, case=None, on_auth=lambda: None):
        self.blobs = {}
        self.manifests = {}
        self.calls = []
        base = '/v2/' + oci.REPOSITORY
        mock = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def reply(self, code, content=b'', **headers):
                self.send_response(code)
                for key, value in headers.items():
                    self.send_header(key.replace('_', '-'), value)
                if 'Content_Length' not in headers:
                    self.send_header('Content-Length', str(len(content)))
                self.end_headers()
                if self.command != 'HEAD':
                    self.wfile.write(content)

            def process(self):
                path = urlsplit(self.path)
                data = self.rfile.read(int(self.headers.get('Content-Length', 0)))
                mock.calls.append((self.command, self.path))
                if self.command == 'GET' and path.path == '/token':
                    on_auth()
                    self.reply(200, b'{"token":"synthetic-bearer"}')
                elif self.headers.get('Authorization') != 'Bearer synthetic-bearer':
                    self.reply(401)
                elif self.command == 'HEAD' and path.path.startswith(base + '/manifests/sha-'):
                    self.reply(200 if case == 'tag-exists' else 404)
                elif self.command == 'HEAD' and path.path.startswith(base + '/blobs/'):
                    key = path.path.rsplit('/', 1)[1]
                    if key in mock.blobs:
                        self.reply(200, Docker_Content_Digest=key, Content_Length=str(len(mock.blobs[key])))
                    else:
                        self.reply(404)
                elif self.command == 'POST' and path.path == base + '/blobs/uploads/':
                    if case == 'redirect-upload':
                        self.reply(307, Location='http://127.0.0.1:1/elsewhere')
                    else:
                        self.reply(202, Location=f'{base}/blobs/uploads/session?_state=safe')
                elif self.command == 'PUT' and path.path == base + '/blobs/uploads/session':
                    key, = parse_qs(path.query)['digest']
                    if key != oci.sha256(data):
                        self.reply(400)
                        return
                    mock.blobs[key] = data
                    self.reply(500 if case == 'partial-blob' else 201, Docker_Content_Digest=key)
                elif self.command == 'PUT' and path.path.startswith(base + '/manifests/'):
                    key = path.path.rsplit('/', 1)[1]
                    manifest = json.loads(data)
                    if (key != oci.sha256(data) or self.headers['Content-Type'] != oci.OCI_MANIFEST
                            or not all(d['digest'] in mock.blobs for d in [manifest['config'], *manifest['layers']])):
                        self.reply(400)
                        return
                    mock.manifests[key] = data
                    if case == 'lost-response':
                        self.close_connection = True
                        return
                    self.reply(201, Docker_Content_Digest=key)
                elif self.command == 'GET' and path.path.startswith(base + '/manifests/'):
                    key = path.path.rsplit('/', 1)[1]
                    if key in mock.manifests:
                        self.reply(200, mock.manifests[key])
                    else:
                        self.reply(404)
                else:
                    self.reply(400)

            do_GET = do_HEAD = do_POST = do_PUT = process

        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.origin = f'http://127.0.0.1:{self.server.server_port}'

    def __enter__(self):
        self.thread = threading.Thread(target=self.server.serve_forever, kwargs={'poll_interval': .01}, daemon=True)
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()


def locked_environment(summary):
    return {'GHCR_ACTOR': 'synthetic', 'GHCR_TOKEN': 'synthetic-only',
            'D2_ARCHIVE_DIGEST': summary['archiveDigest'], 'D2_MANIFEST_DIGEST': summary['manifestDigest'],
            'D2_CONFIG_DIGEST': summary['configDigest']}


class Release(unittest.TestCase):
    def test_reject_malformed_artifact(self):
        for wrong in ('duplicate-index', 'duplicate-config', 'duplicate-manifest', 'duplicate-layer',
                      'path', 'symlink', 'truncated', 'trailing-data', 'duplicate-json', 'config', 'manifest',
                      'layer', 'layer-size', 'layer-type', 'no-descriptor', 'no-metadata', 'metadata-config', 'metadata-descriptor',
                      'metadata-size', 'metadata-type', 'metadata-digest', 'config-size', 'config-type',
                      'config-digest', 'platform', 'license', 'whiteout', 'layer-path'):
            with self.subTest(wrong=wrong):
                raw, metadata, _ = fixture(wrong)
                with self.assertRaises((ValueError, KeyError, tarfile.TarError)):
                    oci.verify_oci(raw, metadata, LICENSES)

    def test_pre_authentication_lock_and_metadata_failure(self):
        raw, metadata, _ = fixture()
        summary, *_ = oci.verify_oci(raw, metadata, LICENSES)
        for wrong in ('replaced', 'changed', 'missing-metadata', 'damaged-json', 'manifest-lock', 'config-lock'):
            with self.subTest(wrong=wrong), tempfile.TemporaryDirectory() as tmp, MockRegistry() as registry:
                folder = Path(tmp)
                artifact = folder / 'release.tar'
                artifact.write_bytes(raw)
                if wrong == 'replaced':
                    replacement = folder / 'replacement'
                    replacement.write_bytes(fixture('license')[0])
                    replacement.replace(artifact)
                if wrong == 'changed':
                    artifact.write_bytes(raw + b'\0')
                if wrong != 'missing-metadata':
                    (folder / 'buildx.json').write_text('{' if wrong == 'damaged-json' else json.dumps(metadata))
                env = locked_environment(summary)
                if wrong in ('manifest-lock', 'config-lock'):
                    env[f'D2_{wrong.split("-")[0].upper()}_DIGEST'] = 'sha256:' + '0' * 64
                with patch.object(oci, 'REGISTRY', registry.origin), patch.dict(os.environ, env):
                    with self.assertRaises((ValueError, FileNotFoundError)):
                        oci.main('publish', folder, SHA)
                self.assertEqual(registry.calls, [])
                self.assertFalse((folder / 'push-attempted').exists())

    def test_real_upload_command_never_reopens_archive_after_authentication(self):
        raw, metadata, manifest = fixture()
        summary, _, _, blobs = oci.verify_oci(raw, metadata, LICENSES)
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            artifact = folder / 'release.tar'
            artifact.write_bytes(raw)
            (folder / 'buildx.json').write_text(json.dumps(metadata))
            # Replace the on-disk source immediately after the first network request.
            with MockRegistry(on_auth=lambda: artifact.write_bytes(b'no longer the verified bytes')) as registry:
                with patch.object(oci, 'REGISTRY', registry.origin), patch.dict(os.environ, locked_environment(summary)):
                    oci.main('publish', folder, SHA)
                self.assertEqual(registry.manifests, {summary['manifestDigest']: manifest})
                self.assertEqual(registry.blobs, blobs)
                self.assertEqual((folder / 'push-attempted').read_text().strip(), summary['manifestDigest'])
                self.assertEqual(artifact.read_bytes(), b'no longer the verified bytes')

    def test_attempt_marker_blocks_reuse_before_authentication(self):
        with tempfile.TemporaryDirectory() as tmp, MockRegistry() as registry:
            folder = Path(tmp)
            (folder / 'push-attempted').touch()
            with patch.object(oci, 'REGISTRY', registry.origin):
                with self.assertRaisesRegex(ValueError, 'D2_OCI_RETRY_REFUSED'):
                    oci.main('publish', folder, SHA)
            self.assertEqual(registry.calls, [])

    def test_transfer_rejects_changed_payload_before_authentication(self):
        raw, metadata, _ = fixture()
        summary, _, manifest, blobs = oci.verify_oci(raw, metadata, LICENSES)
        with MockRegistry() as registry:
            for candidate, content in ((manifest + b' ', blobs), (manifest, {**blobs, summary['configDigest']: b'changed'})):
                with self.assertRaisesRegex(ValueError, 'D2_TRANSFER_IDENTITY_MISMATCH'):
                    oci.transfer(summary, candidate, content, SHA,
                                 lambda: self.fail('authentication attempted'), lambda *_: self.fail('network write'),
                                 lambda: self.fail('marker written'))
            self.assertEqual(registry.calls, [])

    def test_partial_upload_and_lost_response_are_not_retried(self):
        raw, metadata, manifest = fixture()
        summary, *_ = oci.verify_oci(raw, metadata, LICENSES)
        for case, attempted, committed, blob_count in (('tag-exists', False, False, 0),
                ('redirect-upload', True, False, 0), ('partial-blob', True, False, 1), ('lost-response', True, True, 2)):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as tmp, MockRegistry(case) as registry:
                folder = Path(tmp)
                (folder / 'release.tar').write_bytes(raw)
                (folder / 'buildx.json').write_text(json.dumps(metadata))
                with patch.object(oci, 'REGISTRY', registry.origin), patch.dict(os.environ, locked_environment(summary)):
                    with self.assertRaises((ValueError, OSError)):
                        oci.main('publish', folder, SHA)
                self.assertEqual((folder / 'push-attempted').exists(), attempted)
                self.assertEqual(registry.manifests, {summary['manifestDigest']: manifest} if committed else {})
                self.assertEqual(len(registry.blobs), blob_count)
                self.assertEqual(sum(method == 'PUT' for method, _ in registry.calls), blob_count + int(committed))
                self.assertEqual(sum(path.startswith('/token?') for _, path in registry.calls), 1)

    @unittest.skipUnless(os.environ.get('D2_TEST_ARTIFACT'), 'requires the no-push Buildx OCI export')
    def test_exported_artifact_digest_preserved_in_mock_registry(self):
        source = Path(os.environ['D2_TEST_ARTIFACT'])
        raw = (source / 'release.tar').read_bytes()
        buildx = (source / 'buildx.json').read_bytes()
        summary, _, manifest, _ = oci.verify_oci(raw, json.loads(buildx), LICENSES)
        with tempfile.TemporaryDirectory() as tmp, MockRegistry() as registry:
            folder = Path(tmp)
            (folder / 'release.tar').write_bytes(raw)
            (folder / 'buildx.json').write_bytes(buildx)
            with patch.object(oci, 'REGISTRY', registry.origin), patch.dict(os.environ, locked_environment(summary)):
                oci.main('publish', folder, os.environ['RELEASE_SHA'])
            digest = summary['manifestDigest']
            from urllib.request import Request, urlopen
            with urlopen(Request(f'{registry.origin}/v2/{oci.REPOSITORY}/manifests/{digest}',
                                 headers={'Authorization': 'Bearer synthetic-bearer'}), timeout=3) as response:
                received = response.read()
            self.assertEqual(received, manifest)
            self.assertEqual(oci.sha256(received), digest)
            self.assertEqual(set(registry.blobs), {summary['configDigest'], *(d['digest'] for d in summary['layers'])})
            self.assertFalse(any(method == 'PUT' and '/manifests/sha-' in path for method, path in registry.calls))
            print(json.dumps({'registry': 'loopback-mock', 'transferredManifestDigest': digest,
                              'configDigest': summary['configDigest'], 'verifiedLayers': len(summary['layers']),
                              'manifestBytesIdentical': True, 'versionTagWrites': 0}))
