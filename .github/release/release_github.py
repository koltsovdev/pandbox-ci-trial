"""GitHub transport for the protected release writer."""

from urllib.error import HTTPError
from urllib.parse import quote, urlencode, urlsplit
from urllib.request import ProxyHandler, Request, build_opener
import json

from release_ci import NoRedirect

API = 'https://api.github.com/repos/koltsovdev/pandbox'
UPLOADS = 'https://uploads.github.com/repos/koltsovdev/pandbox'
ASSET_HOSTS = {'release-assets.githubusercontent.com', 'objects.githubusercontent.com'}
MAX_JSON = 2 * 1024 * 1024


class GitHubDrafts:
    def __init__(self, token, repository="koltsovdev/pandbox"):
        if repository not in ("koltsovdev/pandbox", "koltsovdev/pandbox-ci-trial"):
            raise ValueError("foreign GitHub release repository")
        self.api = "https://api.github.com/repos/" + repository
        self.uploads = "https://uploads.github.com/repos/" + repository
        self.opener = build_opener(ProxyHandler({}), NoRedirect())
        self.token = token

    def _request(self, url, limit, *, data=None, content_type=None, asset=False, method=None):
        headers = {'Authorization': 'Bearer ' + self.token, 'X-GitHub-Api-Version': '2022-11-28',
                   'Accept': 'application/octet-stream' if asset else 'application/vnd.github+json'}
        if content_type is not None:
            headers['Content-Type'] = content_type
        request = Request(url, data=data, headers=headers, method=method)
        try:
            response = self.opener.open(request, timeout=60)
        except HTTPError as error:
            with error:
                location = error.headers.get('Location', '')
                redirect = urlsplit(location)
                if (not asset or error.code not in (301, 302, 303, 307, 308)
                        or redirect.scheme != 'https' or redirect.netloc not in ASSET_HOSTS):
                    raise ValueError(f'GitHub release request failed with HTTP {error.code}') from None
            # The signed asset URL is credential-free. Do not forward the token.
            response = self.opener.open(Request(location), timeout=60)
        with response:
            payload = response.read(limit + 1)
        if len(payload) > limit:
            raise ValueError('GitHub release response is too large')
        return payload

    def _json(self, path, value=None, *, method=None):
        data = json.dumps(value).encode() if value is not None else None
        return json.loads(self._request(self.api + path, MAX_JSON, data=data,
                                        content_type='application/json' if data is not None else None, method=method))

    def _list(self, path):
        for page in range(1, 101):
            values = self._json(f'{path}?per_page=100&page={page}')
            if not isinstance(values, list) or len(values) > 100:
                raise ValueError('invalid GitHub release listing')
            yield from values
            if len(values) < 100:
                return
        raise ValueError('GitHub release listing exceeds the read-back limit')

    def authenticated_user(self):
        return json.loads(self._request('https://api.github.com/user', MAX_JSON))['login']

    def main(self):
        entry = self._json('/git/ref/heads/main')['object']
        return entry['sha'] if entry['type'] == 'commit' else None

    def tag(self, ref):
        entry = self._json('/git/ref/' + quote(ref.removeprefix('refs/'), safe='/'))['object']
        if entry['type'] != 'tag':
            raise ValueError('GitHub release does not have the approved annotated tag')
        tag = self._json('/git/tags/' + entry['sha'])
        commit = tag['object']
        if tag['sha'] != entry['sha'] or tag['tag'] != ref.removeprefix('refs/tags/') or commit['type'] != 'commit':
            raise ValueError('GitHub tag does not identify the approved version commit')
        source = self._json('/git/commits/' + commit['sha'])
        if source['sha'] != commit['sha']:
            raise ValueError('GitHub release commit does not match the tag target')
        return tag['sha'], source['sha'], source['tree']['sha']

    def releases_for_tag(self, version):
        return [release for release in self._list('/releases') if release.get('tag_name') == version]

    def read_release(self, release_id):
        return self._json(f"/releases/{release_id}")

    def delete_draft(self, release_id):
        response = self._request(f"{self.api}/releases/{release_id}", 0, method="DELETE")
        if response:
            raise ValueError("GitHub did not confirm deletion of the exact stale draft")

    def create_draft(self, version, commit, body):
        result = self._json('/releases', dict(tag_name=version, target_commitish=commit, name=version, body=body, draft=True))
        if result.get('draft') is not True or type(result.get('id')) is not int or result['id'] <= 0:
            raise ValueError('GitHub did not confirm the new draft identity')
        return result['id']

    def assets(self, draft_id):
        return self._list(f'/releases/{draft_id}/assets')

    def read_asset(self, asset_id, limit):
        return self._request(f'{self.api}/releases/assets/{asset_id}', limit, asset=True)

    def delete_asset(self, asset_id):
        self._request(f'{self.api}/releases/assets/{asset_id}', 0, method='DELETE')

    def upload_asset(self, draft_id, name, data):
        url = f'{self.uploads}/releases/{draft_id}/assets?' + urlencode({'name': name})
        result = json.loads(self._request(url, MAX_JSON, data=data, content_type='application/octet-stream'))
        if result.get('state') != 'uploaded' or result.get('name') != name or result.get('size') != len(data):
            raise ValueError('GitHub did not confirm the exact uploaded draft asset')

    def publish(self, draft_id):
        result = self._json(f'/releases/{draft_id}', {'draft': False}, method='PATCH')
        if result.get('id') != draft_id or result.get('draft') is not False:
            raise ValueError('GitHub did not confirm publication of the approved draft')
