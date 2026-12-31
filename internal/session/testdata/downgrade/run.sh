#!/usr/bin/env bash
# Lifecycle downgrade check: this tree leaves sandboxes in the middle of a
# recovery (export_test.go), the deployed release runs its controller on
# them over its own Mongo store in a temporary worktree (import_test.go),
# and this tree reads the documents that store saved (return_test.go). The
# tests are copied in only for the run.
#
# Usage: MONGO_TEST_URI=<mongo> run.sh <deployed-sha> [states-dir]
set -euo pipefail
: "${MONGO_TEST_URI:?a Mongo for the store of the deployed release is required}"
deployed=$1
here=$(cd "$(dirname "$0")" && pwd)
pkg=$(cd "$here/../.." && pwd)
repo=$(git -C "$pkg" rev-parse --show-toplevel)
out=${2:-$(mktemp -d)}
work=$(mktemp -d)
copies=("$pkg/zz_downgrade_handoff_test.go" "$pkg/zz_downgrade_export_test.go" "$pkg/zz_downgrade_return_test.go")
for f in "${copies[@]}"; do
	if [ -e "$f" ]; then
		echo "refusing: $f exists (another run?)" >&2
		rm -rf "$work"
		exit 1
	fi
done
cleanup() {
	git -C "$repo" worktree remove --force "$work/old" >/dev/null 2>&1 || true
	rm -f "${copies[@]}"
	rm -rf "$work"
}
trap cleanup EXIT
git -C "$repo" worktree add --detach "$work/old" "$deployed" >/dev/null
old="$work/old/internal/store/mongodb"
if [[ ! -d "$old" ]]; then old="$work/old/pandbox/internal/store/mongodb"; fi
if [[ ! -d "$old" ]]; then
	echo "unsupported layout at $deployed: cannot find internal/store/mongodb at the root or under pandbox/" >&2
	exit 1
fi
for f in handoff export return; do cp "$here/${f}_test.go" "$pkg/zz_downgrade_${f}_test.go"; done
cp "$here/import_test.go" "$old/zz_downgrade_import_test.go"
export DOWNGRADE_DIR=$out
(cd "$pkg" && go test -count=1 -race -run '^TestExportDowngradeStates$' -v .)
(cd "$old" && REQUIRE_MONGO=1 go test -count=1 -race -tags integration -run '^TestDeployedReleaseRunsOnTheNewerState$' -v .)
(cd "$pkg" && go test -count=1 -race -run '^TestNewerReleaseReadsWhatTheDeployedOneSaved$' -v .)
echo "lifecycle downgrade check passed: $(git -C "$repo" describe --always --dirty) -> $(git -C "$work/old" rev-parse --short HEAD) -> back; states in $out"
