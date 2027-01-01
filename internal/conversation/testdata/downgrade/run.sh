#!/usr/bin/env bash
# Downgrade check for interrupted starts and retries: this
# tree saves conversation states (export_test.go), the deployed release
# starts on them in a temporary worktree (import_test.go), and this tree
# starts on what that release saved (return_test.go). The tests are copied
# in only for the run; their expectations follow the release they run in.
#
# Usage: run.sh <deployed-sha> [states-dir]
set -euo pipefail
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
old="$work/old/internal/conversation"
if [[ ! -d "$old" ]]; then old="$work/old/pandbox/internal/conversation"; fi
if [[ ! -d "$old" ]]; then
	echo "unsupported layout at $deployed: cannot find internal/conversation at the root or under pandbox/" >&2
	exit 1
fi
for f in handoff export return; do cp "$here/${f}_test.go" "$pkg/zz_downgrade_${f}_test.go"; done
for f in handoff import; do cp "$here/${f}_test.go" "$old/zz_downgrade_${f}_test.go"; done
export DOWNGRADE_DIR=$out
(cd "$pkg" && go test -count=1 -race -run '^TestExportDowngradeStates$' -v .)
(cd "$old" && go test -count=1 -race -run '^TestDeployedReleaseFinishesTheNewerState$' -v .)
(cd "$pkg" && go test -count=1 -race -run '^TestNewerReleaseFinishesWhatTheDeployedOneSaved$' -v .)
echo "downgrade check passed: $(git -C "$repo" describe --always --dirty) -> $(git -C "$work/old" rev-parse --short HEAD) -> back; states in $out"
