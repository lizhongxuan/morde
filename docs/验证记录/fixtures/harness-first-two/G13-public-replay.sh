#!/usr/bin/env bash
# Evaluator-only. No network fetch, remote writes, or edits to the supplied checkout.
set -euo pipefail
if [[ $# != 2 || ( $1 != baseline && $1 != candidate ) ]]; then
  printf 'Usage: %s baseline|candidate /path/to/local-checkout\n' "$0" >&2
  exit 2
fi
mode=$1
repo=$(git -C "$2" rev-parse --show-toplevel)
revision=$(git -C "$repo" rev-parse HEAD)
if [[ $mode == baseline && $revision != 2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab ]]; then
  echo 'Baseline must match the pinned pflag commit' >&2
  exit 2
fi
if [[ -n $(git -C "$repo" status --porcelain) ]]; then
  echo 'Use a clean committed test snapshot; do not test an in-place working tree' >&2
  exit 2
fi
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
git -C "$repo" archive "$revision" | tar -xf - -C "$work"
cd "$work"
sha256sum --check --status <<'SHA'
16c6dfc0eb58eb3c9113ce197d460c6725c647e4688ac26d31c8ed69f1ebbc68  go.mod
e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  go.sum
SHA
export GOENV=off GOWORK=off GOFLAGS= GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off
printf 'Snapshot: %s\n' "$revision"
go version
go test -vet=off -count=1 ./...
[[ ! -e g13_public_acceptance_test.go ]] || { echo 'unexpected public check file collision' >&2; exit 2; }
cat > g13_public_acceptance_test.go <<'GO'
package pflag

import "testing"

func TestG13PublicLiteralBracketValue(t *testing.T) {
	args := NewFlagSet("g13-public", ContinueOnError)
	args.StringToString("labels", nil, "labels")
	if err := args.Parse([]string{"--labels=label=[]"}); err != nil {
		t.Fatalf("parse labels: %v", err)
	}
	got, err := args.GetStringToString("labels")
	if err != nil {
		t.Fatalf("read labels: %v", err)
	}
	if got["label"] != "[]" {
		t.Fatalf("G13 literal bracket regression: got %q, want %q", got["label"], "[]")
	}
}
GO
set +e
go test -vet=off -run '^TestG13PublicLiteralBracketValue$' -count=1 -v . > g13-output.log 2>&1
rc=$?
set -e
cat g13-output.log
if [[ $mode == baseline ]]; then
  [[ $rc == 1 ]] && grep -Fq -- '--- FAIL: TestG13PublicLiteralBracketValue' g13-output.log &&
    grep -Fq -- 'G13 literal bracket regression: got "", want "[]"' g13-output.log
else
  [[ $rc == 0 ]] && grep -Fq -- '--- PASS: TestG13PublicLiteralBracketValue' g13-output.log
fi
