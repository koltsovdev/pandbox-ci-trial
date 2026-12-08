"""Verify the signed public prepared-release format before using bundle contents."""

import argparse
import base64
import binascii
from dataclasses import dataclass
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import platform as host_platform
import re
import stat
import subprocess
import sys
import tarfile
import tempfile
from urllib.error import URLError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, build_opener
import zlib


MANIFEST_NAME = 'release-manifest.json'
SIGNATURES_NAME = 'release-manifest.signatures.json'
RELEASES_URL = 'https://github.com/koltsovdev/pandbox/releases/download'
PLATFORMS = ('linux/amd64', 'linux/arm64')
IMAGE_REPOSITORIES = {
    role: 'ghcr.io/koltsovdev/pandbox/' + role.replace('_', '-')
    for role in ('manager', 'tool_worker', 'sandbox_base', 'sandbox_prerequisites')
}
SHA256 = re.compile(r'[a-f0-9]{64}')
SOURCE_SHA = re.compile(r'[a-f0-9]{40}')
VERSION = re.compile(r'v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)')
PROJECT_NAME = re.compile(r'[a-z0-9]+(?:(?:-+|_{1,2})[a-z0-9]+)*')
ARCHIVE_NAME = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.tar\.gz')
ASSET_PATH = re.compile(r'deploy/[A-Za-z0-9][A-Za-z0-9._-]{0,127}')
ED25519_SPKI = bytes.fromhex('302a300506032b6570032100')
MAX_MANIFEST_BYTES = 64 * 1024
MAX_SIGNATURES_BYTES = 4096
MAX_ARCHIVE_BYTES = 64 * 1024 * 1024
MAX_TAR_BYTES = 128 * 1024 * 1024
PUBLIC_IDENTITY_BIND = '''      - type: bind
        source: "${PANDBOX_STATE_DIR:?set PANDBOX_STATE_DIR}/public/manager"
        target: /var/lib/pandbox/public-release
        read_only: true
        bind:
          create_host_path: false
'''


@dataclass(frozen=True)
class VerifiedRelease:
    version: str
    source_sha: str
    manifest_sha256: str
    platform: str
    archive_name: str
    archive_size: int
    archive_sha256: str
    installer_env_sha256: str
    assets_digest: str
    images: dict[str, str]


@dataclass(frozen=True)
class BundleFile:
    data: bytes
    executable: bool


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def matches(pattern, value):
    return isinstance(value, str) and pattern.fullmatch(value) is not None


def exact_fields(value, fields, label):
    if not isinstance(value, dict) or value.keys() != set(fields):
        raise ValueError(f'invalid {label} fields')
    return value


def unique_object(fields):
    value = {}
    for key, entry in fields:
        if key in value:
            raise ValueError('duplicate JSON field')
        value[key] = entry
    return value


def decode_json(data, label):
    try:
        return json.loads(data.decode('utf-8'), object_pairs_hook=unique_object)
    except (UnicodeError, json.JSONDecodeError, RecursionError) as exc:
        raise ValueError(f'invalid {label} JSON') from exc


def ed25519_key_id(key):
    if not key.startswith(ED25519_SPKI) or len(key) != len(ED25519_SPKI) + 32:
        raise ValueError('trusted key is not an Ed25519 DER public key')
    return sha256(key)


def detached_signatures(data):
    if not 0 < len(data) <= MAX_SIGNATURES_BYTES:
        raise ValueError('invalid signature envelope size')
    envelope = exact_fields(decode_json(data, 'signature envelope'), ('schema', 'signatures'), 'signature envelope')
    signatures = envelope['signatures']
    if type(envelope['schema']) is not int or envelope['schema'] != 1 or not isinstance(signatures, list) or not 1 <= len(signatures) <= 2:
        raise ValueError('invalid signature envelope')
    result = {}
    for entry in signatures:
        exact_fields(entry, ('key_id', 'signature'), 'signature')
        key_id, encoded = entry['key_id'], entry['signature']
        if not matches(SHA256, key_id) or key_id in result or not isinstance(encoded, str):
            raise ValueError('invalid or duplicate signature key ID')
        try:
            signature = base64.b64decode(encoded, validate=True)
        except (ValueError, binascii.Error) as exc:
            raise ValueError('invalid Ed25519 signature encoding') from exc
        if len(signature) != 64 or base64.b64encode(signature).decode('ascii') != encoded:
            raise ValueError('invalid Ed25519 signature encoding')
        result[key_id] = signature
    return result


