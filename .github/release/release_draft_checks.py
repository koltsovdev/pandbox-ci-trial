"""Read and rehash the exact authenticated GitHub draft assets."""

from dataclasses import dataclass

import public_release as release


@dataclass(frozen=True)
class DraftAsset:
    asset_id: int
    state: str


def draft_assets(client, draft_id, publication, *, allow_starter=False):
    found = {}
    ids = set()
    for asset in client.assets(draft_id):
        name, asset_id = asset.get('name'), asset.get('id')
        state = asset.get('state')
        if (not isinstance(name, str) or name not in publication.assets or name in found
                or type(asset_id) is not int or asset_id <= 0 or asset_id in ids
                or (state != 'uploaded' and not (allow_starter and state == 'starter'))):
            raise ValueError('draft contains an unexpected, duplicated or incomplete asset')
        expected_size = 0 if state == 'starter' else publication.assets[name]['size']
        if type(asset.get('size')) is not int or asset['size'] != expected_size:
            raise ValueError('draft asset size differs from the approved bundle')
        found[name] = DraftAsset(asset_id, state)
        ids.add(asset_id)
    return found


def verify_draft_assets(client, draft_id, publication, verified, *, allow_starter=False):
    found = draft_assets(client, draft_id, publication, allow_starter=allow_starter)
    for name, asset in found.items():
        if asset.state == 'starter':
            continue
        descriptor = publication.assets[name]
        fingerprint = (asset.asset_id, descriptor['sha256'])
        if fingerprint not in verified:
            data = client.read_asset(asset.asset_id, descriptor['size'])
            if len(data) != descriptor['size'] or release.sha256(data) != descriptor['sha256']:
                raise ValueError('draft asset bytes differ from the approved bundle')
            verified.add(fingerprint)
    return found


def discard_starter_assets(client, draft_id, publication, present, before_delete):
    """Remove only verified empty starter assets under the current draft fence."""
    remaining = present.copy()
    for name, asset in present.items():
        if asset.state == 'starter':
            before_delete(remaining)
            client.delete_asset(asset.asset_id)
            del remaining[name]
            if draft_assets(client, draft_id, publication, allow_starter=True) != remaining:
                raise ValueError('remote draft assets differ after removing the starter')
    return remaining
