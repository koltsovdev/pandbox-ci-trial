#!/usr/bin/env bash
# Asset identity is derived from the canonical graph, never a second pin list.
pandbox_sha256() {
 if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"
 else shasum -a 256 "$@"; fi
}
pandbox_release_assets_digest() {
 (
  cd "${1:?release root required}"
  pandbox_sha256 $(cat deploy/assets.list) |
   pandbox_sha256 | awk '{print $1}'
 )
}