def verify_signatures(manifest, envelope, trusted_keys):
    if not 0 < len(manifest) <= MAX_MANIFEST_BYTES:
        raise ValueError('invalid release manifest size')
    signatures = detached_signatures(envelope)
    # Only the caller's local policy supplies keys. Network IDs select from it.
    keys = {ed25519_key_id(key): key for key in trusted_keys}
    with tempfile.TemporaryDirectory(prefix='pandbox-signature-') as directory:
        root = Path(directory)
        message, public_key, signature_file = (root / name for name in ('manifest', 'key.der', 'signature'))
        message.write_bytes(manifest)
        for key_id in signatures.keys() & keys.keys():
            public_key.write_bytes(keys[key_id])
            signature_file.write_bytes(signatures[key_id])
            try:
                result = subprocess.run(
                    ['openssl', 'pkeyutl', '-verify', '-rawin', '-pubin', '-keyform', 'DER',
                     '-inkey', str(public_key), '-in', str(message), '-sigfile', str(signature_file)],
                    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                    timeout=10, check=False,
                )
            except (OSError, subprocess.TimeoutExpired) as exc:
                raise ValueError('OpenSSL could not verify the release signature') from exc
            if result.returncode == 0:
                return
    raise ValueError('release has no valid signature from a trusted key')


def platform_release(value, version, source_sha, manifest_sha256, platform):
    exact_fields(value, ('archive', 'installer_env_sha256', 'assets_digest', 'images'), 'platform')
    archive = exact_fields(value['archive'], ('name', 'size', 'sha256'), 'archive')
    if not matches(ARCHIVE_NAME, archive['name']):
        raise ValueError('unsafe release archive basename')
    if type(archive['size']) is not int or not 0 < archive['size'] <= MAX_ARCHIVE_BYTES:
        raise ValueError('invalid release archive size')
    if not all(matches(SHA256, digest) for digest in (archive['sha256'], value['installer_env_sha256'], value['assets_digest'])):
        raise ValueError('invalid release SHA-256')
    images = pinned_images(value['images'])
    return VerifiedRelease(version, source_sha, manifest_sha256, platform, archive['name'], archive['size'],
                           archive['sha256'], value['installer_env_sha256'], value['assets_digest'], images)


def pinned_images(value):
    images = exact_fields(value, IMAGE_REPOSITORIES, 'image')
    for role, repository in IMAGE_REPOSITORIES.items():
        prefix = repository + '@sha256:'
        image = images[role]
        if not isinstance(image, str) or not image.startswith(prefix) or not SHA256.fullmatch(image[len(prefix):]):
            raise ValueError(f'invalid pinned image reference: {role}')
    return images


def verify_manifest(manifest, signatures, trusted_keys, version, platform):
    """Authenticate the received bytes, then select the exact requested release."""
    verify_signatures(manifest, signatures, trusted_keys)
    value = exact_fields(decode_json(manifest, 'release manifest'), ('schema', 'version', 'source_sha', 'platforms'), 'manifest')
    if type(value['schema']) is not int or value['schema'] != 1:
        raise ValueError('unsupported release manifest schema')
    if not matches(VERSION, value['version']) or value['version'] != version:
        raise ValueError('manifest version does not match the requested tag')
    if not matches(SOURCE_SHA, value['source_sha']):
        raise ValueError('invalid release source SHA')
    if platform not in PLATFORMS:
        raise ValueError('unsupported release platform')
    platforms = exact_fields(value['platforms'], PLATFORMS, 'platform map')
    digest = sha256(manifest)
    releases = {name: platform_release(platforms[name], version, value['source_sha'], digest, name) for name in PLATFORMS}
    if releases[PLATFORMS[0]].archive_name == releases[PLATFORMS[1]].archive_name:
        raise ValueError('release archive names must be distinct')
    return releases[platform]


def decompress_bundle(archive):
    decompressor = zlib.decompressobj(16 + zlib.MAX_WBITS)
    try:
        data = decompressor.decompress(archive, MAX_TAR_BYTES + 1)
    except zlib.error as exc:
        raise ValueError('invalid release gzip stream') from exc
    if len(data) > MAX_TAR_BYTES or not decompressor.eof or decompressor.unused_data:
        raise ValueError('invalid release gzip length or trailing data')
    return data


