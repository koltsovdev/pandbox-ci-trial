#!/bin/sh

set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
# shellcheck source=build-local-images-lib.sh
. "$script_dir/build-local-images-lib.sh"
pandbox_build_local_images "${1:-$(pwd)}"
