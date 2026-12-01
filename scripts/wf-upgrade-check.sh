#!/bin/sh
# Checks a Wealthfolio image against everything the sidecar relies on before
# upgrading to it (DESIGN.md §17): the API contract, the facts the write guard
# depends on, the recorded response shapes, and the user-edit matrices run end
# to end. Needs Docker.
#
#   scripts/wf-upgrade-check.sh wealthfolio/wealthfolio:3.14.0
set -eu
image="${1:?usage: $0 <wealthfolio image>}"
cd "$(dirname "$0")/.."
echo "Checking $image"
if WFEB_CONTRACT_WF_IMAGE="$image" go test -tags contract -count=1 ./internal/wealthfolio/... ./internal/syncer/; then
	echo
	echo "PASS: $image behaves like the verified versions."
	echo "To verify it: add its version to internal/wealthfolio/versions.txt, then pin it in"
	echo "deploy/compose.yaml, .github/workflows/ci.yml and internal/wealthfolio/wfcontract/container.go."
else
	echo
	echo "FAIL: do not upgrade yet. A schema difference lists new, removed or retyped fields;"
	echo "a failing fact means the write guard's assumptions changed and must be reviewed."
	echo "After review, record a new schema with WFEB_SCHEMA_UPDATE=1 (same command)."
	exit 1
fi