def read_tar(data):
    # Read physical headers. tarfile's iterator consumes PAX/longname records
    # and stops at the first zero block, which would hide extra archive bytes.
    files, seen = {}, set()
    block_size = tarfile.BLOCKSIZE
    zero_block = bytes(block_size)
    offset = 0
    while offset + block_size <= len(data):
        header = data[offset:offset + block_size]
        if header == zero_block:
            end = data[offset:]
            if len(end) < 2 * block_size or len(end) % block_size or any(end):
                raise ValueError('invalid release tar EOF or trailing data')
            return files
        if header[257:265] != tarfile.POSIX_MAGIC:
            raise ValueError('release tar entries must use USTAR')
        # USTAR numeric fields, including the device numbers, use ASCII octal.
        if any(byte & 0x80 for byte in header[100:156] + header[329:345]):
            raise ValueError('release tar numeric fields must use ASCII octal')
        try:
            member = tarfile.TarInfo.frombuf(header, 'ascii', 'strict')
        except (tarfile.HeaderError, UnicodeError) as exc:
            raise ValueError('invalid release tar header') from exc
        if member.name in seen:
            raise ValueError('duplicate release archive entry')
        seen.add(member.name)
        offset += block_size
        if member.type == tarfile.DIRTYPE and member.name in ('release', 'release/deploy') and member.size == 0:
            continue
        relative = member.name.removeprefix('release/')
        if (member.type not in (tarfile.REGTYPE, tarfile.AREGTYPE) or relative == member.name
                or (relative != 'installer.env' and not matches(ASSET_PATH, relative)) or member.size < 0):
            raise ValueError('unsafe release archive entry')
        end = offset + member.size
        padded_end = end + (-member.size % block_size)
        if padded_end > len(data) or any(data[end:padded_end]):
            raise ValueError('invalid release tar entry size or padding')
        files[relative] = BundleFile(data[offset:end], bool(member.mode & 0o111))
        offset = padded_end
    raise ValueError('missing release tar EOF')


def asset_names(inventory):
    names = inventory.decode('ascii').split('\n')
    if names.pop() != '' or any(not matches(ASSET_PATH, name) for name in names):
        raise ValueError('invalid release asset inventory')
    expected = set(names)
    if (names[:1] != ['deploy/assets.list'] or len(expected) != len(names)
            or not {'deploy/install.sh', 'deploy/compose.yaml'} <= expected):
        raise ValueError('incomplete or duplicate release asset inventory')
    return names


def asset_digest(files, names):
    rows = ''.join(f'{sha256(files[name].data)}  {name}\n' for name in names)
    return sha256(rows.encode('ascii'))


def checked_inventory(files, release):
    inventory = files.get('deploy/assets.list')
    if inventory is None:
        raise ValueError('missing release asset inventory')
    names = asset_names(inventory.data)
    if files.keys() != set(names) | {'installer.env'}:
        raise ValueError('archive entries do not match the release asset inventory')
    if asset_digest(files, names) != release.assets_digest:
        raise ValueError('deployment asset digest mismatch')


def checked_component_manifest(data, release):
    if sha256(data) != release.installer_env_sha256:
        raise ValueError('installer.env checksum mismatch')
    lines = data.decode('ascii').split('\n')
    expected = dict(schema='3', kind='public', version=release.version, source_sha=release.source_sha,
                    platform=release.platform, assets_digest=release.assets_digest, **release.images)
    if lines.pop() != '' or len(lines) != len(expected) or any('=' not in line for line in lines):
        raise ValueError('invalid public installer.env')
    if dict(line.split('=', 1) for line in lines) != expected:
        raise ValueError('public installer.env does not match the signed manifest')


def verify_archive(release, path):
    """Return verified file bytes. The caller chooses if and where to write them."""
    with Path(path).open('rb') as stream:
        archive = stream.read(release.archive_size + 1)
    if len(archive) != release.archive_size:
        raise ValueError('release archive size mismatch')
    if sha256(archive) != release.archive_sha256:
        raise ValueError('release archive checksum mismatch')
    files = read_tar(decompress_bundle(archive))
    checked_inventory(files, release)
    checked_component_manifest(files['installer.env'].data, release)
    return files


