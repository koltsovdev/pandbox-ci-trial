"""Build a public prepared archive from the canonical deployment assets."""

import gzip
import io
from pathlib import Path
import tarfile

from public_release import (ARCHIVE_NAME, BundleFile, MAX_ARCHIVE_BYTES, PLATFORMS, PUBLIC_IDENTITY_BIND, SOURCE_SHA, VERSION,
                            asset_digest, asset_names, matches, pinned_images, sha256)


def public_compose(data):
    """Render the public graph from the canonical Compose source."""
    source = data.decode('utf-8')
    manager, worker_marker, remaining = source.partition('\n  tool-worker:\n')
    if not worker_marker or manager.count('\n    volumes:\n') != 1:
        raise ValueError('canonical Manager volume list has an unexpected layout')
    manager = manager.replace('\n    volumes:\n', '\n    volumes:\n' + PUBLIC_IDENTITY_BIND, 1)
    result = manager + worker_marker + remaining
    if any(term in result for term in ('public-gateway', 'managed-public', 'pandbox-public-caddy-', '/caddy/')):
        raise ValueError('private gateway references remain in the public Compose file')
    return result.encode('utf-8')


def public_assets(root, notices=None):
    inventory = (root / 'deploy/prepared-assets.list').read_bytes()
    names = asset_names(inventory)
    files = {}
    for name in names:
        if name == 'deploy/assets.list':
            files[name] = BundleFile(inventory, False)
            continue
        if name == 'deploy/third-party-notices.txt':
            if not notices or not notices.strip() or len(notices) > MAX_ARCHIVE_BYTES or b'\0' in notices:
                raise ValueError('public deployment needs third-party notices')
            notices.decode('utf-8')
            files[name] = BundleFile(notices, False)
            continue
        asset = root / ('LICENSE' if name == 'deploy/LICENSE' else name)
        if asset.is_symlink() or not asset.is_file():
            raise ValueError('missing or unsafe public deployment asset: ' + name)
        data = asset.read_bytes()
        if name == 'deploy/compose.yaml':
            data = public_compose(data)
        files[name] = BundleFile(data, bool(asset.stat().st_mode & 0o111))
    return files, asset_digest(files, names)


def archive_bytes(files):
    output = io.BytesIO()
    with gzip.GzipFile(filename='', fileobj=output, mode='wb', mtime=0) as compressed:
        with tarfile.open(fileobj=compressed, mode='w', format=tarfile.USTAR_FORMAT) as archive:
            for name in ('release', 'release/deploy'):
                entry = tarfile.TarInfo(name)
                entry.type, entry.mode = tarfile.DIRTYPE, 0o755
                archive.addfile(entry)
            for name, file in files.items():
                entry = tarfile.TarInfo('release/' + name)
                entry.mode = 0o755 if file.executable else 0o644
                entry.size = len(file.data)
                archive.addfile(entry, io.BytesIO(file.data))
    return output.getvalue()


def public_package(root, output, version, source_sha, platform, refs, *, notices=None):
    """Write one versioned archive and return its platform manifest entry."""
    root, output = Path(root), Path(output)
    if (not matches(VERSION, version) or not matches(SOURCE_SHA, source_sha)
            or platform not in PLATFORMS or not matches(ARCHIVE_NAME, output.name)):
        raise ValueError('invalid public release version, identity, platform or archive name')
    images = pinned_images(refs)
    files, digest = public_assets(root, notices)
    values = dict(schema=3, kind='public', version=version, source_sha=source_sha,
                  platform=platform, assets_digest=digest, **images)
    installer = ''.join(f'{key}={value}\n' for key, value in values.items()).encode('ascii')
    files['installer.env'] = BundleFile(installer, False)
    archive = archive_bytes(files)
    if len(archive) > MAX_ARCHIVE_BYTES:
        raise ValueError('public release archive is too large')
    with output.open('xb') as stream:
        stream.write(archive)
    return dict(archive=dict(name=output.name, size=len(archive), sha256=sha256(archive)),
                installer_env_sha256=sha256(installer), assets_digest=digest, images=images)