def require_https(url):
    parsed = urlsplit(url)
    if parsed.scheme != 'https' or not parsed.hostname or parsed.username is not None or parsed.password is not None:
        raise ValueError('release downloads require HTTPS without URL credentials')


class HTTPSRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        require_https(newurl)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def download_release_file(version, path, limit):
    url = f'{RELEASES_URL}/{version}/{path.name}'
    opener = build_opener(HTTPSRedirect())
    try:
        with opener.open(url, timeout=30) as response, path.open('xb') as stream:
            os.fchmod(stream.fileno(), 0o600)
            remaining = limit
            while data := response.read(min(remaining + 1, 64 * 1024)):
                if len(data) > remaining:
                    raise ValueError(f'release download exceeded its size limit: {path.name}')
                stream.write(data)
                remaining -= len(data)
    except (URLError, OSError) as exc:
        raise ValueError(f'could not download release asset: {path.name}') from exc


def materialize_bundle(files, destination):
    # Verified names are flat under deploy/. Never copy tar ownership or modes.
    destination.mkdir(mode=0o700)
    (destination / 'deploy').mkdir(mode=0o700)
    for name, file in files.items():
        path = destination / name
        with path.open('xb') as stream:
            stream.write(file.data)
        path.chmod(0o700 if file.executable else 0o600)


def stage_release(version, platform, trusted_keys, directory):
    """Use a private scratch directory and verify everything before extraction."""
    if not matches(VERSION, version) or platform not in PLATFORMS:
        raise ValueError('invalid public release tag or platform')
    manifest, signatures = directory / MANIFEST_NAME, directory / SIGNATURES_NAME
    download_release_file(version, manifest, MAX_MANIFEST_BYTES)
    download_release_file(version, signatures, MAX_SIGNATURES_BYTES)
    selected = verify_manifest(manifest.read_bytes(), signatures.read_bytes(), trusted_keys, version, platform)
    archive = directory / selected.archive_name
    download_release_file(version, archive, selected.archive_size)
    files = verify_archive(selected, archive)
    materialize_bundle(files, directory / 'release')
    return selected


def docker_text(*arguments):
    try:
        return subprocess.run(['docker', *arguments], check=True, text=True, capture_output=True,
                              stdin=subprocess.DEVNULL, timeout=30).stdout.strip()
    except (OSError, subprocess.SubprocessError) as exc:
        raise ValueError('could not inspect the local Docker Engine') from exc


def public_engine():
    context = docker_text('context', 'show')
    if not re.fullmatch(r'[A-Za-z0-9_.-]+', context):
        raise ValueError('invalid Docker context')
    endpoint = docker_text('--context', context, 'context', 'inspect', '--format', '{{.Endpoints.docker.Host}}')
    if not endpoint.startswith('unix:///'):
        raise ValueError('public installation requires a local Docker socket')
    info = json.loads(docker_text('--context', context, 'info', '--format', '{{json .}}'))
    if not isinstance(info, dict):
        raise ValueError('invalid Docker Engine identity')
    version = str(info.get('ServerVersion', '')).partition('.')[0]
    options = info.get('SecurityOptions') or []
    if (info.get('OSType') != 'linux' or str(info.get('CgroupVersion')) != '2' or 'name=rootless' in options
            or not re.fullmatch(r'[0-9]+', version) or int(version) < 28):
        raise ValueError('public installation requires rootful Linux Docker Engine 28+ and cgroup v2')
    architectures = {'x86_64': 'amd64', 'amd64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}
    arch = architectures.get(info.get('Architecture'))
    engine_id = info.get('ID')
    if arch is None or arch != architectures.get(host_platform.machine()) or not matches(re.compile(r'[A-Za-z0-9:-]{1,128}'), engine_id):
        raise ValueError('public installation requires a native AMD64 or ARM64 Engine')
    return dict(context=context, engine_id=engine_id, platform=f'linux/{arch}')


def public_config(args):
    if not re.fullmatch(r'[A-Za-z0-9._-]{3,64}', args.owner):
        raise ValueError('owner must be 3–64 letters, numbers, dots, underscores or hyphens')
    if not 1 <= args.port <= 65535:
        raise ValueError('port must be between 1 and 65535')
    bind = str(ipaddress.IPv4Address(args.bind_address))
    if bind == '0.0.0.0' and not args.public_url:
        raise ValueError('a wildcard bind requires an explicit --public-url')
    origin = (args.public_url or f'http://{bind}:{args.port}').removesuffix('/')
    if not re.fullmatch(r'https?://[A-Za-z0-9.-]+(?::[0-9]{1,5})?', origin) or urlsplit(origin).port == 0:
        raise ValueError('public URL must be an HTTP(S) origin without credentials')
    public_state_path(args.state_dir)
    if not matches(PROJECT_NAME, args.project_name):
        raise ValueError('Compose project name must use lowercase letters or digits, separated by hyphens or up to two underscores')
    return dict(project_name=args.project_name, state_dir=args.state_dir, public_url=origin,
                bind_address=bind, port=args.port, bootstrap_owner=args.owner)


def public_state_path(value):
    path = Path(value)
    if (not re.fullmatch(r'/[A-Za-z0-9_./-]+', value)
            or any(part in ('', '.', '..') for part in value.split('/')[1:])):
        raise ValueError('state directory must be an absolute, normalized path under a dedicated directory')
    return path


def protect_state_path(path):
    """Reject ancestors that could let another user replace the installed bootstrap."""
    shared_parent = False
    for directory in (*reversed(path.parents), path):
        try:
            info = directory.lstat()
        except FileNotFoundError:
            if not shared_parent:
                return
            raise ValueError('public state directory requires an owned directory under a shared ancestor') from None
        shared_parent = bool(info.st_mode & 0o022)
        # A trusted sticky directory protects its existing, trusted children.
        if (not stat.S_ISDIR(info.st_mode) or info.st_uid not in (0, os.geteuid())
                or (shared_parent and (directory == path or not info.st_mode & stat.S_ISVTX))):
            raise ValueError('public state directory and its ancestors must be owned and protected against replacement')


def protected_bytes(path, data, mode=0o600):
    with path.open('xb') as stream:
        os.fchmod(stream.fileno(), mode)
        stream.write(data)


def run_public_install(args, trusted_keys, bootstrap):
    config = public_config(args)
    if not matches(VERSION, args.version):
        raise ValueError('a public release tag must be vMAJOR.MINOR.PATCH')
    protect_state_path(public_state_path(config['state_dir']))
    engine = public_engine()
    with tempfile.TemporaryDirectory(prefix='pandbox-public-install-') as directory:
        stage = Path(directory)
        selected = stage_release(args.version, engine['platform'], trusted_keys, stage)
        config_file = stage / 'config.json'
        protected_bytes(config_file, (json.dumps(config, sort_keys=True) + '\n').encode())
        protected_bytes(stage / 'bootstrap.py', bootstrap.read_bytes(), 0o700)
        proof = dict(version=selected.version, archive=selected.archive_name, manifest_sha256=selected.manifest_sha256, **engine)
        protected_bytes(stage / 'selection.json', (json.dumps(proof, sort_keys=True) + '\n').encode())
        if config['bind_address'] != '127.0.0.1':
            print('Pandbox listens on plain HTTP on the selected interface.', file=sys.stderr)
        bundle = stage / 'release'
        environment = dict(os.environ, DOCKER_CONTEXT=engine['context'])
        return subprocess.run(
            ['bash', str(bundle / 'deploy/install.sh'), '--config-file', str(config_file),
             '--component-manifest', str(bundle / 'installer.env'), '--public-release-dir', str(stage)],
            env=environment, check=False,
        ).returncode


def verify_staged_release(scratch, trusted_keys):
    if scratch.is_symlink() or not scratch.is_dir() or scratch.stat().st_uid != os.geteuid() or scratch.stat().st_mode & 0o077:
        raise ValueError('release staging must be an owned private directory')
    selection = exact_fields(decode_json((scratch / 'selection.json').read_bytes(), 'release selection'),
                             ('version', 'platform', 'archive', 'manifest_sha256', 'engine_id', 'context'), 'release selection')
    selected = verify_manifest((scratch / MANIFEST_NAME).read_bytes(), (scratch / SIGNATURES_NAME).read_bytes(),
                               trusted_keys, selection['version'], selection['platform'])
    if selection['archive'] != selected.archive_name or selection['manifest_sha256'] != selected.manifest_sha256:
        raise ValueError('release selection differs from the verified manifest')
    files = verify_archive(selected, scratch / selected.archive_name)
    bundle = scratch / 'release'
    deploy = bundle / 'deploy'
    if bundle.is_symlink() or deploy.is_symlink() or {item.name for item in bundle.iterdir()} != {'installer.env', 'deploy'}:
        raise ValueError('unexpected staged release content')
    if {f'deploy/{item.name}' for item in deploy.iterdir()} != files.keys() - {'installer.env'}:
        raise ValueError('unexpected staged deployment assets')
    for name, expected in files.items():
        file = bundle / name
        if file.is_symlink() or not file.is_file() or file.stat().st_size != len(expected.data) or file.read_bytes() != expected.data:
            raise ValueError('staged bytes differ from the verified release')
    return selected, selection


def state_command(arguments, trusted_keys):
    parser = argparse.ArgumentParser(description='Canonical installer support for an authenticated release')
    parser.add_argument('action', choices=('check', 'prepare', 'finish'))
    parser.add_argument('--release-dir', type=Path, required=True)
    parser.add_argument('--state-dir', type=public_state_path, required=True)
    parser.add_argument('--lock-fd', type=int)
    parser.add_argument('--image', action='append', default=[])
    args = parser.parse_args(arguments)
    selected, selection = verify_staged_release(args.release_dir, trusted_keys)
    protect_state_path(args.state_dir)
    if args.action != 'check' and args.lock_fd is None:
        raise ValueError('a locked installation state directory is required')
    # The next state command verifies the exact staged inventory again.
    sys.dont_write_bytecode = True
    sys.path.insert(0, str(args.release_dir / 'release/deploy'))
    from public_install_state import finish_public_state, prepare_public_state, validate_public_state
    if args.action == 'check':
        validate_public_state(args.state_dir, args.release_dir, selected)
        print(json.dumps(selection))
    elif args.action == 'prepare':
        prepare_public_state(args.state_dir, args.release_dir, selected, args.lock_fd)
    else:
        images = dict(value.split('=', 1) for value in args.image)
        finish_public_state(args.state_dir, args.release_dir, selected, selection, images, args.lock_fd)
    return 0


def read_owned(path, limit):
    """Read bounded bootstrap input without following the final path."""
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, 'rb') as stream:
        info = os.fstat(stream.fileno())
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o077
                or info.st_nlink != 1 or info.st_size > limit):
            raise ValueError('public update input is not protected or exceeds its limit')
        result = stream.read(limit + 1)
        if len(result) > limit:
            raise ValueError('public update input exceeds its limit')
        return result


def load_saved_release(state, record, trusted_keys, destination, *, saved_root=None):
    """Authenticate saved archive bytes and extract a new private working graph."""
    if (not isinstance(record, dict) or record.get('kind') != 'public'
            or not matches(VERSION, record.get('version')) or not matches(SHA256, record.get('manifest_sha256'))):
        raise ValueError('invalid saved public release identity')
    expected_root = state / 'public/releases' / record['manifest_sha256']
    if record.get('root') != str(expected_root):
        raise ValueError('saved release archive directory does not match its identity')
    root = expected_root if saved_root is None else Path(saved_root)
    protect_state_path(root)
    info = root.lstat()
    if info.st_uid != os.geteuid() or info.st_mode & 0o077:
        raise ValueError('saved release archive directory is not protected')
    manifest = read_owned(root / MANIFEST_NAME, MAX_MANIFEST_BYTES)
    signatures = read_owned(root / SIGNATURES_NAME, MAX_SIGNATURES_BYTES)
    selected = verify_manifest(manifest, signatures, trusted_keys, record['version'], record.get('platform'))
    if (selected.manifest_sha256 != record['manifest_sha256'] or selected.source_sha != record.get('source_sha')
            or selected.assets_digest != record.get('assets_digest') or selected.images != record.get('refs')):
        raise ValueError('saved signed release differs from its installation receipt')
    if {item.name for item in root.iterdir()} != {MANIFEST_NAME, SIGNATURES_NAME, selected.archive_name}:
        raise ValueError('saved signed release has an incomplete or unexpected inventory')
    archive = root / selected.archive_name
    if archive.is_symlink() or not archive.is_file():
        raise ValueError('saved release archive is not regular')
    files = verify_archive(selected, archive)
    materialize_bundle(files, destination)
    return selected


def operation_arguments(arguments):
    parser = argparse.ArgumentParser(description='Maintain a signed Pandbox installation.')
    commands = parser.add_subparsers(dest='action', required=True)
    for action in ('update', 'rollback', 'restore'):
        command = commands.add_parser(action)
        command.add_argument('--state-dir', required=True, type=public_state_path)
        if action == 'update':
            command.add_argument('--version', required=True)
        if action == 'restore':
            command.add_argument('--backup', required=True, type=Path)
            command.add_argument('--confirm-loss-after')
    return parser.parse_args(arguments)


def run_public_operation(args, trusted_keys, bootstrap):
    state = args.state_dir
    protect_state_path(state)
    if bootstrap != state / 'public/install.py':
        raise ValueError('use the saved installer for this public installation')
    if sys.platform == 'darwin' and os.geteuid() == 0:
        import pwd
        uid = os.environ.get('SUDO_UID', '')
        if not uid.isascii() or not uid.isdecimal() or int(uid) <= 0:
            raise ValueError('run the saved installer as the Docker Desktop installation owner')
        account = pwd.getpwuid(int(uid))
        if state.stat().st_uid != account.pw_uid or bootstrap.stat().st_uid != account.pw_uid:
            raise ValueError('Docker Desktop installation ownership differs')
        return subprocess.run(['sudo','-n','--preserve-env=DOCKER_CONTEXT','-u',account.pw_name,
                               sys.executable,'-I',str(bootstrap),*sys.argv[1:]], check=False).returncode
    read_owned(bootstrap, MAX_ARCHIVE_BYTES)
    receipt = decode_json(read_owned(state / 'deployment.json', 1024 * 1024), 'deployment receipt')
    if args.action == 'update' and not matches(VERSION, args.version):
        raise ValueError('a public release tag must be vMAJOR.MINOR.PATCH')
    with tempfile.TemporaryDirectory(prefix='pandbox-public-update-') as directory:
        scratch = Path(directory)
        code = scratch / 'code'
        load_saved_release(state, receipt.get('current'), trusted_keys, code)
        if not (code/'deploy/public_update.py').is_file():
            raise ValueError('this signed installation package does not include public maintenance')
        # Only verified installed code can orchestrate the transaction. It
        # rereads the receipt under the installation lock before mutation.
        sys.dont_write_bytecode = True
        sys.path.insert(0, str(code / 'deploy'))
        from public_update import run
        return run(args, trusted_keys, scratch, receipt['current']['manifest_sha256'], stage=stage_release)


def main(trusted_keys):
    if sys.argv[1:2] and sys.argv[1] in ('update', 'rollback', 'restore'):
        try:
            return run_public_operation(operation_arguments(sys.argv[1:]), trusted_keys, Path(__file__))
        except (OSError, ValueError, KeyError, subprocess.SubprocessError) as exc:
            print(f'Pandbox public operation refused: {exc}', file=sys.stderr)
            return 1
    if sys.argv[1:2] == ['_state']:
        try:
            return state_command(sys.argv[2:], trusted_keys)
        except (OSError, ValueError) as exc:
            print(f'Pandbox release state refused: {exc}', file=sys.stderr)
            return 1
    parser = argparse.ArgumentParser(description='Install an exact signed Pandbox release.')
    parser.add_argument('--version', required=True)
    parser.add_argument('--owner', required=True)
    parser.add_argument('--port', type=int, default=8080)
    parser.add_argument('--bind-address', default='127.0.0.1')
    parser.add_argument('--public-url')
    parser.add_argument('--state-dir', default='/var/lib/pandbox-v1' if sys.platform != 'darwin'
                        else str(Path.home() / '.local/share/pandbox-v1'))
    parser.add_argument('--project-name', default='pandbox-v1')
    args = parser.parse_args()
    try:
        return run_public_install(args, trusted_keys, Path(__file__))
    except (OSError, ValueError) as exc:
        print(f'Pandbox install refused: {exc}', file=sys.stderr)
        return 1
